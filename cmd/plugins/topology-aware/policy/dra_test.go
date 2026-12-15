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

package topologyaware

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	nri "github.com/containerd/nri/pkg/api"
	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/irq"
	logger "github.com/containers/nri-plugins/pkg/log"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/cpuclass"
	libmem "github.com/containers/nri-plugins/pkg/resmgr/lib/memory"
	policyapi "github.com/containers/nri-plugins/pkg/resmgr/policy"
	system "github.com/containers/nri-plugins/pkg/sysfs"
	"github.com/containers/nri-plugins/pkg/testutils"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
	"github.com/containers/nri-plugins/pkg/topology"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
	idset "github.com/intel/goresctrl/pkg/utils"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/utils/ptr"
)

// draTestOwner keeps published DRA devices, or fails to publish them with
// publishErr.
type draTestOwner struct {
	sync.Mutex
	devices    []resourceapi.Device
	publishErr error

	listAttributesSupported bool
}

func (*draTestOwner) UpdateContainers() error { return nil }

func (*draTestOwner) DRAEnabled() bool { return true }

func (o *draTestOwner) PublishDRADevices(devices []resourceapi.Device) error {
	if o.publishErr != nil {
		return o.publishErr
	}
	o.devices = devices
	return nil
}

func (o *draTestOwner) DRAListAttributesSupported() bool { return o.listAttributesSupported }

// The DRA tests run on the "server" test sysfs: two packages, four NUMA
// nodes of 28 CPUs each with SMT on, two nodes with memory but no CPUs, and
// CPUs 4-7,60-63 kernel-isolated, two of them in each of the four nodes.

// Some tests run on the topology of an e2e VM instead. This file defines these
// topologies, because builds with the e2eish_generate tag leave out the
// generated e2eish files.
var (
	// draTestN4c16 is the n4c16 VM: 2 sockets with 2 NUMA nodes of 4 CPUs
	// each.
	draTestN4c16 = harness.Topology{{Mem: "2G", Cores: 2, Nodes: 2, Packages: 2}}
	// draTestN6HbmCxl is the n6-hbm-cxl VM: 2 sockets with a node of 4 CPUs
	// each. Nodes 2 and 3 are HBM nodes close to the sockets. Nodes 4 and 5
	// are PMEM nodes far from them. These four nodes have no CPUs.
	draTestN6HbmCxl = harness.Topology{
		{Mem: "2G", Cores: 2, Threads: 2, Nodes: 1, Packages: 2},
		{Mem: "1G", NodeDist: map[int]int{0: 15, 1: 30, 2: 10, 3: 35}},
		{Mem: "1G", NodeDist: map[int]int{0: 30, 1: 15, 2: 35, 3: 10}},
		{Mem: "4G", NodeDist: map[int]int{0: 60, 1: 70, 2: 62, 3: 72, 4: 10, 5: 75}},
		{Mem: "4G", NodeDist: map[int]int{0: 70, 1: 60, 2: 72, 3: 62, 4: 75, 5: 10}},
	}
)

// draTestConfig is a configuration with the given available and reserved CPUs.
func draTestConfig(available, reserved string) *cfgapi.Config {
	cfg := &cfgapi.Config{
		AvailableResources: cfgapi.Constraints{},
		ReservedResources:  cfgapi.Constraints{cfgapi.CPU: cfgapi.Amount(reserved)},
	}
	if available != "" {
		cfg.AvailableResources[cfgapi.CPU] = cfgapi.Amount(available)
	}
	return cfg
}

func draTestPolicy(t *testing.T, sys system.System, cfg *cfgapi.Config) (*policy, *draTestOwner) {
	t.Helper()

	owner := &draTestOwner{}
	p := New().(*policy)
	if err := p.Setup(&policyapi.BackendOptions{
		Cache:  &mockCache{},
		System: sys,
		Owner:  owner,
		Config: cfg,
	}); err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	if err := p.Start(); err != nil {
		t.Fatalf("failed to start policy: %v", err)
	}

	return p, owner
}

type draDevice struct {
	level    string
	numaNode int64
	socketID int64
	smt      bool
	cpus     int64
}

// draDevicesWith returns the devices which have the capacity.
func draDevicesWith(devices []resourceapi.Device, capacity resourceapi.QualifiedName) []resourceapi.Device {
	return slices.DeleteFunc(slices.Clone(devices), func(d resourceapi.Device) bool {
		_, ok := d.Capacity[capacity]
		return !ok
	})
}

// draDeviceSummary summarizes the published CPU devices by device name.
func draDeviceSummary(devices []resourceapi.Device) map[string]draDevice {
	summary := map[string]draDevice{}
	for _, d := range draDevicesWith(devices, draCapacityCPU) {
		capacity := d.Capacity[draCapacityCPU]
		summary[d.Name] = draDevice{
			level:    ptr.Deref(d.Attributes[draAttrLevel].StringValue, ""),
			numaNode: ptr.Deref(d.Attributes[deviceattribute.StandardDeviceAttributeNUMANode].IntValue, -1),
			socketID: ptr.Deref(d.Attributes[draAttrSocketID].IntValue, -1),
			smt:      ptr.Deref(d.Attributes[draAttrSMTEnabled].BoolValue, false),
			cpus:     capacity.Value.Value(),
		}
	}
	return summary
}

func TestDRADevices(t *testing.T) {
	sys := testServerSystem(t)
	node0 := sys.Node(0).CPUSet().String()

	for _, tc := range []struct {
		name      string
		available string
		reserved  string
		expected  map[string]draDevice
	}{
		{
			// The two nodes with no CPUs of their own publish nothing.
			name:     "one device per CPU group with CPUs",
			reserved: "cpuset:0,1",
			expected: map[string]draDevice{
				"cpudevnuma000":   {level: "numanode", numaNode: 0, socketID: 0, smt: true, cpus: 27},
				"cpudevnuma001":   {level: "numanode", numaNode: 1, socketID: 1, smt: true, cpus: 27},
				"cpudevnuma002":   {level: "numanode", numaNode: 2, socketID: 0, smt: true, cpus: 28},
				"cpudevnuma003":   {level: "numanode", numaNode: 3, socketID: 1, smt: true, cpus: 28},
				"cpudevsocket000": {level: "socket", numaNode: -1, socketID: 0, smt: true, cpus: 55},
				"cpudevsocket001": {level: "socket", numaNode: -1, socketID: 1, smt: true, cpus: 55},
				"cpudevmachine":   {level: "machine", numaNode: -1, socketID: -1, smt: true, cpus: 110},
			},
		},
		{
			name:      "a node with no CPUs we may use is left out",
			available: "exclude-cpuset:" + node0,
			reserved:  "cpuset:1",
			expected: map[string]draDevice{
				"cpudevnuma001":   {level: "numanode", numaNode: 1, socketID: 1, smt: true, cpus: 27},
				"cpudevnuma002":   {level: "numanode", numaNode: 2, socketID: 0, smt: true, cpus: 28},
				"cpudevnuma003":   {level: "numanode", numaNode: 3, socketID: 1, smt: true, cpus: 28},
				"cpudevsocket000": {level: "socket", numaNode: -1, socketID: 0, smt: true, cpus: 28},
				"cpudevsocket001": {level: "socket", numaNode: -1, socketID: 1, smt: true, cpus: 55},
				"cpudevmachine":   {level: "machine", numaNode: -1, socketID: -1, smt: true, cpus: 83},
			},
		},
		{
			name:      "reserved CPUs are not published",
			available: "cpuset:0,8,12",
			reserved:  "cpuset:0,8",
			expected: map[string]draDevice{
				"cpudevnuma000":   {level: "numanode", numaNode: 0, socketID: 0, smt: true, cpus: 1},
				"cpudevsocket000": {level: "socket", numaNode: -1, socketID: 0, smt: true, cpus: 1},
				"cpudevmachine":   {level: "machine", numaNode: -1, socketID: -1, smt: true, cpus: 1},
			},
		},
		{
			// CPU 4 is kernel-isolated and belongs to node 0.
			name:     "a reserved CPU that is also isolated is still excluded",
			reserved: "cpuset:4",
			expected: map[string]draDevice{
				"cpudevnuma000":   {level: "numanode", numaNode: 0, socketID: 0, smt: true, cpus: 27},
				"cpudevnuma001":   {level: "numanode", numaNode: 1, socketID: 1, smt: true, cpus: 28},
				"cpudevnuma002":   {level: "numanode", numaNode: 2, socketID: 0, smt: true, cpus: 28},
				"cpudevnuma003":   {level: "numanode", numaNode: 3, socketID: 1, smt: true, cpus: 28},
				"cpudevsocket000": {level: "socket", numaNode: -1, socketID: 0, smt: true, cpus: 55},
				"cpudevsocket001": {level: "socket", numaNode: -1, socketID: 1, smt: true, cpus: 56},
				"cpudevmachine":   {level: "machine", numaNode: -1, socketID: -1, smt: true, cpus: 111},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, owner := draTestPolicy(t, sys, draTestConfig(tc.available, tc.reserved))

			summary := draDeviceSummary(owner.devices)
			if !reflect.DeepEqual(summary, tc.expected) {
				t.Errorf("published devices %v, expected %v", summary, tc.expected)
			}
		})
	}
}

// draTestContainer returns a container of the QoS class with the given CPU
// request, and the same limit if it is guaranteed.
func draTestContainer(id string, qos v1.PodQOSClass, cpu string) *pinnedContainer {
	c := &pinnedContainer{mockContainer: mockContainer{
		name:                   id,
		returnValueForGetID:    id,
		returnValueForQOSClass: qos,
		returnValueForGetResourceRequirements: v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)},
		},
	}}
	if qos == v1.PodQOSGuaranteed {
		c.returnValueForGetResourceRequirements.Limits = c.returnValueForGetResourceRequirements.Requests
	}
	return c
}

// TestDRADevicesFollowFreeCPUs checks that the capacity of a device goes down
// by the CPUs containers hold exclusively, the CPUs shared containers need and
// the CPUs of claims on smaller devices inside it, but not by its own claims
// or those of larger devices.
func TestDRADevicesFollowFreeCPUs(t *testing.T) {
	sys := testServerSystem(t)
	p, owner := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	// Sockets 0 and 1 have nodes 0 and 2, and 1 and 3.
	idle := map[string]int64{
		"cpudevnuma000":   28,
		"cpudevnuma001":   28,
		"cpudevnuma002":   28,
		"cpudevnuma003":   26,
		"cpudevsocket000": 56,
		"cpudevsocket001": 54,
		"cpudevmachine":   110,
	}
	expected := maps.Clone(idle)
	lower := func(n int64, devices ...string) {
		for _, d := range devices {
			expected[d] -= n
		}
	}
	socket0 := []string{"cpudevsocket000", "cpudevmachine"}
	socket1 := []string{"cpudevsocket001", "cpudevmachine"}
	check := func(what string) {
		t.Helper()
		got := map[string]int64{}
		for name, d := range draDeviceSummary(owner.devices) {
			got[name] = d.cpus
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: published capacities %v, expected %v", what, got, expected)
		}
	}
	check("at start")

	exclusive := draTestContainer("exclusive", v1.PodQOSGuaranteed, "2")
	if err := p.allocateResources(exclusive, "NUMA node #1"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	lower(2, append(socket1, "cpudevnuma001")...)
	check("after an exclusive allocation")

	// A claim on a node cannot leave it, so the devices of its socket leave
	// its CPUs out.
	allocateClaim(t, p, "a", draTestResult(0, "3"))
	lower(3, socket0...)
	check("after a NUMA claim")

	// A claim on a socket lowers no node. It cannot leave the socket, so it
	// lowers the machine.
	allocateClaim(t, p, "b", draTestSocketResult(1, "4"))
	lower(4, "cpudevmachine")
	check("after a socket claim")

	shared := draTestContainer("shared", v1.PodQOSBurstable, "1500m")
	if err := p.allocateResources(shared, "NUMA node #2"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	lower(2, append(socket0, "cpudevnuma002")...)
	check("after a shared allocation")

	// A shared container in a socket pool needs CPUs of the socket, but of
	// none of its nodes.
	socketShared := draTestContainer("socket-shared", v1.PodQOSBurstable, "500m")
	if err := p.allocateResources(socketShared, "socket #1"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	lower(1, socket1...)
	check("after a shared allocation in a socket pool")

	for _, c := range []cache.Container{exclusive, shared, socketShared} {
		if err := p.ReleaseResources(c); err != nil {
			t.Fatalf("failed to release: %v", err)
		}
	}
	for _, uid := range []types.UID{"a", "b"} {
		if err := p.ReleaseClaim(uid, false); err != nil {
			t.Fatalf("failed to release claim: %v", err)
		}
	}
	expected = maps.Clone(idle)
	check("after releasing everything")
}

// TestDRADevicesNearlyFull checks that a device with one free CPU has no step,
// which the API server would reject, and that a device with no free CPU is
// left out.
func TestDRADevicesNearlyFull(t *testing.T) {
	// Node 0 and socket 0 have CPUs 8 and 12 for claims, node 1 and socket 1
	// have CPU 1, and the machine has all three.
	p, owner := draTestPolicy(t, testServerSystem(t), draTestConfig("cpuset:0,1,8,12", "cpuset:0"))

	if err := p.allocateResources(draTestContainer("c0", v1.PodQOSGuaranteed, "1"), "NUMA node #0"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	if err := p.allocateResources(draTestContainer("c1", v1.PodQOSGuaranteed, "1"), "NUMA node #1"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}

	var names []string
	for _, d := range draDevicesWith(owner.devices, draCapacityCPU) {
		names = append(names, d.Name)
		capacity := d.Capacity[draCapacityCPU]
		r := capacity.RequestPolicy.ValidRange
		if capacity.Value.Value() != 1 || r.Min.Value() != 1 || r.Step != nil {
			t.Errorf("%s: published capacity %s with range min %s, step %v, expected 1 with min 1 and no step",
				d.Name, capacity.Value.String(), r.Min.String(), r.Step)
		}
	}
	expected := []string{"cpudevnuma000", "cpudevsocket000", "cpudevmachine"}
	if !slices.Equal(names, expected) {
		t.Errorf("published devices %v, expected %v", names, expected)
	}
}

// TestDRAPublishFailure checks that a failure to publish the devices does not
// fail an allocation.
func TestDRAPublishFailure(t *testing.T) {
	sys := testServerSystem(t)
	p, owner := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	owner.publishErr = fmt.Errorf("test failure")
	if err := p.allocateResources(draTestContainer("c", v1.PodQOSGuaranteed, "2"), ""); err != nil {
		t.Errorf("allocation failed with a failing publish: %v", err)
	}
	allocateClaim(t, p, "a", draTestResult(0, "2"))
}

// TestDRADeviceShape checks attributes of published devices.
func TestDRADeviceShape(t *testing.T) {
	_, owner := draTestPolicy(t, testServerSystem(t), draTestConfig("cpuset:0,8,12", "cpuset:0"))

	one := resource.NewQuantity(1, resource.DecimalSI)
	device := func(name, level string) resourceapi.Device {
		return resourceapi.Device{
			Name:                     name,
			AllowMultipleAllocations: ptr.To(true),
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"level":      {StringValue: ptr.To(level)},
				"socketID":   {IntValue: ptr.To(int64(0))},
				"smtEnabled": {BoolValue: ptr.To(true)},
				"numCPUs":    {IntValue: ptr.To(int64(2))},
			},
			Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				"cpu": {
					Value: *resource.NewQuantity(2, resource.DecimalSI),
					RequestPolicy: &resourceapi.CapacityRequestPolicy{
						Default: one,
						ValidRange: &resourceapi.CapacityRequestPolicyRange{
							Min:  one,
							Step: one,
						},
					},
				},
			},
			NodeAllocatableResources: map[v1.ResourceName]resourceapi.NodeAllocatableResource{
				v1.ResourceCPU: {
					Mapping: &resourceapi.NodeAllocatableMapping{
						CapacityKey:        ptr.To(resourceapi.QualifiedName("cpu")),
						CapacityMultiplier: one,
					},
				},
			},
		}
	}
	numa := device("cpudevnuma000", "numanode")
	numa.Attributes[deviceattribute.StandardDeviceAttributeNUMANode] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(0))}
	// The machine has two sockets, so its device has no IDs.
	machine := device("cpudevmachine", "machine")
	delete(machine.Attributes, "socketID")
	expected := []resourceapi.Device{numa, device("cpudevsocket000", "socket"), machine}

	if devices := draDevicesWith(owner.devices, draCapacityCPU); !apiequality.Semantic.DeepEqual(devices, expected) {
		t.Errorf("published devices\n%+v\nexpected\n%+v", devices, expected)
	}
}

// TestDRADeviceIDsByLevel checks that the ID attributes of a device follow its
// level, also when groups of different levels have the same CPUs.
func TestDRADeviceIDsByLevel(t *testing.T) {
	sys, err := system.DiscoverSystemAt(path.Join(testSysfs(t), "sysfs", "desktop", "sys"))
	if err != nil {
		t.Fatalf("failed to discover system: %v", err)
	}
	if len(sys.PackageIDs()) != 1 || len(sys.NodeIDs()) != 1 {
		t.Fatalf("expected one socket with one NUMA node, got sockets %v, nodes %v", sys.PackageIDs(), sys.NodeIDs())
	}
	_, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

	expected := map[string][2]int64{
		"cpudevnuma000":   {0, 0},
		"cpudevsocket000": {-1, 0},
		"cpudevmachine":   {-1, -1},
	}
	summary := draDeviceSummary(owner.devices)
	if len(summary) != len(expected) {
		t.Errorf("published devices %v, expected %v", summary, expected)
	}
	for name, ids := range expected {
		if got := [2]int64{summary[name].numaNode, summary[name].socketID}; got != ids {
			t.Errorf("device %s has numaNode/socketID %v, expected %v", name, got, ids)
		}
	}
}

type draMemDevice struct {
	level    string
	numaNode int64
	socketID int64
	memType  string
	bytes    int64
}

// draMemDeviceSummary summarizes the published memory devices by device
// name.
func draMemDeviceSummary(devices []resourceapi.Device) map[string]draMemDevice {
	summary := map[string]draMemDevice{}
	for _, d := range draDevicesWith(devices, draCapacityMemory) {
		capacity := d.Capacity[draCapacityMemory]
		summary[d.Name] = draMemDevice{
			level:    ptr.Deref(d.Attributes[draAttrLevel].StringValue, ""),
			numaNode: ptr.Deref(d.Attributes[deviceattribute.StandardDeviceAttributeNUMANode].IntValue, -1),
			socketID: ptr.Deref(d.Attributes[draAttrSocketID].IntValue, -1),
			memType:  ptr.Deref(d.Attributes[draAttrMemoryType].StringValue, ""),
			bytes:    capacity.Value.Value(),
		}
	}
	return summary
}

// draTestMiB returns the memory on the nodes in bytes, rounded down to whole
// mebibytes.
func draTestMiB(p *policy, nodes ...idset.ID) int64 {
	return p.memAllocator.ZoneCapacity(libmem.NewNodeMask(nodes...)) >> 20 << 20
}

// TestDRAMemDevices checks the memory devices of a system with DRAM nodes
// with CPUs and PMEM nodes without CPUs.
func TestDRAMemDevices(t *testing.T) {
	p, owner := draTestPolicy(t, testServerSystem(t), draTestConfig("", "cpuset:0,1"))

	// Socket 0 has DRAM nodes 0 and 2. Socket 1 has DRAM nodes 1 and 3. PMEM
	// nodes 4 and 5 have no CPUs. Their closest nodes are 0 and 2. So they
	// are in socket 0.
	expected := map[string]draMemDevice{
		"memdevnuma000":       {level: "numanode", numaNode: 0, socketID: 0, memType: "DRAM", bytes: draTestMiB(p, 0)},
		"memdevnuma001":       {level: "numanode", numaNode: 1, socketID: 1, memType: "DRAM", bytes: draTestMiB(p, 1)},
		"memdevnuma002":       {level: "numanode", numaNode: 2, socketID: 0, memType: "DRAM", bytes: draTestMiB(p, 2)},
		"memdevnuma003":       {level: "numanode", numaNode: 3, socketID: 1, memType: "DRAM", bytes: draTestMiB(p, 3)},
		"memdevnuma004":       {level: "numanode", numaNode: 4, socketID: 0, memType: "PMEM", bytes: draTestMiB(p, 4)},
		"memdevnuma005":       {level: "numanode", numaNode: 5, socketID: 0, memType: "PMEM", bytes: draTestMiB(p, 5)},
		"memdevsocket000":     {level: "socket", numaNode: -1, socketID: 0, memType: "DRAM", bytes: draTestMiB(p, 0, 2)},
		"memdevsocket000pmem": {level: "socket", numaNode: -1, socketID: 0, memType: "PMEM", bytes: draTestMiB(p, 4, 5)},
		"memdevsocket001":     {level: "socket", numaNode: -1, socketID: 1, memType: "DRAM", bytes: draTestMiB(p, 1, 3)},
		"memdevmachine":       {level: "machine", numaNode: -1, socketID: -1, memType: "DRAM", bytes: draTestMiB(p, 0, 1, 2, 3)},
		"memdevmachinepmem":   {level: "machine", numaNode: -1, socketID: -1, memType: "PMEM", bytes: draTestMiB(p, 4, 5)},
	}
	if summary := draMemDeviceSummary(owner.devices); !reflect.DeepEqual(summary, expected) {
		t.Errorf("published memory devices %v, expected %v", summary, expected)
	}
}

// TestDRAMemDevicesHBM checks that an HBM node without CPUs gets a memory
// device and no CPU device. It also checks that each socket and machine
// device has one memory type. A node without CPUs is in the socket of its
// closest DRAM node with CPUs.
func TestDRAMemDevicesHBM(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	_, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

	type device struct {
		memType  string
		socketID int64
	}
	devices := map[string]device{}
	for name, d := range draMemDeviceSummary(owner.devices) {
		devices[name] = device{d.memType, d.socketID}
	}
	// Nodes 2 and 4 are closest to node 0 in socket 0. Nodes 3 and 5 are
	// closest to node 1 in socket 1.
	expected := map[string]device{
		"memdevnuma000":       {"DRAM", 0},
		"memdevnuma001":       {"DRAM", 1},
		"memdevnuma002":       {"HBM", 0},
		"memdevnuma003":       {"HBM", 1},
		"memdevnuma004":       {"PMEM", 0},
		"memdevnuma005":       {"PMEM", 1},
		"memdevsocket000":     {"DRAM", 0},
		"memdevsocket000hbm":  {"HBM", 0},
		"memdevsocket000pmem": {"PMEM", 0},
		"memdevsocket001":     {"DRAM", 1},
		"memdevsocket001hbm":  {"HBM", 1},
		"memdevsocket001pmem": {"PMEM", 1},
		"memdevmachine":       {"DRAM", -1},
		"memdevmachinepmem":   {"PMEM", -1},
		"memdevmachinehbm":    {"HBM", -1},
	}
	if !reflect.DeepEqual(devices, expected) {
		t.Errorf("published memory devices %v, expected %v", devices, expected)
	}
	for name := range draDeviceSummary(owner.devices) {
		if name != draMachineDevice && !slices.Contains([]string{"cpudevnuma000", "cpudevnuma001", "cpudevsocket000", "cpudevsocket001"}, name) {
			t.Errorf("published CPU device %s, expected only the devices of nodes 0 and 1 with CPUs", name)
		}
	}
}

// TestDRAMemDevicesEquidistant checks the memory device of a node without
// CPUs. Nodes in two sockets are equally close to it. Its device has no
// socket.
func TestDRAMemDevicesEquidistant(t *testing.T) {
	sys := harness.NewMachine(t, harness.Topology{
		{Mem: "2G", Cores: 2, Packages: 2},
		{Mem: "1G", NodeDist: map[int]int{0: 20, 1: 20}},
	}, harness.Host{})
	_, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

	d, ok := draMemDeviceSummary(owner.devices)["memdevnuma002"]
	if !ok || d.socketID != -1 {
		t.Errorf("published memdevnuma002 %v (%v), expected one without a socket", d, ok)
	}
}

// TestDRAMemDevicesMovable checks that each memory device has a node with
// normal memory. HBM nodes 2 and 3 are in sockets 0 and 1.
func TestDRAMemDevicesMovable(t *testing.T) {
	for _, tc := range []struct {
		movable  string
		expected []string
	}{
		{movable: "3", expected: []string{"memdevmachinehbm", "memdevnuma002", "memdevsocket000hbm"}},
		{movable: "2-3"},
	} {
		t.Run(tc.movable, func(t *testing.T) {
			sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{Movable: tc.movable})
			_, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

			var names []string
			for name, d := range draMemDeviceSummary(owner.devices) {
				if d.memType == "HBM" {
					names = append(names, name)
				}
			}
			slices.Sort(names)
			if !slices.Equal(names, tc.expected) {
				t.Errorf("published HBM devices %v, expected %v", names, tc.expected)
			}
		})
	}
}

// TestDRANodeSocket checks that a node without CPUs is in the socket of its
// closest DRAM node with CPUs. A node with equally close nodes in two
// sockets is in no socket.
func TestDRANodeSocket(t *testing.T) {
	for _, tc := range []struct {
		name string
		topo harness.Topology
		want map[idset.ID]idset.ID
	}{
		{
			// Two sockets with one DRAM node each, then two HBM nodes and two
			// PMEM nodes without CPUs.
			name: "n6-hbm-cxl",
			topo: draTestN6HbmCxl,
			want: map[idset.ID]idset.ID{0: 0, 1: 1, 2: 0, 3: 1, 4: 0, 5: 1},
		},
		{
			name: "equidistant",
			topo: harness.Topology{
				{Mem: "2G", Cores: 2, Packages: 2},
				{Mem: "1G", NodeDist: map[int]int{0: 20, 1: 20}},
			},
			want: map[idset.ID]idset.ID{0: 0, 1: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := harness.NewMachine(t, tc.topo, harness.Host{})
			got := map[idset.ID]idset.ID{}
			for _, id := range sys.NodeIDs() {
				if socket, ok := draNodeSocket(sys, id); ok {
					got[id] = socket
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("got node sockets %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDRAMemDevicesN4c16 checks the memory devices of the e2e VM.
func TestDRAMemDevicesN4c16(t *testing.T) {
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	_, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:15"))

	names := slices.Sorted(maps.Keys(draMemDeviceSummary(owner.devices)))
	expected := []string{"memdevmachine", "memdevnuma000", "memdevnuma001", "memdevnuma002", "memdevnuma003",
		"memdevsocket000", "memdevsocket001"}
	if !slices.Equal(names, expected) {
		t.Errorf("published memory devices %v, expected %v", names, expected)
	}
}

// TestDRAMemDeviceShape checks a published memory device in full.
func TestDRAMemDeviceShape(t *testing.T) {
	p, owner := draTestPolicy(t, testServerSystem(t), draTestConfig("", "cpuset:0,1"))

	mib := resource.MustParse("1Mi")
	expected := resourceapi.Device{
		Name:                     "memdevnuma000",
		AllowMultipleAllocations: ptr.To(true),
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"level":                           {StringValue: ptr.To("numanode")},
			"memoryType":                      {StringValue: ptr.To("DRAM")},
			"socketID":                        {IntValue: ptr.To(int64(0))},
			"resource.kubernetes.io/numaNode": {IntValue: ptr.To(int64(0))},
		},
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			"memory": {
				Value: *resource.NewQuantity(draTestMiB(p, 0), resource.BinarySI),
				RequestPolicy: &resourceapi.CapacityRequestPolicy{
					Default: &mib,
					ValidRange: &resourceapi.CapacityRequestPolicyRange{
						Min:  &mib,
						Step: &mib,
					},
				},
			},
		},
		NodeAllocatableResources: map[v1.ResourceName]resourceapi.NodeAllocatableResource{
			v1.ResourceMemory: {
				Mapping: &resourceapi.NodeAllocatableMapping{
					CapacityKey:        ptr.To(resourceapi.QualifiedName("memory")),
					CapacityMultiplier: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		},
	}

	i := slices.IndexFunc(owner.devices, func(d resourceapi.Device) bool { return d.Name == expected.Name })
	if i < 0 {
		t.Fatalf("no device %s published", expected.Name)
	}
	if !apiequality.Semantic.DeepEqual(owner.devices[i], expected) {
		t.Errorf("published device\n%+v\nexpected\n%+v", owner.devices[i], expected)
	}
}

// draTestMemContainer returns a guaranteed container with the given CPU and
// memory request.
func draTestMemContainer(id, cpu, mem string) *pinnedContainer {
	c := draTestContainer(id, v1.PodQOSGuaranteed, cpu)
	c.returnValueForGetResourceRequirements.Requests[v1.ResourceMemory] = resource.MustParse(mem)
	c.returnValueForGetResourceRequirements.Limits = c.returnValueForGetResourceRequirements.Requests
	return c
}

// TestDRAMemDevicesFollowFreeMemory checks that the memory device capacities
// go down by the memory that containers get. It also checks that the policy
// does not publish a device with no memory left. The test runs on the e2e
// VM. There, the memory zone of a NUMA pool is its node. On the server system
// the zone also has a PMEM node. libmem then charges no container memory to
// the DRAM node alone.
func TestDRAMemDevicesFollowFreeMemory(t *testing.T) {
	p, owner := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), draTestConfig("", "cpuset:15"))

	idle := draMemDeviceSummary(owner.devices)
	check := func(what string, lower map[string]int64) {
		t.Helper()
		got := map[string]int64{}
		for name, d := range draMemDeviceSummary(owner.devices) {
			got[name] = d.bytes
		}
		expected := map[string]int64{}
		for name, d := range idle {
			if n := d.bytes - lower[name]; n > 0 {
				expected[name] = n
			}
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: published memory capacities %v, expected %v", what, got, expected)
		}
	}

	c := draTestMemContainer("c", "1", "512Mi")
	if err := p.allocateResources(c, "NUMA node #0"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	mi512 := int64(512 << 20)
	check("after a container on node 0", map[string]int64{
		"memdevnuma000": mi512, "memdevsocket000": mi512, "memdevmachine": mi512,
	})

	// This container takes all memory of node 2. The policy then stops
	// publishing the device of node 2.
	full := draTestMemContainer("full", "1", fmt.Sprintf("%d", p.memAllocator.ZoneCapacity(libmem.NewNodeMask(2))))
	if err := p.allocateResources(full, "NUMA node #2"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	node2 := idle["memdevnuma002"].bytes
	check("after a container with all of node 2", map[string]int64{
		"memdevnuma000": mi512, "memdevnuma002": node2,
		"memdevsocket000": mi512, "memdevsocket001": node2, "memdevmachine": mi512 + node2,
	})

	for _, ctr := range []cache.Container{c, full} {
		if err := p.ReleaseResources(ctr); err != nil {
			t.Fatalf("failed to release: %v", err)
		}
	}
	check("after releasing everything", nil)
}

// draTestMemResult returns an allocation result on the named memory device.
// The result consumes mem.
func draTestMemResult(device, mem string) resourceapi.DeviceRequestAllocationResult {
	r := draTestDeviceResult(device, "")
	r.Request = "mem"
	r.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{draCapacityMemory: resource.MustParse(mem)}
	return r
}

// draMemCapacities returns the capacities the policy publishes now for its
// memory devices, by device name.
func draMemCapacities(p *policy) map[string]int64 {
	capacities := map[string]int64{}
	for name, d := range draMemDeviceSummary(p.draDevices()) {
		capacities[name] = d.bytes
	}
	return capacities
}

// draTestMemPolicy returns a policy on the e2e VM. There, socket 0 has nodes 0
// and 1. Socket 1 has nodes 2 and 3. Each node has 2Gi of DRAM.
func draTestMemPolicy(t *testing.T) *policy {
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), draTestConfig("", "cpuset:15"))
	return p
}

// TestAllocateMemClaim checks the nodes a memory claim gets. It also checks
// the device capacities after the claim and after its release. The claim's
// device keeps its capacity. The scheduler subtracts the claim from that
// device itself.
func TestAllocateMemClaim(t *testing.T) {
	gi := int64(1 << 30)
	for _, tc := range []struct {
		name   string
		result resourceapi.DeviceRequestAllocationResult
		zone   libmem.NodeMask
		// lower are the capacities the claim takes from the other devices.
		lower map[string]int64
		// atMost caps the capacity of every other device while the claim
		// exists. 0 means no cap.
		atMost int64
	}{
		{
			name:   "NUMA device",
			result: draTestMemResult("memdevnuma000", "1Gi"),
			zone:   libmem.NewNodeMask(0),
			lower:  map[string]int64{"memdevsocket000": gi, "memdevmachine": gi},
		},
		{
			// The claim fits in node 2. Socket 1 keeps the free memory of
			// node 3 for claims that need a whole node.
			name:   "socket device, one node",
			result: draTestMemResult("memdevsocket001", "1Gi"),
			zone:   libmem.NewNodeMask(2),
			lower:  map[string]int64{"memdevnuma002": gi, "memdevmachine": gi},
		},
		{
			// The claim is on both nodes of socket 0. Each node then has no
			// more free memory than the socket.
			name:   "socket device larger than a node",
			result: draTestMemResult("memdevsocket000", "3Gi"),
			zone:   libmem.NewNodeMask(0, 1),
			lower:  map[string]int64{"memdevnuma000": gi, "memdevnuma001": gi, "memdevmachine": 3 * gi},
		},
		{
			// The claim leaves 3Gi free in all. So no node and no socket has
			// more.
			name:   "machine device larger than a socket",
			result: draTestMemResult("memdevmachine", "5Gi"),
			zone:   libmem.NewNodeMask(0, 1, 2, 3),
			atMost: 3 * gi,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := draTestMemPolicy(t)
			idle := draMemCapacities(p)

			allocateClaim(t, p, "a", tc.result)
			if got := p.allocations.claims["a"].memory; len(got) != 1 || got[0].Zone != tc.zone {
				t.Errorf("claim a holds memory %v, expected nodes %s", got, tc.zone)
			}
			if zone, ok := p.memAllocator.AssignedZone(draMemID("a", 0)); !ok || zone != tc.zone {
				t.Errorf("libmem has claim a on nodes %s (%v), expected %s", zone, ok, tc.zone)
			}

			expected := map[string]int64{}
			for name, n := range idle {
				expected[name] = n - tc.lower[name]
				if tc.atMost > 0 && name != tc.result.Device {
					expected[name] = min(expected[name], tc.atMost)
				}
			}
			if got := draMemCapacities(p); !reflect.DeepEqual(got, expected) {
				t.Errorf("memory capacities %v with claim a, expected %v", got, expected)
			}

			if err := p.ReleaseClaim("a", false); err != nil {
				t.Fatalf("failed to release claim a: %v", err)
			}
			if _, ok := p.memAllocator.AssignedZone(draMemID("a", 0)); ok {
				t.Errorf("libmem still holds claim a after its release")
			}
			if got := draMemCapacities(p); !reflect.DeepEqual(got, idle) {
				t.Errorf("memory capacities %v after releasing claim a, expected %v", got, idle)
			}
		})
	}
}

// TestAllocateMemClaimHBM checks that an HBM claim gets memory of HBM nodes
// only. A claim with CPUs and HBM gets each from its own device.
func TestAllocateMemClaimHBM(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	p, _ := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

	// HBM node 2 is in socket 0. HBM node 3 is in socket 1.
	allocateClaim(t, p, "a", draTestMemResult("memdevsocket000hbm", "512Mi"))
	if zone, _ := p.memAllocator.AssignedZone(draMemID("a", 0)); zone != libmem.NewNodeMask(2) {
		t.Errorf("claim a got memory on nodes %s, expected HBM node 2", zone)
	}

	cpus := allocateClaim(t, p, "b", draTestResult(1, "1"), draTestMemResult("memdevnuma003", "512Mi"))
	if !cpus.IsSubsetOf(sys.Node(1).CPUSet()) {
		t.Errorf("claim b got CPUs %s, expected CPUs of node 1", cpus)
	}
	if zone, _ := p.memAllocator.AssignedZone(draMemID("b", 1)); zone != libmem.NewNodeMask(3) {
		t.Errorf("claim b got memory on nodes %s, expected HBM node 3", zone)
	}
	if _, ok := p.memAllocator.AssignedZone(draMemID("b", 0)); ok {
		t.Errorf("claim b got memory for its CPU result")
	}
}

// TestAllocateMemClaimTooLarge checks that a claim fails to prepare when its
// device has too little free memory. The error names the device and its free
// memory. A failed claim holds neither CPUs nor memory.
func TestAllocateMemClaimTooLarge(t *testing.T) {
	p := draTestMemPolicy(t)
	idle := draMemCapacities(p)
	free := freeCPUs(p)

	for _, results := range [][]resourceapi.DeviceRequestAllocationResult{
		{draTestMemResult("memdevnuma000", "3Gi")},
		{draTestResult(0, "1"), draTestMemResult("memdevnuma000", "3Gi")},
		{draTestMemResult("memdevnuma001", "1Gi"), draTestMemResult("memdevnuma000", "3Gi")},
	} {
		_, err := p.AllocateClaim(draTestClaim("a"), results)
		if err == nil || !strings.Contains(err.Error(), "device memdevnuma000: 3Gi of memory requested, only 2Gi free") {
			t.Errorf("claim with results %v prepared with error %v, expected too little memory", results, err)
		}
		if _, ok := p.allocations.claims["a"]; ok {
			t.Fatalf("failed claim a is held")
		}
		if got := draMemCapacities(p); !reflect.DeepEqual(got, idle) {
			t.Errorf("memory capacities %v after a failed claim, expected %v", got, idle)
		}
		if got := freeCPUs(p); !got.Equals(free) {
			t.Errorf("free CPUs %s after a failed claim, expected %s", got, free)
		}
	}
}

// TestAllocateMemClaimAgain checks that a memory claim prepared again keeps
// its memory. Preparing it again with another amount fails.
func TestAllocateMemClaimAgain(t *testing.T) {
	p := draTestMemPolicy(t)

	allocateClaim(t, p, "a", draTestMemResult("memdevsocket000", "1Gi"))
	capacities := draMemCapacities(p)
	zone, _ := p.memAllocator.AssignedZone(draMemID("a", 0))

	allocateClaim(t, p, "a", draTestMemResult("memdevsocket000", "1Gi"))
	if again, _ := p.memAllocator.AssignedZone(draMemID("a", 0)); again != zone {
		t.Errorf("claim a got memory on nodes %s the second time, %s the first", again, zone)
	}
	if got := draMemCapacities(p); !reflect.DeepEqual(got, capacities) {
		t.Errorf("memory capacities %v after preparing claim a again, expected %v", got, capacities)
	}

	_, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestMemResult("memdevsocket000", "2Gi"),
	})
	if err == nil || !strings.Contains(err.Error(), "holds 1073741824 bytes but consumed 2147483648 bytes of device memdevsocket000") {
		t.Errorf("got error %v, expected a size mismatch", err)
	}
}

// TestMemClaimKeepsContainerOut checks that a container that does not fit
// next to a memory claim gets a wider memory zone. The claim keeps its node.
func TestMemClaimKeepsContainerOut(t *testing.T) {
	p := draTestMemPolicy(t)

	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "1536Mi"))
	c := draTestMemContainer("c", "1", "1Gi")
	if err := p.allocateResources(c, "NUMA node #0"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}

	if zone, _ := p.memAllocator.AssignedZone(draMemID("a", 0)); zone != libmem.NewNodeMask(0) {
		t.Errorf("claim a has memory on nodes %s, expected node 0", zone)
	}
	zone := p.allocations.grants["c"].GetMemoryZone()
	if !zone.Contains(0) || zone == libmem.NewNodeMask(0) {
		t.Errorf("container c has memory zone %s, expected node 0 and more", zone)
	}
}

// TestMemClaimLeavesContainer checks that a memory claim does not move the
// memory of a container. The claim fails to prepare if the node has too little
// free memory next to the container.
func TestMemClaimLeavesContainer(t *testing.T) {
	p := draTestMemPolicy(t)

	c := draTestMemContainer("c", "1", "1Gi")
	if err := p.allocateResources(c, "NUMA node #0"); err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	_, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestMemResult("memdevnuma000", "1536Mi"),
	})
	if err == nil || !strings.Contains(err.Error(), "device memdevnuma000: 1536Mi of memory requested, only 1Gi free") {
		t.Errorf("claim a prepared with error %v, expected too little memory", err)
	}
	if zone := p.allocations.grants["c"].GetMemoryZone(); zone != libmem.NewNodeMask(0) {
		t.Errorf("container c has memory zone %s, expected node 0", zone)
	}
}

// TestRestoreMemClaims checks that memory claims keep their nodes across a
// restart. The devices then have the same capacities as before.
func TestRestoreMemClaims(t *testing.T) {
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	dir := t.TempDir()
	cfg := draTestConfig("", "cpuset:15")
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}

	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "1Gi"))
	cpus := allocateClaim(t, p, "b", draTestResult(2, "1"), draTestMemResult("memdevsocket001", "3Gi"))
	memory := map[string][]claimMemory{"a": p.allocations.claims["a"].memory, "b": p.allocations.claims["b"].memory}
	capacities := draMemCapacities(p)

	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	checkClaims(t, p, "a", "b")
	for uid, expected := range memory {
		if got := p.allocations.claims[uid].memory; !reflect.DeepEqual(got, expected) {
			t.Errorf("claim %s holds memory %v after a restart, expected %v", uid, got, expected)
		}
		for i, m := range expected {
			zone, ok := p.memAllocator.AssignedZone(draMemID(uid, i))
			if ok != (m.Size > 0) || zone != m.Zone {
				t.Errorf("libmem has result %d of claim %s on nodes %s (%v), expected %s", i, uid, zone, ok, m.Zone)
			}
		}
	}
	if got := p.allocations.claims["b"].ExclusiveCPUs(); !got.Equals(cpus) {
		t.Errorf("claim b has CPUs %s after a restart, expected %s", got, cpus)
	}
	if got := draMemCapacities(p); !reflect.DeepEqual(got, capacities) {
		t.Errorf("memory capacities %v after a restart, expected %v", got, capacities)
	}
}

// TestRestoreMemClaimRefused checks that a restart fails when the node of a
// memory claim has too little memory for it. The saved claim stays. A restart
// on the machine with the old memory restores it.
func TestRestoreMemClaimRefused(t *testing.T) {
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	small := harness.NewMachine(t, harness.Topology{{Mem: "1G", Cores: 2, Nodes: 2, Packages: 2}}, harness.Host{})
	dir := t.TempDir()
	cfg := draTestConfig("", "cpuset:15")
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "1536Mi"))

	_, err = draRestart(t, dir, small, cfg)
	if err == nil || !strings.Contains(err.Error(), "failed to reinstate DRA claim a") {
		t.Fatalf("got error %v restarting with less memory, expected one naming claim a", err)
	}

	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy with the old memory: %v", err)
	}
	if zone, _ := p.memAllocator.AssignedZone(draMemID("a", 0)); zone != libmem.NewNodeMask(0) {
		t.Errorf("claim a has memory on nodes %s after a restart, expected node 0", zone)
	}
}

// TestRestoreMemClaimMovable checks a restart after the node of a memory
// claim lost its normal memory. libmem adds HBM node 2 to the claim. The
// claim then holds memory on both HBM nodes. The policy no longer publishes
// the device of the claim. Preparing the claim again still succeeds.
func TestRestoreMemClaimMovable(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	movable := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{Movable: "3"})
	dir := t.TempDir()
	cfg := draTestConfig("", "cpuset:0")
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma003", "512Mi"))

	p, err = draRestart(t, dir, movable, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	expected := libmem.NewNodeMask(2, 3)
	if zone, _ := p.memAllocator.AssignedZone(draMemID("a", 0)); zone != expected {
		t.Errorf("libmem has claim a on nodes %s after a restart, expected %s", zone, expected)
	}
	if got := p.allocations.claims["a"].memory; len(got) != 1 || got[0].Zone != expected {
		t.Errorf("claim a holds memory %v after a restart, expected nodes %s", got, expected)
	}
	if _, ok := draMemCapacities(p)["memdevnuma003"]; ok {
		t.Errorf("memdevnuma003 is published, expected no device for a node with only movable memory")
	}
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma003", "512Mi"))
}

// TestRestoreMovedMemClaimMovable checks a restart that moves the CPUs of a
// claim after the node of its memory lost its normal memory. The policy no
// longer publishes the memory device. The claim still keeps its memory.
func TestRestoreMovedMemClaimMovable(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	movable := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{Movable: "3"})
	dir := t.TempDir()
	p, err := draRestart(t, dir, sys, draTestConfig("", "cpuset:0"))
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	cpus := allocateClaim(t, p, "a", draTestResult(1, "1"), draTestMemResult("memdevnuma003", "512Mi"))

	// The claim has to move, because its CPU is now reserved.
	p, err = draRestart(t, dir, movable, draTestConfig("", "cpuset:"+cpus.String()))
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	moved := p.allocations.claims["a"]
	if got := moved.ExclusiveCPUs(); got.Size() != 1 || got.Equals(cpus) || !got.IsSubsetOf(sys.Node(1).CPUSet()) {
		t.Errorf("claim a has CPUs %s after a restart, expected another CPU of node 1 than %s", got, cpus)
	}
	expected := libmem.NewNodeMask(2, 3)
	if zone, _ := p.memAllocator.AssignedZone(draMemID("a", 1)); zone != expected {
		t.Errorf("libmem has claim a on nodes %s after a restart, expected %s", zone, expected)
	}
	if got := moved.memorySize(1); got != 512<<20 {
		t.Errorf("claim a holds %d bytes after a restart, expected %d", got, 512<<20)
	}
}

// TestPinClaimedMems checks the cpuset.mems and the pool of a container
// holding memory claims. It also checks the memory nodes the policy exports
// to the container. The test runs on the e2e VM. There, each node has 2Gi.
// The mock container panics if the policy sets its memory limit.
func TestPinClaimedMems(t *testing.T) {
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	for _, tc := range []struct {
		name    string
		results []resourceapi.DeviceRequestAllocationResult
		holds   []int
		// mem is the memory request of the container. A container with mem
		// also asks for 1 CPU. A container with no mem is besteffort.
		mem string
		// preserved is the cpuset.mems the container keeps, if not "".
		preserved string
		// unpinned turns pinMemory off.
		unpinned bool
		pool     string
		mems     string
		claimed  string
	}{
		{
			name:    "memory claim only",
			results: []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevnuma001", "1Gi")},
			holds:   []int{0},
			pool:    "NUMA node #1",
			mems:    "1",
			claimed: "1",
		},
		{
			// The container gets its own CPU and memory from the pool of the
			// claimed node.
			name:    "memory claim and a memory request",
			results: []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevnuma001", "1Gi")},
			holds:   []int{0},
			mem:     "256Mi",
			pool:    "NUMA node #1",
			mems:    "1",
			claimed: "1",
		},
		{
			// The container goes to the pool of the claimed CPU. Its own
			// memory is on node 0.
			name: "CPU and memory claim and a memory request",
			results: []resourceapi.DeviceRequestAllocationResult{
				draTestResult(0, "1"), draTestMemResult("memdevnuma001", "1Gi"),
			},
			holds:   []int{0, 1},
			mem:     "256Mi",
			pool:    "NUMA node #0",
			mems:    "0-1",
			claimed: "1",
		},
		{
			name: "one request of two",
			results: []resourceapi.DeviceRequestAllocationResult{
				draTestMemResult("memdevnuma000", "512Mi"), draTestMemResult("memdevnuma003", "512Mi"),
			},
			holds:   []int{1},
			pool:    "NUMA node #3",
			mems:    "3",
			claimed: "3",
		},
		{
			name:    "socket claim larger than a node",
			results: []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevsocket000", "3Gi")},
			holds:   []int{0},
			pool:    "socket #0",
			mems:    "0-1",
			claimed: "0-1",
		},
		{
			// A container that keeps its own memory pinning is not pinned to
			// its claim. The policy does not export the claimed nodes to it.
			name:      "preserved memory",
			results:   []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevnuma001", "1Gi")},
			holds:     []int{0},
			preserved: "3",
			mems:      "3",
		},
		{
			// Without pinMemory the policy does not pin the container to the
			// claimed nodes. It still exports them.
			name:     "memory not pinned",
			results:  []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevnuma001", "1Gi")},
			holds:    []int{0},
			unpinned: true,
			pool:     "NUMA node #1",
			mems:     "",
			claimed:  "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := draTestConfig("", "cpuset:15")
			cfg.PinCPU, cfg.PinMemory = true, !tc.unpinned
			p, _ := draTestPolicy(t, sys, cfg)
			allocateClaim(t, p, "a", tc.results...)

			c := draTestContainer(tc.name, v1.PodQOSBestEffort, "0")
			if tc.mem != "" {
				c = draTestMemContainer(tc.name, "1", tc.mem)
			}
			c.devices = holds("a", tc.holds...)
			c.mems, c.preserveMems = tc.preserved, tc.preserved != ""
			grant, err := p.allocatePool(c, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			p.applyGrant(grant)
			p.allocations.addGrant(grant)

			if tc.pool != "" && grant.GetCPUNode().Name() != tc.pool {
				t.Errorf("container is in pool %s, expected %s", grant.GetCPUNode().Name(), tc.pool)
			}
			if c.mems != tc.mems {
				t.Errorf("container has cpuset.mems %q, expected %q", c.mems, tc.mems)
			}
			got, ok := p.ExportResourceData(c)[policyapi.ExportClaimedMems]
			if ok != (tc.claimed != "") || got != tc.claimed {
				t.Errorf("exported %s=%q (%v), expected %q", policyapi.ExportClaimedMems, got, ok, tc.claimed)
			}
		})
	}
}

// TestClaimedMemsFollowZoneUpdate checks that a container keeps its claimed
// memory nodes when libmem moves its own memory zone.
func TestClaimedMemsFollowZoneUpdate(t *testing.T) {
	cfg := draTestConfig("", "cpuset:15")
	cfg.PinMemory = true
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), cfg)

	allocateClaim(t, p, "a", draTestMemResult("memdevnuma001", "512Mi"))
	c := draTestMemContainer("c", "1", "256Mi")
	c.devices = holds("a", 0)
	if err := p.allocateResources(c, ""); err != nil {
		t.Fatalf("failed to allocate container c: %v", err)
	}

	p.updateMemoryZones(map[string]libmem.NodeMask{"c": libmem.NewNodeMask(2, 3)})
	if c.mems != "1-3" {
		t.Errorf("container c has cpuset.mems %q, expected 1-3", c.mems)
	}
}

// TestClaimedHBMInterleave checks that a container holding a CPU claim and an
// HBM claim runs with the HBM node in cpuset.mems. Its interleave memory
// policy is over the HBM node too.
func TestClaimedHBMInterleave(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	cfg := draTestConfig("", "cpuset:0")
	cfg.PinCPU, cfg.PinMemory = true, true
	p, _ := draTestPolicy(t, sys, cfg)

	// HBM node 2 is in socket 0, next to DRAM node 0.
	claim := draTestClaimWithConfigs("a",
		draTestMemoryPolicy(resourceapi.AllocationConfigSourceClaim, "interleave", ""))
	results := []resourceapi.DeviceRequestAllocationResult{
		draTestResult(0, "1"), draTestMemResult("memdevnuma002", "512Mi"),
	}
	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Fatalf("failed to allocate claim a: %v", err)
	}

	c := draTestContainer("c", v1.PodQOSBestEffort, "0")
	c.devices = holds("a", 0, 1)
	c.state = cache.ContainerStateCreating
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)

	mems := grant.GetMemoryZone().Set(2)
	if !mems.Contains(0) || c.mems != mems.MemsetString() {
		t.Errorf("container has cpuset.mems %q, expected node 0, HBM node 2 and its own zone %s",
			c.mems, grant.GetMemoryZone())
	}
	if expected := "MPOL_INTERLEAVE:" + mems.MemsetString() + "[]"; c.mpol != expected {
		t.Errorf("got memory policy %q, expected %q", c.mpol, expected)
	}
	if !cpuset.MustParse(c.cpus).IsSubsetOf(sys.Node(0).CPUSet()) {
		t.Errorf("container runs on CPUs %s, expected CPUs of node 0", c.cpus)
	}
}

// TestClaimedHBMOnly checks that a besteffort container holding only an HBM
// claim goes to the pool of the HBM node. Its cpuset.mems has the HBM node and
// its own memory zone.
func TestClaimedHBMOnly(t *testing.T) {
	sys := harness.NewMachine(t, draTestN6HbmCxl, harness.Host{})
	cfg := draTestConfig("", "cpuset:0")
	cfg.PinCPU, cfg.PinMemory = true, true
	p, _ := draTestPolicy(t, sys, cfg)

	// HBM node 2 and PMEM node 4 are in socket 0, next to DRAM node 0.
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma002", "512Mi"))
	c := draTestContainer("c", v1.PodQOSBestEffort, "0")
	c.devices = holds("a", 0)
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)

	if pool := grant.GetCPUNode().Name(); pool != "socket #0" {
		t.Errorf("container is in pool %s, expected socket #0", pool)
	}
	if zone := grant.GetMemoryZone(); zone != libmem.NewNodeMask(0, 4) {
		t.Errorf("container has memory zone %s, expected nodes 0 and 4", zone)
	}
	if c.mems != "0,2,4" {
		t.Errorf("container has cpuset.mems %q, expected 0,2,4", c.mems)
	}
}

// TestClaimedCPULessDRAMOnly checks that a container holding only a claim on
// a node without CPUs goes to the socket of the node. The node is DRAM here.
func TestClaimedCPULessDRAMOnly(t *testing.T) {
	if harness.Reexec(t, `OVERRIDE_SYS_MEMORY_TYPE={"2": "HBM", "3": "HBM"}`) {
		return
	}
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN6HbmCxl, harness.Host{}), draTestConfig("", "cpuset:0"))

	// DRAM node 4 has no CPUs. It is in socket 0, next to DRAM node 0.
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma004", "512Mi"))
	c := draTestContainer("c", v1.PodQOSBestEffort, "0")
	c.devices = holds("a", 0)
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	if pool := grant.GetCPUNode().Name(); pool != "socket #0" {
		t.Errorf("container is in pool %s, expected socket #0", pool)
	}
}

// TestClaimedMemsOnlyMemoryPolicy checks that a besteffort container holding
// only a memory claim gets a memory policy for the shared CPUs it runs on.
func TestClaimedMemsOnlyMemoryPolicy(t *testing.T) {
	cfg := draTestConfig("", "cpuset:15")
	cfg.PinCPU = true
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), cfg)

	claim := draTestClaimWithConfigs("a",
		draTestMemoryPolicy(resourceapi.AllocationConfigSourceClaim, "interleave", "cpu-nodes"))
	results := []resourceapi.DeviceRequestAllocationResult{draTestMemResult("memdevnuma001", "512Mi")}
	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Fatalf("failed to allocate claim a: %v", err)
	}

	c := draTestContainer("c", v1.PodQOSBestEffort, "0")
	c.devices = holds("a", 0)
	c.state = cache.ContainerStateCreating
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)

	if expected := "MPOL_INTERLEAVE:1[]"; c.mpol != expected {
		t.Errorf("got memory policy %q, expected %q", c.mpol, expected)
	}
}

// TestClaimedMemsL3Pools checks that containers holding only a memory claim go
// to the NUMA node pool of the claimed node. They do not all go to the first
// L3 cache pool of that node.
func TestClaimedMemsL3Pools(t *testing.T) {
	// Each NUMA node has two L3 caches of two CPUs.
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{
		Caches: `[{"cpusets":["0-1","2-3","4-5","6-7","8-9","10-11","12-13","14-15"],"level":3,"size":"16M"}]`,
	})
	cfg := draTestConfig("", "cpuset:15")
	cfg.PinCPU, cfg.PinMemory = true, true
	p, _ := draTestPolicy(t, sys, cfg)

	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "512Mi"))
	cpus := cpuset.New()
	for _, id := range []string{"c0", "c1", "c2", "c3"} {
		c := draTestMemContainer(id, "1", "64Mi")
		c.devices = holds("a", 0)
		grant, err := p.allocatePool(c, "")
		if err != nil {
			t.Fatalf("failed to allocate container %s: %v", id, err)
		}
		p.applyGrant(grant)
		if pool := grant.GetCPUNode().Name(); pool != "NUMA node #0" {
			t.Errorf("container %s is in pool %s, expected NUMA node #0", id, pool)
		}
		cpus = cpus.Union(cpuset.MustParse(c.cpus))
	}
	if !cpus.Equals(sys.Node(0).CPUSet()) {
		t.Errorf("the containers run on CPUs %s, expected all CPUs of node 0", cpus)
	}
}

// TestClaimedMemsSocketLikeRoot checks that a container holding only a memory
// claim goes to the NUMA node pool of the claimed node. Socket 0 has the same
// memory nodes as the root here, because socket 1 has no memory.
func TestClaimedMemsSocketLikeRoot(t *testing.T) {
	sys := draTestMemorylessSystem(t, 1, 3)
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU, cfg.PinMemory = true, true
	p, _ := draTestPolicy(t, sys, cfg)

	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "512Mi"))
	c := draTestMemContainer("c", "1", "64Mi")
	c.devices = holds("a", 0)
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	if pool := grant.GetCPUNode().Name(); pool != "NUMA node #0" {
		t.Errorf("container is in pool %s, expected NUMA node #0", pool)
	}
}

// TestClaimedMemsIsolatedWiderPool checks that a container which requires
// isolated CPUs and holds only a memory claim goes to a wider pool if the pool
// of the claimed node has too few isolated CPUs.
func TestClaimedMemsIsolatedWiderPool(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	// Node 0 has 2 isolated CPUs. Socket 0 has 4.
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma000", "512Mi"))
	c := draTestMemContainer("c", "3", "64Mi")
	c.pod = &mockPod{annotations: map[string]string{strictPreferIsolatedCPUsKey + "/pod": "true"}}
	c.devices = holds("a", 0)
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	if pool := grant.GetCPUNode().Name(); pool != "socket #0" {
		t.Errorf("container is in pool %s, expected socket #0", pool)
	}
	if cpus := grant.IsolatedCPUs(); cpus.Size() != 3 {
		t.Errorf("container got isolated CPUs %s, expected 3", cpus)
	}
}

// TestClaimedMemsWiderPool checks that a container holding only a memory
// claim goes to a wider pool if its CPUs do not fit in the pool of the claimed
// node. It keeps the claimed node in cpuset.mems.
func TestClaimedMemsWiderPool(t *testing.T) {
	cfg := draTestConfig("", "cpuset:15")
	cfg.PinCPU, cfg.PinMemory = true, true
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), cfg)

	// Node 1 has 4 CPUs. Socket 0 has 8.
	allocateClaim(t, p, "a", draTestMemResult("memdevnuma001", "512Mi"))
	c := draTestMemContainer("c", "6", "64Mi")
	c.devices = holds("a", 0)
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)

	if pool := grant.GetCPUNode().Name(); pool != "socket #0" {
		t.Errorf("container is in pool %s, expected socket #0", pool)
	}
	if c.mems != "0-1" {
		t.Errorf("container has cpuset.mems %q, expected 0-1", c.mems)
	}
}

// pcieSystem adds PCIe roots to the packages of a test system.
type pcieSystem struct {
	system.System
	roots map[idset.ID][]string
}

func (s *pcieSystem) Package(id idset.ID) system.CPUPackage {
	return &pciePackage{CPUPackage: s.System.Package(id), roots: s.roots[id]}
}

type pciePackage struct {
	system.CPUPackage
	roots []string
}

func (p *pciePackage) PCIeRoots() []string { return p.roots }

// TestDRAPCIeRoots checks that devices carry their package's PCIe roots, if
// any, and only if list attributes are supported.
func TestDRAPCIeRoots(t *testing.T) {
	sys := &pcieSystem{
		System: testServerSystem(t),
		// Root pci0000:00 has CPUs of both sockets.
		roots: map[idset.ID][]string{0: {"pci0000:00", "pci0000:5d"}, 1: {"pci0000:00", "pci0000:80"}},
	}
	p, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0,1"))

	published := func() map[string][]string {
		roots := map[string][]string{}
		for _, d := range owner.devices {
			if attr, ok := d.Attributes[deviceattribute.StandardDeviceAttributePCIeRoot]; ok {
				roots[d.Name] = attr.StringValues
			}
		}
		return roots
	}

	if got := published(); len(got) != 0 {
		t.Errorf("published PCIe roots %v without list attribute support", got)
	}

	owner.listAttributesSupported = true
	if err := p.Reconfigure(draTestConfig("", "cpuset:0,1")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	expected := map[string][]string{
		"cpudevnuma000":   {"pci0000:00", "pci0000:5d"},
		"cpudevnuma002":   {"pci0000:00", "pci0000:5d"},
		"cpudevsocket000": {"pci0000:00", "pci0000:5d"},
		"cpudevnuma001":   {"pci0000:00", "pci0000:80"},
		"cpudevnuma003":   {"pci0000:00", "pci0000:80"},
		"cpudevsocket001": {"pci0000:00", "pci0000:80"},
		"cpudevmachine":   {"pci0000:00", "pci0000:5d", "pci0000:80"},
		"memdevnuma000":   {"pci0000:00", "pci0000:5d"},
		"memdevnuma002":   {"pci0000:00", "pci0000:5d"},
		"memdevsocket000": {"pci0000:00", "pci0000:5d"},
		"memdevnuma001":   {"pci0000:00", "pci0000:80"},
		"memdevnuma003":   {"pci0000:00", "pci0000:80"},
		"memdevsocket001": {"pci0000:00", "pci0000:80"},
		"memdevmachine":   {"pci0000:00", "pci0000:5d", "pci0000:80"},
		// PMEM nodes 4 and 5 have no CPUs. They are in socket 0.
		"memdevnuma004":       {"pci0000:00", "pci0000:5d"},
		"memdevnuma005":       {"pci0000:00", "pci0000:5d"},
		"memdevsocket000pmem": {"pci0000:00", "pci0000:5d"},
		"memdevmachinepmem":   {"pci0000:00", "pci0000:5d"},
	}
	if got := published(); !reflect.DeepEqual(got, expected) {
		t.Errorf("published PCIe roots %v, expected %v", got, expected)
	}

	// With CPUs for claims on socket 0 only, the machine has the roots of
	// socket 0 only. The memory devices keep theirs.
	if err := p.Reconfigure(draTestConfig("cpuset:"+sys.Package(0).CPUSet().String(), "cpuset:0")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	expected = map[string][]string{
		"cpudevnuma000":       {"pci0000:00", "pci0000:5d"},
		"cpudevnuma002":       {"pci0000:00", "pci0000:5d"},
		"cpudevsocket000":     {"pci0000:00", "pci0000:5d"},
		"cpudevmachine":       {"pci0000:00", "pci0000:5d"},
		"memdevnuma000":       {"pci0000:00", "pci0000:5d"},
		"memdevnuma002":       {"pci0000:00", "pci0000:5d"},
		"memdevsocket000":     {"pci0000:00", "pci0000:5d"},
		"memdevnuma001":       {"pci0000:00", "pci0000:80"},
		"memdevnuma003":       {"pci0000:00", "pci0000:80"},
		"memdevsocket001":     {"pci0000:00", "pci0000:80"},
		"memdevmachine":       {"pci0000:00", "pci0000:5d", "pci0000:80"},
		"memdevnuma004":       {"pci0000:00", "pci0000:5d"},
		"memdevnuma005":       {"pci0000:00", "pci0000:5d"},
		"memdevsocket000pmem": {"pci0000:00", "pci0000:5d"},
		"memdevmachinepmem":   {"pci0000:00", "pci0000:5d"},
	}
	if got := published(); !reflect.DeepEqual(got, expected) {
		t.Errorf("published PCIe roots %v with CPUs of socket 0 only, expected %v", got, expected)
	}
}

// Test which CPU classes a claim may use.
func TestClaimMayUseClass(t *testing.T) {
	for _, tc := range []struct {
		name     string
		class    cfgapi.CPUClass
		expected bool
	}{
		{"frequencies", cfgapi.CPUClass{MinFreq: 800000, MaxFreq: 2000000, FreqGovernor: "powersave"}, true},
		{"LP cores", cfgapi.CPUClass{PctPriority: "low"}, true},
		{"HP cores", cfgapi.CPUClass{PctPriority: "high"}, false},
		{"SST CLOS", cfgapi.CPUClass{SstClosID: ptr.To(0)}, false},
		{"uncore minimum", cfgapi.CPUClass{UncoreMinFreq: 1200000}, false},
		{"uncore maximum", cfgapi.CPUClass{UncoreMaxFreq: 2400000}, false},
		{"turbo priority", cfgapi.CPUClass{TurboPriority: 1}, false},
		{"64-byte name", cfgapi.CPUClass{Name: strings.Repeat("a", 64)}, true},
		{"65-byte name", cfgapi.CPUClass{Name: strings.Repeat("a", 65)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := claimMayUseClass(&tc.class); got != tc.expected {
				t.Errorf("claim may use class: got %v, expected %v", got, tc.expected)
			}
		})
	}
}

// draTestClassConfig is a configuration with the given CPU classes. Each
// class has frequency settings only, unless turbo has it.
func draTestClassConfig(turbo string, names ...string) *cfgapi.Config {
	cfg := draTestConfig("", "cpuset:0,1")
	for _, name := range names {
		cc := &cfgapi.CPUClass{Name: name, MinFreq: 800000, MaxFreq: 2000000}
		if name == turbo {
			cc.TurboPriority = 1
		}
		cfg.CPUClasses = append(cfg.CPUClasses, cc)
	}
	return cfg
}

// Test that the CPU devices list the CPU classes a claim may use, and only
// when the API server accepts list attributes.
func TestDRACPUClasses(t *testing.T) {
	var out strings.Builder
	defer logger.SetOutput(logger.SetOutput(&out))

	const warning = "claims for CPU classes cannot be scheduled"
	sys := testServerSystem(t)
	p, owner := draTestPolicy(t, sys, draTestClassConfig("", "powersave", "performance"))

	published := func() map[string][]string {
		classes := map[string][]string{}
		for _, d := range owner.devices {
			if attr, ok := d.Attributes[draAttrCPUClasses]; ok {
				classes[d.Name] = attr.StringValues
			}
		}
		return classes
	}
	cpuDevices := func(classes ...string) map[string][]string {
		expected := map[string][]string{}
		for _, d := range draDevicesWith(owner.devices, draCapacityCPU) {
			expected[d.Name] = classes
		}
		if len(expected) == 0 {
			t.Fatalf("no CPU devices published")
		}
		return expected
	}

	if got := published(); len(got) != 0 {
		t.Errorf("published CPU classes %v without list attribute support", got)
	}
	if !strings.Contains(out.String(), warning) {
		t.Errorf("no warning that claims for CPU classes cannot be scheduled")
	}
	if _, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(0, "2"),
	}); err != nil {
		t.Errorf("failed to allocate claim without a CPU class: %v", err)
	}

	owner.listAttributesSupported = true
	out.Reset()
	if err := p.Reconfigure(draTestClassConfig("", "powersave", "performance")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got, expected := published(), cpuDevices("performance", "powersave"); !reflect.DeepEqual(got, expected) {
		t.Errorf("published CPU classes %v, expected %v", got, expected)
	}
	if strings.Contains(out.String(), warning) {
		t.Errorf("warning that claims for CPU classes cannot be scheduled with list attribute support")
	}

	// The turbo class is left out. A new class is listed.
	if err := p.Reconfigure(draTestClassConfig("turbo", "powersave", "performance", "turbo", "eco")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got, expected := published(), cpuDevices("eco", "performance", "powersave"); !reflect.DeepEqual(got, expected) {
		t.Errorf("published CPU classes %v after adding eco, expected %v", got, expected)
	}

	// Without a class a claim may use, no device lists classes.
	if err := p.Reconfigure(draTestClassConfig("turbo", "turbo")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := published(); len(got) != 0 {
		t.Errorf("published CPU classes %v without a class a claim may use", got)
	}

	if err := p.Reconfigure(draTestConfig("", "cpuset:0,1")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := published(); len(got) != 0 {
		t.Errorf("published CPU classes %v without CPU classes", got)
	}
}

// TestDRAPublish checks that policy publishes our devices on startup
// and after reconfiguration.
func TestDRAPublish(t *testing.T) {
	sys := testServerSystem(t)
	p, owner := draTestPolicy(t, sys, draTestConfig("", "cpuset:0,1"))

	if got := draDeviceSummary(owner.devices)["cpudevnuma002"].cpus; got != 28 {
		t.Fatalf("node 2 publishes %d CPUs after start, expected 28", got)
	}

	// Reserving one more CPU takes it out of the device it belongs to.
	if err := p.Reconfigure(draTestConfig("", "cpuset:0,1,2")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := draDeviceSummary(owner.devices)["cpudevnuma002"].cpus; got != 27 {
		t.Errorf("node 2 publishes %d CPUs after reserving CPU 2, expected 27", got)
	}
}

// draTestClaim returns a claim with the given UID.
func draTestClaim(uid string) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: "test", UID: types.UID(uid)},
	}
}

// draTestResult is an allocation result of one device.
func draTestResult(node int, cpus string) resourceapi.DeviceRequestAllocationResult {
	r := resourceapi.DeviceRequestAllocationResult{
		Request: "cpus",
		Driver:  "topology-aware.nri.io",
		Pool:    "node",
		Device:  fmt.Sprintf(draNUMADeviceFormat, node),
	}
	if cpus != "" {
		r.ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
			draCapacityCPU: resource.MustParse(cpus),
		}
	}
	return r
}

// draTestSocketResult is an allocation result of one socket device.
func draTestSocketResult(socket int, cpus string) resourceapi.DeviceRequestAllocationResult {
	return draTestDeviceResult(fmt.Sprintf(draSocketDeviceFormat, socket), cpus)
}

// draTestDeviceResult is an allocation result of the named device.
func draTestDeviceResult(device, cpus string) resourceapi.DeviceRequestAllocationResult {
	r := draTestResult(0, cpus)
	r.Device = device
	return r
}

// draTestReserved reserves two normal CPUs of NUMA node 3.
func draTestReserved(sys system.System) string {
	normal := sys.Node(3).CPUSet().Difference(sys.IsolatedCPUs())
	return "cpuset:" + cpuset.New(normal.List()[:2]...).String()
}

// freeCPUs returns the CPUs no grant or claim holds.
func freeCPUs(p *policy) cpuset.CPUSet {
	return grantableCPUs(p.root.FreeSupply())
}

// pinnedContainer records the cpuset, the CPU shares and the memory policy
// that our policy sets on it. A later call replaces an earlier one.
type pinnedContainer struct {
	mockContainer
	devices []string
	hints   topology.Hints
	strict  bool
	cpus    string
	mems    string
	shares  int64
	state   cache.ContainerState
	mpol    string
	// preserveCPUs and preserveMems keep cpus and mems as they are.
	preserveCPUs bool
	preserveMems bool
}

func (c *pinnedContainer) PreserveCpuResources() bool {
	return c.preserveCPUs
}

func (c *pinnedContainer) PreserveMemoryResources() bool {
	return c.preserveMems
}

func (c *pinnedContainer) GetCpusetCpus() string {
	return c.cpus
}

func (c *pinnedContainer) GetCpusetMems() string {
	return c.mems
}

func (c *pinnedContainer) SetCpusetMems(mems string) {
	c.mems = mems
}

func (c *pinnedContainer) GetState() cache.ContainerState {
	return c.state
}

func (c *pinnedContainer) SetMemoryPolicy(mode nri.MpolMode, nodes string, flags ...nri.MpolFlag) {
	c.mpol = fmt.Sprintf("%s:%s%v", mode, nodes, flags)
}

func (c *pinnedContainer) GetTopologyHints() topology.Hints {
	return c.hints
}

func (c *pinnedContainer) StrictTopologyHints() bool {
	return c.strict
}

func (c *pinnedContainer) SetCpusetCpus(cpus string) {
	c.cpus = cpus
}

func (c *pinnedContainer) SetCPUShares(shares int64) {
	c.shares = shares
}

func (c *pinnedContainer) GetCDIDevices() []string {
	return c.devices
}

// holds returns the names of the CDI devices our DRA driver writes for the
// given results of claim uid.
func holds(uid string, indexes ...int) []string {
	devices := []string{}
	for _, i := range indexes {
		devices = append(devices, fmt.Sprintf("%s/device=claim-%s-%d", draDriverName, uid, i))
	}
	return devices
}

// allocateShared gives a container a shared grant of cpu, in pool if one is
// given.
func allocateShared(t *testing.T, p *policy, id, cpu, pool string) *pinnedContainer {
	t.Helper()
	c := &pinnedContainer{mockContainer: mockContainer{
		name:                   id,
		returnValueForGetID:    id,
		returnValueForQOSClass: v1.PodQOSBurstable,
		returnValueForGetResourceRequirements: v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(cpu)},
		},
	}}
	grant, err := p.allocatePool(c, pool)
	if err != nil {
		t.Fatalf("failed to allocate a shared grant: %v", err)
	}
	p.applyGrant(grant)
	return c
}

// allocateClaim allocates a claim, failing the test on error, and returns its
// CPUs.
func allocateClaim(t *testing.T, p *policy, uid string, results ...resourceapi.DeviceRequestAllocationResult) cpuset.CPUSet {
	t.Helper()
	edits, err := p.AllocateClaim(draTestClaim(uid), results)
	if err != nil {
		t.Fatalf("failed to allocate claim %s: %v", uid, err)
	}
	if edits != nil {
		t.Fatalf("claim %s got edits %v, expected none", uid, edits)
	}
	return p.allocations.claims[uid].ExclusiveCPUs()
}

func TestAllocateClaim(t *testing.T) {
	sys := testServerSystem(t)

	tcs := []struct {
		name    string
		results []resourceapi.DeviceRequestAllocationResult
		wantErr string
	}{
		{
			name:    "one node",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(1, "2")},
		},
		{
			name:    "two results on one node",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2"), draTestResult(0, "3")},
		},
		{
			name:    "two nodes",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "1"), draTestResult(2, "1")},
		},
		{
			name:    "a whole node",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(2, "28")},
		},
		{
			name:    "a whole node less the reserved CPUs",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(3, "26")},
		},
		{
			name:    "a reserved CPU",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(3, "27")},
			wantErr: "which offers 26",
		},
		{
			name:    "more than the node has",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(2, "29")},
			wantErr: "which offers 28",
		},
		{
			name:    "no results",
			wantErr: "no allocation results",
		},
		{
			name:    "unknown device",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(9, "1")},
			wantErr: "unknown device",
		},
		{
			name:    "no amount",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "")},
			wantErr: "consumed no cpu",
		},
		{
			name:    "zero",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "0")},
			wantErr: "not a positive whole number",
		},
		{
			name:    "a fraction",
			results: []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "1500m")},
			wantErr: "not a positive whole number",
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
			before := freeCPUs(p)

			edits, err := p.AllocateClaim(draTestClaim("a"), tc.results)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got error %v, expected one containing %q", err, tc.wantErr)
				}
				if got := freeCPUs(p); !got.Equals(before) {
					t.Errorf("a failed claim left CPUs %s claimed", before.Difference(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("failed to allocate claim: %v", err)
			}

			if edits != nil {
				t.Errorf("claim got edits %v, expected none", edits)
			}
			claim := p.allocations.claims["a"]
			cpus := claim.ExclusiveCPUs()
			// Every result has CPUs of its own, as many as it consumed, all
			// on its device.
			if len(claim.results) != len(tc.results) {
				t.Fatalf("claim has %d results, expected %d", len(claim.results), len(tc.results))
			}
			all := cpuset.New()
			for i, r := range tc.results {
				deviceCPUs, _ := p.draDeviceCPUs(r.Device)
				q := r.ConsumedCapacity[draCapacityCPU]
				if got := claim.results[i]; got.Size() != int(q.Value()) || !got.IsSubsetOf(deviceCPUs) ||
					!got.Intersection(all).IsEmpty() {
					t.Errorf("result %d got CPUs %s, expected %d of device %s, none of %s",
						i, got, q.Value(), r.Device, all)
				}
				all = all.Union(claim.results[i])
			}
			if !all.Equals(cpus) {
				t.Errorf("results have CPUs %s, the claim %s", all, cpus)
			}
			for _, id := range sys.NodeIDs() {
				want := 0
				for _, r := range tc.results {
					if r.Device == fmt.Sprintf(draNUMADeviceFormat, id) {
						q := r.ConsumedCapacity[draCapacityCPU]
						want += int(q.Value())
					}
				}
				if got := cpus.Intersection(sys.Node(id).CPUSet()).Size(); got != want {
					t.Errorf("claim got %d CPUs of node %d, expected %d", got, id, want)
				}
			}
			if got := before.Difference(freeCPUs(p)); !got.Equals(cpus) {
				t.Errorf("claim took CPUs %s out of the free supply, expected %s", got, cpus)
			}
		})
	}
}

// A claim takes sharable CPUs only as far as the shared containers can spare
// them, so a node with a little over one sharable CPU left still gives a
// claim its isolated CPUs and that one sharable CPU.
func TestAllocateClaimSparesSharedCPUs(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	// Shared containers of 990m each, one fewer than the pool has sharable
	// CPUs, leave a little over one CPU's worth of shared capacity.
	pool := p.poolForCPUs(sys.Node(0).CPUSet())
	sharable := pool.FreeSupply().SharableCPUs().Size()
	for i := range sharable - 1 {
		allocateShared(t, p, fmt.Sprintf("shared-%d", i), "990m", pool.Name())
	}

	isolated := sys.Node(0).CPUSet().Intersection(sys.IsolatedCPUs())
	cpus := allocateClaim(t, p, "a", draTestResult(0, fmt.Sprint(isolated.Size()+1)))
	if !isolated.IsSubsetOf(cpus) {
		t.Errorf("claim got CPUs %s, expected the isolated %s and one more", cpus, isolated)
	}
}

// TestReserveClaimSparesSharedCPUs checks that reserving a claim grant fails
// if the shared containers left on its sharable CPUs would be overcommitted.
func TestReserveClaimSparesSharedCPUs(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	// Shared containers of 990m each, one fewer than the pool has sharable
	// CPUs, leave a little over one CPU's worth of shared capacity.
	pool := p.poolForCPUs(sys.Node(0).CPUSet())
	sharable := pool.FreeSupply().SharableCPUs()
	for i := range sharable.Size() - 1 {
		allocateShared(t, p, fmt.Sprintf("shared-%d", i), "990m", pool.Name())
	}
	free := freeCPUs(p)

	two := newGrant(pool, nil, cpuNormal, "", cpuset.New(sharable.List()[:2]...), 0, 0, nil, 0)
	if _, err := pool.FreeSupply().Reserve(two, nil); err == nil || !strings.Contains(err.Error(), "can't reserve 0 shared CPUs") {
		t.Fatalf("got error %v reserving %s, expected an overcommit", err, two)
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("a refused claim grant left CPUs %s reserved", free.Difference(got))
	}

	one := newGrant(pool, nil, cpuNormal, "", cpuset.New(sharable.List()[0]), 0, 0, nil, 0)
	if _, err := pool.FreeSupply().Reserve(one, nil); err != nil {
		t.Errorf("failed to reserve %s: %v", one, err)
	}
	if got := freeCPUs(p); !got.Equals(free.Difference(one.ExclusiveCPUs())) {
		t.Errorf("free CPUs are %s after reserving %s, expected %s", got, one, free.Difference(one.ExclusiveCPUs()))
	}
}

// TestAllocateClaimPicksByTopology checks that a claim for two CPUs
// gets both threads of one core, not one thread of each of two cores.
func TestAllocateClaimPicksByTopology(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	cpus := allocateClaim(t, p, "a", draTestResult(1, "2"))
	if core := sys.CPU(cpus.List()[0]).ThreadCPUSet(); !core.Equals(cpus) {
		t.Errorf("claim got CPUs %s, expected the threads of one core, such as %s", cpus, core)
	}
}

// TestAllocateClaimAgain checks that preparing a claim again gets the same CPUs.
func TestAllocateClaimAgain(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	first := allocateClaim(t, p, "a", draTestResult(0, "2"))
	free := freeCPUs(p)

	again := allocateClaim(t, p, "a", draTestResult(0, "2"))
	if !again.Equals(first) {
		t.Errorf("claim got CPUs %s the second time, %s the first", again, first)
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("preparing a claim again changed the free CPUs from %s to %s", free, got)
	}

	// A claim cannot change what it consumed once it has CPUs.
	if _, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(0, "3"),
	}); err == nil || !strings.Contains(err.Error(), "but consumed 3 CPUs of device cpudevnuma000") {
		t.Errorf("got error %v, expected a size mismatch", err)
	}
	// Nor move them to another node.
	if _, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(1, "2"),
	}); err == nil || !strings.Contains(err.Error(), "holds device cpudevnuma000, not cpudevnuma001") {
		t.Errorf("got error %v, expected a node mismatch", err)
	}
}

// TestAllocateClaimsExclusive checks that claims on one node get disjoint CPUs,
// a claim the node cannot fill fails, and a failed multi-result claim leaves nothing claimed.
func TestAllocateClaimsExclusive(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	a := allocateClaim(t, p, "a", draTestResult(0, "4"))
	b := allocateClaim(t, p, "b", draTestResult(0, "4"))
	if !a.Intersection(b).IsEmpty() {
		t.Errorf("claims a (%s) and b (%s) share CPUs", a, b)
	}

	free := freeCPUs(p)
	left := free.Intersection(sys.Node(0).CPUSet()).Size()
	tooMany := fmt.Sprintf("%d", left+1)

	if _, err := p.AllocateClaim(draTestClaim("c"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(0, tooMany),
	}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("only %d free", left)) {
		t.Errorf("got error %v, expected exhaustion of node 0", err)
	}

	if _, err := p.AllocateClaim(draTestClaim("d"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(1, "1"), draTestResult(0, tooMany),
	}); err == nil {
		t.Errorf("claim d succeeded, expected exhaustion of node 0")
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("failed claims left CPUs %s claimed", free.Difference(got))
	}
}

// checkClaims checks the policy claims.
func checkClaims(t *testing.T, p *policy, want ...types.UID) {
	t.Helper()
	got, err := p.Claims()
	if err != nil {
		t.Fatalf("failed to list claims: %v", err)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("policy lists claims %v, expected %v", got, want)
	}
}

// TestReleaseClaim checks that releasing a claim frees its CPUs,
// that releasing an unknown or already released claim has no effect,
// and that released CPUs can be claimed again.
func TestReleaseClaim(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	free := freeCPUs(p)

	a := allocateClaim(t, p, "a", draTestResult(0, "2"), draTestResult(1, "2"))
	b := allocateClaim(t, p, "b", draTestResult(0, "2"))
	checkClaims(t, p, "a", "b")

	if err := p.ReleaseClaim("a", false); err != nil {
		t.Fatalf("failed to release claim a: %v", err)
	}
	checkClaims(t, p, "b")
	if got := freeCPUs(p); !got.Equals(free.Difference(b)) {
		t.Errorf("free CPUs are %s after releasing a, expected all but b's %s", got, b)
	}

	// Releasing a claim we do not know, or one we have released, is nothing.
	for _, uid := range []types.UID{"a", "unknown"} {
		if err := p.ReleaseClaim(uid, false); err != nil {
			t.Errorf("failed to release claim %s: %v", uid, err)
		}
	}
	if got := freeCPUs(p); !got.Equals(free.Difference(b)) {
		t.Errorf("free CPUs are %s after releasing nothing, expected %s", got, free.Difference(b))
	}

	// The released CPUs can be claimed again.
	c := allocateClaim(t, p, "c", draTestResult(0, "2"), draTestResult(1, "2"))
	if !c.Equals(a) {
		t.Errorf("claim c got CPUs %s, expected the %s claim a released", c, a)
	}
}

// A container holding claims runs on their CPUs, and also on its own CPUs if
// it has a CPU request: exclusive, shared or reserved ones. It keeps its
// claimed CPUs as other claims come and go. A variable naming other CPUs or a
// claim we do not hold is ignored.
func TestPinClaimedCPUs(t *testing.T) {
	sys := testServerSystem(t)

	// Every case gets a policy of its own holding these claims, a on node 0
	// and b on node 1.
	setup := func(t *testing.T) (p *policy, a, b cpuset.CPUSet) {
		cfg := draTestConfig("", draTestReserved(sys))
		cfg.PinCPU = true
		p, _ = draTestPolicy(t, sys, cfg)
		a = allocateClaim(t, p, "a", draTestResult(0, "2"))
		b = allocateClaim(t, p, "b", draTestResult(1, "2"))
		return p, a, b
	}

	tcs := []struct {
		name      string
		namespace string
		qos       v1.PodQOSClass
		cpu       string
		devices   []string
		claims    []string
		exclusive int
		portion   int  // shared or reserved milli-CPU the container gets
		reserved  bool // the container gets reserved CPUs
	}{
		{
			name:    "besteffort",
			qos:     v1.PodQOSBestEffort,
			devices: holds("a", 0),
			claims:  []string{"a"},
		},
		{
			name:    "shared",
			qos:     v1.PodQOSBurstable,
			cpu:     "100m",
			devices: holds("a", 0),
			claims:  []string{"a"},
			portion: 100,
		},
		{
			name:      "reserved",
			namespace: "kube-system",
			qos:       v1.PodQOSBurstable,
			cpu:       "100m",
			devices:   holds("a", 0),
			claims:    []string{"a"},
			portion:   100,
			reserved:  true,
		},
		{
			// A reserved container with no CPU request runs on its claims
			// only, as a besteffort one does.
			name:      "reserved, no request",
			namespace: "kube-system",
			qos:       v1.PodQOSBestEffort,
			devices:   holds("a", 0),
			claims:    []string{"a"},
			reserved:  true,
		},
		{
			// 1500m gives one exclusive CPU and a 500m shared portion.
			name:      "exclusive and shared",
			qos:       v1.PodQOSGuaranteed,
			cpu:       "1500m",
			devices:   holds("a", 0),
			claims:    []string{"a"},
			exclusive: 1,
			portion:   500,
		},
		{
			name:      "exclusive",
			qos:       v1.PodQOSGuaranteed,
			cpu:       "2",
			devices:   holds("a", 0),
			claims:    []string{"a"},
			exclusive: 2,
		},
		{
			name:    "two claims",
			qos:     v1.PodQOSBurstable,
			cpu:     "100m",
			devices: append(holds("a", 0), holds("b", 0)...),
			claims:  []string{"a", "b"},
			portion: 100,
		},
		{
			// Claim a has a single result.
			name:    "unknown result",
			qos:     v1.PodQOSBurstable,
			cpu:     "100m",
			devices: holds("a", 1),
		},
		{
			name:    "unknown claim",
			qos:     v1.PodQOSBurstable,
			cpu:     "100m",
			devices: holds("x", 0),
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			p, a, b := setup(t)
			claimed := cpuset.New()
			for _, uid := range tc.claims {
				claimed = claimed.Union(map[string]cpuset.CPUSet{"a": a, "b": b}[uid])
			}

			c := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   tc.name,
					namespace:              tc.namespace,
					returnValueForGetID:    tc.name,
					returnValueForQOSClass: tc.qos,
				},
				devices: tc.devices,
			}
			if tc.cpu != "" {
				c.returnValueForGetResourceRequirements = v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(tc.cpu)},
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse(tc.cpu)},
				}
			}
			grant, err := p.allocatePool(c, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			p.applyGrant(grant)

			exclusive := grant.ExclusiveCPUs()
			if exclusive.Size() != tc.exclusive {
				t.Fatalf("got exclusive CPUs %s, expected %d", exclusive, tc.exclusive)
			}
			pinned := cpuset.MustParse(c.cpus)
			if claimed.IsEmpty() {
				if pinned.IsEmpty() || !pinned.Intersection(a.Union(b)).IsEmpty() {
					t.Errorf("pinned to %s, expected shared CPUs, none of %s", pinned, a.Union(b))
				}
				return
			}
			own := exclusive
			switch {
			case tc.portion > 0 && tc.reserved:
				own = grant.ReservedCPUs()
			case tc.portion > 0:
				own = own.Union(grant.SharedCPUs())
			}
			if want := own.Union(claimed); !pinned.Equals(want) {
				t.Errorf("pinned to %s, expected %s", pinned, want)
			}

			// A container with normal CPUs goes to the pool of its claims,
			// so its memory comes from there. A container with reserved CPUs
			// stays in the root pool, where the reserved CPUs are.
			pool := p.poolForCPUs(claimed)
			if tc.reserved {
				pool = p.root
			}
			if got := grant.GetCPUNode(); !got.IsSameNode(pool) {
				t.Errorf("granted from %s, expected %s", got.Name(), pool.Name())
			}
			mems := libmem.NewNodeMask(pool.GetMemset(memoryAll).Members()...)
			if zone := grant.GetMemoryZone(); zone == 0 || zone.And(mems) != zone {
				t.Errorf("got memory zone %s, expected one within %s", zone, mems)
			}
			if portion := grant.CPUPortion(); portion != tc.portion {
				t.Errorf("granted %dm shared or reserved CPU, expected %dm", portion, tc.portion)
			}
			// As for mixed exclusive and shared CPUs, the CPU shares come from
			// the shared or reserved portion if there is one, otherwise from
			// all CPUs the container runs on.
			milliCPU := tc.portion
			if milliCPU == 0 {
				milliCPU = 1000 * pinned.Size()
			}
			if want := cache.MilliCPUToShares(int64(milliCPU)); c.shares != int64(want) {
				t.Errorf("got CPU shares %d, expected %d", c.shares, want)
			}

			// While another claim is held, the container keeps its claimed
			// CPUs and does not run on the other claim's CPUs. Once that
			// claim is released, the container is back where it started.
			// Node 0 has two isolated CPUs, so a claim for four takes some
			// shared CPUs too.
			cpus := allocateClaim(t, p, "c", draTestResult(0, "4"))
			if got := cpuset.MustParse(c.cpus); !claimed.IsSubsetOf(got) || !got.Intersection(cpus).IsEmpty() {
				t.Errorf("pinned to %s while claim c holds %s, expected all of %s and none of %s",
					got, cpus, claimed, cpus)
			}
			if err := p.ReleaseClaim("c", false); err != nil {
				t.Fatalf("failed to release claim c: %v", err)
			}
			if got := cpuset.MustParse(c.cpus); !got.Equals(pinned) {
				t.Errorf("pinned to %s after claim c came and went, expected %s", got, pinned)
			}
		})
	}
}

// A container exports the CPUs of its claims apart from its own CPUs.
func TestExportClaimedCPUs(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	a := allocateClaim(t, p, "a", draTestResult(0, "2"))

	tcs := []struct {
		name    string
		qos     v1.PodQOSClass
		cpu     string
		devices []string
		claimed cpuset.CPUSet
	}{
		{"besteffort", v1.PodQOSBestEffort, "", holds("a", 0), a},
		{"exclusive", v1.PodQOSGuaranteed, "2", holds("a", 0), a},
		{"no claim", v1.PodQOSBurstable, "100m", nil, cpuset.New()},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			c := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   tc.name,
					returnValueForGetID:    tc.name,
					returnValueForQOSClass: tc.qos,
				},
				devices: tc.devices,
			}
			if tc.cpu != "" {
				c.returnValueForGetResourceRequirements = v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(tc.cpu)},
					Limits:   v1.ResourceList{v1.ResourceCPU: resource.MustParse(tc.cpu)},
				}
			}
			grant, err := p.allocatePool(c, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			p.allocations.addGrant(grant)

			data := p.ExportResourceData(c)
			got, ok := data[policyapi.ExportClaimedCPUs]
			switch {
			case tc.claimed.IsEmpty() && ok:
				t.Errorf("exported %s=%q, expected none", policyapi.ExportClaimedCPUs, got)
			case !tc.claimed.IsEmpty() && got != tc.claimed.String():
				t.Errorf("exported %s=%q, expected %q", policyapi.ExportClaimedCPUs, got, tc.claimed)
			}
			for _, key := range []string{policyapi.ExportSharedCPUs, policyapi.ExportIsolatedCPUs, policyapi.ExportExclusiveCPUs} {
				if own, ok := data[key]; ok && !cpuset.MustParse(own).Intersection(tc.claimed).IsEmpty() {
					t.Errorf("exported %s=%q, which has claimed CPUs %s", key, own, tc.claimed)
				}
			}
		})
	}
}

// A container naming some requests of a claim runs only on the CPUs of those
// requests, and the policy exports these CPUs to it as its claimed CPUs.
func TestPinClaimRequests(t *testing.T) {
	sys := testServerSystem(t)
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	p, _ := draTestPolicy(t, sys, cfg)

	allocateClaim(t, p, "a", draTestResult(0, "2"), draTestResult(1, "2"))
	results := p.allocations.claims["a"].results

	for _, tc := range []struct {
		name    string
		devices []string
		expect  cpuset.CPUSet
	}{
		{"first request", holds("a", 0), results[0]},
		{"second request", holds("a", 1), results[1]},
		{"both requests", holds("a", 0, 1), results[0].Union(results[1])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   tc.name,
					returnValueForGetID:    tc.name,
					returnValueForQOSClass: v1.PodQOSBestEffort,
				},
				devices: tc.devices,
			}
			grant, err := p.allocatePool(c, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			p.applyGrant(grant)
			p.allocations.addGrant(grant)
			defer p.releasePool(c)

			if pinned := cpuset.MustParse(c.cpus); !pinned.Equals(tc.expect) {
				t.Errorf("pinned to %s, expected %s", pinned, tc.expect)
			}
			if got := p.ExportResourceData(c)[policyapi.ExportClaimedCPUs]; got != tc.expect.String() {
				t.Errorf("exported claimed CPUs %q, expected %q", got, tc.expect)
			}
		})
	}
}

// The CPUs of each result of a claim are saved and restored with the claim.
func TestClaimResultsSurviveRestore(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	allocateClaim(t, p, "a", draTestResult(0, "2"), draTestResult(1, "3"))

	data, err := p.allocations.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to save allocations: %v", err)
	}
	restored := p.newAllocations()
	if err := restored.UnmarshalJSON(data); err != nil {
		t.Fatalf("failed to restore allocations: %v", err)
	}

	want, got := p.allocations.claims["a"].results, restored.claims["a"].results
	if len(got) != len(want) || !got[0].Equals(want[0]) || !got[1].Equals(want[1]) {
		t.Errorf("restored results %v, expected %v", got, want)
	}
}

// A besteffort container holding a claim does not run on shared CPUs, so it
// holds back no shared capacity of its pool: the rest of its node can still
// be claimed.
func TestClaimingContainerSparesSharedCPUs(t *testing.T) {
	sys := testServerSystem(t)
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	p, _ := draTestPolicy(t, sys, cfg)

	allocateClaim(t, p, "a", draTestResult(0, "2"))
	c := &pinnedContainer{
		mockContainer: mockContainer{
			name:                   "claimer",
			returnValueForGetID:    "claimer",
			returnValueForQOSClass: v1.PodQOSBestEffort,
		},
		devices: holds("a", 0),
	}
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)

	left := freeCPUs(p).Intersection(sys.Node(0).CPUSet()).Size()
	allocateClaim(t, p, "b", draTestResult(0, fmt.Sprint(left)))
}

// Claims are allocated before their container and its hints are known, so
// strict topology hints apply only to the container's own CPUs. A container
// whose claimed CPUs fail the hint is allocated anyway and keeps the claim.
func TestClaimStrictTopologyHint(t *testing.T) {
	sys := testServerSystem(t)

	for _, tc := range []struct {
		name    string
		aligned bool
	}{
		{name: "aligned claim", aligned: true},
		{name: "misaligned claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := draTestConfig("", draTestReserved(sys))
			cfg.PinCPU = true
			p, _ := draTestPolicy(t, sys, cfg)

			a := allocateClaim(t, p, "a", draTestResult(0, "2"))
			hinted := sys.Node(0).CPUSet()
			if !tc.aligned {
				hinted = hinted.Difference(a)
			}
			c := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   "claimer",
					returnValueForGetID:    "claimer",
					returnValueForQOSClass: v1.PodQOSBestEffort,
				},
				devices: holds("a", 0),
				hints:   topology.Hints{"test": {CPUs: hinted.String()}},
				strict:  true,
			}

			grant, err := p.allocatePool(c, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			if !grant.ClaimedCPUs().Equals(a) {
				t.Errorf("holding %s, expected the claim's %s", grant.ClaimedCPUs(), a)
			}
		})
	}
}

// A container holding a claim stays on it across a reconfiguration.
func TestReconfigureKeepsClaimer(t *testing.T) {
	sys := testServerSystem(t)
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	p, _ := draTestPolicy(t, sys, cfg)

	a := allocateClaim(t, p, "a", draTestResult(0, "2"))
	c := &pinnedContainer{
		mockContainer: mockContainer{
			name:                   "claimer",
			returnValueForGetID:    "claimer",
			returnValueForQOSClass: v1.PodQOSBestEffort,
		},
		devices: holds("a", 0),
	}
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)
	if pinned := cpuset.MustParse(c.cpus); !pinned.Equals(a) {
		t.Fatalf("pinned to %s, expected the claim's %s", pinned, a)
	}

	cfg = draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	grant, _ = p.allocations.getGrant("claimer")
	if pinned := cpuset.MustParse(c.cpus); !pinned.Equals(a) || !grant.ClaimedCPUs().Equals(a) {
		t.Errorf("pinned to %s, holding %s after reconfiguring, expected the claim's %s",
			pinned, grant.ClaimedCPUs(), a)
	}
}

// TestClaimAndContainerWithOneID verifies that a claim and a container
// with the same ID both survive a reconfiguration and a round trip through the cache.
func TestClaimAndContainerWithOneID(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	c := allocateShared(t, p, "a", "100m", "")
	allocateClaim(t, p, "a", draTestResult(0, "2"))
	free := freeCPUs(p)

	cfg := draTestConfig("", draTestReserved(sys))
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if g, ok := p.allocations.grants["a"]; !ok {
		t.Errorf("container grant a lost in a reconfiguration")
	} else if pool := g.GetCPUNode(); pool != p.nodes[pool.Name()] {
		t.Errorf("container grant a still refers to the pools from before the reconfiguration")
	}
	if _, ok := p.allocations.claims["a"]; !ok {
		t.Errorf("claim grant a lost in a reconfiguration")
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("free CPUs are %s after reconfiguring, expected %s", got, free)
	}

	data, err := p.allocations.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to marshal allocations: %v", err)
	}
	p.cache = &mockCache{returnValue1ForLookupContainer: c, returnValue2ForLookupContainer: true}
	restored := p.newAllocations()
	if err := restored.UnmarshalJSON(data); err != nil {
		t.Fatalf("failed to unmarshal allocations: %v", err)
	}
	if len(restored.grants) != 1 || len(restored.claims) != 1 {
		t.Errorf("restored %d container and %d claim grants from %s, expected one of each",
			len(restored.grants), len(restored.claims), data)
	}
}

// TestReconfigureKeepsClaims verifies that a reconfiguration keeps
// the claimed CPUs out of the rebuilt pools.
// It also verifies that a refused reconfiguration does not alter the
// state of the claimed CPUs.
func TestReconfigureKeepsClaims(t *testing.T) {
	sys := testServerSystem(t)
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	p, _ := draTestPolicy(t, sys, cfg)

	shared := allocateShared(t, p, "shared", "100m", "")
	a := allocateClaim(t, p, "a", draTestResult(0, "2"))
	free := freeCPUs(p)

	cfg = draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("free CPUs are %s after reconfiguring, expected %s", got, free)
	}
	if pinned := cpuset.MustParse(shared.cpus); pinned.IsEmpty() || !pinned.Intersection(a).IsEmpty() {
		t.Errorf("shared container pinned to %s after reconfiguring, claim a has %s", pinned, a)
	}

	prio := defaultPrio
	refused := draTestConfig("", "cpuset:"+cpuset.New(a.List()[0]).String())
	refused.DefaultCPUPriority = cfgapi.PriorityLow
	err := p.Reconfigure(refused)
	if err == nil || !strings.Contains(err.Error(), "can't reserve") {
		t.Fatalf("got error %v reserving a claimed CPU, expected a refusal", err)
	}
	if defaultPrio != prio {
		t.Errorf("default CPU priority is %s after a refused reconfiguration, expected %s", defaultPrio, prio)
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("free CPUs are %s after a refused reconfiguration, expected %s", got, free)
	}
	if again := allocateClaim(t, p, "a", draTestResult(0, "2")); !again.Equals(a) {
		t.Errorf("claim a has CPUs %s after a refused reconfiguration, expected %s", again, a)
	}
}

// draRestart sets up and starts a policy with its cache under dir, as the
// plugin does after a restart, and returns the error of its setup.
func draRestart(t *testing.T, dir string, sys system.System, cfg *cfgapi.Config) (*policy, error) {
	t.Helper()
	cch, err := cache.NewCache(cache.Options{CacheDir: filepath.Join(dir, "cache")})
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	p := New().(*policy)
	if err := p.Setup(&policyapi.BackendOptions{
		Cache:  cch,
		System: sys,
		Owner:  &draTestOwner{},
		Config: cfg,
	}); err != nil {
		return nil, err
	}
	if err := p.Start(); err != nil {
		t.Fatalf("failed to start policy: %v", err)
	}
	return p, nil
}

// TestRestoreClaims verifies that claims keep their CPUs across a restart,
// including a claim with no container, and that a container created later
// is pinned to the CPUs of its claim.
func TestRestoreClaims(t *testing.T) {
	sys := testServerSystem(t)
	dir := t.TempDir()
	cfg := draTestConfig("", draTestReserved(sys))
	cfg.PinCPU = true
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}

	a := allocateClaim(t, p, "a", draTestResult(0, "2"))
	b := allocateClaim(t, p, "b", draTestResult(1, "2"), draTestResult(2, "1"))
	free := freeCPUs(p)
	results := p.allocations.claims["b"].results

	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	checkClaims(t, p, "a", "b")
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
		t.Errorf("claim a has CPUs %s after a restart, expected %s", got, a)
	}
	if got := p.allocations.claims["b"].ExclusiveCPUs(); !got.Equals(b) {
		t.Errorf("claim b has CPUs %s after a restart, expected %s", got, b)
	}
	if got := p.allocations.claims["b"].results; !reflect.DeepEqual(got, results) {
		t.Errorf("claim b has results %v after a restart, expected %v", got, results)
	}
	if got := freeCPUs(p); !got.Equals(free) {
		t.Errorf("free CPUs are %s after a restart, expected %s", got, free)
	}

	c := &pinnedContainer{
		mockContainer: mockContainer{
			name:                   "claimer",
			returnValueForGetID:    "claimer",
			returnValueForQOSClass: v1.PodQOSBestEffort,
		},
		devices: holds("a", 0),
	}
	grant, err := p.allocatePool(c, "")
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}
	p.applyGrant(grant)
	if pinned := cpuset.MustParse(c.cpus); !pinned.Equals(a) {
		t.Errorf("pinned to %s after a restart, expected the claim's %s", pinned, a)
	}
}

// TestRestoreClaimsRefused verifies that a restart fails on a claim whose
// node has too few CPUs for it, naming the claim, and that the claim is
// restored once the cause is gone.
func TestRestoreClaimsRefused(t *testing.T) {
	sys := testServerSystem(t)

	for _, tc := range []struct {
		name string
		// restart restarts the policy so that it cannot hold claim a.
		restart func(t *testing.T, dir string, a cpuset.CPUSet) error
		err     string
	}{
		{
			name: "claimed CPUs reserved",
			restart: func(t *testing.T, dir string, a cpuset.CPUSet) error {
				cfg := draTestConfig("", "cpuset:"+cpuset.New(a.List()[0]).String())
				_, err := draRestart(t, dir, sys, cfg)
				return err
			},
			err: "because they are reserved",
		},
		{
			// An isolated CPU may be reserved if it is the only one.
			name: "claimed isolated CPU reserved",
			restart: func(t *testing.T, dir string, a cpuset.CPUSet) error {
				isolated := a.Intersection(sys.IsolatedCPUs())
				if isolated.IsEmpty() {
					t.Fatalf("claim a holds no isolated CPUs: %s", a)
				}
				cfg := draTestConfig("", "cpuset:"+cpuset.New(isolated.List()[0]).String())
				_, err := draRestart(t, dir, sys, cfg)
				return err
			},
			err: "because they are reserved",
		},
		{
			name: "claimed CPUs not available",
			restart: func(t *testing.T, dir string, a cpuset.CPUSet) error {
				available := sys.CPUSet().Difference(cpuset.New(a.List()[0]))
				cfg := draTestConfig("cpuset:"+available.String(), draTestReserved(sys))
				_, err := draRestart(t, dir, sys, cfg)
				return err
			},
			err: "can't reserve exclusive CPUs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := draTestConfig("", draTestReserved(sys))
			p, err := draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			// Claim all of node 0, its isolated CPUs too.
			a := allocateClaim(t, p, "a", draTestResult(0, fmt.Sprint(sys.Node(0).CPUSet().Size())))

			err = tc.restart(t, dir, a)
			if err == nil || !strings.Contains(err.Error(), "DRA claim a") || !strings.Contains(err.Error(), tc.err) ||
				!strings.Contains(err.Error(), "failed to move it") {
				t.Fatalf("got error %v restarting, expected one naming claim a and %q", err, tc.err)
			}

			p, err = draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to restart policy with the old config: %v", err)
			}
			if _, ok := p.allocations.claims["a"]; !ok {
				t.Fatalf("claim a not restored with the old config")
			}
			if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
				t.Errorf("claim a has CPUs %s after a restart, expected %s", got, a)
			}
		})
	}
}

// TestRestoreClaimsMoved verifies that a restart moves a claim which cannot
// keep its CPUs to other CPUs of the same node. Each result gets as many CPUs
// as before, and the other claims keep their CPUs.
func TestRestoreClaimsMoved(t *testing.T) {
	sys := testServerSystem(t)
	node0 := sys.Node(0).CPUSet()

	for _, tc := range []struct {
		name string
		// restart restarts the policy so that claim a cannot keep its CPUs.
		restart func(t *testing.T, dir string, a cpuset.CPUSet) (*policy, error)
		// keepsB tells whether claim b keeps its CPUs.
		keepsB bool
	}{
		{
			name: "claimed CPU reserved",
			restart: func(t *testing.T, dir string, a cpuset.CPUSet) (*policy, error) {
				cfg := draTestConfig("", "cpuset:"+cpuset.New(a.List()[0]).String())
				return draRestart(t, dir, sys, cfg)
			},
			keepsB: true,
		},
		{
			name: "pool gone",
			restart: func(t *testing.T, dir string, a cpuset.CPUSet) (*policy, error) {
				file := filepath.Join(dir, "cache", "cache")
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatalf("failed to read cache: %v", err)
				}
				gone := strings.ReplaceAll(string(data), "NUMA node #0", "NUMA node #9")
				if err := os.WriteFile(file, []byte(gone), 0o600); err != nil {
					t.Fatalf("failed to write cache: %v", err)
				}
				return draRestart(t, dir, sys, draTestConfig("", draTestReserved(sys)))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p, err := draRestart(t, dir, sys, draTestConfig("", draTestReserved(sys)))
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			b := allocateClaim(t, p, "b", draTestResult(0, "2"))
			a := allocateClaim(t, p, "a", draTestResult(0, "1"), draTestResult(0, "2"))

			p, err = tc.restart(t, dir, a)
			if err != nil {
				t.Fatalf("failed to restart policy: %v", err)
			}
			if tc.keepsB {
				if got := p.allocations.claims["b"].ExclusiveCPUs(); !got.Equals(b) {
					t.Errorf("claim b has CPUs %s after a restart, expected %s", got, b)
				}
			}

			taken := p.reserved
			for _, uid := range []string{"a", "b"} {
				c, ok := p.allocations.claims[uid]
				if !ok {
					t.Fatalf("claim %s not restored", uid)
				}
				sizes := map[string][]int{"a": {1, 2}, "b": {2}}[uid]
				if len(c.results) != len(sizes) {
					t.Fatalf("claim %s has %d results after a restart, expected %d", uid, len(c.results), len(sizes))
				}
				all := cpuset.New()
				for i, cpus := range c.results {
					if cpus.Size() != sizes[i] || !cpus.IsSubsetOf(node0) || !cpus.Intersection(taken).IsEmpty() {
						t.Errorf("result #%d of claim %s has CPUs %s after a restart, expected %d CPUs of node 0 not in %s",
							i, uid, cpus, sizes[i], taken)
					}
					taken = taken.Union(cpus)
					all = all.Union(cpus)
				}
				if got := c.ExclusiveCPUs(); !got.Equals(all) {
					t.Errorf("claim %s has CPUs %s after a restart, expected those of its results %s", uid, got, all)
				}
			}
		})
	}
}

// TestRestoreClaimDevices verifies that claims keep their devices across a
// restart, that a socket claim which cannot keep its CPUs moves to other CPUs
// of its socket, and that a claim saved without its devices gets the NUMA
// devices of its CPUs.
func TestRestoreClaimDevices(t *testing.T) {
	sys := testServerSystem(t)
	dir := t.TempDir()
	p, err := draRestart(t, dir, sys, draTestConfig("", draTestReserved(sys)))
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	allocateClaim(t, p, "a", draTestResult(0, "2"))
	b := allocateClaim(t, p, "b", draTestSocketResult(1, "3"))

	devices := func(p *policy, uid string) []string {
		t.Helper()
		c, ok := p.allocations.claims[uid]
		if !ok {
			t.Fatalf("claim %s not restored", uid)
		}
		return c.devices
	}

	// Reserving a CPU of claim b moves it. Reserved CPUs must not mix
	// isolated and normal ones.
	gone := b.Difference(sys.IsolatedCPUs()).List()[0]
	cfg := draTestConfig("", draTestReserved(sys)+","+cpuset.New(gone).String())
	if p, err = draRestart(t, dir, sys, cfg); err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	if got := devices(p, "a"); !slices.Equal(got, []string{"cpudevnuma000"}) {
		t.Errorf("claim a has devices %v after a restart, expected cpudevnuma000", got)
	}
	if got := devices(p, "b"); !slices.Equal(got, []string{"cpudevsocket001"}) {
		t.Errorf("claim b has devices %v after a restart, expected cpudevsocket001", got)
	}
	moved := p.allocations.claims["b"].ExclusiveCPUs()
	if moved.Size() != 3 || !moved.IsSubsetOf(sys.Package(1).CPUSet()) || moved.Contains(gone) {
		t.Errorf("claim b has CPUs %s after a restart, expected 3 CPUs of socket 1 without %d", moved, gone)
	}

	// A cache with no devices for claims, as older versions write it.
	file := filepath.Join(dir, "cache", "cache")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("failed to read cache: %v", err)
	}
	old := regexp.MustCompile(`,?\\?"Devices\\?":\[[^\]]*\]`).ReplaceAllString(string(data), "")
	if old == string(data) {
		t.Fatalf("no devices to remove in the cache")
	}
	if err := os.WriteFile(file, []byte(old), 0o600); err != nil {
		t.Fatalf("failed to write cache: %v", err)
	}
	if p, err = draRestart(t, dir, sys, cfg); err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	if got := devices(p, "a"); !slices.Equal(got, []string{"cpudevnuma000"}) {
		t.Errorf("claim a has devices %v after a restart from an old cache, expected cpudevnuma000", got)
	}
	allocateClaim(t, p, "a", draTestResult(0, "2"))
}

// TestSocketClaims verifies that a socket request gets CPUs of its socket, of
// one NUMA node when one has enough free CPUs, of the node with the fewest of
// them, and of several nodes only when it needs more than one has.
func TestSocketClaims(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	nodes := func(cpus cpuset.CPUSet) []idset.ID {
		var ids []idset.ID
		for _, id := range sys.NodeIDs() {
			if !cpus.Intersection(sys.Node(id).CPUSet()).IsEmpty() {
				ids = append(ids, id)
			}
		}
		return ids
	}

	// Node 0 has 28 CPUs, its sibling node 2 too. The CPU IDs of the two
	// nodes alternate, so picking from the whole socket would take both.
	if got := nodes(allocateClaim(t, p, "a", draTestSocketResult(0, "4"))); len(got) != 1 {
		t.Errorf("a claim of 4 CPUs got CPUs of nodes %v, expected one node", got)
	}
	// Now one node has 24 free CPUs: a claim which fits goes there.
	busy := nodes(p.allocations.claims["a"].ExclusiveCPUs())[0]
	if got := nodes(allocateClaim(t, p, "b", draTestSocketResult(0, "20"))); !slices.Equal(got, []idset.ID{busy}) {
		t.Errorf("a claim of 20 CPUs got CPUs of nodes %v, expected node %d with the fewest free CPUs", got, busy)
	}
	if got := nodes(allocateClaim(t, p, "c", draTestSocketResult(0, "26"))); len(got) != 1 || got[0] == busy {
		t.Errorf("a claim of 26 CPUs got CPUs of nodes %v, expected the other node", got)
	}

	// Socket 1 has 54 CPUs: a claim of 40 spans its nodes, and two requests
	// of a claim get disjoint CPUs.
	d := allocateClaim(t, p, "d", draTestSocketResult(1, "40"))
	if d.Size() != 40 || !d.IsSubsetOf(sys.Package(1).CPUSet()) || len(nodes(d)) != 2 {
		t.Errorf("a claim of 40 CPUs got CPUs %s, expected 40 CPUs of both nodes of socket 1", d)
	}
	allocateClaim(t, p, "e", draTestSocketResult(1, "3"), draTestSocketResult(1, "3"))
	e := p.allocations.claims["e"]
	if r := e.results; r[0].Size() != 3 || r[1].Size() != 3 || !r[0].Intersection(r[1]).IsEmpty() ||
		!e.ExclusiveCPUs().IsSubsetOf(sys.Package(1).CPUSet()) || !e.ExclusiveCPUs().Intersection(d).IsEmpty() {
		t.Errorf("two requests of 3 CPUs got CPUs %v, expected disjoint CPUs of socket 1 apart from %s", r, d)
	}
}

// draMoveTestPolicy returns a policy with 4 CPUs for claims on each NUMA node
// of socket 0, and the node of the socket where a socket claim of 2 CPUs
// lands first, then the other node.
func draMoveTestPolicy(t *testing.T, cfg *cfgapi.Config) (*policy, int, int) {
	sys := testServerSystem(t)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	reserved := cpus(1, 1)
	available := cpus(0, 4).Union(cpus(2, 4)).Union(reserved)
	cfg.AvailableResources = cfgapi.Constraints{cfgapi.CPU: cfgapi.Amount("cpuset:" + available.String())}
	cfg.ReservedResources = cfgapi.Constraints{cfgapi.CPU: cfgapi.Amount("cpuset:" + reserved.String())}
	p, _ := draTestPolicy(t, sys, cfg)

	first := int(sys.CPU(idset.ID(allocateClaim(t, p, "probe", draTestSocketResult(0, "2")).List()[0])).NodeID())
	if err := p.ReleaseClaim("probe", false); err != nil {
		t.Fatalf("failed to release claim probe: %v", err)
	}
	return p, first, 2 - first
}

// A socket claim on the CPUs a NUMA claim needs moves to the other node of
// the socket, and the containers holding it move with it. Releasing the NUMA
// claim leaves the socket claim where it is, undoing it moves the socket
// claim and its holders back.
func TestMoveSocketClaim(t *testing.T) {
	for _, undo := range []bool{false, true} {
		t.Run(fmt.Sprintf("undo=%v", undo), func(t *testing.T) {
			cfg := draTestConfig("", "")
			cfg.PinCPU = true
			p, busy, other := draMoveTestPolicy(t, cfg)
			nodeCPUs := func(node int) cpuset.CPUSet { return p.sys.Node(idset.ID(node)).CPUSet() }

			a := allocateClaim(t, p, "a", draTestSocketResult(0, "4"))
			if !a.IsSubsetOf(nodeCPUs(busy)) {
				t.Fatalf("claim a got CPUs %s, expected the CPUs of node %d", a, busy)
			}
			holder := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   "holder",
					returnValueForGetID:    "holder",
					returnValueForQOSClass: v1.PodQOSBestEffort,
				},
				devices: holds("a", 0),
			}
			grant, err := p.allocatePool(holder, "")
			if err != nil {
				t.Fatalf("failed to allocate: %v", err)
			}
			p.applyGrant(grant)
			p.allocations.addGrant(grant)

			b := allocateClaim(t, p, "b", draTestResult(busy, "4"))
			moved := p.allocations.claims["a"].ExclusiveCPUs()
			if !b.Equals(nodeCPUs(busy).Intersection(b)) || b.Size() != 4 {
				t.Errorf("claim b got CPUs %s, expected 4 CPUs of node %d", b, busy)
			}
			if moved.Size() != 4 || !moved.IsSubsetOf(nodeCPUs(other)) {
				t.Errorf("claim a holds CPUs %s, expected 4 CPUs of node %d", moved, other)
			}
			if pinned := cpuset.MustParse(holder.cpus); !pinned.Equals(moved) {
				t.Errorf("holder of claim a pinned to %s, expected %s", pinned, moved)
			}
			if got := p.ExportResourceData(holder)[policyapi.ExportClaimedCPUs]; got != moved.String() {
				t.Errorf("exported claimed CPUs %q, expected %q", got, moved)
			}

			if err := p.ReleaseClaim("b", undo); err != nil {
				t.Fatalf("failed to release claim b: %v", err)
			}
			expected := moved
			if undo {
				expected = a
			}
			if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(expected) {
				t.Errorf("claim a holds CPUs %s after releasing claim b, expected %s", got, expected)
			}
			if pinned := cpuset.MustParse(holder.cpus); !pinned.Equals(expected) {
				t.Errorf("holder of claim a pinned to %s after releasing claim b, expected %s", pinned, expected)
			}
			if free := freeCPUs(p); !free.Intersection(expected).IsEmpty() {
				t.Errorf("CPUs %s of claim a are free", free.Intersection(expected))
			}
		})
	}
}

// Undoing a NUMA claim leaves a socket claim which another claim moved since
// where it is.
func TestUndoMovedSocketClaim(t *testing.T) {
	p, busy, _ := draMoveTestPolicy(t, draTestConfig("", ""))

	before := allocateClaim(t, p, "a", draTestSocketResult(0, "2"))
	allocateClaim(t, p, "b", draTestResult(busy, "3"))
	movedByB := p.allocations.claims["a"].ExclusiveCPUs()
	allocateClaim(t, p, "d", draTestResult(busy, "1"))
	movedByD := p.allocations.claims["a"].ExclusiveCPUs()
	if movedByB.Equals(before) || movedByD.Equals(movedByB) {
		t.Fatalf("claim a holds CPUs %s, then %s, then %s, expected it to move twice", before, movedByB, movedByD)
	}

	if err := p.ReleaseClaim("b", true); err != nil {
		t.Fatalf("failed to release claim b: %v", err)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(movedByD) {
		t.Errorf("claim a holds CPUs %s after undoing claim b, expected %s", got, movedByD)
	}

	if err := p.ReleaseClaim("d", true); err != nil {
		t.Fatalf("failed to release claim d: %v", err)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(movedByB) {
		t.Errorf("claim a holds CPUs %s after undoing claim d, expected %s", got, movedByB)
	}
}

// Undoing a NUMA claim moves a socket claim back also after a reconfiguration
// which ran while the NUMA claim was being prepared.
func TestUndoMovedSocketClaimAfterReconfigure(t *testing.T) {
	cfg := draTestConfig("", "")
	p, busy, _ := draMoveTestPolicy(t, cfg)

	before := allocateClaim(t, p, "a", draTestSocketResult(0, "2"))
	allocateClaim(t, p, "b", draTestResult(busy, "3"))
	if moved := p.allocations.claims["a"].ExclusiveCPUs(); moved.Equals(before) {
		t.Fatalf("claim a holds CPUs %s, expected it to move", moved)
	}

	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure: %v", err)
	}
	if err := p.ReleaseClaim("b", true); err != nil {
		t.Fatalf("failed to release claim b: %v", err)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(before) {
		t.Errorf("claim a holds CPUs %s after undoing claim b, expected %s", got, before)
	}
}

// Undoing a NUMA claim whose moved socket claim was released before a
// reconfiguration moves nothing back.
func TestUndoReleasedSocketClaimAfterReconfigure(t *testing.T) {
	cfg := draTestConfig("", "")
	p, busy, _ := draMoveTestPolicy(t, cfg)

	allocateClaim(t, p, "a", draTestSocketResult(0, "2"))
	b := allocateClaim(t, p, "b", draTestResult(busy, "3"))
	if err := p.ReleaseClaim("a", false); err != nil {
		t.Fatalf("failed to release claim a: %v", err)
	}
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure: %v", err)
	}
	if err := p.ReleaseClaim("b", true); err != nil {
		t.Fatalf("failed to release claim b: %v", err)
	}
	if n := len(p.allocations.claims); n != 0 {
		t.Errorf("%d claims left after releasing all", n)
	}
	if free := freeCPUs(p); !b.IsSubsetOf(free) {
		t.Errorf("CPUs %s of claim b are not free", b.Difference(free))
	}
}

// Undoing a claim with a NUMA and a socket result moves back the socket
// claim it moved, also after another claim moved its own socket result.
func TestUndoMovedMixedClaim(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))

	allocateClaim(t, p, "x", draTestResult(busy, "1"))
	before := allocateClaim(t, p, "s", draTestSocketResult(0, "3"))
	allocateClaim(t, p, "a", draTestResult(busy, "1"), draTestSocketResult(0, "1"))
	if moved := p.allocations.claims["s"].ExclusiveCPUs(); moved.Equals(before) {
		t.Fatalf("claim s holds CPUs %s, expected claim a to move it", moved)
	}
	// Releasing x leaves claim c room to move the socket result of a to.
	if err := p.ReleaseClaim("x", false); err != nil {
		t.Fatalf("failed to release claim x: %v", err)
	}
	a := p.allocations.claims["a"].ExclusiveCPUs()
	allocateClaim(t, p, "c", draTestResult(other, "3"))
	if moved := p.allocations.claims["a"].ExclusiveCPUs(); moved.Equals(a) {
		t.Fatalf("claim a holds CPUs %s, expected claim c to move it", moved)
	}

	if err := p.ReleaseClaim("a", true); err != nil {
		t.Fatalf("failed to release claim a: %v", err)
	}
	if got := p.allocations.claims["s"].ExclusiveCPUs(); !got.Equals(before) {
		t.Errorf("claim s holds CPUs %s after undoing claim a, expected %s", got, before)
	}
}

// After a reconfiguration, undoing a claim moves back the claim it moved, and
// undoing that claim then moves back the socket claim it moved.
func TestUndoMovedMixedClaimAfterReconfigure(t *testing.T) {
	cfg := draTestConfig("", "")
	p, busy, other := draMoveTestPolicy(t, cfg)

	allocateClaim(t, p, "x", draTestResult(busy, "1"))
	before := allocateClaim(t, p, "s", draTestSocketResult(0, "3"))
	allocateClaim(t, p, "a", draTestResult(busy, "1"), draTestSocketResult(0, "1"))
	if err := p.ReleaseClaim("x", false); err != nil {
		t.Fatalf("failed to release claim x: %v", err)
	}
	a := p.allocations.claims["a"].ExclusiveCPUs()
	allocateClaim(t, p, "c", draTestResult(other, "3"))
	if moved := p.allocations.claims["a"].ExclusiveCPUs(); moved.Equals(a) {
		t.Fatalf("claim a holds CPUs %s, expected claim c to move it", moved)
	}

	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure: %v", err)
	}
	if err := p.ReleaseClaim("c", true); err != nil {
		t.Fatalf("failed to release claim c: %v", err)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
		t.Errorf("claim a holds CPUs %s after undoing claim c, expected %s", got, a)
	}
	if err := p.ReleaseClaim("a", true); err != nil {
		t.Fatalf("failed to release claim a: %v", err)
	}
	if got := p.allocations.claims["s"].ExclusiveCPUs(); !got.Equals(before) {
		t.Errorf("claim s holds CPUs %s after undoing claim a, expected %s", got, before)
	}
}

// Releasing claims drops them from the moves of the other claims, also from
// those of the claims as they were before and after a move.
func TestReleaseClaimPrunesMoves(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))

	allocateClaim(t, p, "x", draTestResult(busy, "1"))
	allocateClaim(t, p, "s", draTestSocketResult(0, "3"))
	allocateClaim(t, p, "a", draTestResult(busy, "1"), draTestSocketResult(0, "1"))
	if err := p.ReleaseClaim("x", false); err != nil {
		t.Fatalf("failed to release claim x: %v", err)
	}
	a := p.allocations.claims["a"].ExclusiveCPUs()
	allocateClaim(t, p, "c", draTestResult(other, "3"))
	if moved := p.allocations.claims["a"].ExclusiveCPUs(); moved.Equals(a) {
		t.Fatalf("claim a holds CPUs %s, expected claim c to move it", moved)
	}

	for _, uid := range []types.UID{"a", "s"} {
		if err := p.ReleaseClaim(uid, false); err != nil {
			t.Fatalf("failed to release claim %s: %v", uid, err)
		}
	}
	if moved := movedClaims(p); len(moved) != 0 {
		t.Errorf("released claims %v are still in the moves of claim c", moved)
	}
}

// movedClaims returns the UIDs in the moves of the claims, and in those of
// the claims as they were before and after a move.
func movedClaims(p *policy) []string {
	uids := map[string]bool{}
	seen := map[*claim]bool{}
	var walk func(c *claim)
	walk = func(c *claim) {
		if seen[c] {
			return
		}
		seen[c] = true
		for uid, m := range c.moves {
			uids[uid] = true
			walk(m.from)
			walk(m.to)
		}
	}
	for _, c := range p.allocations.claims {
		walk(c)
	}
	return slices.Sorted(maps.Keys(uids))
}

// A socket claim moves only as many CPUs as a NUMA claim needs and other
// claims stay, and a NUMA claim which needs more than the socket can free
// fails and leaves the socket claim as it was.
func TestMoveSocketClaimPartly(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
	nodeCPUs := func(node int) cpuset.CPUSet { return p.sys.Node(idset.ID(node)).CPUSet() }
	onNodes := func(uid string) (int, int) {
		cpus := p.allocations.claims[uid].ExclusiveCPUs()
		return cpus.Intersection(nodeCPUs(busy)).Size(), cpus.Intersection(nodeCPUs(other)).Size()
	}

	allocateClaim(t, p, "a", draTestSocketResult(0, "2"))
	c := allocateClaim(t, p, "c", draTestResult(other, "2"))

	allocateClaim(t, p, "b", draTestResult(busy, "3"))
	if onBusy, onOther := onNodes("a"); onBusy != 1 || onOther != 1 {
		t.Errorf("claim a holds %d CPUs of node %d and %d of node %d, expected 1 and 1", onBusy, busy, onOther, other)
	}

	// Claim a has no CPUs left to give on the busy node once this one is
	// refused, which leaves it as it was.
	before := p.allocations.claims["a"].ExclusiveCPUs()
	_, err := p.AllocateClaim(draTestClaim("e"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(busy, "1"), draTestResult(busy, "1"),
	})
	if err == nil || !strings.Contains(err.Error(), "claim e:") {
		t.Errorf("claim e got error %v, expected it to fail with the claim named", err)
	}
	if after := p.allocations.claims["a"].ExclusiveCPUs(); !after.Equals(before) {
		t.Errorf("claim a holds CPUs %s after a failed claim, expected %s", after, before)
	}

	allocateClaim(t, p, "d", draTestResult(busy, "1"))
	if onBusy, onOther := onNodes("a"); onBusy != 0 || onOther != 2 {
		t.Errorf("claim a holds %d CPUs of node %d and %d of node %d, expected 0 and 2", onBusy, busy, onOther, other)
	}
	if got := p.allocations.claims["c"].ExclusiveCPUs(); !got.Equals(c) {
		t.Errorf("claim c holds CPUs %s, expected %s", got, c)
	}

	// Both nodes are full now.
	if _, err := p.AllocateClaim(draTestClaim("f"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(other, "1"),
	}); err == nil {
		t.Errorf("claim f got CPUs of a full node")
	}
	if !freeCPUs(p).Intersection(nodeCPUs(busy).Union(nodeCPUs(other))).IsEmpty() {
		t.Errorf("free CPUs %s on full nodes", freeCPUs(p))
	}
}

// A claim with a result on a socket and one on a node of it gets the CPUs
// of the node for the node result and other CPUs of the socket for the
// socket result, in either order of the results.
func TestSocketAndNUMAResults(t *testing.T) {
	for _, socketFirst := range []bool{true, false} {
		p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
		nodeCPUs := func(node int) cpuset.CPUSet { return p.sys.Node(idset.ID(node)).CPUSet() }

		results := []resourceapi.DeviceRequestAllocationResult{draTestSocketResult(0, "4"), draTestResult(busy, "4")}
		expected := []cpuset.CPUSet{nodeCPUs(other), nodeCPUs(busy)}
		if !socketFirst {
			slices.Reverse(results)
			slices.Reverse(expected)
		}
		allocateClaim(t, p, "a", results...)
		for i, cpus := range p.allocations.claims["a"].results {
			if cpus.Size() != 4 || !cpus.IsSubsetOf(expected[i]) {
				t.Errorf("socket first %v: result %d on device %s got CPUs %s, expected 4 CPUs of %s",
					socketFirst, i, results[i].Device, cpus, expected[i])
			}
		}
	}
}

// A node device counts the CPUs a socket claim holds on it only as far as the
// claim can move to other CPUs of the socket.
func TestSocketClaimCapacity(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
	capacity := func(node int) int {
		device := fmt.Sprintf(draNUMADeviceFormat, node)
		cpus, _ := p.draDeviceCPUs(device)
		return p.draCapacity(device, cpus)
	}

	allocateClaim(t, p, "a", draTestSocketResult(0, "4"))
	if got := capacity(busy); got != 4 {
		t.Errorf("node %d has capacity %d, expected 4", busy, got)
	}
	allocateClaim(t, p, "c", draTestResult(other, "2"))
	if got := capacity(busy); got != 2 {
		t.Errorf("node %d has capacity %d with 2 CPUs free on node %d, expected 2", busy, got, other)
	}
	if got := capacity(other); got != 4 {
		t.Errorf("node %d has capacity %d, expected 4", other, got)
	}
}

// A node device does not count the CPUs a socket claim holds on it if the
// claim can move only to free CPUs of the socket which the node needs for the
// shared containers of the socket pool.
func TestSocketClaimCapacitySharedLoad(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
	capacity := func(node int) int {
		device := fmt.Sprintf(draNUMADeviceFormat, node)
		cpus, _ := p.draDeviceCPUs(device)
		return p.draCapacity(device, cpus)
	}

	// Each node has one free CPU, and the shared containers need one of them.
	a := allocateClaim(t, p, "a", draTestSocketResult(0, "3"))
	allocateClaim(t, p, "c", draTestResult(other, "3"))
	allocateShared(t, p, "shared", "900m", "socket #0")
	if got := capacity(busy); got != 1 {
		t.Errorf("node %d has capacity %d, expected 1", busy, got)
	}
	if _, err := p.AllocateClaim(draTestClaim("n"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(busy, "2"),
	}); err == nil {
		t.Errorf("claim n got 2 CPUs of node %d, which has capacity 1", busy)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
		t.Errorf("claim a holds CPUs %s after a failed claim, expected %s", got, a)
	}

	if err := p.ReleaseClaim("c", false); err != nil {
		t.Fatalf("failed to release claim c: %v", err)
	}
	if got := capacity(busy); got != 4 {
		t.Errorf("node %d has capacity %d with node %d free, expected 4", busy, got, other)
	}
	allocateClaim(t, p, "n", draTestResult(busy, "4"))
}

// A socket claim which moves for a NUMA claim takes an isolated CPU when the
// shared containers of the socket pool need the free CPUs of the NUMA node.
func TestMoveSocketClaimToIsolatedCPU(t *testing.T) {
	sys := testServerSystem(t)
	normal := func(node idset.ID, n int) cpuset.CPUSet {
		cpus := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(cpus.List()[:n]...)
	}
	isolated := cpuset.New(sys.Node(2).CPUSet().Intersection(sys.IsolatedCPUs()).List()[0])
	// Node 0 has 2 normal CPUs, node 2 one normal and one isolated CPU.
	reserved := normal(1, 1)
	available := normal(0, 2).Union(normal(2, 1), isolated, reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))

	// The socket claim lands on node 0 while node 2 is full.
	allocateClaim(t, p, "full", draTestResult(2, "2"))
	if a := allocateClaim(t, p, "a", draTestSocketResult(0, "1")); !a.IsSubsetOf(normal(0, 2)) {
		t.Fatalf("claim a got CPUs %s, expected a CPU of node 0, %s", a, normal(0, 2))
	}
	if err := p.ReleaseClaim("full", false); err != nil {
		t.Fatalf("failed to release claim full: %v", err)
	}
	allocateShared(t, p, "shared", "900m", "socket #0")

	if n := allocateClaim(t, p, "n", draTestResult(0, "2")); !n.Equals(normal(0, 2)) {
		t.Errorf("claim n got CPUs %s, expected %s", n, normal(0, 2))
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(isolated) {
		t.Errorf("claim a holds CPUs %s, expected isolated CPU %s", got, isolated)
	}
}

// A socket claim which fits in a node gets CPUs of one node, also when the
// shared containers of the socket pool need the CPUs of the other node.
func TestSocketClaimSharedLoad(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
	for i := range 4 {
		c := draTestContainer(fmt.Sprintf("shared%d", i), v1.PodQOSBurstable, "900m")
		if err := p.allocateResources(c, "socket #0"); err != nil {
			t.Fatalf("failed to allocate: %v", err)
		}
	}

	a := allocateClaim(t, p, "a", draTestSocketResult(0, "4"))
	nodes := 0
	for _, node := range []int{busy, other} {
		if !a.Intersection(p.sys.Node(idset.ID(node)).CPUSet()).IsEmpty() {
			nodes++
		}
	}
	if a.Size() != 4 || nodes != 1 {
		t.Errorf("claim a got CPUs %s, expected 4 CPUs of one node", a)
	}
}

// A socket result which fits in a node gets CPUs of one node when an earlier
// result of its claim took CPUs of the other node and the shared containers
// of the socket pool need CPUs too.
func TestSocketResultSharedLoadTaken(t *testing.T) {
	p, busy, other := draMoveTestPolicy(t, draTestConfig("", ""))
	for i := range 2 {
		c := draTestContainer(fmt.Sprintf("shared%d", i), v1.PodQOSBurstable, "900m")
		if err := p.allocateResources(c, "socket #0"); err != nil {
			t.Fatalf("failed to allocate: %v", err)
		}
	}

	allocateClaim(t, p, "a", draTestResult(busy, "2"), draTestSocketResult(0, "4"))
	results := p.allocations.claims["a"].results
	if node := p.sys.Node(idset.ID(other)).CPUSet(); results[1].Size() != 4 || !results[1].IsSubsetOf(node) {
		t.Errorf("socket result got CPUs %s, expected 4 CPUs of node %d, %s", results[1], other, node)
	}
}

// A socket claim which fits in an L3 cache gets its CPUs, also when the
// shared containers of the socket pool leave fewer CPUs than another node of
// the socket has in two L3 caches.
func TestSocketClaimSharedLoadDeepestPool(t *testing.T) {
	sys := &treeSystem{System: testServerSystem(t)}
	l3 := func(id idset.ID, n int) cpuset.CPUSet {
		normal := sys.Package(0).L3CacheCPUSet(id).Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Node 0 has 6 free CPUs in each of its L3 caches, node 2 has 8 in L3
	// cache 4.
	reserved := sys.Node(1).CPUSet().Difference(sys.IsolatedCPUs()).List()[:1]
	available := l3(0, 6).Union(l3(1, 6), l3(4, 8), cpuset.New(reserved...))
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), fmt.Sprintf("cpuset:%d", reserved[0])))
	// The shared containers need 12 of the 20 CPUs of the socket.
	for i := range 13 {
		c := draTestContainer(fmt.Sprintf("shared%d", i), v1.PodQOSBurstable, "900m")
		if err := p.allocateResources(c, "socket #0"); err != nil {
			t.Fatalf("failed to allocate: %v", err)
		}
	}

	if cpus := allocateClaim(t, p, "a", draTestSocketResult(0, "8")); !cpus.Equals(l3(4, 8)) {
		t.Errorf("claim a got CPUs %s, expected the CPUs of L3 cache 4, %s", cpus, l3(4, 8))
	}
}

// A socket offers the CPUs of a memoryless NUMA node, which has no pool of
// its own, to claims too.
func TestSocketClaimMemorylessNode(t *testing.T) {
	sys := draTestMemorylessSystem(t, 3)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Nodes 1 and 3 of socket 1 have 4 CPUs for claims each.
	reserved := cpus(0, 1)
	available := cpus(1, 4).Union(cpus(3, 4), reserved)
	p, owner := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))

	summary := draDeviceSummary(owner.devices)
	if got := summary["cpudevsocket001"].cpus; got != 8 {
		t.Errorf("socket 1 has capacity %d, expected 8", got)
	}
	if got := summary["cpudevnuma003"].cpus; got != 4 {
		t.Errorf("node 3 has capacity %d, expected 4", got)
	}
	if a := allocateClaim(t, p, "a", draTestSocketResult(1, "8")); !a.Equals(cpus(1, 4).Union(cpus(3, 4))) {
		t.Errorf("claim a got CPUs %s, expected %s", a, cpus(1, 4).Union(cpus(3, 4)))
	}
}

// A socket claim gets the CPUs of a memoryless NUMA node which has enough
// free CPUs, if no pool of the socket has enough.
func TestSocketClaimFitsMemorylessNode(t *testing.T) {
	sys := draTestMemorylessSystem(t, 3)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Node 1 of socket 1 has 2 CPUs for claims, node 3 has 4.
	reserved := cpus(0, 1)
	available := cpus(1, 2).Union(cpus(3, 4), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))

	if a := allocateClaim(t, p, "a", draTestSocketResult(1, "4")); !a.Equals(cpus(3, 4)) {
		t.Errorf("claim a got CPUs %s, expected the CPUs of node 3, %s", a, cpus(3, 4))
	}
}

// A socket claim gets the CPUs of a memoryless NUMA node which has enough free
// CPUs, also when the shared containers of the socket pool leave the claim no
// more CPUs of the socket than the node has.
func TestSocketClaimSharedLoadMemorylessNodes(t *testing.T) {
	sys := draTestMemorylessSystem(t, 1, 3)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Socket 1 has no pools of its nodes. Node 1 has 1 CPU for claims, node
	// 3 has 2.
	reserved := cpus(0, 1)
	available := cpus(1, 1).Union(cpus(3, 2), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))
	// The shared container leaves 2 of the 3 CPUs of the socket to claims.
	allocateShared(t, p, "shared", "900m", "socket #1")

	if a := allocateClaim(t, p, "a", draTestSocketResult(1, "2")); !a.Equals(cpus(3, 2)) {
		t.Errorf("claim a got CPUs %s, expected the CPUs of node 3, %s", a, cpus(3, 2))
	}
}

// A socket claim gets the CPUs of a memoryless NUMA node which has enough
// free CPUs, also if another die has fewer free CPUs which are enough, but no
// node of that die has enough.
func TestSocketClaimFitsMemorylessNodeOfDie(t *testing.T) {
	// Socket 1 has two dies of two memoryless nodes each, nodes 1 and 2 on
	// one die and nodes 3 and 4 on the other.
	sys := harness.NewMachine(t, harness.Topology{
		{Mem: "2G", Cores: 2},
		{Mem: "0G", Cores: 4, Threads: 1, Nodes: 2, Dies: 2},
	}, harness.Host{})
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		return cpuset.New(sys.Node(node).CPUSet().List()[:n]...)
	}
	// Nodes 1, 2 and 4 have 3 CPUs for claims each, node 3 has 4.
	reserved := cpus(0, 1)
	available := sys.Node(0).CPUSet().Union(cpus(1, 3), cpus(2, 3), cpus(3, 4), cpus(4, 3))
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))

	if a := allocateClaim(t, p, "a", draTestSocketResult(1, "4")); !a.Equals(cpus(3, 4)) {
		t.Errorf("claim a got CPUs %s, expected the CPUs of node 3, %s", a, cpus(3, 4))
	}
}

// A machine claim gets the CPUs of a memoryless NUMA node which has enough
// free CPUs, rather than CPUs of two nodes of a socket with enough.
func TestMachineClaimFitsMemorylessNode(t *testing.T) {
	sys := draTestMemorylessSystem(t, 3)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Nodes 0 and 2 of socket 0 have 2 CPUs for claims each. Node 1 of
	// socket 1 has 2, node 3 has 4.
	reserved := cpus(1, 1)
	available := cpus(0, 2).Union(cpus(2, 2), cpus(1, 3), cpus(3, 4))
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))

	if a := allocateClaim(t, p, "a", draTestDeviceResult(draMachineDevice, "4")); !a.Equals(cpus(3, 4)) {
		t.Errorf("claim a got CPUs %s, expected the CPUs of node 3, %s", a, cpus(3, 4))
	}
}

// A claim moving on a restart moves a socket claim restored before it, if
// the socket claim holds the CPUs it needs.
func TestRestoreClaimsMoveSocketClaim(t *testing.T) {
	sys := testServerSystem(t)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Node 0 has 3 CPUs for claims, node 2 has 2.
	reserved := cpus(1, 1)
	available := cpus(0, 3).Union(cpus(2, 2), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))
	saved := func(device string) *claim {
		return &claim{results: []cpuset.CPUSet{cpus(2, 2)}, devices: []string{device}}
	}
	why := fmt.Errorf("lost")

	// The socket claim takes node 2, which has the fewest free CPUs.
	if err := p.moveClaim("s", saved(fmt.Sprintf(draSocketDeviceFormat, 0)), why); err != nil {
		t.Fatalf("failed to move claim s: %v", err)
	}
	if got := p.allocations.claims["s"].ExclusiveCPUs(); !got.Equals(cpus(2, 2)) {
		t.Fatalf("claim s got CPUs %s, expected %s", got, cpus(2, 2))
	}
	if err := p.moveClaim("n", saved(fmt.Sprintf(draNUMADeviceFormat, 2)), why); err != nil {
		t.Fatalf("failed to move claim n: %v", err)
	}
	if got := p.allocations.claims["n"].ExclusiveCPUs(); !got.Equals(cpus(2, 2)) {
		t.Errorf("claim n got CPUs %s, expected %s", got, cpus(2, 2))
	}
	if got := p.allocations.claims["s"].ExclusiveCPUs(); got.Size() != 2 || !got.IsSubsetOf(cpus(0, 3)) {
		t.Errorf("claim s holds CPUs %s, expected 2 CPUs of %s", got, cpus(0, 3))
	}
}

// A machine claim on the CPUs a socket claim needs moves only as many CPUs
// as the socket claim needs to the other socket.
func TestMoveMachineClaim(t *testing.T) {
	sys := testServerSystem(t)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Socket 0 has 8 CPUs for claims, socket 1 has 4.
	reserved := cpus(3, 1)
	available := cpus(0, 4).Union(cpus(2, 4), cpus(1, 4), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))
	socket := func(id idset.ID) cpuset.CPUSet { return sys.Package(id).CPUSet() }

	// Only socket 0 has 6 CPUs.
	m := allocateClaim(t, p, "m", draTestDeviceResult(draMachineDevice, "6"))
	if !m.IsSubsetOf(socket(0)) {
		t.Fatalf("claim m got CPUs %s, expected CPUs of socket 0", m)
	}

	s := allocateClaim(t, p, "s", draTestSocketResult(0, "4"))
	m = p.allocations.claims["m"].ExclusiveCPUs()
	if s.Size() != 4 || !s.IsSubsetOf(socket(0)) {
		t.Errorf("claim s got CPUs %s, expected 4 CPUs of socket 0", s)
	}
	if m.Size() != 6 || m.Intersection(socket(1)).Size() != 2 || !m.Intersection(s).IsEmpty() {
		t.Errorf("claim m holds CPUs %s, expected 4 CPUs of socket 0 and 2 of socket 1, none of claim s", m)
	}
}

// A socket claim which moves for a NUMA claim first moves a machine claim out
// of its socket, if the machine claim holds the CPUs it moves to. If that
// fails, every claim keeps its CPUs.
func TestMoveClaimsInChain(t *testing.T) {
	sys := testServerSystem(t)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Nodes 0 and 2 of socket 0 have 4 CPUs for claims each, node 1 of socket
	// 1 has 5.
	reserved := cpus(3, 1)
	available := cpus(0, 4).Union(cpus(2, 4), cpus(1, 5), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))
	nodeOf := func(cpus cpuset.CPUSet) idset.ID { return sys.CPU(idset.ID(cpus.List()[0])).NodeID() }

	// The socket claim fills a node and the machine claim the other node of
	// the socket, which has fewer free CPUs than node 1.
	s := allocateClaim(t, p, "s", draTestSocketResult(0, "4"))
	busy := nodeOf(s)
	if !s.Equals(cpus(busy, 4)) {
		t.Fatalf("claim s got CPUs %s, expected the CPUs of node %d, %s", s, busy, cpus(busy, 4))
	}
	other := 2 - busy
	if m := allocateClaim(t, p, "m", draTestDeviceResult(draMachineDevice, "4")); !m.Equals(cpus(other, 4)) {
		t.Fatalf("claim m got CPUs %s, expected the CPUs of node %d, %s", m, other, cpus(other, 4))
	}
	capacity := func() int {
		device := fmt.Sprintf(draNUMADeviceFormat, busy)
		cpus, _ := p.draDeviceCPUs(device)
		return p.draCapacity(device, cpus)
	}
	if got := capacity(); got != 4 {
		t.Errorf("node %d has capacity %d, expected 4", busy, got)
	}

	// Socket 1 has room for only 2 CPUs of the machine claim.
	allocateClaim(t, p, "o", draTestResult(1, "3"))
	if got := capacity(); got != 2 {
		t.Errorf("node %d has capacity %d with room for 2 CPUs in socket 1, expected 2", busy, got)
	}
	if _, err := p.AllocateClaim(draTestClaim("n"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(int(busy), "4"),
	}); err == nil {
		t.Errorf("claim n got CPUs of node %d with too few CPUs to move to", busy)
	}
	for uid, expected := range map[string]cpuset.CPUSet{"s": cpus(busy, 4), "m": cpus(other, 4)} {
		if got := p.allocations.claims[uid].ExclusiveCPUs(); !got.Equals(expected) {
			t.Errorf("claim %s holds CPUs %s after a failed claim, expected %s", uid, got, expected)
		}
	}

	if err := p.ReleaseClaim("o", false); err != nil {
		t.Fatalf("failed to release claim o: %v", err)
	}
	if n := allocateClaim(t, p, "n", draTestResult(int(busy), "4")); !n.Equals(cpus(busy, 4)) {
		t.Errorf("claim n got CPUs %s, expected the CPUs of node %d, %s", n, busy, cpus(busy, 4))
	}
	for uid, expected := range map[string]cpuset.CPUSet{"s": cpus(other, 4), "m": cpus(1, 5)} {
		if got := p.allocations.claims[uid].ExclusiveCPUs(); got.Size() != 4 || !got.IsSubsetOf(expected) {
			t.Errorf("claim %s holds CPUs %s, expected 4 CPUs of %s", uid, got, expected)
		}
	}

	// Undoing the NUMA claim moves both claims back.
	if err := p.ReleaseClaim("n", true); err != nil {
		t.Fatalf("failed to release claim n: %v", err)
	}
	for uid, expected := range map[string]cpuset.CPUSet{"s": cpus(busy, 4), "m": cpus(other, 4)} {
		if got := p.allocations.claims[uid].ExclusiveCPUs(); !got.Equals(expected) {
			t.Errorf("claim %s holds CPUs %s after undoing claim n, expected %s", uid, got, expected)
		}
	}
}

// Two claims with socket and machine results can each move onto CPUs the
// other had. Undoing the claim that moved them moves both back together.
func TestUndoMovedClaimsCycle(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	allocateClaim(t, p, "n", draTestResult(0, "2"), draTestResult(1, "2"))
	allocateClaim(t, p, "a", draTestSocketResult(0, "2"), draTestDeviceResult(draMachineDevice, "2"))
	allocateClaim(t, p, "b", draTestSocketResult(1, "2"), draTestDeviceResult(draMachineDevice, "2"))
	n, a, b := p.allocations.claims["n"], p.allocations.claims["a"], p.allocations.claims["b"]

	// The socket result of each claim had the CPUs of n on its socket, and
	// its machine result had the CPUs the socket result of the other claim
	// holds now.
	aFrom := &claim{results: []cpuset.CPUSet{n.results[0], b.results[0]}, devices: a.devices}
	bFrom := &claim{results: []cpuset.CPUSet{n.results[1], a.results[0]}, devices: b.devices}
	n.moves = map[string]claimMove{"a": {from: aFrom, to: a}, "b": {from: bFrom, to: b}}

	if err := p.ReleaseClaim("n", true); err != nil {
		t.Fatalf("failed to release claim n: %v", err)
	}
	for uid, expected := range map[string]cpuset.CPUSet{"a": aFrom.cpus(), "b": bFrom.cpus()} {
		if got := p.allocations.claims[uid].ExclusiveCPUs(); !got.Equals(expected) {
			t.Errorf("claim %s holds CPUs %s after undoing claim n, expected %s", uid, got, expected)
		}
	}
}

// A moved claim which can move back only after another one frees a CPU for
// the shared containers moves back together with it.
func TestUndoMovedClaimsSharedLoad(t *testing.T) {
	sys := testServerSystem(t)
	// Node 0 has isolated CPU 4 and normal CPUs 0 and 8, node 1 has CPU 9.
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:0-1,4,8-9", "cpuset:1"))
	allocateShared(t, p, "shared", "900m", p.poolForCPUs(cpuset.New(0, 8)).Name())
	reserve := func(uid string, cpus cpuset.CPUSet, device string) *claim {
		c := &claim{results: []cpuset.CPUSet{cpus}, devices: []string{device}}
		if err := p.reserveClaim(c); err != nil {
			t.Fatalf("failed to reserve CPUs %s for claim %s: %v", cpus, uid, err)
		}
		p.allocations.claims[uid] = c
		return c
	}
	m := reserve("m", cpuset.New(9), draMachineDevice)
	s := reserve("s", cpuset.New(8), fmt.Sprintf(draSocketDeviceFormat, 0))
	n := reserve("n", cpuset.New(4), fmt.Sprintf(draNUMADeviceFormat, 0))

	// m had CPU 0, which the shared containers need while s holds CPU 8. s
	// had the isolated CPU 4.
	mFrom := &claim{results: []cpuset.CPUSet{cpuset.New(0)}, devices: m.devices}
	sFrom := &claim{results: []cpuset.CPUSet{cpuset.New(4)}, devices: s.devices}
	n.moves = map[string]claimMove{"m": {from: mFrom, to: m}, "s": {from: sFrom, to: s}}

	if err := p.ReleaseClaim("n", true); err != nil {
		t.Fatalf("failed to release claim n: %v", err)
	}
	for uid, expected := range map[string]cpuset.CPUSet{"m": mFrom.cpus(), "s": sFrom.cpus()} {
		if got := p.allocations.claims[uid].ExclusiveCPUs(); !got.Equals(expected) {
			t.Errorf("claim %s holds CPUs %s after undoing claim n, expected %s", uid, got, expected)
		}
	}
}

// A socket claim which moves for a NUMA claim moves a machine claim out of its
// socket also when free CPUs of the socket are left, if the shared containers
// of the socket pool need them.
func TestMoveClaimsInChainSharedLoad(t *testing.T) {
	sys := testServerSystem(t)
	cpus := func(node idset.ID, n int) cpuset.CPUSet {
		normal := sys.Node(node).CPUSet().Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Nodes 0 and 2 of socket 0 have 2 CPUs for claims each, node 1 of socket
	// 1 has 4.
	reserved := cpus(3, 1)
	available := cpus(0, 2).Union(cpus(2, 2), cpus(1, 4), reserved)
	p, _ := draTestPolicy(t, sys, draTestConfig("cpuset:"+available.String(), "cpuset:"+reserved.String()))
	nodeOf := func(cpus cpuset.CPUSet) idset.ID { return sys.CPU(idset.ID(cpus.List()[0])).NodeID() }

	// Each node of socket 0 has one free CPU, the shared containers need one
	// of them.
	s := allocateClaim(t, p, "s", draTestSocketResult(0, "1"))
	busy := nodeOf(s)
	other := 2 - busy
	allocateClaim(t, p, "full", draTestResult(int(busy), "1"))
	if m := allocateClaim(t, p, "m", draTestDeviceResult(draMachineDevice, "1")); nodeOf(m) != other {
		t.Fatalf("claim m got CPUs %s, expected a CPU of node %d", m, other)
	}
	if err := p.ReleaseClaim("full", false); err != nil {
		t.Fatalf("failed to release claim full: %v", err)
	}
	allocateShared(t, p, "shared", "900m", "socket #0")

	device := fmt.Sprintf(draNUMADeviceFormat, busy)
	deviceCPUs, _ := p.draDeviceCPUs(device)
	if got := p.draCapacity(device, deviceCPUs); got != 2 {
		t.Errorf("node %d has capacity %d, expected 2", busy, got)
	}
	if n := allocateClaim(t, p, "n", draTestResult(int(busy), "2")); !n.Equals(cpus(busy, 2)) {
		t.Errorf("claim n got CPUs %s, expected the CPUs of node %d, %s", n, busy, cpus(busy, 2))
	}
	if got := p.allocations.claims["s"].ExclusiveCPUs(); nodeOf(got) != other {
		t.Errorf("claim s holds CPUs %s, expected a CPU of node %d", got, other)
	}
	if got := p.allocations.claims["m"].ExclusiveCPUs(); !got.IsSubsetOf(cpus(1, 4)) {
		t.Errorf("claim m holds CPUs %s, expected a CPU of node 1, %s", got, cpus(1, 4))
	}
}

// treeSystem is a test system with two L3 caches per NUMA node, each shared
// by half of the cores of the node.
type treeSystem struct {
	system.System
}

func (s *treeSystem) Package(id idset.ID) system.CPUPackage {
	return &treePackage{CPUPackage: s.System.Package(id), sys: s.System}
}

type treePackage struct {
	system.CPUPackage
	sys system.System
}

// nodes returns the NUMA nodes of the package which have CPUs.
func (p *treePackage) nodes() []idset.ID {
	return slices.DeleteFunc(p.NodeIDs(), func(id idset.ID) bool {
		return p.sys.Node(id).CPUSet().IsEmpty()
	})
}

// L3CacheIDs returns 2n and 2n+1 for each NUMA node n of the package.
func (p *treePackage) L3CacheIDs() []idset.ID {
	var ids []idset.ID
	for _, node := range p.nodes() {
		ids = append(ids, 2*node, 2*node+1)
	}
	return ids
}

// L3CacheCPUSet returns the CPUs of the first 14 cores of NUMA node id/2 for
// an even id, of the other 14 cores for an odd one. The server system has 56
// cores, and CPUs n and n+56 are the threads of one core.
func (p *treePackage) L3CacheCPUSet(id idset.ID) cpuset.CPUSet {
	var cpus []int
	for _, cpu := range p.sys.Node(id / 2).CPUSet().List() {
		if (cpu%56 < 28) == (id%2 == 0) {
			cpus = append(cpus, cpu)
		}
	}
	return cpuset.New(cpus...)
}

// A socket claim gets the CPUs of one L3 cache which has enough free CPUs,
// even if another node of the socket has fewer free CPUs in all.
func TestSocketClaimDeepestPool(t *testing.T) {
	sys := &treeSystem{System: testServerSystem(t)}
	l3 := func(id idset.ID, n int) cpuset.CPUSet {
		normal := sys.Package(0).L3CacheCPUSet(id).Difference(sys.IsolatedCPUs())
		return cpuset.New(normal.List()[:n]...)
	}
	// Node 0 has 3 free CPUs in each of its L3 caches, node 2 has 8 in L3
	// cache 4.
	reserved := sys.Node(1).CPUSet().Difference(sys.IsolatedCPUs()).List()[:1]
	available := l3(0, 3).Union(l3(1, 3)).Union(l3(4, 8)).Union(cpuset.New(reserved...))
	cfg := draTestConfig("cpuset:"+available.String(), fmt.Sprintf("cpuset:%d", reserved[0]))
	p, _ := draTestPolicy(t, sys, cfg)

	if cpus := allocateClaim(t, p, "a", draTestSocketResult(0, "4")); !cpus.IsSubsetOf(l3(4, 8)) {
		t.Errorf("claim a got CPUs %s, expected 4 CPUs of L3 cache 4, %s", cpus, l3(4, 8))
	}
}

// The capacity of a device leaves out the CPUs which the shared containers of
// each pool inside it need, also of pools with child pools.
func TestDRADevicesSharedPools(t *testing.T) {
	sys := &treeSystem{System: testServerSystem(t)}
	p, owner := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	capacities := func() map[string]int64 {
		got := map[string]int64{}
		for name, d := range draDeviceSummary(owner.devices) {
			got[name] = d.cpus
		}
		return got
	}

	expected := capacities()
	for _, pool := range []string{"NUMA node #0", "NUMA node #2"} {
		c := draTestContainer("shared-"+pool, v1.PodQOSBurstable, "500m")
		if err := p.allocateResources(c, pool); err != nil {
			t.Fatalf("failed to allocate: %v", err)
		}
	}
	expected["cpudevnuma000"]--
	expected["cpudevnuma002"]--
	expected["cpudevsocket000"] -= 2
	expected["cpudevmachine"] -= 2
	if got := capacities(); !reflect.DeepEqual(got, expected) {
		t.Errorf("published capacities %v, expected %v", got, expected)
	}
}

// TestDRADeviceCPUs verifies the CPUs of devices by name.
func TestDRADeviceCPUs(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", "cpuset:0"))

	for _, tc := range []struct {
		device string
		cpus   cpuset.CPUSet
		ok     bool
	}{
		{device: "cpudevnuma000", cpus: sys.Node(0).CPUSet().Difference(cpuset.New(0)), ok: true},
		{device: "cpudevnuma003", cpus: sys.Node(3).CPUSet(), ok: true},
		{device: "cpudevsocket000", cpus: sys.Package(0).CPUSet().Difference(cpuset.New(0)), ok: true},
		{device: "cpudevsocket001", cpus: sys.Package(1).CPUSet(), ok: true},
		{device: "cpudevmachine", cpus: sys.CPUSet().Difference(cpuset.New(0)), ok: true},
		{device: "cpudevsocket0"},
		{device: "cpudevsocket1000"},
		{device: "cpudevsocket002"},
		{device: "cpudevnuma0"},
		{device: "cpudevnuma009"},
		{device: "cpudev000"},
	} {
		cpus, ok := p.draDeviceCPUs(tc.device)
		if ok != tc.ok || ok && !cpus.Equals(tc.cpus) {
			t.Errorf("device %s has CPUs %s, %v, expected %s, %v", tc.device, cpus, ok, tc.cpus, tc.ok)
		}
	}
}

// draTestMemoryPolicy is a claim config with a memory policy of the given
// mode and nodes, for the given requests.
func draTestMemoryPolicy(source resourceapi.AllocationConfigSource, mode, nodes string, requests ...string) resourceapi.DeviceAllocationConfiguration {
	return draTestClaimConfig(source, fmt.Sprintf(
		`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","memoryPolicy":{"mode":%q,"nodes":%q}}`,
		mode, nodes), requests...)
}

// draTestClaimConfig is a claim config with the given parameters.
func draTestClaimConfig(source resourceapi.AllocationConfigSource, params string, requests ...string) resourceapi.DeviceAllocationConfiguration {
	return resourceapi.DeviceAllocationConfiguration{
		Source:   source,
		Requests: requests,
		DeviceConfiguration: resourceapi.DeviceConfiguration{
			Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver:     draDriverName,
				Parameters: runtime.RawExtension{Raw: []byte(params)},
			},
		},
	}
}

// draTestClaimWithConfigs is a claim with the given configs.
func draTestClaimWithConfigs(uid string, configs ...resourceapi.DeviceAllocationConfiguration) *resourceapi.ResourceClaim {
	claim := draTestClaim(uid)
	claim.Status.Allocation = &resourceapi.AllocationResult{
		Devices: resourceapi.DeviceAllocationResult{Config: configs},
	}
	return claim
}

// draTestRequest is draTestResult for the named request.
func draTestRequest(request string, node int, cpus string) resourceapi.DeviceRequestAllocationResult {
	r := draTestResult(node, cpus)
	r.Request = request
	return r
}

// Test that each claim result gets the memory policy of the configs for its
// request, and that a later config overrides an earlier one.
func TestClaimMemoryPolicies(t *testing.T) {
	const (
		class = resourceapi.AllocationConfigSourceClass
		own   = resourceapi.AllocationConfigSourceClaim
	)
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	interleave := &cfgapi.MemoryPolicy{Mode: "MPOL_INTERLEAVE", Nodes: "cpu-nodes"}
	bind := &cfgapi.MemoryPolicy{Mode: "MPOL_BIND", Nodes: "0"}
	results := []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "1"),
		draTestRequest("b/small", 1, "1"),
	}

	for _, tc := range []struct {
		name    string
		configs []resourceapi.DeviceAllocationConfiguration
		expect  []*cfgapi.MemoryPolicy
	}{
		{"no configs", nil, nil},
		{
			"no memory policy",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig"}`),
			},
			nil,
		},
		{
			"all requests",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			[]*cfgapi.MemoryPolicy{interleave, interleave},
		},
		{
			"claim replaces class",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestMemoryPolicy(class, "interleave", "cpu-nodes"),
				draTestMemoryPolicy(own, "bind", "0"),
			},
			[]*cfgapi.MemoryPolicy{bind, bind},
		},
		{
			"one request",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "bind", "0", "a")},
			[]*cfgapi.MemoryPolicy{bind, nil},
		},
		{
			"main request of a subrequest",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestMemoryPolicy(class, "interleave", "cpu-nodes"),
				draTestMemoryPolicy(own, "bind", "0", "b"),
			},
			[]*cfgapi.MemoryPolicy{interleave, bind},
		},
		{
			"subrequest",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "bind", "0", "b/small")},
			[]*cfgapi.MemoryPolicy{nil, bind},
		},
		{
			"another subrequest",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "bind", "0", "b/large")},
			nil,
		},
		{
			"another subrequest with nodes not on the host",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "bind", "63", "b/large")},
			nil,
		},
		{
			"CPU class of another request",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","cpuClass":"powersave"}`, "c"),
			},
			nil,
		},
		{
			"options of another request",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
					`"irqAffinity":{"claim":["*eth0*"]},"cpuPriority":"low"}`, "c"),
			},
			nil,
		},
		{
			"relative nodes are indices",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
					`"memoryPolicy":{"mode":"bind","nodes":"63","flags":["relative-nodes"]}}`),
			},
			[]*cfgapi.MemoryPolicy{
				{Mode: "MPOL_BIND", Nodes: "63", Flags: []string{"MPOL_F_RELATIVE_NODES"}},
				{Mode: "MPOL_BIND", Nodes: "63", Flags: []string{"MPOL_F_RELATIVE_NODES"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.AllocateClaim(draTestClaimWithConfigs(tc.name, tc.configs...), results); err != nil {
				t.Fatalf("failed to allocate claim: %v", err)
			}
			if got := p.allocations.claims[tc.name].mpols; !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got memory policies %v, expected %v", got, tc.expect)
			}
		})
	}
}

// Test that decodeClaimConfig reads the CPU class, the IRQ affinity and the
// CPU priority.
func TestDecodeClaimConfig(t *testing.T) {
	cfg, err := decodeClaimConfig([]byte(
		`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","cpuClass":"powersave",` +
			`"irqAffinity":{"claim":["*eth0*"],"mask":["*"],"mode":"claim-first"},"cpuPriority":"low"}`))
	if err != nil {
		t.Fatalf("failed to decode claim config: %v", err)
	}
	if cfg.CPUClass != "powersave" {
		t.Errorf("got CPU class %q, expected %q", cfg.CPUClass, "powersave")
	}
	irqs := &cfgapi.ClaimIrqAffinity{Claim: []string{"*eth0*"}, Mask: []string{"*"}, Mode: "claim-first"}
	if !reflect.DeepEqual(cfg.IrqAffinity, irqs) {
		t.Errorf("got IRQ affinity %+v, expected %+v", cfg.IrqAffinity, irqs)
	}
	if cfg.CPUPriority != "low" {
		t.Errorf("got CPU priority %q, expected %q", cfg.CPUPriority, "low")
	}
}

// Test that a claim with a bad config is refused and allocates nothing.
func TestClaimConfigRefused(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	free := freeCPUs(p)

	for _, tc := range []struct {
		name   string
		config resourceapi.DeviceAllocationConfiguration
		errMsg string
	}{
		{
			"no kind",
			draTestClaimConfig(own, `{"memoryPolicy":{"mode":"interleave"}}`),
			`got apiVersion "" and kind ""`,
		},
		{
			"another kind",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"BalloonsClaimConfig"}`),
			`kind "BalloonsClaimConfig"`,
		},
		{
			"another version",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1","kind":"TopologyAwareClaimConfig"}`),
			`apiVersion "config.nri/v1"`,
		},
		{
			"unknown field",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","isolated":true}`),
			`unknown field "isolated"`,
		},
		{
			"IRQ devices",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
				`"irqAffinity":{"devices":["*nvme*"]}}`),
			`unknown field "devices"`,
		},
		{
			"CPU class",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","cpuClass":"powersave"}`),
			`CPU class "powersave": the node has no CPU classes`,
		},
		{
			"not JSON",
			draTestClaimConfig(own, `{`),
			"config 1:",
		},
		{
			"unknown mode",
			draTestMemoryPolicy(own, "spread", ""),
			`unknown "spread"`,
		},
		{
			"MPOL_ mode",
			draTestMemoryPolicy(own, "MPOL_BIND", "0"),
			`use "bind" in claims`,
		},
		{
			"bad nodes",
			draTestMemoryPolicy(own, "bind", "max-dist:far"),
			`invalid memory policy nodes "max-dist:far"`,
		},
		{
			"max-dist below 10",
			draTestMemoryPolicy(own, "interleave", "max-dist:9"),
			`invalid memory policy nodes "max-dist:9": distance is below 10`,
		},
		{
			"zero max-dist",
			draTestMemoryPolicy(own, "interleave", "max-dist:0"),
			`invalid memory policy nodes "max-dist:0": distance is below 10`,
		},
		{
			"negative max-dist",
			draTestMemoryPolicy(own, "interleave", "max-dist:-1"),
			`invalid memory policy nodes "max-dist:-1": distance is below 10`,
		},
		{
			"nodes not on the host",
			draTestMemoryPolicy(own, "bind", "63"),
			"has no memory node of this host",
		},
		{
			"nodes for local",
			draTestMemoryPolicy(own, "local", "0"),
			"takes no nodes",
		},
		{
			"static and relative nodes",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
				`"memoryPolicy":{"mode":"bind","nodes":"0","flags":["static-nodes","relative-nodes"]}}`),
			"static-nodes and relative-nodes exclude each other",
		},
		{
			"relative-nodes with named nodes",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
				`"memoryPolicy":{"mode":"bind","nodes":"cpu-nodes","flags":["relative-nodes"]}}`),
			`relative-nodes needs a list of node indices, got "cpu-nodes"`,
		},
		{
			"numa-balancing for interleave",
			draTestClaimConfig(own, `{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
				`"memoryPolicy":{"mode":"interleave","flags":["numa-balancing"]}}`),
			"numa-balancing needs mode bind or preferred-many",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := draTestClaimWithConfigs("c", draTestMemoryPolicy(own, "interleave", ""), tc.config)
			_, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")})
			if err == nil || !strings.Contains(err.Error(), "claim c: config 1:") || !strings.Contains(err.Error(), tc.errMsg) {
				t.Fatalf("got error %v, expected one for config 1 with %q", err, tc.errMsg)
			}
			if len(p.allocations.claims) != 0 || !freeCPUs(p).Equals(free) {
				t.Errorf("refused claim allocated CPUs")
			}
		})
	}
}

// draTestMemorylessSystem returns the "server" test system with the memory of
// the given NUMA nodes taken away.
func draTestMemorylessSystem(t *testing.T, nodes ...idset.ID) system.System {
	t.Helper()
	dir := t.TempDir()
	if err := testutils.UncompressTbz2(path.Join("testdata", "sysfs.tar.bz2"), dir); err != nil {
		t.Fatalf("failed to uncompress test sysfs data: %v", err)
	}
	root := path.Join(dir, "sysfs", "server", "sys")
	for _, node := range nodes {
		meminfo := path.Join(root, "devices", "system", "node", fmt.Sprintf("node%d", node), "meminfo")
		info := fmt.Sprintf("Node %d MemTotal: 0 kB\nNode %d MemFree: 0 kB\n", node, node)
		if err := os.WriteFile(meminfo, []byte(info), 0o644); err != nil {
			t.Fatalf("failed to write %s: %v", meminfo, err)
		}
	}
	sys, err := system.DiscoverSystemAt(root)
	if err != nil {
		t.Fatalf("failed to discover system: %v", err)
	}
	return sys
}

// Test that a memory policy bound to a node without memory is refused.
func TestClaimMemoryPolicyMemorylessNode(t *testing.T) {
	sys := draTestMemorylessSystem(t, 3)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	own := resourceapi.AllocationConfigSourceClaim
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")}

	claim := draTestClaimWithConfigs("a", draTestMemoryPolicy(own, "bind", "3"))
	if _, err := p.AllocateClaim(claim, results); err == nil || !strings.Contains(err.Error(), "has no memory node of this host") {
		t.Errorf("got error %v for a memoryless node, expected a refusal", err)
	}
	claim = draTestClaimWithConfigs("b", draTestMemoryPolicy(own, "bind", "2-3"))
	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Errorf("failed to allocate claim with a memory node: %v", err)
	}
}

// Test that preparing a claim again gives the same memory policies, and that
// the claim's configs cannot change after it is allocated.
func TestClaimMemoryPolicyAgain(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")}
	own := resourceapi.AllocationConfigSourceClaim

	claim := draTestClaimWithConfigs("a", draTestMemoryPolicy(own, "interleave", ""))
	for range 2 {
		if _, err := p.AllocateClaim(claim, results); err != nil {
			t.Fatalf("failed to allocate claim: %v", err)
		}
	}

	for _, changed := range []*resourceapi.ResourceClaim{
		draTestClaimWithConfigs("a", draTestMemoryPolicy(own, "bind", "")),
		draTestClaim("a"),
	} {
		_, err := p.AllocateClaim(changed, results)
		if err == nil || !strings.Contains(err.Error(), "but its configs give") {
			t.Errorf("got error %v for changed configs, expected a refusal", err)
		}
	}
}

// draTestClassPolicy returns a policy with the CPU classes that
// draTestAddClasses adds. The class handler runs dry, and its log goes to the
// returned builder.
func draTestClassPolicy(t *testing.T, defaultClass string) (*policy, *strings.Builder) {
	t.Helper()
	out := draTestClassLog(t)
	sys := testServerSystem(t)
	cfg := draTestConfig("", draTestReserved(sys))
	draTestAddClasses(cfg, defaultClass)
	p, _ := draTestPolicy(t, sys, cfg)
	out.Reset()
	return p, out
}

// draTestAddClasses adds five CPU classes to cfg. A claim may use shared,
// powersave and performance. It may not use hp and turbo. The shared pool gets
// shared.
func draTestAddClasses(cfg *cfgapi.Config, defaultClass string) {
	cfg.CPUClasses = []*cfgapi.CPUClass{
		{Name: "shared", MinFreq: 1000000},
		{Name: "powersave", MinFreq: 800000},
		{Name: "performance", MinFreq: 2000000},
		{Name: "hp", PctPriority: "high"},
		{Name: "turbo", TurboPriority: 1},
	}
	cfg.SharedPoolCpuClass = "shared"
	cfg.DefaultExclusiveCpuClass = defaultClass
}

// draTestClassLog makes the class handler run dry until the test ends. It
// returns the builder that gets the log.
func draTestClassLog(t *testing.T) *strings.Builder {
	t.Helper()
	out := &strings.Builder{}
	oldOut := logger.SetOutput(out)
	dry := cpuclass.SetDryRun(true)
	t.Cleanup(func() {
		cpuclass.SetDryRun(dry)
		logger.SetOutput(oldOut)
	})
	return out
}

// draTestDryRunMin matches the class handler's dry run line for a CPU's
// minimum frequency.
var draTestDryRunMin = regexp.MustCompile(`dry run: cpu(\d+) min (\d+) kHz`)

// draTestClassesSet returns the CPU classes the class handler set since the
// last call, by CPU, and clears the log. It finds a class by its minimum
// frequency.
func draTestClassesSet(out *strings.Builder) map[int]string {
	classes := map[int]string{}
	for _, m := range draTestDryRunMin.FindAllStringSubmatch(out.String(), -1) {
		cpu, _ := strconv.Atoi(m[1])
		kHz, _ := strconv.Atoi(m[2])
		for _, cc := range opt.CPUClasses {
			if int(cc.MinFreq) == kHz {
				classes[cpu] = cc.Name
			}
		}
	}
	out.Reset()
	return classes
}

// draTestClassOn returns the class on each CPU.
func draTestClassOn(class string, cpus ...cpuset.CPUSet) map[int]string {
	classes := map[int]string{}
	for _, set := range cpus {
		for _, cpu := range set.UnsortedList() {
			classes[cpu] = class
		}
	}
	return classes
}

// draTestCPUClass is a claim config with the CPU class, for the given
// requests.
func draTestCPUClass(source resourceapi.AllocationConfigSource, class string, requests ...string) resourceapi.DeviceAllocationConfiguration {
	return draTestClaimConfig(source, fmt.Sprintf(
		`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","cpuClass":%q}`, class), requests...)
}

// Test that each claim result gets the CPU class that the configs give its
// request.
func TestClaimCPUClasses(t *testing.T) {
	const (
		class = resourceapi.AllocationConfigSourceClass
		own   = resourceapi.AllocationConfigSourceClaim
	)
	p, _ := draTestClassPolicy(t, "")
	results := []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "1"),
		draTestRequest("b/small", 1, "1"),
	}

	for _, tc := range []struct {
		name    string
		configs []resourceapi.DeviceAllocationConfiguration
		expect  []string
	}{
		{"no configs", nil, nil},
		{
			"no CPU class",
			[]resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			nil,
		},
		{
			"all requests",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(class, "powersave")},
			[]string{"powersave", "powersave"},
		},
		{
			"one request",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "powersave", "a")},
			[]string{"powersave", ""},
		},
		{
			"main request of a subrequest",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "powersave", "b")},
			[]string{"", "powersave"},
		},
		{
			"another subrequest",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "powersave", "b/large")},
			nil,
		},
		{
			"same class in the class and the claim",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestCPUClass(class, "powersave"),
				draTestCPUClass(own, "powersave", "a"),
			},
			[]string{"powersave", "powersave"},
		},
		{
			"a class for each request",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestCPUClass(class, "powersave", "a"),
				draTestCPUClass(own, "performance", "b"),
			},
			[]string{"powersave", "performance"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.AllocateClaim(draTestClaimWithConfigs(tc.name, tc.configs...), results); err != nil {
				t.Fatalf("failed to allocate claim: %v", err)
			}
			if got := p.allocations.claims[tc.name].classes; !reflect.DeepEqual(got, tc.expect) {
				t.Errorf("got CPU classes %q, expected %q", got, tc.expect)
			}
			if err := p.ReleaseClaim(types.UID(tc.name), false); err != nil {
				t.Fatalf("failed to release claim: %v", err)
			}
		})
	}
}

// Test that the prepare sets each claim result's CPU class on its CPUs. The
// release then sets the shared pool class on them.
func TestClaimCPUClassOnCPUs(t *testing.T) {
	p, out := draTestClassPolicy(t, "")
	claim := draTestClaimWithConfigs("a", draTestCPUClass(resourceapi.AllocationConfigSourceClaim, "powersave", "b"))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "2"), draTestRequest("b", 1, "2"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	b := p.allocations.claims["a"].results[1]
	if got, expected := draTestClassesSet(out), draTestClassOn("powersave", b); !reflect.DeepEqual(got, expected) {
		t.Errorf("prepare set CPU classes %v, expected %v", got, expected)
	}

	if err := p.ReleaseClaim("a", false); err != nil {
		t.Fatalf("failed to release claim: %v", err)
	}
	// The CPUs of request a have the shared class already.
	if got, expected := draTestClassesSet(out), draTestClassOn("shared", b); !reflect.DeepEqual(got, expected) {
		t.Errorf("release set CPU classes %v, expected %v", got, expected)
	}
}

// Test that a claim result without a CPU class gets defaultExclusiveCPUClass
// if a claim may use it. Otherwise it gets no class, and the start logs this.
func TestClaimDefaultCPUClass(t *testing.T) {
	const logged = "DRA claims do not get defaultExclusiveCPUClass"
	for _, tc := range []struct {
		name         string
		defaultClass string
		expect       string
		logged       bool
	}{
		{"usable default", "powersave", "powersave", false},
		{"HP default", "hp", "", true},
		{"no default", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, out := draTestClassPolicy(t, tc.defaultClass)
			if err := p.Reconfigure(p.cfg); err != nil {
				t.Fatalf("failed to reconfigure policy: %v", err)
			}
			if got := strings.Contains(out.String(), logged); got != tc.logged {
				t.Errorf("start logged %q: %v, expected %v", logged, got, tc.logged)
			}
			out.Reset()

			claim := draTestClaimWithConfigs("a", draTestCPUClass(resourceapi.AllocationConfigSourceClaim, "performance", "b"))
			if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
				draTestRequest("a", 0, "2"), draTestRequest("b", 1, "2"),
			}); err != nil {
				t.Fatalf("failed to allocate claim: %v", err)
			}
			c := p.allocations.claims["a"]
			expected := draTestClassOn("performance", c.results[1])
			if tc.expect != "" {
				maps.Copy(expected, draTestClassOn(tc.expect, c.results[0]))
			}
			if got := draTestClassesSet(out); !reflect.DeepEqual(got, expected) {
				t.Errorf("prepare set CPU classes %v, expected %v", got, expected)
			}
			// The default class is not saved with the claim.
			if got, expected := c.classes, []string{"", "performance"}; !reflect.DeepEqual(got, expected) {
				t.Errorf("claim holds CPU classes %q, expected %q", got, expected)
			}
		})
	}
}

// Test that a claim with a CPU class which cannot be applied is refused,
// allocates nothing and sets no class.
func TestClaimCPUClassRefused(t *testing.T) {
	const (
		class = resourceapi.AllocationConfigSourceClass
		own   = resourceapi.AllocationConfigSourceClaim
	)
	p, out := draTestClassPolicy(t, "")
	free := freeCPUs(p)
	cpus := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")}

	for _, tc := range []struct {
		name    string
		configs []resourceapi.DeviceAllocationConfiguration
		results []resourceapi.DeviceRequestAllocationResult
		errMsg  string
	}{
		{
			"unknown class",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "fast")},
			cpus,
			`unknown CPU class "fast"`,
		},
		{
			"HP class",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "hp")},
			cpus,
			`a claim may not use CPU class "hp"`,
		},
		{
			"turbo class",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "turbo")},
			cpus,
			`a claim may not use CPU class "turbo"`,
		},
		{
			"memory result",
			[]resourceapi.DeviceAllocationConfiguration{draTestCPUClass(own, "powersave")},
			[]resourceapi.DeviceRequestAllocationResult{draTestResult(0, "1"), draTestMemResult("memdevnuma000", "1Gi")},
			`CPU class "powersave" for result 1 on memory device memdevnuma000`,
		},
		{
			"two classes for one result",
			[]resourceapi.DeviceAllocationConfiguration{
				draTestCPUClass(class, "powersave"),
				draTestCPUClass(own, "performance"),
			},
			cpus,
			`config 1: CPU class "performance" for result 0, but an earlier config gives "powersave"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.AllocateClaim(draTestClaimWithConfigs("a", tc.configs...), tc.results)
			if err == nil || !strings.Contains(err.Error(), tc.errMsg) {
				t.Fatalf("got error %v, expected one with %q", err, tc.errMsg)
			}
			if _, ok := p.allocations.claims["a"]; ok {
				t.Errorf("refused claim was allocated")
			}
			if got := freeCPUs(p); !got.Equals(free) {
				t.Errorf("free CPUs are %s after a refused claim, expected %s", got, free)
			}
			if got := draTestClassesSet(out); len(got) != 0 {
				t.Errorf("refused claim set CPU classes %v", got)
			}
		})
	}
}

// Test that a claim prepared again keeps its CPU class, and that a claim
// prepared again with another class is refused.
func TestClaimCPUClassAgain(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	p, _ := draTestClassPolicy(t, "")
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")}

	claim := draTestClaimWithConfigs("a", draTestCPUClass(own, "powersave"))
	for range 2 {
		if _, err := p.AllocateClaim(claim, results); err != nil {
			t.Fatalf("failed to allocate claim: %v", err)
		}
	}

	for _, changed := range []*resourceapi.ResourceClaim{
		draTestClaimWithConfigs("a", draTestCPUClass(own, "performance")),
		draTestClaim("a"),
	} {
		_, err := p.AllocateClaim(changed, results)
		if err == nil || !strings.Contains(err.Error(), `holds CPU classes ["powersave"], but its configs give`) {
			t.Errorf("got error %v for a changed CPU class, expected a refusal", err)
		}
	}
}

// Test that the policy saves and restores a claim's CPU classes.
func TestClaimCPUClassesSurviveRestore(t *testing.T) {
	p, _ := draTestClassPolicy(t, "")
	claim := draTestClaimWithConfigs("a", draTestCPUClass(resourceapi.AllocationConfigSourceClaim, "powersave", "b"))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "1"), draTestRequest("b", 1, "1"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	allocateClaim(t, p, "none", draTestResult(0, "1"))

	data, err := p.allocations.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to save allocations: %v", err)
	}
	restored := p.newAllocations()
	if err := restored.UnmarshalJSON(data); err != nil {
		t.Fatalf("failed to restore allocations: %v", err)
	}

	for _, uid := range []string{"a", "none"} {
		if want, got := p.allocations.claims[uid].classes, restored.claims[uid].classes; !reflect.DeepEqual(got, want) {
			t.Errorf("claim %s: restored CPU classes %q, expected %q", uid, got, want)
		}
	}
}

// Test that a socket claim keeps its CPU class when a NUMA claim moves it. Its
// new CPUs get its class. The CPUs it gives up get the NUMA claim's class.
// Undoing the NUMA claim moves the class back.
func TestMoveClaimCPUClass(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	for _, undo := range []bool{false, true} {
		t.Run(fmt.Sprintf("undo=%v", undo), func(t *testing.T) {
			out := draTestClassLog(t)
			cfg := draTestConfig("", "")
			draTestAddClasses(cfg, "")
			p, busy, _ := draMoveTestPolicy(t, cfg)
			allocate := func(uid, class string, result resourceapi.DeviceRequestAllocationResult) cpuset.CPUSet {
				claim := draTestClaimWithConfigs(uid, draTestCPUClass(own, class))
				if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{result}); err != nil {
					t.Fatalf("failed to allocate claim %s: %v", uid, err)
				}
				return p.allocations.claims[uid].ExclusiveCPUs()
			}

			a := allocate("a", "powersave", draTestSocketResult(0, "4"))
			out.Reset()
			b := allocate("b", "performance", draTestResult(busy, "4"))
			moved := p.allocations.claims["a"].ExclusiveCPUs()
			if moved.Equals(a) {
				t.Fatalf("claim a holds CPUs %s, expected it to move", a)
			}
			expected := draTestClassOn("powersave", moved)
			maps.Copy(expected, draTestClassOn("performance", b))
			if got := draTestClassesSet(out); !reflect.DeepEqual(got, expected) {
				t.Errorf("claim b set CPU classes %v, expected %v", got, expected)
			}

			if err := p.ReleaseClaim("b", undo); err != nil {
				t.Fatalf("failed to release claim b: %v", err)
			}
			expected = draTestClassOn("shared", b)
			if undo {
				maps.Copy(expected, draTestClassOn("shared", moved))
				maps.Copy(expected, draTestClassOn("powersave", a))
			}
			if got := draTestClassesSet(out); !reflect.DeepEqual(got, expected) {
				t.Errorf("releasing claim b set CPU classes %v, expected %v", got, expected)
			}
		})
	}
}

// draTestClaimClassesAfterReset returns each CPU's class after the policy has
// reset all CPU classes. Claim a's CPUs have powersave. All other CPUs have
// shared.
func draTestClaimClassesAfterReset(p *policy) map[int]string {
	a := p.allocations.claims["a"].ExclusiveCPUs()
	classes := draTestClassOn("shared", p.allowed.Difference(a))
	maps.Copy(classes, draTestClassOn("powersave", a))
	return classes
}

// Test that a reconfiguration keeps a claim's CPU class. The reconfiguration
// sets the class on the claim's CPUs again.
func TestReconfigureKeepsClaimCPUClass(t *testing.T) {
	p, out := draTestClassPolicy(t, "")
	allocateClaimWithClass(t, p, "a", "powersave")
	out.Reset()

	cfg := p.cfg.DeepCopy()
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got, expected := draTestClassesSet(out), draTestClaimClassesAfterReset(p); !reflect.DeepEqual(got, expected) {
		t.Errorf("reconfiguration set CPU classes %v, expected %v", got, expected)
	}
	// The claim kept its class, so preparing it again succeeds.
	allocateClaimWithClass(t, p, "a", "powersave")
}

// draTestDropClass returns a copy of cfg without the CPU class powersave. With
// hp, the copy keeps powersave and makes it a class for HP cores.
func draTestDropClass(cfg *cfgapi.Config, hp bool) *cfgapi.Config {
	cfg = cfg.DeepCopy()
	i := slices.IndexFunc(cfg.CPUClasses, func(cc *cfgapi.CPUClass) bool { return cc.Name == "powersave" })
	if hp {
		cfg.CPUClasses[i].PctPriority = "high"
	} else {
		cfg.CPUClasses = slices.Delete(cfg.CPUClasses, i, i+1)
	}
	return cfg
}

// Test that a reconfiguration fails when it removes a claim's CPU class or
// makes it a class for HP cores. The old configuration stays. The claim's CPUs
// keep the class.
func TestReconfigureRefusesHeldClass(t *testing.T) {
	for _, hp := range []bool{false, true} {
		t.Run(fmt.Sprintf("hp=%v", hp), func(t *testing.T) {
			p, out := draTestClassPolicy(t, "")
			a := allocateClaimWithClass(t, p, "a", "powersave")
			out.Reset()

			err := p.Reconfigure(draTestDropClass(p.cfg, hp))
			if err == nil || !strings.Contains(err.Error(), "DRA claim a holds a CPU class") {
				t.Fatalf("got error %v, expected one naming claim a", err)
			}
			if got := draTestClassesSet(out); len(got) != 0 {
				t.Errorf("refused reconfiguration set CPU classes %v, expected none", got)
			}
			if err := p.checkClaimClass("powersave"); err != nil {
				t.Errorf("old configuration lost after a refused reconfiguration: %v", err)
			}
			if again := allocateClaimWithClass(t, p, "a", "powersave"); !again.Equals(a) {
				t.Errorf("claim a has CPUs %s after a refused reconfiguration, expected %s", again, a)
			}
		})
	}
}

// Test that a restart fails when its configuration removes a claim's CPU class
// or makes it a class for HP cores. The failed restart sets no CPU classes.
// The saved claim stays. A restart with the old configuration restores it with
// its class.
func TestRestoreRefusesHeldClass(t *testing.T) {
	sys := testServerSystem(t)
	for _, hp := range []bool{false, true} {
		t.Run(fmt.Sprintf("hp=%v", hp), func(t *testing.T) {
			out := draTestClassLog(t)
			dir := t.TempDir()
			cfg := draTestConfig("", draTestReserved(sys))
			draTestAddClasses(cfg, "")
			p, err := draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			a := allocateClaimWithClass(t, p, "a", "powersave")
			out.Reset()

			_, err = draRestart(t, dir, sys, draTestDropClass(cfg, hp))
			if err == nil || !strings.Contains(err.Error(), "DRA claim a holds a CPU class") {
				t.Fatalf("got error %v, expected one naming claim a", err)
			}
			if got := draTestClassesSet(out); len(got) != 0 {
				t.Errorf("refused restart set CPU classes %v, expected none", got)
			}

			out.Reset()
			p, err = draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to restart policy with the old configuration: %v", err)
			}
			if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
				t.Errorf("claim a has CPUs %s after a restart, expected %s", got, a)
			}
			if got, expected := draTestClassesSet(out), draTestClaimClassesAfterReset(p); !reflect.DeepEqual(got, expected) {
				t.Errorf("restart set CPU classes %v, expected %v", got, expected)
			}
		})
	}
}

// Test that a restart sets a claim's CPU class on its CPUs again. A claim that
// moves to other CPUs gets the class on its new CPUs.
func TestRestoreClaimCPUClass(t *testing.T) {
	sys := testServerSystem(t)
	for _, move := range []bool{false, true} {
		t.Run(fmt.Sprintf("move=%v", move), func(t *testing.T) {
			out := draTestClassLog(t)
			dir := t.TempDir()
			cfg := draTestConfig("", draTestReserved(sys))
			draTestAddClasses(cfg, "")
			p, err := draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			a := allocateClaimWithClass(t, p, "a", "powersave")
			out.Reset()

			if move {
				cfg = draTestConfig("", "cpuset:"+cpuset.New(a.List()[0]).String())
				draTestAddClasses(cfg, "")
			}
			p, err = draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to restart policy: %v", err)
			}
			if moved := !p.allocations.claims["a"].ExclusiveCPUs().Equals(a); moved != move {
				t.Fatalf("claim a moved: %v, expected %v", moved, move)
			}
			if got, expected := draTestClassesSet(out), draTestClaimClassesAfterReset(p); !reflect.DeepEqual(got, expected) {
				t.Errorf("restart set CPU classes %v, expected %v", got, expected)
			}
		})
	}
}

// allocateClaimWithClass allocates a claim for 2 CPUs on NUMA node 0 with the
// given CPU class. It returns the claim's CPUs.
func allocateClaimWithClass(t *testing.T, p *policy, uid, class string) cpuset.CPUSet {
	t.Helper()
	claim := draTestClaimWithConfigs(uid, draTestCPUClass(resourceapi.AllocationConfigSourceClaim, class))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "2")}); err != nil {
		t.Fatalf("failed to allocate claim %s: %v", uid, err)
	}
	return p.allocations.claims[uid].ExclusiveCPUs()
}

// Test that the memory policies of a claim are saved and restored with it.
func TestClaimMemoryPoliciesSurviveRestore(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	claim := draTestClaimWithConfigs("a",
		draTestMemoryPolicy(resourceapi.AllocationConfigSourceClaim, "interleave", "cpu-nodes", "b"))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "1"), draTestRequest("b", 1, "1"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	allocateClaim(t, p, "none", draTestResult(0, "1"))

	data, err := p.allocations.MarshalJSON()
	if err != nil {
		t.Fatalf("failed to save allocations: %v", err)
	}
	restored := p.newAllocations()
	if err := restored.UnmarshalJSON(data); err != nil {
		t.Fatalf("failed to restore allocations: %v", err)
	}

	for _, uid := range []string{"a", "none"} {
		if want, got := p.allocations.claims[uid].mpols, restored.claims[uid].mpols; !reflect.DeepEqual(got, want) {
			t.Errorf("claim %s: restored memory policies %v, expected %v", uid, got, want)
		}
	}
}

// Test that a reconfiguration keeps the memory policies of the claims.
func TestReconfigureKeepsClaimMemoryPolicies(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))

	claim := draTestClaimWithConfigs("a",
		draTestMemoryPolicy(resourceapi.AllocationConfigSourceClaim, "interleave", "cpu-nodes"))
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "1")}
	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	mpols := p.allocations.claims["a"].mpols

	cfg := draTestConfig("", draTestReserved(sys))
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := p.allocations.claims["a"].mpols; !reflect.DeepEqual(got, mpols) {
		t.Errorf("claim a has memory policies %v after reconfiguring, expected %v", got, mpols)
	}
	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Errorf("failed to prepare claim a again: %v", err)
	}
}

// Test that a new container gets the memory policy of its claims, with the
// nodes resolved for its CPUs and memory.
func TestApplyClaimMemoryPolicy(t *testing.T) {
	own := resourceapi.AllocationConfigSourceClaim
	sys := testServerSystem(t)
	results := []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "2"), draTestRequest("b", 1, "2"),
	}

	cases := []struct {
		name      string
		noPinCPU  bool
		pinMemory bool
		configs   []resourceapi.DeviceAllocationConfiguration
		holds     []int
		state     cache.ContainerState
		// cpus and mems are the cpuset of the container. They are preserved
		// unless CPU pinning is off.
		cpus   string
		mems   string
		expect string
		errMsg string
	}{
		{
			name:    "nodes of the claimed CPUs",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			holds:   []int{0, 1},
			expect:  "MPOL_INTERLEAVE:0-1[]",
		},
		{
			name:    "one request",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			holds:   []int{1},
			expect:  "MPOL_INTERLEAVE:1[]",
		},
		{
			name: "flags",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestClaimConfig(own,
				`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig",`+
					`"memoryPolicy":{"mode":"bind","nodes":"2-3","flags":["static-nodes"]}}`)},
			holds:  []int{0},
			expect: "MPOL_BIND:2-3[MPOL_F_STATIC_NODES]",
		},
		{
			name:    "local",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "local", "")},
			holds:   []int{0},
			expect:  "MPOL_LOCAL:[]",
		},
		{
			name:    "all memory without pinning",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "allowed-mems")},
			holds:   []int{0},
			expect:  "MPOL_INTERLEAVE:0-5[]",
		},
		{
			name:      "pinned memory",
			pinMemory: true,
			configs:   []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "")},
			holds:     []int{0},
			expect:    "pinned",
		},
		{
			name:    "preserved CPUs",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			holds:   []int{0},
			cpus:    sys.Node(2).CPUSet().String(),
			expect:  "MPOL_INTERLEAVE:2[]",
		},
		{
			name:     "unpinned CPUs",
			noPinCPU: true,
			configs:  []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "cpu-nodes")},
			holds:    []int{0},
			cpus:     sys.Node(2).CPUSet().String(),
			expect:   "MPOL_INTERLEAVE:2[]",
		},
		{
			name:      "preserved memory",
			pinMemory: true,
			configs:   []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "")},
			holds:     []int{0},
			mems:      "3",
			expect:    "MPOL_INTERLEAVE:3[]",
		},
		{
			name:    "request without a policy",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "bind", "0", "a")},
			holds:   []int{0, 1},
			expect:  "MPOL_BIND:0[]",
		},
		{
			name: "conflicting requests",
			configs: []resourceapi.DeviceAllocationConfiguration{
				draTestMemoryPolicy(own, "bind", "0", "a"),
				draTestMemoryPolicy(own, "bind", "1", "b"),
			},
			holds:  []int{0, 1},
			errMsg: "conflicts with",
		},
		{
			name:  "no memory policy",
			holds: []int{0, 1},
		},
		{
			name:    "running container",
			configs: []resourceapi.DeviceAllocationConfiguration{draTestMemoryPolicy(own, "interleave", "")},
			holds:   []int{0},
			state:   cache.ContainerStateRunning,
		},
	}

	// Policy options are global, so we create one policy for each pinning
	// setup and run its cases on it.
	for _, pin := range []struct{ cpu, memory bool }{{true, false}, {true, true}, {false, false}} {
		cfg := draTestConfig("", draTestReserved(sys))
		cfg.PinCPU = pin.cpu
		cfg.PinMemory = pin.memory
		p, _ := draTestPolicy(t, sys, cfg)

		for _, tc := range cases {
			if tc.noPinCPU == pin.cpu || tc.pinMemory != pin.memory {
				continue
			}
			t.Run(tc.name, func(t *testing.T) {
				uid := strings.ReplaceAll(tc.name, " ", "-")
				if _, err := p.AllocateClaim(draTestClaimWithConfigs(uid, tc.configs...), results); err != nil {
					t.Fatalf("failed to allocate claim: %v", err)
				}

				state := tc.state
				if state == 0 {
					state = cache.ContainerStateCreating
				}
				c := &pinnedContainer{
					mockContainer: mockContainer{
						name:                   tc.name,
						returnValueForGetID:    tc.name,
						returnValueForQOSClass: v1.PodQOSBestEffort,
					},
					devices:      holds(uid, tc.holds...),
					state:        state,
					cpus:         tc.cpus,
					mems:         tc.mems,
					preserveCPUs: tc.cpus != "" && !tc.noPinCPU,
					preserveMems: tc.mems != "",
				}
				grant, err := p.allocatePool(c, "")
				if tc.errMsg != "" {
					if err == nil || !strings.Contains(err.Error(), tc.errMsg) {
						t.Fatalf("got error %v, expected %q", err, tc.errMsg)
					}
					return
				}
				if err != nil {
					t.Fatalf("failed to allocate: %v", err)
				}
				p.applyGrant(grant)

				expect := tc.expect
				if expect == "pinned" {
					expect = "MPOL_INTERLEAVE:" + grant.GetMemoryZone().MemsetString() + "[]"
				}
				if c.mpol != expect {
					t.Errorf("got memory policy %q, expected %q", c.mpol, expect)
				}
			})
		}
	}
}

// Test that a container holding claims with different memory policies is
// refused.
func TestConflictingClaimMemoryPolicies(t *testing.T) {
	sys := testServerSystem(t)
	p, _ := draTestPolicy(t, sys, draTestConfig("", draTestReserved(sys)))
	own := resourceapi.AllocationConfigSourceClaim
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(0, "1")}

	for uid, mpol := range map[string]string{
		"a": `{"mode":"interleave"}`,
		"b": `{"mode":"bind"}`,
		"c": `{"mode":"interleave","nodes":"allowed-mems"}`,
		"d": `{"mode":"bind","flags":["static-nodes","numa-balancing"]}`,
		"e": `{"mode":"bind","flags":["numa-balancing","static-nodes","numa-balancing"]}`,
		"f": `{"mode":"bind","nodes":"0-1"}`,
		"g": `{"mode":"bind","nodes":"1,0"}`,
	} {
		config := draTestClaimConfig(own,
			`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","memoryPolicy":`+mpol+`}`)
		if _, err := p.AllocateClaim(draTestClaimWithConfigs(uid, config), results); err != nil {
			t.Fatalf("failed to allocate claim %s: %v", uid, err)
		}
	}

	for _, tc := range []struct {
		name    string
		devices []string
		errMsg  string
	}{
		{"same policies in different words", append(holds("a", 0), holds("c", 0)...), ""},
		{"same flags in a different order", append(holds("d", 0), holds("e", 0)...), ""},
		{"same nodes in a different form", append(holds("f", 0), holds("g", 0)...), ""},
		{"different policies", append(holds("a", 0), holds("b", 0)...), "conflicts with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &pinnedContainer{
				mockContainer: mockContainer{
					name:                   tc.name,
					returnValueForGetID:    tc.name,
					returnValueForQOSClass: v1.PodQOSBestEffort,
				},
				devices: tc.devices,
				state:   cache.ContainerStateCreating,
			}
			_, err := p.allocatePool(c, "")
			if tc.errMsg == "" && err != nil {
				t.Errorf("failed to allocate: %v", err)
			}
			if tc.errMsg != "" && (err == nil || !strings.Contains(err.Error(), tc.errMsg)) {
				t.Errorf("got error %v, expected %q", err, tc.errMsg)
			}
		})
	}
}

// draTestPrioPolicy returns a policy on the e2e VM with the low priority CPUs
// 4-5 of node 1, and the CPUs of the default priority prio. CPU 15 is
// reserved.
func draTestPrioPolicy(t *testing.T, prio cfgapi.CPUPriority) (*policy, system.System, *cfgapi.Config) {
	t.Setenv("OVERRIDE_SYS_ATOM_CPUS", "4-5")
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	cfg := draTestConfig("", "cpuset:15")
	cfg.DefaultCPUPriority = prio
	p, _ := draTestPolicy(t, sys, cfg)
	return p, sys, cfg
}

// draTestCPUPriority is a claim config with the given CPU priority.
func draTestCPUPriority(source resourceapi.AllocationConfigSource, prio string, requests ...string) resourceapi.DeviceAllocationConfiguration {
	return draTestClaimConfig(source, fmt.Sprintf(
		`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","cpuPriority":%q}`, prio), requests...)
}

// allocateClaimWithPrio allocates a claim with the given CPU priority. It
// returns the claim's CPUs.
func allocateClaimWithPrio(t *testing.T, p *policy, uid, prio string, result resourceapi.DeviceRequestAllocationResult) cpuset.CPUSet {
	t.Helper()
	claim := draTestClaimWithConfigs(uid, draTestCPUPriority(resourceapi.AllocationConfigSourceClaim, prio))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{result}); err != nil {
		t.Fatalf("failed to allocate claim %s: %v", uid, err)
	}
	return p.allocations.claims[uid].ExclusiveCPUs()
}

// Test that a claim gets CPUs of its priority, and other CPUs of the device
// when it has too few of them. A claim without a priority uses the default
// priority.
func TestClaimCPUPriority(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prio     string
		result   resourceapi.DeviceRequestAllocationResult
		expected func(cpuset.CPUSet) bool
	}{
		{
			"low",
			"low",
			draTestResult(1, "2"),
			func(cpus cpuset.CPUSet) bool { return cpus.Equals(cpuset.New(4, 5)) },
		},
		{
			"too few low",
			"low",
			draTestResult(1, "3"),
			func(cpus cpuset.CPUSet) bool {
				return cpus.Size() == 3 && cpuset.New(4, 5).IsSubsetOf(cpus) && cpus.IsSubsetOf(cpuset.New(4, 5, 6, 7))
			},
		},
		{
			"normal",
			"normal",
			draTestResult(1, "2"),
			func(cpus cpuset.CPUSet) bool { return cpus.Equals(cpuset.New(6, 7)) },
		},
		{
			"default normal",
			"",
			draTestResult(1, "2"),
			func(cpus cpuset.CPUSet) bool { return cpus.Equals(cpuset.New(6, 7)) },
		},
		{
			"low on a socket",
			"low",
			draTestSocketResult(0, "2"),
			func(cpus cpuset.CPUSet) bool { return cpus.Equals(cpuset.New(4, 5)) },
		},
		{
			"low on the machine",
			"low",
			draTestDeviceResult(draMachineDevice, "3"),
			func(cpus cpuset.CPUSet) bool {
				return cpus.Size() == 3 && cpuset.New(4, 5).IsSubsetOf(cpus) && cpus.IsSubsetOf(cpuset.New(4, 5, 6, 7))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _ := draTestPrioPolicy(t, cfgapi.PriorityNormal)
			claim := draTestClaim("a")
			if tc.prio != "" {
				claim = draTestClaimWithConfigs("a", draTestCPUPriority(resourceapi.AllocationConfigSourceClaim, tc.prio))
			}
			if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{tc.result}); err != nil {
				t.Fatalf("failed to allocate claim: %v", err)
			}
			if cpus := p.allocations.claims["a"].ExclusiveCPUs(); !tc.expected(cpus) {
				t.Errorf("claim got CPUs %s", cpus)
			}
		})
	}
}

// Test that a claim with a bad CPU priority is refused.
func TestClaimCPUPriorityRefused(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	p, _, _ := draTestPrioPolicy(t, "")
	free := freeCPUs(p)
	cpus := []resourceapi.DeviceRequestAllocationResult{draTestResult(1, "2")}

	for _, tc := range []struct {
		name    string
		config  resourceapi.DeviceAllocationConfiguration
		results []resourceapi.DeviceRequestAllocationResult
		errMsg  string
	}{
		{"default", draTestCPUPriority(own, "default"), cpus, `unknown CPU priority "default"`},
		{"unknown", draTestCPUPriority(own, "fast"), cpus, `unknown CPU priority "fast"`},
		{
			"memory result",
			draTestCPUPriority(own, "low"),
			[]resourceapi.DeviceRequestAllocationResult{draTestResult(1, "1"), draTestMemResult("memdevnuma000", "1Gi")},
			`CPU priority "low" for result 1 on memory device memdevnuma000`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.AllocateClaim(draTestClaimWithConfigs("a", tc.config), tc.results)
			if err == nil || !strings.Contains(err.Error(), tc.errMsg) {
				t.Fatalf("got error %v, expected one with %q", err, tc.errMsg)
			}
			if _, ok := p.allocations.claims["a"]; ok {
				t.Errorf("refused claim was allocated")
			}
			if got := freeCPUs(p); !got.Equals(free) {
				t.Errorf("free CPUs are %s after a refused claim, expected %s", got, free)
			}
		})
	}
}

// Test that the policy skips the CPU priority for a subrequest that the
// scheduler did not pick, even if the priority is unknown.
func TestClaimCPUPriorityUnselected(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	p, _, _ := draTestPrioPolicy(t, "")
	claim := draTestClaimWithConfigs("a",
		draTestCPUPriority(own, "fast", "cpus/large"),
		draTestCPUPriority(own, "low", "cpus/small"))
	results := []resourceapi.DeviceRequestAllocationResult{draTestRequest("cpus/small", 1, "2")}

	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	if got := p.allocations.claims["a"].prios; !slices.Equal(got, []string{"low"}) {
		t.Errorf("claim a has CPU priorities %q, expected [\"low\"]", got)
	}
}

// Test that a later config overrides the CPU priority of an earlier one.
func TestClaimCPUPriorityOverride(t *testing.T) {
	p, _, _ := draTestPrioPolicy(t, "")
	claim := draTestClaimWithConfigs("a",
		draTestCPUPriority(resourceapi.AllocationConfigSourceClass, "normal"),
		draTestCPUPriority(resourceapi.AllocationConfigSourceClaim, "low", "b"))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 1, "2"), draTestRequest("b", 1, "2"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	c := p.allocations.claims["a"]
	if expected := []string{"normal", "low"}; !slices.Equal(c.prios, expected) {
		t.Errorf("claim has CPU priorities %q, expected %q", c.prios, expected)
	}
	if !c.results[1].Equals(cpuset.New(4, 5)) {
		t.Errorf("low priority result got CPUs %s, expected 4-5", c.results[1])
	}
}

// Test that a claim prepared again keeps its CPU priority, and that a claim
// prepared again with another priority is refused.
func TestClaimCPUPriorityAgain(t *testing.T) {
	const own = resourceapi.AllocationConfigSourceClaim
	p, _, _ := draTestPrioPolicy(t, "")
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(1, "2")}

	claim := draTestClaimWithConfigs("a", draTestCPUPriority(own, "low"))
	for range 2 {
		if _, err := p.AllocateClaim(claim, results); err != nil {
			t.Fatalf("failed to allocate claim: %v", err)
		}
	}

	for _, changed := range []*resourceapi.ResourceClaim{
		draTestClaimWithConfigs("a", draTestCPUPriority(own, "high")),
		draTestClaim("a"),
	} {
		_, err := p.AllocateClaim(changed, results)
		if err == nil || !strings.Contains(err.Error(), `holds CPU priorities ["low"], but its configs give`) {
			t.Errorf("got error %v for a changed CPU priority, expected a refusal", err)
		}
	}
}

// Test that a socket claim moved off CPUs for a NUMA claim keeps the CPUs of
// its priority. The low priority CPUs are 6-7, so a claim keeping the first
// CPUs would give them up.
func TestMoveClaimCPUPriority(t *testing.T) {
	t.Setenv("OVERRIDE_SYS_ATOM_CPUS", "6-7")
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), draTestConfig("", "cpuset:15"))
	low := cpuset.New(6, 7)
	node0, node1 := p.sys.Node(0).CPUSet(), p.sys.Node(1).CPUSet()

	if a := allocateClaimWithPrio(t, p, "a", "low", draTestSocketResult(0, "4")); !a.Equals(node1) {
		t.Fatalf("claim a got CPUs %s, expected %s", a, node1)
	}
	b := allocateClaim(t, p, "b", draTestResult(1, "2"))
	if expected := node1.Difference(low); !b.Equals(expected) {
		t.Errorf("claim b got CPUs %s, expected %s", b, expected)
	}
	moved := p.allocations.claims["a"].ExclusiveCPUs()
	if moved.Size() != 4 || !low.IsSubsetOf(moved) || !moved.Difference(low).IsSubsetOf(node0) {
		t.Errorf("claim a holds CPUs %s, expected CPUs %s and two CPUs of node 0", moved, low)
	}
}

// Test that the policy saves and restores a claim's CPU priority, and that a
// claim moved in a restart gets CPUs of its priority. CPUs 4-5 of node 1 and
// 8-9 of node 2 are low priority.
func TestRestoreClaimCPUPriority(t *testing.T) {
	for _, move := range []bool{false, true} {
		t.Run(fmt.Sprintf("move=%v", move), func(t *testing.T) {
			t.Setenv("OVERRIDE_SYS_ATOM_CPUS", "4-5,8-9")
			sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
			dir := t.TempDir()
			cfg := draTestConfig("", "cpuset:15")
			p, err := draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			a := allocateClaimWithPrio(t, p, "a", "low", draTestDeviceResult(draMachineDevice, "2"))
			if !a.Equals(cpuset.New(4, 5)) {
				t.Fatalf("claim a got CPUs %s, expected 4-5", a)
			}

			// Without CPU 4 the claim moves to the low priority CPUs of
			// node 2, not to the free core of node 1.
			expected := a
			if move {
				cfg = draTestConfig("", "cpuset:4,15")
				expected = cpuset.New(8, 9)
			}
			p, err = draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to restart policy: %v", err)
			}
			c := p.allocations.claims["a"]
			if !slices.Equal(c.prios, []string{"low"}) {
				t.Errorf("claim a has CPU priorities %q after a restart, expected %q", c.prios, []string{"low"})
			}
			if cpus := c.ExclusiveCPUs(); !cpus.Equals(expected) {
				t.Errorf("claim a holds CPUs %s after a restart, expected %s", cpus, expected)
			}
		})
	}
}

// Test that a socket claim gets the low priority CPUs of one node and other
// CPUs of another node when the shared containers of the socket pool leave
// fewer free CPUs than the first node has. Node 0 has 4 free normal CPUs.
// Node 1 has the free low priority CPUs 4-5. The shared containers need 2 of
// the 6 free CPUs.
func TestClaimCPUPrioritySharedLoad(t *testing.T) {
	p, _, _ := draTestPrioPolicy(t, cfgapi.PriorityNormal)
	if b := allocateClaim(t, p, "b", draTestResult(1, "2")); !b.Equals(cpuset.New(6, 7)) {
		t.Fatalf("claim b got CPUs %s, expected 6-7", b)
	}
	allocateShared(t, p, "shared", "1500m", "socket #0")

	a := allocateClaimWithPrio(t, p, "a", "low", draTestSocketResult(0, "3"))
	if a.Size() != 3 || !cpuset.New(4, 5).IsSubsetOf(a) {
		t.Errorf("claim a got CPUs %s, expected CPUs 4-5 and one CPU of node 0", a)
	}
}

// draTestInterrupts is /proc/interrupts with two eth0 IRQs and an nvme IRQ.
const draTestInterrupts = `           CPU0       CPU1
 24:          0          0  PCI-MSI 524288-edge      eth0-rx-0
 25:          0          0  PCI-MSI 524289-edge      eth0-tx-0
 30:          0          0  PCI-MSI 1048576-edge      nvme0q0
`

// draTestIrqPolicy returns a policy on the e2e VM that may control the IRQs
// matching the controllable patterns, or all IRQs without patterns. The IRQs
// are those of draTestIrqProc. CPU 15 is reserved. It also returns the root
// directory of the procfs.
func draTestIrqPolicy(t *testing.T, controllable ...string) (*policy, string) {
	t.Helper()
	root := draTestIrqProc(t)
	cfg := draTestConfig("", "cpuset:15")
	cfg.ControllableInterrupts = controllable
	p, _ := draTestPolicy(t, harness.NewMachine(t, draTestN4c16, harness.Host{}), cfg)
	return p, root
}

// draTestIrqProc sets up a procfs of its own with the IRQs of
// draTestInterrupts. It returns the root directory of the procfs.
func draTestIrqProc(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "interrupts"), []byte(draTestInterrupts), 0644); err != nil {
		t.Fatal(err)
	}
	draTestResetIrqs(t, root)
	irq.SetProcRoot(root)
	t.Cleanup(func() { irq.SetProcRoot("") })
	return root
}

// draTestResetIrqs gives each IRQ of draTestInterrupts the affinity 0-15. It
// drops the affinities cached by the irq package.
func draTestResetIrqs(t *testing.T, root string) {
	t.Helper()
	for _, num := range []int{24, 25, 30} {
		dir := filepath.Join(root, "proc", "irq", strconv.Itoa(num))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "smp_affinity_list"), []byte("0-15\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	irq.DropCache()
}

// draTestIrqAffinity is a claim config with the given IRQ affinity, as JSON.
func draTestIrqAffinity(affinity string, requests ...string) resourceapi.DeviceAllocationConfiguration {
	return draTestClaimConfig(resourceapi.AllocationConfigSourceClaim,
		`{"apiVersion":"config.nri/v1alpha1","kind":"TopologyAwareClaimConfig","irqAffinity":`+affinity+`}`, requests...)
}

// allocateClaimWithIrqs allocates a claim with the given IRQ affinity. It
// returns the claim's CPUs.
func allocateClaimWithIrqs(t *testing.T, p *policy, uid, affinity string, result resourceapi.DeviceRequestAllocationResult) cpuset.CPUSet {
	t.Helper()
	claim := draTestClaimWithConfigs(uid, draTestIrqAffinity(affinity))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{result}); err != nil {
		t.Fatalf("failed to allocate claim %s: %v", uid, err)
	}
	return p.allocations.claims[uid].ExclusiveCPUs()
}

// draTestIrqCpus returns the CPUs that pre-mask, claim and mask the IRQ.
func draTestIrqCpus(t *testing.T, p *policy, num int) (cpuset.CPUSet, cpuset.CPUSet, cpuset.CPUSet) {
	t.Helper()
	hwIrq, err := irq.Interrupt(num)
	if err != nil {
		t.Fatalf("failed to get IRQ %d: %v", num, err)
	}
	return p.irqCpus(hwIrq)
}

// draTestIrqAffinityOf returns the affinity written for the IRQ.
func draTestIrqAffinityOf(t *testing.T, num int) string {
	t.Helper()
	hwIrq, err := irq.Interrupt(num)
	if err != nil {
		t.Fatalf("failed to get IRQ %d: %v", num, err)
	}
	cpus, err := hwIrq.AffinityCpus()
	if err != nil {
		t.Fatalf("failed to read the affinity of IRQ %d: %v", num, err)
	}
	return cpus.String()
}

// Test that the CPUs of a claim count for the IRQs it claims and masks, in
// both modes, and for no other IRQ.
func TestClaimIrqCpus(t *testing.T) {
	none := cpuset.New()
	for _, tc := range []struct {
		name     string
		affinity string
		// The CPUs of IRQ 24 are the claim's CPUs, where true.
		preMask, claim, mask bool
	}{
		{"claim", `{"claim":["*eth0*"]}`, false, true, false},
		{"claim by number", `{"claim":["24"]}`, false, true, false},
		{"mask", `{"mask":["*"]}`, false, false, true},
		{"claim and mask", `{"claim":["*eth0*"],"mask":["*"]}`, false, true, true},
		{"claim-first", `{"claim":["*eth0*"],"mask":["*"],"mode":"claim-first"}`, true, true, false},
		{"another IRQ", `{"claim":["*nvme*"],"mask":["25"]}`, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := draTestIrqPolicy(t)
			cpus := allocateClaimWithIrqs(t, p, "a", tc.affinity, draTestResult(0, "2"))
			expected := func(held bool) cpuset.CPUSet {
				if held {
					return cpus
				}
				return none
			}
			preMask, claim, mask := draTestIrqCpus(t, p, 24)
			if !preMask.Equals(expected(tc.preMask)) || !claim.Equals(expected(tc.claim)) || !mask.Equals(expected(tc.mask)) {
				t.Errorf("IRQ 24 has pre-mask %s, claim %s and mask %s CPUs, the claim holds %s",
					preMask, claim, mask, cpus)
			}
		})
	}
}

// Test that an IRQ gets the CPUs of a claim and of a container that both
// claim it, and that only the results of the requests a config names count.
func TestClaimIrqCpusShared(t *testing.T) {
	p, _ := draTestIrqPolicy(t)
	claim := draTestClaimWithConfigs("a", draTestIrqAffinity(`{"claim":["*eth0*"]}`, "b"))
	if _, err := p.AllocateClaim(claim, []resourceapi.DeviceRequestAllocationResult{
		draTestRequest("a", 0, "2"), draTestRequest("b", 1, "2"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	claimed := p.allocations.claims["a"].results[1]

	ctr := draTestContainer("ctr", v1.PodQOSGuaranteed, "1")
	ctr.pod = &mockPod{
		returnValueFotGetQOSClass: v1.PodQOSGuaranteed,
		annotations:               map[string]string{keyIrqAffinity: `claim: ["*eth0*"]`},
	}
	if err := p.AllocateResources(ctr); err != nil {
		t.Fatalf("failed to allocate container: %v", err)
	}
	grant, _ := p.allocations.getGrant("ctr")
	if grant.ExclusiveCPUs().Size() != 1 {
		t.Fatalf("container got exclusive CPUs %s, expected one", grant.ExclusiveCPUs())
	}

	expected := claimed.Union(grant.ExclusiveCPUs())
	if _, claim, _ := draTestIrqCpus(t, p, 24); !claim.Equals(expected) {
		t.Errorf("IRQ 24 is claimed by CPUs %s, expected %s", claim, expected)
	}
	if got := draTestIrqAffinityOf(t, 24); got != expected.String() {
		t.Errorf("IRQ 24 has affinity %s, expected %s", got, expected)
	}
}

// Test that the IRQ affinity is written when a claim is prepared, before any
// container holds it, and again when the claim is released. An IRQ that
// refuses the write does not fail the prepare.
func TestClaimIrqAffinityWritten(t *testing.T) {
	p, root := draTestIrqPolicy(t)
	// The kernel refuses to write the affinity of a managed IRQ.
	if err := os.Chmod(filepath.Join(root, "proc", "irq", "30", "smp_affinity_list"), 0444); err != nil {
		t.Fatal(err)
	}

	a := allocateClaimWithIrqs(t, p, "a", `{"claim":["*eth0*","*nvme*"]}`, draTestResult(0, "2"))
	b := allocateClaimWithIrqs(t, p, "b", `{"mask":["*"]}`, draTestResult(1, "2"))
	for _, num := range []int{24, 25} {
		if got := draTestIrqAffinityOf(t, num); got != a.String() {
			t.Errorf("IRQ %d has affinity %s, expected %s", num, got, a)
		}
	}

	if err := p.ReleaseClaim("a", false); err != nil {
		t.Fatalf("failed to release claim a: %v", err)
	}
	expected := p.allowed.Difference(b).String()
	for _, num := range []int{24, 25} {
		if got := draTestIrqAffinityOf(t, num); got != expected {
			t.Errorf("IRQ %d has affinity %s after the release of claim a, expected %s", num, got, expected)
		}
	}

	if err := p.ReleaseClaim("b", false); err != nil {
		t.Fatalf("failed to release claim b: %v", err)
	}
	if got := draTestIrqAffinityOf(t, 24); got != p.allowed.String() {
		t.Errorf("IRQ 24 has affinity %s after the release of both claims, expected %s", got, p.allowed)
	}
}

// Test that a claim with a bad IRQ affinity is refused.
func TestClaimIrqAffinityRefused(t *testing.T) {
	p, _ := draTestIrqPolicy(t, "*eth0*")
	free := freeCPUs(p)
	cpus := []resourceapi.DeviceRequestAllocationResult{draTestResult(1, "2")}

	for _, tc := range []struct {
		name    string
		config  resourceapi.DeviceAllocationConfiguration
		results []resourceapi.DeviceRequestAllocationResult
		errMsg  string
	}{
		{"unknown mode", draTestIrqAffinity(`{"claim":["*eth0*"],"mode":"both"}`), cpus, `invalid IRQ affinity mode "both"`},
		{"denied claim", draTestIrqAffinity(`{"claim":["*nvme*"]}`), cpus, "denied interrupt"},
		{"denied mask", draTestIrqAffinity(`{"mask":["*"]}`), cpus, "denied interrupt"},
		{
			"memory result",
			draTestIrqAffinity(`{"claim":["*eth0*"]}`),
			[]resourceapi.DeviceRequestAllocationResult{draTestResult(1, "1"), draTestMemResult("memdevnuma000", "1Gi")},
			"IRQ affinity for result 1 on memory device memdevnuma000",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := p.AllocateClaim(draTestClaimWithConfigs("a", tc.config), tc.results)
			if err == nil || !strings.Contains(err.Error(), tc.errMsg) {
				t.Fatalf("got error %v, expected one with %q", err, tc.errMsg)
			}
			if _, ok := p.allocations.claims["a"]; ok {
				t.Errorf("refused claim was allocated")
			}
			if got := freeCPUs(p); !got.Equals(free) {
				t.Errorf("free CPUs are %s after a refused claim, expected %s", got, free)
			}
		})
	}
}

// Test that the policy skips the IRQ affinity for a subrequest that the
// scheduler did not pick, even if the affinity names a denied IRQ.
func TestClaimIrqAffinityUnselected(t *testing.T) {
	p, _ := draTestIrqPolicy(t, "*eth0*")
	claim := draTestClaimWithConfigs("a",
		draTestIrqAffinity(`{"claim":["*nvme*"]}`, "cpus/large"),
		draTestIrqAffinity(`{"claim":["*eth0*"]}`, "cpus/small"))
	results := []resourceapi.DeviceRequestAllocationResult{draTestRequest("cpus/small", 1, "2")}

	if _, err := p.AllocateClaim(claim, results); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	expected := []*IrqAffinity{{Claim: []string{"*eth0*"}, Mode: IrqModeDefault}}
	if got := p.allocations.claims["a"].irqs; !slices.EqualFunc(got, expected, sameIrqAffinity) {
		t.Errorf("claim a has IRQ affinities %v, expected %v", got, expected)
	}
}

// Test that a claim prepared again keeps its IRQ affinity, and that a claim
// prepared again with another IRQ affinity is refused.
func TestClaimIrqAffinityAgain(t *testing.T) {
	p, _ := draTestIrqPolicy(t)
	results := []resourceapi.DeviceRequestAllocationResult{draTestResult(1, "2")}

	for _, affinity := range []string{`{"claim":["*eth0*"]}`, `{"claim":["*eth0*"],"mask":[],"mode":"mask-first"}`} {
		if _, err := p.AllocateClaim(draTestClaimWithConfigs("a", draTestIrqAffinity(affinity)), results); err != nil {
			t.Fatalf("failed to allocate claim with IRQ affinity %s: %v", affinity, err)
		}
	}

	for _, changed := range []*resourceapi.ResourceClaim{
		draTestClaimWithConfigs("a", draTestIrqAffinity(`{"claim":["*eth0*"],"mode":"claim-first"}`)),
		draTestClaimWithConfigs("a", draTestIrqAffinity(`{"mask":["*eth0*"]}`)),
		draTestClaim("a"),
	} {
		_, err := p.AllocateClaim(changed, results)
		if err == nil || !strings.Contains(err.Error(), "holds another IRQ affinity") {
			t.Errorf("got error %v for a changed IRQ affinity, expected a refusal", err)
		}
	}
}

// Test that the policy saves a claim's IRQ affinity and restores it.
func TestRestoreClaimIrqAffinity(t *testing.T) {
	draTestIrqProc(t)
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	dir := t.TempDir()
	cfg := draTestConfig("", "cpuset:15")
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	allocateClaimWithIrqs(t, p, "a", `{"claim":["24"],"mask":["25"],"mode":"claim-first"}`, draTestResult(1, "2"))

	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	expected := []*IrqAffinity{{Claim: []string{"24"}, Mask: []string{"25"}, Mode: IrqClaimFirst}}
	if got := p.allocations.claims["a"].irqs; !slices.EqualFunc(got, expected, sameIrqAffinity) {
		t.Errorf("claim a has IRQ affinities %v after a restart, expected %v", got, expected)
	}
}

// Test that the IRQs get the affinity of a claim's new CPUs when the claim
// moves, and of its old CPUs when it moves back.
func TestMovedClaimIrqAffinity(t *testing.T) {
	for _, undo := range []bool{false, true} {
		t.Run(fmt.Sprintf("undo=%v", undo), func(t *testing.T) {
			p, _ := draTestIrqPolicy(t)
			a := allocateClaimWithIrqs(t, p, "a", `{"claim":["*eth0*"]}`, draTestSocketResult(0, "4"))
			busy := int(p.sys.CPU(idset.ID(a.List()[0])).NodeID())

			allocateClaim(t, p, "b", draTestResult(busy, "4"))
			moved := p.allocations.claims["a"].ExclusiveCPUs()
			if moved.Equals(a) {
				t.Fatalf("claim a did not move from CPUs %s", a)
			}
			if got := draTestIrqAffinityOf(t, 24); got != moved.String() {
				t.Errorf("IRQ 24 has affinity %s after claim a moved, expected %s", got, moved)
			}

			if err := p.ReleaseClaim("b", undo); err != nil {
				t.Fatalf("failed to release claim b: %v", err)
			}
			expected := moved
			if undo {
				expected = a
			}
			if got := draTestIrqAffinityOf(t, 24); got != expected.String() {
				t.Errorf("IRQ 24 has affinity %s after releasing claim b, expected %s", got, expected)
			}
		})
	}
}

// Test that a restart writes the IRQ affinity of a claim again, and that a
// reconfiguration writes it for the CPUs the policy may use after it. The
// test resets the affinity before the restart, as a node reboot does.
func TestClaimIrqAffinityRewritten(t *testing.T) {
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	root := draTestIrqProc(t)
	dir := t.TempDir()
	cfg := draTestConfig("", "cpuset:15")
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	a := allocateClaimWithIrqs(t, p, "a", `{"mask":["*"]}`, draTestResult(1, "2"))
	expected := p.allowed.Difference(a).String()

	draTestResetIrqs(t, root)
	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	if got := draTestIrqAffinityOf(t, 24); got != expected {
		t.Errorf("IRQ 24 has affinity %s after a restart, expected %s", got, expected)
	}

	if err := p.Reconfigure(draTestConfig("cpuset:0-13,15", "cpuset:15")); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	expected = p.allowed.Difference(a).String()
	if p.allowed.Contains(14) {
		t.Fatalf("CPU 14 is allowed after the reconfiguration")
	}
	if got := draTestIrqAffinityOf(t, 24); got != expected {
		t.Errorf("IRQ 24 has affinity %s after a reconfiguration, expected %s", got, expected)
	}
}

// draTestHPClass is the CPU class with pctPriority high in the HP device tests.
const draTestHPClass = "hp-cls"

// draTestPCT runs the OVERRIDE_SST mock until the test ends. Each socket of
// sys is one punit. Socket i has hp[i] guaranteed HP CPUs.
func draTestPCT(t *testing.T, sys system.System, hp ...int) {
	t.Helper()
	var pkgs []string
	for i, id := range sys.PackageIDs() {
		pkgs = append(pkgs, fmt.Sprintf(`{"id": %d, "cpus": %q, "max_hp_cpus": %d}`,
			id, sys.Package(id).CPUSet().String(), hp[i]))
	}
	t.Setenv("OVERRIDE_SST", `{"supported": true, "packages": [`+strings.Join(pkgs, ", ")+`]}`)
	t.Setenv("OVERRIDE_SST_STATE_DIR", t.TempDir())
}

// draTestHPConfig is a configuration with a shared class and the given
// classes. CPU 15 is reserved.
func draTestHPConfig(classes ...*cfgapi.CPUClass) *cfgapi.Config {
	cfg := draTestConfig("", "cpuset:15")
	cfg.CPUClasses = append([]*cfgapi.CPUClass{{Name: "shared"}}, classes...)
	cfg.SharedPoolCpuClass = "shared"
	return cfg
}

// draTestHPSystem returns the n4c16 VM with PCT in managed mode. It also
// returns a configuration with the HP class and a class with pctPriority low.
// So the CPUs outside the HP class are on the LP CLOS. Socket i has hp[i]
// guaranteed HP CPUs. The class handler runs dry.
func draTestHPSystem(t *testing.T, hp ...int) (system.System, *cfgapi.Config) {
	t.Helper()
	draTestClassLog(t)
	sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
	draTestPCT(t, sys, hp...)
	return sys, draTestHPConfig(
		&cfgapi.CPUClass{Name: draTestHPClass, PctPriority: "high"},
		&cfgapi.CPUClass{Name: "lp-cls", PctPriority: "low"},
	)
}

// draTestHPPolicy returns a policy on the system and configuration that
// draTestHPSystem returns.
func draTestHPPolicy(t *testing.T, hp ...int) (*policy, *draTestOwner) {
	t.Helper()
	sys, cfg := draTestHPSystem(t, hp...)
	return draTestPolicy(t, sys, cfg)
}

// draTestHPCapacities returns the capacity of each published HP device.
func draTestHPCapacities(devices []resourceapi.Device) map[string]int64 {
	capacities := map[string]int64{}
	for name, d := range draDeviceSummary(devices) {
		if strings.HasSuffix(name, draHPSuffix) {
			capacities[name] = d.cpus
		}
	}
	return capacities
}

// Test that each CPU device has an HP device next to it, with the CPUs of
// the CPU device, in managed mode with an HP class.
func TestDRAHPDeviceSet(t *testing.T) {
	_, owner := draTestHPPolicy(t, 3, 3)

	var names []string
	for _, d := range owner.devices {
		names = append(names, d.Name)
	}
	cpuDevices := []string{"cpudevnuma000", "cpudevnuma001", "cpudevnuma002", "cpudevnuma003",
		"cpudevsocket000", "cpudevsocket001", "cpudevmachine"}
	var expected []string
	for _, name := range cpuDevices {
		expected = append(expected, name, name+"hp")
	}
	if got := names[:len(expected)]; !slices.Equal(got, expected) {
		t.Errorf("published CPU devices %v, expected %v", got, expected)
	}

	summary := draDeviceSummary(owner.devices)
	for _, d := range owner.devices {
		hp, ok := strings.CutSuffix(d.Name, draHPSuffix)
		if !ok {
			continue
		}
		cpu := owner.devices[slices.IndexFunc(owner.devices, func(c resourceapi.Device) bool { return c.Name == hp })]
		if got, expected := *d.Attributes[draAttrNumCPUs].IntValue, *cpu.Attributes[draAttrNumCPUs].IntValue; got != expected {
			t.Errorf("%s has %d CPUs, expected the %d of %s", d.Name, got, expected, hp)
		}
		if got, expected := summary[d.Name].level, summary[hp].level; got != expected {
			t.Errorf("%s has level %q, expected %q", d.Name, got, expected)
		}
	}
}

// Test the capacities of the HP devices.
func TestDRAHPCapacity(t *testing.T) {
	// Both sockets have 3 guaranteed HP CPUs.
	full := map[string]int64{
		"cpudevnuma000hp": 3, "cpudevnuma001hp": 3, "cpudevsocket000hp": 3,
		"cpudevnuma002hp": 3, "cpudevnuma003hp": 3, "cpudevsocket001hp": 3,
		"cpudevmachinehp": 6,
	}
	with := func(changes map[string]int64) map[string]int64 {
		expected := maps.Clone(full)
		maps.Copy(expected, changes)
		return expected
	}

	t.Run("one punit per socket", func(t *testing.T) {
		_, owner := draTestHPPolicy(t, 3, 3)
		if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, full) {
			t.Errorf("published HP capacities %v, expected %v", got, full)
		}
	})

	t.Run("free CPUs cap the room", func(t *testing.T) {
		p, owner := draTestHPPolicy(t, 3, 3)
		if _, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
			draTestResult(0, "3"),
		}); err != nil {
			t.Fatalf("failed to allocate claim: %v", err)
		}
		expected := with(map[string]int64{"cpudevnuma000hp": 1})
		if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, expected) {
			t.Errorf("published HP capacities %v, expected %v", got, expected)
		}
	})

	t.Run("HP container lowers the room", func(t *testing.T) {
		p, owner := draTestHPPolicy(t, 3, 3)
		if err := p.cpuClasses.UseClass(draTestHPClass, cpuset.New(0, 1)); err != nil {
			t.Fatalf("failed to set the HP class: %v", err)
		}
		p.publishDRADevices()
		expected := with(map[string]int64{
			"cpudevnuma000hp": 1, "cpudevnuma001hp": 1, "cpudevsocket000hp": 1, "cpudevmachinehp": 4,
		})
		if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, expected) {
			t.Errorf("published HP capacities %v, expected %v", got, expected)
		}
	})

	t.Run("punit without HP CPUs", func(t *testing.T) {
		_, owner := draTestHPPolicy(t, 3, 0)
		expected := map[string]int64{
			"cpudevnuma000hp": 3, "cpudevnuma001hp": 3, "cpudevsocket000hp": 3, "cpudevmachinehp": 3,
		}
		if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, expected) {
			t.Errorf("published HP capacities %v, expected %v", got, expected)
		}
	})
}

// Test that no HP device is published without PCT, without an HP class or
// in assoc-only mode, and that a reconfiguration adding the HP class
// publishes them.
func TestDRANoHPDevices(t *testing.T) {
	hp := &cfgapi.CPUClass{Name: draTestHPClass, PctPriority: "high"}
	lp := &cfgapi.CPUClass{Name: "lp-cls", PctPriority: "low"}

	for _, tc := range []struct {
		name    string
		pct     bool
		classes []*cfgapi.CPUClass
	}{
		{"no PCT", false, []*cfgapi.CPUClass{hp}},
		{"no HP class", true, []*cfgapi.CPUClass{lp}},
		{"assoc-only mode", true, []*cfgapi.CPUClass{{Name: "clos1", SstClosID: ptr.To(1)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draTestClassLog(t)
			sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
			if tc.pct {
				draTestPCT(t, sys, 3, 3)
			}
			_, owner := draTestPolicy(t, sys, draTestHPConfig(tc.classes...))
			if got := draTestHPCapacities(owner.devices); len(got) != 0 {
				t.Errorf("published HP devices %v", got)
			}
			if got := len(draDeviceSummary(owner.devices)); got != 7 {
				t.Errorf("published %d CPU devices, expected 7", got)
			}
		})
	}

	t.Run("reconfiguration adds the HP class", func(t *testing.T) {
		draTestClassLog(t)
		sys := harness.NewMachine(t, draTestN4c16, harness.Host{})
		draTestPCT(t, sys, 3, 3)
		p, owner := draTestPolicy(t, sys, draTestHPConfig(lp))
		if err := p.Reconfigure(draTestHPConfig(lp, hp)); err != nil {
			t.Fatalf("failed to reconfigure policy: %v", err)
		}
		if got := len(draTestHPCapacities(owner.devices)); got != 7 {
			t.Errorf("published %d HP devices after adding the HP class, expected 7", got)
		}
	})
}

// Test the attributes of the HP devices, with and without list attributes.
func TestDRAHPDeviceAttributes(t *testing.T) {
	p, owner := draTestHPPolicy(t, 3, 3)
	device := func(name string) resourceapi.Device {
		t.Helper()
		i := slices.IndexFunc(owner.devices, func(d resourceapi.Device) bool { return d.Name == name })
		if i < 0 {
			t.Fatalf("%s is not published", name)
		}
		return owner.devices[i]
	}
	check := func(classes []string) {
		t.Helper()
		expected := maps.Clone(device("cpudevnuma001").Attributes)
		if _, ok := expected[draAttrPctPriority]; ok {
			t.Errorf("cpudevnuma001 has %s", draAttrPctPriority)
		}
		expected[draAttrPctPriority] = resourceapi.DeviceAttribute{StringValue: ptr.To("high")}
		delete(expected, draAttrCPUClasses)
		if classes != nil {
			expected[draAttrCPUClasses] = resourceapi.DeviceAttribute{StringValues: classes}
		}
		if got := device("cpudevnuma001hp").Attributes; !apiequality.Semantic.DeepEqual(got, expected) {
			t.Errorf("cpudevnuma001hp has attributes %v, expected %v", got, expected)
		}
	}

	check(nil)

	owner.listAttributesSupported = true
	if err := p.Reconfigure(draTestHPConfig(&cfgapi.CPUClass{Name: draTestHPClass, PctPriority: "high"})); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got, expected := device("cpudevnuma001").Attributes[draAttrCPUClasses].StringValues, []string{"shared"}; !slices.Equal(got, expected) {
		t.Errorf("cpudevnuma001 lists CPU classes %v, expected %v", got, expected)
	}
	check([]string{draTestHPClass})
}

// draTestHPClos returns the CPUs that the OVERRIDE_SST mock has on the HP
// CLOS, CLOS 0.
func draTestHPClos(t *testing.T) cpuset.CPUSet {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("OVERRIDE_SST_STATE_DIR"), "state.json"))
	if err != nil {
		t.Fatalf("failed to read the PCT mock state: %v", err)
	}
	var state struct {
		Packages []struct {
			Clos []struct {
				ID   int    `json:"id"`
				CPUs string `json:"cpus"`
			} `json:"clos"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("failed to parse the PCT mock state: %v", err)
	}
	cpus := cpuset.New()
	for _, pkg := range state.Packages {
		for _, clos := range pkg.Clos {
			if clos.ID == 0 {
				cpus = cpus.Union(cpuset.MustParse(clos.CPUs))
			}
		}
	}
	return cpus
}

// draTestHPRoom returns the HP room left in each socket.
func draTestHPRoom(p *policy) []int {
	var left []int
	for _, room := range p.cpuClasses.PctHpRoom() {
		left = append(left, room.Left)
	}
	return left
}

// Test that a claim on an HP device gets CPUs on the HP CLOS. Also test that
// its release gives the room back.
func TestDRAHPClaim(t *testing.T) {
	p, owner := draTestHPPolicy(t, 3, 3)
	full := draTestHPCapacities(owner.devices)
	if got := draTestHPClos(t); !got.IsEmpty() {
		t.Fatalf("CPUs %s are on the HP CLOS before any claim", got)
	}

	if _, err := p.AllocateClaim(draTestClaim("a"), []resourceapi.DeviceRequestAllocationResult{
		draTestDeviceResult("cpudevnuma000hp", "2"),
	}); err != nil {
		t.Fatalf("failed to allocate claim: %v", err)
	}
	cpus := p.allocations.claims["a"].cpus()
	if cpus.Size() != 2 || !cpus.IsSubsetOf(p.sys.Node(0).CPUSet()) {
		t.Errorf("claim holds CPUs %s, expected 2 CPUs of NUMA node 0", cpus)
	}
	if got := draTestHPClos(t); !got.Equals(cpus) {
		t.Errorf("CPUs %s are on the HP CLOS, expected the claimed CPUs %s", got, cpus)
	}
	if got, expected := draTestHPRoom(p), []int{1, 3}; !slices.Equal(got, expected) {
		t.Errorf("HP room left %v, expected %v", got, expected)
	}

	if err := p.ReleaseClaim("a", false); err != nil {
		t.Fatalf("failed to release claim: %v", err)
	}
	if got := draTestHPClos(t); !got.IsEmpty() {
		t.Errorf("CPUs %s are on the HP CLOS after the release", got)
	}
	if got, expected := draTestHPRoom(p), []int{3, 3}; !slices.Equal(got, expected) {
		t.Errorf("HP room left %v after the release, expected %v", got, expected)
	}
	if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, full) {
		t.Errorf("published HP capacities %v after the release, expected %v", got, full)
	}
}

// Test that claims on HP devices take from each punit at most its room.
func TestDRAHPClaimRoom(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hp       []int
		devices  []string // a result on each device
		cpus     string   // the CPUs of each result
		fail     bool
		sockets  []int // the claimed CPUs in each socket
		roomLeft []int
	}{
		{"claim within the room", []int{3, 3}, []string{"cpudevsocket000hp"}, "3", false, []int{3, 0}, []int{0, 3}},
		{"claim larger than the room", []int{1, 3}, []string{"cpudevnuma000hp"}, "2", true, nil, []int{1, 3}},
		{"machine claim over two punits", []int{1, 3}, []string{"cpudevmachinehp"}, "4", false, []int{1, 3}, []int{0, 0}},
		{"two results larger than the room", []int{3, 3}, []string{"cpudevnuma000hp", "cpudevnuma001hp"}, "2", true,
			nil, []int{3, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := draTestHPPolicy(t, tc.hp...)
			var results []resourceapi.DeviceRequestAllocationResult
			for i, device := range tc.devices {
				r := draTestDeviceResult(device, tc.cpus)
				r.Request = fmt.Sprintf("cpus%d", i)
				results = append(results, r)
			}
			_, err := p.AllocateClaim(draTestClaim("a"), results)
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "HP room") {
					t.Errorf("got error %v, expected a failure for the HP room", err)
				}
				if len(p.allocations.claims) != 0 {
					t.Errorf("refused claim is allocated")
				}
			} else {
				if err != nil {
					t.Fatalf("failed to allocate claim: %v", err)
				}
				cpus := p.allocations.claims["a"].cpus()
				var sockets []int
				for _, id := range p.sys.PackageIDs() {
					sockets = append(sockets, cpus.Intersection(p.sys.Package(id).CPUSet()).Size())
				}
				if !slices.Equal(sockets, tc.sockets) {
					t.Errorf("claim holds CPUs %s, %v in the sockets, expected %v", cpus, sockets, tc.sockets)
				}
			}
			if got := draTestHPRoom(p); !slices.Equal(got, tc.roomLeft) {
				t.Errorf("HP room left %v, expected %v", got, tc.roomLeft)
			}
		})
	}
}

// Test that an HP claim and an ordinary claim on one NUMA node get disjoint
// CPUs. Also test that the devices count the HP claim.
func TestDRAHPAndCPUClaims(t *testing.T) {
	p, owner := draTestHPPolicy(t, 3, 3)
	before := draDeviceSummary(owner.devices)

	if _, err := p.AllocateClaim(draTestClaim("hp"), []resourceapi.DeviceRequestAllocationResult{
		draTestDeviceResult("cpudevnuma000hp", "2"),
	}); err != nil {
		t.Fatalf("failed to allocate HP claim: %v", err)
	}
	after := draDeviceSummary(owner.devices)
	for _, name := range []string{"cpudevnuma000", "cpudevsocket000"} {
		if got, expected := after[name].cpus, before[name].cpus-2; got != expected {
			t.Errorf("%s has capacity %d after the HP claim, expected %d", name, got, expected)
		}
	}
	expected := map[string]int64{
		"cpudevnuma000hp": 3, "cpudevnuma001hp": 1, "cpudevsocket000hp": 1,
		"cpudevnuma002hp": 3, "cpudevnuma003hp": 3, "cpudevsocket001hp": 3,
		"cpudevmachinehp": 4,
	}
	if got := draTestHPCapacities(owner.devices); !reflect.DeepEqual(got, expected) {
		t.Errorf("published HP capacities %v after the HP claim, expected %v", got, expected)
	}

	if _, err := p.AllocateClaim(draTestClaim("cpu"), []resourceapi.DeviceRequestAllocationResult{
		draTestResult(0, "2"),
	}); err != nil {
		t.Fatalf("failed to allocate ordinary claim: %v", err)
	}
	hp, cpu := p.allocations.claims["hp"].cpus(), p.allocations.claims["cpu"].cpus()
	if !hp.Intersection(cpu).IsEmpty() || !hp.Union(cpu).Equals(p.sys.Node(0).CPUSet()) {
		t.Errorf("HP claim holds CPUs %s and ordinary claim %s, expected them to split NUMA node 0", hp, cpu)
	}
	if got := draTestHPClos(t); !got.Equals(hp) {
		t.Errorf("CPUs %s are on the HP CLOS, expected the CPUs %s of the HP claim", got, hp)
	}
}

// Test that a config with a CPU class for a result on an HP device fails the
// prepare.
func TestDRAHPClaimCPUClassRefused(t *testing.T) {
	p, _ := draTestHPPolicy(t, 3, 3)
	_, err := p.AllocateClaim(
		draTestClaimWithConfigs("a", draTestCPUClass(resourceapi.AllocationConfigSourceClaim, "lp-cls")),
		[]resourceapi.DeviceRequestAllocationResult{draTestDeviceResult("cpudevnuma000hp", "2")},
	)
	if err == nil || !strings.Contains(err.Error(), "HP device") {
		t.Errorf("got error %v, expected a failure for the CPU class on an HP device", err)
	}
	if len(p.allocations.claims) != 0 {
		t.Errorf("refused claim is allocated")
	}
}

// draTestSocketCPUs returns how many of the CPUs are in each socket.
func draTestSocketCPUs(p *policy, cpus cpuset.CPUSet) []int {
	var sockets []int
	for _, id := range p.sys.PackageIDs() {
		sockets = append(sockets, cpus.Intersection(p.sys.Package(id).CPUSet()).Size())
	}
	return sockets
}

// Test that a NUMA claim moves a socket HP claim to new CPUs on the HP CLOS.
// The CPUs that the HP claim gives up leave the HP CLOS.
func TestMoveHPClaim(t *testing.T) {
	p, _ := draTestHPPolicy(t, 3, 3)
	a := allocateClaim(t, p, "a", draTestDeviceResult("cpudevsocket000hp", "2"))
	busy := p.sys.CPU(idset.ID(a.List()[0])).NodeID()
	other := 1 - busy
	if !a.IsSubsetOf(p.sys.Node(busy).CPUSet()) {
		t.Fatalf("claim a got CPUs %s, expected CPUs of one NUMA node", a)
	}

	b := allocateClaim(t, p, "b", draTestResult(int(busy), "4"))
	moved := p.allocations.claims["a"].ExclusiveCPUs()
	if moved.Size() != 2 || !moved.IsSubsetOf(p.sys.Node(other).CPUSet()) {
		t.Errorf("claim a holds CPUs %s, expected 2 CPUs of NUMA node %d", moved, other)
	}
	if !b.Equals(p.sys.Node(busy).CPUSet()) {
		t.Errorf("claim b holds CPUs %s, expected NUMA node %d", b, busy)
	}
	if got := draTestHPClos(t); !got.Equals(moved) {
		t.Errorf("CPUs %s are on the HP CLOS, expected the moved CPUs %s of claim a", got, moved)
	}
	if got, expected := draTestHPRoom(p), []int{1, 3}; !slices.Equal(got, expected) {
		t.Errorf("HP room left %v, expected %v", got, expected)
	}
}

// Test that a moved HP claim gets new CPUs only within the HP room. The new
// claim may take HP CPUs before the move. These CPUs count against the room.
func TestMoveHPClaimRoom(t *testing.T) {
	for _, tc := range []struct {
		name     string
		results  []resourceapi.DeviceRequestAllocationResult // claim b's results
		fail     bool
		sockets  []int // claim a's CPUs in each socket
		roomLeft []int
	}{
		{"move within the room", []resourceapi.DeviceRequestAllocationResult{
			draTestSocketResult(0, "6"),
		}, false, []int{2, 1}, []int{1, 0}},
		{"move past the room", []resourceapi.DeviceRequestAllocationResult{
			draTestSocketResult(0, "7"),
		}, true, []int{3, 0}, []int{0, 1}},
		{"room taken by the moving claim", []resourceapi.DeviceRequestAllocationResult{
			draTestDeviceResult("cpudevnuma002hp", "1"),
			draTestSocketResult(0, "6"),
		}, true, []int{3, 0}, []int{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := draTestHPPolicy(t, 3, 1)
			a := allocateClaim(t, p, "a", draTestDeviceResult("cpudevmachinehp", "3"))
			if got, expected := draTestSocketCPUs(p, a), []int{3, 0}; !slices.Equal(got, expected) {
				t.Fatalf("claim a got CPUs %s, %v in the sockets, expected %v", a, got, expected)
			}

			for i := range tc.results {
				tc.results[i].Request = fmt.Sprintf("cpus%d", i)
			}
			_, err := p.AllocateClaim(draTestClaim("b"), tc.results)
			if tc.fail && err == nil {
				t.Errorf("claim b allocated, expected a failure")
			}
			if !tc.fail && err != nil {
				t.Errorf("failed to allocate claim b: %v", err)
			}
			a = p.allocations.claims["a"].ExclusiveCPUs()
			if got := draTestSocketCPUs(p, a); !slices.Equal(got, tc.sockets) {
				t.Errorf("claim a holds CPUs %s, %v in the sockets, expected %v", a, got, tc.sockets)
			}
			if got := draTestHPClos(t); !got.Equals(a) {
				t.Errorf("CPUs %s are on the HP CLOS, expected the CPUs %s of claim a", got, a)
			}
			if got := draTestHPRoom(p); !slices.Equal(got, tc.roomLeft) {
				t.Errorf("HP room left %v, expected %v", got, tc.roomLeft)
			}
		})
	}
}

// Test that a reconfiguration sets the HP class again on an HP claim's CPUs.
// The new configuration keeps the HP class.
func TestReconfigureKeepsHPClaim(t *testing.T) {
	p, _ := draTestHPPolicy(t, 3, 3)
	result := draTestDeviceResult("cpudevnuma000hp", "2")
	a := allocateClaim(t, p, "a", result)

	cfg := p.cfg.DeepCopy()
	cfg.ColocatePods = true
	if err := p.Reconfigure(cfg); err != nil {
		t.Fatalf("failed to reconfigure policy: %v", err)
	}
	if got := draTestHPClos(t); !got.Equals(a) {
		t.Errorf("CPUs %s are on the HP CLOS after a reconfiguration, expected the CPUs %s of claim a", got, a)
	}
	if got, expected := draTestHPRoom(p), []int{1, 3}; !slices.Equal(got, expected) {
		t.Errorf("HP room left %v after a reconfiguration, expected %v", got, expected)
	}
	// The claim kept its class. So preparing it again succeeds.
	if again := allocateClaim(t, p, "a", result); !again.Equals(a) {
		t.Errorf("claim a has CPUs %s after a reconfiguration, expected %s", again, a)
	}
}

// Test that a restart sets the HP class again on a saved HP claim's CPUs.
func TestRestoreHPClaim(t *testing.T) {
	sys, cfg := draTestHPSystem(t, 3, 3)
	dir := t.TempDir()
	p, err := draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to set up policy: %v", err)
	}
	a := allocateClaim(t, p, "a", draTestDeviceResult("cpudevnuma000hp", "2"))

	p, err = draRestart(t, dir, sys, cfg)
	if err != nil {
		t.Fatalf("failed to restart policy: %v", err)
	}
	if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
		t.Errorf("claim a has CPUs %s after a restart, expected %s", got, a)
	}
	if got := draTestHPClos(t); !got.Equals(a) {
		t.Errorf("CPUs %s are on the HP CLOS after a restart, expected the CPUs %s of claim a", got, a)
	}
	if got, expected := draTestHPRoom(p), []int{1, 3}; !slices.Equal(got, expected) {
		t.Errorf("HP room left %v after a restart, expected %v", got, expected)
	}
}

// draTestLoseHPClass returns a copy of cfg with the HP class renamed, removed
// or without pctPriority high.
func draTestLoseHPClass(cfg *cfgapi.Config, how string) *cfgapi.Config {
	cfg = cfg.DeepCopy()
	i := slices.IndexFunc(cfg.CPUClasses, func(cc *cfgapi.CPUClass) bool { return cc.Name == draTestHPClass })
	switch how {
	case "renamed":
		cfg.CPUClasses[i].Name = "hp-new"
	case "removed":
		cfg.CPUClasses = slices.Delete(cfg.CPUClasses, i, i+1)
	case "not high":
		cfg.CPUClasses[i].PctPriority = ""
	}
	return cfg
}

// Test that a reconfiguration fails when it renames or removes an HP claim's
// class. It also fails when the class loses pctPriority high. The old
// configuration stays. The claim's CPUs stay on the HP CLOS.
func TestReconfigureRefusesHeldHPClass(t *testing.T) {
	for _, how := range []string{"renamed", "removed", "not high"} {
		t.Run(how, func(t *testing.T) {
			p, _ := draTestHPPolicy(t, 3, 3)
			result := draTestDeviceResult("cpudevnuma000hp", "2")
			a := allocateClaim(t, p, "a", result)

			err := p.Reconfigure(draTestLoseHPClass(p.cfg, how))
			if err == nil || !strings.Contains(err.Error(), "DRA claim a holds a CPU class") {
				t.Fatalf("got error %v, expected one naming claim a", err)
			}
			if p.hpClass != draTestHPClass {
				t.Errorf("HP class %q after a refused reconfiguration, expected %q", p.hpClass, draTestHPClass)
			}
			if got := draTestHPClos(t); !got.Equals(a) {
				t.Errorf("CPUs %s are on the HP CLOS after a refused reconfiguration, expected the CPUs %s of claim a", got, a)
			}
			if again := allocateClaim(t, p, "a", result); !again.Equals(a) {
				t.Errorf("claim a has CPUs %s after a refused reconfiguration, expected %s", again, a)
			}
		})
	}
}

// Test that a restart fails when its configuration renames or removes a saved
// HP claim's class. It also fails when the class loses pctPriority high. The
// saved claim stays. A restart with the old configuration restores it on the
// HP CLOS.
func TestRestoreRefusesHeldHPClass(t *testing.T) {
	for _, how := range []string{"renamed", "removed", "not high"} {
		t.Run(how, func(t *testing.T) {
			sys, cfg := draTestHPSystem(t, 3, 3)
			dir := t.TempDir()
			p, err := draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to set up policy: %v", err)
			}
			a := allocateClaim(t, p, "a", draTestDeviceResult("cpudevnuma000hp", "2"))

			_, err = draRestart(t, dir, sys, draTestLoseHPClass(cfg, how))
			if err == nil || !strings.Contains(err.Error(), "DRA claim a holds a CPU class") {
				t.Fatalf("got error %v, expected one naming claim a", err)
			}

			p, err = draRestart(t, dir, sys, cfg)
			if err != nil {
				t.Fatalf("failed to restart policy with the old configuration: %v", err)
			}
			if got := p.allocations.claims["a"].ExclusiveCPUs(); !got.Equals(a) {
				t.Errorf("claim a has CPUs %s after a restart, expected %s", got, a)
			}
			if got := draTestHPClos(t); !got.Equals(a) {
				t.Errorf("CPUs %s are on the HP CLOS after a restart, expected the CPUs %s of claim a", got, a)
			}
		})
	}
}

// Test that a restart moves a saved HP claim only within the HP room. The
// claim has lost its CPUs.
func TestRestoreClaimsMoveHPClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		hp   []int
		fail bool
	}{
		{"room for the claim", []int{3, 3}, false},
		{"no room for the claim", []int{1, 3}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := draTestHPPolicy(t, tc.hp...)
			saved := &claim{results: []cpuset.CPUSet{cpuset.New(0, 1)}, devices: []string{"cpudevnuma000hp"},
				classes: []string{draTestHPClass}}
			err := p.moveClaim("a", saved, fmt.Errorf("lost"))
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "HP room") {
					t.Errorf("got error %v, expected a failure for the HP room", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("failed to move claim a: %v", err)
			}
			a := p.allocations.claims["a"].ExclusiveCPUs()
			if a.Size() != 2 || !a.IsSubsetOf(p.sys.Node(0).CPUSet()) {
				t.Errorf("claim a holds CPUs %s, expected 2 CPUs of NUMA node 0", a)
			}
			if got := draTestHPClos(t); !got.Equals(a) {
				t.Errorf("CPUs %s are on the HP CLOS, expected the CPUs %s of claim a", got, a)
			}
		})
	}
}
