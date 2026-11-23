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

package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// Recovered is what the recovery tells the kubelet plugins. The records
// tell the rest.
type Recovered struct {
	// Why has the reasons for the grants of prepared claims whose node
	// mount or lease bind is not mounted after the start. These are the
	// grants that did not verify now, so their claims have no CDI device,
	// and the grants that were unrestored already. Why also has the
	// reasons for the grants whose slice or region this start or an
	// earlier one found gone.
	Why map[state.GrantRef]error
}

// Recover matches the records of the store with the kernel at the start of
// the process, before NRI and kubelet. The records are those of this boot,
// as the store left them at its load. Recover works in this order:
//   - It makes the records of absent memdevs GONE and keeps their grants for
//     the kubelet's Unprepare. It marks a noted region as OWNED or
//     HOLLOW_OWNED if a region of that name exists on its memdev, and
//     clears the note otherwise. It drops owned regions that are gone.
//   - It mounts the node mounts of the realised grants of PREPARED and
//     PREPARED_UNRESTORED claims again, and finds each mount by the identity
//     of its block device. If it cannot, the grant becomes
//     REALISED_UNRESTORED and its preparation PREPARED_UNRESTORED. It binds
//     the lease binds of realised companion grants again. A companion
//     whose lease bind is not bound again becomes REALISED_UNRESTORED in
//     the same way.
//   - It releases the grants of Prepares that a process stop cut, according
//     to Policy (ReleaseRecovery). A cut grant is JOURNALED or REALISING,
//     or it is a REALISED or RELEASING grant of a PREPARING preparation,
//     which is a rollback that the stop cut. Grants of PREPARED_STALE
//     preparations do not count. Two kinds of grants stay: the grants of
//     companion claims of mode numa, which the kubelet's Unprepare revokes
//     and releases and a repeated Prepare reuses, and the grants of absent
//     memdevs. The release starts with the top-most region across memdevs
//     and has a holder deadline per claim. A grant that the release keeps
//     makes its preparation KEPT.
//   - It forgets the dax device of a local slice of a prepared claim when
//     the device is gone or is not the recorded one. The slice's grant
//     becomes REALISED_UNRESTORED and its preparation PREPARED_UNRESTORED.
//   - It deletes the dax devices of our regions that no record names, and
//     it sizes a seed that no claim uses to 0. It deletes our hollow
//     regions when their memory is offline. A realised grant of a prepared
//     claim whose region record is dropped has no memory any more, so it
//     becomes REALISED_UNRESTORED and its preparation PREPARED_UNRESTORED.
//   - It unmounts the node mounts and lease binds under the driver's
//     directories that no realised grant of a prepared claim lists. A mount
//     there that the driver did not make stays.
func (e *Engine) Recover(ctx context.Context) (*Recovered, error) {
	out := &Recovered{Why: map[state.GrantRef]error{}}
	snap, err := e.Observe(ctx)
	if err != nil {
		return nil, err
	}
	e.removeDaxNodeDirs()
	if err := e.recoverMemdevs(ctx, snap); err != nil {
		return nil, err
	}
	if err := e.recoverRegions(ctx, snap); err != nil {
		return nil, err
	}
	if err := e.syncForeignRegions(ctx, e.memdevRegions(snap), snap.Region, state.TriggerRecover); err != nil {
		return nil, err
	}
	if err := e.restoreGrants(ctx, out.Why); err != nil {
		return nil, err
	}
	if err := e.restoreBinds(ctx, out.Why); err != nil {
		return nil, err
	}
	released, kept := e.releaseCut(ctx)
	if err := e.recoverPreparations(ctx, released, kept); err != nil {
		return nil, err
	}
	if err := e.forgetGoneSlices(ctx, out.Why); err != nil {
		return nil, err
	}
	e.deleteUnowned(ctx)
	for _, m := range e.records().Memdevs {
		if len(m.Hollow) > 0 && e.owns(m.Source) {
			if err := e.deleteHollow(ctx, m.Serial, state.TriggerRecover, "its memdev was removed before the region was destroyed"); err != nil {
				klog.Errorf("engine: %v", err)
			}
		}
	}
	if err := e.unrestoreRegionGone(ctx, out.Why); err != nil {
		return nil, err
	}
	// The sweeps come after the last step that drops a region record, so
	// they also unmount the node mounts that went with such a record.
	e.sweepBinds(ctx)
	e.sweepNodeMounts(ctx)
	e.recoverLocal(ctx)
	if err := e.commit(ctx, func(r *state.Records) error { return dropUnused(r, e.owns) }); err != nil {
		return nil, err
	}
	if e.owns(state.SourceLocal) {
		n := 0
		for _, m := range e.records().Memdevs {
			if m.Source == state.SourceLocal {
				n++
			}
		}
		klog.Infof("engine: %d local memdevs in use after the recovery", n)
	}
	return out, nil
}

// removeDaxNodeDirs removes the temporary directories of the private dax
// device nodes that a stopped process left from zeroing or an address line
// probe.
func (e *Engine) removeDaxNodeDirs() {
	removed, err := e.k.RemoveDaxNodeDirs()
	for _, dir := range removed {
		klog.Infof("engine: removed %s, left by a zeroing or an address line probe that did not finish", dir)
	}
	if err != nil {
		klog.Errorf("engine: %v", err)
	}
}

// dropUnused removes the memdev records that have nothing left (NONE): no
// grant, no region of ours, and no stale lease bind or node mount.
func dropUnused(r *state.Records, owns func(state.Source) bool) error {
	for i := range r.Memdevs {
		m := &r.Memdevs[i]
		if !owns(m.Source) || !unused(m) || m.State == state.MemdevIdleKept {
			continue
		}
		if err := fsm.Apply(&state.MemdevTable, &m.State, state.MemdevNone, state.TriggerRecover); err != nil {
			return err
		}
	}
	removeRecord(&r.Memdevs, func(m *state.Memdev) bool { return m.State == state.MemdevNone })
	return nil
}

// numaCompanion tells whether a grant belongs to a companion claim of mode
// numa.
func numaCompanion(g *state.Grant) bool {
	return g.Intent.Lend != nil && g.Asked.Mode == state.ModeNUMA
}

// cutGrant tells whether a grant belongs to a Prepare that a process stop
// cut. The grant is JOURNALED or REALISING, or it is REALISED in a claim
// whose Prepare did not finish (PREPARING, or KEPT because an earlier start
// kept it as it was), or it is RELEASING in a PREPARING claim, which is a
// rollback that the stop cut. A RELEASING grant of a KEPT claim belongs to
// a cut Unprepare, so it does not count: the kubelet's retry finishes
// it.
func cutGrant(r *state.Records, g *state.Grant) bool {
	p := r.PreparationOf(g.Ref)
	if p != nil && p.State == state.PreparationStale {
		// Nothing of another boot is left. Its Unprepare releases it.
		return false
	}
	switch g.State {
	case state.GrantJournaled, state.GrantRealising:
		return true
	case state.GrantRealised:
		return r.PrepareUnfinished(g)
	case state.GrantReleasing:
		return p != nil && p.State == state.PreparationPreparing
	}
	return false
}

// recoverMemdevs makes the records of absent memdevs GONE, and the records
// of memdevs that are back ACTIVE. The snapshot leaves out a memdev that it
// could not list or read, so the function looks for a memdev that the
// snapshot does not have once more. Only a memdev that the kernel does not
// have is absent.
func (e *Engine) recoverMemdevs(ctx context.Context, snap *kernel.Snapshot) error {
	var gone, back []state.Serial
	for _, m := range e.records().Memdevs {
		if !e.owns(m.Source) {
			continue
		}
		present := snap.Memdev(uint64(m.Serial)).State != kernel.MemdevAbsent
		absent := false
		if !present {
			_, err := e.k.FindMemdev(uint64(m.Serial))
			present, absent = err == nil, errors.Is(err, kernel.ErrNotFound)
			if !present && !absent {
				klog.Warningf("engine: %s: keeping its record as it is: %v", memdevText(m.Source, m.Serial), err)
			}
		}
		switch {
		case absent && m.State != state.MemdevGone:
			gone = append(gone, m.Serial)
		case present && m.State == state.MemdevGone && len(m.Grants) > 0:
			back = append(back, m.Serial)
		}
	}
	if len(gone)+len(back) == 0 {
		return nil
	}
	if err := e.commit(ctx, func(r *state.Records) error { return memdevsSeen(r, gone, back) }); err != nil {
		return err
	}
	for _, serial := range gone {
		if m := e.records().Memdev(serial); m != nil {
			klog.Warningf("engine: %s is absent: its records are kept for kubelet's Unprepare of its claims",
				memdevText(m.Source, serial))
		}
	}
	return nil
}

// memdevsSeen makes the memdevs with the serials in gone GONE and those in
// back ACTIVE again.
func memdevsSeen(r *state.Records, gone, back []state.Serial) error {
	for _, serial := range gone {
		if m := r.Memdev(serial); m != nil {
			if err := fsm.Apply(&state.MemdevTable, &m.State, state.MemdevGone, state.TriggerRecover); err != nil {
				return err
			}
		}
	}
	for _, serial := range back {
		if m := r.Memdev(serial); m != nil {
			if err := fsm.Apply(&state.MemdevTable, &m.State, state.MemdevActive, state.TriggerRecover); err != nil {
				return err
			}
		}
	}
	return nil
}

// recoverRegions matches the region records with the kernel. A noted region
// becomes OWNED if a region of that name is on its memdev, and HOLLOW_OWNED
// if it is hollow. Otherwise the function clears the note. An OWNED or KEPT
// region that is gone is dropped, and its grants keep the rest for the
// kubelet. A region whose memdev is gone becomes HOLLOW_OWNED. A region
// whose memdev cannot be read (memdevUnknown) counts as a region on its
// memdev, because a region without a record is never released. The later
// steps read the memdev again before they touch the region. The snapshot
// leaves out a region that it could not list or read, so the function reads a
// region that the snapshot does not have once more. Only a region that the
// kernel does not have is gone.
func (e *Engine) recoverRegions(ctx context.Context, snap *kernel.Snapshot) error {
	seen := map[state.RegionRef]regionSeen{}
	r := e.records()
	for _, reg := range r.Regions {
		if !reg.Ours() || !e.ownsRegion(r, &reg) {
			continue
		}
		ri := snap.Region(string(reg.Ref()))
		if ri.State == kernel.RegionAbsent {
			ri = e.kernelRegion(string(reg.Ref()))
		}
		exists := ri.State != kernel.RegionAbsent
		mine := exists && len(reg.Targets) > 0 && slices.Contains(ri.Serials, uint64(reg.Targets[0]))
		if !mine && memdevUnknown(ri) {
			klog.Warningf("engine: cannot read the memdev of %s now: keeping its record", reg.Ref())
			mine = true
		}
		seen[reg.Ref()] = regionSeen{
			exists: exists,
			mine:   mine,
			hollow: ri.State == kernel.RegionHollow,
			info:   ri,
		}
	}
	var dropped []state.RegionRef
	if err := e.commit(ctx, func(r *state.Records) error {
		var err error
		dropped, err = regionsSeen(r, seen)
		return err
	}); err != nil {
		return err
	}
	for _, ref := range dropped {
		klog.Warningf("engine: %s is gone: its record is dropped, its grants kept for kubelet", ref)
	}
	return nil
}

// regionSeen holds what the kernel has of a region record at a start.
type regionSeen struct {
	exists, mine, hollow bool
	info                 kernel.RegionInfo
}

// regionsSeen matches the region records with what the kernel has of them
// (seen). It returns the refs of the OWNED or KEPT records that it dropped
// because their region is gone.
func regionsSeen(r *state.Records, seen map[state.RegionRef]regionSeen) ([]state.RegionRef, error) {
	var dropped []state.RegionRef
	for _, ref := range regionRefs(r) {
		reg := r.Region(ref)
		k, ok := seen[ref]
		if !ok {
			continue
		}
		switch reg.State {
		case state.RegionNoted:
			if err := recoverNoted(r, reg, k); err != nil {
				return nil, err
			}
		case state.RegionOwned, state.RegionKept:
			switch {
			case k.hollow:
				if err := hollowRecovered(r, ref); err != nil {
					return nil, err
				}
			case !k.exists || !k.mine:
				if err := dropRegion(r, ref, state.TriggerRecover); err != nil {
					return nil, err
				}
				dropped = append(dropped, ref)
			}
		}
	}
	return dropped, nil
}

// regionRefs returns the refs of the region records.
func regionRefs(r *state.Records) []state.RegionRef {
	var out []state.RegionRef
	for i := range r.Regions {
		out = append(out, r.Regions[i].Ref())
	}
	return out
}

// recoverNoted resolves a NOTED region at a start. The region becomes OWNED
// if a region of its name exists on its memdev, and HOLLOW_OWNED if that
// region is hollow. If no such region exists, the function clears the
// note.
func recoverNoted(r *state.Records, reg *state.Region, k regionSeen) error {
	ref := reg.Ref()
	switch {
	case k.hollow:
		if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionHollowOwned, state.TriggerRecover); err != nil {
			return err
		}
		reg.Name = string(ref)
		for _, serial := range reg.Targets {
			if m := r.Memdev(serial); m != nil {
				m.Regions = removeRef(m.Regions, ref)
				m.Hollow = addRef(m.Hollow, ref)
			}
		}
	case k.mine:
		if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionOwned, state.TriggerRecover); err != nil {
			return err
		}
		reg.Name, reg.NotedName = string(ref), ""
		reg.NUMANode = state.NUMANodePtr(k.info.NUMANode)
		reg.Size = k.info.Range.Size()
	default:
		if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionNone, state.TriggerRecover); err != nil {
			return err
		}
		removeRecord(&r.Regions, func(x *state.Region) bool { return x.Ref() == ref })
		for i := range r.Memdevs {
			r.Memdevs[i].Regions = removeRef(r.Memdevs[i].Regions, ref)
		}
		for i := range r.Grants {
			if r.Grants[i].Intent.Region == ref {
				r.Grants[i].Intent.Region = ""
			}
		}
	}
	return nil
}

// hollowRecovered records that a region of ours is hollow, as a start finds
// it.
func hollowRecovered(r *state.Records, ref state.RegionRef) error {
	reg := r.Region(ref)
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionHollowOwned, state.TriggerRecover); err != nil {
		return err
	}
	for _, serial := range reg.Targets {
		if m := r.Memdev(serial); m != nil {
			m.Regions = removeRef(m.Regions, ref)
			m.Hollow = addRef(m.Hollow, ref)
		}
	}
	return nil
}

// restoreBinds binds the lease binds of the realised companion grants again
// (restoreBind). A companion whose lease bind is not bound again has no
// filesystem, so it becomes REALISED_UNRESTORED, and its preparation
// PREPARED_UNRESTORED. The function adds the reasons to why. It logs the
// errors of the binds and returns the error of the commit.
func (e *Engine) restoreBinds(ctx context.Context, why map[state.GrantRef]error) error {
	r := e.records()
	failed := map[state.GrantRef]error{}
	for i := range r.Grants {
		if err := e.restoreBind(ctx, r, &r.Grants[i], state.TriggerRecover); err != nil {
			failed[r.Grants[i].Ref] = err
		}
	}
	if len(failed) == 0 {
		return nil
	}
	err := e.commit(ctx, func(r *state.Records) error {
		for ref := range failed {
			if g := r.Grant(ref); g != nil && g.State == state.GrantRealised {
				if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantUnrestored, state.TriggerRecover); err != nil {
					return err
				}
			}
			if err := preparationUnrestored(r, ref); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	maps.Copy(why, failed)
	return nil
}

// restoreBind binds the lease bind of a realised companion grant again, or
// checks the mount at its target. It acts only for a prepared claim. It
// skips a claim that is being unprepared, because the kubelet unprepares it
// again. It returns an error when the node mount is not mounted, when the
// bind fails, or when another mount is at the target. It leaves that other
// mount alone. It logs the error.
func (e *Engine) restoreBind(ctx context.Context, r *state.Records, g *state.Grant, trigger state.Trigger) error {
	b := g.Got.Bind
	p := r.PreparationOf(g.Ref)
	if b == nil || b.State != state.BindBound || g.State != state.GrantRealised || p == nil || !p.Prepared() ||
		p.State == state.PreparationUnpreparing || !e.owns(g.Asked.Source) {
		return nil
	}
	ref := g.Ref
	bound, err := e.bindAgain(r, g)
	if err != nil || !bound {
		return err
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		rb := r.Grant(ref).Got.Bind
		return fsm.Apply(&state.BindTable, &rb.State, state.BindBound, trigger)
	}); err != nil {
		klog.Errorf("engine: %v", err)
	}
	return nil
}

// bindAgain binds the lease bind of the companion grant g again, or checks
// the mount at its target (bindLease). It returns true if it made a new
// bind. It logs the new bind and the error.
func (e *Engine) bindAgain(r *state.Records, g *state.Grant) (bool, error) {
	b, u, ref := g.Got.Bind, pmemGrantOf(r, g), g.Ref
	claim, what := e.claimNameOf(ref), bindWhat(g)
	found, err := e.bindLease(&u, b.Target, func(t string) bool { return e.bindUsed(t, ref) })
	if err != nil {
		err = fmt.Errorf("not binding %s again: %w", b.Target, err)
		klog.Errorf("engine: claim %s: %s: %v", claim, what, err)
		return false, err
	}
	if !found {
		klog.Infof("engine: claim %s: %s: bound %s at %s again", claim, what, u.nodeMount, b.Target)
	}
	return !found, nil
}

// releaseCut releases the objects of the grants of cut Prepares according
// to Policy (ReleaseRecovery). It skips the grants of companion claims of
// mode numa and of memdevs that are gone. It starts with the memdev whose
// regions are top-most. It logs a line for each claim when it releases or
// keeps the claim's first memdev, and another when it does so for the last
// one. It logs errors and keeps a grant that it did not release. It
// returns the grants that it released and those that it kept.
func (e *Engine) releaseCut(ctx context.Context) (released, kept []state.GrantRef) {
	rctx, cancel := e.rollbackContext(ctx)
	defer cancel()
	cut := e.findCutClaims()
	if len(cut.bySerial) == 0 {
		return nil, nil
	}
	call := newReleaseCall(e, ReleaseRecovery, nil)
	call.perClaim = true
	for len(cut.bySerial) > 0 {
		serial := e.topMost(cut.bySerial)
		refs := cut.bySerial[serial]
		delete(cut.bySerial, serial)
		for _, ref := range refs {
			call.refs[ref] = true
		}
		if above := e.recoveryAbove(serial, refs); len(above) > 0 {
			for _, ref := range refs {
				cut.keep(e, ref, above)
			}
			if err := e.keepForRecovery(rctx, serial, refs); err != nil {
				klog.Errorf("engine: claim %s: %v", e.claimNameOf(refs[0]), err)
			}
			kept = append(kept, refs...)
			continue
		}
		cut.announce(e, serial, refs)
		err := e.releaseGroup(rctx, serial, refs, call)
		for _, ref := range refs {
			if e.records().Grant(ref) == nil {
				released = append(released, ref)
				continue
			}
			kept = append(kept, ref)
			cut.failed(ref, err)
		}
		for _, ref := range refs {
			cut.done(e, ref)
		}
	}
	return released, kept
}

// cutClaims are the claims of cut Prepares that the recovery releases. They
// have the grants by memdev. For each claim they have the grants that are
// left, the regions above the kept grants, and the errors of the
// release.
type cutClaims struct {
	bySerial map[state.Serial][]state.GrantRef
	left     map[string][]state.GrantRef
	above    map[string][]string
	errs     map[string][]error
}

// findCutClaims returns the cut claims that the recovery releases. The
// grants of numa companions stay, and the function logs them. The grants of
// memdevs that are gone stay for the kubelet's Unprepare.
func (e *Engine) findCutClaims() *cutClaims {
	c := &cutClaims{bySerial: map[state.Serial][]state.GrantRef{}, left: map[string][]state.GrantRef{},
		above: map[string][]string{}, errs: map[string][]error{}}
	r := e.records()
	companions := map[string]bool{}
	for i := range r.Grants {
		g := &r.Grants[i]
		if !cutGrant(r, g) || !e.owns(g.Asked.Source) {
			continue
		}
		switch m := r.Memdev(g.Serial); {
		case numaCompanion(g):
			if !companions[g.Ref.Claim] {
				companions[g.Ref.Claim] = true
				klog.Infof("engine: claim %s (%s) is a companion claim: its Unprepare releases its devices, its Prepare again reuses them",
					e.claimNameOf(g.Ref), g.Ref.Claim)
			}
		case m != nil && m.State == state.MemdevGone:
		default:
			c.bySerial[g.Serial] = append(c.bySerial[g.Serial], g.Ref)
			c.left[g.Ref.Claim] = append(c.left[g.Ref.Claim], g.Ref)
		}
	}
	return c
}

// keep records that the grant ref stays below the regions in above.
func (c *cutClaims) keep(e *Engine, ref state.GrantRef, above []string) {
	for _, a := range above {
		if !slices.Contains(c.above[ref.Claim], a) {
			c.above[ref.Claim] = append(c.above[ref.Claim], a)
		}
	}
	c.done(e, ref)
}

// failed records the error of the release of the grant ref. It records an
// error once per claim.
func (c *cutClaims) failed(ref state.GrantRef, err error) {
	if err == nil {
		err = fmt.Errorf("grant %s is not released", ref)
	}
	if !slices.ContainsFunc(c.errs[ref.Claim], func(x error) bool { return x == err }) {
		c.errs[ref.Claim] = append(c.errs[ref.Claim], err)
	}
}

// announce logs the release of the devices of the memdev with the serial
// for each claim of the grants refs.
func (c *cutClaims) announce(e *Engine, serial state.Serial, refs []state.GrantRef) {
	var claims []state.GrantRef
	for _, ref := range refs {
		if !slices.ContainsFunc(claims, func(o state.GrantRef) bool { return o.Claim == ref.Claim }) {
			claims = append(claims, ref)
		}
	}
	for _, ref := range claims {
		klog.Infof("engine: claim %s (%s), whose Prepare did not finish: releasing devices %s", e.claimNameOf(ref), ref.Claim,
			serial.String())
	}
}

// done logs what the recovery did with the claim of ref, once ref is the
// last grant of the claim that is left.
func (c *cutClaims) done(e *Engine, ref state.GrantRef) {
	claim := ref.Claim
	c.left[claim] = removeRef(c.left[claim], ref)
	if len(c.left[claim]) > 0 {
		return
	}
	delete(c.left, claim)
	name := e.claimNameOf(ref)
	if above := c.above[claim]; len(above) > 0 {
		klog.Warningf("engine: claim %s (%s): not releasing its devices at start: %s lie above their regions, a release would leave a hole in the decoders of their ports; its Unprepare releases them, its Prepare again reuses them",
			name, claim, strings.Join(above, ", "))
	}
	switch {
	case len(c.errs[claim]) > 0:
		klog.Warningf("engine: claim %s (%s): not everything was released at start (%v): keeping its record in the store: its Unprepare releases its devices, its Prepare again reuses them",
			name, claim, errors.Join(c.errs[claim]...))
	case len(c.above[claim]) == 0:
		klog.Infof("engine: claim %s (%s): released, its Prepare again prepares its devices anew", name, claim)
	}
}

// preparationSource returns the source of the memdevs that a preparation
// uses. A preparation names its driver and no source, and its grants may be
// gone. The claims of the driver cxl.nri.io use local memdevs, and those of
// the pool driver use pool memdevs.
func preparationSource(p *state.Preparation) state.Source {
	if p.Driver == device.DriverName {
		return state.SourceLocal
	}
	return state.SourcePool
}

// ownsRegion tells whether the engine owns a region record. The record's
// owner is the source of one of its memdev records, or else the source of a
// grant that got the region.
func (e *Engine) ownsRegion(r *state.Records, reg *state.Region) bool {
	if e.opts.Sources == nil {
		return true
	}
	for _, serial := range reg.Targets {
		if m := r.Memdev(serial); m != nil {
			return e.owns(m.Source)
		}
	}
	for i := range r.Grants {
		if r.Grants[i].Got.Region == reg.Ref() {
			return e.owns(r.Grants[i].Asked.Source)
		}
	}
	return false
}

// bindOrigin returns the serial of the node mount that a lease bind of the
// device source binds, if that mount is in the mounts directory of an owned
// source. It reads the serial from the node mount's name.
func (e *Engine) bindOrigin(mounts []kernel.MountInfo, source string) (state.Serial, bool) {
	dirs := map[string]bool{}
	for s, d := range e.opts.MountsDirs {
		if e.owns(s) {
			dirs[d] = true
		}
	}
	for i := range mounts {
		m := &mounts[i]
		if m.Source != source || !dirs[filepath.Dir(m.Target)] {
			continue
		}
		if serial, _, ok := parseNodeMountPath(m.Target); ok {
			return serial, true
		}
	}
	return 0, false
}

// topMost returns the serial of a memdev in bySerial that has no region of
// another memdev in bySerial above its regions. If several memdevs qualify,
// it returns the lowest serial. If every memdev has such a region above, or
// if it cannot tell, it returns the lowest serial of all. A wrong order leaves
// no hole in the decoders: each release looks again at what lies above
// (recoveryAbove, DestroyRegionInOrder) and keeps the region for the kubelet.
func (e *Engine) topMost(bySerial map[state.Serial][]state.GrantRef) state.Serial {
	serials := slices.Sorted(maps.Keys(bySerial))
	for _, serial := range serials {
		memdev, err := e.k.FindMemdev(uint64(serial))
		if err != nil {
			return serial
		}
		above, err := e.k.RegionsAbove(memdev)
		if err != nil {
			continue
		}
		blocked := false
		for _, name := range above {
			if ri, err := e.k.Region(name); err == nil {
				for _, s := range ri.Serials {
					_, cut := bySerial[state.Serial(s)]
					blocked = blocked || cut
				}
			}
		}
		if !blocked {
			return serial
		}
	}
	return serials[0]
}

// recoverPreparations makes a PREPARING preparation KEPT if the recovery
// kept one of its grants. The preparation keeps the results of its grants
// that are left. The other preparations stay PREPARING with their results
// for the kubelet's retry. A KEPT preparation of an earlier start loses the
// results of the grants that the recovery released, and goes away when no
// result is left (keptReleased).
func (e *Engine) recoverPreparations(ctx context.Context, released, kept []state.GrantRef) error {
	if len(kept) == 0 && len(released) == 0 && !keptWithoutGrant(e.records(), e.owns) {
		return nil
	}
	return e.commit(ctx, func(r *state.Records) error {
		if err := keptReleased(r, released, e.owns); err != nil {
			return err
		}
		return preparingRecovered(r, released, kept)
	})
}

// preparingRecovered makes a PREPARING preparation KEPT if the recovery
// kept one of its grants, and the preparation keeps the results of its
// grants that are left. A preparation with a grant that the recovery
// released becomes PREPARING again.
func preparingRecovered(r *state.Records, released, kept []state.GrantRef) error {
	for i := range r.Preparations {
		p := &r.Preparations[i]
		if p.State != state.PreparationPreparing {
			continue
		}
		isKept, touched := false, false
		for _, res := range p.Results {
			if res.Grant == nil {
				continue
			}
			isKept = isKept || slices.Contains(kept, *res.Grant)
			touched = touched || isKept || slices.Contains(released, *res.Grant)
		}
		switch {
		case isKept:
			if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationKept, state.TriggerRecover); err != nil {
				return err
			}
			p.Results = slices.DeleteFunc(p.Results, func(res state.Result) bool {
				return res.Grant != nil && r.Grant(*res.Grant) == nil
			})
		case touched:
			if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationPreparing, state.TriggerRecover); err != nil {
				return err
			}
		}
	}
	return nil
}

// keptReleased drops the results of released and gone grants from the KEPT
// preparations. The recovery released a grant because nothing lies above
// its region any more, or because its idle shared memdev keeps the region.
// A cut Unprepare released a gone grant. The function removes a KEPT
// preparation that has no grant left. Then a repeated Prepare prepares the
// claim anew, and an Unprepare finds nothing. The function changes only the
// preparations of the sources that owns accepts.
func keptReleased(r *state.Records, released []state.GrantRef, owns func(state.Source) bool) error {
	type key struct{ uid, driver string }
	var gone []key
	for i := range r.Preparations {
		p := &r.Preparations[i]
		if p.State != state.PreparationKept || !owns(preparationSource(p)) || !slices.ContainsFunc(p.Results, func(res state.Result) bool {
			return res.Grant != nil && (slices.Contains(released, *res.Grant) || r.Grant(*res.Grant) == nil)
		}) {
			continue
		}
		p.Results = slices.DeleteFunc(p.Results, func(res state.Result) bool {
			return res.Grant != nil && r.Grant(*res.Grant) == nil
		})
		if slices.ContainsFunc(p.Results, func(res state.Result) bool { return res.Grant != nil }) {
			if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationKept, state.TriggerRecover); err != nil {
				return err
			}
			continue
		}
		if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationNone, state.TriggerRecover); err != nil {
			return err
		}
		gone = append(gone, key{p.UID, p.Driver})
	}
	for _, k := range gone {
		removeRecord(&r.Preparations, func(x *state.Preparation) bool { return x.UID == k.uid && x.Driver == k.driver })
	}
	return nil
}

// keptWithoutGrant tells whether a KEPT preparation of a source that owns
// accepts has a result whose grant has no record. An Unprepare that a stop
// cut after it released the grant leaves such a result.
func keptWithoutGrant(r *state.Records, owns func(state.Source) bool) bool {
	for i := range r.Preparations {
		p := &r.Preparations[i]
		if p.State == state.PreparationKept && owns(preparationSource(p)) && slices.ContainsFunc(p.Results, func(res state.Result) bool {
			return res.Grant != nil && r.Grant(*res.Grant) == nil
		}) {
			return true
		}
	}
	return false
}

// keptRealised tells whether g is a realised grant of a KEPT preparation,
// a grant of a cut Prepare that the recovery kept as it was.
func keptRealised(g *state.Grant, p *state.Preparation) bool {
	return g.State == state.GrantRealised && p != nil && p.State == state.PreparationKept
}

// unrestoreRegionGone makes the realised grants of prepared claims that lost
// their region (regionLost) REALISED_UNRESTORED, and their preparations
// PREPARED_UNRESTORED. The recovery drops what a grant got of a region with
// the region record when the region is gone, or when it deletes the hollow
// region of a memdev that is gone. Such a grant has no memory for a container,
// so its claim gets no CDI device. The function adds the reasons to why and
// logs them, also for the grants that an earlier start made
// REALISED_UNRESTORED.
func (e *Engine) unrestoreRegionGone(ctx context.Context, why map[state.GrantRef]error) error {
	r := e.records()
	failed := map[state.GrantRef]error{}
	for i := range r.Grants {
		g := &r.Grants[i]
		p := r.PreparationOf(g.Ref)
		if !e.owns(g.Asked.Source) || !prepared(g) || !regionLost(r, g) ||
			p == nil || p.State != state.PreparationPrepared && p.State != state.PreparationUnrestored {
			continue
		}
		what := "the grant"
		if g.Asked.Mode == state.ModeFS {
			what = "its node mount"
		}
		err := fmt.Errorf("memdev %s: the region of %s is gone", g.Serial.String(), what)
		klog.Errorf("engine: claim %s: %v", e.claimNameOf(g.Ref), err)
		failed[g.Ref] = err
	}
	if len(failed) == 0 {
		return nil
	}
	if err := e.commit(ctx, func(r *state.Records) error { return unrestored(r, failed, nil, e.owns) }); err != nil {
		return err
	}
	maps.Copy(why, failed)
	return nil
}

// regionLost tells whether the region record of the realised grant g was
// dropped. A grant of mode fs has no node mount record then, and a grant of
// volatile memory has no region. The function returns false for a grant of
// mode block, because the start verifies its block device (checkBlocks).
func regionLost(r *state.Records, g *state.Grant) bool {
	switch g.Asked.Mode {
	case state.ModeFS:
		return mountPathOf(r, g) == ""
	case state.ModeBlock:
		return false
	}
	return g.Got.Region == ""
}

// listedMounts returns the node mounts and lease binds that the realised
// grants of prepared claims list. Unrestored grants count too, because the
// mount there is not ours or there is none. It also returns the mounts and
// binds that a grant still has after its release failed: a RELEASING grant
// of an UNPREPARING claim, or of a KEPT claim when the recovery could not
// release a cut Prepare. A realised grant of a KEPT preparation counts too:
// the recovery kept it as it was, and the repeated Prepare reuses it. A node
// mount whose record is FOREIGN counts without users, because the driver
// never unmounts a foreign mount. The record goes with its region, and then
// the block device tells that the mount is foreign (foreignNodeMount).
func (e *Engine) listedMounts() (mounts, binds map[string]bool) {
	r := e.records()
	mounts, binds = foreignMounts(r), map[string]bool{}
	for i := range r.Grants {
		g := &r.Grants[i]
		p := r.PreparationOf(g.Ref)
		keptReleasing := g.State == state.GrantReleasing && p != nil && p.State == state.PreparationKept
		if (!prepared(g) || p == nil || !p.Prepared()) && !unpreparing(r, g) && !keptReleasing && !keptRealised(g, p) {
			continue
		}
		if path := mountPathOf(r, g); path != "" {
			mounts[path] = true
		}
		if g.Got.Bind != nil {
			binds[g.Got.Bind.Target] = true
		}
	}
	return mounts, binds
}

// foreignMounts returns the paths of the node mounts whose record is
// FOREIGN.
func foreignMounts(r *state.Records) map[string]bool {
	out := map[string]bool{}
	for i := range r.Regions {
		for _, m := range r.Regions[i].Mounts {
			if m.State == state.MountForeign {
				out[m.Path] = true
			}
		}
	}
	return out
}

// sweepNodeMounts unmounts the mounts in the mounts directories that no
// realised grant of a prepared claim lists, and removes their directories.
// It leaves a mount that the driver did not make (foreignNodeMount), because
// no record tells about such a mount after its region is gone. It logs
// errors.
func (e *Engine) sweepNodeMounts(ctx context.Context) {
	listed, _ := e.listedMounts()
	snap, err := e.Observe(ctx)
	if err != nil {
		klog.Errorf("engine: not unmounting unused node mounts: observing the kernel: %v", err)
		return
	}
	for _, source := range slices.Sorted(maps.Keys(e.opts.MountsDirs)) {
		if !e.owns(source) {
			continue
		}
		dir := e.opts.MountsDirs[source]
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Errorf("engine: %v", err)
		}
		for _, ent := range entries {
			mnt := filepath.Join(dir, ent.Name())
			if listed[mnt] {
				continue
			}
			mi, err := e.k.Mounted(mnt)
			if mi != nil && e.foreignNodeMount(snap, mi) {
				klog.Warningf("engine: %s is a %s mount of %s that the driver did not make: leaving it as it is", mnt, mi.FSType, mi.Source)
				continue
			}
			klog.Infof("engine: %s belongs to no prepared claim, unmounting it", mnt)
			if mi != nil {
				err = e.locked(func() error { return e.k.Unmount(mnt) })
			}
			if err != nil {
				klog.Errorf("engine: unmounting %s: %v", mnt, err)
				continue
			}
			e.removeMountDir(mnt)
		}
	}
}

// foreignNodeMount tells whether the mount mi in a mounts directory is not
// one that the driver made. The path of a node mount names a memdev and an
// access, and the driver mounts there only the whole filesystem of the pmem
// block device of that memdev, or of a loop device over it. A mount of a
// pmem block device that is gone counts as the driver's. The removal of a
// memdev leaves such a node mount, and nothing tells the memdev of the
// device any more.
func (e *Engine) foreignNodeMount(snap *kernel.Snapshot, mi *kernel.MountInfo) bool {
	serial, access, ok := parseNodeMountPath(mi.Target)
	if !ok || !wholeFS(mi) {
		return true
	}
	for _, nd := range snap.Pmem {
		if !slices.Contains(snap.Region(nd.Region).Serials, uint64(serial)) {
			continue
		}
		for _, ns := range nd.Namespaces {
			if ns.BlockDevice == "" {
				continue
			}
			devNum := devNumOf(state.DevNumbers{Major: ns.Major, Minor: ns.Minor})
			if ok, err := e.isDeviceMount(mi, ns.BlockDevice, devNum, access); ok && err == nil {
				return false
			}
		}
	}
	return !e.isGonePmemMount(mi, access)
}

// pmemName matches the name of the block device of an fsdax namespace.
var pmemName = regexp.MustCompile(`^pmem\d+(\.\d+)?$`)

// isGonePmemMount tells whether the mount mi is a mount for the access of a
// pmem block device that is gone. The kernel keeps the device number while
// the mount exists, so a new block device of the same name has another
// number.
func (e *Engine) isGonePmemMount(mi *kernel.MountInfo, access string) bool {
	dev, devNum := mi.Source, mi.DevNum
	if access == api.AccessCached {
		dev, devNum = "", ""
		for _, l := range e.k.LoopDevices() {
			if filepath.Join(e.devRoot(), l.Name) == mi.Source {
				dev = l.Backing
			}
		}
	}
	// The path of a loop device's backing file has this suffix when the
	// device node was removed.
	dev, deleted := strings.CutSuffix(kernel.DevPath(dev), " (deleted)")
	name := filepath.Base(dev)
	if dir := filepath.Dir(dev); dir != e.devRoot() && dir != "/dev" || !pmemName.MatchString(name) {
		return false
	}
	major, minor, _, err := e.k.BlockDeviceInfo(name)
	switch {
	case deleted || errors.Is(err, os.ErrNotExist):
		return true
	case err != nil || devNum == "" || strings.HasPrefix(devNum, "0:"):
		// A filesystem with an anonymous device number (btrfs) has no
		// number to compare.
		return false
	}
	return devNum != devNumOf(state.DevNumbers{Major: major, Minor: minor})
}

// sweepBinds unmounts, topmost first, the mounts under the lease-fs root
// that no realised grant of a prepared claim lists. It unmounts a mount
// only if it may be a lease bind (staleMatcher) and binds a node mount of an
// owned source, that is, if its source is the source of a mount in the
// mounts directory. An engine that owns every source unmounts any lease
// bind. A mount that is not a lease bind stays, and so do the mounts below
// it, because an unmount takes the topmost one. The function forgets the
// unmounted binds that a memdev had as stale. It logs a mount that it cannot
// unmount and records the mount as stale with the memdev of the node mount
// that it binds, if it knows that memdev.
func (e *Engine) sweepBinds(ctx context.Context) {
	if e.opts.LeaseFsRoot == "" {
		return
	}
	_, listed := e.listedMounts()
	mounts, err := e.k.Mounts()
	if err != nil {
		klog.Errorf("engine: %v", err)
		return
	}
	isBind, left := e.staleMatcher(nil), map[string]bool{}
	for i := len(mounts) - 1; i >= 0; i-- {
		mi := &mounts[i]
		if !strings.HasPrefix(mi.Target, e.opts.LeaseFsRoot+"/") || listed[mi.Target] || left[mi.Target] {
			continue
		}
		if !isBind(mi) {
			klog.Warningf("engine: %s is a %s mount of %s, not a lease bind: leaving it as it is", mi.Target, mi.FSType, mi.Source)
			left[mi.Target] = true
			continue
		}
		serial, ok := e.bindOrigin(mounts, mi.Source)
		if !ok && !e.ownsAll() {
			// Its node mount is gone, so the bind belongs to no memdev.
			// Only an engine that owns all sources sweeps it.
			continue
		}
		klog.Infof("engine: %s belongs to no prepared claim, unmounting it", mi.Target)
		target := mi.Target
		if err := e.locked(func() error { return e.k.Unmount(target) }); err != nil {
			klog.Errorf("engine: unmounting %s: %v; trying again at the next release", target, err)
			if ok {
				e.addStale(serial, target)
			} else {
				e.addUnownedBind(target)
			}
			continue
		}
		e.removeMountDir(target)
		e.forgetSwept(ctx, serial, target)
	}
}

// forgetSwept forgets a lease bind that the sweep unmounted, if the memdev
// with the serial had it as stale.
func (e *Engine) forgetSwept(ctx context.Context, serial state.Serial, target string) {
	if m := e.records().Memdev(serial); m == nil || !slices.Contains(m.StaleBinds, target) {
		return
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		return forgetStale(r, serial, []string{target}, state.TriggerRecover)
	}); err != nil {
		klog.Errorf("engine: memdev %s: forgetting stale %s: %v", serial, target, err)
	}
}

// deleteUnowned deletes the dax devices of our regions that no record names
// or that have no user and are not the whole device. It offlines their
// memory first. It sizes the seed of a set-up region to 0 again
// (resetSeed). It skips a region that is not on the memdev of its record, or
// whose memdev cannot be read. It logs errors.
func (e *Engine) deleteUnowned(ctx context.Context) {
	r := e.records()
	for i := range r.Regions {
		reg := &r.Regions[i]
		if !reg.Ours() || reg.State != state.RegionOwned && reg.State != state.RegionKept || !e.ownsRegion(r, reg) {
			continue
		}
		name := string(reg.Ref())
		if ri, err := e.k.Region(name); err != nil || len(reg.Targets) == 0 || !slices.Contains(ri.Serials, uint64(reg.Targets[0])) {
			continue
		}
		for _, dax := range e.k.DaxDevices(name) {
			d := reg.DaxDevice(dax)
			// The seed of a region that is not set up may have memory,
			// because the kernel gives daxN.0 all the memory of a region
			// that it enables, and the set-up records the device later.
			// So only the seed of a set-up region must be empty.
			if d != nil && d.State == state.DaxSeed && reg.SetUp {
				if err := e.resetSeed(ctx, dax); err != nil {
					klog.Errorf("engine: %s: %v", name, err)
				}
				continue
			}
			if d != nil && (d.Whole || len(d.Users) > 0 || d.State == state.DaxSeed) {
				continue
			}
			if d == nil && strings.HasSuffix(dax, ".0") {
				continue
			}
			if err := e.deleteDax(ctx, reg, dax); err != nil {
				klog.Errorf("engine: %s: %v", name, err)
			}
		}
	}
}

// resetSeed sizes the seed dax device of a set-up region to 0 if it has
// memory. A Prepare that stopped after it sized the seed for a slice, and
// before it recorded the slice, leaves such a seed. No claim uses its memory.
// The function offlines the memory first, and the seed keeps its record.
func (e *Engine) resetSeed(ctx context.Context, dax string) error {
	size, err := e.k.DaxDeviceSize(dax)
	if err != nil || size == 0 {
		return err
	}
	klog.Warningf("engine: the seed %s has %d bytes that no claim uses, sizing it to 0", dax, size)
	if _, err := e.offlineDax(ctx, dax); err != nil {
		return fmt.Errorf("sizing %s to 0: %w", dax, err)
	}
	return e.locked(func() error { return e.k.ResizeDaxDevice(ctx, dax, 0) })
}

// deleteDax offlines the memory of a dax device of our region that no grant
// uses, deletes the device and drops its record.
func (e *Engine) deleteDax(ctx context.Context, reg *state.Region, dax string) error {
	region := reg.Ref()
	var serial state.Serial
	if len(reg.Targets) > 0 {
		serial = reg.Targets[0]
	}
	m := e.records().Memdev(serial)
	local := m != nil && m.Source == state.SourceLocal
	if local {
		mode := state.ModeDax
		if e.k.DaxDriver(dax) == kernel.DriverKmem {
			mode = state.ModeNUMA
		}
		size, _ := e.k.DaxDeviceSize(dax)
		klog.Warningf("engine: local memdev %s (%s): %s (mode %s, %d bytes) belongs to no claim, deleting it",
			serial.String(), e.memdevName(serial), dax, mode, size)
	}
	if _, err := e.offlineDax(ctx, dax); err != nil {
		return fmt.Errorf("deleting %s: %w", dax, err)
	}
	if err := e.locked(func() error { return e.k.DeleteDaxDevice(ctx, string(region), dax) }); err != nil {
		return err
	}
	if !local {
		klog.Infof("engine: %s: deleted %s, which belongs to no grant", region, dax)
	}
	return e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(region)
		if reg == nil {
			return nil
		}
		d := reg.DaxDevice(dax)
		if d == nil {
			return nil
		}
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxNone, state.TriggerRecover); err != nil {
			return err
		}
		removeRecord(&reg.DaxDevices, func(x *state.DaxDevice) bool { return x.Name == dax })
		return nil
	})
}
