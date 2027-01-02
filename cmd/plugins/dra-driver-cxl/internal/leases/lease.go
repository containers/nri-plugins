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

package leases

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// A Lease is one request of a running container for memory. The container
// sends it through the socket of its lease claim. The memory comes from a
// companion claim cxl-lease-<id>. The broker creates the claim with a
// companion pod, and the device's driver prepares the claim and lends it
// to the requester.
//
// Identity: the record state.Lease. ID has 8 hex digits. It is the suffix
// of the companion's name and the holder of the lent NUMA node. Pod and
// Container name the requester. Claim is the lease claim whose socket
// received the request. RequestID is the client's idempotency key.
//
// States: state.LeaseState, shown in the protocol's words (stateName).
// The protocol calls RELEASING_BUSY Releasing.
//
// Transitions: state.LeaseTable defines them, and apply runs them. The
// request makes the lease CREATING. The creation of the companion makes it
// PENDING. The companion gate of the companion's Prepare makes it LENDING
// (OnLending). The lent devices make it READY (OnPrepared, which the DRA
// driver runs through PreparedStep in its commit of the companion's
// preparation PREPARED). A release makes it RELEASING (commitRelease, or
// startRelease if the caller does not need to know whether the commit
// succeeded). A release keeps a FAILED lease FAILED, so a list shows why
// it failed. The release worker removes the lease when its companion pod
// and claim are gone. While the companion's bind is busy, the lease is
// RELEASING_BUSY.
//
// Invariants: the lease owns its Lend, which is set at READY. It is the
// lent NUMA node of a numa lease or the bind target of an fs lease. The
// companion's grants keep a copy (state.GrantLend, recorded by the engine),
// so the companion's Unprepare can revoke the lend without the lease. A
// running release or the next reconcile releases a RELEASING,
// RELEASING_BUSY or FAILED lease. The reconcile releases a FAILED lease also
// while its companion pod runs.
//
// Persistence: the record lives only in the store, and it is CREATING
// before any API object exists. A document from another boot has no
// leases: the store drops them and the reconcile deletes their companions.
//
// Locks and waits: the store's commits order the changes. The broker's
// releasing map holds a release from before its commit (see Broker). The
// release worker waits for the companion with a backoff that doubles from
// Timeouts.Poll to Timeouts.Reconcile. It calls the API and the NRI plugin
// without the broker's mutex.

// stateName returns the protocol's word for a lease state.
func stateName(s state.LeaseState) string {
	switch s {
	case state.LeaseCreating:
		return api.StateCreating
	case state.LeasePending:
		return api.StatePending
	case state.LeaseLending:
		return api.StateLending
	case state.LeaseReady:
		return api.StateReady
	case state.LeaseReleasing, state.LeaseReleasingBusy:
		return api.StateReleasing
	case state.LeaseFailed:
		return api.StateFailed
	}
	return string(s)
}

// releasingState tells whether a lease in the state s is being released
// and not failed.
func releasingState(s state.LeaseState) bool {
	return s == state.LeaseReleasing || s == state.LeaseReleasingBusy
}

// askedSerial returns the serial that the request named, in the protocol's
// words, or "" if it named none.
func askedSerial(a *state.LeaseAsked) string {
	if !a.AsksSerial() {
		return ""
	}
	return a.Serial.String()
}

// got returns what the companion's Prepare gave the lease. It returns
// nothing before the Prepare.
func got(l *state.Lease) state.LeaseGot {
	if l.Got == nil {
		return state.LeaseGot{}
	}
	return *l.Got
}

// sourceOf returns the source of the lease's device. Before the lease has
// a device, it returns the requested source.
func sourceOf(l *state.Lease) state.Source {
	if g := got(l); g.Source != "" {
		return g.Source
	}
	return l.Asked.Source
}

// serialOf returns the serial of the lease's device in the protocol's
// words. Before the lease has a device, it returns the requested serial,
// or "" if there is none.
func serialOf(l *state.Lease) string {
	if l.Got != nil {
		return l.Got.Serial.String()
	}
	return askedSerial(&l.Asked)
}

// sharedDevice tells whether the lease's device is a shared device.
func sharedDevice(l *state.Lease) bool {
	if l.Got != nil {
		return l.Got.Shared
	}
	return l.Asked.Shared
}

// accessOf and fsTypeOf return the access and the filesystem type of an fs
// lease. They return the mounted values after the lease is Ready, and the
// requested values before.
func accessOf(l *state.Lease) state.Access {
	if g := got(l); g.Access != "" {
		return g.Access
	}
	return l.Asked.Access
}

func fsTypeOf(l *state.Lease) string {
	if g := got(l); g.FSType != "" {
		return g.FSType
	}
	return l.Asked.FSType
}

// numaNodeOf returns the lease's lent NUMA node, or -1 if there is none.
func numaNodeOf(l *state.Lease) int {
	if l.Lend == nil {
		return -1
	}
	return state.NUMANodeOf(l.Lend.NUMANode)
}

// memory returns what a Ready lease gives its container. The second value
// is false if the lease is not Ready. The path of a block lease is the host
// path of its block device.
func memory(l *state.Lease) (api.Memory, bool) {
	if l.State != state.LeaseReady || l.Got == nil {
		return api.Memory{}, false
	}
	g := *l.Got
	path := g.Path
	if l.Asked.Mode == state.ModeBlock {
		path = g.Block
	}
	// a persistent device: its shared attribute, whatever the share
	shared := l.Asked.Share || sharedDevice(l)
	if api.PersistentMode(string(l.Asked.Mode)) {
		shared = sharedDevice(l)
	}
	m := api.Memory{
		Key:      api.Key(uint64(g.Serial), 1),
		Serial:   g.Serial.String(),
		Shared:   shared,
		Mode:     string(l.Asked.Mode),
		Size:     g.Size,
		NUMANode: numaNodeOf(l),
		Dax:      g.Dax,
		Path:     path,
		Access:   string(accessOf(l)),
		ReadOnly: l.Asked.ReadOnly,
	}
	if l.Asked.Mode == state.ModeFS {
		m.FSType = fsTypeOf(l)
	}
	return m, true
}

// leaseInfo returns the protocol response that describes the lease.
func leaseInfo(l *state.Lease) *api.Response {
	g := got(l)
	r := &api.Response{Lease: l.ID, State: stateName(l.State), Source: string(sourceOf(l)), Mode: string(l.Asked.Mode),
		Share: l.Asked.Share, ReadOnly: l.Asked.ReadOnly, Access: string(accessOf(l)), FSType: fsTypeOf(l), Path: g.Path,
		Serial: serialOf(l), Dax: g.Dax, Block: g.Block, Error: l.Error, Size: g.Size}
	if n := numaNodeOf(l); n >= 0 {
		r.NUMANode = &n
	}
	if r.Size == 0 && l.Asked.Size != "" {
		if q, err := resource.ParseQuantity(l.Asked.Size); err == nil {
			r.Size = uint64(q.Value())
		}
	}
	if m, ok := memory(l); ok {
		r.Env = api.Env(m)
	}
	return r
}

// fdOf returns the device whose fd goes with the lease's response. A Ready
// dax or block lease has one, and other leases have none.
func fdOf(l *state.Lease) leaseFd {
	g := got(l)
	switch {
	case l.State != state.LeaseReady:
	case g.Dax != "":
		return leaseFd{path: g.Dax, readOnly: l.Asked.ReadOnly, lease: l.ID, got: g}
	case l.Asked.Mode == state.ModeBlock && g.Block != "":
		return leaseFd{path: g.Block, readOnly: l.Asked.ReadOnly, lease: l.ID, got: g}
	}
	return leaseFd{}
}

// startRelease starts the lease's release on trigger, once, and returns
// the lease's response (see commitRelease).
func (b *Broker) startRelease(id, reason string, trigger state.Trigger) *api.Response {
	resp, _ := b.commitRelease(id, reason, trigger)
	return resp
}

// commitRelease starts the lease's release on trigger, once, and returns
// the lease's response. It also returns an error unless it committed the
// release. A FAILED lease stays FAILED while it is released, so it shows
// why it failed. The release runs after its start is committed.
func (b *Broker) commitRelease(id, reason string, trigger state.Trigger) (*api.Response, error) {
	b.mu.Lock()
	running := b.releasing[id]
	b.releasing[id] = true
	b.mu.Unlock()
	if running {
		if l := b.records().Lease(id); l != nil && !l.ReleaseRequested {
			return leaseInfo(l), errors.New("its release is being committed")
		}
		return infoOf(b.records(), id), nil
	}
	var was string
	var started *state.Lease
	err := b.commit(func(r *state.Records) error {
		l := r.Lease(id)
		if l == nil {
			return nil
		}
		to, from := state.LeaseReleasing, stateName(l.State)
		if l.State == state.LeaseFailed || l.State == state.LeaseReleasingBusy {
			to = l.State
		}
		was = from
		if apply(l, to, trigger) {
			l.ReleaseRequested = true
			cp := l.Clone()
			started = &cp
		}
		return nil
	})
	if err != nil || started == nil {
		if err != nil {
			klog.Errorf("lease broker: lease %s: not releasing (%s): %v", id, reason, err)
		} else if was != "" {
			err = fmt.Errorf("lease %s is %s", id, was)
		}
		b.mu.Lock()
		delete(b.releasing, id)
		b.mu.Unlock()
		return infoOf(b.records(), id), err
	}
	klog.Infof("lease broker: lease %s: releasing (%s, was %s)", id, reason, was)
	b.wg.Add(1)
	go b.release(started)
	return leaseInfo(started), nil
}

// infoOf returns the response of the lease id in the records r. If the
// lease does not exist, the state is Released.
func infoOf(r *state.Records, id string) *api.Response {
	if l := r.Lease(id); l != nil {
		return leaseInfo(l)
	}
	return &api.Response{Lease: id, State: api.StateReleased}
}

// release revokes the lent node of a numa lease, deletes the companion pod
// and claim, waits until both are gone and removes the lease. In between,
// kubelet unprepares the companion claim and its driver releases the
// device. While the companion's bind is busy, the lease is RELEASING_BUSY.
// release sets the lease's DeletionRequested when it has requested the
// deletion of both objects.
func (b *Broker) release(l *state.Lease) {
	defer b.wg.Done()
	b.mu.Lock()
	containers := b.containers
	b.mu.Unlock()
	if n := numaNodeOf(l); l.Asked.Mode == state.ModeNUMA && n >= 0 && containers != nil {
		ctx, cancel := b.apiContext()
		if err := containers.RevokeNUMANode(ctx, l.Pod.UID, l.Container, n, l.ID); err != nil {
			// The device's driver revokes again before it releases the
			// device, and it fails (kubelet retries) while it cannot.
			klog.Errorf("lease broker: lease %s: revoking NUMA node %d: %v", l.ID, n, err)
		}
		cancel()
	}
	ns := l.Pod.Namespace
	foreign := map[string]bool{}
	delay := b.t.Poll
	for {
		gone, err := b.deleteCompanion(ns, l.ID, foreign)
		if err != nil {
			klog.Warningf("lease broker: lease %s: %v", l.ID, err)
		} else {
			b.deletionRequested(l.ID)
		}
		b.noteBusy(l.ID, gone)
		if gone {
			break
		}
		select {
		case <-b.ctx.Done():
			return // the next plugin instance continues the release
		case <-time.After(delay):
		}
		// a bind can stay busy as long as a file of it is mapped
		delay = min(2*delay, b.t.Reconcile)
	}
	if b.removeLease(l) {
		klog.Infof("lease broker: lease %s: released", l.ID)
	}
}

// deletionRequested commits that the deletion of the lease's companion was
// requested. It logs a failed commit, and the release then tries again.
func (b *Broker) deletionRequested(id string) {
	if l := b.records().Lease(id); l != nil && !l.DeletionRequested {
		b.change(func(r *state.Records) {
			if l := r.Lease(id); l != nil {
				l.DeletionRequested = true
			}
		})
	}
}

// removeLease removes a released lease, and it reports whether the lease
// is gone. If the lease claim is closed and this was its last lease, it
// also removes the claim's directories. After a failed commit, the next
// reconcile releases the lease again.
func (b *Broker) removeLease(l *state.Lease) bool {
	removed := b.change(func(r *state.Records) {
		if cur := r.Lease(l.ID); cur != nil && apply(cur, state.LeaseNone, state.TriggerRelease) {
			r.Leases = slices.DeleteFunc(r.Leases, func(other state.Lease) bool { return other.ID == l.ID })
		}
	})
	b.mu.Lock()
	delete(b.releasing, l.ID)
	b.mu.Unlock()
	if !removed {
		return false
	}
	// the lease-fs directory of a closed lease claim may have waited for
	// the unmount of the companion's bind
	if r := b.records(); r.LeaseClaim(l.Claim) == nil && len(leasesOf(r, l.Claim)) == 0 {
		b.removeClaimDirs(l.Claim, state.TriggerRelease)
	}
	return true
}

// noteBusy makes a RELEASING lease RELEASING_BUSY while the bind of its
// companion is busy. The bind is busy if its unbind failed with EBUSY
// because a file of it is mapped. noteBusy makes the lease RELEASING again
// when the bind is not busy or the companion is gone.
func (b *Broker) noteBusy(id string, gone bool) {
	if _, ok := busyTo(b.records(), id, gone); ok {
		b.change(func(r *state.Records) {
			if to, ok := busyTo(r, id, gone); ok {
				apply(r.Lease(id), to, state.TriggerRelease)
			}
		})
	}
}

// busyTo returns the state that the lease id in the records r goes to,
// depending on whether its companion's bind is busy. The gone argument
// tells that the companion is gone. The second value is false if the state
// does not change.
func busyTo(r *state.Records, id string, gone bool) (state.LeaseState, bool) {
	l := r.Lease(id)
	if l == nil {
		return "", false
	}
	busy := !gone && companionBusy(r, id)
	switch {
	case busy && l.State == state.LeaseReleasing:
		return state.LeaseReleasingBusy, true
	case !busy && l.State == state.LeaseReleasingBusy:
		return state.LeaseReleasing, true
	}
	return "", false
}

// companionBusy tells whether the bind of a grant of the lease's companion
// claim is STALE, which means that its unmount failed as busy and the
// driver retries it.
func companionBusy(r *state.Records, id string) bool {
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Got.Bind == nil || g.Got.Bind.State != state.BindStale {
			continue
		}
		if (g.Got.Lend != nil && g.Got.Lend.Lease == id) || (g.Intent.Lend != nil && g.Intent.Lend.Lease == id) {
			return true
		}
	}
	return false
}

// deleteCompanion deletes the companion pod and claim of lease id and
// reports whether both are gone. It keeps an object of the companion name
// that does not have the lease and node labels of the lease. Such an
// object counts as gone. It logs the first such object of each kind and
// adds the kind to foreign.
func (b *Broker) deleteCompanion(ns, id string, foreign map[string]bool) (bool, error) {
	ctx, cancel := b.apiContext()
	defer cancel()
	name := CompanionName(id)
	// deleteOpts returns the options to delete the object of uid only.
	deleteOpts := func(uid types.UID) metav1.DeleteOptions {
		fg := metav1.DeletePropagationForeground
		return metav1.DeleteOptions{PropagationPolicy: &fg, Preconditions: metav1.NewUIDPreconditions(string(uid))}
	}
	// isForeign tells whether an object of the name is not the companion.
	isForeign := func(kind string, o metav1.ObjectMeta) bool {
		if o.Labels[device.LeaseLabel] == id && o.Labels[device.NodeLabel] == b.opts.NodeName {
			return false
		}
		if !foreign[kind] {
			foreign[kind] = true
			klog.Warningf("lease broker: lease %s: keeping %s %s/%s: it is not the companion of the lease on this node", id, kind, ns, name)
		}
		return true
	}
	var errs []error
	gone := true
	pod, err := b.opts.Client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		gone = false
		errs = append(errs, err)
	case isForeign("pod", pod.ObjectMeta):
	default:
		gone = false
		if pod.DeletionTimestamp == nil {
			if err := b.opts.Client.CoreV1().Pods(ns).Delete(ctx, name, deleteOpts(pod.UID)); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting companion pod %s/%s: %w", ns, name, err))
			}
		}
	}
	claim, err := b.opts.Client.ResourceV1().ResourceClaims(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		gone = false
		errs = append(errs, err)
	case isForeign("claim", claim.ObjectMeta):
	default:
		gone = false
		if claim.DeletionTimestamp == nil {
			if err := b.opts.Client.ResourceV1().ResourceClaims(ns).Delete(ctx, name, deleteOpts(claim.UID)); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("deleting companion claim %s/%s: %w", ns, name, err))
			}
		}
	}
	return gone, errors.Join(errs...)
}

// failUnrestored fails the LENDING and READY leases whose companion claim
// the start did not restore, which means that its preparation is
// PREPARED_UNRESTORED. It returns their ids. The requester's next list
// shows them Failed. It logs a failed commit, and the next reconcile tries
// again.
func (b *Broker) failUnrestored() []string {
	if len(unrestoredOf(b.records())) == 0 {
		return nil
	}
	failed := map[string]string{}
	if !b.change(func(r *state.Records) {
		// the commit reads its own records, so every id names a lease of r
		for id, claim := range unrestoredOf(r) {
			if l := r.Lease(id); apply(l, state.LeaseFailed, state.TriggerRecover) {
				l.Error = fmt.Sprintf("the device of companion claim %s was not restored at the start of the driver", claim)
				failed[id] = l.Error
			}
		}
	}) {
		return nil
	}
	ids := slices.Sorted(maps.Keys(failed))
	for _, id := range ids {
		klog.Warningf("lease broker: lease %s: %s", id, failed[id])
	}
	return ids
}

// unrestoredOf returns the LENDING and READY leases in the records r whose
// companion's preparation is PREPARED_UNRESTORED. It maps each lease id to
// the name of the companion claim.
func unrestoredOf(r *state.Records) map[string]string {
	out := map[string]string{}
	for i := range r.Preparations {
		p := &r.Preparations[i]
		if p.Lease == "" || p.State != state.PreparationUnrestored {
			continue
		}
		if l := r.Lease(p.Lease); l != nil && (l.State == state.LeaseReady || l.State == state.LeaseLending) {
			out[l.ID] = p.ClaimName
		}
	}
	return out
}

// CompanionName is the name of the companion claim and pod of a lease.
func CompanionName(id string) string {
	return "cxl-lease-" + id
}

// fsBindTarget returns the bind target of an fs lease in the filesystem
// directory fsDir of its lease claim, or "" if there is none.
func fsBindTarget(fsDir, name string) string {
	if fsDir == "" || name == "" {
		return ""
	}
	return filepath.Join(fsDir, name)
}
