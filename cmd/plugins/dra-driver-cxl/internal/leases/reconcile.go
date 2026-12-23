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
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/containers"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// The reconcile runs at the start, once the NRI plugin is synchronized,
// and then every Timeouts.Reconcile. It releases the leases whose
// requester or companion is gone, and the CREATING leases that a crash
// left over. It starts again the releases that a stop cut. It lends the
// nodes of the READY numa leases again, and it revokes again the lends that
// it made for released leases and could not revoke. It deletes the
// companions of this node that have no lease, and removes the directories
// of closed lease claims.
// It also redoes what a failed commit left undone: it fails the leases
// whose companion the start did not restore, and it listens on the lease
// claims that are OPEN without a socket. After the first reconcile, the
// broker tells the NRI plugin that the lends are restored.

// reconcileLoop runs the reconcile at the start, once the NRI plugin is
// synchronized, and then periodically. It returns when the broker stops.
func (b *Broker) reconcileLoop(containers Containers) {
	defer b.wg.Done()
	if containers != nil {
		ctx, cancel := context.WithTimeout(b.ctx, b.t.SyncWait)
		if err := containers.WaitSynchronized(ctx); err != nil {
			klog.Warningf("lease broker: %v; reconciling anyway", err)
		}
		cancel()
	}
	for first := true; ; first = false {
		b.reconcile()
		if first && containers != nil {
			containers.LendsRestored()
		}
		select {
		case <-b.ctx.Done():
			return
		case <-time.After(b.t.Reconcile):
		}
	}
}

// reconcile runs one reconcile. It releases the leases that are left
// releasing, left CREATING by a crash, or FAILED (also while their
// companion runs), and the leases whose companion or requester is gone.
func (b *Broker) reconcile() {
	b.mu.Lock()
	containers := b.containers
	b.mu.Unlock()
	b.failUnrestored()
	if containers != nil {
		b.revokeAgain(containers)
	}
	// the leases before the list: the companion of a lease past CREATING
	// is in it
	leases := b.records().Leases
	pods, err := b.companionPods()
	if err != nil {
		klog.Warningf("lease broker: listing companion pods: %v", err)
	}
	// the requesterDone result of each stopped container, by pod UID and name
	done := map[[2]string]bool{}

	for i := range leases {
		l := &leases[i]
		switch {
		case releasingState(l.State):
			b.startRelease(l.ID, "release interrupted", state.TriggerReconcile)
			continue
		case l.State == state.LeaseFailed:
			// also while its companion still runs
			b.startRelease(l.ID, "failed: "+l.Error, state.TriggerReconcile)
			continue
		case l.State == state.LeaseCreating:
			if time.Since(l.Created) > b.t.CreatingGrace {
				b.startRelease(l.ID, "left over in Creating", state.TriggerReconcile)
			}
			continue
		}
		if gone, reason := companionGone(pods, err, l.Pod.Namespace, CompanionName(l.ID)); gone {
			b.startRelease(l.ID, reason, state.TriggerReconcile)
			continue
		}
		if containers != nil && !containers.Running(l.Pod.UID, l.Container) {
			key := [2]string{l.Pod.UID, l.Container}
			d, ok := done[key]
			if !ok {
				d = b.requesterDone(l.Pod, l.Container)
				done[key] = d
			}
			if d {
				b.startRelease(l.ID, "requester container gone", state.TriggerReconcile)
			}
			continue
		}
		if l.State == state.LeaseReady && l.Asked.Mode == state.ModeNUMA && numaNodeOf(l) >= 0 {
			b.relendContainer(l.Pod.UID, l.Container, false)
		}
	}
	if err == nil {
		b.deleteUnowned(pods)
	}
	b.sweepFsDirs(state.TriggerReconcile)
	b.listenAgain()
}

// listenAgain listens again on the sockets of the lease claims that are
// OPEN_NO_LISTENER, because a listen at the start failed, or OPEN without a
// socket, because a commit at the start failed. It logs a failure and tries
// again at the next reconcile. It reads the claims with b.mu held. A close
// that removes a claim stops its socket under b.mu after the removal, so an
// earlier snapshot would give the closed claim a socket that nothing stops.
func (b *Broker) listenAgain() {
	var again []string
	b.mu.Lock()
	r := b.records()
	for i := range r.LeaseClaims {
		lc := &r.LeaseClaims[i]
		if lc.State != state.LeaseClaimOpenNoListener && (lc.State != state.LeaseClaimOpen || b.listeners[lc.UID] != nil) {
			continue
		}
		if err := b.listen(lc.UID); err != nil {
			klog.Warningf("lease broker: lease claim %s: listening again: %v", lc.UID, err)
			continue
		}
		klog.Infof("lease broker: lease claim %s/%s (%s): listening again", lc.Namespace, lc.Name, lc.UID)
		if lc.State == state.LeaseClaimOpenNoListener {
			again = append(again, lc.UID)
		}
	}
	b.mu.Unlock()
	if len(again) == 0 {
		return
	}
	b.change(func(r *state.Records) {
		for _, uid := range again {
			if lc := r.LeaseClaim(uid); lc != nil && lc.State == state.LeaseClaimOpenNoListener {
				applyClaim(lc, state.LeaseClaimOpen, state.TriggerReconcile)
			}
		}
	})
}

// companionPods returns the node's companion pods, which are the pods with
// the node and lease labels, by namespace and name.
func (b *Broker) companionPods() (map[types.NamespacedName]*corev1.Pod, error) {
	ctx, cancel := b.apiContext()
	defer cancel()
	list, err := b.opts.Client.CoreV1().Pods("").List(ctx, companionSelector(b.opts.NodeName))
	if err != nil {
		return nil, err
	}
	pods := make(map[types.NamespacedName]*corev1.Pod, len(list.Items))
	for i := range list.Items {
		p := &list.Items[i]
		pods[types.NamespacedName{Namespace: p.Namespace, Name: p.Name}] = p
	}
	return pods, nil
}

// companionSelector returns the options that list the node's companions.
func companionSelector(node string) metav1.ListOptions {
	return metav1.ListOptions{LabelSelector: device.NodeLabel + "=" + node + "," + device.LeaseLabel}
}

// companionGone reports whether a companion pod no longer holds its claim,
// and why. The pod does not hold the claim if it is not in the companion
// pods, or it is being deleted or finished (evicted). The answer is false
// if the pods were not listed (listErr).
func companionGone(pods map[types.NamespacedName]*corev1.Pod, listErr error, ns, name string) (bool, string) {
	p := pods[types.NamespacedName{Namespace: ns, Name: name}]
	switch {
	case listErr != nil:
		return false, ""
	case p == nil:
		return true, "companion pod gone"
	case p.DeletionTimestamp != nil:
		return true, "companion pod being deleted"
	case p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded:
		return true, "companion pod " + string(p.Status.Phase)
	}
	return false, ""
}

// requesterDone reports whether the broker can release the leases of a
// container that is not running. It can if the pod is gone, being deleted
// or finished, or if the container has exited and will not restart (see
// containerDone). A container that restarts keeps its leases, and the
// broker lends the nodes of numa leases again when the container starts.
func (b *Broker) requesterDone(pod state.PodRef, container string) bool {
	ctx, cancel := b.apiContext()
	defer cancel()
	p, err := b.opts.Client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return true
	case err != nil:
		return false
	}
	return string(p.UID) != pod.UID || p.DeletionTimestamp != nil ||
		p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed ||
		containerDone(p, container)
}

// containerDone reports whether a container of the pod has exited and the
// kubelet will not start it again. It follows the kubelet's decision
// (ShouldContainerBeRestarted): the container's restart policy and rules
// come first, and the pod's follow. A container that is not terminated
// (running, or waiting for a restart) is not done. For a container that the
// pod does not list, the pod's restart policy decides.
func containerDone(p *corev1.Pod, name string) bool {
	var spec *corev1.Container
	init := false
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			spec = &p.Spec.Containers[i]
		}
	}
	for i := range p.Spec.InitContainers {
		if p.Spec.InitContainers[i].Name == name {
			spec, init = &p.Spec.InitContainers[i], true
		}
	}
	if spec == nil {
		// an ephemeral container is never restarted
		for _, c := range p.Spec.EphemeralContainers {
			if c.Name == name {
				return terminated(p.Status.EphemeralContainerStatuses, name) != nil
			}
		}
		return p.Spec.RestartPolicy == corev1.RestartPolicyNever
	}
	statuses := p.Status.ContainerStatuses
	if init {
		statuses = p.Status.InitContainerStatuses
	}
	t := terminated(statuses, name)
	return t != nil && !willRestart(spec, init, &p.Spec, t.ExitCode)
}

// terminated returns the terminated state of the container name in the
// statuses. It returns nil if the container is not terminated or has no
// status.
func terminated(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStateTerminated {
	for i := range statuses {
		if statuses[i].Name == name {
			return statuses[i].State.Terminated
		}
	}
	return nil
}

// willRestart reports whether the kubelet restarts an exited container, as
// ContainerShouldRestart in k8s.io/kubernetes/pkg/api/v1/pod does. The
// container's first matching rule decides. Without a matching rule, the
// container's restart policy decides, and without that, the pod's policy
// decides. An init container without a policy runs again only after a
// failure that the pod's policy retries. An init container with the policy
// Always is a sidecar.
func willRestart(c *corev1.Container, init bool, pod *corev1.PodSpec, exitCode int32) bool {
	if c.RestartPolicy == nil && init {
		return exitCode != 0 && pod.RestartPolicy != corev1.RestartPolicyNever
	}
	if c.RestartPolicy != nil {
		for _, rule := range c.RestartPolicyRules {
			if rule.ExitCodes == nil || !slices.Contains([]corev1.ContainerRestartRuleOnExitCodesOperator{
				corev1.ContainerRestartRuleOnExitCodesOpIn, corev1.ContainerRestartRuleOnExitCodesOpNotIn}, rule.ExitCodes.Operator) {
				continue
			}
			listed := slices.Contains(rule.ExitCodes.Values, exitCode)
			if listed == (rule.ExitCodes.Operator == corev1.ContainerRestartRuleOnExitCodesOpIn) {
				return true
			}
		}
		switch *c.RestartPolicy {
		case corev1.ContainerRestartPolicyAlways:
			return true
		case corev1.ContainerRestartPolicyOnFailure:
			return exitCode != 0
		case corev1.ContainerRestartPolicyNever:
			return false
		}
	}
	switch pod.RestartPolicy {
	case corev1.RestartPolicyOnFailure:
		return exitCode != 0
	case corev1.RestartPolicyNever:
		return false
	}
	return true
}

// containerGone handles a container that stopped or was removed. It
// releases the leases of a container that will not come back.
func (b *Broker) containerGone(pod state.PodRef, container string) {
	var ids []string
	var owner state.PodRef
	r := b.records()
	for i := range r.Leases {
		if l := &r.Leases[i]; l.Pod.UID == pod.UID && l.Container == container {
			ids = append(ids, l.ID)
			owner = l.Pod
		}
	}
	b.mu.Lock()
	containers := b.containers
	b.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	if containers != nil && containers.Running(pod.UID, container) {
		return // a new instance is already there
	}
	if !b.requesterDone(owner, container) {
		klog.Infof("lease broker: container %s/%s/%s stopped, keeping its %d leases for its restart", pod.Namespace, pod.Name, container, len(ids))
		return
	}
	for _, id := range ids {
		b.startRelease(id, "requester container gone", state.TriggerRelease)
	}
}

// containerStarted handles a container that started. It lends the nodes of
// the container's READY numa leases again. It fails the leases whose lend
// the NRI plugin refuses because it steers the container.
func (b *Broker) containerStarted(pod state.PodRef, container string) {
	b.relendContainer(pod.UID, container, true)
}

// relendContainer lends the nodes of the container's READY numa leases
// again. Repeating it has no further effect. If a lease's release started
// meanwhile, relendContainer revokes the lend again. The release commits
// the lease RELEASING before it revokes, so either its revoke comes after
// the lend, or the lease is no longer READY when the lend returns. If the
// release has ended, nothing else revokes the lend. So after a failed
// revoke, the reconcile revokes the lend again until the revoke succeeds.
//
// The new instance of a restarted container can be steered, and the NRI
// plugin refuses to lend to it. So at the start of the container (started),
// that refusal fails the lease, and the broker releases it, as after a
// refused first lend. The reconcile only logs the refusal, because a
// container that a restart of the driver takes as steered can still have
// the node in its cpuset.mems.
func (b *Broker) relendContainer(podUID, container string, started bool) {
	b.mu.Lock()
	nri := b.containers
	b.mu.Unlock()
	if nri == nil {
		return
	}
	lends := state.LeaseLends(b.records(), podUID, container)
	for _, node := range slices.Sorted(maps.Keys(lends)) {
		for _, id := range lends[node] {
			ctx, cancel := b.apiContext()
			err := nri.LendNUMANode(ctx, podUID, container, node, id)
			cancel()
			if started && errors.Is(err, containers.ErrSteered) {
				b.OnLendFailed(id, err)
			} else if err != nil {
				klog.Errorf("lease broker: lease %s: re-applying NUMA node %d: %v", id, node, err)
			} else if !slices.Contains(state.LeaseLends(b.records(), podUID, container)[node], id) {
				// The lend can return after its context has ended, because
				// the NRI plugin checks the context only before it waits for
				// other updates. So the revoke gets a context of its own.
				b.revokeRelend(nri, relend{podUID: podUID, container: container, node: node, lease: id})
			}
		}
	}
}

// relend is a lend that relendContainer made for a lease that is no longer
// READY.
type relend struct {
	podUID, container string
	node              int
	lease             string
}

// revokeRelend revokes the lend, and reports whether that succeeded. After a
// failure it keeps the lend for revokeAgain.
func (b *Broker) revokeRelend(containers Containers, l relend) bool {
	ctx, cancel := b.apiContext()
	defer cancel()
	if err := containers.RevokeNUMANode(ctx, l.podUID, l.container, l.node, l.lease); err != nil {
		klog.Errorf("lease broker: lease %s: revoking NUMA node %d lent again during its release: %v; the reconcile tries again", l.lease, l.node, err)
		b.mu.Lock()
		b.relends[l] = true
		b.mu.Unlock()
		return false
	}
	return true
}

// revokeAgain revokes again the lends whose revoke failed in revokeRelend.
// It takes them out first, so that a lend that relendContainer makes again
// and cannot revoke meanwhile stays for the next reconcile.
func (b *Broker) revokeAgain(containers Containers) {
	b.mu.Lock()
	relends := b.relends
	b.relends = map[relend]bool{}
	b.mu.Unlock()
	for l := range relends {
		if b.revokeRelend(containers, l) {
			klog.Infof("lease broker: lease %s: revoked NUMA node %d lent again during its release", l.lease, l.node)
		}
	}
}

// deleteUnowned deletes the companion pods (from pods) and claims of this
// node that have no lease. A companion is an object with the node and lease
// labels, and the name cxl-lease-<lease label>. If the store is lost, the
// node's leases are unknown, so it deletes nothing.
func (b *Broker) deleteUnowned(pods map[types.NamespacedName]*corev1.Pod) {
	if b.st.Lost() != nil {
		klog.V(3).Infof("lease broker: the lease table was not decoded, keeping the companions of the node")
		return
	}
	ctx, cancel := b.apiContext()
	defer cancel()
	sel := companionSelector(b.opts.NodeName)
	// unowned tells whether an object is a companion without a lease.
	unowned := func(o metav1.ObjectMeta) bool {
		id := o.Labels[device.LeaseLabel]
		if o.Name != CompanionName(id) || o.DeletionTimestamp != nil {
			return false
		}
		return b.records().Lease(id) == nil
	}
	for _, p := range pods {
		if unowned(p.ObjectMeta) {
			klog.Infof("lease broker: deleting companion pod %s/%s without a lease", p.Namespace, p.Name)
			if err := b.opts.Client.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(p.UID))}); err != nil && !apierrors.IsNotFound(err) {
				klog.Warningf("lease broker: %v", err)
			}
		}
	}
	if claims, err := b.opts.Client.ResourceV1().ResourceClaims("").List(ctx, sel); err != nil {
		klog.Warningf("lease broker: listing companion claims: %v", err)
	} else {
		for _, c := range claims.Items {
			if unowned(c.ObjectMeta) {
				klog.Infof("lease broker: deleting companion claim %s/%s without a lease", c.Namespace, c.Name)
				if err := b.opts.Client.ResourceV1().ResourceClaims(c.Namespace).Delete(ctx, c.Name, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(c.UID))}); err != nil && !apierrors.IsNotFound(err) {
					klog.Warningf("lease broker: %v", err)
				}
			}
		}
	}
}
