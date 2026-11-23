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
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiSpecs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestClaimsCDISpec checks the CDI spec that the driver builds for the
// claims of cxl.nri.io. The spec has the env of the DRAM and of a region
// with their consumed sizes. It has the marker alone for the lease device
// and a device for the lease claim. It has nothing for a result of another
// driver or for a companion claim.
func TestClaimsCDISpec(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()})
	e.lending()
	e.setLeases()
	region := e.addRegion("region0", 2, 2<<30)
	// Result 1 belongs to another driver.
	u1 := localClaim("u1", device.DRAMDeviceName, 64*mib)
	u1.Status.Allocation.Devices.Results = append(u1.Status.Allocation.Devices.Results,
		poolClaim("x", "pooled0", "").Status.Allocation.Devices.Results[0])
	addLocalResult(u1, "region", region, 64*mib)
	e.mustPrepare(e.local, u1)
	e.mustPrepare(e.local, localClaim("u2", device.LeaseDeviceName, 0))
	// a companion claim
	e.mustPrepare(e.local, companion(localClaim("u3", localDev, 64*mib), "l1"))
	want := []cdiSpecs.Device{
		{Name: "claim-u1-0", ContainerEdits: cdiSpecs.ContainerEdits{Env: []string{
			"CXL_CLAIM_u1_0=1", "CXL_DRAM_MODE=numa", "CXL_DRAM_NUMA_NODES=0-1", "CXL_DRAM_SIZE=67108864"}}},
		{Name: "claim-u1-2", ContainerEdits: cdiSpecs.ContainerEdits{Env: []string{
			"CXL_CLAIM_u1_2=1", "CXL_REGION0_MODE=numa", "CXL_REGION0_NUMA_NODE=2", "CXL_REGION0_SIZE=67108864"}}},
		{Name: "claim-u2-0", ContainerEdits: cdiSpecs.ContainerEdits{Env: []string{"CXL_CLAIM_u2_0=1"}}},
		{Name: "lease-u2", ContainerEdits: cdiSpecs.ContainerEdits{Env: []string{"LEASE_u2=1"}}},
	}
	spec, err := buildCDISpec(e.st.Snapshot(), device.DriverName, device.CDIKind(device.DriverName), e.local.roots, "", e.leases)
	mustOK(t, err)
	if spec.Kind != "cxl.nri.io/device" || !reflect.DeepEqual(spec.Devices, want) {
		t.Fatalf("CDI spec %+v", spec)
	}
	if onDisk := e.cdiSpec(device.ClaimsCDISpecName); onDisk == nil || !reflect.DeepEqual(onDisk.Devices, want) {
		t.Fatalf("CDI spec on disk %+v", onDisk)
	}
}

// TestCDISpecOfClaims checks the CDI specs that each driver builds from its
// claim records. A spec lists its claims sorted by name. A second result on
// one memdev gets the env key suffix _2. A spec has the kind and the file
// name of its driver. The spec leaves out companion claims, claims whose
// devices failed verification at the start, and claims whose Prepare has
// not finished. It keeps UNPREPARING claims. The driver removes the spec
// file when no device is left.
func TestCDISpecOfClaims(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()}, fake.MemdevSpec{Serial: serialPoolS, HostBridge: 24})
	b := addLocalResult(localClaim("b", localDev, envBlockSize), "second", localDev, envBlockSize)
	e.mustPrepare(e.local, b)
	e.mustPrepare(e.local, localClaim("a", device.DRAMDeviceName, 64*mib))
	e.mustPrepare(e.pool, poolClaim("p2", "shared0", poolSharedData))
	e.mustPrepare(e.pool, poolClaim("p1", "shared0", poolSharedData))
	if got := e.cdiNames(e.local); !slices.Equal(got, []string{"claim-a-0", "claim-b-0", "claim-b-1"}) {
		t.Fatalf("local CDI devices %v", got)
	}
	if got := e.cdiNames(e.pool); !slices.Equal(got, []string{"claim-p1-0", "claim-p2-0"}) {
		t.Fatalf("pool CDI devices %v", got)
	}
	if spec := e.cdiSpec(device.PoolCDISpecName); spec.Kind != device.CDIKind(device.PoolDriverName) {
		t.Fatalf("pool CDI spec kind %q", spec.Kind)
	}
	b1 := e.cdiDevice(e.local, "claim-b-1")
	hasEnv(t, b1, "CXL_CLAIM_b_1=1", "CXL_C100E2E1_2_MODE=numa", "CXL_C100E2E1_2_SERIAL=0xc100e2e1", "CXL_C100E2E1_2_SIZE=134217728")
	hasEnv(t, e.cdiDevice(e.local, "claim-b-0"), "CXL_C100E2E1_MODE=numa")

	// Build the spec with the claims in each preparation state.
	doc := e.st.Snapshot().Clone()
	setState := func(driver, uid string, s state.PreparationState) {
		doc.Preparation(driver, uid).State = s
	}
	names := func(p *Plugin, pending string) []string {
		spec, err := buildCDISpec(doc, p.Name(), p.Rules().CDIKind(), p.roots, pending, nil)
		mustOK(t, err)
		var out []string
		for _, d := range spec.Devices {
			out = append(out, d.Name)
		}
		return out
	}
	setState(device.DriverName, "a", state.PreparationUnpreparing)
	setState(device.DriverName, "b", state.PreparationUnrestored)
	setState(device.PoolDriverName, "p1", state.PreparationUnpreparing)
	setState(device.PoolDriverName, "p2", state.PreparationPreparing)
	if got := names(e.local, ""); !slices.Equal(got, []string{"claim-a-0"}) {
		t.Fatalf("local %v", got)
	}
	if got := names(e.pool, ""); !slices.Equal(got, []string{"claim-p1-0"}) {
		t.Fatalf("pool %v", got)
	}
	if got := names(e.pool, "p2"); !slices.Equal(got, []string{"claim-p1-0", "claim-p2-0"}) {
		t.Fatalf("pool with the pending claim %v", got)
	}
	doc.Preparation(device.DriverName, "a").Lease = "l1"
	if got := names(e.local, "a"); len(got) != 0 {
		t.Fatalf("a pending companion %v", got)
	}

	for _, uid := range []string{"a", "b"} {
		e.mustUnprepare(e.local, uid)
	}
	if e.cdiSpec(device.ClaimsCDISpecName) != nil || e.cdiSpec(device.PoolCDISpecName) == nil {
		t.Fatal("the spec of no device is not removed, or the spec of the other driver is")
	}
	for _, uid := range []string{"p1", "p2"} {
		e.mustUnprepare(e.pool, uid)
	}
	e.wantClean()
}

// TestCDISpecsOfALostStore checks that a driver on a LOST store neither
// writes nor removes a CDI spec, because the records of the prepared claims
// are unknown, not absent.
func TestCDISpecsOfALostStore(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()}, fake.MemdevSpec{Serial: serialPoolS, HostBridge: 24})
	e.mustPrepare(e.local, localClaim("a", device.DRAMDeviceName, 64*mib))
	e.mustPrepare(e.pool, poolClaim("p1", "shared0", poolSharedData))
	files := func() map[string]string {
		out := map[string]string{}
		m, err := filepath.Glob(filepath.Join(e.cdiDir, "*"))
		mustOK(t, err)
		for _, f := range m {
			data, err := os.ReadFile(f)
			mustOK(t, err)
			out[filepath.Base(f)] = string(data)
		}
		return out
	}
	before := files()
	if len(before) != 2 {
		t.Fatalf("CDI specs %v", slices.Collect(maps.Keys(before)))
	}
	_ = e.st.Close()
	for _, name := range []string{store.FileName, store.PrevName} {
		mustOK(t, os.WriteFile(filepath.Join(e.dir, name), []byte("{"), 0o600))
	}
	st, err := store.Open(context.Background(), store.Options{Dir: e.dir, BootID: e.k.BootID()})
	mustOK(t, err)
	e.st = st
	if st.Lost() == nil {
		t.Fatal("the store is not lost")
	}
	for _, p := range []*Plugin{e.local, e.pool} {
		lost, err := New(Options{Rules: p.Rules(), Store: st, Engine: e.eng, NodeName: envNode,
			CDI: e.cache, Publisher: e.pub})
		mustOK(t, err)
		mustOK(t, lost.WriteCDI())
	}
	if after := files(); !maps.Equal(after, before) {
		t.Fatalf("CDI specs changed on a lost store:\n%v\nwas\n%v", after, before)
	}
}

// TestWriteCDISpec checks that writeCDISpec writes a spec with devices and
// removes the spec file when there are no devices. It wraps the write and
// the remove error. WriteCDI writes nothing when the plugin has no CDI
// cache.
func TestWriteCDISpec(t *testing.T) {
	dir := t.TempDir()
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(dir), cdiapi.WithAutoRefresh(false))
	mustOK(t, err)
	name, driver := device.PoolCDISpecName, device.PoolDriverName
	spec := func() *cdiSpecs.Spec {
		return &cdiSpecs.Spec{Kind: device.CDIKind(device.PoolDriverName), Devices: []cdiSpecs.Device{{Name: "claim-u1-0",
			ContainerEdits: cdiSpecs.ContainerEdits{Env: []string{"CXL_CLAIM_u1_0=1"}}}}}
	}
	written := spec()
	mustOK(t, writeCDISpec(cache, written, driver, name))
	m, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(m) != 1 || filepath.Base(m[0]) != name || written.Version == "" {
		t.Fatalf("spec files %v, version %q", m, written.Version)
	}
	data, err := os.ReadFile(m[0])
	mustOK(t, err)
	if !json.Valid(data) || !strings.Contains(string(data), "claim-u1-0") {
		t.Fatalf("spec\n%s", data)
	}
	mustOK(t, writeCDISpec(cache, &cdiSpecs.Spec{Kind: device.CDIKind(device.PoolDriverName)}, driver, name))
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 0 {
		t.Fatalf("left %v", m)
	}
	// again: nothing to remove is not an error
	mustOK(t, writeCDISpec(cache, &cdiSpecs.Spec{Kind: device.CDIKind(device.PoolDriverName)}, driver, name))
	// Make the spec file a directory with an entry. Then the write fails
	// and so does the removal.
	mustOK(t, os.MkdirAll(filepath.Join(dir, name, "entry"), 0o755))
	err = writeCDISpec(cache, spec(), driver, name)
	wantErrText(t, err, "write CDI spec "+name+": ")
	if errors.Unwrap(err) == nil {
		t.Fatalf("the error %v is not wrapped", err)
	}
	err = writeCDISpec(cache, &cdiSpecs.Spec{Kind: device.CDIKind(device.PoolDriverName)}, driver, name)
	wantErrText(t, err, "remove CDI spec "+name+": ")
	if errors.Unwrap(err) == nil {
		t.Fatalf("the error %v is not wrapped", err)
	}
	st, err := store.Open(t.Context(), store.Options{Dir: t.TempDir(), BootID: "b1"})
	mustOK(t, err)
	defer func() { _ = st.Close() }()
	p := &Plugin{rules: poolRules(device.PoolDriverName, ""), st: st}
	mustOK(t, p.WriteCDI())
}

// TestCDINames checks the names of the CDI devices and of the result
// markers. Both come from the claim UID and the result index. The marker
// writes the hyphens of the UID as underscores.
func TestCDINames(t *testing.T) {
	if got := ClaimCDIDeviceName("a-b", 3); got != "claim-a-b-3" {
		t.Fatalf("device name %q", got)
	}
	if got := api.ResultMarker("a-b", 3); got != "CXL_CLAIM_a_b_3" {
		t.Fatalf("marker %q", got)
	}
	for _, tc := range []struct {
		env string
		uid string
		n   int
		ok  bool
	}{
		{"CXL_CLAIM_a_b_3=1", "a-b", 3, true},
		{"CXL_CLAIM_u1_0", "u1", 0, true},
		{"CXL_CLAIM_u1_12=1", "u1", 12, true},
		{"CXL_CLAIM_u1_03=1", "", 0, false},
		{"CXL_CLAIM_u1_x=1", "", 0, false},
		{"CXL_CLAIM__1=1", "", 0, false},
		{"CXL_DRAM_SIZE=1", "", 0, false},
	} {
		uid, n, ok := api.ParseResultMarker(tc.env)
		if uid != tc.uid || n != tc.n || ok != tc.ok {
			t.Errorf("%s: %q %d %v", tc.env, uid, n, ok)
		}
	}
}

// TestCDISpecOfIncompleteDevices checks how the spec treats a device
// without its node file. An fs device that has no node mount gets no CDI
// device, because a container would start without its filesystem. It makes
// the spec an error only for the pending claim, so the spec of the other
// claims still writes. An UNPREPARING claim keeps its device without a
// mount after a failed release. A dax device that is gone has no device
// node.
func TestCDISpecOfIncompleteDevices(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec(), pmemSpec()})
	e.formatPmem(serialPmem, "ext4")
	e.mustPrepare(e.local, localClaim("f", pmemDev, -1, cfgFsRO))
	e.mustPrepare(e.local, localClaim("d", localDev, envBlockSize, cfgDax))
	doc := e.st.Snapshot().Clone()
	doc.Grant(state.GrantRef{Claim: "f"}).Got.Mount = ""
	doc.Grant(state.GrantRef{Claim: "d"}).Got.Dax = ""
	build := func(pending string) (*cdiSpecs.Spec, error) {
		return buildCDISpec(doc, device.DriverName, device.CDIKind(device.DriverName), e.local.roots, pending, nil)
	}
	logs := klogCapture(t)
	spec, err := build("")
	mustOK(t, err)
	wantLogText(t, logs(), "cxl.nri.io: claim demo/claim-f (f) has no CDI device claim-f-0: result 0: no node mount; "+
		"a new container of it fails on its CDI device, its Unprepare releases the device")
	if len(spec.Devices) != 1 || spec.Devices[0].Name != "claim-d-0" || len(spec.Devices[0].ContainerEdits.DeviceNodes) > 0 {
		t.Fatalf("CDI devices %+v", spec.Devices)
	}
	// The claim is pending in its Prepare again and in its first Prepare.
	for _, st := range []state.PreparationState{state.PreparationPrepared, state.PreparationPreparing} {
		doc.Preparation(device.DriverName, "f").State = st
		_, err = build("f")
		wantErrText(t, err, "claim demo/claim-f: result 0: no node mount")
	}
	doc.Preparation(device.DriverName, "f").State = state.PreparationUnpreparing
	spec, err = build("")
	mustOK(t, err)
	if len(spec.Devices) != 2 || len(spec.Devices[0].ContainerEdits.DeviceNodes)+len(spec.Devices[1].ContainerEdits.Mounts) > 0 {
		t.Fatalf("CDI devices %+v", spec.Devices)
	}
}

// TestNodeMountLostWhileRunning checks a prepared fs claim that loses its
// node mount while the driver runs. Another tool unmounts the node mount and
// destroys the region of a local persistent memdev, and the Prepare of a
// second claim of the memdev forgets the region. The first claim then has
// no CDI device, and its Prepare again fails. The Prepare and the Unprepare
// of the driver's other claims still work.
func TestNodeMountLostWhileRunning(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{pmemSpec(), localSpec()})
	e.formatPmem(serialPmem, "ext4")
	r1 := localClaim("r1", pmemDev, -1, cfgFsRO)
	e.mustPrepare(e.local, r1)
	e.mustPrepare(e.local, localClaim("d0", localDev, envBlockSize, cfgDax))
	k := e.k.Kernel()
	mustOK(t, k.Unmount(filepath.Join(e.dir, "mounts", "c100f5e1-direct")))
	mustOK(t, k.DestroyRegion(t.Context(), string(e.records().Grant(state.GrantRef{Claim: "r1"}).Got.Region)))
	logs := klogCapture(t)
	e.mustPrepare(e.local, localClaim("r2", pmemDev, -1, cfgFsRO))
	wantLogText(t, logs(), "cxl.nri.io: claim demo/claim-r1 (r1) has no CDI device claim-r1-0: result 0: no node mount; ")
	e.mustPrepare(e.local, localClaim("d1", localDev, envBlockSize, cfgDax))
	e.mustUnprepare(e.local, "d0")
	if names := e.cdiNames(e.local); !slices.Equal(names, []string{"claim-d1-0", "claim-r2-0"}) {
		t.Fatalf("CDI devices %v", names)
	}
	wantErrText(t, e.prepare(e.local, r1).Err, "cxl.nri.io: claim demo/claim-r1: claim demo/claim-r1: result 0: no node mount")
	for _, uid := range []string{"r1", "r2", "d1"} {
		e.mustUnprepare(e.local, uid)
	}
	e.wantClean()
}

// TestUnprepareOfALostStore checks that a driver on a LOST store fails
// Unprepare with the loss error and leaves the CDI spec, because the
// records of the claim are unknown, not absent. After a new state, Unprepare
// of the same claim succeeds, because nothing of it is known any more.
func TestUnprepareOfALostStore(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()})
	e.mustPrepare(e.local, localClaim("a", device.DRAMDeviceName, 64*mib))
	spec := func() string {
		data, err := os.ReadFile(filepath.Join(e.cdiDir, device.ClaimsCDISpecName))
		mustOK(t, err)
		return string(data)
	}
	before := spec()
	_ = e.st.Close()
	for _, name := range []string{store.FileName, store.PrevName} {
		mustOK(t, os.WriteFile(filepath.Join(e.dir, name), []byte("{"), 0o600))
	}
	open := func(newState bool) *Plugin {
		st, err := store.Open(context.Background(), store.Options{Dir: e.dir, BootID: e.k.BootID(), NewState: newState})
		mustOK(t, err)
		e.st = st
		p, err := New(Options{Rules: e.local.Rules(), Store: st, Engine: e.eng, NodeName: envNode,
			CDI: e.cache, Publisher: e.pub})
		mustOK(t, err)
		return p
	}
	unprepare := func(p *Plugin) error {
		res, err := p.UnprepareResourceClaims(context.Background(), []kubeletplugin.NamespacedObject{{UID: "a"}})
		mustOK(t, err)
		return res["a"]
	}
	lost := open(false)
	if err := unprepare(lost); !errors.Is(err, store.ErrLost) {
		t.Fatalf("Unprepare on a lost store: %v, want the loss error", err)
	}
	if after := spec(); after != before {
		t.Fatalf("CDI spec changed on a lost store:\n%s\nwas\n%s", after, before)
	}
	_ = e.st.Close()
	mustOK(t, unprepare(open(true)))
}
