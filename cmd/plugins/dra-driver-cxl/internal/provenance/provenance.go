// Copyright The NRI Plugins Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package provenance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// Provenance of a serial (state.Provenance) tells which memdevs are devices
// of a memory pool.
//
// Purpose: a pool controller deletes its ResourceSlices when it stops
// gracefully, but a pool device stays attached to the node. So the serials
// of the current ResourceSlices do not list all pool devices on the node.
// The watcher remembers every serial that it has seen in a pool
// ResourceSlice, prepared by the pool driver, or in the status of a pool
// claim of the node (POOL). It also remembers every memdev that it has
// taken as a local one (LOCAL). The rules are:
//   - A POOL serial is never a local memdev, whatever the ResourceSlices
//     say. The watcher forgets it only after it has observed the serial
//     absent (in no pool slice, not prepared, not on the node) for
//     Retention.
//   - A memdev that is neither POOL nor LOCAL (a new memdev) is HELD, and
//     the watcher does not publish it at all, in two cases. First, a pool
//     claim of the node is not attached yet (it has no serial in its
//     status), because the memdev may be the claim's device. Second, the
//     pool slices cannot be listed yet.
//   - Otherwise a new memdev is LOCAL at once. The exception is a pool that
//     the watcher remembers and has observed without ResourceSlices for
//     less than MissingWindow, a failed list, or lost records. Then the
//     memdev is HELD for MaxHold, or until the pool is back. If the pool's
//     slices list the memdev, it is POOL.
//
// The watcher observes absence. The watch scans at least every Poll (plus a
// tick), also without udev events. An absence counts from the first
// observation that missed the serial, over observations that are no more
// than observationGap apart. A longer gap starts the count again. Such a
// gap comes from a stopped driver, a starved process, a failing list or a
// step of the clock. The watcher does not commit absence, so after a
// restart the count starts again. A hold goes on from its HeldSince.
//
// Identity: the serial.
//
// States: state.ProvenanceState. UNKNOWN means no record.
//
// Transitions: see the table state.ProvenanceTable (internal/state and
// docs/memory/cxl/states.md). The watcher refuses a transition that is not
// in the table.
//
// Invariants: POOL never turns LOCAL. A record changes only by a committed
// step.
//
// Persistence: the Provenance records and the ListedPools in the store are
// the only copy. A change is a step: a pure function of the records that
// the store applies to its document. The commit is durable when a serial
// turns POOL, a hold starts, ends or changes its reason, a record or a pool
// expires, or the operator removes a record. An expiry is durable because
// the watcher forgets the start of the absence at its commit, and a lost
// lazy write would restart Retention. Otherwise it is lazy. Nothing acts on
// a change before its commit. A failed commit changes nothing, and the
// next scan takes the step again. For a lazy step, the log lines and
// effects follow the store's application of the step. The write may still
// fail, and then the next scan takes the step again. A step refreshes LastSeen of the records
// that it sees, and Listed of the pools, if it changes the records or one
// of the times is older than refresh. Without a store, or with a LOST one,
// which refuses every commit, the records live in process memory.
//
// Locks and waits: the steps take no lock. Watcher.mu guards the records in
// memory.

var (
	// Retention is how long the watcher remembers a serial after it first
	// observed the serial absent.
	Retention = 24 * time.Hour
	// MissingWindow is how long a pool that was observed without
	// ResourceSlices (or lost records) holds new memdevs.
	MissingWindow = time.Hour
	// MaxHold is the longest time that a new memdev is held while a pool is
	// missing.
	MaxHold = 5 * time.Minute
	// refresh is the longest time between two commits of the times of last
	// sight when nothing else changes.
	refresh = time.Hour
	// observationGap is the longest time between two observations over
	// which an absence continues.
	observationGap = 5 * time.Minute
	// commitTimeout bounds a commit of the records.
	commitTimeout = time.Minute
)

// The triggers of the transitions that the watcher applies.
const (
	triggerList    = state.TriggerList
	triggerPrepare = state.TriggerPrepare
	triggerObserve = state.TriggerObserve
	triggerExpire  = state.TriggerExpire
	triggerLoad    = state.TriggerLoad
)

// errDurable is the error that a step returns in a lazy commit when the
// step makes a change that must be committed durably.
var errDurable = errors.New("the step must be committed durably")

// recorded tells whether the record is POOL or LOCAL.
func recorded(p *state.Provenance) bool {
	return p.State == state.ProvenancePool || p.State == state.ProvenanceLocal
}

// expires tells whether a hold for the reason expires after MaxHold.
func expires(reason state.HeldReason) bool {
	return reason != state.HeldNeverListed && reason != state.HeldAttaching
}

// recordOf returns the record of the serial in r, nil for none.
func recordOf(r *state.Records, serial uint64) *state.Provenance {
	return r.ProvenanceOf(state.Serial(serial))
}

// poolSerialsOf returns the serials of the POOL records of r.
func poolSerialsOf(r *state.Records) map[uint64]bool {
	out := map[uint64]bool{}
	for i := range r.Provenance {
		if r.Provenance[i].State == state.ProvenancePool {
			out[uint64(r.Provenance[i].Serial)] = true
		}
	}
	return out
}

// sections returns a copy of the provenance sections of r, the records that
// the steps change.
func sections(r *state.Records) *state.Records {
	return &state.Records{Provenance: slices.Clone(r.Provenance), ListedPools: slices.Clone(r.ListedPools)}
}

// step is one change of the records at now. It comes from a list, from the
// serials that the pool driver prepares, from an observation of the
// memdevs, or from the operator's order. Its methods apply the transitions
// to the records and collect what they did.
type step struct {
	now time.Time
	// changed tells that the step changed a record or a pool beyond the times
	// of last sight. durable tells that the step made a change that the store
	// commits durably.
	changed, durable bool
	// seen and seenPools hold the serials and the pools that the step saw. A
	// change refreshes their times of last sight.
	seen      []uint64
	seenPools []string
	// lines are the log lines of the transitions.
	lines []func()
	// pool and held are the memdevs of an observation that are pool devices
	// and HELD. conflicts are the pool devices that local claims use.
	pool, held map[uint64]bool
	conflicts  []conflict
	// forgotten holds the serials and poolsGone the pools whose records the
	// step removed.
	forgotten []uint64
	poolsGone []string
}

// conflict is a pool device that local claims use.
type conflict struct {
	serial uint64
	name   string
	claims []string
}

// stepFunc applies the transitions of a step to the records.
type stepFunc func(s *step, r *state.Records)

// log adds a log line to the step.
func (s *step) log(line func()) {
	s.lines = append(s.lines, line)
}

// transit moves the record p to the state to on the trigger, as the table
// allows, and tells whether it did. If the table refuses the transition,
// transit adds a log line to the step and leaves p as it is.
func (s *step) transit(p *state.Provenance, to state.ProvenanceState, trigger state.Trigger) bool {
	if err := fsm.Apply(&state.ProvenanceTable, &p.State, to, trigger); err != nil {
		serial := p.Serial
		s.log(func() { klog.Errorf("provenance: serial %s: %v", serial, err) })
		return false
	}
	return true
}

// add adds a record for a serial that has none (UNKNOWN), moved to the
// state to on the trigger, and returns it. It returns nil if the table
// refuses the transition.
func (s *step) add(r *state.Records, serial uint64, to state.ProvenanceState, trigger state.Trigger) *state.Provenance {
	p := state.Provenance{Serial: state.Serial(serial), State: state.ProvenanceUnknown}
	if !s.transit(&p, to, trigger) {
		return nil
	}
	r.Provenance = append(r.Provenance, p)
	s.changed = true
	return &r.Provenance[len(r.Provenance)-1]
}

// remove moves the record of the serial to UNKNOWN on the trigger, removes
// it, and tells whether it did.
func (s *step) remove(r *state.Records, serial uint64, trigger state.Trigger) bool {
	i := slices.IndexFunc(r.Provenance, func(p state.Provenance) bool { return uint64(p.Serial) == serial })
	if i < 0 || !s.transit(&r.Provenance[i], state.ProvenanceUnknown, trigger) {
		return false
	}
	r.Provenance = slices.Delete(r.Provenance, i, i+1)
	s.changed = true
	return true
}

// notePool makes the serial POOL on the trigger, because the step saw it
// now. The pool lists the serial, or is "" if the pool driver prepared it.
func (s *step) notePool(r *state.Records, serial uint64, pool string, trigger state.Trigger) {
	p := recordOf(r, serial)
	switch {
	case p == nil:
		if p = s.add(r, serial, state.ProvenancePool, trigger); p == nil {
			return
		}
		s.durable = true
	case p.State == state.ProvenancePool:
		s.transit(p, state.ProvenancePool, trigger)
	default:
		local := p.State == state.ProvenanceLocal
		if !s.transit(p, state.ProvenancePool, trigger) {
			return
		}
		if local {
			s.log(func() {
				klog.Infof("provenance: memdev serial 0x%x is a pool device now (%s)", serial, orPrepared(pool))
			})
		}
		p.HeldSince, p.HeldReason = time.Time{}, ""
		s.changed, s.durable = true, true
	}
	if pool != "" && p.Pool != pool {
		p.Pool, s.changed = pool, true
	}
	s.seen = append(s.seen, serial)
}

// noteLocal makes the memdev m LOCAL on the trigger, because the step saw
// it now. The memdev is new, HELD or LOCAL already.
func (s *step) noteLocal(r *state.Records, m *kernel.MemdevInfo, trigger state.Trigger) {
	p, changed := recordOf(r, m.Serial), false
	switch {
	case p == nil:
		p = s.add(r, m.Serial, state.ProvenanceLocal, triggerObserve)
		changed = p != nil
	case p.State == state.ProvenanceLocal:
		s.transit(p, state.ProvenanceLocal, trigger)
	case p.State == state.ProvenanceHeld:
		if changed = s.transit(p, state.ProvenanceLocal, trigger); changed {
			p.HeldSince, p.HeldReason = time.Time{}, ""
			s.changed, s.durable = true, true
		}
	}
	if changed {
		name, serial := m.Name, m.Serial
		s.log(func() { klog.Infof("provenance: memdev 0x%x (%s) is a local memdev", serial, name) })
	}
	if p != nil {
		s.seen = append(s.seen, m.Serial)
	}
}

// hold holds the new memdev m for the reason why (reason), and tells
// whether it stays HELD. Its record p is nil for none, otherwise HELD. A
// reason that does not expire holds the memdev. A reason that expires holds
// it for MaxHold from the start of the hold, or from the change of its
// reason from one that does not expire.
func (s *step) hold(r *state.Records, m *kernel.MemdevInfo, p *state.Provenance, why string, reason state.HeldReason) bool {
	if p == nil {
		name, serial := m.Name, m.Serial
		s.log(func() {
			klog.Warningf("provenance: holding new memdev 0x%x (%s): it may be a pool device: %s", serial, name, why)
		})
		if p = s.add(r, m.Serial, state.ProvenanceHeld, triggerObserve); p == nil {
			return true
		}
		p.HeldSince, p.HeldReason = s.now, reason
		s.durable = true
	} else {
		s.transit(p, state.ProvenanceHeld, triggerObserve)
		if p.HeldReason != reason {
			if expires(reason) && !expires(p.HeldReason) {
				p.HeldSince = s.now
			}
			p.HeldReason = reason
			s.changed, s.durable = true, true
		}
	}
	return !expires(reason) || s.now.Sub(p.HeldSince) < MaxHold
}

// forget removes the serial's POOL or LOCAL record, as the operator orders
// with --forget-provenance.
func (s *step) forget(r *state.Records, serial uint64) {
	p := recordOf(r, serial)
	if p == nil || !recorded(p) {
		s.log(func() {
			klog.Warningf("provenance: --forget-provenance %s: no record of the serial", api.FormatSerial(serial))
		})
		return
	}
	old := p.State
	if s.remove(r, serial, triggerLoad) {
		s.durable = true
		s.forgotten = append(s.forgotten, serial)
		s.log(func() { klog.Infof("provenance: forgetting serial 0x%x (%s, --forget-provenance)", serial, old) })
	}
}

// expireAbsent removes the serial's POOL or LOCAL record, because the
// serial has been observed absent since the time since for Retention. It
// keeps a record that a step saw after that time: the observation is older
// than the records, which a commit in between refreshed.
func (s *step) expireAbsent(r *state.Records, serial uint64, since time.Time) {
	p := recordOf(r, serial)
	if p == nil || !recorded(p) || p.LastSeen.After(since) {
		return
	}
	pool := p.State == state.ProvenancePool
	if s.remove(r, serial, triggerExpire) {
		s.durable = true
		s.forgotten = append(s.forgotten, serial)
		s.log(func() {
			klog.Infof("provenance: forgetting serial 0x%x (pool %v, observed absent since %s)", serial, pool, since.Format(time.RFC3339))
		})
	}
}

// poolGone is a pool that has been observed without ResourceSlices for
// Retention, since the time since.
type poolGone struct {
	pool  string
	since time.Time
}

// notePools adds the pools of a list that are new and removes the pools
// that are gone. It keeps a gone pool that a list refreshed after the start
// of its absence.
func (s *step) notePools(r *state.Records, listed map[string]bool, gone []poolGone) {
	for _, pool := range slices.Sorted(maps.Keys(listed)) {
		if !slices.ContainsFunc(r.ListedPools, func(lp state.ListedPool) bool { return lp.Pool == pool }) {
			r.ListedPools = append(r.ListedPools, state.ListedPool{Pool: pool, Listed: s.now})
			s.changed = true
		}
		s.seenPools = append(s.seenPools, pool)
	}
	for _, g := range gone {
		i := slices.IndexFunc(r.ListedPools, func(lp state.ListedPool) bool { return lp.Pool == g.pool })
		if i < 0 || r.ListedPools[i].Listed.After(g.since) {
			continue
		}
		r.ListedPools = slices.Delete(r.ListedPools, i, i+1)
		s.changed, s.durable = true, true
		s.poolsGone = append(s.poolsGone, g.pool)
		s.log(func() {
			klog.Infof("provenance: forgetting pool %s (observed without ResourceSlices since %s)", g.pool, g.since.Format(time.RFC3339))
		})
	}
}

// finish refreshes the times of last sight of the records and pools that
// the step saw. It does so if the step changed the records or one of the
// times is older than refresh.
func (s *step) finish(r *state.Records) {
	var times []*time.Time
	for _, serial := range s.seen {
		if p := recordOf(r, serial); p != nil && recorded(p) {
			times = append(times, &p.LastSeen)
		}
	}
	for _, pool := range s.seenPools {
		if i := slices.IndexFunc(r.ListedPools, func(lp state.ListedPool) bool { return lp.Pool == pool }); i >= 0 {
			times = append(times, &r.ListedPools[i].Listed)
		}
	}
	stale := slices.ContainsFunc(times, func(t *time.Time) bool { return s.now.Sub(*t) >= refresh })
	if !s.changed && !stale {
		return
	}
	for _, t := range times {
		*t = s.now
	}
}

// run applies fn to r, and then refreshes the times of last sight (finish).
func (s *step) run(r *state.Records, fn stepFunc) {
	fn(s, r)
	s.finish(r)
}

// records returns the provenance records, from the store's snapshot or from
// memory.
func (w *Watcher) records() *state.Records {
	if w.st != nil {
		return &w.st.Snapshot().Records
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mem
}

// commit applies fn to the records in a commit of durability d. With a
// store, the store commits. Without one, commit applies fn to a copy of the
// records in memory and replaces the records with the copy.
func (w *Watcher) commit(d store.Durability, fn func(r *state.Records) error) error {
	if w.st == nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		next := sections(w.mem)
		if err := fn(next); err != nil {
			return err
		}
		next.Sort()
		if len(next.Provenance) == 0 {
			next.Provenance = nil
		}
		if len(next.ListedPools) == 0 {
			next.ListedPools = nil
		}
		w.mem = next
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commitTimeout)
	defer cancel()
	return w.storeCommit(ctx, d, func(doc *store.Document) error {
		return fn(&doc.Records)
	})
}

// commitStep applies the step fn of the kind at now to the records in one
// commit. It returns the step that it applied and whether the step is
// committed. A dry run on r0, the records that the caller read before,
// decides what to commit. A step that changes nothing on records that are
// still current is not committed. If another commit changed the records
// since r0, the step runs again in a commit, on the current records, so
// that its result does not come from stale ones. The commit is durable if
// a change in the dry run must be. If a lazy commit finds such a change,
// commitStep applies the step again, durably. It logs the step's lines
// after the store applied the step, and for a lazy step
// before the write. A failed commit changes nothing. Then commitStep
// returns the dry run without its lines and effects, and the watch scans
// again at each tick until a step of the kind is committed.
func (w *Watcher) commitStep(kind string, now time.Time, r0 *state.Records, fn stepFunc) (*step, bool) {
	dry := &step{now: now}
	work := sections(r0)
	dry.run(work, fn)
	if reflect.DeepEqual(work.Provenance, r0.Provenance) && reflect.DeepEqual(work.ListedPools, r0.ListedPools) && w.records() == r0 {
		w.committed(kind, dry)
		return dry, true
	}
	var s *step
	apply := func(d store.Durability) func(r *state.Records) error {
		return func(r *state.Records) error {
			s = &step{now: now}
			s.run(r, fn)
			if s.durable && d == store.Lazy {
				return errDurable
			}
			return nil
		}
	}
	d := store.Lazy
	if dry.durable {
		d = store.Durable
	}
	err := w.commit(d, apply(d))
	if errors.Is(err, errDurable) {
		err = w.commit(store.Durable, apply(store.Durable))
	}
	if err != nil {
		klog.Errorf("provenance: writing %s: %v", w.opts.Name, err)
		w.mu.Lock()
		w.uncommitted[kind] = true
		w.mu.Unlock()
		return dry, false
	}
	w.committed(kind, s)
	return s, true
}

// committed applies the effects of the committed step s of the kind to the
// watcher's memory and logs the step's lines.
func (w *Watcher) committed(kind string, s *step) {
	lines := s.lines
	w.mu.Lock()
	delete(w.uncommitted, kind)
	for _, serial := range s.forgotten {
		delete(w.absent, serial)
	}
	for _, pool := range s.poolsGone {
		delete(w.poolAbsent, pool)
	}
	for _, c := range s.conflicts {
		if w.conflicts[c.serial] {
			continue
		}
		w.conflicts[c.serial] = true
		lines = append(lines, func() {
			klog.Errorf("provenance: memdev 0x%x (%s) is a pool device, but local claims use it: it is no longer published, and no local claim is prepared on it; release the local claims (%v) and check its memory",
				c.serial, c.name, c.claims)
		})
	}
	w.mu.Unlock()
	for _, line := range lines {
		line()
	}
}

// open opens the store's records and logs their counts. If the store is
// LOST, its records are lost. Then open logs the error, sets lost, which
// holds new memdevs for MissingWindow, and keeps the records in memory.
func (w *Watcher) open() {
	st := w.opts.Store
	if st == nil {
		return
	}
	if err := st.Lost(); err != nil {
		w.lost = err.Error()
		klog.Errorf("provenance: %s: %v: the remembered provenance is lost; new memdevs are held for up to %v each in the next %v",
			w.opts.Name, err, MaxHold, MissingWindow)
		return
	}
	w.st, w.storeCommit = st, st.Commit
	r := w.records()
	held := 0
	for i := range r.Provenance {
		if r.Provenance[i].State == state.ProvenanceHeld {
			held++
		}
	}
	klog.Infof("provenance: loaded %d serials (%d of pool devices) and %d pools from %s",
		len(r.Provenance)-held, len(poolSerialsOf(r)), len(r.ListedPools), w.opts.Name)
	if held > 0 {
		klog.Infof("provenance: %d memdevs held before the restart stay held", held)
	}
	if w.opts.NodeName != "" {
		// The restart loses what the watcher knew about the claims. The first
		// scan checks the LOCAL memdevs with the pool claims once.
		for i := range r.Provenance {
			if p := &r.Provenance[i]; p.State == state.ProvenanceLocal {
				w.unverified[uint64(p.Serial)] = true
			}
		}
	}
}

// forget removes the records of the serials, as the operator orders with
// --forget-provenance.
func (w *Watcher) forget(serials []uint64) {
	if len(serials) == 0 {
		return
	}
	w.commitStep("forget", w.opts.Now(), w.records(), func(s *step, r *state.Records) {
		for _, serial := range serials {
			s.forget(r, serial)
		}
	})
}

// observePoolsLocked observes the absence of the pools in r that the list
// at now does not list, and returns those that have been observed absent
// for Retention. It needs w.mu held.
func (w *Watcher) observePoolsLocked(r *state.Records, listed map[string]bool, now time.Time) []poolGone {
	continuous := observedSince(w.lastList, now)
	for pool := range listed {
		delete(w.poolAbsent, pool)
	}
	var gone []poolGone
	for _, lp := range r.ListedPools {
		if listed[lp.Pool] {
			continue
		}
		since, ok := w.poolAbsent[lp.Pool]
		switch {
		case !ok || !continuous:
			w.poolAbsent[lp.Pool] = now
		case now.Sub(since) > Retention:
			gone = append(gone, poolGone{pool: lp.Pool, since: since})
		}
	}
	w.lastList = now
	return gone
}

// observedSince tells whether an observation at now continues the one at
// last. It does if there was one, and it was no more than observationGap
// ago.
func observedSince(last, now time.Time) bool {
	return !last.IsZero() && !now.Before(last) && now.Sub(last) <= observationGap
}

// orPrepared returns where the watcher saw a pool serial, for log lines.
func orPrepared(pool string) string {
	if pool == "" {
		return "prepared by the pool driver"
	}
	return "in a ResourceSlice of " + pool
}

// uncertainLocked returns why a new memdev cannot be taken as local now but
// may be after MaxHold, and the held reason. The causes are: the list
// fails, pools in r have been observed without ResourceSlices for less than
// MissingWindow, or the records were lost less than MissingWindow ago. It
// returns "" if the memdev can be taken as local. It needs w.mu held.
func (w *Watcher) uncertainLocked(r *state.Records, now time.Time) (string, state.HeldReason) {
	if w.failing || !w.known {
		return "the ResourceSlices of pool controllers cannot be listed", state.HeldListFailing
	}
	var why []string
	var reason state.HeldReason
	if w.lost != "" {
		if w.lostAt.IsZero() {
			w.lostAt = now
		}
		if now.Sub(w.lostAt) < MissingWindow {
			why = append(why, fmt.Sprintf("the remembered provenance is lost (%s)", w.lost))
			reason = state.HeldLost
		}
	}
	var missing []string
	for _, lp := range r.ListedPools {
		if since, ok := w.poolAbsent[lp.Pool]; ok && !w.listed[lp.Pool] && now.Sub(since) < MissingWindow {
			missing = append(missing, lp.Pool)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		why = append(why, "pools without ResourceSlices: "+strings.Join(missing, ", "))
		if reason == "" {
			reason = state.HeldPoolMissing
		}
	}
	return strings.Join(why, "; "), reason
}

// Gate observes the memdevs of a snapshot. It returns the serials of pool
// devices (those in poolSerials, those of the last recorded list, the POOL
// records, and those in the status of pool claims of the node) and the new
// memdevs that are HELD, which the scan does not publish. It makes LOCAL the
// memdevs that it takes as local. local has the claims of the local memdevs
// that the device engine has records of, by serial. Those memdevs are local
// unless their serials are serials of pool devices.
func (w *Watcher) Gate(ctx context.Context, snap *kernel.Snapshot, poolSerials map[uint64]bool, local map[uint64][]string) (map[uint64]bool, map[uint64]bool) {
	if w == nil || snap == nil {
		return poolSerials, nil
	}
	r0 := w.records()
	ev, evErr := w.evidence(ctx, r0, snap, poolSerials, local)
	g := &gateScan{memdevs: snap.Memdevs, ev: ev, poolSerials: poolSerials, local: local, claimsFailed: evErr != nil}
	present := map[uint64]bool{}
	for i := range snap.Memdevs {
		present[snap.Memdevs[i].Serial] = true
	}
	now := w.opts.Now()
	w.mu.Lock()
	// A list that started after the caller's list may have ended first, and
	// its commit may not be in r0.
	g.poolSerials = map[uint64]bool{}
	maps.Copy(g.poolSerials, poolSerials)
	for serial := range w.serials {
		g.poolSerials[serial] = true
	}
	g.known = w.known
	g.uncertain, g.reason = w.uncertainLocked(r0, now)
	if evErr != nil && g.uncertain == "" {
		g.uncertain, g.reason = "the pool claims of the node cannot be listed", state.HeldClaimsNotListable
	}
	for serial := range present {
		delete(w.absent, serial)
	}
	g.expired = w.observeAbsenceLocked(r0, present, now)
	w.mu.Unlock()
	s, ok := w.commitStep("observation", now, r0, g.apply)
	if !ok {
		g.withhold(s, w.records())
	}
	w.mu.Lock()
	for serial := range w.unverified {
		// A serial stays unverified until a commit that has the evidence of
		// the claims, and no claim is attaching without a serial: that
		// claim may attach this serial. A memdev that is gone has nothing
		// to verify.
		if !present[serial] || (ok && ev != nil && (len(ev.attaching) == 0 || ev.serials[serial] != "")) {
			delete(w.unverified, serial)
		}
	}
	w.withheld = nil
	if ok {
		maps.Copy(w.unverified, g.unverified)
	} else {
		w.withheld = s.held
	}
	w.mu.Unlock()
	return s.pool, s.held
}

// gateScan is one observation of the memdevs of a scan. It has the memdevs,
// the serials of pool devices and the local uses that the scan has. It has
// the evidence of the pool claims of the node (nil if the watcher did not
// list them), whether a list succeeded, and the reason for doubt of a new
// memdev ("" for none). It also has the recorded serials observed absent
// for Retention, with the start of their absence.
type gateScan struct {
	memdevs     []kernel.MemdevInfo
	ev          *claimEvidence
	poolSerials map[uint64]bool
	local       map[uint64][]string
	known       bool
	uncertain   string
	reason      state.HeldReason
	expired     map[uint64]time.Time
	// claimsFailed tells that the list of the pool claims failed. unverified
	// holds the serials that became LOCAL after MaxHold then. The pool claims
	// have not told that they are not pool devices.
	claimsFailed bool
	unverified   map[uint64]bool
}

// apply applies the observation g to the records r in the step s. It
// observes each memdev, removes the records of the serials absent for
// Retention, and removes the HELD records of memdevs that are gone.
func (g *gateScan) apply(s *step, r *state.Records) {
	s.pool, s.held = maps.Clone(g.poolSerials), map[uint64]bool{}
	g.unverified = map[uint64]bool{}
	if s.pool == nil {
		s.pool = map[uint64]bool{}
	}
	present := map[uint64]bool{}
	for i := range g.memdevs {
		m := &g.memdevs[i]
		present[m.Serial] = true
		pool, held := g.observe(s, r, m)
		if pool {
			s.pool[m.Serial] = true
		}
		if held {
			s.held[m.Serial] = true
		}
	}
	for _, serial := range slices.Sorted(maps.Keys(g.expired)) {
		s.expireAbsent(r, serial, g.expired[serial])
	}
	var gone []uint64
	for i := range r.Provenance {
		if p := &r.Provenance[i]; p.State == state.ProvenanceHeld && !present[uint64(p.Serial)] {
			gone = append(gone, uint64(p.Serial))
		}
	}
	for _, serial := range gone {
		if s.remove(r, serial, triggerObserve) {
			s.durable = true
		}
	}
}

// withhold adjusts the result of the step s, whose commit failed, to the
// current records r. The step ran on older records, and CheckLocal may have
// made a memdev POOL since then. So withhold takes the memdevs that are POOL
// in r as pool devices. It holds the memdevs that have no POOL or LOCAL
// record in r and that s does not take as pool devices, because the watcher
// must not publish a new memdev or the end of a hold before its commit.
func (g *gateScan) withhold(s *step, r *state.Records) {
	for i := range g.memdevs {
		serial := g.memdevs[i].Serial
		p := recordOf(r, serial)
		switch {
		case s.pool[serial]:
		case p != nil && p.State == state.ProvenancePool:
			s.pool[serial] = true
			delete(s.held, serial)
		case p == nil || !recorded(p):
			s.held[serial] = true
		}
	}
}

// observe observes the memdev m on the node in the step s. It returns pool
// for a pool device and held for a new memdev that stays HELD. Otherwise
// the memdev is a local memdev.
func (g *gateScan) observe(s *step, r *state.Records, m *kernel.MemdevInfo) (pool, held bool) {
	serial := m.Serial
	p := recordOf(r, serial)
	claimPool, inClaim := "", false
	if g.ev != nil {
		claimPool, inClaim = g.ev.serials[serial]
	}
	claims, uses := g.local[serial]
	switch {
	case g.poolSerials[serial] || (p != nil && p.State == state.ProvenancePool) || inClaim:
		s.notePool(r, serial, claimPool, triggerList)
		if uses {
			s.conflicts = append(s.conflicts, conflict{serial: serial, name: m.Name, claims: claims})
		}
		return true, false
	case (p != nil && recorded(p)) || uses:
		s.noteLocal(r, m, triggerObserve)
		return false, false
	}
	return false, g.observeNew(s, r, m, p)
}

// observeNew observes a new memdev m in the step s, and tells whether it
// stays HELD. Its record p is nil or HELD. It stays HELD while there is a
// reason for doubt. Otherwise it is LOCAL.
func (g *gateScan) observeNew(s *step, r *state.Records, m *kernel.MemdevInfo, p *state.Provenance) bool {
	why, reason := g.uncertain, g.reason
	switch {
	case !g.known:
		why, reason = "the ResourceSlices of pool controllers were never listed", state.HeldNeverListed
	case g.ev != nil && len(g.ev.attaching) > 0:
		why, reason = "pool claims of the node are not attached yet: "+strings.Join(g.ev.attaching, ", "), state.HeldAttaching
	}
	name, serial := m.Name, m.Serial
	if why == "" {
		if p != nil && p.State == state.ProvenanceHeld {
			s.log(func() {
				klog.Infof("provenance: publishing memdev 0x%x (%s) as a local memdev: no pool is missing now", serial, name)
			})
		}
		s.noteLocal(r, m, triggerObserve)
		return false
	}
	if s.hold(r, m, p, why, reason) {
		return true
	}
	s.log(func() {
		klog.Warningf("provenance: publishing memdev 0x%x (%s) as a local memdev after holding it for %v (%s)",
			serial, name, MaxHold, why)
	})
	s.noteLocal(r, m, triggerExpire)
	if g.claimsFailed {
		g.unverified[serial] = true
	}
	return false
}

// evidence lists the pool claims of the node if a memdev in snap is new (no
// pool serial, no record in r, no local use), or became LOCAL while the
// claims could not be listed (unverified).
func (w *Watcher) evidence(ctx context.Context, r *state.Records, snap *kernel.Snapshot, poolSerials map[uint64]bool, local map[uint64][]string) (*claimEvidence, error) {
	w.mu.Lock()
	unverified := maps.Clone(w.unverified)
	w.mu.Unlock()
	isNew := func(m kernel.MemdevInfo) bool {
		if unverified[m.Serial] {
			return true
		}
		p := recordOf(r, m.Serial)
		_, uses := local[m.Serial]
		return !poolSerials[m.Serial] && (p == nil || !recorded(p)) && !uses
	}
	if !slices.ContainsFunc(snap.Memdevs, isNew) || w.opts.NodeName == "" {
		return nil, nil
	}
	ev, err := w.claimEvidence(ctx)
	if err != nil {
		klog.Warningf("provenance: listing the pool claims of the node: %v", err)
	}
	return ev, err
}

// observeAbsenceLocked observes the absence of the recorded serials in r
// that are not on the node (present), not in the pool slices of the last
// list, and not prepared. It does so only when that list is current. It
// returns the serials observed absent for Retention, with the start of
// their absence. It needs w.mu held.
func (w *Watcher) observeAbsenceLocked(r *state.Records, present map[uint64]bool, now time.Time) map[uint64]time.Time {
	if !w.known || w.failing || !observedSince(w.lastList, now) {
		return nil // The slices are not observed now.
	}
	continuous := observedSince(w.lastObs, now)
	w.lastObs = now
	expired := map[uint64]time.Time{}
	for i := range r.Provenance {
		p := &r.Provenance[i]
		s := uint64(p.Serial)
		if !recorded(p) {
			continue
		}
		if _, listed := w.serials[s]; present[s] || listed || w.prepared[s] {
			delete(w.absent, s)
			continue
		}
		since, ok := w.absent[s]
		switch {
		case !ok || !continuous:
			w.absent[s] = now
		case now.Sub(since) > Retention:
			expired[s] = since
		}
	}
	return expired
}
