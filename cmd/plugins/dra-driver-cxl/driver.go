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

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/containers"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/dra"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/engine"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/leases"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/provenance"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// driver is the running CXL DRA driver and its parts.
type driver struct {
	// nri is the NRI plugin, nil when NRI did not start.
	nri *containers.Plugin
	// local is the cxl.nri.io plugin. pool is the pool driver plugin, nil
	// when it is disabled. publisher publishes the node's ResourceSlices.
	// watcher watches the pool devices, nil without a client.
	local     *dra.Plugin
	pool      *dra.Plugin
	publisher *dra.Publisher
	watcher   *provenance.Watcher
	// stopBroker stops the lease broker, nil when lending is disabled.
	stopBroker func()
	// closeStore writes the pending commits of the state store and
	// closes it.
	closeStore func()
	// cancelRun cancels the context of the parts that run until Shutdown:
	// the NRI stub, the kubelet helpers, the publisher, the watcher and
	// the periodic passes.
	cancelRun func()
	// stop ends the driver's periodic passes when it is closed. passes
	// tracks their goroutines.
	stop   chan struct{}
	passes sync.WaitGroup
	// fatal receives the first fatal error of the kubelet plugins. Then
	// run stops the driver and the process exits with a non-zero code.
	fatal chan error
	// events are the kernel objects' uevents, nil without them.
	// stopEvents stops them.
	events     kernelEvents
	stopEvents func()
}

// loadDriverConfig returns the configuration from the --config file and
// logs the container defaults and the filesystem types.
func loadDriverConfig(cxlFlags *flags) (*DriverConfig, error) {
	configStr, err := readConfig(cxlFlags.Config)
	if err != nil {
		return nil, err
	}
	driverConfig, err := newDriverConfigFromString(configStr)
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	driverConfig.logDefaults()
	driverConfig.logFSTypes()
	return driverConfig, nil
}

// newBroker returns the lease broker for the lease claims and the leases in
// the store st, or nil when lending is disabled. It connects the broker to
// the cxl.nri.io plugin of node, which tells the broker about its lease
// claims.
func newBroker(config *pluginConfig, cxlFlags *flags, driverConfig *DriverConfig, st *store.Store, node *dra.Node, k *kernel.Kernel) (*leases.Broker, error) {
	if !cxlFlags.Leases {
		return nil, nil
	}
	b, err := leases.New(leases.Options{
		Store:           st,
		Client:          config.LeaseClient,
		NodeName:        config.Flags.NodeName,
		DataDir:         config.KubeletPluginDir,
		CLI:             cxlFlags.LeaseCLI,
		Image:           cxlFlags.LeaseCompanionImage,
		WaitDefault:     cxlFlags.LeaseWait,
		PoolDriver:      node.Pool.Name(),
		Limits:          cxlFlags.LeaseLimits,
		MountPoints:     func() ([]string, error) { return mountPoints(k) },
		OpenDevice:      k.OpenDevice,
		PublishedDevice: publishedDevice(node),
	})
	if err != nil {
		return nil, err
	}
	node.Local.SetLeases(b)
	node.Local.OnRegistered(func() { b.KubeletRegistered(device.DriverName) })
	node.Pool.OnRegistered(func() { b.KubeletRegistered(node.Pool.Name()) })
	return b, nil
}

// mountPoints returns the mount points of the mount namespace that k reads.
func mountPoints(k *kernel.Kernel) ([]string, error) {
	mounts, err := k.Mounts()
	if err != nil {
		return nil, err
	}
	points := make([]string, 0, len(mounts))
	for _, m := range mounts {
		points = append(points, m.Target)
	}
	return points, nil
}

// publishedDevice returns a function that finds the driver name and the
// device of a serial. It finds the local memdev that node publishes, or else
// a device in the last list of the pool ResourceSlices, and returns nil if
// there is none.
func publishedDevice(node *dra.Node) func(serial uint64) (string, *resourcev1.Device) {
	return func(serial uint64) (string, *resourcev1.Device) {
		if d, ok := node.Publisher.PublishedDevice(serial); ok {
			return device.DriverName, &d
		}
		if pool := node.Pool.Name(); pool != "" {
			if d, ok := node.Watcher.PoolDevice(serial); ok {
				return pool, &d
			}
		}
		return "", nil
	}
}

// wireLenders sets the lenders of the companion claims of both drivers of
// node, the NRI plugin nri and the broker. It sets none when lending is
// disabled, and then it does not revoke an earlier lend. It returns the
// containers for the broker's requests: nri, or nil when NRI did not start.
// With nil, lease requests and companion claims fail with
// errLendingUnavailable.
func wireLenders(nri *containers.Plugin, broker *leases.Broker, node *dra.Node) leases.Containers {
	var lender leases.Containers
	var nodes dra.NUMALender
	if nri != nil {
		lender, nodes = nri, nri
	}
	if broker != nil {
		node.SetLenders(nodes, broker)
	} else {
		node.SetLenders(nil, nil)
	}
	return lender
}

// startPlugins registers the kubelet plugins of cxl.nri.io and the pool
// driver. It starts the publisher of the node's ResourceSlices and the
// watcher of the pool devices.
func (d *driver) startPlugins(ctx context.Context, config *pluginConfig, node *dra.Node) error {
	klog.Infof(`Starting DRA driver kubelet plugin
RegistrarDirectoryPath: %v
PluginDataDirectoryPath: %v`,
		config.KubeletPluginsRegistryDir,
		config.KubeletPluginDir)

	if err := node.Local.Start(ctx,
		kubeletplugin.KubeClient(config.Client),
		kubeletplugin.NodeName(config.Flags.NodeName),
		kubeletplugin.DriverName(device.DriverName),
		kubeletplugin.RegistrarDirectoryPath(config.KubeletPluginsRegistryDir),
		kubeletplugin.PluginDataDirectoryPath(config.KubeletPluginDir),
	); err != nil {
		return err
	}
	if err := startPoolDriver(ctx, config, node.Pool); err != nil {
		node.Local.Stop()
		return err
	}
	node.Publisher.Start(ctx)
	go node.Watcher.Watch(ctx, node.Publisher.Trigger, node.Publisher.LastScan)
	return nil
}

// staleBindPeriod is how often the driver unmounts the stale lease binds
// again between releases.
const staleBindPeriod = 60 * time.Second

// newKernel returns the kernel of the node. The kernel logs its actions,
// logs the details of its lookups at klog V(3), and logs unexpected system
// call results as warnings.
func newKernel() *kernel.Kernel {
	k := kernel.New()
	k.Logf = func(format string, args ...any) { klog.InfofDepth(1, "kernel: "+format, args...) }
	k.Debugf = func(format string, args ...any) { klog.V(3).InfofDepth(1, "kernel: "+format, args...) }
	k.Sys = &kernel.SysCalls{
		DevRoot: k.DevRoot,
		Logf:    func(format string, args ...any) { klog.WarningfDepth(1, "kernel: "+format, args...) },
	}
	return k
}

// kernelEvents are the uevents of the kernel objects. They wake the waits of
// the kernel package, and their stable signal starts the rescans.
type kernelEvents interface {
	kernel.Events
	Start()
	Stop()
	Stable() <-chan struct{}
}

// newKernelEvents returns the uevents of the kernel objects. Their stable
// signal comes after stableDuration without a uevent. Tests replace it.
var newKernelEvents = func(stableDuration time.Duration) (kernelEvents, error) {
	ev, err := kernel.NewUdevEvents(stableDuration)
	if err != nil {
		return nil, err
	}
	ev.Logf = func(format string, args ...any) { klog.Infof("kernel uevents: "+format, args...) }
	return ev, nil
}

// udevStableDuration is how long no uevent must arrive before the driver
// rescans the ResourceSlice.
const udevStableDuration = 200 * time.Millisecond

// wakeOnUevents starts one watch of the kernel objects' uevents so that
// they wake the waits of k early. The waits still poll. It returns the
// events, or nil if the watch failed and the waits only poll, and a
// function that stops the watch.
func wakeOnUevents(k *kernel.Kernel) (kernelEvents, func()) {
	ev, err := newKernelEvents(udevStableDuration)
	if err != nil {
		klog.Errorf("kernel uevents: %v: the waits for kernel objects only poll, and the ResourceSlice is not rescanned on uevents", err)
		return nil, func() {}
	}
	ev.Start()
	k.Events = ev
	return ev, ev.Stop
}

// repairPeriod is how often the NRI plugin's fence pass repeats the failed
// updates of the fenced containers' cpuset.mems.
const repairPeriod = 60 * time.Second

// startPass runs pass every period until Shutdown.
func (d *driver) startPass(period time.Duration, pass func()) {
	d.passes.Go(func() { everyPeriod(period, d.stop, pass) })
}

// everyPeriod runs pass every period until stop is closed.
func everyPeriod(period time.Duration, stop <-chan struct{}, pass func()) {
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			pass()
		}
	}
}

// startRescans starts rescans of the publisher on the stable signal of the
// uevents. It does nothing without uevents.
func (d *driver) startRescans(ctx context.Context) {
	if d.events == nil {
		return
	}
	d.passes.Go(func() { rescanLoop(d.stop, d.events.Stable(), func() { d.publisher.Trigger(ctx, false) }) })
}

// fenceOf returns the NRI plugin's function that fences a NUMA node, or nil
// when fencing is none. The device engine calls it before memory goes
// online.
func fenceOf(nri *containers.Plugin) func(ctx context.Context, node int) {
	if !nri.Fencing() {
		return nil
	}
	return nri.Fence
}

// startNRI connects the NRI plugin nri to the runtime and returns it. It
// returns nil when the plugin did not start, and then the driver runs
// without NRI. A Prepare of either driver waits for the first Synchronize.
// Without the lease broker (withBroker false) there are no lends to restore.
func startNRI(ctx context.Context, nri *containers.Plugin, config *pluginConfig, node *dra.Node, withBroker bool) *containers.Plugin {
	f := config.Flags
	c := containers.Connection{Name: f.NRIName, Idx: f.NRIIdx, Stub: config.NRIStub}
	if err := nri.Start(ctx, c); err != nil {
		klog.Warningf("Failed to start NRI plugin (continuing without it): %v", err)
		return nil
	}
	wait := func(ctx context.Context) error { return waitNRI(ctx, nri) }
	node.Local.SetWaitNRI(wait)
	node.Pool.SetWaitNRI(wait)
	if !withBroker {
		// There are no lends to restore.
		nri.LendsRestored()
	}
	return nri
}

// storeLockWait is how long the driver waits at start for another driver
// process to release the state store lock.
const storeLockWait = 2 * time.Minute

// openDriverStore opens the state store in the plugin data directory of
// cxl.nri.io and returns it with a function that closes it.
func openDriverStore(ctx context.Context, config *pluginConfig, cxlFlags *flags, bootID string) (*store.Store, func(), error) {
	// An old driver pod that still runs holds the lock, so wait until it
	// exits.
	ctx, cancel := context.WithTimeout(ctx, storeLockWait)
	defer cancel()
	st, err := store.Open(ctx, store.Options{Dir: config.KubeletPluginDir, BootID: bootID, NewState: cxlFlags.NewState})
	if err != nil {
		return nil, nil, fmt.Errorf("state store: %w", err)
	}
	return st, func() {
		if err := st.Close(); err != nil {
			klog.Errorf("closing the state store: %v", err)
		}
	}, nil
}

// nodeOptions returns the options of the DRA drivers of the node over the
// kernel k and the store st. Fence and Shutdown are not set.
func nodeOptions(config *pluginConfig, driverConfig *DriverConfig, k *kernel.Kernel, st *store.Store) dra.NodeOptions {
	f := config.Flags
	return dra.NodeOptions{
		Kernel:          k,
		Store:           st,
		Dir:             config.KubeletPluginDir,
		PoolDriver:      f.poolDriver(),
		LeaseFsRoot:     leases.LeaseFsRoot(config.KubeletPluginDir),
		CDIDir:          f.CDIRoot,
		NodeName:        f.NodeName,
		Client:          config.Client,
		Local:           driverConfig.localConfig(),
		Publish:         driverConfig.publishConfig(config.Flags.Leases),
		FSTypes:         driverConfig.fsTypes(),
		ProbeAddressing: driverConfig.verifyAddressing(),
		Timeouts:        engine.Timeouts{Memdev: f.PoolPrepareTimeout, Settle: f.PoolPrepareTimeout},
		Forget:          f.ForgetProvenance,
	}
}

// fenceSeed returns the NUMA nodes that the NRI plugin fences from the
// start. These are the nodes of the drivers' prepared claims. A lost store
// does not know the claims, so then the nodes are those of every online
// memory block of a CXL region.
func fenceSeed(ctx context.Context, st *store.Store, k *kernel.Kernel, drivers ...string) ([]int, error) {
	if st.Lost() == nil {
		return dra.NUMANodes(&st.Snapshot().Records, drivers...), nil
	}
	snap, err := k.ObserveTopology(ctx)
	if err != nil {
		return nil, fmt.Errorf("the NUMA nodes of CXL memory to fence: %w", err)
	}
	var nodes []int
	for _, b := range snap.Blocks {
		if b.State == kernel.BlockOnline && b.NUMANode >= 0 && !slices.Contains(nodes, b.NUMANode) {
			nodes = append(nodes, b.NUMANode)
		}
	}
	slices.Sort(nodes)
	klog.Warningf("the driver state is lost: fencing the NUMA nodes %v of online CXL memory", nodes)
	return nodes, nil
}

// startPoolDriver registers the pool driver as a second kubelet plugin. It
// does nothing if pool is nil.
func startPoolDriver(ctx context.Context, config *pluginConfig, pool *dra.Plugin) error {
	if pool == nil {
		return nil
	}
	return pool.Start(ctx,
		kubeletplugin.KubeClient(config.Client),
		kubeletplugin.NodeName(config.Flags.NodeName),
		kubeletplugin.DriverName(pool.Name()),
		kubeletplugin.RegistrarDirectoryPath(config.KubeletPluginsRegistryDir),
		kubeletplugin.PluginDataDirectoryPath(filepath.Join(filepath.Dir(config.KubeletPluginDir), pool.Name())),
	)
}

// nriPrepareWait bounds how long a Prepare waits for the first NRI
// Synchronize (waitNRI). It stays well below kubelet's 45 s timeout of the
// call, so kubelet gets the error and retries. Tests change it.
var nriPrepareWait = 30 * time.Second

// waitNRI waits until the NRI plugin has synchronized with the runtime, for
// at most nriPrepareWait, and returns an error on a timeout. It does not
// wait when nri is nil, because then the NRI plugin failed to start and the
// driver runs without it.
//
// A Prepare calls it because kubelet creates a pod's containers after it
// prepares their claims, also when a claim is prepared already. The NRI
// plugin sees a container that the runtime created before the plugin
// connected only in Synchronize, never in CreateContainer. Then the plugin
// never steers a container that its claims steer, and a fenced container
// runs with the fenced nodes until the first fence pass. After Synchronize
// has returned, the runtime creates no container before the plugin gets its
// CreateContainer. The lends need no restore, because a new container gets
// the kept lends of its leases when it is created.
func waitNRI(ctx context.Context, nri *containers.Plugin) error {
	if nri == nil {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, nriPrepareWait)
	defer cancel()
	if err := nri.WaitSynchronized(wctx); err != nil {
		return fmt.Errorf("%w: the containers of the claims would be created before the NRI plugin sees them; kubelet retries the Prepare", err)
	}
	return nil
}

// rescanLoop calls rescan at every signal of stable until stop is closed.
func rescanLoop(stop, stable <-chan struct{}, rescan func()) {
	for {
		select {
		case <-stop:
			return
		case <-stable:
			klog.V(3).Info("kernel uevents: sysfs stabilized, signaling rescan")
			rescan()
		}
	}
}

// Shutdown stops the driver. It marks NRI as stopping, then stops the
// periodic passes, the uevents, the kubelet plugins of both drivers, the
// broker, NRI, the publisher, the watcher and the store, in this order.
// It waits for a running pass to return before it closes the store.
func (d *driver) Shutdown() {
	klog.V(5).Info("Shutting down driver")

	// Mark NRI first. The runtime may close the NRI connection while the
	// rest stops, because the broker waits for its reconciles. That loses
	// nothing at this point.
	if d.nri != nil {
		d.nri.MarkStopping()
	}
	if d.stop != nil {
		close(d.stop)
	}
	if d.stopEvents != nil {
		d.stopEvents()
	}
	// Stop the kubelet plugins before NRI. Kubelet creates the containers
	// of a claim after its Prepare finished, and NRI would never see them.
	d.pool.Stop()
	d.local.Stop()
	if d.stopBroker != nil {
		d.stopBroker()
	}
	if d.nri != nil {
		d.nri.Stop()
	}
	d.publisher.Stop()
	if d.cancelRun != nil {
		d.cancelRun()
	}
	// A pass may still change devices. The closed store lets another
	// driver process start, so the pass must return first.
	d.passes.Wait()
	if d.closeStore != nil {
		d.closeStore()
	}
}
