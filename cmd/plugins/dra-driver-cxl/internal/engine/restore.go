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
	"slices"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/config"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// errForeignMount is the error for a node mount path where something other
// than the grants' node mount is mounted.
var errForeignMount = errors.New("something else is mounted at the node mount")

// errReadOnlyMount is the error for a writer whose node mount has a
// read-only superblock.
var errReadOnlyMount = errors.New("its node mount is read-only")

// restoreGrants mounts the node mounts of the realised grants of the
// prepared claims again. It finds each mount by the identity of its block
// device. It sets the superblock state and the read-only flags that the
// grants of the device derive. A grant whose node mount cannot be mounted
// again becomes REALISED_UNRESTORED, and its node mount becomes UNRESTORED.
// An unrestored grant that verifies again becomes REALISED. It does not
// verify while its node mount is not as the grant needs it (keepUnverified).
func (e *Engine) restoreGrants(ctx context.Context, why map[state.GrantRef]error) error {
	r := e.records()
	serials := map[state.Serial]bool{}
	for i := range r.Grants {
		g := &r.Grants[i]
		if !e.owns(g.Asked.Source) {
			continue
		}
		if p := r.PreparationOf(g.Ref); p != nil && p.Prepared() && p.State != state.PreparationUnpreparing && prepared(g) {
			serials[g.Serial] = true
		}
	}
	for _, serial := range slices.Sorted(maps.Keys(serials)) {
		if err := e.restoreGrantsOf(ctx, serial, why); err != nil {
			return err
		}
	}
	return nil
}

// restoreGrantsOf restores the node mounts of the realised grants of the
// memdev with the serial (restoreSerial) and records what it found. It adds
// the reasons to why.
func (e *Engine) restoreGrantsOf(ctx context.Context, serial state.Serial, why map[state.GrantRef]error) error {
	rs := e.restoreSerial(serial, why)
	if len(rs.failed) == 0 && len(rs.restored) == 0 && len(rs.unverified) == 0 && len(rs.loops) == 0 && len(rs.bad) == 0 {
		return nil
	}
	return e.commit(ctx, func(r *state.Records) error {
		restored(r, rs.loops)
		if err := unrestored(r, rs.failed, rs.restored, e.owns); err != nil {
			return err
		}
		for _, ref := range rs.unverified {
			// The grant stays unrestored, but its node mount is mounted.
			// The record says so, and the release of its grants then
			// unmounts it.
			if err := mountRestored(r, r.Grant(ref), rs.restored); err != nil {
				return err
			}
		}
		return badBlocks(r, rs.bad)
	})
}

// blockError returns why a grant of a persistent memdev does not verify,
// which is when its block device is not the block device of the fsdax
// namespace of its region now. It returns nil for any other grant.
func (e *Engine) blockError(g *state.Grant) error {
	if !blockChecked(g) {
		return nil
	}
	return e.checkBlockDevice(g)
}

// restoredSerial holds what the restore of the realised grants of a memdev
// found. The field failed has the grants whose node mount is not mounted
// again, with the reasons. The field restored has the unrestored grants that
// verify again. The field unverified has the grants that stay unrestored,
// although the device of their node mount is mounted (keepUnverified). The
// field loops has the loop devices of the cached node mounts now, by node
// mount. The field bad has the grants of a memdev whose block device is not
// the one of its region now, with the reasons.
type restoredSerial struct {
	failed     map[state.GrantRef]error
	restored   []state.GrantRef
	unverified []state.GrantRef
	loops      map[string]string
	bad        map[state.GrantRef]error
}

// restoreSerial restores the node mounts of the realised grants of the
// memdev with the serial and returns what it found. It also adds the
// reasons for the grants that stay unrestored to why.
func (e *Engine) restoreSerial(serial state.Serial, why map[state.GrantRef]error) restoredSerial {
	grants := e.preparedPmemGrants(serial)
	writer := e.hasWriter(grants) || e.hasWriter(e.unpreparingPmemGrants(serial))
	badWhy := map[state.GrantRef]error{}
	var rs restoredSerial
	rs.bad = e.checkBlocks(serial, badWhy)
	byMount, stale := e.restoreMounts(grants, writer, rs.bad)
	for ref, err := range stale {
		// The other users of a node mount that is the region's block device
		// now stay unrestored like the grants of a changed block device.
		if rs.bad == nil {
			rs.bad = map[state.GrantRef]error{}
		}
		rs.bad[ref], badWhy[ref] = err, err
	}
	rs.failed, rs.restored = e.classifyRestored(serial, byMount, why)
	for ref, err := range badWhy {
		why[ref] = err
	}
	for ref := range rs.bad {
		rs.restored = slices.DeleteFunc(rs.restored, func(r state.GrantRef) bool { return r == ref })
		if _, ok := rs.failed[ref]; ok {
			// Its node mount is not mounted again, so the grant becomes
			// UNRESTORED with the mount.
			rs.failed[ref] = rs.bad[ref]
			delete(rs.bad, ref)
		}
	}
	rs.restored, rs.unverified = e.keepUnverified(rs.restored, why)
	// Only the grants of the region's block device now derive its flags. A
	// grant that stays unrestored on its node mount does not.
	current := slices.DeleteFunc(slices.Clone(grants), func(u pmemGrant) bool {
		return badWhy[u.ref] != nil || e.currentError(u) != nil || slices.Contains(rs.unverified, u.ref)
	})
	if dev := firstBlockDevice(current); dev != "" {
		writer = e.hasWriter(current) || e.hasWriter(e.unpreparingPmemGrants(serial))
		e.restoreFlags(serial, dev, current, writer, byMount)
	}
	rs.loops = map[string]string{}
	for _, u := range grants {
		if rm, ok := byMount[u.nodeMount]; ok && rm.err == nil && rm.loop != u.loop && u.access == api.AccessCached {
			klog.Infof("engine: %s memdev %s: %s is on %s now, not %s", u.source, serial.String(), u.nodeMount, rm.loop, u.loop)
			rs.loops[u.nodeMount] = rm.loop
		}
	}
	return rs
}

// blockChecked tells whether a start verifies the grant's block device
// against its region. It does for every grant of a local persistent memdev
// and for a pool grant of mode block. It verifies a pool grant of mode fs
// by its node mount instead.
func blockChecked(g *state.Grant) bool {
	if !g.Asked.Kind.Persistent() || g.Got.BlockDevice == nil {
		return false
	}
	return g.Asked.Source == state.SourceLocal || g.Asked.Mode == state.ModeBlock
}

// checkBlocks returns the realised and unrestored grants of prepared claims
// of the persistent memdev with the serial whose block device is not the
// block device of the fsdax namespace of its region now. It checks each
// grant by its own record, because grants of one memdev may record
// different block devices after a namespace was replaced. It checks only
// grants whose block device a start verifies (blockChecked). These grants
// have no CDI device afterwards. The function adds the reasons to why.
func (e *Engine) checkBlocks(serial state.Serial, why map[state.GrantRef]error) map[state.GrantRef]error {
	r := e.records()
	var bad map[state.GrantRef]error
	var logged []string
	for i := range r.Grants {
		g := &r.Grants[i]
		p := r.PreparationOf(g.Ref)
		if g.Serial != serial || !blockChecked(g) || !prepared(g) ||
			p == nil || (p.State != state.PreparationPrepared && p.State != state.PreparationUnrestored) {
			continue
		}
		err := e.checkBlockDevice(g)
		if err == nil {
			continue
		}
		if !slices.Contains(logged, err.Error()) {
			// Grants of the same block device have the same error.
			klog.Errorf("engine: %s (%s): %v", memdevText(g.Asked.Source, serial), e.memdevName(serial), err)
			logged = append(logged, err.Error())
		}
		if bad == nil {
			bad = map[state.GrantRef]error{}
		}
		why[g.Ref], bad[g.Ref] = err, err
	}
	return bad
}

// badBlocks records the grants in bad, whose block device changed, as
// REALISED_UNRESTORED and their preparations as PREPARED_UNRESTORED. Their
// node mounts stay as they are, and the release of the grants releases
// them.
func badBlocks(r *state.Records, bad map[state.GrantRef]error) error {
	for ref := range bad {
		g := r.Grant(ref)
		if g == nil {
			continue
		}
		if g.State == state.GrantRealised {
			if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantUnrestored, state.TriggerRecover); err != nil {
				return err
			}
		}
		if err := preparationUnrestored(r, ref); err != nil {
			return err
		}
	}
	return nil
}

// preparationUnrestored records the PREPARED or PREPARED_UNRESTORED
// preparation of a grant that the recovery did not restore as
// PREPARED_UNRESTORED.
func preparationUnrestored(r *state.Records, ref state.GrantRef) error {
	if p := r.PreparationOf(ref); p != nil && (p.State == state.PreparationPrepared || p.State == state.PreparationUnrestored) {
		return fsm.Apply(&state.PreparationTable, &p.State, state.PreparationUnrestored, state.TriggerRecover)
	}
	return nil
}

// restored records in the node mounts the loop devices of the cached mounts
// that are on another loop device now. The map loops has the new loop
// devices by node mount path.
func restored(r *state.Records, loops map[string]string) {
	for i := range r.Regions {
		for j := range r.Regions[i].Mounts {
			if m := &r.Regions[i].Mounts[j]; loops[m.Path] != "" {
				m.Loop = loops[m.Path]
			}
		}
	}
}

// preparedPmemGrants returns the grants of the memdev with the serial that
// belong to PREPARED and PREPARED_UNRESTORED preparations. A start restores
// these grants. The function skips the grants of cut Prepares and the
// grants that are being unprepared.
func (e *Engine) preparedPmemGrants(serial state.Serial) []pmemGrant {
	r := e.records()
	var out []pmemGrant
	for _, u := range pmemGrants(r, serial) {
		if p := r.PreparationOf(u.ref); p != nil && (p.State == state.PreparationPrepared || p.State == state.PreparationUnrestored) {
			out = append(out, u)
		}
	}
	return out
}

// unpreparingPmemGrants returns the grants of the memdev with the serial
// that belong to claims whose Unprepare did not finish (UNPREPARING) and
// that still use their node mount. A start leaves these grants as they are.
// A writer among them keeps the device read-write until the kubelet retries
// the Unprepare.
func (e *Engine) unpreparingPmemGrants(serial state.Serial) []pmemGrant {
	r := e.records()
	if m := r.Memdev(serial); m == nil {
		return nil
	}
	var out []pmemGrant
	for _, u := range pmemGrants(r, serial) {
		if p := r.PreparationOf(u.ref); p != nil && p.State == state.PreparationUnpreparing {
			out = append(out, u)
		}
	}
	return out
}

// restoreMounts restores the node mount of each of the grants. It returns,
// by node mount, why a mount is not mounted afterwards. It does not log the
// error of a node mount whose grants are all on a changed block device
// (bad), because the block device's own error is logged.
//
// Users of one node mount may record different block devices, because the
// path names a memdev and not a device. The function restores a node mount
// by the first user whose block device is the region's now, and verifies the
// mount against that user. It returns the other users of such a node mount
// with the reasons, and they stay unrestored. If no user matches, the first
// user decides, so a mount that is not the region's device is not ours.
func (e *Engine) restoreMounts(grants []pmemGrant, writer bool, bad map[state.GrantRef]error) (map[string]restoredMount, map[state.GrantRef]error) {
	byMount := map[string]restoredMount{}
	var stale map[state.GrantRef]error
	for _, mnt := range nodeMounts(grants) {
		users := slices.DeleteFunc(slices.Clone(grants), func(u pmemGrant) bool { return u.nodeMount != mnt })
		i, others := e.matchingUser(users, bad)
		for ref, err := range others {
			if stale == nil {
				stale = map[state.GrantRef]error{}
			}
			stale[ref] = err
		}
		loop, err := e.restoreNodeMount(&users[i], writer, nodeMounts(grants))
		quiet := !slices.ContainsFunc(users, func(u pmemGrant) bool { return bad[u.ref] == nil && others[u.ref] == nil })
		switch {
		case err != nil && errors.Is(err, errForeignMount):
			klog.Errorf("engine: %v: it is never used or unmounted by the driver", err)
		case err != nil && !quiet:
			klog.Errorf("engine: claim %s: %v", e.claimNameOf(users[i].ref), err)
		}
		byMount[mnt] = restoredMount{loop: loop, err: err}
	}
	return byMount, stale
}

// matchingUser returns the index of the first of the users of a node mount
// whose block device is the region's now, and the other users with the
// reasons. The map bad has the grants that checkBlocks found. It returns 0
// and no other users if the node mount has one user or no user matches.
func (e *Engine) matchingUser(users []pmemGrant, bad map[state.GrantRef]error) (int, map[state.GrantRef]error) {
	if len(users) < 2 {
		return 0, nil
	}
	errs := make([]error, len(users))
	for i, u := range users {
		if errs[i] = bad[u.ref]; errs[i] == nil {
			errs[i] = e.checkGrantBlockDevice(u.ref)
		}
	}
	i := slices.IndexFunc(errs, func(err error) bool { return err == nil })
	if i < 0 {
		return 0, nil
	}
	others := map[state.GrantRef]error{}
	for j, err := range errs {
		if err != nil && bad[users[j].ref] == nil {
			others[users[j].ref] = err
		}
	}
	return i, others
}

// checkRestoredMount checks the mount mi that a start finds at the node
// mount of the grant u. It returns the loop device of a cached mount and
// whether the mount verifies. It returns an error that wraps
// errForeignMount when the mount is not the grants' device. If the mount is
// the grants' device but has other options or another type, or is a bind of
// a subdirectory, or if the function cannot tell the device, it logs the
// problem and leaves the mount to the grants as it is. The release of the
// grants unmounts a mount of the whole filesystem of their type, and fails
// with the reason for any other mount (isOwnMount).
func (e *Engine) checkRestoredMount(u *pmemGrant, mi *kernel.MountInfo) (string, bool, error) {
	ok, err := e.isDeviceMount(mi, u.blockDevice, u.devNum, u.access)
	if err == nil && !ok {
		_, cerr := e.checkNodeMount(u.serial, u.blockDevice, u.devNum, u.access, u.fsType, mi)
		return "", false, fmt.Errorf("%w: %w", errForeignMount, cerr)
	}
	loop := ""
	if err == nil {
		loop, err = e.checkNodeMount(u.serial, u.blockDevice, u.devNum, u.access, u.fsType, mi)
	}
	if err != nil {
		klog.Errorf("engine: claim %s: %v", e.claimNameOf(u.ref), err)
		if u.access == api.AccessCached {
			loop = mi.Source
		}
		return loop, false, nil
	}
	return loop, true, nil
}

// restoredMount is the result of the restore of a node mount. It has the
// mount's loop device now (for a cached mount), or the error that leaves
// its grants unrestored.
type restoredMount struct {
	loop string
	err  error
}

// classifyRestored uses the results byMount to sort the grants of prepared
// claims of the memdev with the serial. It returns the realised grants whose
// node mount was not restored, with the reasons, and the unrestored grants
// whose node mount is mounted again or that have none and whose block device
// is checked (blockChecked). It also adds the reasons for the
// grants that stay unrestored to why. It skips the grants of a Prepare that
// did not finish (PrepareUnfinished), so they stay REALISED and the start
// releases them (releaseCut). It sorts the grants of an UNPREPARING claim
// with the others, because they still use the node mount.
func (e *Engine) classifyRestored(serial state.Serial, byMount map[string]restoredMount, why map[state.GrantRef]error) (map[state.GrantRef]error, []state.GrantRef) {
	failed := map[state.GrantRef]error{}
	var restored []state.GrantRef
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		path := mountPathOf(r, g)
		if g.Serial != serial || !prepared(g) || r.PrepareUnfinished(g) {
			continue
		}
		if path == "" {
			// A grant without a node mount verifies by its block device.
			// restoreSerial leaves unrestored the grants that checkBlocks
			// found bad.
			if g.State == state.GrantUnrestored && blockChecked(g) {
				restored = append(restored, g.Ref)
			}
			continue
		}
		rm, ok := byMount[path]
		err := rm.err
		if ok && err != nil {
			why[g.Ref] = err
		}
		switch {
		case !ok:
		case err != nil && g.State == state.GrantRealised:
			failed[g.Ref] = err
		case errors.Is(err, errForeignMount) && g.State == state.GrantUnrestored && !foreignRecorded(r, g):
			// An earlier start left the grant unrestored, and now
			// something else is mounted at its node mount.
			failed[g.Ref] = err
		case err == nil && g.State == state.GrantUnrestored:
			restored = append(restored, g.Ref)
		}
	}
	return failed, restored
}

// keepUnverified returns the grants of restored, the unrestored grants whose
// node mount is there or that have none, in two lists. The second list has
// the grants whose node mount does not verify (checkRemounted). These grants
// stay unrestored, as a repeated Prepare leaves them, and the function adds
// the reasons to why. The first list has the other grants.
func (e *Engine) keepUnverified(restored []state.GrantRef, why map[state.GrantRef]error) ([]state.GrantRef, []state.GrantRef) {
	var verified, unverified []state.GrantRef
	r := e.records()
	for _, ref := range restored {
		if err := e.checkRemounted(r, r.Grant(ref)); err != nil {
			why[ref] = err
			unverified = append(unverified, ref)
			continue
		}
		verified = append(verified, ref)
	}
	return verified, unverified
}

// checkRemounted returns an error if the node mount of the grant g is not the
// mount that the grant needs: a mount that checkNodeMount accepts, and for a
// writer one with a read-write superblock. The kernel may have refused the
// remount, and a start leaves a mount of the grant's device with another type
// or other options as it is. The function returns nil for a grant without a
// node mount.
func (e *Engine) checkRemounted(r *state.Records, g *state.Grant) error {
	u := pmemGrantOf(r, g)
	if u.nodeMount == "" {
		return nil
	}
	mi, err := e.k.Mounted(u.nodeMount)
	if err == nil && mi == nil {
		err = fmt.Errorf("%s is not mounted", u.nodeMount)
	}
	if err == nil {
		_, err = e.checkNodeMount(u.serial, u.blockDevice, u.devNum, u.access, u.fsType, mi)
	}
	if err != nil {
		return fmt.Errorf("grant %s: %w", g.Ref, err)
	}
	if u.writer() && mi.SuperReadOnly() {
		return fmt.Errorf("grant %s writes, but %w: %s", g.Ref, errReadOnlyMount, u.nodeMount)
	}
	return nil
}

// restoreFlags sets the read-only flags of the block device dev and of the
// loop devices of the grants' node mounts as the grants derive them. It
// leaves alone the node mounts that were not restored (byMount), because the
// mount there may be a foreign one, and the loop device of a foreign mount is
// not ours. It logs errors, and the next Prepare or release of the device
// tries again.
func (e *Engine) restoreFlags(serial state.Serial, dev string, grants []pmemGrant, writer bool, byMount map[string]restoredMount) {
	source := grants[0].source
	var loops []string
	for _, mnt := range ownNodeMounts(grants) {
		if byMount[mnt].err != nil {
			continue
		}
		if mi, err := e.k.Mounted(mnt); err == nil && mi != nil && e.loopOf(mi) != "" && !config.FSTypeReadOnly(mi.FSType) {
			loops = append(loops, e.loopOf(mi))
		}
	}
	var errs []error
	if writer {
		errs = append(errs, e.setReadOnly(source, serial, dev, false))
		for _, l := range loops {
			errs = append(errs, e.setReadOnly(source, serial, l, false))
		}
	} else {
		for _, l := range loops {
			errs = append(errs, e.setReadOnly(source, serial, l, true))
		}
		errs = append(errs, e.setReadOnly(source, serial, dev, true))
	}
	if err := errors.Join(errs...); err != nil {
		klog.Errorf("engine: %v", err)
	}
}

// restoreNodeMount returns the loop device of the grant's node mount. If the
// mount is missing and the block device is the one that the Prepare used,
// it mounts the node mount again. Otherwise it checks the mount that is
// there. It makes an existing superblock read-write for a writer of the
// device, and read-only without one. It logs a failure of that. The list
// explained has the node mounts of the device's grants. It does not look at
// or mount a node mount whose record is FOREIGN, even if the foreign mount is
// gone, because the record ends with the Unprepare of its grants. It returns
// an error that wraps errForeignMount.
func (e *Engine) restoreNodeMount(u *pmemGrant, writer bool, explained []string) (string, error) {
	if u.foreign {
		return "", fmt.Errorf("%w: %s is recorded as foreign until its grants are released", errForeignMount, u.nodeMount)
	}
	mi, err := e.k.Mounted(u.nodeMount)
	if err != nil {
		return "", err
	}
	if mi == nil {
		klog.Infof("engine: %s memdev %s: %s is not mounted, mounting it again", u.source, u.serial.String(), u.nodeMount)
		if err := e.checkGrantBlockDevice(u.ref); err != nil {
			e.removeMountDir(u.nodeMount)
			return "", fmt.Errorf("not restoring %s: %w", u.nodeMount, err)
		}
		return e.mountNode(u.source, u.serial, u.blockDevice, u.access, u.fsType, u.nodeMount, writer, explained)
	}
	loop, verified, err := e.checkRestoredMount(u, mi)
	if err != nil || !verified {
		return loop, err
	}
	switch {
	case writer && mi.SuperReadOnly() && config.FSTypeRemountable(mi.FSType):
		err = e.remountReadWrite(u.source, u.serial, u.blockDevice, loop, u.nodeMount, explained)
	case writer && mi.SuperReadOnly():
		err = fmt.Errorf("memdev %s: %s is mounted read-only and cannot be remounted read-write (%s)", u.serial.String(), u.nodeMount, mi.FSType)
	case !writer && !mi.SuperReadOnly():
		err = e.remountReadOnly(u.source, u.serial, u.blockDevice, loop, u.nodeMount)
	}
	if err != nil {
		klog.Errorf("engine: %v", err)
	}
	return loop, nil
}

// verifying returns the users of a node mount that are not in stale, the
// unrestored grants that do not verify.
func verifying(users []state.GrantRef, stale map[state.GrantRef]bool) []state.GrantRef {
	return slices.DeleteFunc(slices.Clone(users), func(ref state.GrantRef) bool { return stale[ref] })
}

// unrestored records the grants in failed, which did not verify, as
// REALISED_UNRESTORED. Their node mounts become UNRESTORED, or FOREIGN when
// something else is mounted there. Their preparations become
// PREPARED_UNRESTORED. It records the grants in restored, which verify
// again, as REALISED. The PREPARED_UNRESTORED preparations of the sources
// that owns accepts become PREPARED when every grant of the preparation is
// REALISED.
func unrestored(r *state.Records, failed map[state.GrantRef]error, restored []state.GrantRef, owns func(state.Source) bool) error {
	for ref, why := range failed {
		if err := grantUnrestored(r, ref, why); err != nil {
			return err
		}
	}
	for _, ref := range restored {
		if err := grantRestored(r, ref, restored); err != nil {
			return err
		}
	}
	for i := range r.Preparations {
		p := &r.Preparations[i]
		if p.State != state.PreparationUnrestored || !owns(preparationSource(p)) || !r.AllRealised(p) {
			continue
		}
		if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationPrepared, state.TriggerRecover); err != nil {
			return err
		}
	}
	return nil
}

// foreignRecorded tells whether the record of the grant's node mount is
// FOREIGN.
func foreignRecorded(r *state.Records, g *state.Grant) bool {
	m := r.MountOf(g)
	return m != nil && m.State == state.MountForeign
}

// grantUnrestored records a grant whose node mount was not restored. The
// error why tells the reason. A grant that is unrestored already keeps its
// state, and its node mount can become FOREIGN.
func grantUnrestored(r *state.Records, ref state.GrantRef, why error) error {
	g := r.Grant(ref)
	if g.State != state.GrantUnrestored {
		if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantUnrestored, state.TriggerRecover); err != nil {
			return err
		}
	}
	if reg := r.Region(g.Got.Region); reg != nil && g.Got.Mount != "" {
		to := state.MountUnrestored
		if errors.Is(why, errForeignMount) {
			to = state.MountForeign
		}
		if m := reg.Mount(g.Got.Mount); m != nil && m.State != to && m.State != state.MountForeign {
			if err := fsm.Apply(&state.MountTable, &m.State, to, state.TriggerRecover); err != nil {
				return err
			}
		}
	}
	return preparationUnrestored(r, ref)
}

// grantRestored records an unrestored grant whose node mount is mounted
// again.
func grantRestored(r *state.Records, ref state.GrantRef, restored []state.GrantRef) error {
	g := r.Grant(ref)
	if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantRealised, state.TriggerRecover); err != nil {
		return err
	}
	return mountRestored(r, g, restored)
}

// mountRestored records the UNRESTORED node mount of the grant g as mounted
// again. The record becomes MOUNTED_RW if a user of the mount writes
// (mountWriter), and MOUNTED_RO otherwise.
func mountRestored(r *state.Records, g *state.Grant, restored []state.GrantRef) error {
	reg := r.Region(g.Got.Region)
	if reg == nil || g.Got.Mount == "" {
		return nil
	}
	m := reg.Mount(g.Got.Mount)
	if m == nil || m.State != state.MountUnrestored {
		return nil
	}
	want := state.MountedRO
	if mountWriter(r, m, restored) {
		want = state.MountedRW
	}
	return fsm.Apply(&state.MountTable, &m.State, want, state.TriggerRecover)
}

// mountWriter tells whether a user of the node mount writes. An unrestored
// user does not count, because its block device may be a replaced one, unless
// it is in restored, the grants that verify and become REALISED.
func mountWriter(r *state.Records, m *state.Mount, restored []state.GrantRef) bool {
	for _, ref := range m.Users {
		g := r.Grant(ref)
		if g != nil && !g.Asked.ReadOnly && (g.State != state.GrantUnrestored || slices.Contains(restored, ref)) {
			return true
		}
	}
	return false
}

// restoreGrant mounts the node mount of a REALISED_UNRESTORED grant again
// for a repeated Prepare of its claim, and makes the grant REALISED. If it
// returns an error, the error tells why the grant stays unrestored.
func (e *Engine) restoreGrant(ctx context.Context, req *GrantRequest) error {
	if err := e.blockError(e.records().Grant(req.Ref)); err != nil {
		// The grants of a device whose block device changed stay
		// unrestored.
		return err
	}
	return e.remountGrant(ctx, req)
}

// remountGrant mounts the node mount of a REALISED_UNRESTORED grant again
// and makes the grant REALISED (restoreGrant), together with the other
// grants of the node mount that verify. It binds the lease binds of the
// companions among them again before (keepUnrestored), and a companion whose
// bind fails stays unrestored. It binds the lease bind of the grant of req
// again, verifies the grant and makes the block device of a writer of mode
// block read-write (holdWritable) before the commit. A grant that does not
// verify, such as one without its lease bind or a writer whose node mount
// stays read-only, stays unrestored, and the function returns the error. It
// still records the node mount as it is mounted, so the release of its
// grants unmounts it.
func (e *Engine) remountGrant(ctx context.Context, req *GrantRequest) error {
	g := e.records().Grant(req.Ref)
	grants := e.preparedPmemGrants(g.Serial)
	i := slices.IndexFunc(grants, func(u pmemGrant) bool { return u.ref == g.Ref })
	if i < 0 || grants[i].nodeMount == "" {
		if err := e.verifyGrant(g); err != nil {
			return err
		}
	}
	loop := ""
	if i >= 0 && grants[i].nodeMount != "" {
		l, err := e.restoreNodeMount(&grants[i], e.hasWriter(grants), nodeMounts(grants))
		if err != nil {
			return fmt.Errorf("memdev %s: its node mount %s is not mounted and cannot be restored: %w",
				g.Serial.String(), grants[i].nodeMount, err)
		}
		loop = l
	}
	stale := e.unverifiedUsers(g.Serial, req.Ref)
	if i >= 0 && grants[i].nodeMount != "" {
		stale = e.keepUnrestored(g.Serial, grants[i].nodeMount, req.Ref)
	}
	// The Prepare promises a lease bind, so it fails without one.
	bound, verr := false, error(nil)
	if b := g.Got.Bind; b != nil && b.State == state.BindBound {
		bound, verr = e.bindAgain(e.records(), g)
	}
	if verr == nil {
		verr = e.verifyGrant(g)
	}
	if verr == nil {
		verr = e.holdWritable(g)
	}
	if errors.Is(verr, errReadOnlyMount) {
		// The record of the node mount must not say that it is read-write.
		stale[req.Ref] = true
	}
	err := e.commit(ctx, func(r *state.Records) error {
		g := r.Grant(req.Ref)
		if verr == nil {
			if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantRealised, state.TriggerPrepare); err != nil {
				return err
			}
		}
		if bound {
			if err := fsm.Apply(&state.BindTable, &g.Got.Bind.State, state.BindBound, state.TriggerPrepare); err != nil {
				return err
			}
		}
		reg := r.Region(g.Got.Region)
		if reg == nil || g.Got.Mount == "" {
			return nil
		}
		m := reg.Mount(g.Got.Mount)
		if m == nil {
			return nil
		}
		if loop != "" {
			m.Loop = loop
		}
		want := state.MountedRO
		if mountWriter(r, m, verifying(m.Users, stale)) {
			want = state.MountedRW
		}
		if m.State == state.MountUnrestored || m.State == state.MountedRO && want == state.MountedRW {
			if err := fsm.Apply(&state.MountTable, &m.State, want, state.TriggerPrepare); err != nil {
				return err
			}
		}
		return remountedUsers(r, m, req.Ref, stale)
	})
	if verr != nil {
		return verr
	}
	return err
}
