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
	"slices"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// GrantError is the error for a grant that the engine could not realise.
type GrantError struct {
	Ref state.GrantRef
	Err error
}

// Error returns the message of the wrapped error.
func (e *GrantError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *GrantError) Unwrap() error {
	return e.Err
}

// PrepareGrants realises the grants of reqs in order and returns them as
// recorded, REALISED. It reuses a grant that is REALISED already and
// verifies. It realises a grant that a cut or failed Prepare left further.
// On an error it rolls back (Policy ReleaseRollback) the grants of the
// claims of reqs that this or an earlier Prepare made. The rollback runs
// on a context that survives the end of ctx. The grants that the rollback
// keeps stay recorded, and PrepareGrants returns them with the error.
func (e *Engine) PrepareGrants(ctx context.Context, reqs []GrantRequest) ([]state.Grant, error) {
	ctx, end := e.Request(ctx)
	defer end()
	refs := make([]state.GrantRef, 0, len(reqs))
	for i := range reqs {
		if !e.owns(reqs[i].Asked.Source) {
			return nil, fmt.Errorf("engine: grant %s: the records of source %q are not the engine's", reqs[i].Ref, reqs[i].Asked.Source)
		}
	}
	for i := range reqs {
		refs = append(refs, reqs[i].Ref)
		if err := e.prepareGrant(ctx, &reqs[i]); err != nil {
			rctx, cancel := e.rollbackContext(ctx)
			kept := e.rollback(rctx, reqs, reqs[i].Ref, err)
			e.verify(rctx, nil, state.TriggerPrepare)
			cancel()
			return kept, &GrantError{Ref: reqs[i].Ref, Err: err}
		}
	}
	e.verify(ctx, refs, state.TriggerPrepare)
	return e.grantsOf(refs), nil
}

// grantsOf returns copies of the records of the grants refs that the store
// has.
func (e *Engine) grantsOf(refs []state.GrantRef) []state.Grant {
	r := e.records()
	var out []state.Grant
	for _, ref := range refs {
		if g := r.Grant(ref); g != nil {
			out = append(out, g.Clone())
		}
	}
	return out
}

// prepareGrant realises one grant in the queue of its memdev. It reuses a
// REALISED grant that verifies, and makes the block device of a writer of
// mode block read-write again (holdWritable). It releases a REALISED slice
// of a local memdev that does not verify, and makes a new slice. If the
// claim is prepared already, it returns the error instead. It returns an
// error if the grant is of another memdev, because the claim was allocated
// anew before its Unprepare. The rollback then releases the old grant.
func (e *Engine) prepareGrant(ctx context.Context, req *GrantRequest) error {
	if g := e.records().Grant(req.Ref); g != nil && g.Serial != req.Serial {
		return fmt.Errorf("grant %s is still of memdev %s, not of memdev %s", req.Ref, g.Serial, req.Serial)
	}
	leave, err := e.acquire(ctx, req.Serial)
	if err != nil {
		return err
	}
	defer leave()
	if g := e.records().Grant(req.Ref); g != nil {
		switch g.State {
		case state.GrantRealised:
			err := e.verifyGrant(g)
			if err == nil {
				if err := e.holdWritable(g); err != nil {
					return err
				}
				klog.V(3).Infof("engine: grant %s is realised and verifies: reused", req.Ref)
				return nil
			}
			if g.Asked.Kind == state.KindLocal {
				if p := e.records().PreparationOf(req.Ref); p != nil && p.Prepared() {
					// A pod may run on the slice of a prepared claim, and
					// the rollback keeps the grants of such a claim.
					return err
				}
				// A new slice has the data of earlier claims until the
				// engine zeroes it, and a numa slice has no memory until the
				// engine onlines it. If the grant stayed REALISED meanwhile,
				// the next Prepare after a stop or a failure would reuse the
				// unfinished slice.
				klog.Warningf("engine: claim %s: not reusing slice %s: %v", req.Ref.Claim, g.Got.Dax, err)
				if err := e.releaseToPrepare(ctx, req.Ref); err != nil {
					return err
				}
			}
		case state.GrantUnrestored:
			return e.restoreGrant(ctx, req)
		case state.GrantReleasing:
			// A failed release left this grant.
			if err := e.releaseToPrepare(ctx, req.Ref); err != nil {
				return err
			}
		}
	}
	if err := e.localGuardRefusal(ctx, req); err != nil {
		return err
	}
	if err := e.checkLocalKind(ctx, req); err != nil {
		return err
	}
	if err := e.destroyIdleLeftover(ctx, req); err != nil {
		return err
	}
	if err := e.journal(ctx, req); err != nil {
		return err
	}
	return e.realise(ctx, req)
}

// releaseToPrepare releases the grant ref of an unfinished Prepare, with the
// memdev's queue held, so that the Prepare realises it anew. It revokes the
// lend of the grant first, and it keeps the grant when that fails. It runs on
// a rollback context.
func (e *Engine) releaseToPrepare(ctx context.Context, ref state.GrantRef) error {
	rctx, cancel := e.rollbackContext(ctx)
	defer cancel()
	refs := []state.GrantRef{ref}
	if _, err := e.revokeLends(rctx, refs); err != nil {
		return err
	}
	return e.releaseGrant(rctx, ref, newReleaseCall(e, ReleaseRollback, refs))
}

// destroyIdleLeftover releases the region of a local persistent memdev that
// the driver kept idle, when the Prepare finds no region above it any more
// (the release policy's idle leftover). It runs with the memdev's queue
// held. The Prepare then makes the region anew.
func (e *Engine) destroyIdleLeftover(ctx context.Context, req *GrantRequest) error {
	m := e.records().Memdev(req.Serial)
	if req.Asked.Kind != state.KindLocalPersistent || m == nil || m.State != state.MemdevIdleKept {
		return nil
	}
	idle := *m
	return e.releaseIdleQueued(ctx, &idle, state.TriggerPrepare)
}

// localGuardRefusal runs the local guard for a local grant. It runs first,
// before anything releases an idle region of the memdev: a refused request
// leaves the kernel objects and the records untouched.
func (e *Engine) localGuardRefusal(ctx context.Context, req *GrantRequest) error {
	if req.Asked.Source != state.SourceLocal {
		return nil
	}
	if err := e.localGuard(ctx, req.Serial); err != nil {
		klog.Errorf("engine: refusing %s: %v", memdevText(state.SourceLocal, req.Serial), err)
		return err
	}
	return nil
}

// journal commits the intent of the grant (REQUESTED -> JOURNALED) with
// its memdev record. It commits before the engine touches any kernel
// object of the grant. A grant that is JOURNALED or REALISING already
// keeps its intent.
func (e *Engine) journal(ctx context.Context, req *GrantRequest) error {
	return e.commit(ctx, func(r *state.Records) error {
		g := r.Grant(req.Ref)
		if g == nil {
			r.Grants = append(r.Grants, state.Grant{Ref: req.Ref, Serial: req.Serial, Asked: req.Asked, State: state.GrantRequested})
			g = &r.Grants[len(r.Grants)-1]
		}
		switch g.State {
		case state.GrantRequested:
			if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantJournaled, state.TriggerPrepare); err != nil {
				return err
			}
		case state.GrantJournaled, state.GrantRealising, state.GrantRealised:
		default:
			return fmt.Errorf("grant %s is %s", req.Ref, g.State)
		}
		g.Asked = req.Asked
		g.Intent.BindTarget = req.BindTarget
		if req.Lend != nil {
			lend := *req.Lend
			// The same lend keeps the node that RecordLend recorded.
			if old := g.Intent.Lend; old != nil && old.NUMANode != nil {
				same := lend
				same.NUMANode = old.NUMANode
				if same == *old {
					lend.NUMANode = state.NUMANodePtr(*old.NUMANode)
				}
			}
			g.Intent.Lend = &lend
		}
		return journalMemdev(r, req)
	})
}

// journalMemdev adds the grant to its memdev record and makes the memdev
// ACTIVE.
func journalMemdev(r *state.Records, req *GrantRequest) error {
	m := r.Memdev(req.Serial)
	if m == nil {
		r.Memdevs = append(r.Memdevs, state.Memdev{Serial: req.Serial, Source: req.Asked.Source, State: state.MemdevNone})
		m = &r.Memdevs[len(r.Memdevs)-1]
	}
	if m.Source != req.Asked.Source {
		return fmt.Errorf("memdev %s is a %s memdev, not %s", req.Serial, m.Source, req.Asked.Source)
	}
	switch m.State {
	case state.MemdevNone, state.MemdevIdleKept:
		if err := fsm.Apply(&state.MemdevTable, &m.State, state.MemdevActive, state.TriggerPrepare); err != nil {
			return err
		}
	case state.MemdevActive:
		if !m.HasGrant(req.Ref) {
			if err := fsm.Apply(&state.MemdevTable, &m.State, state.MemdevActive, state.TriggerPrepare); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("memdev %s is %s", req.Serial, m.State)
	}
	m.Facts = mergeFacts(m.Facts, req.Facts)
	m.Grants = addRef(m.Grants, req.Ref)
	return nil
}

// mergeFacts returns the facts of the request. It keeps the NUMA affinity
// of the memdev record when the request has none.
func mergeFacts(old, req state.MemdevFacts) state.MemdevFacts {
	out := req
	if out.NUMAAffinity == nil {
		out.NUMAAffinity = old.NUMAAffinity
	}
	return out
}

// localGuard returns an error if the engine must not make a local grant on
// the serial. This is so when the serial's provenance is POOL or HELD, when
// a pool grant uses it, or when the kubelet plugin's guard refuses it.
func (e *Engine) localGuard(ctx context.Context, serial state.Serial) error {
	r := e.records()
	if p := r.ProvenanceOf(serial); p != nil && (p.State == state.ProvenancePool || p.State == state.ProvenanceHeld) {
		return fmt.Errorf("memdev %s is a pool device (%s): not used as a local memdev", serial.String(), p.State)
	}
	if m := r.Memdev(serial); m != nil && m.Source == state.SourcePool {
		return fmt.Errorf("memdev %s is a pool device: not used as a local memdev", serial.String())
	}
	if e.opts.LocalGuard != nil {
		return e.opts.LocalGuard(ctx, serial)
	}
	return nil
}

// realise makes the kernel objects of a JOURNALED or REALISING grant and
// records them. At the end the grant is REALISED.
func (e *Engine) realise(ctx context.Context, req *GrantRequest) error {
	memdev, err := e.memdevOf(ctx, req)
	if err != nil {
		return err
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		g := r.Grant(req.Ref)
		if g.State == state.GrantJournaled {
			if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantRealising, state.TriggerPrepare); err != nil {
				return err
			}
		}
		if m := r.Memdev(req.Serial); m != nil {
			m.Name = memdev
		}
		return nil
	}); err != nil {
		return err
	}
	switch {
	case req.Asked.Kind.Persistent():
		return e.realisePersistent(ctx, req, memdev)
	case req.Asked.Source == state.SourcePool:
		return e.realisePoolRam(ctx, req, memdev)
	case req.Asked.Kind.Shared():
		return e.realiseLocalShared(ctx, req, memdev)
	}
	return e.realiseLocal(ctx, req, memdev)
}

// memdevOf returns the name of the grant's memdev. A pool grant waits for
// its memdev to appear (Timeouts.Memdev). If the memdev is present, the
// grant waits for its driver (Timeouts.ProbeGrace), because a disabled
// memdev is enabled when its region is made. A local memdev must be
// present.
func (e *Engine) memdevOf(ctx context.Context, req *GrantRequest) (string, error) {
	serial := uint64(req.Serial)
	if req.Asked.Source != state.SourcePool {
		return e.k.FindMemdev(serial)
	}
	if found, err := e.k.FindMemdev(serial); err == nil {
		wctx, cancel := context.WithTimeout(ctx, e.opts.Timeouts.ProbeGrace)
		defer cancel()
		if n, err := e.k.WaitMemdev(wctx, serial, kernel.MemdevBound); err == nil {
			return n, nil
		}
		return found, nil
	}
	wctx, cancel := context.WithTimeout(ctx, e.opts.Timeouts.Memdev)
	defer cancel()
	return e.k.WaitMemdev(wctx, serial, kernel.MemdevBound)
}

// realised records what a grant got and makes the grant REALISED. The grant
// becomes a user of its dax device and node mount.
func (e *Engine) realised(ctx context.Context, req *GrantRequest, got state.Got, dev state.DevNumbers) error {
	return e.commit(ctx, func(r *state.Records) error {
		g := r.Grant(req.Ref)
		if g == nil {
			return fmt.Errorf("grant %s has no record", req.Ref)
		}
		bind, lend := g.Got.Bind, g.Got.Lend
		g.Got = got
		if got.Bind == nil {
			g.Got.Bind = bind
		}
		if got.Lend == nil {
			g.Got.Lend = lend
		}
		if got.Region != "" {
			if err := setIntentRegion(r, req.Ref, got.Region); err != nil {
				return err
			}
			reg := r.Region(got.Region)
			if reg == nil {
				return fmt.Errorf("region %s has no record", got.Region)
			}
			if got.Dax != "" {
				if err := addDaxUser(reg, got.Dax, req.Ref); err != nil {
					return err
				}
				if !dev.IsZero() {
					reg.DaxDevice(got.Dax).Dev = dev
				}
			}
		}
		if g.State == state.GrantRealised {
			return nil
		}
		return fsm.Apply(&state.GrantTable, &g.State, state.GrantRealised, state.TriggerPrepare)
	})
}

// addDaxUser adds a grant to the users of a region's dax device.
func addDaxUser(reg *state.Region, dax string, ref state.GrantRef) error {
	d := reg.DaxDevice(dax)
	if d == nil {
		return fmt.Errorf("%s has no record of %s", reg.Ref(), dax)
	}
	if slices.Contains(d.Users, ref) {
		return nil
	}
	if len(d.Users) > 0 && d.State != state.DaxUnbound {
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, d.State, state.TriggerPrepare); err != nil {
			return err
		}
	}
	d.Users = append(d.Users, ref)
	return nil
}

// rollback releases the grants of the claims of reqs that the store has
// (Policy ReleaseRollback). These are the grants of this Prepare and of
// earlier Prepares that did not finish. It returns the grants that it did
// not release. It keeps the grants of a prepared claim, that is, of a
// repeated Prepare that failed, and the grants whose lend it cannot revoke.
// It logs errors.
func (e *Engine) rollback(ctx context.Context, reqs []GrantRequest, failed state.GrantRef, why error) []state.Grant {
	r := e.records()
	var refs []state.GrantRef
	seen := map[state.GrantRef]bool{}
	add := func(ref state.GrantRef) {
		if !seen[ref] && r.Grant(ref) != nil {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	for i := range reqs {
		p := r.PreparationOf(reqs[i].Ref)
		if p != nil && p.Prepared() {
			continue
		}
		add(reqs[i].Ref)
		if p != nil {
			for _, res := range p.Results {
				if res.Grant != nil {
					add(*res.Grant)
				}
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}
	refs = localOrder(r, refs)
	// A container may still use the memory of a lend that is not revoked. The
	// claim's Unprepare revokes again before it releases such a grant.
	revoked, err := e.revokeLends(ctx, refs)
	if err != nil {
		klog.Errorf("engine: rollback: keeping the grants whose lends are not revoked: %v", err)
	}
	e.retryAllStale(ctx, state.TriggerPrepare)
	call := newReleaseCall(e, ReleaseRollback, revoked)
	call.reasons[failed] = why.Error()
	for _, group := range e.byMemdev(revoked) {
		if err := e.releaseGroup(ctx, group.serial, group.refs, call); err != nil {
			klog.Errorf("engine: rollback: %v", err)
		}
	}
	return e.grantsOf(refs)
}

// revokeLends revokes the NUMA nodes that the grants refs lend (Got.Lend,
// recorded before the lend) through Options.Revoke before their memory goes
// offline. It returns the grants without a lend to revoke or with a revoked
// one, and the errors of the others.
func (e *Engine) revokeLends(ctx context.Context, refs []state.GrantRef) ([]state.GrantRef, error) {
	if e.opts.Revoke == nil {
		return refs, nil
	}
	r := e.records()
	var revoked []state.GrantRef
	var errs []error
	for _, ref := range refs {
		g := r.Grant(ref)
		if g != nil && g.Got.Lend != nil && g.Got.Lend.NUMANode != nil {
			if err := e.opts.Revoke(ctx, ref, *g.Got.Lend); err != nil {
				errs = append(errs, fmt.Errorf("claim %s: %w", e.claimNameOf(ref), err))
				continue
			}
		}
		revoked = append(revoked, ref)
	}
	return revoked, errors.Join(errs...)
}

// RecordLend records the NUMA node that the realised grant ref of a
// companion claim lends, before the lend happens. One durable commit stores
// the node in the intent's lend and copies that lend to the grant's
// Got.Lend.
func (e *Engine) RecordLend(ctx context.Context, ref state.GrantRef, node int) error {
	return e.commit(ctx, func(r *state.Records) error {
		g := r.Grant(ref)
		if g == nil || g.Intent.Lend == nil {
			return fmt.Errorf("grant %s has no lend", ref)
		}
		g.Intent.Lend.NUMANode = state.NUMANodePtr(node)
		lend := *g.Intent.Lend
		g.Got.Lend = &lend
		return nil
	})
}

// numaSliceOf returns the dax device of the mode numa memory that grant g has
// of its own, online, or nil. It is a slice, or a Whole device (a pool grant)
// that has the grant as its only user. A Whole device with other users is
// shared: the pool release handles its memory.
func numaSliceOf(r *state.Records, g *state.Grant) *state.DaxDevice {
	reg := r.Region(g.Got.Region)
	if reg == nil || g.Asked.Mode != state.ModeNUMA || g.Got.Dax == "" {
		return nil
	}
	d := reg.DaxDevice(g.Got.Dax)
	if d == nil || d.State != state.DaxKmemOnline || !slices.Equal(d.Users, []state.GrantRef{g.Ref}) {
		return nil
	}
	return d
}

// verifyGrant returns an error if what a REALISED grant got differs from
// what the kernel has now. It checks the region on the memdev, that a slice
// grant has its dax device, the numbers of the dax device, for mode dax that
// device_dax has it, that the memory of a shared local memdev is zeroed, the
// size and region of the dax device (daxIsRecorded), for numa memory of its
// own that the kernel still has it online (sliceHolds), the filesystem of the
// block device at the node mount, for a writer that this filesystem is
// mounted read-write, and the lease bind of that mount. For a persistent
// grant without a node mount (mode block) it checks the block device against
// the region (blockError).
func (e *Engine) verifyGrant(g *state.Grant) error {
	if g.Got.Region == "" {
		return fmt.Errorf("grant %s has no region", g.Ref)
	}
	if err := e.regionOn(g.Got.Region, g.Serial); err != nil {
		return fmt.Errorf("grant %s: %w", g.Ref, err)
	}
	if g.Asked.Kind == state.KindLocal && g.Got.Dax == "" {
		return fmt.Errorf("grant %s: its slice is gone", g.Ref)
	}
	r := e.records()
	if dev := r.DaxDevOf(g); g.Got.Dax != "" && !dev.IsZero() {
		major, minor, err := e.k.DaxDevNumbers(g.Got.Dax)
		if err != nil || major != dev.Major || minor != dev.Minor {
			return fmt.Errorf("grant %s: %s is not the dax device %d:%d as prepared", g.Ref, g.Got.Dax, dev.Major, dev.Minor)
		}
		// The numbers and the node /dev/daxN.M stay after an unbind, but
		// the node opens only while device_dax is bound.
		if d := e.k.DaxDriver(g.Got.Dax); g.Asked.Mode == state.ModeDax && d != kernel.DriverDeviceDax {
			return fmt.Errorf("grant %s: %s is bound to %q, not %s", g.Ref, g.Got.Dax, d, kernel.DriverDeviceDax)
		}
	}
	if reg := r.Region(g.Got.Region); reg != nil && g.Asked.Kind == state.KindLocalShared && !reg.Zeroed {
		// The region was set up again, and its zeroing did not finish.
		return fmt.Errorf("grant %s: the memory of %s is not zeroed", g.Ref, g.Got.Dax)
	}
	if reg := r.Region(g.Got.Region); reg != nil && g.Got.Dax != "" {
		// A resize keeps the numbers of a dax device, so the device must
		// also have its recorded size and region.
		if d := reg.DaxDevice(g.Got.Dax); d != nil {
			if info, err := e.k.DaxDevice(g.Got.Dax); err != nil || !daxIsRecorded(g, d, &info) {
				return fmt.Errorf("grant %s: %s is not the dax device of %d bytes in %s as prepared", g.Ref, g.Got.Dax, d.Size, g.Got.Region)
			}
		}
	}
	if d := numaSliceOf(r, g); d != nil {
		if err := e.sliceHolds(g.Serial, g.Got.Region, d); err != nil {
			return fmt.Errorf("grant %s: %w", g.Ref, err)
		}
	}
	u := pmemGrantOf(r, g)
	if u.nodeMount == "" {
		return e.blockError(g)
	}
	node, err := e.k.Mounted(u.nodeMount)
	if err != nil || node == nil {
		return fmt.Errorf("grant %s: %s is not mounted", g.Ref, u.nodeMount)
	}
	if _, err := e.checkNodeMount(u.serial, u.blockDevice, u.devNum, u.access, u.fsType, node); err != nil {
		return fmt.Errorf("grant %s: %w", g.Ref, err)
	}
	if u.writer() && node.SuperReadOnly() {
		return fmt.Errorf("grant %s writes, but %w: %s", g.Ref, errReadOnlyMount, u.nodeMount)
	}
	if b := g.Got.Bind; b != nil && b.State == state.BindBound {
		mi, err := e.k.Mounted(b.Target)
		if err != nil || mi == nil {
			return fmt.Errorf("grant %s: its lease bind %s is not mounted", g.Ref, b.Target)
		}
		if err := checkExistingBind(&u, b.Target, mi, node, nil); err != nil {
			return fmt.Errorf("grant %s: %w", g.Ref, err)
		}
	}
	return nil
}
