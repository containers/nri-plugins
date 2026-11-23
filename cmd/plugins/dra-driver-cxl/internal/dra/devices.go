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
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"

	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// DeviceInfo is a device in the publisher's table: its name in the
// ResourceSlice and the device behind it.
type DeviceInfo struct {
	Name string
	// Dev is a *DRAM, *Region, *Memdev or *Lease.
	Dev any
}

// devicesInfo maps names to the devices in the publisher's table.
type devicesInfo map[string]*DeviceInfo

// DRAM is the Dev of the DRAM device.
type DRAM struct {
	NUMANodes []int
	Size      uint64
}

// Region is the Dev of a region device (DeviceTypeRegion).
type Region struct {
	Name     string // regionN
	NUMANode int    // NUMA node of its online memory
	Size     uint64 // bytes of its online memory
	// NUMAAffinity lists the CPU NUMA nodes of the region's memdevs, -1 for an
	// unknown one.
	NUMAAffinity []int
}

// Memdev is the Dev of a local memdev device (DeviceTypeMemdev).
type Memdev struct {
	Name         string // memN
	Serial       uint64
	Size         uint64 // RAM capacity, bytes (persistent capacity of a persistent memdev)
	NUMAAffinity int    // CPU NUMA node of the memdev, -1 if unknown
	BlockSize    uint64 // memory block size, bytes: slices are multiples of it
	Shared       bool   // published shared: one dax device for all claims
	// Persistent is true for a memdev of persistent memory. It has modes block
	// and fs, and one pmem region serves all claims.
	Persistent bool
}

// Lease is the Dev of the lease device. It has no hardware and no capacity,
// and claims can allocate it any number of times.
type Lease struct{}

// localMemdev tells how the device engine uses a local memdev.
type localMemdev struct {
	// Shared is true when the engine uses the memdev as a shared device, and
	// false when it slices the memdev. For a persistent memdev, Shared tells
	// whether the memdev is shared.
	Shared bool
	// Persistent is true when the engine uses the memdev as a persistent
	// device.
	Persistent bool
	// Claims are the UIDs of the claims that use the memdev.
	Claims []string
}

// localRecords is the part of the device engine's records that the
// publisher of local memdevs needs.
type localRecords struct {
	// Memdevs are the local memdevs that the engine has records of, by
	// serial.
	Memdevs map[uint64]localMemdev
	// BlockSize is the memory block size in bytes, 0 if unknown.
	BlockSize uint64
	// Probed are the usable sizes that the address line probe found, by
	// serial.
	Probed map[uint64]uint64
}

// ProbedSize returns the usable size that the address line probe found for
// the memdev with the serial, 0 if none.
func (l *localRecords) ProbedSize(serial uint64) uint64 {
	if l == nil {
		return 0
	}
	return l.Probed[serial]
}

// known tells whether the engine uses the local memdev with the serial.
func (l *localRecords) known(serial uint64) bool {
	if l == nil {
		return false
	}
	_, ok := l.Memdevs[serial]
	return ok
}

// memdev returns how the engine uses the local memdev with the serial, and
// whether it uses the memdev at all.
func (l *localRecords) memdev(serial uint64) (localMemdev, bool) {
	if l == nil {
		return localMemdev{}, false
	}
	u, ok := l.Memdevs[serial]
	return u, ok
}

// claims returns the claims of the local memdevs that the engine uses, by
// serial.
func (l *localRecords) claims() map[uint64][]string {
	if l == nil {
		return nil
	}
	out := map[uint64][]string{}
	for s, u := range l.Memdevs {
		out[s] = u.Claims
	}
	return out
}

// localUsableSize returns the bytes of whole memory blocks of bs bytes that
// a region on a memdev of size bytes is sure to hold, wherever in its
// window it starts.
func localUsableSize(size, bs uint64) uint64 {
	if bs == 0 {
		return 0
	}
	if bs > kernel.RegionAlign {
		head := bs - kernel.RegionAlign
		if size <= head {
			return 0
		}
		size -= head
	}
	return size / bs * bs
}

// hollowRegions is the log of the hollow regions that the last scan warned
// about.
var hollowRegions = &hollowRegionLog{warned: map[string]bool{}}

// hollowRegionLog warns once about each hollow region that the scans find
// and that does not belong to the device engine. The engine warns about its
// own regions.
//
// Identity: one per process (hollowRegions), shared by the scans.
//
// States: none, except the set warned. It holds the hollow regions of the
// last scan.
//
// Transitions: each scan replaces warned with its hollow regions. A region
// gets a warning when it enters the set.
//
// Persistence: none. A restart warns again.
//
// Locks and waits: mu guards warned and is held for one observe.
type hollowRegionLog struct {
	// mu guards warned. It is a leaf lock.
	mu     sync.Mutex
	warned map[string]bool // name and resource of a hollow region
}

// observe logs a warning for each hollow region in regions that the last
// scan did not have and that ours does not accept. The function ours tells
// whether a region name belongs to the device engine. No decoder maps the
// address range of a hollow region, but its root decoder still holds the
// range, so cxl destroy-region cannot remove it. Memory that kmem could not
// remove stays online until a reboot, so such a region may still have a
// NUMA node. The warning gives the command that removes the region.
func (h *hollowRegionLog) observe(regions []kernel.RegionInfo, ours func(name string) bool) {
	seen := map[string]bool{}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range regions {
		if r.State != kernel.RegionHollow || ours(r.Name) {
			continue
		}
		key := fmt.Sprintf("%s@%#x", r.Name, r.Range.Start)
		seen[key] = true
		if h.warned[key] {
			continue
		}
		decoder := r.RootDecoder
		if decoder == "" {
			decoder = "<its root decoder>"
		}
		klog.Warningf("CXL region %s (mode %s, resource %#x, size %#x) has no target decoder: it is not published. It is left behind when its memory device was removed before the region was destroyed (or is being created right now). No decoder maps its address range, which it holds; cxl destroy-region cannot remove it. If it stays and none of its memory blocks is online: echo %s > /sys/bus/cxl/devices/%s/delete_region",
			r.Name, r.Mode, r.Range.Start, regionSize(r), r.Name, decoder)
	}
	h.warned = seen
}

// regionSize returns the size of a region in bytes, 0 while it has no
// address range.
func regionSize(r kernel.RegionInfo) uint64 {
	if r.Range == (kernel.Range{}) {
		return 0
	}
	return r.Range.Size()
}

// regionMemory returns the NUMA node and the size in bytes of the online
// memory of the region r in the snapshot. The node is the node of the
// first online memory block. If no block is online, it returns -1 and 0.
func regionMemory(snap *kernel.Snapshot, r *kernel.RegionInfo) (int, uint64) {
	node, size := -1, uint64(0)
	for _, i := range r.Range.Blocks(snap.BlockSize) {
		if b := snap.Block(i); b.State == kernel.BlockOnline && b.NUMANode >= 0 {
			if node < 0 {
				node = b.NUMANode
			}
			size += snap.BlockSize
		}
	}
	return node, size
}

// numaNodesByName returns the NUMA nodes of the snapshot sorted by name, so
// node10 comes before node2.
func numaNodesByName(snap *kernel.Snapshot) []kernel.NUMANode {
	nodes := slices.Clone(snap.NUMANodes)
	slices.SortStableFunc(nodes, func(a, b kernel.NUMANode) int { return strings.Compare(strconv.Itoa(a.ID), strconv.Itoa(b.ID)) })
	return nodes
}

// regionMemdevs returns the memdevs of the region's targets, sorted by the
// names of their endpoints.
func regionMemdevs(snap *kernel.Snapshot, r *kernel.RegionInfo) []kernel.MemdevInfo {
	out := make([]kernel.MemdevInfo, 0, len(r.Serials))
	for _, s := range r.Serials {
		out = append(out, snap.Memdev(s))
	}
	slices.SortStableFunc(out, func(a, b kernel.MemdevInfo) int { return strings.Compare(a.Endpoint, b.Endpoint) })
	return out
}

// BuildDevices returns the devices to publish from the snapshot, by device
// name. It skips three kinds of regions:
//   - Regions of pool devices. poolSerials are the serials of the pool
//     devices that the pool driver prepared, that a pool controller
//     published, or that the driver remembers as such. They are never local
//     memdevs.
//   - Regions of held memdevs. held are the serials of new memdevs that
//     the driver holds as possible pool devices. Like pool devices, neither
//     they nor their regions are published.
//   - Regions on memdevs that the device engine uses (local). The engine
//     created them, and the memdevs are published as memdev devices.
func BuildDevices(cfg PublishConfig, snap *kernel.Snapshot, poolSerials, held map[uint64]bool, local *localRecords) devicesInfo {
	cxlNUMANodes := make(map[int]bool)
	devInfos := make(map[string]*DeviceInfo)
	for i := range snap.Regions {
		r := &snap.Regions[i]
		node, size := regionMemory(snap, r)
		klog.V(3).Infof("discovered CXL region device: %+v", *r)
		// The memory of a region is never DRAM, whether the region is published
		// or not. This includes a hollow region with memory that kmem could not
		// remove.
		cxlNUMANodes[r.NUMANode] = true
		if r.State == kernel.RegionHollow {
			klog.V(4).Infof("- ignoring region device %q: it has no target decoder", r.Name)
			continue
		}
		mems := regionMemdevs(snap, r)
		if reason := regionIgnoreReason(cfg, r, node, mems, poolSerials, held, local); reason != "" {
			klog.V(4).Infof("- ignoring region device %q: %s", r.Name, reason)
			continue
		}
		dev := &Region{Name: r.Name, NUMANode: node, Size: size}
		for _, m := range mems {
			dev.NUMAAffinity = append(dev.NUMAAffinity, m.NUMAAffinity)
		}
		name := fmt.Sprintf("%s-numa%d", r.Name, node)
		devInfos[name] = &DeviceInfo{Name: name, Dev: dev}
	}
	if cfg.ManageMemdevs {
		addLocalMemdevs(devInfos, cfg, snap, poolSerials, held, local)
	}
	if !cfg.IgnoreDRAM {
		addDRAM(devInfos, cfg, snap, cxlNUMANodes)
	}
	if cfg.PublishLeaseDevice {
		devInfos[device.LeaseDeviceName] = &DeviceInfo{
			Name: device.LeaseDeviceName,
			Dev:  &Lease{},
		}
	}
	return devInfos
}

// regionIgnoreReason returns why the region r is not published, or "" if it
// is published. The region is not hollow, has the memdevs mems and has
// online memory on node (-1 for none). The reasons are: a pool or held
// memdev, a memdev of the engine, a disabled region, persistent memory, no
// online memory, a name in ignoreRegions, a node in ignoreNUMANodes, and a
// memdev in ignoreMemdevs. It returns the first reason only.
func regionIgnoreReason(cfg PublishConfig, r *kernel.RegionInfo, node int, mems []kernel.MemdevInfo, poolSerials, held map[uint64]bool, local *localRecords) string {
	reason := poolIgnoreReason(mems, poolSerials, held)
	if reason == "" {
		reason = localIgnoreReason(mems, local)
	}
	switch {
	case reason != "":
		return reason
	case r.State != kernel.RegionEnabled:
		return "region is disabled"
	case r.Mode == kernel.RegionPmem:
		return "region of persistent memory"
	case node < 0:
		return "region has no online memory"
	}
	if slices.Contains(cfg.IgnoreRegions, r.Name) {
		return fmt.Sprintf("region name %q", r.Name)
	}
	if slices.Contains(cfg.IgnoreNUMANodes, node) {
		return fmt.Sprintf("region is on NUMA node %d", node)
	}
	for i := range mems {
		if m := memdevMatches(cfg.IgnoreDevices, &mems[i]); m != "" {
			return "region has a " + m
		}
	}
	return ""
}

// addDRAM adds the DRAM device to devInfos. It covers the NUMA nodes that
// have memory and are not CXL NUMA nodes.
func addDRAM(devInfos devicesInfo, cfg PublishConfig, snap *kernel.Snapshot, cxlNUMANodes map[int]bool) {
	dramDev := &DRAM{}
	for _, node := range numaNodesByName(snap) {
		if cxlNUMANodes[node.ID] {
			continue
		}
		ignoreReason := ""
		switch {
		case node.MemTotal == 0:
			ignoreReason = "node has 0 size"
		case slices.Contains(cfg.IgnoreNUMANodes, node.ID):
			ignoreReason = fmt.Sprintf("node ID %d is in ignoreNUMANodes", node.ID)
		}
		if ignoreReason != "" {
			klog.V(4).Infof("- ignoring DRAM on NUMA node %d: %s", node.ID, ignoreReason)
			continue
		}
		dramDev.NUMANodes = append(dramDev.NUMANodes, node.ID)
		dramDev.Size += node.MemTotal
		klog.V(4).Infof("discovered DRAM on NUMA node %d: size %d bytes", node.ID, node.MemTotal)
	}
	if dramDev.Size > 0 {
		devInfos[device.DRAMDeviceName] = &DeviceInfo{
			Name: device.DRAMDeviceName,
			Dev:  any(dramDev),
		}
		klog.V(3).Infof("discovered system DRAM device: %+v", dramDev)
	}
}

// poolIgnoreReason returns why a region on the memdevs mems is not
// published, or "" if mems has no pool device and no held memdev.
func poolIgnoreReason(mems []kernel.MemdevInfo, poolSerials, held map[uint64]bool) string {
	for _, memDev := range mems {
		if poolSerials[memDev.Serial] {
			return fmt.Sprintf("pool device (%s), memdev 0x%x", device.PoolDriverName, memDev.Serial)
		}
		if held[memDev.Serial] {
			return fmt.Sprintf("memdev 0x%x is held: it may be a pool device", memDev.Serial)
		}
	}
	return ""
}

// heldReason is why the driver does not publish a held memdev.
const heldReason = "held: it may be a pool device"

// localIgnoreReason returns why a region on the memdevs mems is not
// published, or "" if no memdev in mems is a local memdev that the engine
// uses.
func localIgnoreReason(mems []kernel.MemdevInfo, local *localRecords) string {
	for _, memDev := range mems {
		if local.known(memDev.Serial) {
			return fmt.Sprintf("created by the driver on local memdev %s", MemdevDeviceName(memDev.Serial))
		}
	}
	return ""
}

// MemdevSpec is a memdev in the configuration. It has one of four forms: a
// name (mem0), a uevent device name (cxl/mem0), the <major>:<minor> of its
// character device (251:0), or a serial in decimal or 0x hex.
type MemdevSpec struct {
	spec         string
	form         memdevSpecForm
	name         string
	major, minor int
	serial       uint64
}

type memdevSpecForm int

const (
	specNone memdevSpecForm = iota
	specName
	specDevName
	specDevNum
	specSerial
)

// parseMemdevSpec returns the MemdevSpec of a configuration spec, or an
// error if the spec has none of the forms of a MemdevSpec.
func parseMemdevSpec(spec string) (MemdevSpec, error) {
	s := MemdevSpec{spec: spec}
	if name, ok := strings.CutPrefix(spec, "cxl/"); ok && isMemdevName(name) {
		s.form, s.name = specDevName, name
	} else if isMemdevName(spec) {
		s.form, s.name = specName, spec
	} else if major, minor, ok := strings.Cut(spec, ":"); ok {
		// The kernel's device numbers have a 12-bit major and a 20-bit minor.
		ma, errMa := strconv.ParseUint(major, 10, 12)
		mi, errMi := strconv.ParseUint(minor, 10, 20)
		if errMa == nil && errMi == nil {
			s.form, s.major, s.minor = specDevNum, int(ma), int(mi)
		}
	} else if serial, err := api.ParseSerial(spec); err == nil {
		s.form, s.serial = specSerial, serial
	}
	if s.form == specNone {
		return s, fmt.Errorf("invalid memdev %q: not a name (mem0, cxl/mem0), major:minor (251:0) or serial in decimal or 0x hex", spec)
	}
	return s, nil
}

// ParseMemdevSpecs returns the memdevs of specs, or an error for the first
// invalid spec.
func ParseMemdevSpecs(specs []string) ([]MemdevSpec, error) {
	var parsed []MemdevSpec
	for _, spec := range specs {
		s, err := parseMemdevSpec(spec)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, s)
	}
	return parsed, nil
}

// ParseMemdevID returns the memdev that a spec names by name or serial. It
// returns an error for a <major>:<minor> spec, because MatchID cannot match
// it.
func ParseMemdevID(spec string) (MemdevSpec, error) {
	s, err := parseMemdevSpec(spec)
	if err == nil && s.form == specDevNum {
		return s, fmt.Errorf("invalid memdev %q: not a name (mem0, cxl/mem0) or serial in decimal or 0x hex", spec)
	}
	return s, err
}

// isMemdevName tells whether a name is a memdev name: mem<N>.
func isMemdevName(name string) bool {
	n, ok := strings.CutPrefix(name, "mem")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(n, 10, 64)
	return err == nil
}

// Match returns a description of how the spec matches the memdev, or "" if
// it does not match.
func (s MemdevSpec) Match(memDev *kernel.MemdevInfo) string {
	switch {
	case s.form == specName && s.name == memDev.Name:
		return fmt.Sprintf("memdev name %q", s.spec)
	case s.form == specDevName && s.name == memDev.Name:
		return fmt.Sprintf("memory uevent device name %q", s.spec)
	case s.form == specDevNum && s.major == memDev.Major && s.minor == memDev.Minor:
		return fmt.Sprintf("memdev with major:minor %q", s.spec)
	case s.form == specSerial && s.serial == memDev.Serial:
		return fmt.Sprintf("memdev serial %q", s.spec)
	}
	return ""
}

// MatchID tells whether the spec matches the memdev with the name and the
// serial. A <major>:<minor> spec never matches.
func (s MemdevSpec) MatchID(name string, serial uint64) bool {
	switch s.form {
	case specName, specDevName:
		return s.name == name
	case specSerial:
		return s.serial == serial
	}
	return false
}

// memdevMatches returns a description of how the first matching spec in
// specs matches the memdev, or "" if no spec matches.
func memdevMatches(specs []MemdevSpec, memDev *kernel.MemdevInfo) string {
	for _, s := range specs {
		if m := s.Match(memDev); m != "" {
			return m
		}
	}
	return ""
}

// sharedListing tells whether SharedDevices in the configuration lists the
// memdev. It also returns why a listed memdev is not a shared local device:
// it is ignored, a pool device or held. The reason is "" if the memdev is a
// shared local device.
func sharedListing(cfg PublishConfig, memDev *kernel.MemdevInfo, poolSerials, held map[uint64]bool) (bool, string) {
	if memdevMatches(cfg.SharedDevices, memDev) == "" {
		return false, ""
	}
	if reason := memdevMatches(cfg.IgnoreDevices, memDev); reason != "" {
		return true, "ignored by " + reason
	}
	if poolSerials[memDev.Serial] {
		return true, "pool device"
	}
	if held[memDev.Serial] {
		return true, heldReason
	}
	return true, ""
}

// sharedSerials returns the serials of the memdevs that are shared local
// devices in the configuration. SharedDevices lists them, and they are
// neither ignored nor pool devices.
func sharedSerials(cfg PublishConfig, memDevs []kernel.MemdevInfo, poolSerials map[uint64]bool) map[uint64]bool {
	out := map[uint64]bool{}
	for i := range memDevs {
		memDev := &memDevs[i]
		if listed, refusal := sharedListing(cfg, memDev, poolSerials, nil); listed && refusal == "" {
			out[memDev.Serial] = true
		}
	}
	return out
}

// sharedRefusalsLogged holds the refusals of shared local devices that the
// driver has logged, so that it logs each refusal once.
var sharedRefusalsLogged sync.Map

// logSharedRefusal logs once why a memdev in SharedDevices is not published
// as a shared local device.
func logSharedRefusal(memDev *kernel.MemdevInfo, reason string) {
	if _, logged := sharedRefusalsLogged.LoadOrStore(memDev.Name+"\x00"+reason, true); !logged {
		klog.Infof("- not publishing memdev %q as a shared local device: %s", memDev.Name, reason)
	}
}

// addLocalMemdevs adds the local memdevs that the engine can use to devInfos.
// For each memdev, ignoreMemdevs takes precedence over pool devices, pool
// devices over sharedMemdevs, and sharedMemdevs over unshared local memdevs.
// A memdev with persistent memory only (no RAM capacity) is a persistent
// memdev. It is shared if sharedMemdevs lists it (addLocalPersistent). The
// function publishes a shared memdev if the memdev is enabled, has RAM
// capacity, has no regions but the engine's and has no claims of slices. It
// publishes an unshared local memdev if the memdev is enabled, its RAM
// capacity is sure to hold a whole memory block, it has no regions but the
// engine's, and no claim uses it as shared or persistent.
func addLocalMemdevs(devInfos devicesInfo, cfg PublishConfig, snap *kernel.Snapshot, poolSerials, held map[uint64]bool, local *localRecords) {
	bs := uint64(0)
	if local != nil {
		bs = local.BlockSize
	}
	regions := map[uint64][]string{}
	for _, r := range snap.Regions {
		for _, s := range r.Serials {
			regions[s] = append(regions[s], r.Name)
		}
	}
	for i := range snap.Memdevs {
		memDev := &snap.Memdevs[i]
		listed, refusal := sharedListing(cfg, memDev, poolSerials, held)
		if refusal != "" {
			logSharedRefusal(memDev, refusal)
		}
		if memDev.PmemSize > 0 && memDev.RamSize == 0 {
			addLocalPersistent(devInfos, cfg, memDev, listed && refusal == "", poolSerials, held, regions[memDev.Serial], local)
			continue
		}
		if memDev.PmemSize > 0 {
			klog.V(3).Infof("- memdev %q: persistent capacity of a memdev with RAM capacity is not used", memDev.Name)
		}
		if listed && refusal == "" {
			addLocalShared(devInfos, memDev, memdevUsableSize(cfg, memDev, local), regions[memDev.Serial], local, bs)
			continue
		}
		size := memdevUsableSize(cfg, memDev, local)
		if reason := localRefusal(cfg, memDev, size, bs, poolSerials, held, regions[memDev.Serial], local); reason != "" {
			klog.V(4).Infof("- not publishing memdev %q as a local memdev: %s", memDev.Name, reason)
			continue
		}
		name := MemdevDeviceName(memDev.Serial)
		devInfos[name] = &DeviceInfo{
			Name: name,
			Dev: &Memdev{
				Name:         memDev.Name,
				Serial:       memDev.Serial,
				Size:         size,
				NUMAAffinity: memDev.NUMAAffinity,
				BlockSize:    bs,
			},
		}
		klog.V(3).Infof("discovered local memdev %s: %s serial 0x%x size %d (RAM capacity %d) memory block size %d", name, memDev.Name, memDev.Serial, size, memDev.RamSize, bs)
	}
}

// localRefusal returns why a memdev with size usable bytes and memory
// blocks of bs bytes is not published as an unshared local memdev, or ""
// if it is published. The reasons are: no RAM, an unknown block size, too
// small, disabled, a pool or held memdev, regions that the engine did not
// create, claims that use it as persistent or shared, and ignoreMemdevs.
func localRefusal(cfg PublishConfig, memDev *kernel.MemdevInfo, size, bs uint64, poolSerials, held map[uint64]bool, regions []string, local *localRecords) string {
	use, used := local.memdev(memDev.Serial)
	switch {
	case memDev.RamSize == 0:
		return "no RAM capacity"
	case bs == 0:
		return "the memory block size is unknown"
	case localUsableSize(size, bs) == 0:
		return fmt.Sprintf("usable RAM capacity %d is not sure to hold a whole memory block of %d bytes", size, bs)
	case memDev.State == kernel.MemdevUnbound:
		return "memdev is disabled"
	case poolSerials[memDev.Serial]:
		return "pool device"
	case held[memDev.Serial]:
		return heldReason
	case len(regions) > 0 && !used:
		return fmt.Sprintf("it has regions %v that the driver did not create", regions)
	case use.Persistent && len(use.Claims) > 0:
		return fmt.Sprintf("used as a local-persistent device by claims %v", use.Claims)
	case use.Shared && len(use.Claims) > 0:
		return fmt.Sprintf("used as a local-shared device by claims %v", use.Claims)
	}
	return memdevMatches(cfg.IgnoreDevices, memDev)
}

// memdevUsableSize returns the size in bytes of the local memdev that the
// engine uses. It is the RAM capacity, or less if memdevSettings or the
// address line probe limit it. The function rounds a limit down to the
// alignment of CXL regions.
func memdevUsableSize(cfg PublishConfig, memDev *kernel.MemdevInfo, local *localRecords) uint64 {
	size := memDev.RamSize
	for _, limit := range []uint64{cfg.usableSize(memDev.Name, memDev.Serial), local.ProbedSize(memDev.Serial)} {
		if limit > 0 && limit < size {
			size = limit / kernel.RegionAlign * kernel.RegionAlign
		}
	}
	return size
}

// addLocalShared adds the memdev, which sharedMemdevs lists, to devInfos as
// a shared local device. It skips a memdev that is disabled, has no RAM
// capacity, has regions that the engine did not create, or has claims that
// use it as slices.
//   - regions: the regions on the memdev
//   - bs: the memory block size, 0 if unknown
func addLocalShared(devInfos devicesInfo, memDev *kernel.MemdevInfo, size uint64, regions []string, local *localRecords, bs uint64) {
	use, used := local.memdev(memDev.Serial)
	reason := ""
	switch {
	case memDev.RamSize == 0:
		reason = "no RAM capacity"
	case memDev.State == kernel.MemdevUnbound:
		reason = "memdev is disabled"
	case len(regions) > 0 && !used:
		reason = fmt.Sprintf("it has regions %v that the driver did not create", regions)
	case use.Persistent && len(use.Claims) > 0:
		reason = fmt.Sprintf("used as a local-persistent device by claims %v", use.Claims)
	case !use.Shared && len(use.Claims) > 0:
		reason = fmt.Sprintf("used as a local device by claims %v", use.Claims)
	}
	if reason != "" {
		klog.V(4).Infof("- not publishing memdev %q as a shared local device: %s", memDev.Name, reason)
		return
	}
	name := MemdevDeviceName(memDev.Serial)
	devInfos[name] = &DeviceInfo{
		Name: name,
		Dev: &Memdev{
			Name:         memDev.Name,
			Serial:       memDev.Serial,
			Size:         size,
			NUMAAffinity: memDev.NUMAAffinity,
			BlockSize:    bs,
			Shared:       true,
		},
	}
	klog.V(3).Infof("discovered shared local memdev %s: %s serial 0x%x size %d", name, memDev.Name, memDev.Serial, memDev.RamSize)
}

// addLocalPersistent adds the persistent-memory memdev to devInfos as a
// persistent local device. The device is shared if sharedMemdevs lists the
// memdev. The function skips a memdev that is ignored, a pool device, held
// or disabled, has regions that the engine did not create, or has claims
// that use it as slices, as a volatile shared device, or as a persistent
// device with the other sharing.
//   - shared: sharedMemdevs lists the memdev, and the memdev is neither
//     ignored nor a pool device
//   - regions: the regions on the memdev
func addLocalPersistent(devInfos devicesInfo, cfg PublishConfig, memDev *kernel.MemdevInfo, shared bool, poolSerials, held map[uint64]bool, regions []string, local *localRecords) {
	use, used := local.memdev(memDev.Serial)
	reason := memdevMatches(cfg.IgnoreDevices, memDev)
	switch {
	case reason != "":
	case poolSerials[memDev.Serial]:
		reason = "pool device"
	case held[memDev.Serial]:
		reason = heldReason
	case memDev.State == kernel.MemdevUnbound:
		reason = "memdev is disabled"
	case len(regions) > 0 && !used:
		reason = fmt.Sprintf("it has regions %v that the driver did not create", regions)
	case len(use.Claims) == 0:
	case !use.Persistent && use.Shared:
		reason = fmt.Sprintf("used as a local-shared device by claims %v", use.Claims)
	case !use.Persistent:
		reason = fmt.Sprintf("used as a local device by claims %v", use.Claims)
	case use.Shared != shared:
		reason = fmt.Sprintf("used as a %s local-persistent device by claims %v", sharedWord(use.Shared), use.Claims)
	}
	if reason != "" {
		klog.V(4).Infof("- not publishing memdev %q as a persistent local memdev: %s", memDev.Name, reason)
		return
	}
	name := MemdevDeviceName(memDev.Serial)
	devInfos[name] = &DeviceInfo{
		Name: name,
		Dev: &Memdev{
			Name:         memDev.Name,
			Serial:       memDev.Serial,
			Size:         memDev.PmemSize,
			NUMAAffinity: memDev.NUMAAffinity,
			Shared:       shared,
			Persistent:   true,
		},
	}
	klog.V(3).Infof("discovered persistent local memdev %s: %s serial 0x%x size %d shared %v", name, memDev.Name, memDev.Serial, memDev.PmemSize, shared)
}

// sharedWord returns "shared" or "not shared".
func sharedWord(shared bool) string {
	if shared {
		return "shared"
	}
	return "not shared"
}

// MemdevDeviceName returns the device name of a local memdev: "memdev-" +
// lower-case hex serial.
func MemdevDeviceName(serial uint64) string {
	return device.MemdevDevicePrefix + strconv.FormatUint(serial, 16)
}

// resources returns the devices of the node's ResourceSlices from the table
// devs, sorted by name.
func resources(devs devicesInfo) []resourcev1.Device {
	out := []resourcev1.Device{}
	for _, name := range slices.Sorted(maps.Keys(devs)) {
		allocatable := devs[name]
		if allocatable.Dev == nil {
			continue
		}
		switch dev := allocatable.Dev.(type) {
		case *Region:
			out = append(out, regionDevice(name, dev))
		case *DRAM:
			out = append(out, dramDevice(name, dev))
		case *Memdev:
			out = append(out, LocalMemdevDevice(name, dev))
		case *Lease:
			out = append(out, leaseDevice(name))
		default:
			klog.Warningf("unexpected device type in state.Allocatable: %T", dev)
		}
	}
	return out
}

// leaseDevice returns the ResourceSlice device for the lease device. It has
// no capacity and no node allocatable resources, and any number of claims
// can allocate it.
func leaseDevice(name string) resourcev1.Device {
	return resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			device.AttrType: {StringValue: ptr(device.DeviceTypeLease)},
		},
		AllowMultipleAllocations: ptr(true),
	}
}

// memoryCapacity returns the memory capacity of a device of size bytes.
func memoryCapacity(size uint64) map[resourcev1.QualifiedName]resourcev1.DeviceCapacity {
	return map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
		device.CapacityMemory: {Value: *resource.NewQuantity(int64(size), resource.BinarySI)},
	}
}

// regionDevice returns the ResourceSlice device of a region.
func regionDevice(name string, dev *Region) resourcev1.Device {
	attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		device.AttrType:           {StringValue: ptr(device.DeviceTypeRegion)},
		device.AttrSource:         {StringValue: ptr(api.SourceLocal)},
		device.AttrMemoryNUMANode: {IntValue: ptr(int64(dev.NUMANode))},
		device.AttrSize:           {IntValue: ptr(int64(dev.Size))},
	}
	if a, ok := regionNUMAAffinity(dev); ok {
		attrs[device.AttrNUMANode] = resourcev1.DeviceAttribute{IntValue: ptr(int64(a))}
	}
	return resourcev1.Device{
		Name:                     name,
		Attributes:               attrs,
		Capacity:                 memoryCapacity(dev.Size),
		NodeAllocatableResources: memoryNodeAllocatableResources(),
		AllowMultipleAllocations: ptr(true),
	}
}

// regionNUMAAffinity returns the CPU NUMA node of the region's memdevs, and
// whether they all have the same known node.
func regionNUMAAffinity(dev *Region) (int, bool) {
	affinity := -1
	for _, a := range dev.NUMAAffinity {
		switch {
		case a < 0:
			return -1, false
		case affinity < 0:
			affinity = a
		case a != affinity:
			return -1, false
		}
	}
	return affinity, affinity >= 0
}

// dramDevice returns the ResourceSlice device for the node's DRAM.
func dramDevice(name string, dev *DRAM) resourcev1.Device {
	return resourcev1.Device{
		Name: name,
		Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
			device.AttrType:            {StringValue: ptr(device.DeviceTypeDRAM)},
			device.AttrSource:          {StringValue: ptr(api.SourceLocal)},
			device.AttrMemoryNUMANodes: {StringValue: ptr(cpuset.New(dev.NUMANodes...).String())},
			device.AttrSize:            {IntValue: ptr(int64(dev.Size))},
		},
		Capacity:                 memoryCapacity(dev.Size),
		NodeAllocatableResources: memoryNodeAllocatableResources(),
		AllowMultipleAllocations: ptr(true),
	}
}

// LocalMemdevDevice returns the ResourceSlice device of a local memdev.
func LocalMemdevDevice(name string, dev *Memdev) resourcev1.Device {
	if dev.Persistent || dev.Shared {
		return sharedMemdevDevice(name, dev)
	}
	attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		device.AttrType:       {StringValue: ptr(device.DeviceTypeMemdev)},
		device.AttrSource:     {StringValue: ptr(api.SourceLocal)},
		device.AttrSerial:     {StringValue: ptr(api.FormatSerial(dev.Serial))},
		device.AttrShared:     {BoolValue: ptr(false)},
		device.AttrPersistent: {BoolValue: ptr(false)},
		device.AttrSize:       {IntValue: ptr(int64(dev.Size))},
		// Every slice is a multiple of the memory block size.
		device.AttrMemoryBlockSize: {IntValue: ptr(int64(dev.BlockSize))},
	}
	if dev.NUMAAffinity >= 0 {
		attrs[device.AttrNUMANode] = resourcev1.DeviceAttribute{IntValue: ptr(int64(dev.NUMAAffinity))}
	}
	return resourcev1.Device{
		Name:       name,
		Attributes: attrs,
		Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			device.CapacityMemory: {
				// The whole memory blocks that the region is sure to hold.
				Value:         *resource.NewQuantity(int64(localUsableSize(dev.Size, dev.BlockSize)), resource.BinarySI),
				RequestPolicy: localRequestPolicy(dev.Size, dev.BlockSize),
			},
		},
		NodeAllocatableResources: memoryNodeAllocatableResources(),
		AllowMultipleAllocations: ptr(true),
	}
}

// sharedMemdevDevice returns the ResourceSlice device for a shared or
// persistent local memdev. The device has a shares capacity without a
// request policy, so a claim that requests no shares gets the device
// exclusively. It has no memory capacity and no node allocatable resources,
// because its memory is never onlined.
func sharedMemdevDevice(name string, dev *Memdev) resourcev1.Device {
	attrs := map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{
		device.AttrType:       {StringValue: ptr(device.DeviceTypeMemdev)},
		device.AttrSource:     {StringValue: ptr(api.SourceLocal)},
		device.AttrSerial:     {StringValue: ptr(api.FormatSerial(dev.Serial))},
		device.AttrShared:     {BoolValue: ptr(dev.Shared)},
		device.AttrPersistent: {BoolValue: ptr(dev.Persistent)},
		device.AttrSize:       {IntValue: ptr(int64(dev.Size))},
	}
	if dev.NUMAAffinity >= 0 {
		attrs[device.AttrNUMANode] = resourcev1.DeviceAttribute{IntValue: ptr(int64(dev.NUMAAffinity))}
	}
	return resourcev1.Device{
		Name:       name,
		Attributes: attrs,
		Capacity: map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
			device.CapacityShares: {Value: *resource.NewQuantity(device.SharesUnlimited, resource.DecimalSI)},
		},
		AllowMultipleAllocations: ptr(true),
	}
}

// localRequestPolicy returns the request policy for the memory capacity of
// a local memdev with size bytes and memory blocks of bs bytes. It returns
// nil if the memdev holds no whole block. The policy rounds a request up
// to a multiple of bs. A request without an amount gets the whole blocks
// that the region is sure to hold (localUsableSize). A memdev with one such
// block has it as the only valid amount.
func localRequestPolicy(size, bs uint64) *resourcev1.CapacityRequestPolicy {
	usable := localUsableSize(size, bs)
	if usable == 0 {
		return nil
	}
	whole := resource.NewQuantity(int64(usable), resource.BinarySI)
	if usable < 2*bs {
		// A range needs room for its min and one step.
		return &resourcev1.CapacityRequestPolicy{Default: whole, ValidValues: []resource.Quantity{*whole}}
	}
	return &resourcev1.CapacityRequestPolicy{
		Default: whole,
		ValidRange: &resourcev1.CapacityRequestPolicyRange{
			Min:  resource.NewQuantity(int64(bs), resource.BinarySI),
			Step: resource.NewQuantity(int64(bs), resource.BinarySI),
		},
	}
}

// memoryNodeAllocatableResources maps the memory capacity that a claim
// consumes from a device to the node allocatable "memory" resource, so that
// kubelet accounts for claimed memory in the pod and container cgroups. The
// memory capacity (device and node) is in bytes, so capacityMultiplier is 1.
//
// It requires the DRANodeAllocatableResources feature gate. Without the
// gate, the apiserver drops the field from the published ResourceSlices.
// Then the publisher logs a warning once and publishes the devices without
// the field.
func memoryNodeAllocatableResources() map[v1.ResourceName]resourcev1.NodeAllocatableResource {
	return map[v1.ResourceName]resourcev1.NodeAllocatableResource{
		v1.ResourceMemory: {
			Mapping: &resourcev1.NodeAllocatableMapping{
				CapacityKey:        ptr(device.CapacityMemory),
				CapacityMultiplier: ptr(resource.MustParse("1")),
			},
		},
	}
}
