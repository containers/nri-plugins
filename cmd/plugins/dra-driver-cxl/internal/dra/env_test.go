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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiSpecs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/engine"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/lend"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

const (
	// envNode and envNS are the node and the namespace of the claims.
	envNode = "node1"
	envNS   = "demo"
	// envPool is the DRA pool of the pool devices.
	envPool = "fake-cxl-pool"
	// The requester pod and container of the leases of companion claims.
	envPod    = "requester"
	envPodUID = "pod-uid-1"
	envCtr    = "app"

	mib = int64(1) << 20
	// envBlockSize is the memory block size of the fake kernel.
	envBlockSize = 128 * mib

	// The serials of the local memdevs: unshared (1 GiB of RAM), shared (1
	// GiB of RAM) and persistent (512 MiB of persistent memory).
	serialLocal  = 0xc100e2e1
	serialShared = 0xc100e2e2
	serialPmem   = 0xc100f5e1
	// The serials of the pool devices: one of volatile memory, one shared
	// and one of persistent memory.
	serialPoolX = 0xc1ee0001
	serialPoolS = 0xc1ae0001
	serialPoolP = 0xc1af0001

	// The status data of the pool devices.
	poolExclusiveData = `{"serial":"0xc1ee0001","shared":false,"size":268435456,"host":"n1"}`
	poolSharedData    = `{"serial":"0xc1ae0001","shared":true,"size":268435456}`
	poolPmemData      = `{"serial":"0xc1af0001","shared":true,"size":536870912,"persistent":true}`
	poolWriterData    = `{"serial":"0xc1af0001","shared":true,"size":536870912,"persistent":true,"exclusive":true}`
)

// MemoryConfigs of the tests.
const (
	cfgDax     = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"dax"}}`
	cfgDaxRO   = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"dax","readOnly":true}}`
	cfgNUMA    = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"numa"}}`
	cfgBlock   = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"block"}}`
	cfgBlockRO = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"block","readOnly":true}}`
	cfgFsRO    = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"fs"}}`
	cfgFsRW    = `{"apiVersion":"cxl.nri.io/v1alpha1","kind":"MemoryConfig","device":{"mode":"fs","readOnly":false}}`
)

// driverEnv is a node for the front-end tests. It has the fake kernel of
// pkg/cxl/kernel/fake, a store in a temporary directory with the views of
// the state files, and the drivers that NewNode creates with both sources
// over them. The kernel and the files survive a restart. The fakes of the
// lease broker and of NRI survive it too.
type driverEnv struct {
	t *testing.T
	k *fake.Fake
	// dir is the plugin data directory of cxl.nri.io and of the store.
	// poolDir is the plugin data directory of the pool driver.
	dir, poolDir, cdiDir string

	st    *store.Store
	node  *Node
	eng   *engine.Engine
	local *Plugin
	pool  *Plugin
	pub   *Publisher
	cache *cdiapi.Cache
	// rec is the result of the recovery at the last start.
	rec *engine.Recovered

	// memdevs are the local memdevs that the scans find, by serial.
	// extra has the other regions that the scans find, with their memdevs.
	memdevs map[uint64]kernel.MemdevInfo
	extra   kernel.Snapshot
	// fsTypes are the filesystem types that mode fs can mount.
	fsTypes []string
	// base are the fake's commands that ran before the drivers' commands.
	base string
	// client is the publisher's API server client, or nil for none.
	client coreclientset.Interface
	// memdevWait is the drivers' limit for a memdev to appear, or 0 for a
	// minute. It takes effect at the next start.
	memdevWait time.Duration

	// mu guards shared, events and onScan.
	mu sync.Mutex
	// shared are the local memdevs configured shared.
	shared map[uint64]bool
	// events are the calls to the broker and NRI fakes, in order.
	events []string
	// onScan is called at each scan of the publisher, or nil for nothing.
	// onWrite is called at the next store write (writeFault), or nil for
	// nothing.
	onScan  func()
	onWrite func() error

	// nodes and hooks are the lender of both drivers (lender.Set) after
	// lend. leases are the lease claims of cxl.nri.io after setLeases.
	nodes  *fakeNodes
	hooks  lend.LeaseHooks
	lent   bool
	leases *fakeLeaseClaims
}

// newDriverEnv returns a started node with the memdevs of the specs
// plugged. The scans of cxl.nri.io find the local memdevs (localSpecs).
func newDriverEnv(t *testing.T, localSpecs []fake.MemdevSpec, poolSpecs ...fake.MemdevSpec) *driverEnv {
	t.Helper()
	dir := t.TempDir()
	e := &driverEnv{
		t:       t,
		k:       fake.New(t),
		dir:     filepath.Join(dir, device.DriverName),
		poolDir: filepath.Join(dir, device.PoolDriverName),
		cdiDir:  filepath.Join(dir, "cdi"),
		memdevs: map[uint64]kernel.MemdevInfo{},
		shared:  map[uint64]bool{},
		fsTypes: slices.Clone(api.KnownFSTypes),
	}
	for _, d := range []string{e.dir, e.poolDir, e.cdiDir} {
		mustOK(t, os.MkdirAll(d, 0o755))
	}
	for _, s := range localSpecs {
		e.plugLocal(s)
	}
	for _, s := range poolSpecs {
		e.k.Plug(s)
	}
	e.base = e.k.Commands()
	t.Cleanup(func() {
		if e.st != nil {
			_ = e.st.Close()
		}
	})
	e.start()
	return e
}

// localSpec, sharedSpec and pmemSpec return the specs of the local memdevs.
func localSpec() fake.MemdevSpec  { return fake.MemdevSpec{Serial: serialLocal, Ram: 1 << 30} }
func sharedSpec() fake.MemdevSpec { return fake.MemdevSpec{Serial: serialShared, Ram: 1 << 30} }
func pmemSpec() fake.MemdevSpec {
	return fake.MemdevSpec{Serial: serialPmem, Pmem: 512 << 20, HostBridge: 24}
}

// poolSpec returns the spec of a pool device of volatile memory. poolPmemSpec
// returns the spec of a pool device of persistent memory.
func poolSpec(serial uint64) fake.MemdevSpec { return fake.MemdevSpec{Serial: serial} }
func poolPmemSpec(serial uint64) fake.MemdevSpec {
	return fake.MemdevSpec{Serial: serial, Pmem: 512 << 20}
}

// plugLocal hot-adds a local memdev that the scans find and returns the
// memdev's name memN.
func (e *driverEnv) plugLocal(spec fake.MemdevSpec) string {
	name := e.k.Plug(spec)
	ram, pmem := spec.Ram, spec.Pmem
	if ram == 0 && pmem == 0 {
		ram = 256 << 20
	}
	m := pubMem(name, spec.Serial, ram, 0)
	m.PmemSize = pmem
	e.memdevs[spec.Serial] = m
	return name
}

// setShared configures the local memdev with the serial as shared and
// restarts the drivers.
func (e *driverEnv) setShared(serial uint64) {
	e.mu.Lock()
	e.shared[serial] = true
	e.mu.Unlock()
	e.restart()
}

// isShared returns true if the local memdev is configured or used as shared.
func (e *driverEnv) isShared(serial uint64) bool {
	return e.node.isShared(state.Serial(serial))
}

// start starts the drivers on the env's kernel and files, as the process
// does at its start. It opens the store, creates the node with both sources
// and recovers it. Then it sets the lender and the lease claims of the env
// and writes the CDI specs.
func (e *driverEnv) start() {
	t := e.t
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{Dir: e.dir, BootID: e.k.BootID(), WriteFault: e.writeFault})
	mustOK(t, err)
	e.st = st
	e.node, err = NewNode(NodeOptions{
		Kernel:      e.k.Kernel(),
		Store:       st,
		Dir:         e.dir,
		PoolDriver:  device.PoolDriverName,
		LeaseFsRoot: e.leaseFsRoot(),
		CDIDir:      e.cdiDir,
		NodeName:    envNode,
		Client:      e.client,
		Local: LocalConfig{Managed: true, UsableSize: func(string, uint64) uint64 { return 0 },
			Coherent: func(string, uint64) bool { return false }},
		Publish: e.publishConfig(),
		Scan:    e.scan,
		FSTypes: e.fsTypes,
		Timeouts: engine.Timeouts{Memdev: cmp.Or(e.memdevWait, time.Minute), ProbeGrace: 20 * time.Millisecond, RegionRetry: 10 * time.Millisecond,
			Settle: time.Minute, LocalSettle: time.Minute, Restore: time.Minute, Holder: 50 * time.Millisecond,
			OfflineSettle: 20 * time.Millisecond, Offline: time.Minute},
	})
	mustOK(t, err)
	n := e.node
	e.eng, e.local, e.pool, e.pub, e.cache = n.Engine, n.Local, n.Pool, n.Publisher, n.cdi
	e.rec, err = n.Recover(ctx)
	mustOK(t, err)
	if e.lent {
		n.SetLenders(e.nodeLender(), e.hooks)
	}
	if e.leases != nil {
		e.local.SetLeases(e.leases)
	}
	mustOK(t, n.WriteCDI())
	e.check("started")
}

// restart closes the store to stop the drivers and starts them again on the
// same kernel and files. It returns the result of the recovery.
func (e *driverEnv) restart() *engine.Recovered {
	e.t.Helper()
	_ = e.st.Close()
	e.start()
	return e.rec
}

// reboot reboots the node and starts the drivers again. The reboot removes
// all kernel objects of the drivers but keeps the memdevs.
func (e *driverEnv) reboot() {
	e.t.Helper()
	e.k.Reboot()
	e.base = e.k.Commands()
	e.restart()
}

// leaseFsRoot returns the directory that holds the lease-fs directories.
func (e *driverEnv) leaseFsRoot() string {
	return filepath.Join(e.dir, "lease-fs")
}

// publishConfig returns the scan configuration. It publishes the local
// memdevs, the DRAM and the lease device, and it lists the shared memdevs.
func (e *driverEnv) publishConfig() PublishConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	var shared []string
	for _, s := range slices.Sorted(maps.Keys(e.shared)) {
		shared = append(shared, api.FormatSerial(s))
	}
	specs, err := ParseMemdevSpecs(shared)
	mustOK(e.t, err)
	return PublishConfig{local: LocalConfig{Managed: true}, PublishLeaseDevice: true, SharedDevices: specs}
}

// scan returns the snapshot (detected) for a scan of the publisher after it
// calls onScan.
func (e *driverEnv) scan(context.Context) (*kernel.Snapshot, error) {
	e.mu.Lock()
	onScan := e.onScan
	e.mu.Unlock()
	if onScan != nil {
		onScan()
	}
	return e.detected(), nil
}

// setOnScan sets the function that the env calls at each scan of the publisher.
func (e *driverEnv) setOnScan(fn func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onScan = fn
}

// detected returns the snapshot that a scan makes: the local memdevs, the
// extra regions and two NUMA nodes of DRAM.
func (e *driverEnv) detected() *kernel.Snapshot {
	d := &kernel.Snapshot{BlockSize: e.extra.BlockSize, Regions: e.extra.Regions, DaxDevices: e.extra.DaxDevices,
		Blocks: e.extra.Blocks, NUMANodes: []kernel.NUMANode{
			{ID: 0, HasMemory: true, MemTotal: 8 << 30}, {ID: 1, HasMemory: true, MemTotal: 8 << 30},
		}}
	for _, s := range slices.Sorted(maps.Keys(e.memdevs)) {
		d.Memdevs = append(d.Memdevs, e.memdevs[s])
	}
	d.Memdevs = append(d.Memdevs, e.extra.Memdevs...)
	return d
}

// rescan makes the publisher scan the node and set its devices.
func (e *driverEnv) rescan() {
	e.t.Helper()
	mustOK(e.t, e.pub.ScanWith(context.Background(), e.publishConfig(), e.pool.Serials()))
}

// addRegion adds a region on the node to the scans and returns the name of
// its device. The region existed before the driver. Its memdev mem9 has no
// RAM capacity and does not belong to the env.
func (e *driverEnv) addRegion(name string, node int, size uint64) string {
	pubRegion(&e.extra, name, node, size, 0xeeee)
	e.extra.Memdevs = append(e.extra.Memdevs, pubMem("mem9", 0xeeee, 0, 1))
	e.rescan()
	return fmt.Sprintf("%s-numa%d", name, node)
}

// lend sets the lender of both drivers. The nodes fake stands for NRI, and
// nil means that NRI is not connected. The hooks stand for the broker, and
// nil means that lending is disabled.
func (e *driverEnv) lend(nodes *fakeNodes, hooks lend.LeaseHooks) {
	e.nodes, e.hooks, e.lent = nodes, hooks, true
	e.node.SetLenders(e.nodeLender(), hooks)
}

// nodeLender returns the env's node lender, or nil if there is none.
func (e *driverEnv) nodeLender() NUMALender {
	if e.nodes == nil {
		return nil
	}
	return e.nodes
}

// lending sets the fakes of NRI and of the broker as the lender of both
// drivers and returns them.
func (e *driverEnv) lending() (*fakeNodes, *fakeHooks) {
	nodes, hooks := &fakeNodes{e: e}, &fakeHooks{e: e}
	e.lend(nodes, hooks)
	return nodes, hooks
}

// setLeases sets a fake of the broker's lease claims on cxl.nri.io and
// returns it.
func (e *driverEnv) setLeases() *fakeLeaseClaims {
	e.leases = &fakeLeaseClaims{e: e}
	e.local.SetLeases(e.leases)
	return e.leases
}

// check fails the test if the records or the kernel violate an invariant
// (Engine.Check with state.Check, for both sources). It also fails the
// test if a kernel object changed since the last check without a row in
// its table that allows the change.
func (e *driverEnv) check(what string) {
	e.t.Helper()
	snap, err := e.eng.Observe(context.Background())
	mustOK(e.t, err)
	for _, v := range e.eng.Check(snap, []state.Source{state.SourcePool, state.SourceLocal}, nil) {
		e.t.Errorf("%s: %s", what, v)
	}
	for _, line := range e.eng.UnknownSeen() {
		e.t.Errorf("%s: %s%s", what, engine.UnknownTransition, line)
	}
}

// prepare prepares a claim on the plugin as kubelet does, checks the
// invariants and returns the result.
func (e *driverEnv) prepare(p *Plugin, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	e.t.Helper()
	res, err := p.PrepareResourceClaims(context.Background(), []*resourcev1.ResourceClaim{claim})
	mustOK(e.t, err)
	e.check(p.Name() + ": prepared " + string(claim.UID))
	return res[claim.UID]
}

// mustPrepare prepares a claim, failing the test on an error.
func (e *driverEnv) mustPrepare(p *Plugin, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	e.t.Helper()
	res := e.prepare(p, claim)
	if res.Err != nil {
		e.t.Fatalf("%s: prepare %s: %v", p.Name(), claim.UID, res.Err)
	}
	return res
}

// unprepare unprepares the claim uid on the plugin as kubelet does. It uses
// the namespace and the name from the claim's record, and it checks the
// invariants afterwards.
func (e *driverEnv) unprepare(p *Plugin, uid string) error {
	e.t.Helper()
	claim := kubeletplugin.NamespacedObject{UID: types.UID(uid)}
	if prep := p.preparation(uid); prep != nil {
		claim.Namespace, claim.Name, _ = strings.Cut(prep.ClaimName, "/")
	}
	res, err := p.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{claim})
	mustOK(e.t, err)
	e.check(p.Name() + ": unprepared " + uid)
	return res[types.UID(uid)]
}

// mustUnprepare unprepares a claim, failing the test on an error.
func (e *driverEnv) mustUnprepare(p *Plugin, uid string) {
	e.t.Helper()
	if err := e.unprepare(p, uid); err != nil {
		e.t.Fatalf("%s: unprepare %s: %v", p.Name(), uid, err)
	}
}

// records returns the records of the store.
func (e *driverEnv) records() *state.Records {
	return &e.st.Snapshot().Records
}

// devices returns the devices of the plugin's preparation of the claim uid,
// in any state. It returns nil if there is no record.
func (e *driverEnv) devices(p *Plugin, uid string) []state.DeviceInfo {
	prep := e.preparation(p, uid)
	if prep == nil {
		return nil
	}
	return claimInfo(e.st.Snapshot(), prep, p.roots).Devices
}

// preparation returns the plugin's preparation of the claim uid, or nil if
// there is none.
func (e *driverEnv) preparation(p *Plugin, uid string) *state.Preparation {
	return e.records().Preparation(p.Name(), uid)
}

// stateOf returns the state of the plugin's preparation of the claim uid,
// or NONE if there is none.
func (e *driverEnv) stateOf(p *Plugin, uid string) state.PreparationState {
	if prep := e.preparation(p, uid); prep != nil {
		return prep.State
	}
	return state.PreparationNone
}

// wantState fails the test unless the plugin's preparation of the claim uid
// is in the state.
func (e *driverEnv) wantState(p *Plugin, uid string, want state.PreparationState) {
	e.t.Helper()
	if got := e.stateOf(p, uid); got != want {
		e.t.Fatalf("%s: claim %s is %s, expected %s", p.Name(), uid, got, want)
	}
}

// commands returns the commands that the fake ran since the last mark.
// newDriverEnv and mark set the mark.
func (e *driverEnv) commands() string {
	return e.k.CommandsSince(e.base)
}

// mark sets the point after which commands count as the test's commands.
func (e *driverEnv) mark() {
	e.base = e.k.Commands()
}

// wantNoCommands fails the test if the fake ran a command since the last
// mark.
func (e *driverEnv) wantNoCommands(what string) {
	e.t.Helper()
	if cmds := e.commands(); cmds != "" {
		e.t.Fatalf("%s: commands ran:\n%s", what, cmds)
	}
}

// wantClean fails the test unless nothing is prepared. It wants no
// preparation, grant, memdev or region record, no region in the kernel and
// no CDI spec.
func (e *driverEnv) wantClean() {
	e.t.Helper()
	r := e.records()
	if len(r.Preparations)+len(r.Grants)+len(r.Memdevs)+len(r.Regions) > 0 {
		e.t.Fatalf("records left: preparations %+v grants %+v memdevs %+v regions %+v", r.Preparations, r.Grants, r.Memdevs, r.Regions)
	}
	snap, err := e.k.Kernel().Observe(context.Background())
	mustOK(e.t, err)
	for _, ri := range snap.Regions {
		e.t.Errorf("region %s (%s) left", ri.Name, ri.State)
	}
	for _, name := range []string{device.ClaimsCDISpecName, device.PoolCDISpecName} {
		if spec := e.cdiSpec(name); spec != nil {
			e.t.Errorf("CDI spec %s left: %+v", name, spec.Devices)
		}
	}
}

// cdiSpec returns the CDI spec with the name from the disk, or nil if there
// is none.
func (e *driverEnv) cdiSpec(name string) *cdiSpecs.Spec {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.cdiDir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	mustOK(e.t, err)
	spec := &cdiSpecs.Spec{}
	mustOK(e.t, json.Unmarshal(data, spec))
	return spec
}

// cdiDevice returns the CDI device with the name from the plugin's spec on
// disk, or nil if there is none.
func (e *driverEnv) cdiDevice(p *Plugin, name string) *cdiSpecs.Device {
	e.t.Helper()
	spec := e.cdiSpec(p.Rules().CDISpecName())
	if spec == nil {
		return nil
	}
	for i := range spec.Devices {
		if spec.Devices[i].Name == name {
			return &spec.Devices[i]
		}
	}
	return nil
}

// cdiNames returns the names of the devices in the plugin's CDI spec on
// disk, in order.
func (e *driverEnv) cdiNames(p *Plugin) []string {
	e.t.Helper()
	var out []string
	if spec := e.cdiSpec(p.Rules().CDISpecName()); spec != nil {
		for _, d := range spec.Devices {
			out = append(out, d.Name)
		}
	}
	return out
}

// writeFault is the store's WriteFault hook. It runs onWrite once if the
// test has set it.
func (e *driverEnv) writeFault() error {
	e.mu.Lock()
	fn := e.onWrite
	e.onWrite = nil
	e.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// event records a call to a fake.
func (e *driverEnv) event(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, fmt.Sprintf(format, args...))
}

// takeEvents returns the calls to the fakes so far and clears them.
func (e *driverEnv) takeEvents() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.events
	e.events = nil
	return out
}

// wantEvents fails the test unless the calls to the fakes since the last
// takeEvents are the wanted ones, in order.
func (e *driverEnv) wantEvents(what string, want ...string) {
	e.t.Helper()
	if got := e.takeEvents(); !slices.Equal(got, want) {
		e.t.Fatalf("%s: calls\n%s\nexpected\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// localClaim returns a claim of cxl.nri.io that has the node's device dev
// allocated for the request "mem" and the opaque configs of cxl.nri.io.
// The claim consumes the given number of bytes. Zero means no consumed
// capacity, and a negative number means that many shares.
func localClaim(uid, dev string, consumed int64, configs ...string) *resourcev1.ResourceClaim {
	c := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: "claim-" + uid, Namespace: envNS},
		Status:     resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{}},
	}
	addLocalResult(c, "mem", dev, consumed)
	for _, params := range configs {
		addConfig(c, device.DriverName, nil, params)
	}
	return c
}

// addLocalResult adds an allocation result of cxl.nri.io for the request on
// the node's device dev to the claim. The consumed argument works as in
// localClaim.
func addLocalResult(c *resourcev1.ResourceClaim, request, dev string, consumed int64) *resourcev1.ResourceClaim {
	r := resourcev1.DeviceRequestAllocationResult{Request: request, Driver: device.DriverName, Pool: envNode, Device: dev}
	switch {
	case consumed > 0:
		r.ConsumedCapacity = map[resourcev1.QualifiedName]resource.Quantity{device.CapacityMemory: *resource.NewQuantity(consumed, resource.BinarySI)}
	case consumed < 0:
		r.ConsumedCapacity = map[resourcev1.QualifiedName]resource.Quantity{device.CapacityShares: *resource.NewQuantity(-consumed, resource.DecimalSI)}
	}
	c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results, r)
	return c
}

// addConfig adds an opaque configuration of the driver to the claim's
// allocation. It applies to the requests, or to all requests if the list
// is nil.
func addConfig(c *resourcev1.ResourceClaim, driver string, requests []string, params string) *resourcev1.ResourceClaim {
	c.Status.Allocation.Devices.Config = append(c.Status.Allocation.Devices.Config, resourcev1.DeviceAllocationConfiguration{
		Source:   resourcev1.AllocationConfigSourceClaim,
		Requests: requests,
		DeviceConfiguration: resourcev1.DeviceConfiguration{Opaque: &resourcev1.OpaqueDeviceConfiguration{
			Driver: driver, Parameters: runtime.RawExtension{Raw: json.RawMessage(params)},
		}},
	})
	return c
}

// poolConsumed returns the consumed capacity for an allocation result of a
// pool device with the status data. A shared device consumes all its
// shares if the claim is exclusive, and one share otherwise. An unshared
// device consumes nothing, so the result is nil.
func poolConsumed(data string) map[resourcev1.QualifiedName]resource.Quantity {
	var d struct{ Shared, Exclusive bool }
	if err := json.Unmarshal([]byte(data), &d); err != nil || !d.Shared {
		return nil
	}
	if d.Exclusive {
		return map[resourcev1.QualifiedName]resource.Quantity{device.CapacityShares: *resource.NewQuantity(device.SharesUnlimited, resource.DecimalSI)}
	}
	return map[resourcev1.QualifiedName]resource.Quantity{device.CapacityShares: resource.MustParse("1")}
}

// poolClaim returns a claim that has the pool device dev allocated for the
// request "mem" and the DRAM of cxl.nri.io allocated for the request
// "local". The claim has the opaque configs of the pool driver. It has the
// status data of the pool controller, unless data is empty, which means
// that the controller has not written it yet.
func poolClaim(uid, dev, data string, configs ...string) *resourcev1.ResourceClaim {
	c := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: "claim-" + uid, Namespace: envNS},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{Devices: resourcev1.DeviceAllocationResult{
			Results: []resourcev1.DeviceRequestAllocationResult{
				{Request: "mem", Driver: device.PoolDriverName, Pool: envPool, Device: dev, ConsumedCapacity: poolConsumed(data)},
				{Request: "local", Driver: device.DriverName, Pool: envNode, Device: device.DRAMDeviceName},
			},
		}}},
	}
	if data != "" {
		setPoolData(c, dev, data)
	}
	for _, params := range configs {
		addConfig(c, device.PoolDriverName, nil, params)
	}
	return c
}

// setPoolData sets the status data of the claim's pool device dev, as the
// pool controller writes it after the attach.
func setPoolData(c *resourcev1.ResourceClaim, dev, data string) *resourcev1.ResourceClaim {
	c.Status.Devices = append(c.Status.Devices, resourcev1.AllocatedDeviceStatus{
		Driver: device.PoolDriverName, Pool: envPool, Device: dev, Data: &runtime.RawExtension{Raw: []byte(data)},
	})
	for i := range c.Status.Allocation.Devices.Results {
		if r := &c.Status.Allocation.Devices.Results[i]; r.Driver == device.PoolDriverName && r.Device == dev {
			r.ConsumedCapacity = poolConsumed(data)
		}
	}
	return c
}

// addPoolResult adds an allocation result of the pool driver to the claim.
// The result is for the request on the pool device dev, and it comes with
// the device's status data.
func addPoolResult(c *resourcev1.ResourceClaim, request, dev, data string) *resourcev1.ResourceClaim {
	c.Status.Allocation.Devices.Results = append(c.Status.Allocation.Devices.Results,
		resourcev1.DeviceRequestAllocationResult{Request: request, Driver: device.PoolDriverName, Pool: envPool, Device: dev})
	return setPoolData(c, dev, data)
}

// companion makes the claim the companion claim of the lease id. It gives
// the claim the name, label and owner that the broker gives.
func companion(c *resourcev1.ResourceClaim, id string) *resourcev1.ResourceClaim {
	c.Name = "cxl-lease-" + id
	c.Labels = map[string]string{device.LeaseLabel: id}
	controller := true
	c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: envPod, UID: envPodUID, Controller: &controller}}
	return c
}

// fakeNodes is NRI's lender of NUMA nodes. It records its calls in the
// events of the env.
type fakeNodes struct {
	e         *driverEnv
	mu        sync.Mutex
	lendErr   error
	revokeErr error
	// onLend and onRevoke are called at every lend and revoke, or are nil
	// for nothing. If cut is set, the fake stops the process after the
	// next lend.
	onLend, onRevoke func(node int)
	cut              bool
	lent             map[int][]string // node -> holders
}

// LendNUMANode records that the lease holds the node for the container.
func (f *fakeNodes) LendNUMANode(_ context.Context, podUID, name string, numaNode int, lease string) error {
	f.e.event("lend %s/%s %d %s", podUID, name, numaNode, lease)
	f.mu.Lock()
	on, cut := f.onLend, f.cut
	f.cut = false
	f.mu.Unlock()
	if on != nil {
		on(numaNode)
	}
	if cut {
		panic(fake.ErrCut)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lendErr != nil {
		return f.lendErr
	}
	if f.lent == nil {
		f.lent = map[int][]string{}
	}
	if !slices.Contains(f.lent[numaNode], lease) {
		f.lent[numaNode] = append(f.lent[numaNode], lease)
	}
	return nil
}

// RevokeNUMANode removes the lease from the holders of the node.
func (f *fakeNodes) RevokeNUMANode(_ context.Context, podUID, name string, numaNode int, lease string) error {
	f.e.event("revoke %s/%s %d %s", podUID, name, numaNode, lease)
	f.mu.Lock()
	on, err := f.onRevoke, f.revokeErr
	f.mu.Unlock()
	if on != nil {
		on(numaNode)
	}
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lent == nil {
		return nil
	}
	f.lent[numaNode] = slices.DeleteFunc(f.lent[numaNode], func(h string) bool { return h == lease })
	if len(f.lent[numaNode]) == 0 {
		delete(f.lent, numaNode)
	}
	return nil
}

// lentNodes returns the sorted list of the nodes that are lent.
func (f *fakeNodes) lentNodes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.lent))
}

// setErrors sets the errors that the next lends and revokes return.
func (f *fakeNodes) setErrors(lend, revoke error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lendErr, f.revokeErr = lend, revoke
}

// fakeHooks is the lease broker for the companion claims. It records its
// calls in the events of the env.
type fakeHooks struct {
	e  *driverEnv
	mu sync.Mutex
	// lendingErr is the error that OnLending returns. fsDir and name are
	// the FSDir and the Name of the lends that OnLending returns.
	lendingErr  error
	fsDir, name string
	// block makes OnLending of the claim with the name wait until the
	// channel is closed. When entered is set, OnLending sends it the claim
	// names.
	block   map[string]chan struct{}
	entered chan string
	devs    []state.DeviceInfo
	source  state.Source // the source of devs
}

// OnLending returns the lend record for the lease's container.
func (h *fakeHooks) OnLending(id string, claim *resourcev1.ResourceClaim) (*lend.Companion, error) {
	h.e.event("lending %s %s", id, claim.Name)
	h.mu.Lock()
	err, block, entered := h.lendingErr, h.block[claim.Name], h.entered
	lend := &lend.Companion{Lease: id, Pod: state.PodRef{Namespace: envNS, Name: envPod, UID: envPodUID}, Container: envCtr, FSDir: h.fsDir, Name: h.name}
	h.mu.Unlock()
	if entered != nil {
		entered <- claim.Name
	}
	if block != nil {
		<-block
	}
	if err != nil {
		return nil, err
	}
	return lend, nil
}

// OnPrepared records the devices and the source of the lease that became ready.
func (h *fakeHooks) OnPrepared(id string, source state.Source, devs []state.DeviceInfo) {
	h.e.event("prepared %s", id)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.devs, h.source = devs, source
}

// OnLendFailed records a lend error.
func (h *fakeHooks) OnLendFailed(id string, err error) {
	h.e.event("failed %s: %v", id, err)
}

// OnReleasing records the Unprepare of the companion claim.
func (h *fakeHooks) OnReleasing(id string) {
	h.e.event("releasing %s", id)
}

// lentDevices returns the devices from the last OnPrepared and their source.
func (h *fakeHooks) lentDevices() ([]state.DeviceInfo, state.Source) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.devs), h.source
}

// setLendingErr sets the error that the next OnLending calls return.
func (h *fakeHooks) setLendingErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lendingErr = err
}

// fakeSpecHooks are fakeHooks that also give the spec hash of the companion
// claims (SpecHasher).
type fakeSpecHooks struct {
	*fakeHooks
	hash  string
	first bool
}

// CompanionSpecHash returns the hash, and whether the lease waits for its
// first Prepare.
func (h *fakeSpecHooks) CompanionSpecHash(lease string) (string, bool) {
	h.e.event("spec hash %s", lease)
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hash, h.first
}

// fakeLeaseClaims are the broker's lease claims. They record their calls in
// the events of the env, and they keep the lease claims in the store as the
// broker does.
type fakeLeaseClaims struct {
	e        *driverEnv
	mu       sync.Mutex
	openErr  error
	closeErr error
}

// OpenClaim records the claim in the store as OPEN.
func (f *fakeLeaseClaims) OpenClaim(claim *resourcev1.ResourceClaim) error {
	f.e.event("open %s", claim.UID)
	f.mu.Lock()
	err := f.openErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.e.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		if doc.LeaseClaim(string(claim.UID)) == nil {
			doc.LeaseClaims = append(doc.LeaseClaims, state.LeaseClaim{UID: string(claim.UID), Namespace: claim.Namespace,
				Name: claim.Name, Pods: []state.PodRef{}, State: state.LeaseClaimOpen})
		}
		return nil
	})
}

// CloseClaim removes the claim's record. An unknown claim is not an error.
func (f *fakeLeaseClaims) CloseClaim(ctx context.Context, uid string) error {
	f.e.event("close %s (%s)", uid, f.e.stateOf(f.e.local, uid))
	f.mu.Lock()
	err := f.closeErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.e.st.Commit(ctx, store.Durable, func(doc *store.Document) error {
		doc.LeaseClaims = slices.DeleteFunc(doc.LeaseClaims, func(c state.LeaseClaim) bool { return c.UID == uid })
		return nil
	})
}

// CDIEdits returns the claim's env variable.
func (f *fakeLeaseClaims) CDIEdits(uid string) cdiSpecs.ContainerEdits {
	return cdiSpecs.ContainerEdits{Env: []string{"LEASE_" + uid + "=1"}}
}

// setErrors sets the errors that the next opens and closes return.
func (f *fakeLeaseClaims) setErrors(open, close error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openErr, f.closeErr = open, close
}

// formatPmem creates an fsdax namespace on the persistent memdev with the
// serial and returns its block device. It writes a filesystem of the type
// on the namespace, or none if the type is empty. It leaves the memdev as a
// writer on another host would, with no region.
func (e *driverEnv) formatPmem(serial uint64, typ string) string {
	e.t.Helper()
	k := e.k.Kernel()
	memdev := e.k.Memdev(serial)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d, err := k.RootDecoder(memdev, kernel.RegionPmem)
	mustOK(e.t, err)
	region, err := k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: memdev, Decoder: d, Type: kernel.RegionPmem})
	mustOK(e.t, err)
	nd, err := k.WaitNdRegion(ctx, region)
	mustOK(e.t, err)
	ns, err := k.CreateFsdaxNamespace(ctx, nd, "")
	mustOK(e.t, err)
	if typ != "" {
		e.k.SetImage(ns.BlockDevice, fake.FSImage(typ))
	}
	mustOK(e.t, k.DestroyRegion(ctx, region))
	e.mark()
	return ns.BlockDevice
}

// mustOK fails the test if err is not nil.
func mustOK(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// wantErrText fails the test unless err has the text substr.
func wantErrText(t testing.TB, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("expected an error with %q, got %v", substr, err)
	}
}

// klogCapture makes klog write to a buffer at verbosity 3 for the test. It
// returns a function that returns the output so far.
func klogCapture(t *testing.T) func() string {
	t.Helper()
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	mustOK(t, fs.Set("logtostderr", "false"))
	mustOK(t, fs.Set("alsologtostderr", "false"))
	mustOK(t, fs.Set("v", "3"))
	var mu sync.Mutex
	var buf bytes.Buffer
	klog.SetOutput(logWriter(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() {
		klog.Flush()
		_ = fs.Set("logtostderr", "true")
		_ = fs.Set("v", "0")
	})
	return func() string {
		klog.Flush()
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

// logWriter is a function that receives klog's output.
type logWriter func(p []byte) (int, error)

func (f logWriter) Write(p []byte) (int, error) { return f(p) }

// logLines returns the lines of the log that contain the text.
func logLines(log, text string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// wantLogLine fails the test unless a line of the log contains the text.
func wantLogLine(t *testing.T, log, text string) {
	t.Helper()
	if len(logLines(log, text)) == 0 {
		t.Fatalf("no line %q in\n%s", text, log)
	}
}

// wantLogText fails the test unless the log has the text in a line.
func wantLogText(t *testing.T, log, text string) {
	t.Helper()
	if !strings.Contains(log, text) {
		t.Fatalf("no %q in\n%s", text, log)
	}
}

// errFake is an error of a fake.
var errFake = errors.New("steered failure")
