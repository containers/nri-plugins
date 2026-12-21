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

// We publish each group of CPUs of the topology as a DRA device: the machine,
// each socket and each NUMA node. Its capacity is the number of CPUs we can
// give out from that group. A claim requests a number of CPUs from one device.
//
// We allocate the CPUs of a claim as a grant, the same way as for a
// container. The grant has only exclusive CPUs: no shared part and no
// memory. Like other grants, it is accounted, kept across a reconfiguration
// and saved to the cache. The claimed CPUs leave the free supply, so the
// policy does not hand them out again. A claim is not bound to its CPUs:
// when a claim on a smaller device inside its device needs them, it moves to
// other CPUs of its device, and the containers holding it move with it.
// Claims on larger devices holding these other CPUs move out of its device
// first.
// A container holding claims runs on their CPUs, and also on its own CPUs
// if it has a CPU request. A container naming only some requests of a claim
// runs on the CPUs of those requests.
//
// When PCT runs in managed mode with a class with pctPriority high, each CPU
// device has an HP device next to it, with the same CPUs. PCT keeps the top
// turbo frequency for a limited number of HP CPUs in each punit, a package or
// a die. So the capacity of an HP device sums, over its punits, the smaller
// of its free CPUs in the punit and the HP room left there. A claim on an HP
// device gets the HP class. From each punit, it gets at most as many CPUs as
// the room left there. A moved HP claim gets its new CPUs within the room too.
//
// We also publish memory devices for each NUMA node with memory, each socket
// and the machine. A memory device has one memory type only. A socket or the
// machine with several memory types gets a device for each type. The
// capacity is the free memory that libmem has on the nodes of the device.
//
// The policy reserves memory in libmem for each claim result on a memory
// device. The size is the memory capacity that the result consumed. This
// happens after the claim gets its CPUs. The bytes come from the smallest node
// group in the device with enough free memory. The libmem request has the
// reservation priority. So libmem never moves it. A container that does not
// fit next to the claim gets a wider memory zone. A claim keeps its memory
// nodes. It keeps them across a restart too. The capacity of a device also
// counts the memory of its own claims. The scheduler subtracts
// these claims itself.
//
// A claim or its device class may set a memory policy for the containers
// holding the claim, in a TopologyAwareClaimConfig. The config may also set a
// CPU class for the claimed CPUs. A config applies to the results of the
// requests it names. A config naming no requests applies to all results.
//
// A config may also set an IRQ affinity. It steers IRQs to or away from a
// result's CPUs, as the irq-affinity annotation does for a container's
// exclusive CPUs. It applies from the claim's prepare to its release.

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
	specs "tags.cncf.io/container-device-interface/specs-go"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/irq"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/cpuclass"
	"github.com/containers/nri-plugins/pkg/resmgr/dra"
	libmem "github.com/containers/nri-plugins/pkg/resmgr/lib/memory"
	system "github.com/containers/nri-plugins/pkg/sysfs"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
	idset "github.com/intel/goresctrl/pkg/utils"
)

const (
	// draMachineDevice is the name of the device which publishes the machine.
	draMachineDevice = "cpudevmachine"
	// draSocketDeviceFormat names a device after the socket it publishes.
	draSocketDeviceFormat = "cpudevsocket%03d"
	// draNUMADeviceFormat names a device after the NUMA node it publishes.
	draNUMADeviceFormat = "cpudevnuma%03d"
	// draHPSuffix names an HP device after its CPU device.
	draHPSuffix = "hp"
	// draMemMachineDevice names the device that publishes the machine DRAM.
	// A device with another memory type adds the type to the name.
	draMemMachineDevice = "memdevmachine"
	// draMemSocketDeviceFormat names a memory device after its socket.
	draMemSocketDeviceFormat = "memdevsocket%03d"
	// draMemNUMADeviceFormat names a memory device after its NUMA node.
	draMemNUMADeviceFormat = "memdevnuma%03d"
	// draCapacityCPU is the number of CPUs a claim consumes of a device.
	draCapacityCPU resourceapi.QualifiedName = "cpu"
	// draCapacityMemory is the memory a claim consumes of a device, in bytes.
	draCapacityMemory resourceapi.QualifiedName = "memory"
	// draAttrMemoryType is the memory type of a device.
	draAttrMemoryType resourceapi.QualifiedName = "memoryType"
	// draAttrSocketID is the socket the CPUs of a device belong to.
	draAttrSocketID resourceapi.QualifiedName = "socketID"
	// draAttrSMTEnabled tells whether the CPUs have SMT enabled.
	draAttrSMTEnabled resourceapi.QualifiedName = "smtEnabled"
	// draAttrLevel is the level of the topology a device publishes. The
	// name has no domain. It is in the domain of our driver.
	draAttrLevel resourceapi.QualifiedName = "level"
	// draAttrNumCPUs is the number of CPUs of a device, used or not.
	draAttrNumCPUs resourceapi.QualifiedName = "numCPUs"
	// draAttrCPUClasses lists the CPU classes a claim may use. The name has
	// no domain. It is in the domain of our driver.
	draAttrCPUClasses resourceapi.QualifiedName = "cpuClasses"
	// draAttrPctPriority is "high" on HP devices. The name has no domain. It
	// is in the domain of our driver.
	draAttrPctPriority resourceapi.QualifiedName = "pctPriority"
	// The levels of our devices.
	draLevelMachine  = "machine"
	draLevelSocket   = "socket"
	draLevelNUMANode = "numanode"
	// draConfigAPIVersion and draConfigKind identify our claim configs.
	draConfigAPIVersion = "config.nri/v1alpha1"
	draConfigKind       = "TopologyAwareClaimConfig"
)

// draDriverName is the name of our DRA driver.
var draDriverName = dra.DriverName(PolicyName)

// claim is a DRA claim we allocated. It has a grant with all of its CPUs. For
// each allocation result, in result order, it has the CPUs, the device, the
// memory, the memory policy, the CPU class and the IRQ affinity. memory is nil
// if no result is on a memory device. mpols is nil if no result has a memory
// policy. classes is nil if no result has a CPU class. irqs is nil if no result
// has an IRQ affinity. moves are the claims allocating it moved to other CPUs,
// by UID. They are not saved.
type claim struct {
	Grant
	results []cpuset.CPUSet
	devices []string
	memory  []claimMemory
	mpols   []*cfgapi.MemoryPolicy
	classes []string
	irqs    []*IrqAffinity
	moves   map[string]claimMove
}

// claimMemory is the memory a claim result holds. It has the size in bytes
// and the nodes libmem gave it. A result on a CPU device has no memory.
type claimMemory struct {
	Zone libmem.NodeMask
	Size int64
}

// memorySize returns the bytes the claim result i holds.
func (c *claim) memorySize(i int) int64 {
	if i >= len(c.memory) {
		return 0
	}
	return c.memory[i].Size
}

// cpus returns the CPUs of the claim's results.
func (c *claim) cpus() cpuset.CPUSet {
	cpus := cpuset.New()
	for _, held := range c.results {
		cpus = cpus.Union(held)
	}
	return cpus
}

// movedFrom returns the claims that the allocation of c moved, by UID. Each
// claim is as it was before the move.
func (c *claim) movedFrom() map[string]*claim {
	from := map[string]*claim{}
	for uid, m := range c.moves {
		from[uid] = m.from
	}
	return from
}

// claimMove is a claim moved to other CPUs, as it was before and after the
// move.
type claimMove struct {
	from, to *claim
}

// draGroup is a topology group that we publish as a DRA device. It has the
// device name, the level and the ID attributes of the level.
type draGroup struct {
	name  string
	level string
	ids   map[resourceapi.QualifiedName]int64
}

// draCPUGroup is a group of CPUs which we publish as a CPU device.
type draCPUGroup struct {
	draGroup
	cpus cpuset.CPUSet
}

// draMemGroup is a group of NUMA nodes with one memory type. We publish it
// as a memory device.
type draMemGroup struct {
	draGroup
	nodes   libmem.NodeMask
	memType libmem.Type
}

// draCPUGroups returns the NUMA nodes with CPUs, the sockets and the machine.
// A node without CPUs has no CPU device. It can also be in no socket.
func draCPUGroups(sys system.System) []draCPUGroup {
	var groups []draCPUGroup
	for _, id := range sys.FilterNodes(sys.NodeIDs(), system.NodeHasLocalCPUs).SortedMembers() {
		groups = append(groups, draCPUGroup{
			draGroup: draGroup{
				name:  fmt.Sprintf(draNUMADeviceFormat, id),
				level: draLevelNUMANode,
				ids: map[resourceapi.QualifiedName]int64{
					deviceattribute.StandardDeviceAttributeNUMANode: int64(id),
					draAttrSocketID: int64(sys.Node(id).PackageID()),
				},
			},
			cpus: sys.Node(id).CPUSet(),
		})
	}
	for _, id := range sys.PackageIDs() {
		groups = append(groups, draCPUGroup{
			draGroup: draGroup{
				name:  fmt.Sprintf(draSocketDeviceFormat, id),
				level: draLevelSocket,
				ids:   map[resourceapi.QualifiedName]int64{draAttrSocketID: int64(id)},
			},
			cpus: sys.Package(id).CPUSet(),
		})
	}
	return append(groups, draCPUGroup{
		draGroup: draGroup{name: draMachineDevice, level: draLevelMachine},
		cpus:     sys.CPUSet(),
	})
}

// draMemGroups returns a group for each NUMA node with memory. It also
// returns a group for each memory type in each socket and in the machine.
// Each group has a node with normal memory.
func draMemGroups(sys system.System) []draMemGroup {
	memNodes := sys.FilterNodes(sys.NodeIDs(), system.NodeHasMemory)
	// libmem fails a request on nodes with only movable memory. Or it adds
	// other nodes to the request. So a group needs a node with normal memory.
	normal := libmem.NewNodeMask()
	for _, id := range memNodes.SortedMembers() {
		if sys.Node(id).HasNormalMemory() {
			normal = normal.Set(id)
		}
	}
	// ofType returns the nodes in ids that have memory type t.
	ofType := func(ids []idset.ID, t libmem.Type) libmem.NodeMask {
		nodes := libmem.NewNodeMask()
		for _, id := range ids {
			if memNodes.Has(id) && libmem.TypeForSysfs(sys.Node(id).GetMemoryType()) == t {
				nodes = nodes.Set(id)
			}
		}
		return nodes
	}
	// A DRAM device has the plain name. A device with another memory type
	// adds the type to the name.
	types := []libmem.Type{libmem.TypeDRAM, libmem.TypePMEM, libmem.TypeHBM}
	suffix := func(t libmem.Type) string {
		if t == libmem.TypeDRAM {
			return ""
		}
		return strings.ToLower(t.String())
	}

	var groups []draMemGroup
	for _, id := range normal.Slice() {
		node := sys.Node(id)
		ids := map[resourceapi.QualifiedName]int64{deviceattribute.StandardDeviceAttributeNUMANode: int64(id)}
		if socket, ok := draNodeSocket(sys, id); ok {
			ids[draAttrSocketID] = int64(socket)
		} else {
			log.Infof("NUMA node %d is in no socket", id)
		}
		groups = append(groups, draMemGroup{
			draGroup: draGroup{name: fmt.Sprintf(draMemNUMADeviceFormat, id), level: draLevelNUMANode, ids: ids},
			nodes:    libmem.NewNodeMask(id),
			memType:  libmem.TypeForSysfs(node.GetMemoryType()),
		})
	}
	for _, id := range sys.PackageIDs() {
		for _, t := range types {
			if nodes := ofType(draSocketNodes(sys, id), t); nodes.And(normal) != 0 {
				groups = append(groups, draMemGroup{
					draGroup: draGroup{
						name:  fmt.Sprintf(draMemSocketDeviceFormat, id) + suffix(t),
						level: draLevelSocket,
						ids:   map[resourceapi.QualifiedName]int64{draAttrSocketID: int64(id)},
					},
					nodes:   nodes,
					memType: t,
				})
			}
		}
	}
	for _, t := range types {
		if nodes := ofType(memNodes.SortedMembers(), t); nodes.And(normal) != 0 {
			groups = append(groups, draMemGroup{
				draGroup: draGroup{name: draMemMachineDevice + suffix(t), level: draLevelMachine},
				nodes:    nodes,
				memType:  t,
			})
		}
	}
	return groups
}

// draSocketNodes returns the nodes in the socket. They include the nodes
// without CPUs that draNodeSocket puts in the socket.
func draSocketNodes(sys system.System, socket idset.ID) []idset.ID {
	return slices.DeleteFunc(sys.NodeIDs(), func(id idset.ID) bool {
		s, ok := draNodeSocket(sys, id)
		return !ok || s != socket
	})
}

// draNodeSocket returns the socket of the node, or false if the node is in no
// socket. A node without CPUs is in the socket of its closest DRAM node with
// CPUs. If these closest nodes are in several sockets, the node is in none.
func draNodeSocket(sys system.System, id idset.ID) (idset.ID, bool) {
	if node := sys.Node(id); !node.CPUSet().IsEmpty() {
		return node.PackageID(), true
	}
	closest, _ := sys.ClosestNodes(id, system.NodeOfDRAMType, system.NodeHasLocalCPUs)
	if len(closest) == 0 {
		return 0, false
	}
	sockets := idset.NewIDSet()
	for _, cid := range closest[0].Members() {
		sockets.Add(sys.Node(cid).PackageID())
	}
	if sockets.Size() != 1 {
		return 0, false
	}
	return sockets.Members()[0], true
}

// draDevices returns a device for each CPU group with CPUs for claims, and
// an HP device for each CPU group with HP room for claims. It also returns a
// device for each memory group with memory for claims.
func (p *policy) draDevices() []resourceapi.Device {
	var devices []resourceapi.Device
	rooms := p.cpuClasses.PctHpRoom()
	for _, group := range p.cpuGroups {
		if d, ok := p.draCPUDevice(group); ok {
			devices = append(devices, d)
		}
		if d, ok := p.draHPDevice(group, rooms); ok {
			devices = append(devices, d)
		}
	}
	for _, group := range p.memGroups {
		if d, ok := p.draMemDevice(group); ok {
			devices = append(devices, d)
		}
	}
	return devices
}

// draAttributes returns the level and ID attributes of the group. They
// include the PCIe roots of each socket for which has returns true.
func (p *policy) draAttributes(group draGroup, has func(system.CPUPackage) bool) map[resourceapi.QualifiedName]resourceapi.DeviceAttribute {
	attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		draAttrLevel: {StringValue: ptr.To(group.level)},
	}
	for attr, id := range group.ids {
		attrs[attr] = resourceapi.DeviceAttribute{IntValue: ptr.To(id)}
	}
	var roots []string
	for _, id := range p.sys.PackageIDs() {
		if pkg := p.sys.Package(id); has(pkg) {
			roots = append(roots, pkg.PCIeRoots()...)
		}
	}
	if len(roots) > 0 && p.options.Owner.DRAListAttributesSupported() {
		// A root with CPUs of several sockets is a root of each of them.
		slices.Sort(roots)
		attrs[deviceattribute.StandardDeviceAttributePCIeRoot] = resourceapi.DeviceAttribute{
			StringValues: slices.Compact(roots),
		}
	}
	return attrs
}

// draCPUDevice returns the device of the CPU group, or false if it has no
// CPUs for claims.
func (p *policy) draCPUDevice(group draCPUGroup) (resourceapi.Device, bool) {
	cpus, _ := p.draDeviceCPUs(group.name)
	if cpus.IsEmpty() {
		return resourceapi.Device{}, false
	}
	capacity := p.draCapacity(group.name, cpus)
	if capacity == 0 {
		return resourceapi.Device{}, false
	}
	attrs := p.draCPUAttributes(group.draGroup, cpus, draCPUClasses(opt.CPUClasses))
	return newCPUDevice(group.name, capacity, attrs), true
}

// draHPDevice returns the HP device of the CPU group, or false if we publish
// no HP devices or it has no CPUs for claims. rooms is the HP room left in
// each punit.
func (p *policy) draHPDevice(group draCPUGroup, rooms []cpuclass.HpRoom) (resourceapi.Device, bool) {
	if p.hpClass == "" {
		return resourceapi.Device{}, false
	}
	cpus, _ := p.draDeviceCPUs(group.name)
	if cpus.IsEmpty() {
		return resourceapi.Device{}, false
	}
	hp := group.draGroup
	hp.name += draHPSuffix
	capacity := p.draHPCapacity(hp.name, cpus, rooms)
	if capacity == 0 {
		return resourceapi.Device{}, false
	}
	return newCPUDevice(hp.name, capacity, p.draHPAttributes(hp, cpus, p.hpClass)), true
}

// draHPAttributes returns the attributes of an HP device with the given CPUs
// and the HP class.
func (p *policy) draHPAttributes(group draGroup, cpus cpuset.CPUSet, class string) map[resourceapi.QualifiedName]resourceapi.DeviceAttribute {
	attrs := p.draCPUAttributes(group, cpus, []string{class})
	attrs[draAttrPctPriority] = resourceapi.DeviceAttribute{StringValue: ptr.To("high")}
	return attrs
}

// draHPCapacity returns the number of CPUs among cpus of an HP device which
// claims hold or could get now. In each punit, it is the smaller of the free
// CPUs and the HP room left. The room counts the HP CPUs of the device's own
// claims, as the free CPUs do.
func (p *policy) draHPCapacity(device string, cpus cpuset.CPUSet, rooms []cpuclass.HpRoom) int {
	capacity := func(cpus cpuset.CPUSet) int { return p.draCapacity(device, cpus) }
	return p.sumPerPool(cpus, rooms, func(part cpuset.CPUSet, room cpuclass.HpRoom) int {
		left := room.Left
		for _, c := range p.allocations.claims {
			for i, held := range c.results {
				if i < len(c.devices) && c.devices[i] == device {
					left += held.Intersection(room.CPUs).Size()
				}
			}
		}
		return min(capacity(part), left)
	}, capacity)
}

// hpFree returns how many CPUs among cpus an HP request can get now, none of
// them in taken. In each punit, it is the smaller of the free CPUs and the HP
// room left in rooms.
func (p *policy) hpFree(cpus, taken cpuset.CPUSet, rooms []cpuclass.HpRoom) int {
	free := func(cpus cpuset.CPUSet) int { return p.availableCPUs(cpus, taken).Size() }
	return p.sumPerPool(cpus, rooms, func(part cpuset.CPUSet, room cpuclass.HpRoom) int {
		return min(free(part), room.Left)
	}, free)
}

// sumPerPool adds up perPunit for the part of cpus in each punit. The punits
// in a pool share the free CPUs of the pool. So perPool caps the sum for the
// punits in each pool.
func (p *policy) sumPerPool(cpus cpuset.CPUSet, rooms []cpuclass.HpRoom,
	perPunit func(cpuset.CPUSet, cpuclass.HpRoom) int, perPool func(cpuset.CPUSet) int) int {
	// SST discovery can skip a package. Its CPUs are in no punit. So they
	// have no HP room.
	cpus = cpus.Intersection(roomCPUs(rooms))
	if cpus.IsEmpty() {
		return 0
	}
	if countRooms(cpus, rooms) == 1 {
		i := slices.IndexFunc(rooms, func(room cpuclass.HpRoom) bool { return !cpus.Intersection(room.CPUs).IsEmpty() })
		return perPunit(cpus, rooms[i])
	}

	// A child pool with CPUs of several punits holds these punits whole. So
	// its CPUs count once, in its own sum. The other CPUs count per punit.
	total, rest := 0, cpus
	for _, child := range p.poolForCPUs(cpus).Children() {
		part := cpus.Intersection(grantableCPUs(child.GetSupply()))
		if countRooms(part, rooms) > 1 {
			total += p.sumPerPool(part, rooms, perPunit, perPool)
			rest = rest.Difference(part)
		}
	}
	for _, room := range rooms {
		if part := rest.Intersection(room.CPUs); !part.IsEmpty() {
			total += perPunit(part, room)
		}
	}
	return min(total, perPool(cpus))
}

// countRooms returns the number of punits in rooms with some of the CPUs.
func countRooms(cpus cpuset.CPUSet, rooms []cpuclass.HpRoom) int {
	n := 0
	for _, room := range rooms {
		if !cpus.Intersection(room.CPUs).IsEmpty() {
			n++
		}
	}
	return n
}

// roomCPUs returns the CPUs of the punits in rooms.
func roomCPUs(rooms []cpuclass.HpRoom) cpuset.CPUSet {
	cpus := cpuset.New()
	for _, room := range rooms {
		cpus = cpus.Union(room.CPUs)
	}
	return cpus
}

// newCPUDevice returns a CPU or HP device with the attributes and the
// capacity.
func newCPUDevice(name string, capacity int, attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) resourceapi.Device {
	return resourceapi.Device{
		Name:                     name,
		AllowMultipleAllocations: ptr.To(true),
		Attributes:               attrs,
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			draCapacityCPU: draWholeCapacity(int64(capacity), *resource.NewQuantity(1, resource.DecimalSI)),
		},
		NodeAllocatableResources: map[v1.ResourceName]resourceapi.NodeAllocatableResource{
			v1.ResourceCPU: {
				Mapping: &resourceapi.NodeAllocatableMapping{
					CapacityKey:        ptr.To(draCapacityCPU),
					CapacityMultiplier: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		},
	}
}

// draCPUAttributes returns the attributes of a CPU device with the given CPUs
// and the CPU classes a claim may use.
func (p *policy) draCPUAttributes(group draGroup, cpus cpuset.CPUSet, classes []string) map[resourceapi.QualifiedName]resourceapi.DeviceAttribute {
	attrs := p.draAttributes(group, func(pkg system.CPUPackage) bool {
		return !pkg.CPUSet().Intersection(cpus).IsEmpty()
	})
	attrs[draAttrSMTEnabled] = resourceapi.DeviceAttribute{BoolValue: ptr.To(p.sys.MaxThreadCount() > 1)}
	attrs[draAttrNumCPUs] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(cpus.Size()))}
	if len(classes) > 0 && p.options.Owner.DRAListAttributesSupported() {
		attrs[draAttrCPUClasses] = resourceapi.DeviceAttribute{StringValues: classes}
	}
	return attrs
}

// checkDRAValues returns an error if a CPU or HP device would have more
// attribute values than the API server accepts with the CPU classes in
// classes. The API server would refuse the whole ResourceSlice, so the node
// would publish no device at all. The check counts the HP devices if classes
// has an HP class. PCT may not run in managed mode, but the check cannot know
// that before initialize().
func (p *policy) checkDRAValues(classes []*cfgapi.CPUClass) error {
	names := draCPUClasses(classes)
	hp := slices.IndexFunc(classes, isHPClass)
	if (len(names) == 0 && hp < 0) || !p.options.Owner.DRAEnabled() {
		return nil
	}
	for _, group := range p.cpuGroups {
		// A device has at most the CPUs of its group.
		if len(names) > 0 {
			attrs := p.draCPUAttributes(group.draGroup, group.cpus, names)
			if n := draValueCount(attrs); n > resourceapi.ResourceSliceMaxAttributeValuesPerDevice {
				return fmt.Errorf("CPU device %s would have %d attribute values with %d CPU classes for claims, but the API server accepts at most %d",
					group.name, n, len(names), resourceapi.ResourceSliceMaxAttributeValuesPerDevice)
			}
		}
		if hp >= 0 {
			hpGroup := group.draGroup
			hpGroup.name += draHPSuffix
			attrs := p.draHPAttributes(hpGroup, group.cpus, classes[hp].Name)
			if n := draValueCount(attrs); n > resourceapi.ResourceSliceMaxAttributeValuesPerDevice {
				return fmt.Errorf("HP device %s would have %d attribute values, but the API server accepts at most %d",
					hpGroup.name, n, resourceapi.ResourceSliceMaxAttributeValuesPerDevice)
			}
		}
	}
	return nil
}

// draValueCount returns the number of attribute values in attrs, counted as
// the API server counts them. Each item of a list is one value.
func draValueCount(attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) int {
	n := 0
	for _, a := range attrs {
		n += max(1, len(a.BoolValues)+len(a.IntValues)+len(a.StringValues)+len(a.VersionValues))
	}
	return n
}

// draCPUClasses returns the sorted names of the classes in classes that a
// claim may use.
func draCPUClasses(classes []*cfgapi.CPUClass) []string {
	var names []string
	for _, cc := range classes {
		if claimMayUseClass(cc) {
			names = append(names, cc.Name)
		}
	}
	slices.Sort(names)
	return names
}

// draMemDevice returns the device of the memory group, or false if the
// group has less than a mebibyte for claims. The capacity counts the free
// memory on the group nodes. It also counts the memory that claims on the
// device hold. The scheduler subtracts these claims from the capacity itself.
// The capacity is in whole mebibytes.
func (p *policy) draMemDevice(group draMemGroup) (resourceapi.Device, bool) {
	mib := resource.MustParse("1Mi")
	bytes := p.memAllocator.ZoneAvailable(group.nodes)
	for _, c := range p.allocations.claims {
		for i, device := range c.devices {
			if device == group.name {
				bytes += c.memorySize(i)
			}
		}
	}
	capacity := bytes / mib.Value()
	if capacity == 0 {
		return resourceapi.Device{}, false
	}

	attrs := p.draAttributes(group.draGroup, func(pkg system.CPUPackage) bool {
		return slices.ContainsFunc(draSocketNodes(p.sys, pkg.ID()), func(id idset.ID) bool { return group.nodes.Contains(id) })
	})
	attrs[draAttrMemoryType] = resourceapi.DeviceAttribute{StringValue: ptr.To(group.memType.String())}

	return resourceapi.Device{
		Name:                     group.name,
		AllowMultipleAllocations: ptr.To(true),
		Attributes:               attrs,
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			draCapacityMemory: draWholeCapacity(capacity, mib),
		},
		NodeAllocatableResources: map[v1.ResourceName]resourceapi.NodeAllocatableResource{
			v1.ResourceMemory: {
				Mapping: &resourceapi.NodeAllocatableMapping{
					CapacityKey:        ptr.To(draCapacityMemory),
					CapacityMultiplier: resource.NewQuantity(1, resource.DecimalSI),
				},
			},
		},
	}, true
}

// draCapacity returns the number of CPUs of a device which claims hold or could
// get now: the isolated and sharable CPUs, minus the reserved ones, minus the
// ones containers hold exclusively, minus the ones shared containers need,
// minus the ones of claims on smaller devices inside it.
func (p *policy) draCapacity(device string, cpus cpuset.CPUSet) int {
	// The scheduler subtracts what claims consume of the device from its
	// capacity, so the CPUs of its own claims are part of it. So are the CPUs
	// of claims on larger devices, as many as can move to other CPUs of their
	// device: those claims are not bound to the CPUs of this device.
	own, movable, hpMovable := 0, cpuset.New(), cpuset.New()
	larger, hpLarger, cpuHeld := map[string]int{}, map[string]int{}, map[string]cpuset.CPUSet{}
	for _, c := range p.allocations.claims {
		for i, held := range c.results {
			if i >= len(c.devices) {
				continue
			}
			if c.devices[i] == device {
				own += held.Intersection(cpus).Size()
			} else if p.largerDevice(c.devices[i], cpus) {
				larger[c.devices[i]] += held.Size()
				movable = movable.Union(held)
				if p.isHPDevice(c.devices[i]) {
					hpLarger[c.devices[i]] += held.Intersection(cpus).Size()
					hpMovable = hpMovable.Union(held.Intersection(cpus))
				} else {
					cpuHeld[c.devices[i]] = cpuHeld[c.devices[i]].Union(held)
				}
			}
		}
	}

	// A new claim can get the free CPUs of the device and the CPUs movable
	// claims hold in it. Each larger device must then hold the new claim, its
	// own claims and the claims of the larger devices inside it, in its free
	// CPUs and the CPUs of movable claims. Counting the free CPUs of the whole
	// larger device at once leaves the shared containers of its pools the
	// CPUs they need.
	//
	// HP claims on larger devices move off the device only within the HP
	// room outside it. Their CPUs on the device add to that room. The larger
	// devices are nested. So each larger HP device must hold, outside the
	// device, the HP CPUs that its claims and the claims of the larger HP
	// devices inside it have on the device. The CPUs that do not fit stay.
	// Claims on CPU devices with all CPUs of the larger HP device can move off
	// its HP room, also inside it. The check of their own device counts them.
	// So their CPUs count as free for the HP claims.
	base := p.availableCPUs(cpus, cpuset.New()).Size() + movable.Intersection(cpus).Size()
	n, needed, hpNeeded, stuck := base, 0, 0, 0
	var rooms []cpuclass.HpRoom
	if len(hpLarger) > 0 {
		rooms = p.hpRooms(cpuset.New(), hpMovable)
	}
	for _, name := range slices.SortedFunc(maps.Keys(larger), func(a, b string) int {
		aCPUs, _ := p.draDeviceCPUs(a)
		bCPUs, _ := p.draDeviceCPUs(b)
		return aCPUs.Size() - bCPUs.Size()
	}) {
		deviceCPUs, _ := p.draDeviceCPUs(name)
		needed += larger[name]
		free := p.availableCPUs(deviceCPUs, cpuset.New()).Size()
		n = min(n, free+movable.Intersection(deviceCPUs).Size()-needed)
		if hpLarger[name] > 0 {
			hpNeeded += hpLarger[name]
			away := cpuset.New()
			for d, held := range cpuHeld {
				if p.hasAllCPUs(d, deviceCPUs) {
					away = away.Union(held)
				}
			}
			free := func(part cpuset.CPUSet) int {
				return p.availableCPUs(part, cpuset.New()).Union(away.Intersection(part)).Size()
			}
			outside := p.sumPerPool(deviceCPUs.Difference(cpus), rooms, func(part cpuset.CPUSet, room cpuclass.HpRoom) int {
				return min(free(part), room.Left)
			}, free)
			stuck = max(stuck, hpNeeded-outside)
		}
	}
	return own + max(min(n, base-stuck), 0)
}

// publishDRADevices publishes our DRA devices if DRA is enabled, logging a
// failure.
func (p *policy) publishDRADevices() {
	if !p.options.Owner.DRAEnabled() {
		return
	}
	if err := p.options.Owner.PublishDRADevices(p.draDevices()); err != nil {
		log.Errorf("failed to publish DRA devices: %v", err)
	}
}

// draWholeCapacity returns a capacity of n units. Claims consume it in whole
// units. A claim that asks for no amount consumes one unit.
func draWholeCapacity(n int64, unit resource.Quantity) resourceapi.DeviceCapacity {
	one := &unit
	// Without a request policy a claim asking for no amount would consume
	// the whole device.
	policy := &resourceapi.CapacityRequestPolicy{
		Default:    one,
		ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: one},
	}
	// The API server rejects a step which does not fit in the capacity. With
	// one unit, the minimum alone leaves only one whole unit to ask for.
	if n > 1 {
		policy.ValidRange.Step = one
	}
	return resourceapi.DeviceCapacity{
		Value:         *resource.NewQuantity(n*unit.Value(), unit.Format),
		RequestPolicy: policy,
	}
}

func grantableCPUs(s Supply) cpuset.CPUSet {
	return s.IsolatedCPUs().Union(s.SharableCPUs()).Difference(s.ReservedCPUs())
}

// AllocateClaim allocates resources for a claim.
func (p *policy) AllocateClaim(
	claim *resourceapi.ResourceClaim,
	results []resourceapi.DeviceRequestAllocationResult,
) ([]specs.ContainerEdits, error) {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	uid := string(claim.UID)
	defer p.commitCpuClasses("DRA claim " + uid)
	defer p.applyIrqAffinity("DRA claim " + uid)

	c, ok := p.allocations.claims[uid]
	reqs, err := p.draRequests(results, c)
	if err != nil {
		return nil, fmt.Errorf("claim %s: %w", uid, err)
	}
	configs := dra.ClaimConfigs(claim, draDriverName)
	mpols, err := p.claimMemoryPolicies(results, configs)
	if err != nil {
		return nil, fmt.Errorf("claim %s: %w", uid, err)
	}
	classes, err := p.claimCPUClasses(reqs, results, configs)
	if err != nil {
		return nil, fmt.Errorf("claim %s: %w", uid, err)
	}
	irqs, err := claimIrqAffinities(reqs, results, configs)
	if err != nil {
		return nil, fmt.Errorf("claim %s: %w", uid, err)
	}

	if !ok {
		c, err = p.allocateClaim(reqs, true)
		if err != nil {
			return nil, fmt.Errorf("claim %s: %w", uid, err)
		}
		if err := p.allocateClaimMemory(uid, c, reqs); err != nil {
			c.Release()
			p.swapClaims(c.movedFrom())
			return nil, fmt.Errorf("claim %s: %w", uid, err)
		}
		c.mpols = mpols
		c.classes = classes
		c.irqs = irqs
		p.allocations.addClaim(uid, c)
		p.useClaimClasses(uid, c)
		p.repinHolders(slices.Sorted(maps.Keys(c.moves)))
		p.saveAllocations()
		// Shared containers running on the claimed CPUs move off them.
		p.updateSharedAllocations(nil)
	}

	if err := checkClaimResults(c, reqs); err != nil {
		return nil, fmt.Errorf("claim %s: %w", uid, err)
	}
	// The claim's configs do not change after it is allocated.
	if !slices.EqualFunc(c.mpols, mpols, sameMemoryPolicy) {
		return nil, fmt.Errorf("claim %s holds memory policies %v, but its configs give %v", uid, c.mpols, mpols)
	}
	if !slices.Equal(c.classes, classes) {
		return nil, fmt.Errorf("claim %s holds CPU classes %q, but its configs give %q", uid, c.classes, classes)
	}
	if !slices.EqualFunc(c.irqs, irqs, sameIrqAffinity) {
		return nil, fmt.Errorf("claim %s holds another IRQ affinity than its configs give", uid)
	}

	// Containers find their CPUs in the resources we export to them.
	return nil, nil
}

// checkClaimResults returns an error if a claim result does not hold the CPUs
// or bytes its request consumed.
func checkClaimResults(c *claim, reqs []draRequest) error {
	if len(c.results) != len(reqs) || len(c.devices) != len(reqs) {
		return fmt.Errorf("holds %d results but has %d", len(c.results), len(reqs))
	}
	for i, req := range reqs {
		if c.devices[i] != req.device {
			return fmt.Errorf("result %d holds device %s, not %s", i, c.devices[i], req.device)
		}
		if req.memory != nil {
			if held := c.memorySize(i); held != req.bytes {
				return fmt.Errorf("result %d holds %d bytes but consumed %d bytes of device %s",
					i, held, req.bytes, req.device)
			}
			continue
		}
		if held := c.results[i]; held.Size() != req.cpus || !held.IsSubsetOf(req.deviceCPUs) {
			return fmt.Errorf("result %d holds CPUs %s but consumed %d CPUs of device %s", i, held, req.cpus, req.device)
		}
	}
	return nil
}

// ReleaseClaim releases the claim's CPUs and memory. If undo is true, it also
// moves the claims allocating it moved back to the CPUs they had.
func (p *policy) ReleaseClaim(uid types.UID, undo bool) error {
	c, ok := p.allocations.claims[string(uid)]
	if !ok {
		return nil
	}
	irq.BlockWrites()
	defer irq.UnblockWrites()

	defer p.commitCpuClasses("DRA claim " + string(uid))
	defer p.applyIrqAffinity("DRA claim " + string(uid))

	// The kubelet unprepares a claim only after all of its containers have
	// stopped, and their grants went with them, so no grant holds the
	// claim's CPUs by now.
	c.Release()
	p.resetCpuClass("DRA claim "+string(uid), c.cpus())
	p.releaseClaimMemory(string(uid), c)
	p.allocations.delClaim(string(uid))
	if undo {
		p.moveClaimsBack(c)
	}
	p.pruneMoves()
	p.saveAllocations()
	p.updateSharedAllocations(nil)

	return nil
}

// Claims returns the UIDs of the policy claims.
func (p *policy) Claims() ([]types.UID, error) {
	uids := make([]types.UID, 0, len(p.allocations.claims))
	for uid := range p.allocations.claims {
		uids = append(uids, types.UID(uid))
	}
	return uids, nil
}

// moveClaimsBack moves the claims allocating c moved back to the CPUs they
// had, unless they moved again since, and pins their holders to those CPUs.
func (p *policy) moveClaimsBack(c *claim) {
	left := map[string]claimMove{}
	for uid, m := range c.moves {
		if p.allocations.claims[uid] != m.to {
			log.Warnf("DRA claim %s moved again or was released, not moving it back", uid)
			continue
		}
		left[uid] = m
	}

	// A claim may have moved to CPUs another claim had, which then moves back
	// only after it.
	var back []string
	for len(left) > 0 {
		uid, ok := nextMoveBack(left)
		if ok && p.swapClaim(uid, left[uid].to, left[uid].from) {
			back = append(back, uid)
			delete(left, uid)
			continue
		}
		// Claims holding each other's CPUs move back together. So do claims
		// which need the CPUs another one frees for the shared containers.
		from := map[string]*claim{}
		for uid, m := range left {
			from[uid] = m.from
		}
		if p.swapClaims(from) {
			back = append(back, slices.Sorted(maps.Keys(from))...)
			break
		}
		if !ok {
			break
		}
		delete(left, uid)
	}
	p.repinHolders(back)
}

// nextMoveBack returns the first claim of moves, by UID, whose CPUs before
// its move no other claim of moves holds, or false if there is none.
func nextMoveBack(moves map[string]claimMove) (string, bool) {
	for _, uid := range slices.Sorted(maps.Keys(moves)) {
		had := moves[uid].from.cpus()
		free := true
		for other, m := range moves {
			if other != uid && !m.to.ExclusiveCPUs().Intersection(had).IsEmpty() {
				free = false
				break
			}
		}
		if free {
			return uid, true
		}
	}
	return "", false
}

// pruneMoves removes the released claims from the moves of the claims, and
// from those of the claims as they were before and after a move.
func (p *policy) pruneMoves() {
	seen := map[*claim]bool{}
	var prune func(c *claim)
	prune = func(c *claim) {
		if seen[c] {
			return
		}
		seen[c] = true
		for uid, m := range c.moves {
			if _, ok := p.allocations.claims[uid]; !ok {
				delete(c.moves, uid)
				continue
			}
			prune(m.from)
			prune(m.to)
		}
	}
	for _, c := range p.allocations.claims {
		prune(c)
	}
}

// containerClaims returns the CPUs, the memory nodes and the memory policy of
// the claim results a container holds. It ignores results we do not know,
// with a warning for an unknown claim. It fails if the results have different
// memory policies.
func (p *policy) containerClaims(c cache.Container) (cpuset.CPUSet, libmem.NodeMask, *cfgapi.MemoryPolicy, error) {
	var (
		cpus = cpuset.New()
		mems libmem.NodeMask
		mpol *cfgapi.MemoryPolicy
		from types.UID
	)
	for uid, indexes := range dra.ContainerClaims(c, draDriverName) {
		claim, ok := p.allocations.claims[string(uid)]
		if !ok {
			log.Warnf("%s holds unknown DRA claim %s", c.PrettyName(), uid)
			continue
		}
		for _, i := range indexes {
			if i >= len(claim.results) {
				continue
			}
			cpus = cpus.Union(claim.results[i])
			if i < len(claim.memory) {
				mems = mems.Or(claim.memory[i].Zone)
			}
			if i >= len(claim.mpols) || claim.mpols[i] == nil {
				continue
			}
			if mpol == nil {
				mpol, from = claim.mpols[i], uid
			} else if !mpol.DeepEqual(claim.mpols[i]) {
				return cpuset.New(), 0, nil, fmt.Errorf("memory policy %s of claim %s conflicts with %s of claim %s",
					claim.mpols[i], uid, mpol, from)
			}
		}
	}
	return cpus, mems, mpol, nil
}

// claimMemoryPolicies returns the memory policies of the claim results, or nil
// if there are none. A later config overrides an earlier one.
func (p *policy) claimMemoryPolicies(results []resourceapi.DeviceRequestAllocationResult,
	configs []resourceapi.DeviceAllocationConfiguration) ([]*cfgapi.MemoryPolicy, error) {
	var mpols []*cfgapi.MemoryPolicy
	for i, config := range configs {
		cfg, err := decodeClaimConfig(config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		if cfg.MemoryPolicy == nil {
			continue
		}
		var applies []int
		for j, r := range results {
			if configApplies(config.Requests, r.Request) {
				applies = append(applies, j)
			}
		}
		// A config may name a subrequest that the scheduler did not pick. We
		// skip such a config because its nodes may not be on this host.
		if len(applies) == 0 {
			continue
		}
		mpol, err := cfg.MemoryPolicy.ToMemoryPolicy()
		if err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		// The nodes are resolved later, for each container. Resolving them
		// here with no CPUs only checks the value.
		nodes, err := libmem.MemoryPolicyNodes(p.sys, mpol.Mode, mpol.Nodes, cpuset.New(), libmem.NewNodeMask())
		if err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		// Unset nodes mean allowed-mems. We keep the unset form, write node
		// lists in one form, and sort the flags, so the policies of two
		// claims compare equal.
		switch {
		case mpol.Nodes == "allowed-mems":
			mpol.Nodes = ""
		case mpol.Nodes != "" && mpol.Nodes[0] >= '0' && mpol.Nodes[0] <= '9':
			// The kernel refuses a node list with no memory node of the host.
			// With relative-nodes the list holds indices, not node IDs.
			if !slices.Contains(mpol.Flags, "MPOL_F_RELATIVE_NODES") &&
				nodes.And(libmem.NewNodeMask(p.getAllMems().Members()...)).Size() == 0 {
				return nil, fmt.Errorf("config %d: memory policy nodes %q has no memory node of this host", i, mpol.Nodes)
			}
			mpol.Nodes = nodes.MemsetString()
		}
		slices.Sort(mpol.Flags)
		mpol.Flags = slices.Compact(mpol.Flags)
		for _, j := range applies {
			if mpols == nil {
				mpols = make([]*cfgapi.MemoryPolicy, len(results))
			}
			mpols[j] = mpol
		}
	}
	return mpols, nil
}

// claimCPUClasses returns each claim result's CPU class, or nil if no result
// has a class. A result on an HP device has the HP class. It fails if a class
// is unknown or a claim may not use it. It also fails if a result on a memory
// device or an HP device gets a class, or if two configs give a result
// different classes. The scheduler picks the devices for the CPU class that a
// DeviceClass names. So a claim config must not change that class.
func (p *policy) claimCPUClasses(reqs []draRequest, results []resourceapi.DeviceRequestAllocationResult,
	configs []resourceapi.DeviceAllocationConfiguration) ([]string, error) {
	var classes []string
	for j, req := range reqs {
		if req.hp {
			if classes == nil {
				classes = make([]string, len(results))
			}
			classes[j] = p.hpClass
		}
	}
	for i, config := range configs {
		cfg, err := decodeClaimConfig(config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		if cfg.CPUClass == "" {
			continue
		}
		for j, r := range results {
			if !configApplies(config.Requests, r.Request) {
				continue
			}
			if reqs[j].memory != nil {
				return nil, fmt.Errorf("config %d sets CPU class %q for result %d on memory device %s",
					i, cfg.CPUClass, j, r.Device)
			}
			if reqs[j].hp {
				return nil, fmt.Errorf("config %d sets CPU class %q for result %d on HP device %s: the device gives the HP class",
					i, cfg.CPUClass, j, r.Device)
			}
			if err := checkClaimClass(opt.CPUClasses, cfg.CPUClass); err != nil {
				return nil, fmt.Errorf("config %d: %w", i, err)
			}
			if classes == nil {
				classes = make([]string, len(results))
			}
			if classes[j] != "" && classes[j] != cfg.CPUClass {
				return nil, fmt.Errorf("config %d gives result %d CPU class %q, but an earlier config gives %q",
					i, j, cfg.CPUClass, classes[j])
			}
			classes[j] = cfg.CPUClass
		}
	}
	return classes, nil
}

// claimIrqAffinities returns each claim result's IRQ affinity, or nil if no
// result has one. A later config overrides an earlier one.
func claimIrqAffinities(reqs []draRequest, results []resourceapi.DeviceRequestAllocationResult,
	configs []resourceapi.DeviceAllocationConfiguration) ([]*IrqAffinity, error) {
	var irqs []*IrqAffinity
	for i, config := range configs {
		cfg, err := decodeClaimConfig(config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		if cfg.IrqAffinity == nil {
			continue
		}
		var applies []int
		for j, r := range results {
			if !configApplies(config.Requests, r.Request) {
				continue
			}
			if reqs[j].memory != nil {
				return nil, fmt.Errorf("config %d: IRQ affinity for result %d on memory device %s", i, j, r.Device)
			}
			applies = append(applies, j)
		}
		// A config may name a subrequest that the scheduler did not pick. We
		// skip such a config because its IRQs may be denied on this node.
		if len(applies) == 0 {
			continue
		}
		affinity := &IrqAffinity{
			Claim: cfg.IrqAffinity.Claim,
			Mask:  cfg.IrqAffinity.Mask,
			Mode:  IrqMode(cfg.IrqAffinity.Mode),
		}
		if err := affinity.validate(); err != nil {
			return nil, fmt.Errorf("config %d: %w", i, err)
		}
		for _, j := range applies {
			if irqs == nil {
				irqs = make([]*IrqAffinity, len(results))
			}
			irqs[j] = affinity
		}
	}
	return irqs, nil
}

// useClaimClasses sets each claim result's CPU class on the result's CPUs.
// A result without a class gets claimDefaultClass().
func (p *policy) useClaimClasses(uid string, c *claim) {
	if p.cpuClasses == nil {
		return
	}
	defaultClass := claimDefaultClass()
	for i, cpus := range c.results {
		class := defaultClass
		if c.classes != nil && c.classes[i] != "" {
			class = c.classes[i]
		}
		if class == "" || cpus.IsEmpty() {
			continue
		}
		if err := p.cpuClasses.UseClass(class, cpus); err != nil {
			log.Errorf("DRA claim %s: failed to set CPU class %q on CPUs %s: %v", uid, class, cpus, err)
		}
	}
}

// sameMemoryPolicy tells whether two memory policies are the same. Two nil
// policies are the same.
func sameMemoryPolicy(a, b *cfgapi.MemoryPolicy) bool {
	return a == b || a != nil && a.DeepEqual(b)
}

// decodeClaimConfig decodes the parameters of a claim config.
func decodeClaimConfig(data []byte) (*cfgapi.TopologyAwareClaimConfig, error) {
	cfg := &cfgapi.TopologyAwareClaimConfig{}
	if err := yaml.UnmarshalStrict(data, cfg); err != nil {
		return nil, err
	}
	if cfg.APIVersion != draConfigAPIVersion || cfg.Kind != draConfigKind {
		return nil, fmt.Errorf("got apiVersion %q and kind %q, expected %q and %q",
			cfg.APIVersion, cfg.Kind, draConfigAPIVersion, draConfigKind)
	}
	return cfg, nil
}

// configApplies tells whether a config applies to a result of request.
// requests are the requests the config names. A config naming no requests
// applies to all results. A config naming a request also applies to its
// subrequests.
func configApplies(requests []string, request string) bool {
	main, _, _ := strings.Cut(request, "/")
	return len(requests) == 0 || slices.Contains(requests, request) || slices.Contains(requests, main)
}

// applyMemoryPolicy sets the memory policy of a new container to the policy of
// its claims, with the nodes resolved for the container's CPUs and memory
// nodes.
func (p *policy) applyMemoryPolicy(c cache.Container, mpol *cfgapi.MemoryPolicy, cpus cpuset.CPUSet, mems libmem.NodeMask) {
	// A container with no cpuset runs on all CPUs, and all nodes are
	// allowed if its memory is not pinned.
	if cpus.IsEmpty() {
		cpus = p.sys.OnlineCPUs()
	}
	if mems == libmem.NodeMask(0) {
		mems = libmem.NewNodeMask(p.sys.NodeIDs()...)
	}
	nodes, err := libmem.MemoryPolicyNodes(p.sys, mpol.Mode, mpol.Nodes, cpus, mems)
	if err != nil {
		log.Errorf("%s: failed to set memory policy %s: %v", c.PrettyName(), mpol, err)
		return
	}
	mode, flags, err := mpol.ToNRI()
	if err != nil {
		log.Errorf("%s: failed to set memory policy %s: %v", c.PrettyName(), mpol, err)
		return
	}
	log.Infof("  => setting memory policy of %s to %s %v, nodes %s",
		c.PrettyName(), mpol.Mode, mpol.Flags, nodes.MemsetString())
	c.SetMemoryPolicy(mode, nodes.MemsetString(), flags...)
}

// draRequest is what one allocation result requests. A result on a CPU device
// requests CPUs. A result on a memory device requests bytes. memory is the
// group of the memory device. It is nil for a CPU device. hp is true for a
// result on an HP device.
type draRequest struct {
	device     string
	deviceCPUs cpuset.CPUSet
	cpus       int
	memory     *draMemGroup
	bytes      int64
	hp         bool
}

// draRequests translates claim allocation results into draRequests. held is
// the claim that already holds the results, or nil for a new claim.
func (p *policy) draRequests(results []resourceapi.DeviceRequestAllocationResult, held *claim) ([]draRequest, error) {
	if len(results) == 0 {
		return nil, fmt.Errorf("no allocation results")
	}

	reqs := make([]draRequest, 0, len(results))
	for i, r := range results {
		if group, ok := p.draMemGroup(r.Device, held, i); ok {
			q, ok := r.ConsumedCapacity[draCapacityMemory]
			if !ok {
				return nil, fmt.Errorf("result %d consumed no %s", i, draCapacityMemory)
			}
			if q.Sign() <= 0 {
				return nil, fmt.Errorf("result %d consumed %s %s, not a positive amount",
					i, q.String(), draCapacityMemory)
			}
			reqs = append(reqs, draRequest{device: r.Device, memory: &group, bytes: q.Value()})
			continue
		}
		deviceCPUs, ok := p.draDeviceCPUs(r.Device)
		if !ok {
			return nil, fmt.Errorf("result %d: unknown device %q", i, r.Device)
		}
		q, ok := r.ConsumedCapacity[draCapacityCPU]
		if !ok {
			return nil, fmt.Errorf("result %d consumed no %s", i, draCapacityCPU)
		}
		n, ok := q.AsInt64()
		if !ok || n < 1 {
			return nil, fmt.Errorf("result %d consumed %s %s, not a positive whole number",
				i, q.String(), draCapacityCPU)
		}
		if offered := deviceCPUs.Size(); n > int64(offered) {
			return nil, fmt.Errorf("result %d consumed %d CPUs of device %s, which offers %d",
				i, n, r.Device, offered)
		}

		reqs = append(reqs, draRequest{device: r.Device, deviceCPUs: deviceCPUs, cpus: int(n), hp: p.isHPDevice(r.Device)})
	}
	return reqs, nil
}

// draDeviceCPUs returns the grantable CPUs of the device, or false for an
// unknown device. An HP device has the CPUs of its CPU device.
func (p *policy) draDeviceCPUs(device string) (cpuset.CPUSet, bool) {
	if p.isHPDevice(device) {
		device = strings.TrimSuffix(device, draHPSuffix)
	}
	for _, group := range p.cpuGroups {
		if group.name == device {
			return group.cpus.Intersection(grantableCPUs(p.root.GetSupply())), true
		}
	}
	return cpuset.New(), false
}

// isHPDevice tells whether the device is an HP device. There are none
// without an HP class.
func (p *policy) isHPDevice(device string) bool {
	return p.hpClass != "" && strings.HasSuffix(device, draHPSuffix)
}

// draMemGroup returns the group of the memory device of result i, or false if
// it is not a memory device. held is the claim that already holds the result,
// or nil for a new claim. A restart can leave a claim on a memory device that
// we no longer publish. The claim still holds its memory, so the device is
// still a memory device.
func (p *policy) draMemGroup(device string, held *claim, i int) (draMemGroup, bool) {
	if j := slices.IndexFunc(p.memGroups, func(g draMemGroup) bool { return g.name == device }); j >= 0 {
		return p.memGroups[j], true
	}
	if held != nil && held.memorySize(i) > 0 && i < len(held.devices) && held.devices[i] == device {
		return draMemGroup{draGroup: draGroup{name: device}}, true
	}
	return draMemGroup{}, false
}

// numaDevices returns the NUMA device of the first CPU of each result, or nil if
// a result has no CPU we know. A claim saved with no devices has NUMA devices
// only.
func (p *policy) numaDevices(results []cpuset.CPUSet) []string {
	var devices []string
	for _, cpus := range results {
		ids := cpus.List()
		if len(ids) == 0 {
			return nil
		}
		cpu := p.sys.CPU(idset.ID(ids[0]))
		if cpu == nil {
			return nil
		}
		devices = append(devices, fmt.Sprintf(draNUMADeviceFormat, cpu.NodeID()))
	}
	return devices
}

// allocateClaim returns a claim with the requested CPUs reserved for it, each
// result with CPUs of its own. A result on a memory device gets no CPUs. If
// move is true, it moves claims on larger devices off the CPUs a request
// needs, and records the moves in the returned claim. On failure, every claim
// keeps its CPUs.
func (p *policy) allocateClaim(reqs []draRequest, move bool) (*claim, error) {
	// Requests on smaller devices pick first, so a request on a larger
	// device does not take the CPUs they need.
	order := make([]int, len(reqs))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return reqs[a].deviceCPUs.Size() - reqs[b].deviceCPUs.Size()
	})

	// Each request picks from what the earlier ones left. The CPUs of earlier
	// requests on HP devices do not have the HP class yet. So the HP room left
	// does not count them.
	cpus, hpCPUs := cpuset.New(), cpuset.New()
	c := &claim{results: make([]cpuset.CPUSet, len(reqs)), devices: make([]string, len(reqs))}
	moved := map[string]*claim{}
	// pick returns the CPUs for request k, none of them in keep. The CPUs in
	// keep take HP room. If move is true and pick finds too few free CPUs, it
	// moves claims off the CPUs the request needs and tries again.
	pick := func(k int, keep cpuset.CPUSet) (cpuset.CPUSet, error) {
		req := reqs[order[k]]
		taken, hpTaken := cpus.Union(keep), hpCPUs.Union(keep)
		try := func() (cpuset.CPUSet, error) {
			if req.hp {
				return p.pickHPCPUs(req, taken, p.hpRooms(hpTaken, cpuset.New()))
			}
			return p.pickCPUs(req, taken)
		}
		picked, err := try()
		if err != nil && move {
			p.makeRoom(req, taken, hpTaken, moved)
			picked, err = try()
		}
		return picked, err
	}
	for k, i := range order {
		req := reqs[i]
		c.devices[i] = req.device
		if req.memory != nil {
			c.results[i] = cpuset.New()
			continue
		}
		// An ordinary request first tries to leave the later HP requests the
		// CPUs they would pick, because they can use only CPUs in the HP
		// room. It can move claims to do so.
		keep := cpuset.New()
		if !req.hp {
			keep = p.pickHPAhead(reqs, order[k+1:], req.deviceCPUs, cpus, hpCPUs)
		}
		picked, err := pick(k, keep)
		if err != nil && !keep.IsEmpty() {
			picked, err = pick(k, cpuset.New())
		}
		if err != nil {
			p.swapClaims(moved)
			return nil, err
		}
		cpus = cpus.Union(picked)
		if req.hp {
			hpCPUs = hpCPUs.Union(picked)
		}
		c.results[i] = picked
	}

	if err := p.reserveClaim(c); err != nil {
		p.swapClaims(moved)
		return nil, err
	}
	for uid, from := range moved {
		if c.moves == nil {
			c.moves = map[string]claimMove{}
		}
		c.moves[uid] = claimMove{from: from, to: p.allocations.claims[uid]}
	}
	return c, nil
}

// pickHPAhead returns the CPUs that the HP requests reqs[i], for each i in
// later, would pick now, none of them in taken. The CPUs in hpTaken take HP
// room. A request first picks CPUs outside avoid. So it keeps as few CPUs of
// avoid as it can. A request that needs a claim to move first still keeps
// the CPUs it can get now. A later ordinary request also picks CPUs in its
// turn. It first leaves the CPUs that the HP requests after it would pick.
// The HP requests after it do not keep the CPUs it picks. The result has only
// the CPUs of the HP requests. So the requests after the last HP request are
// left out.
//
// The preview is a best effort. The nested preview of an ordinary request
// leaves out the later ordinary requests. So a claim can fail although its
// requests fit. A full preview would grow exponentially with the number of
// requests.
func (p *policy) pickHPAhead(reqs []draRequest, later []int, avoid, taken, hpTaken cpuset.CPUSet) cpuset.CPUSet {
	for len(later) > 0 && !reqs[later[len(later)-1]].hp {
		later = later[:len(later)-1]
	}
	keep := cpuset.New()
	for k, i := range later {
		if reqs[i].memory != nil {
			continue
		}
		if !reqs[i].hp {
			// Only the HP requests after it count here.
			hpLater := slices.DeleteFunc(slices.Clone(later[k+1:]), func(j int) bool { return !reqs[j].hp })
			hpKeep := p.pickHPAhead(reqs, hpLater, reqs[i].deviceCPUs, taken.Union(keep), hpTaken.Union(keep))
		pick:
			for _, leave := range []cpuset.CPUSet{hpKeep, cpuset.New()} {
				for _, deviceCPUs := range []cpuset.CPUSet{reqs[i].deviceCPUs.Difference(avoid), reqs[i].deviceCPUs} {
					req := reqs[i]
					req.deviceCPUs = deviceCPUs
					if picked, err := p.pickCPUs(req, taken.Union(keep).Union(leave)); err == nil {
						taken = taken.Union(picked)
						break pick
					}
				}
			}
			continue
		}
		left := reqs[i].cpus
		for _, deviceCPUs := range []cpuset.CPUSet{reqs[i].deviceCPUs.Difference(avoid), reqs[i].deviceCPUs} {
			rooms := p.hpRooms(hpTaken.Union(keep), cpuset.New())
			req := reqs[i]
			req.deviceCPUs = deviceCPUs
			req.cpus = min(left, p.hpFree(deviceCPUs, taken.Union(keep), rooms))
			if req.cpus == 0 {
				continue
			}
			if picked, err := p.pickHPCPUs(req, taken.Union(keep), rooms); err == nil {
				keep = keep.Union(picked)
				left -= picked.Size()
			}
		}
	}
	return keep
}

// reserveClaim reserves a grant of all CPUs of the claim's results for it,
// from the deepest pool that has all of them.
func (p *policy) reserveClaim(c *claim) error {
	cpus := c.cpus()
	pool := p.poolForCPUs(cpus)
	c.Grant = newGrant(pool, nil, cpuNormal, "", cpus, 0, 0, nil, 0)
	_, err := pool.FreeSupply().Reserve(c.Grant, nil)
	return err
}

// makeRoom moves claims on devices larger than the request's device off the
// CPUs that the request needs, until the request can get them. For an HP
// request, it also moves claims on devices larger than one punit of the
// request's device. It moves HP claims on devices larger than a punit to
// other punits if the request needs their HP room. The CPUs in taken do not
// count as free. The CPUs in hpTaken are part of taken. They take HP room.
// moved gets the claims as they were before their first move.
func (p *policy) makeRoom(req draRequest, taken, hpTaken cpuset.CPUSet, moved map[string]*claim) {
	if !req.hp {
		short := req.cpus - p.availableCPUs(req.deviceCPUs, taken).Size()
		p.moveClaimsOff(req.deviceCPUs, req.deviceCPUs, short, taken, hpTaken, moved, nil)
		return
	}
	// An HP request gets from each punit at most its room. So free CPUs help
	// only in a punit with fewer free CPUs than room left. A claim on a device
	// larger than the punit can move off it to other CPUs of the request's
	// device. draHPCapacity counts on that. The claim keeps off the CPUs that
	// the request can get in the other punits. A moved HP claim also keeps
	// off their HP room.
	grantable := grantableCPUs(p.root.GetSupply())
	rooms := p.hpRooms(hpTaken, cpuset.New())
	for i := range rooms {
		got := p.hpFree(req.deviceCPUs, taken, rooms)
		if got >= req.cpus {
			return
		}
		target := req.deviceCPUs.Intersection(rooms[i].CPUs)
		if target.IsEmpty() {
			continue
		}
		// A device has no reserved CPUs. So the box leaves them out.
		// Otherwise no device would be larger than the box.
		punit := rooms[i].CPUs.Intersection(grantable)
		if n := min(rooms[i].Left-p.availableCPUs(target, taken).Size(), req.cpus-got); n > 0 {
			keep := p.hpOutside(req, target, taken, rooms)
			p.moveClaimsOff(target, target, n, taken.Union(keep), hpTaken.Union(keep), moved, nil)
			// A moved HP claim changes the room left in the punits.
			rooms = p.hpRooms(hpTaken, cpuset.New())
			got = p.hpFree(req.deviceCPUs, taken, rooms)
		}
		// The punit can have more free CPUs than room left. Then an HP claim
		// on a device larger than the punit can move its HP CPUs to other
		// punits. That adds to the room left in this punit.
		if n := min(p.availableCPUs(target, taken).Size()-rooms[i].Left, req.cpus-got); n > 0 {
			keep := p.hpOutside(req, target, taken, rooms)
			// The request gets at most Left+n CPUs of target here. A move
			// keeps the free CPUs of its target free. So the target leaves
			// out the other free CPUs of the punit. Claims that make room for
			// a moving claim can then use them.
			need := req
			need.deviceCPUs, need.cpus = target, rooms[i].Left+n
			spare := cpuset.New()
			if needed, err := p.pickCPUs(need, taken.Union(keep)); err == nil {
				spare = p.availableCPUs(punit, taken.Union(keep)).Difference(needed)
			}
			p.moveClaimsOff(punit, punit.Difference(spare), n, taken.Union(keep), hpTaken.Union(keep), moved,
				p.isHPDevice)
			rooms = p.hpRooms(hpTaken, cpuset.New())
		}
		// An HP claim on a device larger than the punit can move its CPUs in
		// target to other punits. That frees both CPUs and HP room. It helps
		// in a punit with no free CPUs and no room left.
		if n := req.cpus - p.hpFree(req.deviceCPUs, taken, rooms); n > 0 {
			keep := p.hpOutside(req, target, taken, rooms)
			p.moveClaimsOff(punit, target, n, taken.Union(keep), hpTaken.Union(keep), moved, p.isHPDevice)
			rooms = p.hpRooms(hpTaken, cpuset.New())
		}
	}
}

// moveClaimsOff moves claims on devices larger than box off the CPUs in
// target, to other CPUs of their devices outside box, none of them in taken,
// until n more CPUs of target are free or no claim can move. target is part of
// box. The CPUs in hpTaken are part of taken. They do not have the HP class
// yet. They still take HP room. moved gets the claims as they were before
// their first move. If movable is not nil, only the results on the devices
// it accepts move.
func (p *policy) moveClaimsOff(box, target cpuset.CPUSet, n int, taken, hpTaken cpuset.CPUSet, moved map[string]*claim,
	movable func(device string) bool) {
	for _, uid := range slices.Sorted(maps.Keys(p.allocations.claims)) {
		for i := range p.allocations.claims[uid].results {
			if n <= 0 {
				return
			}
			c := p.allocations.claims[uid]
			if i >= len(c.devices) || !p.largerDevice(c.devices[i], box) || movable != nil && !movable(c.devices[i]) {
				continue
			}
			// A result gives up only as many CPUs as are still needed.
			give, replace := p.moveResult(c.devices[i], c.results[i], box, target, n, taken, hpTaken, moved)
			if give.IsEmpty() {
				continue
			}
			// Making room for the result may have moved other results of the
			// claim.
			c = p.allocations.claims[uid]
			// The claim keeps its own moves, which a failed prepare still undoes.
			next := &claim{results: slices.Clone(c.results), devices: c.devices, memory: c.memory, mpols: c.mpols,
				classes: c.classes, irqs: c.irqs, moves: c.moves}
			next.results[i] = c.results[i].Difference(give).Union(replace)
			if p.swapClaim(uid, c, next) {
				if _, ok := moved[uid]; !ok {
					moved[uid] = c
				}
				n -= give.Size()
			}
		}
	}
}

// moveResult returns up to n CPUs of a result held on device which are in
// target, and as many other CPUs of the device outside box to replace them
// with, none of them in taken. If too few of those are free, it first moves
// claims on larger devices off them. The replacing CPUs leave the free CPUs of
// target free. It returns no CPUs if none are free. A result on an HP device
// gets new CPUs only within the HP room. The CPUs in hpTaken take HP room.
func (p *policy) moveResult(device string, held, box, target cpuset.CPUSet, n int,
	taken, hpTaken cpuset.CPUSet, moved map[string]*claim) (cpuset.CPUSet, cpuset.CPUSet) {
	give := held.Intersection(target)
	if give.IsEmpty() {
		return cpuset.New(), cpuset.New()
	}
	deviceCPUs, _ := p.draDeviceCPUs(device)
	other := draRequest{device: device, deviceCPUs: deviceCPUs.Difference(box), hp: p.isHPDevice(device)}
	// Taking the free CPUs of target here keeps the CPUs of other from using
	// up the spare CPUs of shared containers which target needs.
	taken = taken.Union(p.availableCPUs(target, taken))
	want := min(n, give.Size())
	if other.hp {
		p.moveClaimsOffHPRoom(other, deviceCPUs, want, taken, hpTaken, give, moved)
	} else if short := want - p.availableCPUs(other.deviceCPUs, taken).Size(); short > 0 {
		p.moveClaimsOff(deviceCPUs, other.deviceCPUs, short, taken, hpTaken, moved, nil)
	}
	other.cpus = min(want, p.availableCPUs(other.deviceCPUs, taken).Size())
	// The CPUs that the result gives up leave the HP class. So they add to
	// the HP room. The result gives up only as many CPUs as it gets. Adding
	// all of give to the room is still right. A box is a NUMA node, a socket
	// or a punit. It is inside one punit or holds whole punits. The new CPUs
	// are outside box. So a punit with new CPUs has all of give or none of it.
	var rooms []cpuclass.HpRoom
	if other.hp {
		rooms = p.hpRooms(hpTaken, give)
		other.cpus = min(other.cpus, p.hpFree(other.deviceCPUs, taken, rooms))
	}
	if other.cpus == 0 {
		return cpuset.New(), cpuset.New()
	}

	if other.cpus < give.Size() {
		// The CPUs the result keeps stay together.
		if _, err := p.cpuAllocator.ReleaseCpus(&give, other.cpus, defaultPrio.Option()); err != nil {
			log.Errorf("device %s: failed to pick CPUs to move off %s: %v", device, target, err)
			return cpuset.New(), cpuset.New()
		}
	}
	var replace cpuset.CPUSet
	var err error
	if other.hp {
		replace, err = p.pickHPCPUs(other, taken, rooms)
	} else {
		replace, err = p.pickCPUs(other, taken)
	}
	if err != nil {
		log.Errorf("failed to pick CPUs to move to: %v", err)
		return cpuset.New(), cpuset.New()
	}
	return give, replace
}

// moveClaimsOffHPRoom moves claims on devices larger than box off the CPUs of
// the HP request, until it can get n CPUs within the HP room. The request
// gets from each punit at most its room. So free CPUs help only in a punit
// with fewer free CPUs than room left. A claim on a CPU device with all CPUs
// of box can also move inside box. The CPUs in freed are about to leave the
// HP class.
func (p *policy) moveClaimsOffHPRoom(req draRequest, box cpuset.CPUSet, n int, taken, hpTaken, freed cpuset.CPUSet,
	moved map[string]*claim) {
	// Only claims on CPU devices move inside box. Such a claim makes room for
	// itself only outside its device. An HP claim moving inside box could
	// start a chain of moves that never ends.
	cpuDevice := func(device string) bool { return !p.isHPDevice(device) && p.hasAllCPUs(device, box) }
	rooms := p.hpRooms(hpTaken, freed)
	for i := range rooms {
		if p.hpFree(req.deviceCPUs, taken, rooms) >= n {
			return
		}
		target := req.deviceCPUs.Intersection(rooms[i].CPUs)
		short := func() int {
			return min(rooms[i].Left-p.availableCPUs(target, taken).Size(), n-p.hpFree(req.deviceCPUs, taken, rooms))
		}
		if target.IsEmpty() || short() <= 0 {
			continue
		}
		p.moveClaimsOff(box, target, short(), taken, hpTaken, moved, nil)
		// A moved HP claim changes the room left in the punits.
		rooms = p.hpRooms(hpTaken, freed)
		// A claim moving inside box keeps off the CPUs that the request can
		// get in the other punits.
		if short() > 0 {
			keep := p.hpOutside(req, target, taken, rooms)
			p.moveClaimsOff(target, target, short(), taken.Union(keep), hpTaken.Union(keep), moved, cpuDevice)
		}
	}
}

// hpOutside returns the CPUs of the HP request's device outside target that
// the request would pick now, none of them in taken. It takes from each
// punit at most its room in rooms.
func (p *policy) hpOutside(req draRequest, target, taken cpuset.CPUSet, rooms []cpuclass.HpRoom) cpuset.CPUSet {
	rest := req
	rest.deviceCPUs = req.deviceCPUs.Difference(target)
	rest.cpus = p.hpFree(rest.deviceCPUs, taken, rooms)
	if rest.cpus == 0 {
		return cpuset.New()
	}
	keep, _ := p.pickInRoom(rest, taken, rooms)
	return keep
}

// swapClaim replaces claim c by next, with the CPUs next holds, and tells
// whether it did. It keeps c if next holds the same CPUs or cannot have
// them.
func (p *policy) swapClaim(uid string, c, next *claim) bool {
	if next.cpus().Equals(c.ExclusiveCPUs()) {
		return false
	}
	return p.swapClaims(map[string]*claim{uid: next})
}

// swapClaims replaces the claims by the ones in next, with the CPUs those
// hold, and tells whether it did. It keeps all claims if one of next cannot
// have its CPUs, or if the HP CPUs in next do not fit in the HP room. The
// CPUs the claims give up get the shared pool class. Each claim's new CPUs get
// the claim's classes.
func (p *policy) swapClaims(next map[string]*claim) bool {
	uids := slices.Sorted(maps.Keys(next))
	// Other claims may have taken HP room since a claim moved. So a move back
	// may not fit.
	if !p.fitHPRoom(next) {
		log.Warnf("claims %v: not moving them, their HP CPUs do not fit in the HP room", uids)
		return false
	}
	for _, uid := range uids {
		p.allocations.claims[uid].Release()
	}
	for i, uid := range uids {
		if err := p.reserveClaim(next[uid]); err != nil {
			log.Errorf("claim %s: failed to move from CPUs %s to %s: %v",
				uid, p.allocations.claims[uid].ExclusiveCPUs(), next[uid].cpus(), err)
			for _, uid := range uids[:i] {
				next[uid].Release()
			}
			for _, uid := range uids {
				c := p.allocations.claims[uid]
				if _, err := c.GetCPUNode().FreeSupply().Reserve(c.Grant, nil); err != nil {
					log.Errorf("claim %s: failed to get CPUs %s back: %v", uid, c.ExclusiveCPUs(), err)
				}
			}
			return false
		}
	}
	for _, uid := range uids {
		log.Infof("moved DRA claim %s from CPUs %s to %s", uid, p.allocations.claims[uid].ExclusiveCPUs(), next[uid].ExclusiveCPUs())
		p.resetCpuClass("DRA claim "+uid, p.allocations.claims[uid].cpus())
	}
	for _, uid := range uids {
		p.allocations.addClaim(uid, next[uid])
		p.useClaimClasses(uid, next[uid])
	}
	return true
}

// fitHPRoom tells whether the HP CPUs in next fit in the HP room, after the
// claims that next replaces give up their HP CPUs. An HP CPU in no punit does
// not fit.
func (p *policy) fitHPRoom(next map[string]*claim) bool {
	held, wanted := cpuset.New(), cpuset.New()
	for uid, c := range next {
		if old, ok := p.allocations.claims[uid]; ok {
			held = held.Union(p.hpCPUs(old))
		}
		wanted = wanted.Union(p.hpCPUs(c))
	}
	rooms := p.hpRooms(cpuset.New(), held)
	if !wanted.IsSubsetOf(roomCPUs(rooms)) {
		return false
	}
	for _, room := range rooms {
		if wanted.Intersection(room.CPUs).Size() > room.Left {
			return false
		}
	}
	return true
}

// hpCPUs returns the CPUs that the claim holds on HP devices.
func (p *policy) hpCPUs(c *claim) cpuset.CPUSet {
	cpus := cpuset.New()
	for i, held := range c.results {
		if i < len(c.devices) && p.isHPDevice(c.devices[i]) {
			cpus = cpus.Union(held)
		}
	}
	return cpus
}

// repinHolders pins the containers holding the given claims to the CPUs the
// claims hold now.
func (p *policy) repinHolders(uids []string) {
	for _, g := range p.allocations.grants {
		// A container keeping its own CPUs is not pinned to its claims.
		if g.ClaimedCPUs().IsEmpty() {
			continue
		}
		ctr := g.GetContainer()
		for uid := range dra.ContainerClaims(ctr, draDriverName) {
			if !slices.Contains(uids, string(uid)) {
				continue
			}
			claimed, _, _, err := p.containerClaims(ctr)
			if err != nil {
				log.Errorf("%s: failed to follow its moved DRA claims: %v", ctr.PrettyName(), err)
				break
			}
			g.SetClaimedCPUs(claimed)
			p.applyGrant(g)
			break
		}
	}
}

// moveClaim gives a saved claim other CPUs of the devices of its results, as
// many as each result had, moving claims on larger devices off them if
// needed. The returned error starts with why, the reason the claim cannot
// keep its CPUs.
func (p *policy) moveClaim(uid string, c *claim, why error) error {
	if len(c.results) == 0 || len(c.devices) != len(c.results) {
		return fmt.Errorf("%w, and failed to move it: its results are lost", why)
	}

	old := cpuset.New()
	reqs := make([]draRequest, 0, len(c.results))
	for i, cpus := range c.results {
		// The memory of the claim does not move.
		if group, ok := p.draMemGroup(c.devices[i], c, i); ok {
			reqs = append(reqs, draRequest{device: c.devices[i], memory: &group})
			continue
		}
		deviceCPUs, ok := p.draDeviceCPUs(c.devices[i])
		if !ok {
			return fmt.Errorf("%w, and failed to move it: unknown device %q for result #%d, CPUs %s",
				why, c.devices[i], i, cpus)
		}
		old = old.Union(cpus)
		reqs = append(reqs, draRequest{device: c.devices[i], deviceCPUs: deviceCPUs, cpus: cpus.Size(),
			hp: p.isHPDevice(c.devices[i])})
	}

	// No container runs on the claims yet, so moved claims need no repinning.
	moved, err := p.allocateClaim(reqs, true)
	if err != nil {
		return fmt.Errorf("%w, and failed to move it: %w", why, err)
	}
	moved.memory = c.memory
	moved.mpols = c.mpols
	moved.classes = c.classes
	moved.irqs = c.irqs
	p.allocations.addClaim(uid, moved)
	p.useClaimClasses(uid, moved)
	log.Warnf("%v, moved it from CPUs %s to %s", why, old, moved.ExclusiveCPUs())
	return nil
}

// draMemID returns the libmem request ID of the claim result i.
func draMemID(uid string, i int) string {
	return fmt.Sprintf("%s/%d", uid, i)
}

// allocateClaimMemory gives each claim result on a memory device its bytes in
// libmem. Results on smaller devices go first. On failure, the claim holds no
// memory.
func (p *policy) allocateClaimMemory(uid string, c *claim, reqs []draRequest) error {
	var order []int
	for i, req := range reqs {
		if req.memory != nil {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return reqs[a].memory.nodes.Size() - reqs[b].memory.nodes.Size()
	})

	for _, i := range order {
		zone, err := p.pickMemory(reqs[i])
		if err == nil {
			zone, err = p.allocateClaimZone(draMemID(uid, i), zone, reqs[i].bytes)
		}
		if err != nil {
			p.releaseClaimMemory(uid, c)
			c.memory = nil
			return err
		}
		if c.memory == nil {
			c.memory = make([]claimMemory, len(reqs))
		}
		c.memory[i] = claimMemory{Zone: zone, Size: reqs[i].bytes}
	}
	return nil
}

// pickMemory returns the nodes for a request on a memory device. They are the
// smallest node group in the device with enough free memory. It prefers the
// group with less free memory when two groups have the same number of nodes.
func (p *policy) pickMemory(req draRequest) (libmem.NodeMask, error) {
	var (
		fit     libmem.NodeMask
		fitFree int64
	)
	for _, group := range p.memGroups {
		if group.memType != req.memory.memType || req.memory.nodes.And(group.nodes) != group.nodes {
			continue
		}
		free := p.memAllocator.ZoneAvailable(group.nodes)
		if free < req.bytes {
			continue
		}
		size, fitSize := group.nodes.Size(), fit.Size()
		if fit == 0 || size < fitSize || size == fitSize && free < fitFree {
			fit, fitFree = group.nodes, free
		}
	}
	if fit == 0 {
		free := p.memAllocator.ZoneAvailable(req.memory.nodes)
		return 0, fmt.Errorf("device %s: %s of memory requested, only %s free", req.device,
			resource.NewQuantity(req.bytes, resource.BinarySI), resource.NewQuantity(free, resource.BinarySI))
	}
	return fit, nil
}

// allocateClaimZone allocates size bytes for the zone in libmem under request
// ID id. It returns the nodes that libmem gives the request.
func (p *policy) allocateClaimZone(id string, zone libmem.NodeMask, size int64) (libmem.NodeMask, error) {
	req := libmem.NewRequest(id, size, zone,
		libmem.WithName("DRA claim "+id),
		libmem.WithPriority(libmem.Reservation),
		libmem.WithStrictTypes(p.memAllocator.ZoneType(zone)),
	)
	nodes, updates, err := p.memAllocator.Allocate(req)
	if err != nil {
		return 0, fmt.Errorf("failed to allocate %s of memory on nodes %s: %w",
			resource.NewQuantity(size, resource.BinarySI), zone.MemsetString(), err)
	}
	// libmem may move containers to wider zones to make room for the claim.
	p.updateMemoryZones(updates)
	return nodes, nil
}

// reinstateClaimMemory allocates the memory of a restored claim on the nodes
// it had.
func (p *policy) reinstateClaimMemory(uid string, c *claim) error {
	for i, m := range c.memory {
		if m.Size == 0 {
			continue
		}
		zone, err := p.allocateClaimZone(draMemID(uid, i), m.Zone, m.Size)
		if err != nil {
			return policyError("failed to reinstate DRA claim %s: %w", uid, err)
		}
		c.memory[i].Zone = zone
	}
	return nil
}

// releaseClaimMemory releases the claim memory in libmem.
func (p *policy) releaseClaimMemory(uid string, c *claim) {
	for i, m := range c.memory {
		if m.Size == 0 {
			continue
		}
		if err := p.memAllocator.Release(draMemID(uid, i)); err != nil {
			log.Errorf("claim %s: failed to release the memory of result %d: %v", uid, i, err)
		}
	}
}

// pickCPUs returns as many free CPUs of the device as the request asks for,
// none of them in taken, close together: of one pool or NUMA node of the
// device when one has enough, and two CPUs are the two threads of one core.
func (p *policy) pickCPUs(req draRequest, taken cpuset.CPUSet) (cpuset.CPUSet, error) {
	top := p.poolForCPUs(req.deviceCPUs)
	from, err := p.claimableCPUs(top, req.deviceCPUs, taken)
	if err != nil {
		return cpuset.New(), fmt.Errorf("device %s: %w", req.device, err)
	}
	if from.Size() < req.cpus {
		return cpuset.New(), fmt.Errorf("device %s: %d CPUs requested, only %d free",
			req.device, req.cpus, from.Size())
	}

	// Of the deepest pools with enough free CPUs, the one with the fewest gets
	// the request, which leaves the larger ones to requests which need them.
	fit, fitCPUs := top, from
	visit := func(pool Node) bool {
		cpus, poolErr := p.claimableCPUs(pool, req.deviceCPUs, taken)
		if poolErr != nil {
			err = poolErr
			return true
		}
		deeper := pool.RootDistance() - fit.RootDistance()
		if cpus.Size() >= req.cpus && (deeper > 0 || deeper == 0 && cpus.Size() < fitCPUs.Size()) {
			fit, fitCPUs = pool, cpus
		}
		return false
	}
	for _, child := range top.Children() {
		if child.DepthFirst(visit) {
			break
		}
	}
	if err != nil {
		return cpuset.New(), fmt.Errorf("device %s: %w", req.device, err)
	}

	// A memoryless NUMA node has no pool, so its CPUs are in no child. If the
	// pool spans several nodes, the node of the device with the fewest free
	// CPUs which are enough gets the request, also if it is outside the pool.
	fitDeviceCPUs := grantableCPUs(fit.GetSupply()).Intersection(req.deviceCPUs)
	if !slices.ContainsFunc(p.sys.NodeIDs(), func(id idset.ID) bool {
		return fitDeviceCPUs.IsSubsetOf(p.sys.Node(id).CPUSet())
	}) {
		nodeFit := cpuset.New()
		for _, id := range p.sys.NodeIDs() {
			nodeCPUs := p.sys.Node(id).CPUSet().Intersection(req.deviceCPUs)
			if nodeCPUs.IsEmpty() {
				continue
			}
			cpus, err := p.claimableCPUs(p.poolForCPUs(nodeCPUs), nodeCPUs, taken)
			if err != nil {
				return cpuset.New(), fmt.Errorf("device %s: %w", req.device, err)
			}
			if cpus.Size() >= req.cpus && (nodeFit.IsEmpty() || cpus.Size() < nodeFit.Size()) {
				nodeFit = cpus
			}
		}
		if !nodeFit.IsEmpty() {
			fitCPUs = nodeFit
		}
	}

	cpus, err := p.cpuAllocator.AllocateCpus(&fitCPUs, req.cpus, defaultPrio.Option())
	if err != nil {
		return cpuset.New(), fmt.Errorf("device %s: %w", req.device, err)
	}
	return cpus, nil
}

// hpRooms returns the HP room left in each punit. The CPUs in picked do not
// have the HP class yet. Still, they take room. The CPUs in freed are about to
// leave the HP class. So they add to the room.
func (p *policy) hpRooms(picked, freed cpuset.CPUSet) []cpuclass.HpRoom {
	rooms := p.cpuClasses.PctHpRoom()
	for i, room := range rooms {
		left := room.Left - room.CPUs.Intersection(picked).Size() + room.CPUs.Intersection(freed).Size()
		rooms[i].Left = max(left, 0)
	}
	return rooms
}

// pickHPCPUs returns as many free CPUs of the HP device as the request asks
// for, none of them in taken. It takes from each punit at most its room in
// rooms. It tries the CPU sets that the PCT hints prefer before the other
// CPUs.
func (p *policy) pickHPCPUs(req draRequest, taken cpuset.CPUSet, rooms []cpuclass.HpRoom) (cpuset.CPUSet, error) {
	hints := p.cpuClasses.Hints(cpuclass.AllocationIntent{
		ClassName:      p.hpClass,
		CurrentCpus:    cpuset.New(),
		FreeCpus:       p.availableCPUs(req.deviceCPUs, taken),
		RequestedCount: req.cpus,
	})
	for _, pref := range hints.Prefer {
		for _, hinted := range pref.Cpus {
			in := req
			in.deviceCPUs = req.deviceCPUs.Intersection(hinted)
			if cpus, err := p.pickInRoom(in, taken, rooms); err == nil {
				return cpus, nil
			}
		}
	}
	return p.pickInRoom(req, taken, rooms)
}

// hpPunit is the part of a device in one punit. n is how many of these CPUs a
// request can get within the HP room.
type hpPunit struct {
	cpus cpuset.CPUSet
	n    int
}

// hpPunits returns the parts of the request's device that have HP room for
// the request, one part per punit. The CPUs in taken do not count.
func (p *policy) hpPunits(req draRequest, taken cpuset.CPUSet, rooms []cpuclass.HpRoom) []hpPunit {
	var punits []hpPunit
	for _, room := range rooms {
		cpus := req.deviceCPUs.Intersection(room.CPUs)
		if cpus.IsEmpty() {
			continue
		}
		if n := min(p.availableCPUs(cpus, taken).Size(), room.Left); n > 0 {
			punits = append(punits, hpPunit{cpus: cpus, n: n})
		}
	}
	return punits
}

// pickInRoom returns as many free CPUs of the device as the request asks for,
// none of them in taken, and from each punit at most its room. The punits with
// the most room for the request give their CPUs first. So the request gets
// the CPUs of one punit if one has enough room.
func (p *policy) pickInRoom(req draRequest, taken cpuset.CPUSet, rooms []cpuclass.HpRoom) (cpuset.CPUSet, error) {
	punits := p.hpPunits(req, taken, rooms)
	slices.SortStableFunc(punits, func(a, b hpPunit) int { return b.n - a.n })

	picked := cpuset.New()
	for _, pu := range punits {
		left := req.cpus - picked.Size()
		if left == 0 {
			break
		}
		// The punits of a pool share the free CPUs of the pool. So the CPUs
		// picked in other punits can leave fewer CPUs free here.
		n := min(left, pu.n, p.availableCPUs(pu.cpus, taken.Union(picked)).Size())
		if n == 0 {
			continue
		}
		in := req
		in.deviceCPUs, in.cpus = pu.cpus, n
		cpus, err := p.pickCPUs(in, taken.Union(picked))
		if err != nil {
			return cpuset.New(), err
		}
		picked = picked.Union(cpus)
	}
	if picked.Size() < req.cpus {
		return cpuset.New(), fmt.Errorf("device %s: %d CPUs requested, only %d free in the HP room",
			req.device, req.cpus, picked.Size())
	}
	return picked, nil
}

// claimableCPUs returns the CPUs among cpus which a claim can get now from
// the pool, none of them in taken: the free isolated and sharable ones, minus
// the reserved ones, minus the ones the shared containers of the pool and of
// the pools above and below it need.
func (p *policy) claimableCPUs(pool Node, cpus, taken cpuset.CPUSet) (cpuset.CPUSet, error) {
	limit := math.MaxInt
	for above := pool.Parent(); !above.IsNil(); above = above.Parent() {
		limit = min(limit, spareSharedCPUs(above, taken))
	}
	sliceable, err := p.sliceableCPUs(pool, cpus, taken, limit)
	if err != nil {
		return cpuset.New(), err
	}
	free := pool.FreeSupply()
	isolated := free.IsolatedCPUs().Difference(free.ReservedCPUs()).Intersection(cpus).Difference(taken)
	return isolated.Union(sliceable), nil
}

// spareSharedCPUs returns how many more CPUs the shared containers of the
// pool can give up, after those in taken.
func spareSharedCPUs(pool Node, taken cpuset.CPUSet) int {
	free := pool.FreeSupply()
	return free.AllocatableSharedCPU(true)/1000 - taken.Intersection(free.SharableCPUs()).Size()
}

// sliceableCPUs returns at most limit sharable CPUs among cpus which a claim
// can take from the pool, none of them reserved or in taken, leaving the pool
// and each pool below it the CPUs its shared containers need.
func (p *policy) sliceableCPUs(pool Node, cpus, taken cpuset.CPUSet, limit int) (cpuset.CPUSet, error) {
	free := pool.FreeSupply()
	n := min(limit, spareSharedCPUs(pool, taken))
	// The CPUs in no child are all CPUs of a leaf pool, or those of a
	// memoryless NUMA node, which has no pool. They are picked among cpus
	// only, so that a claim which fits in a node can get CPUs of that node.
	local := free.SharableCPUs().Difference(free.ReservedCPUs()).Intersection(cpus).Difference(taken)
	for _, child := range pool.Children() {
		local = local.Difference(child.GetSupply().SharableCPUs())
	}
	below := []cpuset.CPUSet{local}
	for _, child := range pool.Children() {
		group, err := p.sliceableCPUs(child, cpus, taken, n)
		if err != nil {
			return cpuset.New(), err
		}
		below = append(below, group)
	}

	// The CPUs of the child pools leave their own shared containers enough,
	// but maybe not those of this pool. The CPUs of whole child pools are
	// kept first, the largest first, so that a claim can still fit in one.
	slices.SortStableFunc(below, func(a, b cpuset.CPUSet) int { return b.Size() - a.Size() })
	sliceable := cpuset.New()
	for _, group := range below {
		left := n - sliceable.Size()
		if left <= 0 {
			break
		}
		if group.Size() > left {
			var err error
			if group, err = p.cpuAllocator.AllocateCpus(&group, left, defaultPrio.Option()); err != nil {
				return cpuset.New(), err
			}
		}
		sliceable = sliceable.Union(group)
	}
	return sliceable, nil
}

// availableCPUs returns the CPUs among cpus which a claim can get now, none of
// them in taken, or none if it fails to find them.
func (p *policy) availableCPUs(cpus, taken cpuset.CPUSet) cpuset.CPUSet {
	free, err := p.claimableCPUs(p.poolForCPUs(cpus), cpus, taken)
	if err != nil {
		log.Errorf("failed to find the free CPUs of %s: %v", cpus, err)
	}
	return free
}

// largerDevice tells whether the device has all of cpus and more.
func (p *policy) largerDevice(device string, cpus cpuset.CPUSet) bool {
	larger, ok := p.draDeviceCPUs(device)
	return ok && cpus.IsSubsetOf(larger) && !cpus.Equals(larger)
}

// hasAllCPUs tells whether the device has all of cpus.
func (p *policy) hasAllCPUs(device string, cpus cpuset.CPUSet) bool {
	all, ok := p.draDeviceCPUs(device)
	return ok && cpus.IsSubsetOf(all)
}

// poolForCPUs returns the deepest pool whose supply has all of the CPUs. The
// tree does not always have a pool per NUMA node: a single node collapses to
// the root, a shallow tree stops at the socket, and L3 cache pools can sit
// below a node.
func (p *policy) poolForCPUs(cpus cpuset.CPUSet) Node {
	if cpus.IsEmpty() {
		return p.root
	}
	// A parent pool has all its children's grantable CPUs. So the walk finds
	// the deepest pool.
	return p.descendWhileFits(func(n Node) bool {
		return cpus.IsSubsetOf(grantableCPUs(n.GetSupply()))
	})
}

// poolForMems returns the deepest pool that has all the memory nodes. Of pools
// with the same memory nodes, it returns the one closest to the root. A node
// without CPUs belongs to the pool of its closest DRAM nodes with CPUs.
func (p *policy) poolForMems(mems libmem.NodeMask) Node {
	if mems == 0 {
		return p.root
	}
	// The pools have only some of the nodes without CPUs. So such a node is
	// replaced with its closest DRAM nodes with CPUs.
	for _, id := range mems.Slice() {
		if !p.sys.Node(id).CPUSet().IsEmpty() {
			continue
		}
		mems = mems.Clear(id)
		closest, _ := p.sys.ClosestNodes(id, system.NodeOfDRAMType, system.NodeHasLocalCPUs)
		if len(closest) == 0 {
			return p.root
		}
		mems = mems.Set(closest[0].Members()...)
	}
	poolMems := func(n Node) libmem.NodeMask {
		return libmem.NewNodeMask(n.GetMemset(memoryAll).Members()...)
	}
	// A parent pool has all its children's memory nodes. So the walk finds the
	// deepest pool.
	pool := p.descendWhileFits(func(n Node) bool {
		return poolMems(n).And(mems) == mems
	})
	// The L3 cache pools of a NUMA node all have the memory of the node. The
	// search goes up from a pool with the same memory nodes as its parent. So
	// the container can run on all CPUs next to the memory.
	for !pool.IsRootNode() && poolMems(pool) == poolMems(pool.Parent()) {
		pool = pool.Parent()
	}
	return pool
}

// descendWhileFits returns the pool where a walk down from the root stops. The
// walk goes to the first child that fits. It stops at a pool where no child
// fits. So the result is the deepest pool that fits only if every pool above a
// fitting pool also fits.
func (p *policy) descendWhileFits(fits func(Node) bool) Node {
	pool := p.root
	for deeper := true; deeper; {
		deeper = false
		for _, child := range pool.Children() {
			if fits(child) {
				pool, deeper = child, true
				break
			}
		}
	}
	return pool
}
