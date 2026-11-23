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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/config"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// bindGrant binds the node mount of a mode fs companion grant at its bind
// target, or finds it bound there already. It checks the target first.
func (e *Engine) bindGrant(ctx context.Context, req *GrantRequest, u pmemGrant) error {
	if err := e.checkBindTarget(req.BindTarget); err != nil {
		return fmt.Errorf("grant %s: %w", req.Ref, err)
	}
	found, err := e.bindLease(&u, req.BindTarget, func(target string) bool { return e.bindUsed(target, req.Ref) })
	if err != nil {
		return err
	}
	what := "grant " + req.Ref.String()
	if req.Lend != nil {
		what = "lease " + req.Lend.Lease
	}
	if found {
		klog.Infof("engine: %s: %s is bound at %s already", what, u.nodeMount, req.BindTarget)
	} else {
		klog.Infof("engine: %s: bound %s at %s", what, u.nodeMount, req.BindTarget)
	}
	return nil
}

// checkBindTarget returns an error unless the target of a lease bind is
// <LeaseFsRoot>/<lease claim>/<name> with a valid name. A start sweeps only
// the binds there (sweepBinds), so an engine without LeaseFsRoot makes none.
func (e *Engine) checkBindTarget(target string) error {
	root := e.opts.LeaseFsRoot
	switch name := filepath.Base(target); {
	case !api.ValidName(name):
		return fmt.Errorf("invalid name %q", name)
	case root == "":
		return fmt.Errorf("the lease bind %s: no directory for lease binds is set", target)
	case filepath.Dir(filepath.Dir(target)) != filepath.Clean(root):
		return fmt.Errorf("the lease bind %s is not in a directory of a lease claim in %s", target, root)
	}
	return nil
}

// BindError is the error of the lease bind of a mode fs companion grant.
// The error comes from the bind itself or from the earlier check of its
// target in Prepare.
type BindError struct {
	Err error
}

// Error returns the message of the bind error.
func (e *BindError) Error() string {
	return e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *BindError) Unwrap() error {
	return e.Err
}

// bindUsed tells whether a prepared grant other than except has the lease
// bind target.
func (e *Engine) bindUsed(target string, except state.GrantRef) bool {
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Ref != except && g.Got.Bind != nil && g.Got.Bind.Target == target && prepared(g) {
			return true
		}
	}
	return false
}

// bindLease binds the node mount of a mode fs grant at target. It reports
// whether the bind was there already. A read-only bind of a writable type is
// a clone with the read-only attribute. Other binds use MS_BIND. So the bind
// and its propagated copies have the flags of the node mount.  The bind must
// mount the root of the node mount, with the same type and with the flags ro
// (rw for a grant that writes), nosuid and nodev. The function unmounts a
// new bind that lacks them. It neither uses nor unmounts another mount at
// the target, or a mount that otherBind says is the bind of another prepared
// grant. It makes no bind at such a target either, so an unmounted bind of
// another grant is not redirected. The check of the target and the bind run
// under the engine lock, so two grants that name one target cannot both pass
// the check. It records a new bind as stale when the
// bind fails the check and cannot be unmounted.
func (e *Engine) bindLease(u *pmemGrant, target string, otherBind func(string) bool) (bool, error) {
	s := u.serial.String()
	node, err := e.k.Mounted(u.nodeMount)
	switch {
	case err != nil:
		return false, err
	case node == nil:
		return false, fmt.Errorf("memdev %s: %s is not mounted", s, u.nodeMount)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return false, err
	}
	found, binding := false, false
	err = e.locked(func() error {
		mi, err := e.k.Mounted(target)
		switch {
		case err != nil:
			return err
		case mi != nil:
			found = true
			return checkExistingBind(u, target, mi, node, otherBind)
		case otherBind != nil && otherBind(target):
			return fmt.Errorf("memdev %s: %s is the bind of another lease", s, target)
		}
		binding = true
		if u.readOnly && !config.FSTypeReadOnly(node.FSType) {
			return e.k.BindReadOnly(u.nodeMount, target)
		}
		return e.k.Mount(u.nodeMount, target, "", syscall.MS_BIND, "")
	})
	if found || (err != nil && !binding) {
		return found, err
	}
	if err != nil {
		e.removeMountDir(target)
		return false, fmt.Errorf("memdev %s: binding %s at %s: %w", s, u.nodeMount, target, err)
	}
	return false, e.verifyBind(u, target, node)
}

// checkExistingBind returns an error unless the mount mi at target is the
// lease bind of the grant's node mount node and of no other prepared grant
// (otherBind).
func checkExistingBind(u *pmemGrant, target string, mi, node *kernel.MountInfo, otherBind func(string) bool) error {
	s := u.serial.String()
	switch {
	case !isLeaseBind(mi, node, u.readOnly):
		return fmt.Errorf("memdev %s: %s is a %s mount of %s, not of %s", s, target, mi.FSType, mi.Source, u.nodeMount)
	case otherBind != nil && otherBind(target):
		return fmt.Errorf("memdev %s: %s is the bind of another lease", s, target)
	}
	return nil
}

// verifyBind returns an error when the new bind at target is not the lease
// bind of the grant's node mount node. Then it unmounts the bind, or
// records it as stale when the unmount fails.
func (e *Engine) verifyBind(u *pmemGrant, target string, node *kernel.MountInfo) error {
	s := u.serial.String()
	mi, err := e.k.Mounted(target)
	if err == nil && (mi == nil || !isLeaseBind(mi, node, u.readOnly)) {
		err = fmt.Errorf("memdev %s: the bind of %s at %s is not a %s nosuid nodev %s mount", s, u.nodeMount, target, kernel.RoWord(u.readOnly), node.FSType)
	}
	if err == nil {
		return nil
	}
	if uerr := e.locked(func() error { return e.k.Unmount(target) }); uerr != nil {
		klog.Errorf("engine: %s memdev %s: unmounting %s: %v; trying again at the next release", u.source, s, target, uerr)
		e.addStale(u.serial, target)
	} else {
		e.removeMountDir(target)
	}
	return err
}

// isLeaseBind tells whether mi is a bind of the node mount node with the
// flags of a lease bind: ro or rw as readOnly says, nosuid and nodev. A bind
// has the superblock of its node mount, so it has the same device numbers
// (an anonymous number too), and a mount of another number is the
// filesystem of a device that a replacement took the name of.
func isLeaseBind(mi, node *kernel.MountInfo, readOnly bool) bool {
	if mi.FSType != node.FSType || mi.Source != node.Source || mi.Root != node.Root || mi.DevNum != node.DevNum {
		return false
	}
	return hasLeaseFlags(mi, readOnly)
}

// hasLeaseFlags tells whether mi has the flags of a lease bind: ro or rw as
// readOnly says, nosuid and nodev.
func hasLeaseFlags(mi *kernel.MountInfo, readOnly bool) bool {
	for _, f := range []string{roWord(readOnly), "nosuid", "nodev"} {
		if !slices.Contains(mi.MountFlags, f) {
			return false
		}
	}
	return true
}

// bindMatcher returns the test for the mounts that unbind may unmount at the
// lease bind target of a grant: a lease bind of the grant's node mount. When
// the node mount is not mounted, it is a mount of a type that mode fs mounts,
// on a block device, with the flags of a lease bind.
func (e *Engine) bindMatcher(u *pmemGrant) (func(*kernel.MountInfo) bool, error) {
	var node *kernel.MountInfo
	if u.nodeMount != "" {
		var err error
		if node, err = e.k.Mounted(u.nodeMount); err != nil {
			return nil, err
		}
	}
	return func(mi *kernel.MountInfo) bool {
		if node != nil {
			return isLeaseBind(mi, node, u.readOnly)
		}
		return e.leaseBindType(mi) && hasLeaseFlags(mi, u.readOnly)
	}, nil
}

// staleMatcher returns the test for the mounts that unbindStale may unmount
// at a stale lease bind target: a lease bind of one of the nodes, the node
// mounts of the memdev's grants that are mounted, ro or rw. Without nodes it
// is a mount of a type that mode fs mounts, on a block device, with the
// flags of a lease bind.
func (e *Engine) staleMatcher(nodes []*kernel.MountInfo) func(*kernel.MountInfo) bool {
	return func(mi *kernel.MountInfo) bool {
		if len(nodes) == 0 {
			return e.leaseBindType(mi) && (hasLeaseFlags(mi, true) || hasLeaseFlags(mi, false))
		}
		return slices.ContainsFunc(nodes, func(n *kernel.MountInfo) bool {
			return isLeaseBind(mi, n, true) || isLeaseBind(mi, n, false)
		})
	}
}

// nodeMountsOf returns the node mounts of the memdev with the serial that
// the records of its grants list and that are mounted.
func (e *Engine) nodeMountsOf(serial state.Serial) ([]*kernel.MountInfo, error) {
	r := e.records()
	m := r.Memdev(serial)
	if m == nil {
		return nil, nil
	}
	var nodes []*kernel.MountInfo
	for _, ref := range m.Grants {
		g := r.Grant(ref)
		if g == nil {
			continue
		}
		path := mountPathOf(r, g)
		if path == "" {
			continue
		}
		node, err := e.k.Mounted(path)
		if err != nil {
			return nil, err
		}
		if node != nil {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// leaseBindType tells whether a mount may be a lease bind. It must mount a
// block device and have a filesystem type that mode fs mounts.
func (e *Engine) leaseBindType(mi *kernel.MountInfo) bool {
	return strings.HasPrefix(mi.Source, e.devRoot()+"/") && (api.KnownFSType(mi.FSType) || slices.Contains(e.opts.FSTypes, mi.FSType))
}

// unbindGrant unbinds the lease bind of a companion grant. A busy bind (a
// file on it is mapped) becomes STALE, recorded with its memdev, and the
// release fails.
func (e *Engine) unbindGrant(ctx context.Context, g *state.Grant, trigger state.Trigger) error {
	b := g.Got.Bind
	if b == nil {
		return e.unbindCut(g)
	}
	if b.State != state.BindBound && b.State != state.BindStale {
		return nil
	}
	if e.bindUsed(b.Target, g.Ref) {
		klog.Warningf("engine: %s: %s is the bind of another prepared claim, not unmounting it", bindWhat(g), b.Target)
		return e.commit(ctx, func(r *state.Records) error { return boundTo(r, g.Ref, b.Target, state.BindAbsent, trigger) })
	}
	u := pmemGrantOf(e.records(), g)
	ours, err := e.bindMatcher(&u)
	if err != nil {
		return fmt.Errorf("%s: %w", bindWhat(g), err)
	}
	err = e.unbind(bindWhat(g), b.Target, ours)
	to := state.BindAbsent
	if err != nil {
		if b.State == state.BindStale || !errors.Is(err, unix.EBUSY) {
			return err
		}
		to = state.BindStale
	}
	cerr := e.commit(ctx, func(r *state.Records) error { return boundTo(r, g.Ref, b.Target, to, trigger) })
	return errors.Join(err, cerr)
}

// bindWhat returns the name that log lines use for the lease bind of a
// grant: the lease, else the grant.
func bindWhat(g *state.Grant) string {
	if l := g.Got.Lend; l != nil {
		return "lease " + l.Lease
	}
	if l := g.Intent.Lend; l != nil {
		return "lease " + l.Lease
	}
	return "grant " + g.Ref.String()
}

// unbindCut unbinds the lease bind that the intent of a grant without a bind
// record names, if our lease bind is mounted there. The engine makes the bind
// before the grant records it, so a cut Prepare leaves the grant JOURNALED or
// REALISING with the bind mounted, and a failed last commit leaves it so too,
// until the rollback makes it RELEASING. The function leaves the target alone
// in three cases. A grant without a node mount record has no bind, because
// the engine binds only after it has committed the node mount. Another
// prepared grant may list the target, because the intent is committed before
// the name is checked. And a mount that is not a lease bind of the grant's
// node mount is not ours, because the check of the name refused it.
func (e *Engine) unbindCut(g *state.Grant) error {
	target := g.Intent.BindTarget
	if target == "" || (g.State != state.GrantJournaled && g.State != state.GrantRealising && g.State != state.GrantReleasing) {
		return nil
	}
	if e.bindUsed(target, g.Ref) {
		klog.Warningf("engine: %s: %s is the bind of another prepared claim, not unmounting it", bindWhat(g), target)
		return nil
	}
	u := pmemGrantOf(e.records(), g)
	if u.nodeMount == "" {
		return nil
	}
	mi, err := e.k.Mounted(target)
	if err != nil || mi == nil || !e.leaseBindType(mi) {
		return err
	}
	node, err := e.k.Mounted(u.nodeMount)
	if err != nil {
		return err
	}
	if node != nil && !isLeaseBind(mi, node, u.readOnly) {
		klog.Warningf("engine: %s: %s is not a lease bind of %s, not unmounting it", bindWhat(g), target, u.nodeMount)
		return nil
	}
	ours, err := e.bindMatcher(&u)
	if err != nil {
		return err
	}
	return e.unbind(bindWhat(g), target, ours)
}

// boundTo records the lease bind of a grant in state to, ABSENT or STALE.
// A STALE bind also gets an entry in the memdev's StaleBinds.
func boundTo(r *state.Records, ref state.GrantRef, target string, to state.BindState, trigger state.Trigger) error {
	rg := r.Grant(ref)
	if rg == nil || rg.Got.Bind == nil {
		return nil
	}
	if err := fsm.Apply(&state.BindTable, &rg.Got.Bind.State, to, trigger); err != nil {
		return err
	}
	if m := r.Memdev(rg.Serial); m != nil {
		if to == state.BindStale {
			m.StaleBinds = addRef(m.StaleBinds, target)
		} else {
			m.StaleBinds = removeRef(m.StaleBinds, target)
		}
	}
	return nil
}

// unbind unmounts a lease bind target without a lazy detach, and removes
// its directory. It unmounts only the mounts that ours accepts. It returns
// an error when the bind cannot be unmounted because the requester has
// files on it open or mapped, or when a mount that ours does not accept is
// on the target, also above the bind: that mount stays.
func (e *Engine) unbind(what, target string, ours func(*kernel.MountInfo) bool) error {
	for i := 0; ; i++ {
		mi, err := e.k.Mounted(target)
		if err == nil && mi == nil {
			break
		}
		if err == nil && !ours(mi) {
			return fmt.Errorf("%s: %s is a %s mount of %s, not a lease bind", what, target, mi.FSType, mi.Source)
		}
		if err == nil && i >= maxUnbinds {
			err = errors.New("still mounted")
		}
		if err == nil {
			err = e.locked(func() error { return e.k.Unmount(target) })
		}
		if err != nil {
			return fmt.Errorf("%s: unmounting %s: %w", what, target, err)
		}
		klog.Infof("engine: %s: unbound %s", what, target)
	}
	e.removeMountDir(target)
	return nil
}

// bindNamed tells whether a grant that is being prepared names the lease
// bind target in its intent. A Prepare journals the intent before bindLease
// checks the target, and it records the bind only when the grant becomes
// REALISED. So the name shows a bind that the Prepare may adopt. A prepared
// grant counts in bindUsed.
func (e *Engine) bindNamed(target string) bool {
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Intent.BindTarget == target && (g.State == state.GrantJournaled || g.State == state.GrantRealising) {
			return true
		}
	}
	return false
}

// unbindStale unmounts a stale lease bind, if each mount at the target is
// one that ours accepts. A bind can have stacked mounts, so it returns nil
// only when nothing is mounted at the target any more. It leaves a target
// that a grant names in its intent, because a Prepare in progress may have
// adopted the bind. It also leaves a target that a prepared grant lists,
// because that Prepare may have finished after the caller's check. The
// check and the unmounts run under the engine lock, like the check and the
// bind of bindLease, so the Prepare cannot adopt the bind after the check.
func (e *Engine) unbindStale(target string, ours func(*kernel.MountInfo) bool) error {
	err := e.locked(func() error {
		// One commit makes a grant REALISED and records its bind. So the
		// grant names the target until it lists it. The name is checked
		// first, so the second check finds a grant that finishes between
		// the two checks.
		switch {
		case e.bindNamed(target):
			return fmt.Errorf("a grant names it for its lease bind")
		case e.bindUsed(target, state.GrantRef{}):
			return fmt.Errorf("a prepared grant lists it as its lease bind")
		}
		for i := 0; ; i++ {
			mi, err := e.k.Mounted(target)
			switch {
			case err != nil, mi == nil:
				return err
			case !ours(mi):
				return fmt.Errorf("a %s mount of %s is on it", mi.FSType, mi.Source)
			case i >= maxUnbinds:
				return errors.New("still mounted")
			}
			if err := e.k.Unmount(target); err != nil {
				return err
			}
			klog.Infof("engine: unbound stale lease bind %s", target)
		}
	})
	if err != nil {
		return err
	}
	e.removeMountDir(target)
	return nil
}

// addStale records, once and in a lazy commit, a node mount or lease bind
// of the memdev with the serial whose unmount failed. A memdev without a
// record keeps nothing.
func (e *Engine) addStale(serial state.Serial, path string) {
	err := e.commitAs(context.Background(), store.Lazy, func(r *state.Records) error {
		if m := r.Memdev(serial); m != nil {
			m.StaleBinds = addRef(m.StaleBinds, path)
		}
		return nil
	})
	if err != nil {
		klog.Errorf("engine: memdev %s: recording stale lease bind %s: %v", serial, path, err)
	}
}

// RetryStaleBinds unmounts the stale lease binds of every memdev again, and
// the lease binds that belong to no memdev. Every release does the same
// first. Then it finishes the releases that the stale binds held back, with
// the transitions of the trigger: an Unprepare for the periodic pass, a
// Prepare for a refused one. It logs errors.
func (e *Engine) RetryStaleBinds(ctx context.Context, trigger state.Trigger) {
	ctx, end := e.Request(ctx)
	defer end()
	e.retryAllStale(ctx, trigger)
}

// retryAllStale unmounts again the stale lease binds of every memdev in
// the engine's sources, except binds that a prepared grant lists again. It
// works in the queue of each memdev that no other request holds, and it
// forgets the binds that are gone. Then, if no other claim's grant uses
// the memdev, it releases again the memdev's grants that a stale bind left
// RELEASING. It also releases a pool memdev without grants: its holder
// wait, its region, disabled. It logs errors.
func (e *Engine) retryAllStale(ctx context.Context, trigger state.Trigger) {
	for _, m := range e.records().Memdevs {
		if len(m.StaleBinds) == 0 || !e.owns(m.Source) {
			continue
		}
		e.retryStale(ctx, m.Serial, trigger)
	}
	e.retryUnownedBinds()
}

// addUnownedBind keeps, once, a lease bind that belongs to no memdev and
// whose unmount failed, for the next release.
func (e *Engine) addUnownedBind(target string) {
	e.qmu.Lock()
	defer e.qmu.Unlock()
	if !slices.Contains(e.unownedBinds, target) {
		e.unownedBinds = append(e.unownedBinds, target)
	}
}

// retryUnownedBinds unmounts again the lease binds that belong to no memdev
// and that a start could not unmount. It forgets the binds that are gone or
// that a prepared grant lists again. It keeps the others for the next
// release.
func (e *Engine) retryUnownedBinds() {
	e.qmu.Lock()
	binds := e.unownedBinds
	e.unownedBinds = nil
	e.qmu.Unlock()
	var left []string
	for _, target := range binds {
		if e.bindUsed(target, state.GrantRef{}) {
			continue
		}
		if err := e.unbindStale(target, e.staleMatcher(nil)); err != nil {
			klog.Errorf("engine: unmounting stale lease bind %s: %v", target, err)
			left = append(left, target)
		}
	}
	for _, target := range left {
		e.addUnownedBind(target)
	}
}

// retryStale unmounts the stale lease binds of the memdev with the serial
// in the memdev's queue. It does nothing when another request of the memdev
// is in progress, because the next release tries again. It forgets the
// binds that are gone or that a prepared grant lists again. When no stale
// bind is left, it releases the memdev.
func (e *Engine) retryStale(ctx context.Context, serial state.Serial, trigger state.Trigger) {
	leave := e.tryAcquire(serial)
	if leave == nil {
		return
	}
	defer leave()
	m := e.records().Memdev(serial)
	if m == nil {
		return
	}
	source := m.Source
	var forget []string
	gone, left := false, false
	nodes, err := e.nodeMountsOf(serial)
	if err != nil {
		klog.Errorf("engine: %s: %v", memdevText(m.Source, serial), err)
		return
	}
	ours := e.staleMatcher(nodes)
	for _, path := range m.StaleBinds {
		if e.bindUsed(path, state.GrantRef{}) {
			// A later Prepare bound it again for its grant.
			forget = append(forget, path)
			continue
		}
		if err := e.unbindStale(path, ours); err != nil {
			klog.Errorf("engine: unmounting stale lease bind %s: %v", path, err)
			left = true
			continue
		}
		forget = append(forget, path)
		gone = true
	}
	if len(forget) == 0 {
		return
	}
	if err := e.commit(ctx, func(r *state.Records) error { return forgetStale(r, serial, forget, trigger) }); err != nil {
		klog.Errorf("engine: %s: %v", memdevText(source, serial), err)
		return
	}
	if gone && !left {
		e.releaseAfterStale(ctx, serial, trigger)
	}
}

// releaseAfterStale releases the memdev with the serial after its stale
// lease binds are gone, if no claim's grant uses the memdev any more. The
// caller holds the memdev's queue. It releases the RELEASING grants, each
// as the release that it was in, with the trigger of that release, because a
// rollback may keep a region for its claim, which an Unprepare may not. If
// there are none, it releases the memdev itself. It drops the record of a
// memdev that has nothing left. It logs errors.
func (e *Engine) releaseAfterStale(ctx context.Context, serial state.Serial, trigger state.Trigger) {
	r := e.records()
	m := r.Memdev(serial)
	if m == nil {
		return
	}
	var refs []state.GrantRef
	for _, ref := range m.Grants {
		if g := r.Grant(ref); g == nil || g.State != state.GrantReleasing {
			return
		}
		refs = append(refs, ref)
	}
	source := m.Source
	call := newReleaseCall(e, ReleaseUnprepare, refs)
	var errs []error
	for _, ref := range refs {
		call.release = releaseOf(r.PreparationOf(ref))
		call.trigger = triggerOf(call.release)
		errs = append(errs, e.releaseGrant(ctx, ref, call))
	}
	switch {
	case len(refs) == 0 && source == state.SourcePool:
		errs = append(errs, e.releaseIdle(ctx, m, e.idleKind(m, false), call.holderDeadline(""), trigger))
	case len(refs) == 0 && m.Facts.Persistent:
		errs = append(errs, e.releaseIdleQueued(ctx, m, trigger))
	}
	e.logAfterStale(source, serial, errs)
	if err := e.commit(ctx, func(r *state.Records) error {
		if m := r.Memdev(serial); m != nil && unused(m) {
			return dropMemdev(r, serial, trigger)
		}
		return nil
	}); err != nil {
		klog.Errorf("engine: %s: %v", memdevText(source, serial), err)
	}
}

// releaseOf returns the release that a RELEASING grant of the preparation p
// was in. It is a rollback when the claim's Prepare did not finish, else an
// Unprepare.
func releaseOf(p *state.Preparation) Release {
	if p != nil && (p.State == state.PreparationPreparing || p.State == state.PreparationKept) {
		return ReleaseRollback
	}
	return ReleaseUnprepare
}

// logAfterStale logs the errors of the release of the memdev with the
// serial after its stale lease binds. It logs a block device that stayed
// held apart from the other errors.
func (e *Engine) logAfterStale(source state.Source, serial state.Serial, errs []error) {
	var held, failed []error
	for _, err := range errs {
		if err == nil {
			continue
		}
		cause := err
		var re *releaseError
		if errors.As(err, &re) && re.serial == serial {
			cause = re.err
		}
		if errors.Is(err, errHolder) {
			held = append(held, cause)
		} else {
			failed = append(failed, cause)
		}
	}
	if len(held) > 0 {
		klog.Errorf("engine: not releasing %s after its stale lease bind: %v", memdevText(source, serial), errors.Join(held...))
	}
	if len(failed) > 0 {
		klog.Errorf("engine: releasing %s after its stale lease bind: %v", memdevText(source, serial), errors.Join(failed...))
	}
}

// forgetStale removes the stale lease binds in gone from the memdev with
// the serial. It moves the binds of their grants from STALE to ABSENT. A
// BOUND bind of a grant that lists the target again stays.
func forgetStale(r *state.Records, serial state.Serial, gone []string, trigger state.Trigger) error {
	m := r.Memdev(serial)
	if m == nil {
		return nil
	}
	for _, path := range gone {
		m.StaleBinds = removeRef(m.StaleBinds, path)
		for i := range r.Grants {
			if b := r.Grants[i].Got.Bind; b != nil && b.Target == path && b.State == state.BindStale {
				if err := fsm.Apply(&state.BindTable, &b.State, state.BindAbsent, trigger); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
