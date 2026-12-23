// Copyright 2021 Intel Corporation. All Rights Reserved.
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

package resmgr

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/containers/nri-plugins/pkg/instrumentation/tracing"
	logger "github.com/containers/nri-plugins/pkg/log"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"sigs.k8s.io/yaml"

	"github.com/containerd/nri/pkg/api"
	stub "github.com/containerd/nri/pkg/stub"
	"github.com/containerd/otelttrpc"
	"github.com/containerd/ttrpc"
	"google.golang.org/protobuf/proto"
)

type nriPlugin struct {
	stub   stub.Stub
	resmgr *resmgr
	byname map[string]cache.Container
	// IDs of the containers with an update on its way to the runtime.
	inFlight map[string]struct{}
	// Held while a push is on its way to the runtime.
	pushMu sync.Mutex
}

var (
	nri = logger.NewLogger("nri-plugin")
)

const (
	podResListTimeout = 2 * time.Second
	podResGetTimeout  = 1 * time.Second
)

func newNRIPlugin(resmgr *resmgr) (*nriPlugin, error) {
	p := &nriPlugin{
		resmgr: resmgr,
		byname: make(map[string]cache.Container),
	}

	nri.Infof("creating plugin...")

	return p, nil
}

func (p *nriPlugin) createStub() error {
	var (
		opts = []stub.Option{
			stub.WithPluginName(opt.NriPluginName),
			stub.WithPluginIdx(opt.NriPluginIdx),
			stub.WithSocketPath(opt.NriSocket),
			stub.WithOnClose(p.onClose),
			stub.WithTTRPCOptions(
				[]ttrpc.ClientOpts{
					ttrpc.WithUnaryClientInterceptor(
						otelttrpc.UnaryClientInterceptor(),
					),
				},
				[]ttrpc.ServerOpt{
					ttrpc.WithUnaryServerInterceptor(
						otelttrpc.UnaryServerInterceptor(),
					),
				},
			),
		}
		err error
	)

	nri.Infof("creating plugin stub...")

	if p.stub, err = stub.New(p, opts...); err != nil {
		return fmt.Errorf("failed to create NRI plugin stub: %w", err)
	}

	return nil
}

func (p *nriPlugin) start() error {
	if p == nil {
		return nil
	}

	nri.Infof("starting plugin...")

	if err := p.createStub(); err != nil {
		return err
	}

	if err := p.stub.Start(context.Background()); err != nil {
		return fmt.Errorf("failed to start NRI plugin: %w", err)
	}

	return nil
}

func (p *nriPlugin) stop() {
	if p == nil || p.stub == nil {
		// We can be stopped before start() created our stub.
		return
	}

	nri.Infof("stopping plugin...")
	p.stub.Stop()
}

func (p *nriPlugin) onClose() {
	nri.Errorf("connection to NRI/runtime lost, exiting...")
	os.Exit(1)
}

func (p *nriPlugin) syncNamesToContainers(containers []cache.Container) map[string]cache.Container {
	unmapped := map[string]cache.Container{}

	for _, ctr := range containers {
		old := p.mapNameToContainer(ctr)
		if old != nil {
			unmapped[old.GetID()] = old
		}
	}

	return unmapped
}

func (p *nriPlugin) mapNameToContainer(ctr cache.Container) cache.Container {
	name := ctr.PrettyName()
	old, ok := p.byname[name]

	if ok {
		switch {
		case ctr.GetState() == cache.ContainerStateCreating:
			p.byname[name] = ctr
			nri.Infof("%s: remapped container from %s to %s (container creation)",
				name, old.GetID(), ctr.GetID())
			return old
		case ctr.GetCreatedAt() > old.GetCreatedAt():
			p.byname[name] = ctr
			nri.Infof("%s: remapped container from %s to %s (by creation time)",
				name, old.GetID(), ctr.GetID())
			return old
		case ctr.GetCreatedAt() < old.GetCreatedAt():
			nri.Infof("%s: keeping container mapped to %s (by creation time)",
				name, old.GetID())
			return ctr
		case ctr.GetState() == cache.ContainerStateCreated &&
			old.GetState() == cache.ContainerStateRunning:
			p.byname[name] = ctr
			nri.Infof("%s: remapped container from %s to %s (by state)",
				name, old.GetID(), ctr.GetID())
			return old
		case ctr.GetState() == cache.ContainerStateRunning &&
			old.GetState() == cache.ContainerStateCreated:
			nri.Infof("%s: keeping container mapped to %s (by state)", name, old.GetID())
			return ctr
		default:
			nri.Errorf("%s: remapped container from %s to %s (fallback by order might be wrong)",
				name, old.GetID(), ctr.GetID())
			p.byname[name] = ctr
			return old
		}
	}

	p.byname[name] = ctr
	nri.Infof("%s: mapped container to %s", name, ctr.GetID())

	return nil
}

func (p *nriPlugin) unmapName(name string) (cache.Container, bool) {
	old, ok := p.byname[name]
	if ok {
		delete(p.byname, name)
		nri.Infof("%s: unmapped container from %s", name, old.GetID())
	}
	return old, ok
}

func (p *nriPlugin) unmapContainer(ctr cache.Container) {
	name := ctr.PrettyName()
	old, ok := p.byname[name]
	if ok {
		if old == ctr {
			delete(p.byname, name)
			nri.Infof("%s: unmapped container (%s)", name, ctr.GetID())
		} else {
			nri.Warnf("%s: leaving container mapped, ID mismatch (%s != %s)", name,
				old.GetID(), ctr.GetID())
		}
	}
}

// releaseUnstopped releases the resources of the given containers which still
// hold an allocation, i.e. which are created or running. The runtime does not
// always stop a container through NRI before it is gone: if it fails a creation
// after we allocated, it sends neither StopContainer nor RemoveContainer for it,
// only the pod's StopPodSandbox and RemovePodSandbox. Without this the allocation
// would stay until the plugin restarts. It returns the containers it released.
func (p *nriPlugin) releaseUnstopped(event string, ctrs ...cache.Container) []cache.Container {
	m := p.resmgr
	released := []cache.Container{}

	for _, c := range ctrs {
		switch c.GetState() {
		case cache.ContainerStateCreated, cache.ContainerStateRunning:
		default:
			continue
		}

		nri.Infof("%s: releasing resources of %s (%s), it was never stopped",
			event, c.PrettyName(), c.GetID())

		p.unmapContainer(c)
		if err := m.policy.ReleaseResources(c); err != nil {
			nri.Errorf("%s: failed to release resources of %s: %v", event, c.PrettyName(), err)
		}
		c.UpdateState(cache.ContainerStateExited)
		released = append(released, c)
	}

	if len(released) > 0 {
		m.updateNodeResources()
	}

	return released
}

func (p *nriPlugin) Configure(ctx context.Context, cfg, runtime, version string) (stub.EventMask, error) {
	event := Configure

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(
			tracing.Attribute(SpanTagRuntimeName, runtime),
			tracing.Attribute(SpanTagRuntimeVersion, version),
		),
	)
	defer func() {
		span.End()
	}()

	p.dump(in, event, runtime, version)

	return api.MustParseEventMask(
		"RunPodSandbox,StopPodSandbox,RemovePodSandbox",
		"CreateContainer,StartContainer,UpdateContainer,StopContainer,RemoveContainer",
	), nil
}

func (p *nriPlugin) syncWithNRI(pods []*api.PodSandbox, containers []*api.Container) ([]cache.Container, []cache.Container, error) {
	m := p.resmgr

	allocated := []cache.Container{}
	released := []cache.Container{}

	nri.Infof("synchronizing cache state with NRI runtime...")

	m.cache.BlockSave()
	defer func() {
		if err := m.cache.UnblockSave(); err != nil {
			nri.Errorf("failed to unblock cache save: %v", err)
		}
	}()

	_, _, deleted := m.cache.RefreshPods(pods, m.agent.GoListPodResources(podResListTimeout))
	for _, c := range deleted {
		nri.Infof("discovered stale container %s (%s)...", c.PrettyName(), c.GetID())
		released = append(released, c)
	}

	_, deleted = m.cache.RefreshContainers(containers)
	for _, c := range deleted {
		nri.Infof("discovered stale container %s (%s)...", c.PrettyName(), c.GetID())
		released = append(released, c)
	}

	/* Go through all containers in the cache and check if we need to keep
	 * or remove their resource allocations.
	 */
	ctrs := m.cache.GetContainers()
	for _, c := range ctrs {
		switch c.GetState() {
		case cache.ContainerStateRunning, cache.ContainerStateCreated:
			nri.Infof("discovered created/running container %s (%s)...",
				c.PrettyName(), c.GetID())
			allocated = append(allocated, c)

			/* By adding out-of-sync container to released list, we force re-allocation of
			 * the resources when calling policy.Start()
			 */
			released = append(released, c)

		case cache.ContainerStateExited:
			/* Treat stopped containers as deleted */
			nri.Infof("discovered stopped container %s (%s)...",
				c.PrettyName(), c.GetID())
			released = append(released, c)

		default:
			nri.Infof("discovered container %s (%s), in state %v, ignoring it...",
				c.PrettyName(), c.GetID(), c.GetState())
		}
	}

	return allocated, released, nil
}

func (p *nriPlugin) Synchronize(ctx context.Context, pods []*api.PodSandbox, containers []*api.Container) (updates []*api.ContainerUpdate, retErr error) {
	event := Synchronize

	_, span := tracing.StartSpan(
		ctx,
		event,
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pods, containers)
	defer func() {
		p.dump(out, event, updates, retErr)
	}()

	m := p.resmgr

	allocated, released, err := p.syncWithNRI(pods, containers)
	if err != nil {
		nri.Errorf("failed to synchronize with NRI: %v", err)
		return nil, err
	}

	unmapped := p.syncNamesToContainers(allocated)
	allocate := []cache.Container{}

	for _, old := range unmapped {
		old.UpdateState(cache.ContainerStateExited)
		nri.Infof("marked unmapped container %s (%s) as exited...",
			old.PrettyName(), old.GetID())
	}

	for _, c := range allocated {
		if _, ok := unmapped[c.GetID()]; ok {
			nri.Infof("filtering unmapped container %s (%s) from being (re)allocated...",
				c.PrettyName(), c.GetID())
			continue
		}
		allocate = append(allocate, c)
	}

	if err := m.policy.Sync(allocate, released); err != nil {
		return nil, fmt.Errorf("failed to sync policy %s: %w", m.policy.ActivePolicy(), err)
	}

	m.updateNodeResources()

	updates = p.getPendingUpdates(nil)

	// The policy knows about the running containers now, so DRA claims can be
	// served. Until this point they are refused: the policy has not seen the
	// containers already running, so a claim would be allocated against the
	// resources of a node which looks empty.
	//
	// This must be the last thing we do. A claim is served with our lock held,
	// but this handler is the only one which runs without it, so a claim let in
	// any earlier would touch the cache while we still are.
	m.dra.AllowClaims()

	return updates, nil
}

func (p *nriPlugin) RunPodSandbox(ctx context.Context, pod *api.PodSandbox) (retErr error) {
	event := RunPodSandbox

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(podSpanTags(pod)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	m := p.resmgr
	podResCh := m.agent.GoGetPodResources(pod.GetNamespace(), pod.GetName(), podResGetTimeout)

	p.dump(in, event, pod)
	defer func() {
		p.dump(out, event, retErr)
	}()

	m.Lock()
	defer m.Unlock()

	m.cache.InsertPod(pod, podResCh)

	return nil
}

func (p *nriPlugin) StopPodSandbox(ctx context.Context, podSandbox *api.PodSandbox) (retErr error) {
	event := StopPodSandbox

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(podSpanTags(podSandbox)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	m := p.resmgr

	m.Lock()
	defer m.Unlock()

	pod, ok := m.cache.LookupPod(podSandbox.GetId())
	if !ok {
		log.Errorf("%s/%s: failed to look up pod for StopPodSandbox",
			podSandbox.GetNamespace(), podSandbox.GetName())
		return nil
	}

	p.releaseUnstopped(event, pod.GetContainers()...)

	released := slices.Clone(pod.GetContainers())
	m.agent.PurgePodResources(pod.GetNamespace(), pod.GetName())

	if err := p.runPostReleaseHooks(event, released...); err != nil {
		nri.Errorf("%s: failed to run post-release hooks for pod %s: %v",
			event, pod.GetName(), err)
	}

	p.dump(in, event, podSandbox)
	defer func() {
		p.dump(out, event, retErr)
	}()

	return nil
}

func (p *nriPlugin) RemovePodSandbox(ctx context.Context, podSandbox *api.PodSandbox) (retErr error) {
	event := RemovePodSandbox

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(podSpanTags(podSandbox)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, podSandbox)
	defer func() {
		p.dump(out, event, retErr)
	}()

	m := p.resmgr

	m.Lock()
	defer m.Unlock()

	pod, ok := m.cache.LookupPod(podSandbox.GetId())
	if !ok {
		log.Errorf("%s/%s: failed to look up pod for RemovePodSandbox",
			podSandbox.GetNamespace(), podSandbox.GetName())
		return nil
	}

	p.releaseUnstopped(event, pod.GetContainers()...)

	released := slices.Clone(pod.GetContainers())
	m.agent.PurgePodResources(pod.GetNamespace(), pod.GetName())

	if err := p.runPostReleaseHooks(event, released...); err != nil {
		nri.Errorf("%s: failed to run post-release hooks for pod %s: %v",
			event, pod.GetName(), err)
	}

	m.cache.DeletePod(podSandbox.GetId())
	return nil
}

func (p *nriPlugin) CreateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (adjust *api.ContainerAdjustment, updates []*api.ContainerUpdate, retErr error) {
	event := CreateContainer

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(containerSpanTags(pod, container)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pod, container)
	defer func() {
		p.dump(out, event, adjust, updates, retErr)
	}()

	m := p.resmgr
	m.Lock()
	defer m.Unlock()

	m.cache.BlockSave()
	defer func() {
		if err := m.cache.UnblockSave(); err != nil {
			nri.Errorf("failed to unblock cache save: %v", err)
		}
	}()

	c, err := m.cache.InsertContainer(container, cache.WithContainerState(cache.ContainerStateCreating))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to cache container: %w", err)
	}

	if old, ok := p.unmapName(c.PrettyName()); ok {
		nri.Infof("%s: releasing stale instance %s", c.PrettyName(), old.GetID())
		if err := m.policy.ReleaseResources(old); err != nil {
			nri.Errorf("%s: failed to release stale instance %s", c.PrettyName(), old.GetID())
		}
		old.UpdateState(cache.ContainerStateExited)
	}

	if err := m.policy.AllocateResources(c); err != nil {
		c.UpdateState(cache.ContainerStateStale)
		return nil, nil, fmt.Errorf("failed to allocate resources: %w", err)
	}

	c.InsertMount(&cache.Mount{
		Destination: "/.nri-resource-policy",
		Source:      m.cache.ContainerDirectory(c.GetID()),
		Type:        "bind",
		Options:     []string{"bind", "ro", "rslave"},
	})

	c.UpdateState(cache.ContainerStateCreated)

	if err := p.runPostAllocateHooks(event, c); err != nil {
		nri.Errorf("%s: failed to run post-allocate hooks for %s: %v",
			event, container.GetName(), err)
		if relErr := m.policy.ReleaseResources(c); relErr != nil {
			nri.Warnf("%s: failed to release resources on error for %s: %v",
				event, container.GetName(), relErr)
		}
		c.UpdateState(cache.ContainerStateStale)
		relErr := p.runPostReleaseHooks(event, c)
		if relErr != nil {
			nri.Warnf("%s: failed to run post-release hooks on error for %s: %v",
				event, container.GetName(), relErr)
		}
		return nil, nil, fmt.Errorf("failed to allocate container resources: %w", err)
	}

	m.policy.ExportResourceData(c)
	m.updateNodeResources()

	adjust = p.getPendingAdjustment(container)
	updates = p.getPendingUpdates(container)

	p.mapNameToContainer(c)

	return adjust, updates, nil
}

func (p *nriPlugin) StartContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (retErr error) {
	event := StartContainer

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(containerSpanTags(pod, container)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pod, container)
	defer func() {
		p.dump(out, event, retErr)
	}()

	m := p.resmgr
	m.Lock()
	defer m.Unlock()

	c, ok := m.cache.LookupContainer(container.Id)
	if !ok {
		return nil
	}

	c.UpdateState(cache.ContainerStateRunning)

	if err := m.policy.ContainerStarted(c); err != nil {
		nri.Errorf("%s: policy failed to handle start of %s: %v", event, c.PrettyName(), err)
	}

	if err := p.runPostStartHooks(event, c); err != nil {
		nri.Errorf("%s: failed to run post-start hooks for %s: %v",
			event, c.PrettyName(), err)
	}

	return nil
}

func (p *nriPlugin) UpdateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container, res *api.LinuxResources) (updates []*api.ContainerUpdate, retErr error) {
	event := UpdateContainer

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(containerSpanTags(pod, container)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pod, container, res)
	defer func() {
		p.dump(out, event, updates, retErr)
	}()

	m := p.resmgr
	m.Lock()
	defer m.Unlock()

	c, ok := m.cache.LookupContainer(container.Id)
	if !ok {
		return nil, nil
	}

	// The update is pending until the policy accepts it. A refused update
	// leaves the container as it was, because the runtime then applies
	// nothing.
	restore := c.SaveResources()
	if realUpdates := c.SetResourceUpdates(res); !realUpdates {
		nri.Warnf("UpdateContainer with identical resources, short-circuiting it...")
		// The reply repeats the CPU shares and the cpuset, because a
		// policy can have set them. The runtime applies the other values
		// of the update as they are.
		if v := c.GetCPUShares(); v != 0 {
			c.SetCPUShares(v)
		}
		if v := c.GetCpusetCpus(); v != "" {
			c.SetCpusetCpus(v)
		}
		if v := c.GetCpusetMems(); v != "" {
			c.SetCpusetMems(v)
		}
	} else {
		old := c.GetResourceRequirements()
		upd, _ := c.GetResourceUpdates()
		// A policy can save the cache while it decides. The file must
		// not get the update before the policy accepts it.
		m.cache.BlockSave()
		restoreUnchanged := cache.SaveResourcesOfOthers(m.cache, c)
		if err := m.policy.UpdateResources(c); err != nil {
			restore()
			restoreUnchanged()
			m.cache.DropSaveBlock()
			return nil, fmt.Errorf("failed to update resources: %w", err)
		}
		nri.Warnf("UpdateContainer with real resource changes: %s -> %s",
			old.String(), upd.String())
		c.CommitResourceUpdates()
		// The reply carries the cpuset of the container whether the policy
		// changed it or not, so it never depends on how the runtime treats
		// an update without one.
		if v := c.GetCpusetCpus(); v != "" {
			c.SetCpusetCpus(v)
		}
		if v := c.GetCpusetMems(); v != "" {
			c.SetCpusetMems(v)
		}
		if err := m.cache.UnblockSave(); err != nil {
			nri.Warnf("failed to save cache: %v", err)
		}
		m.updateNodeResources()
	}

	return p.getPendingUpdates(nil), nil
}

func (p *nriPlugin) StopContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (updates []*api.ContainerUpdate, retErr error) {
	event := StopContainer

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(containerSpanTags(pod, container)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pod, container)
	defer func() {
		p.dump(out, event, updates, retErr)
	}()

	m := p.resmgr
	m.Lock()
	defer m.Unlock()

	c, ok := m.cache.LookupContainer(container.Id)
	if !ok {
		return nil, nil
	}

	p.unmapContainer(c)

	if err := m.policy.ReleaseResources(c); err != nil {
		return nil, fmt.Errorf("failed to release resources: %w", err)
	}

	c.UpdateState(cache.ContainerStateExited)
	m.updateNodeResources()

	return p.getPendingUpdates(container), nil
}

func (p *nriPlugin) RemoveContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (retErr error) {
	event := RemoveContainer

	_, span := tracing.StartSpan(
		ctx,
		event,
		tracing.WithAttributes(containerSpanTags(pod, container)...),
	)
	defer func() {
		span.End(tracing.WithStatus(retErr))
	}()

	p.dump(in, event, pod, container)
	defer func() {
		p.dump(out, event, retErr)
	}()

	m := p.resmgr
	m.Lock()
	defer m.Unlock()

	if c, ok := m.cache.LookupContainer(container.Id); ok {
		p.releaseUnstopped(event, c)
	}

	m.cache.DeleteContainer(container.Id)
	return nil
}

// pushPendingUpdates pushes the pending container updates to the runtime, and
// pushes again the ones which changed while they were pushed. It waits for a
// push already on its way to finish first. Updates the runtime rejects are an
// error, and stay pending for the next push.
func (p *nriPlugin) pushPendingUpdates() error {
	// A push skips the updates in flight, so without waiting it could return
	// before they reach the runtime, or without the error they fail with.
	p.pushMu.Lock()
	defer p.pushMu.Unlock()

	for {
		changed, err := p.pushOnce()
		if !changed {
			return err
		}
	}
}

// pushOnce pushes the pending container updates once, and returns whether any
// of them changed while they were pushed.
func (p *nriPlugin) pushOnce() (changed bool, retErr error) {
	// Notes: must be called without p.resmgr lock held. The runtime may be
	// waiting for an NRI request of ours to finish before it applies the
	// updates, and the request needs the lock.
	m := p.resmgr

	m.Lock()
	updates := p.startPush()
	m.Unlock()

	if len(updates) == 0 {
		return false, nil
	}

	event := UpdateContainers
	p.dump(out, event, updates)
	defer func() {
		p.dump(in, event, retErr)
	}()

	failed, err := p.stub.UpdateContainers(updates)

	m.Lock()
	defer m.Unlock()

	changed = p.finishPush(updates, failed, err)

	if err != nil {
		return false, fmt.Errorf("post-config container update failed: %w", err)
	}
	if len(failed) > 0 {
		return changed, fmt.Errorf("runtime failed to update %d container(s)", len(failed))
	}

	return changed, nil
}

// startPush returns copies of the pending updates to push and marks their
// containers as having an update in flight.
func (p *nriPlugin) startPush() []*api.ContainerUpdate {
	// The copies are sent without the lock held, while the originals may change.
	updates := p.peekPendingUpdates(nil)
	if p.inFlight == nil {
		p.inFlight = make(map[string]struct{})
	}
	for i, u := range updates {
		updates[i] = proto.Clone(u).(*api.ContainerUpdate)
		p.inFlight[u.GetContainerId()] = struct{}{}
	}

	return updates
}

// finishPush ends the push of the given updates, and returns whether any of
// them changed while they were pushed. It clears the ones the runtime applied
// and which did not change.
func (p *nriPlugin) finishPush(pushed, failed []*api.ContainerUpdate, err error) bool {
	changed := false
	applied := []*api.ContainerUpdate{}
	for _, u := range pushed {
		id := u.GetContainerId()
		delete(p.inFlight, id)

		if err != nil {
			continue
		}
		c, ok := p.resmgr.cache.LookupContainer(id)
		if !ok {
			continue
		}
		// Unlike the updates in the response to an NRI request, a pushed update
		// is only cleared once the runtime has it: it is the only record of what
		// the container should look like.
		if !proto.Equal(u, c.PeekPendingUpdate()) {
			changed = true
			continue
		}
		applied = append(applied, u)
	}

	p.clearPendingUpdates(applied, failed)

	return changed
}

// peekPendingUpdates returns the pending updates of all containers except skip
// and the containers with an update in flight.
func (p *nriPlugin) peekPendingUpdates(skip *api.Container) []*api.ContainerUpdate {
	m := p.resmgr
	updates := []*api.ContainerUpdate{}
	for _, c := range m.cache.GetPendingContainers() {
		if skip != nil && skip.GetId() == c.GetID() {
			continue
		}
		// A newer update must not reach the runtime ahead of the one in flight.
		if _, ok := p.inFlight[c.GetID()]; ok {
			continue
		}

		if u := c.PeekPendingUpdate(); u != nil {
			p.setDefaultClasses(c, u)
			updates = append(updates, u)
		}
	}

	return updates
}

// clearPendingUpdates clears the delivered updates from their containers. The
// ones the runtime says it could not apply are left pending, for the same
// reason a failed request leaves all of them pending.
func (p *nriPlugin) clearPendingUpdates(delivered, failed []*api.ContainerUpdate) {
	m := p.resmgr
	for _, u := range delivered {
		id := u.GetContainerId()
		if slices.ContainsFunc(failed, func(f *api.ContainerUpdate) bool {
			return f.GetContainerId() == id
		}) {
			nri.Warnf("runtime failed to update container %s, keeping the update pending", id)
			continue
		}

		c, ok := m.cache.LookupContainer(id)
		if !ok {
			continue
		}

		c.ClearPendingUpdate()
		for _, ctrl := range c.GetPending() {
			c.ClearPending(ctrl)
		}
		m.policy.ExportResourceData(c)
	}
}

func (p *nriPlugin) getPendingAdjustment(container *api.Container) *api.ContainerAdjustment {
	if c, ok := p.resmgr.cache.LookupContainer(container.GetId()); ok {
		adjust := c.GetPendingAdjustment()
		p.setDefaultClasses(c, adjust)

		for _, ctrl := range c.GetPending() {
			c.ClearPending(ctrl)
		}
		return adjust
	}

	return nil
}

// getPendingUpdates collects the updates to carry in the response to an NRI
// request, and clears them from their containers as it does so. Nothing tells us
// whether the runtime applied the updates it was handed this way, so there is no
// later point to clear them at, and keeping them would repeat them in every
// response from here on.
func (p *nriPlugin) getPendingUpdates(skip *api.Container) []*api.ContainerUpdate {
	updates := p.peekPendingUpdates(skip)
	p.clearPendingUpdates(updates, nil)

	return updates
}

func (p *nriPlugin) setDefaultClasses(c cache.Container, request any) {
	var (
		rdtClass     string
		blockIOClass string
	)

	if p.resmgr.cfg.CommonConfig().Control.RDT.Enable {
		if p.resmgr.cfg.CommonConfig().Control.RDT.UsePodQoSAsDefaultClass {
			if class := c.GetRDTClass(); class == "" {
				rdtClass = string(c.GetQOSClass())
			}
		}
	}

	if p.resmgr.cfg.CommonConfig().Control.BlockIO.Enable {
		if p.resmgr.cfg.CommonConfig().Control.BlockIO.UsePodQoSAsDefaultClass {
			if class := c.GetBlockIOClass(); class == "" {
				blockIOClass = string(c.GetQOSClass())
			}
		}
	}

	switch req := request.(type) {
	case *api.ContainerAdjustment:
		if rdtClass != "" {
			req.SetLinuxRDTClass(rdtClass)
		}
		if blockIOClass != "" {
			req.SetLinuxBlockIOClass(blockIOClass)
		}
	case *api.ContainerUpdate:
		if rdtClass != "" {
			req.SetLinuxRDTClass(rdtClass)
		}
		if blockIOClass != "" {
			req.SetLinuxBlockIOClass(blockIOClass)
		}
	}
}

const (
	in  = "=>"
	out = "<="
)

const (
	Configure        = "Configure"
	Synchronize      = "Synchronize"
	RunPodSandbox    = "RunPodSandbox"
	StopPodSandbox   = "StopPodSandbox"
	RemovePodSandbox = "RemovePodSandbox"
	CreateContainer  = "CreateContainer"
	StartContainer   = "StartContainer"
	UpdateContainer  = "UpdateContainer"
	StopContainer    = "StopContainer"
	RemoveContainer  = "RemoveContainer"
	UpdateContainers = "UpdateContainers"
)

func (p *nriPlugin) dump(dir, event string, args ...any) {
	switch event {
	case RunPodSandbox, StopPodSandbox, RemovePodSandbox:
		if dir == in {
			if len(args) != 1 {
				nri.Errorf("%s %s <dump error, %d args, expected (pod)>", dir, event, len(args))
				return
			}

			pod, ok := args[0].(*api.PodSandbox)
			if !ok {
				nri.Errorf("%s %s <dump error, arg %T, expected (pod)>", dir, event, args[0])
				return
			}

			nri.Infof("%s %s %s/%s", dir, event, pod.GetNamespace(), pod.GetName())
			p.dumpDetails(dir, event, pod)
		} else {
			if len(args) != 1 {
				nri.Errorf("%s %s <dump error, %d args, expected (err/nil)>", dir, event, len(args))
				return
			}

			err := args[0]
			if err != nil {
				nri.Errorf("%s %s FAILED: %v", dir, event, err.(error))
				return
			}

			nri.Infof("%s %s", dir, event)
		}

	case CreateContainer, StartContainer, StopContainer, RemoveContainer:
		if dir == in {
			if len(args) != 2 {
				nri.Errorf("%s %s <dump error, %d args, expected (pod, container)>",
					dir, event, len(args))
				return
			}

			pod, ok := args[0].(*api.PodSandbox)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, expected (pod, container)>",
					dir, event, args[0], args[1])
				return
			}
			ctr, ok := args[1].(*api.Container)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, expected (pod, container)>",
					dir, event, args[0], args[1])
				return
			}

			nri.Infof("%s %s %s/%s/%s (%s)", dir, event,
				pod.GetNamespace(), pod.GetName(), ctr.GetName(), ctr.GetId())
			p.dumpDetails(dir, event, ctr)
		} else {
			if len(args) < 1 {
				nri.Errorf("%s %s <dump error, missing args>", dir, event)
				return
			}

			err := args[len(args)-1]
			if err != nil {
				nri.Errorf("%s %s FAILED: %v", dir, event, err.(error))
				return
			}

			nri.Infof("%s %s", dir, event)

			switch event {
			case CreateContainer:
				p.dumpDetails(dir, event, args[0])
				p.dumpDetails(dir, event, args[1])
			case StopContainer, UpdateContainer:
				p.dumpDetails(dir, event, args[0])
			}
		}

	case UpdateContainer:
		if dir == in {
			if len(args) != 3 {
				nri.Errorf("%s %s <dump error, %d args, expected (pod, container, resources)>",
					dir, event, len(args))
				return
			}

			pod, ok := args[0].(*api.PodSandbox)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, %T, expected (pod, container, resources)>",
					dir, event, args[0], args[1], args[2])
				return
			}
			ctr, ok := args[1].(*api.Container)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, %T, expected (pod, container, resources)>",
					dir, event, args[0], args[1], args[2])
				return
			}
			res, ok := args[2].(*api.LinuxResources)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, %T, expected (pod, container, resources)>",
					dir, event, args[0], args[1], args[2])
				return
			}

			nri.Infof("%s %s %s/%s/%s (%s)", dir, event,
				pod.GetNamespace(), pod.GetName(), ctr.GetName(), ctr.GetId())
			p.dumpDetails(dir, event, ctr)
			p.dumpDetails(dir, event, res)
		} else {
			if len(args) < 1 {
				nri.Errorf("%s %s <dump error, missing args>", dir, event)
				return
			}

			err := args[len(args)-1]
			if err != nil {
				nri.Errorf("%s %s FAILED: %v", dir, event, err.(error))
				return
			}

			nri.Infof("%s %s", dir, event)

			switch event {
			case CreateContainer:
				p.dumpDetails(dir, event, args[0])
				p.dumpDetails(dir, event, args[1])
			case StopContainer, UpdateContainer:
				p.dumpDetails(dir, event, args[0])
			}
		}

	case UpdateContainers: // post-config outgoing UpdateContainers
		if dir == out {
			if len(args) != 1 {
				nri.Errorf("%s %s <dump error, %d args, expected (update)>", dir, event, len(args))
				return
			}

			nri.Infof("%s %s", dir, event)
			p.dumpDetails(dir, event, args[0])
		} else {
			if len(args) != 1 {
				nri.Errorf("%s %s <dump error, %d args, expected (err/nil)>", dir, event, len(args))
				return
			}

			err := args[0]
			if err == nil {
				nri.Infof("%s %s", dir, event)
				return
			}

			nri.Errorf("%s %s FAILED: %v", dir, event, err.(error))
		}

	case Configure:
		if dir == in {
			if len(args) != 2 {
				nri.Errorf("%s %s <dump error, %d args, expected (runtime, version)>",
					dir, event, len(args))
				return
			}

			runtime, ok := args[0].(string)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, expected (runtime, version)>",
					dir, event, args[0], args[1])
				return
			}
			version, ok := args[1].(string)
			if !ok {
				nri.Errorf("%s %s <dump error, args %T, %T, expected (runtime, version)>",
					dir, event, args[0], args[1])
				return
			}

			nri.Infof("%s %s, runtime %s %s", dir, event, runtime, version)
		} else {
			nri.Infof("%s %s", dir, event)
		}

	case Synchronize:
		if dir == in {
			if len(args) != 2 {
				nri.Errorf("%s %s <dump error, %d args, expected (pods, containers)",
					dir, event, len(args))
			}

			nri.Infof("%s %s", dir, event)
			p.dumpDetails(dir, event, args[0])
			p.dumpDetails(dir, event, args[1])
		} else {
			if len(args) != 2 {
				nri.Errorf("%s %s <dump error, %d args, expected (updates, err/nil)",
					dir, event, len(args))
				return
			}

			err := args[1]
			if err != nil {
				nri.Errorf("%s %s FAILED: %v", dir, event, err.(error))
				return
			}

			nri.Infof("%s %s", dir, event)
			p.dumpDetails(dir, event, args[0])
		}

	default:
		nri.Infof("%s %s", dir, event)
	}
}

func (p *nriPlugin) dumpDetails(dir, event string, arg any) {
	// if debug is off for our debug source, we don't dump any details
	if !nri.DebugEnabled() {
		return
	}

	if dir == in {
		switch event {
		case RunPodSandbox, CreateContainer, UpdateContainer, Synchronize:
		default:
			// we only dump details for the requests listed above
			return
		}
	} else {
		switch event {
		case CreateContainer, UpdateContainer, StopContainer, Synchronize, UpdateContainers:
		default:
			// we only dump details for the responses listed above
			return
		}
	}

	switch obj := arg.(type) {
	case *api.PodSandbox:
		data := marshal("pod", obj)
		nri.DebugBlock(dir+"   <pod> ", "%s", data)

	case *api.Container:
		data := marshal("container", obj)
		nri.DebugBlock(dir+"   <ctr> ", "%s", data)

	case *api.LinuxResources:
		data := marshal("updated resources", obj)
		nri.DebugBlock(dir+"   <update> ", "%s", data)

	case *api.ContainerAdjustment:
		data := marshal("adjustment", obj)
		nri.DebugBlock(dir+"   <adjustment> ", "%s", data)

	case []*api.ContainerUpdate:
		for idx, update := range obj {
			data := marshal("update", update)
			nri.DebugBlock(dir+fmt.Sprintf("   <update #%d> ", idx), "%s", data)
		}

	case []*api.PodSandbox:
		for idx, pod := range obj {
			data := marshal("pod", pod)
			nri.DebugBlock(dir+fmt.Sprintf("   <pod #%d> ", idx), "%s", data)
		}

	case []*api.Container:
		for idx, ctr := range obj {
			data := marshal("container", ctr)
			nri.DebugBlock(dir+fmt.Sprintf("   <ctr #%d> ", idx), "%s", data)
		}
	default:
		nri.DebugBlock(dir+"   <unknown data of type> ", "%s", fmt.Appendf(nil, "%T", arg))
	}
}

func marshal(kind string, obj any) []byte {
	data, err := yaml.Marshal(obj)
	if err != nil {
		data = fmt.Appendf(nil, "<failed to marshal details of %s (%T): %v>", kind, obj, err)
	}
	return data
}

const (
	SpanTagRuntimeName    = "runtime.name"
	SpanTagRuntimeVersion = "runtime.version"
	SpanTagNamespace      = "pod.namespace"
	SpanTagPodID          = "pod.id"
	SpanTagPodUID         = "pod.uid"
	SpanTagPodName        = "pod.name"
	SpanTagCtrID          = "container.id"
	SpanTagCtrName        = "container.name"
)

func podSpanTags(pod *api.PodSandbox) []tracing.KeyValue {
	namespace, podName := pod.GetNamespace(), pod.GetName()
	return []tracing.KeyValue{
		tracing.Attribute(SpanTagNamespace, namespace),
		tracing.Attribute(SpanTagPodID, pod.GetId()),
		tracing.Attribute(SpanTagPodUID, pod.GetUid()),
		tracing.Attribute(SpanTagPodName, podName),
	}
}

func containerSpanTags(pod *api.PodSandbox, ctr *api.Container) []tracing.KeyValue {
	return append(podSpanTags(pod),
		tracing.Attribute(SpanTagCtrID, ctr.GetId()),
		tracing.Attribute(SpanTagCtrName, ctr.GetName()),
	)
}

// runPostAllocateHooks runs the necessary hooks after allocating resources for some containers.
func (p *nriPlugin) runPostAllocateHooks(method string, created cache.Container) error {
	m := p.resmgr
	for _, c := range m.cache.GetPendingContainers() {
		if c == created {
			if err := m.control.RunPreCreateHooks(c); err != nil {
				nri.Warnf("%s pre-create hook failed for %s: %v",
					method, c.PrettyName(), err)
			}
			continue
		}

		switch c.GetState() {
		case cache.ContainerStateRunning, cache.ContainerStateCreated:
			if err := m.control.RunPostUpdateHooks(c); err != nil {
				nri.Warnf("%s post-update hook failed for %s: %v",
					method, c.PrettyName(), err)
			}
		default:
			nri.Warnf("%s: skipping container %s (in state %v)", method,
				c.PrettyName(), c.GetState())
		}
	}
	return nil
}

// runPostStartHooks runs the necessary hooks after having started a container.
func (p *nriPlugin) runPostStartHooks(method string, c cache.Container) error {
	m := p.resmgr
	if err := m.control.RunPostStartHooks(c); err != nil {
		nri.Errorf("%s: post-start hook failed for %s: %v", method, c.PrettyName(), err)
	}
	return nil
}

// runPostReleaseHooks runs the necessary hooks after releasing resources of some containers
func (p *nriPlugin) runPostReleaseHooks(method string, released ...cache.Container) error {
	m := p.resmgr
	for _, c := range released {
		if err := m.control.RunPostStopHooks(c); err != nil {
			nri.Warnf("post-stop hook failed for %s: %v", c.PrettyName(), err)
		}
	}
	for _, c := range m.cache.GetPendingContainers() {
		switch state := c.GetState(); state {
		case cache.ContainerStateStale, cache.ContainerStateExited:
			if err := m.control.RunPostStopHooks(c); err != nil {
				nri.Warnf("post-stop hook failed for %s: %v", c.PrettyName(), err)
			}
		case cache.ContainerStateRunning, cache.ContainerStateCreated:
			if err := m.control.RunPostUpdateHooks(c); err != nil {
				nri.Warnf("post-update hook failed for %s: %v", c.PrettyName(), err)
			}
		default:
			nri.Warnf("%s: skipping pending container %s (in state %v)",
				method, c.PrettyName(), c.GetState())
		}
	}
	return nil
}
