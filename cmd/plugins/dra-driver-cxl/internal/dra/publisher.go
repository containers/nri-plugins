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

package dra

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/provenance"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// Publisher publishes the ResourceSlices of the node of cxl.nri.io. It
// publishes one pool named after the node, in slices of at most 128
// devices, owned by the Node.
//
// Identity: one per process, for the node.
//
// States: the table, which holds the devices of the last scan. The
// publisher is not started (the scans set the table and nothing is
// published), started (the first publish of the publisher goroutine starts
// the controller of the node's slices, and then every scan is published) or
// stopped (nothing is published). A latch records that the API server drops
// nodeAllocatableResources. newPublisher sets the configuration.
//
// Transitions: a scan sets the table. Scans run at the start, on udev
// events, on the watch's ticks, and after the Prepares and Unprepares that
// changed the records. Only one scan runs at a time, from the list of the
// pool slices to the publish. The controller's first report of a dropped
// nodeAllocatableResources sets the latch. From then on, the publisher
// publishes the table without that field. Publishing an unchanged table
// writes nothing to the API server, because the controller writes only a
// slice that differs.
//
// Invariants: the publisher never publishes a pool device or a HELD memdev
// as a local one. The devices are sorted by name, so their order is not a
// change. It publishes no local memdev before a list of the pool slices
// has succeeded.
//
// Persistence: none. The publisher derives the table from the kernel, the
// provenance records and the records of the local memdevs.
//
// Locks and waits: scanMu serializes the scans, the publishes and the
// changes of the controller, so that nothing publishes after Stop. It is
// held across the API server lists (time-bounded) and across the first
// publish. That publish waits for the controller's informer until it has
// synced or Stop is called. mu guards the table, the controller and the
// latch. It is never held across a scan or a publish.
type Publisher struct {
	opts publishOptions

	scanMu  sync.Mutex
	scanned atomic.Int64

	// mu guards the fields below up to triggerMu. It is a leaf lock.
	mu      sync.Mutex
	devices devicesInfo
	// published is the table of the last publication, nil before the
	// first.
	published devicesInfo
	// ctl publishes the node's slices. It is nil before the first publish and
	// after Stop.
	ctl *resourceslice.Controller
	// noAllocatable tells that the API server drops
	// nodeAllocatableResources.
	noAllocatable bool
	// logged holds the messages of the ctl errors that the publisher logged,
	// with the time.
	logged map[string]time.Time
	// cancel ends the context of the publisher goroutine and ctl. done is
	// closed when the goroutine has returned. Both are nil before Start.
	cancel context.CancelFunc
	done   chan struct{}

	// triggerMu guards the fields below. It is a leaf lock.
	triggerMu     sync.Mutex
	pending       bool // a scan is asked for
	pendingUrgent bool // a scan that is not periodic is asked for
	trigger       chan struct{}
	stopped       bool
}

// publishOptions are the settings of a Publisher.
type publishOptions struct {
	// Config holds the driver's configuration settings. They are fixed for the
	// life of the publisher.
	Config PublishConfig
	// NodeName is the node of the slice, and Client publishes it.
	NodeName string
	Client   coreclientset.Interface
	// Scan returns a snapshot of the node's kernel objects.
	Scan func(ctx context.Context) (*kernel.Snapshot, error)
	// Watcher knows the provenance of the memdevs. It is nil for no pool.
	Watcher *provenance.Watcher
	// PoolSerials returns the serials of the pool driver's devices. It is nil
	// without a pool driver.
	PoolSerials func() map[uint64]bool
	// Store has the records of the local memdevs. Probes returns the results
	// of the address line probes, and BlockSize returns the memory block size.
	Store     *store.Store
	Probes    func() map[state.Serial]state.Probe
	BlockSize func() (uint64, error)
}

// PublishConfig holds the driver's configuration settings that the
// publisher applies.
type PublishConfig struct {
	// IgnoreDevices are memdevs that the publisher never publishes.
	// SharedDevices are the local memdevs that it publishes as shared devices.
	IgnoreDevices, SharedDevices []MemdevSpec
	// IgnoreRegions and IgnoreNUMANodes are the regions and NUMA nodes that
	// the publisher does not publish.
	IgnoreRegions   []string
	IgnoreNUMANodes []int
	// IgnoreDRAM tells the publisher not to publish the node's DRAM.
	IgnoreDRAM bool
	// PublishLeaseDevice tells the publisher to publish the lease device.
	PublishLeaseDevice bool
	// local has the settings of the local memdevs. The publisher publishes
	// the local memdevs if they are managed. NewNode sets local to
	// NodeOptions.Local, which the Prepares use too. So the node publishes
	// only what it can prepare.
	local LocalConfig
}

// usableSize returns the configured usable size of a memdev, or 0 if
// local.UsableSize is nil.
func (c *PublishConfig) usableSize(memdev string, serial uint64) uint64 {
	if c.local.UsableSize == nil {
		return 0
	}
	return c.local.UsableSize(memdev, serial)
}

// newPublisher returns the publisher of the node's ResourceSlices. It is
// built from the scans of opts.Scan and the records of opts.Store. It
// publishes after Start.
func newPublisher(opts publishOptions) (*Publisher, error) {
	if opts.Store == nil || opts.Scan == nil || opts.NodeName == "" {
		return nil, errors.New("the publisher needs the state store, the scan of the devices and the node name")
	}
	return &Publisher{opts: opts, devices: devicesInfo{}, logged: map[string]time.Time{}, trigger: make(chan struct{}, 1)}, nil
}

// Published returns the devices of the last publication, by name. Before
// the first publication, it returns the devices of the last scan.
func (p *Publisher) Published() devicesInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.published == nil {
		return p.devices
	}
	return p.published
}

// PublishedDevice returns the ResourceSlice device of the local memdev with
// the serial in Published, false if there is none.
func (p *Publisher) PublishedDevice(serial uint64) (resourcev1.Device, bool) {
	for name, d := range p.Published() {
		if m, ok := d.Dev.(*Memdev); ok && m.Serial == serial {
			return LocalMemdevDevice(name, m), true
		}
	}
	return resourcev1.Device{}, false
}

// Devices returns the devices of the last scan, by name.
func (p *Publisher) Devices() devicesInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.devices
}

// SetDevices sets the devices of the table, as a scan does.
func (p *Publisher) SetDevices(devs devicesInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.devices = devs
}

// LastScan returns the time of the last scan, or of the start.
func (p *Publisher) LastScan() time.Time {
	return time.Unix(0, p.scanned.Load())
}

// Resources returns the resources of the node's ResourceSlices: the table's
// devices, sorted by name.
func (p *Publisher) Resources() resourceslice.DriverResources {
	p.mu.Lock()
	devs, noAllocatable := p.devices, p.noAllocatable
	p.mu.Unlock()
	return p.resourcesOf(devs, noAllocatable)
}

// resourcesOf returns the resources of the node's ResourceSlices for the
// devices of a table. The devices are sorted by name, in slices of at most
// ResourceSliceMaxDevices, with one empty slice for no devices. If
// noAllocatable is set, it leaves out nodeAllocatableResources.
//
// The lower limit ResourceSliceMaxDevicesWithAdvancedFeatures does not
// apply, because the devices use no taints, consumed counters or list
// attributes.
func (p *Publisher) resourcesOf(devs devicesInfo, noAllocatable bool) resourceslice.DriverResources {
	out := resources(devs)
	if noAllocatable {
		for i := range out {
			out[i].NodeAllocatableResources = nil
		}
	}
	var pool resourceslice.Pool
	for chunk := range slices.Chunk(out, resourcev1.ResourceSliceMaxDevices) {
		pool.Slices = append(pool.Slices, resourceslice.Slice{Devices: chunk})
	}
	if len(pool.Slices) == 0 {
		pool.Slices = []resourceslice.Slice{{}}
	}
	return resourceslice.DriverResources{Pools: map[string]resourceslice.Pool{p.opts.NodeName: pool}}
}

// Scan scans the node and sets the table, without publishing it.
func (p *Publisher) Scan(ctx context.Context) error {
	p.scanMu.Lock()
	defer p.scanMu.Unlock()
	defer p.scanned.Store(time.Now().UnixNano())
	devs, err := p.scan(ctx)
	if err != nil {
		return err
	}
	p.SetDevices(devs)
	return nil
}

// Start starts the publisher goroutine. The goroutine's first publish of the
// table starts the controller of the node's slices. After that, it scans and
// publishes when Trigger asks for it, until ctx ends or Stop is called. Start
// does not wait for the API server. The driver calls it once, and never after
// Stop.
func (p *Publisher) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	p.mu.Lock()
	p.cancel, p.done = cancel, done
	p.mu.Unlock()
	p.scanned.Store(time.Now().UnixNano())
	go func() {
		defer close(done)
		p.run(ctx)
	}()
}

// Stop stops the publisher goroutine and the controller of the node's
// slice, and waits for them. The published slice stays. It does nothing
// for a nil publisher.
func (p *Publisher) Stop() {
	if p == nil {
		return
	}
	p.triggerMu.Lock()
	if !p.stopped {
		p.stopped = true
		close(p.trigger)
	}
	p.triggerMu.Unlock()
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
	p.scanMu.Lock()
	p.mu.Lock()
	ctl := p.ctl
	p.ctl = nil
	p.mu.Unlock()
	p.scanMu.Unlock()
	ctl.Stop() // nil-safe
}

// Trigger asks the publisher goroutine for a scan and a publish. A periodic
// one logs at klog V(4) unless it changed the devices. A scan that is
// already asked for covers the new one.
func (p *Publisher) Trigger(_ context.Context, periodic bool) {
	p.triggerMu.Lock()
	defer p.triggerMu.Unlock()
	if p.stopped {
		return
	}
	p.pending = true
	p.pendingUrgent = p.pendingUrgent || !periodic
	select {
	case p.trigger <- struct{}{}:
	default:
	}
}

// run makes the first publish. Then it scans and publishes at every
// trigger until ctx ends or Stop is called.
func (p *Publisher) run(ctx context.Context) {
	p.scanMu.Lock()
	err := p.publish(ctx)
	p.scanMu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			klog.Errorf("publisher: %v", err)
		}
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-p.trigger:
			if !ok {
				return
			}
			p.triggerMu.Lock()
			pending, urgent := p.pending, p.pendingUrgent
			p.pending, p.pendingUrgent = false, false
			p.triggerMu.Unlock()
			if pending {
				p.Rescan(ctx, !urgent)
			}
		}
	}
}

// Rescan scans the node, sets the table and publishes it if the publisher
// runs. A periodic rescan logs at klog V(4) unless it changed the devices.
// A failed scan keeps the table.
func (p *Publisher) Rescan(ctx context.Context, periodic bool) {
	p.scanMu.Lock()
	defer p.scanMu.Unlock()
	defer p.scanned.Store(time.Now().UnixNano())
	logf := klog.Infof
	if periodic {
		logf = klog.V(4).Infof
	}
	logf("publisher: rescanning devices")
	devs, err := p.scan(ctx)
	if err != nil {
		klog.Errorf("publisher: %v", err)
		return
	}
	p.mu.Lock()
	changed := !slices.Equal(slices.Sorted(maps.Keys(p.devices)), slices.Sorted(maps.Keys(devs)))
	p.devices = devs
	publishing := p.ctl != nil
	p.mu.Unlock()
	if periodic && changed {
		logf = klog.Infof
		logf("publisher: the periodic rescan changed the devices")
	}
	if !publishing {
		return
	}
	if err := p.publish(ctx); err != nil {
		klog.Errorf("publisher: publishing: %v", err)
		return
	}
	logf("publisher: published %d devices", len(devs))
}

// publish publishes the table. The first publish starts the controller of
// the node's slices, which runs until ctx ends, and waits until the
// controller's informer has synced. Later publishes update the controller
// and do not wait for the API server. It needs scanMu held.
func (p *Publisher) publish(ctx context.Context) error {
	p.mu.Lock()
	table, noAllocatable, ctl := p.devices, p.noAllocatable, p.ctl
	p.mu.Unlock()
	res := p.resourcesOf(table, noAllocatable)
	n := 0
	for _, s := range res.Pools[p.opts.NodeName].Slices {
		for i := range s.Devices {
			klog.V(5).Infof("publisher: device %s: %+v", s.Devices[i].Name, s.Devices[i])
		}
		n += len(s.Devices)
	}
	klog.Infof("publisher: publishing %d devices", n)
	if ctl != nil {
		ctl.Update(&res) // Update makes a deep copy.
	} else {
		ctl, err := p.startController(ctx, &res)
		if err != nil {
			return fmt.Errorf("start ResourceSlice controller: %w", err)
		}
		p.mu.Lock()
		p.ctl = ctl
		p.mu.Unlock()
	}
	p.mu.Lock()
	p.published = table
	p.mu.Unlock()
	return nil
}

// scan returns the devices to publish from a scan of the node. It notes the
// serials of the pool driver's devices and of the pool slices, and it
// leaves out the memdevs that are held or remembered as pool devices.
func (p *Publisher) scan(ctx context.Context) (devicesInfo, error) {
	cfg, poolSerials := p.ScanInput(ctx)
	return p.scanWith(ctx, cfg, poolSerials)
}

// ScanWith scans the node with the configuration and the pool device
// serials that ScanInput returned, and sets the table without publishing
// it.
func (p *Publisher) ScanWith(ctx context.Context, cfg PublishConfig, poolSerials map[uint64]bool) error {
	p.scanMu.Lock()
	defer p.scanMu.Unlock()
	defer p.scanned.Store(time.Now().UnixNano())
	devs, err := p.scanWith(ctx, cfg, poolSerials)
	if err != nil {
		return err
	}
	p.SetDevices(devs)
	return nil
}

// scanRetries is the number of scans that scanWith makes when the local
// memdev records or the prepared pool serials change during a scan.
const scanRetries = 3

// scanWith returns the devices to publish from a scan of the node, with the
// configuration and the pool device serials that ScanInput returned. The
// scan reads the kernel and then the records. A commit between the two can
// destroy a region and remove the records of its memdev, and then the region
// looks like one that the driver did not make. A pool Prepare during the
// scan can make a memdev a pool device that the serials do not name yet. So
// scanWith scans again if the uses of the local memdevs changed during the
// scan, or if the pool driver prepared a serial that the serials did not
// have (it records the new serials). It fails if the scans keep changing. A
// commit after scanWith has read the records does not matter: the devices are
// those of the node at that moment, and the change asks for another scan.
func (p *Publisher) scanWith(ctx context.Context, cfg PublishConfig, poolSerials map[uint64]bool) (devicesInfo, error) {
	for range scanRetries {
		before := p.localMemdevs()
		snap, err := p.opts.Scan(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to detect devices: %w", err)
		}
		ours := p.ours()
		local := p.LocalRecords()
		if p.opts.PoolSerials != nil {
			if prepared := p.opts.PoolSerials(); !isSubset(prepared, poolSerials) {
				klog.V(3).Info("publisher: the pool driver prepared a memdev during the scan, scanning again")
				p.opts.Watcher.NotePrepared(prepared)
				poolSerials = maps.Clone(poolSerials)
				maps.Copy(poolSerials, prepared)
				continue
			}
		}
		if local != nil && !maps.EqualFunc(before, local.Memdevs, func(a, b localMemdev) bool {
			return a.Shared == b.Shared && a.Persistent == b.Persistent && slices.Equal(a.Claims, b.Claims)
		}) {
			klog.V(3).Info("publisher: the local memdev records changed during the scan, scanning again")
			continue
		}
		gated, held := p.opts.Watcher.Gate(ctx, snap, poolSerials, local.claims())
		if len(snap.Regions) == 0 {
			klog.Info("No region devices detected")
		}
		hollowRegions.observe(snap.Regions, ours)
		return BuildDevices(cfg, snap, gated, held, local), nil
	}
	return nil, errors.New("failed to detect devices: the local memdev records or the prepared pool serials kept changing during the scan")
}

// isSubset tells whether the set a has no serial that the set b lacks.
func isSubset(a, b map[uint64]bool) bool {
	for s := range a {
		if !b[s] {
			return false
		}
	}
	return true
}

// ours returns a function that tells whether the records have the region
// with the name as one of the device engine.
func (p *Publisher) ours() func(name string) bool {
	r := &p.opts.Store.Snapshot().Records
	return func(name string) bool {
		reg := r.Region(state.RegionRef(name))
		return reg != nil && reg.Ours()
	}
}

// ScanInput returns the configuration and the pool device serials for a
// scan. The serials are the memdevs that the pool driver prepares, the
// devices that pool controllers publish, and the remembered pool device
// serials. While the devices of the pool controllers are not known, the
// returned configuration publishes no local memdevs.
func (p *Publisher) ScanInput(ctx context.Context) (PublishConfig, map[uint64]bool) {
	serials := map[uint64]bool{}
	if p.opts.PoolSerials != nil {
		maps.Copy(serials, p.opts.PoolSerials())
	}
	w := p.opts.Watcher
	w.NotePrepared(serials)
	remote, known := w.ListPoolSerials(ctx)
	for s := range remote {
		serials[s] = true
	}
	cfg := p.opts.Config
	if known || !cfg.local.Managed {
		return cfg, serials
	}
	klog.Warning("not publishing local memdevs: the devices of the pool controllers are not known")
	cfg.local.Managed = false
	return cfg, serials
}

// LocalRecords returns the uses of the local memdevs in the records, the
// memory block size and the probed usable sizes. It returns nil if the
// local memdevs are not managed.
func (p *Publisher) LocalRecords() *localRecords {
	if !p.opts.Config.local.Managed {
		return nil
	}
	snap := &localRecords{Memdevs: p.localMemdevs(), Probed: map[uint64]uint64{}}
	if p.opts.Probes != nil {
		for serial, pr := range p.opts.Probes() {
			snap.Probed[uint64(serial)] = pr.UsableSize
		}
	}
	if p.opts.BlockSize != nil {
		snap.BlockSize, _ = p.opts.BlockSize()
	}
	return snap
}

// localMemdevs returns the uses of the local memdevs in the records, by
// serial.
func (p *Publisher) localMemdevs() map[uint64]localMemdev {
	memdevs := map[uint64]localMemdev{}
	r := &p.opts.Store.Snapshot().Records
	for i := range r.Memdevs {
		m := &r.Memdevs[i]
		if m.Source != state.SourceLocal {
			continue
		}
		u := localMemdev{Shared: m.Facts.Shared, Persistent: m.Facts.Persistent, Claims: []string{}}
		for _, ref := range m.Grants {
			if !slices.Contains(u.Claims, ref.Claim) {
				u.Claims = append(u.Claims, ref.Claim)
			}
		}
		slices.Sort(u.Claims)
		memdevs[uint64(m.Serial)] = u
	}
	return memdevs
}
