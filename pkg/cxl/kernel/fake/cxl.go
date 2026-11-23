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

package fake

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// The fake has this CXL topology. The CXL root root0 has one dport per host
// bridge. The host bridge ports are port1 for uid 12 and port2 for uid 24.
// Memdevs that are plugged with Switch sit behind a switch port under their
// host bridge port. The endpoint ports are endpoint4 and up. The root
// decoders have their windows.

const (
	rootPath = "devices/platform/ACPI0017:00/root0"
	ndBus    = rootPath + "/nvdimm-bridge0/ndbus0"
	// portDecoders is the number of HDM decoders in every port, as in qemu.
	portDecoders = 4
	// daxMajor is the major number of dax character devices. pmemMajor is
	// the major number of pmem block devices.
	daxMajor  = 252
	pmemMajor = 259
	// DaxAlign is the alignment of the memory of dax devices.
	DaxAlign = 2 << 20
)

// Window is a root decoder and the window of host physical addresses that
// supplies the memory of its regions.
type Window struct {
	// Decoder is the root decoder, decoder0.N.
	Decoder string
	// HostBridge is the uid of the decoder's host bridge.
	HostBridge int
	// Type is kernel.RegionRAM or kernel.RegionPmem.
	Type string
	// Base and Size are the start address and the length of the window.
	Base, Size uint64
	// NUMANode is the NUMA node of the window's memory.
	NUMANode int
}

// windows are the root decoders of the fake. Each host bridge has one ram
// and one pmem window, and each window has its own NUMA node.
var windows = []Window{
	{Decoder: "decoder0.0", HostBridge: 12, Type: kernel.RegionRAM, Base: 0x250000000, Size: 0x400000000, NUMANode: 2},
	{Decoder: "decoder0.1", HostBridge: 24, Type: kernel.RegionRAM, Base: 0x850000000, Size: 0x400000000, NUMANode: 3},
	{Decoder: "decoder0.2", HostBridge: 12, Type: kernel.RegionPmem, Base: 0xc50000000, Size: 0x400000000, NUMANode: 4},
	{Decoder: "decoder0.3", HostBridge: 24, Type: kernel.RegionPmem, Base: 0x1050000000, Size: 0x400000000, NUMANode: 5},
}

// window returns the window of a root decoder.
func window(decoder string) (Window, bool) {
	for _, w := range windows {
		if w.Decoder == decoder {
			return w, true
		}
	}
	return Window{}, false
}

// memdev is a memdev that the fake plugged, or that it unplugged later.
type memdev struct {
	spec MemdevSpec
	name string // memN, "" when unplugged
	path string // the sysfs directory, relative to the sysfs root
	ep   string // the endpoint port, "" when there is none
	epID int    // the number in the endpoint port name
	slot int    // the slot under the PCI root
	gen  int    // the binding generation: removeEndpoint invalidates the probes of earlier bindings
}

// MemdevSpec describes a memdev to plug:
//   - Serial: the serial number
//   - Ram, Pmem: the volatile and the persistent capacity in bytes. If both
//     are 0, the memdev gets 256 MiB of RAM.
//   - HostBridge: the uid of the host bridge, 12 if 0
//   - Switch: the memdev sits behind the switch port of its host bridge
//   - Disabled: the memdev is plugged without a driver
type MemdevSpec struct {
	Serial     uint64
	Ram, Pmem  uint64
	HostBridge int
	Switch     bool
	Disabled   bool
}

// addHostBridge adds the host bridge with the uid. Its PCI root has the
// number bus.
func (f *Fake) addHostBridge(uid, bus int) {
	port := "port" + strconv.Itoa(f.nextPort)
	f.nextPort++
	f.hostBridge[uid] = port
	pci := fmt.Sprintf("devices/pci0000:%02x", bus)
	f.mkdir(pci)
	f.LinkTo(rootPath+"/dport"+strconv.Itoa(uid), pci)
	dir := rootPath + "/" + port
	f.Write(dir+"/decoders_committed", "0")
	for i := 0; i < portDecoders; i++ {
		f.Write(fmt.Sprintf("%s/decoder%s.%d/region", dir, strings.TrimPrefix(port, "port"), i), "")
	}
	f.LinkTo("bus/cxl/devices/"+port, dir)
}

// switchPort returns the directory of the switch port under the host bridge
// with the uid. It creates the port at the first call.
func (f *Fake) switchPort(uid int) string {
	hb := rootPath + "/" + f.hostBridge[uid]
	if m, _ := filepath.Glob(f.P(hb + "/port*")); len(m) > 0 {
		return hb + "/" + filepath.Base(m[0])
	}
	port := "port" + strconv.Itoa(f.nextPort)
	f.nextPort++
	dir := hb + "/" + port
	f.Write(dir+"/decoders_committed", "0")
	for i := 0; i < portDecoders; i++ {
		f.Write(fmt.Sprintf("%s/decoder%s.%d/region", dir, strings.TrimPrefix(port, "port"), i), "")
	}
	f.LinkTo("bus/cxl/devices/"+port, dir)
	return dir
}

// addWindow adds a root decoder.
func (f *Fake) addWindow(w Window) {
	dir := rootPath + "/" + w.Decoder
	f.Write(dir+"/devtype", "cxl_decoder_root")
	f.Write(dir+"/target_list", strconv.Itoa(w.HostBridge))
	f.Write(dir+"/interleave_ways", "1")
	f.Write(dir+"/start", fmt.Sprintf("0x%x", w.Base))
	f.Write(dir+"/size", fmt.Sprintf("0x%x", w.Size))
	f.Write(dir+"/cap_ram", map[bool]string{true: "1", false: "0"}[w.Type == kernel.RegionRAM])
	f.Write(dir+"/cap_pmem", map[bool]string{true: "1", false: "0"}[w.Type == kernel.RegionPmem])
	f.Write(dir+"/delete_region", "")
	f.LinkTo("bus/cxl/devices/"+w.Decoder, dir)
	f.Write(fmt.Sprintf("devices/system/node/node%d/meminfo", w.NUMANode), fmt.Sprintf("Node %d MemTotal:       0 kB", w.NUMANode))
	f.nextRegionNames()
}

// nextRegionNames writes the name of the next region to the
// create_ram_region and create_pmem_region files of every root decoder.
func (f *Fake) nextRegionNames() {
	next := f.nextRegionName()
	for _, w := range windows {
		dir := rootPath + "/" + w.Decoder
		if f.Exists(dir) {
			f.Write(dir+"/create_ram_region", next)
			f.Write(dir+"/create_pmem_region", next)
		}
	}
}

// nextRegionName returns the lowest region name that is free.
func (f *Fake) nextRegionName() string {
	for id := 0; ; id++ {
		if !f.Exists("bus/cxl/devices/region"+strconv.Itoa(id)) && !f.Exists("bus/nd/devices/region"+strconv.Itoa(id)) {
			return "region" + strconv.Itoa(id)
		}
	}
}

// Plug adds a memdev as a hot-add does and returns its name memN. The memdev
// gets its driver at once and its endpoint port after EndpointDelay. Without
// a delay, the memdev becomes visible together with its endpoint port.
func (f *Fake) Plug(spec MemdevSpec) string {
	f.tb.Helper()
	if spec.Ram == 0 && spec.Pmem == 0 {
		spec.Ram = 256 << 20
	}
	if spec.HostBridge == 0 {
		spec.HostBridge = 12
	}
	if _, ok := f.hostBridge[spec.HostBridge]; !ok {
		f.tb.Fatalf("no host bridge with uid %d", spec.HostBridge)
	}
	f.mu.Lock()
	m := f.memdevs[spec.Serial]
	if m == nil {
		m = &memdev{slot: len(f.memdevs)}
		f.memdevs[spec.Serial] = m
	}
	m.spec = spec
	f.mu.Unlock()
	name := f.freeName("bus/cxl/devices/mem", 0)
	bus := map[int]int{12: 0x0c, 24: 0x18}[spec.HostBridge]
	path := fmt.Sprintf("devices/pci0000:%02x/0000:%02x:00.0/0000:%02x:00.0/0000:%02x:%02x.0/0000:%02x:00.0/%s",
		bus, bus, bus+1, bus+2, m.slot, bus+3+m.slot, name)
	f.mu.Lock()
	m.name, m.path = name, path
	f.mu.Unlock()
	f.Write(m.path+"/serial", fmt.Sprintf("0x%x", spec.Serial))
	f.Write(m.path+"/ram/size", fmt.Sprintf("0x%x", spec.Ram))
	f.Write(m.path+"/pmem/size", fmt.Sprintf("0x%x", spec.Pmem))
	f.Write(m.path+"/numa_node", map[int]string{12: "0", 24: "1"}[spec.HostBridge])
	f.Write(path+"/dev", "251:"+strings.TrimPrefix(name, "mem"))
	if !spec.Disabled {
		f.bind(m)
	}
	// An observer finds the memdev from here on.
	f.LinkTo("bus/cxl/devices/"+name, path)
	return name
}

// freeName returns the base name of prefix plus the lowest number, from
// first up, for which no sysfs path exists.
func (f *Fake) freeName(prefix string, first int) string {
	for id := first; ; id++ {
		if !f.Exists(prefix + strconv.Itoa(id)) {
			return filepath.Base(prefix + strconv.Itoa(id))
		}
	}
}

// bind binds cxl_mem to a memdev. It adds the memdev's endpoint port after
// EndpointDelay. The real kernel adds the driver link first and the port
// later. Without a delay, bind adds the port first, so that an observer does
// not see a bound memdev without its port.
func (f *Fake) bind(m *memdev) {
	if f.EndpointDelay <= 0 {
		f.addEndpoint(m)
	}
	f.LinkTo(m.path+"/driver", "bus/cxl/drivers/cxl_mem")
	if f.EndpointDelay <= 0 {
		return
	}
	f.mu.Lock()
	gen := m.gen
	f.mu.Unlock()
	f.probes.Go(func() {
		time.Sleep(f.EndpointDelay)
		f.epMu.Lock()
		defer f.epMu.Unlock()
		f.mu.Lock()
		current := m.gen == gen && m.name != ""
		f.mu.Unlock()
		if current {
			f.addEndpointLocked(m)
		}
	})
}

// addEndpoint adds the endpoint port of a memdev.
func (f *Fake) addEndpoint(m *memdev) {
	f.epMu.Lock()
	defer f.epMu.Unlock()
	f.addEndpointLocked(m)
}

// addEndpointLocked adds the endpoint port of a memdev. The caller holds
// epMu, which makes the choice of the ports and their publication atomic.
func (f *Fake) addEndpointLocked(m *memdev) {
	parent := rootPath + "/" + f.hostBridge[m.spec.HostBridge]
	if m.spec.Switch {
		parent = f.switchPort(m.spec.HostBridge)
	}
	id := f.nextEP
	for f.Exists("bus/cxl/devices/endpoint" + strconv.Itoa(id)) {
		id++
	}
	ep := "endpoint" + strconv.Itoa(id)
	dir := parent + "/" + ep
	f.Write(dir+"/decoders_committed", "0")
	for i := 0; i < portDecoders; i++ {
		f.Write(fmt.Sprintf("%s/decoder%d.%d/region", dir, id, i), "")
		f.Write(fmt.Sprintf("%s/decoder%d.%d/mode", dir, id, i), "none")
	}
	// Record the port before its links make it visible, so that
	// create-region finds a port that an observer has seen.
	f.mu.Lock()
	m.ep, m.epID = ep, id
	f.mu.Unlock()
	f.LinkTo(dir+"/uport", m.path)
	f.LinkTo("bus/cxl/devices/"+ep, dir)
}

// endpointOf returns the endpoint port of a memdev and its number. The port
// is "" if the memdev has none.
func (f *Fake) endpointOf(m *memdev) (string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return m.ep, m.epID
}

// removeEndpoint removes the endpoint port of a memdev and cancels its
// pending probes.
func (f *Fake) removeEndpoint(m *memdev) {
	f.epMu.Lock()
	defer f.epMu.Unlock()
	f.mu.Lock()
	m.gen++
	f.mu.Unlock()
	ep, _ := f.endpointOf(m)
	if ep == "" {
		return
	}
	if real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + ep)); err == nil {
		_ = os.RemoveAll(real)
	}
	f.Remove("bus/cxl/devices/" + ep)
	f.mu.Lock()
	m.ep = ""
	f.mu.Unlock()
}

// memdevByName returns the plugged memdev memN, or nil.
func (f *Fake) memdevByName(name string) *memdev {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.memdevs {
		if m.name == name {
			return m
		}
	}
	return nil
}

// memdevByEndpoint returns the memdev that owns the endpoint decoder
// decoderE.K, or nil.
func (f *Fake) memdevByEndpoint(decoder string) *memdev {
	id := strings.TrimSuffix(strings.TrimPrefix(decoder, "decoder"), filepath.Ext(decoder))
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.memdevs {
		if m.ep != "" && strconv.Itoa(m.epID) == id {
			return m
		}
	}
	return nil
}

// Memdev returns the name memN of the memdev with the serial, "" if it is
// not plugged.
func (f *Fake) Memdev(serial uint64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.memdevs[serial]; m != nil {
		return m.name
	}
	return ""
}

// Unplug removes a memdev as a hot-remove does. The memdev's regions become
// hollow and lose their dax devices and nd regions. Memory blocks that are
// online stay online, as they do in the kernel.
func (f *Fake) Unplug(serial uint64) {
	f.mu.Lock()
	m := f.memdevs[serial]
	name := ""
	if m != nil {
		name = m.name
	}
	f.mu.Unlock()
	if name == "" {
		return
	}
	if ep, id := f.endpointOf(m); ep != "" {
		prefix := "decoder" + strconv.Itoa(id) + "."
		for _, r := range f.regionNames() {
			for _, t := range f.targets(r) {
				if strings.HasPrefix(t, prefix) {
					f.hollow(r)
				}
			}
		}
	}
	f.removeEndpoint(m)
	f.Remove("bus/cxl/devices/" + name)
	f.Remove(m.path)
	f.mu.Lock()
	m.name = ""
	f.mu.Unlock()
}

// hollow makes a region hollow. The region has no target, its commit is 0, it
// has no driver and it holds no decoders.
func (f *Fake) hollow(region string) {
	rel := "bus/cxl/devices/" + region
	f.takeDown(region)
	for _, t := range f.targetFiles(region) {
		f.Write(rel+"/"+t, "")
	}
	f.Write(rel+"/commit", "0")
	f.resetDecoders(region)
}

// enableMemdev runs cxl enable-memdev.
func (f *Fake) enableMemdev(name string) error {
	m := f.memdevByName(name)
	if m == nil {
		return fmt.Errorf("cxl memdev: cmd_enable_memdev: %s: no such memdev", name)
	}
	if !f.Exists(m.path + "/driver") {
		f.bind(m)
	}
	return nil
}

// disableMemdev runs cxl disable-memdev. It refuses a memdev with committed
// endpoint decoders.
func (f *Fake) disableMemdev(name string) error {
	m := f.memdevByName(name)
	if m == nil {
		return fmt.Errorf("cxl memdev: cmd_disable_memdev: %s: no such memdev", name)
	}
	if ep, _ := f.endpointOf(m); ep != "" {
		if n, _ := strconv.Atoi(f.Read("bus/cxl/devices/" + ep + "/decoders_committed")); n > 0 {
			return fmt.Errorf("cxl memdev: cmd_disable_memdev: %s is part of an active region", name)
		}
	}
	f.removeEndpoint(m)
	f.Remove(m.path + "/driver")
	return nil
}

// regionNames returns the names of the regions.
func (f *Fake) regionNames() []string {
	m, _ := filepath.Glob(f.P("bus/cxl/devices/region*"))
	var out []string
	for _, p := range m {
		out = append(out, filepath.Base(p))
	}
	return out
}

// targetFiles returns the names of the region's target files.
func (f *Fake) targetFiles(region string) []string {
	m, _ := filepath.Glob(f.P("bus/cxl/devices/" + region + "/target[0-9]*"))
	var out []string
	for _, p := range m {
		out = append(out, filepath.Base(p))
	}
	return out
}

// targets returns the target decoders that the region has set.
func (f *Fake) targets(region string) []string {
	var out []string
	for _, t := range f.targetFiles(region) {
		if v := f.Read("bus/cxl/devices/" + region + "/" + t); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// pathPorts returns the sysfs directories of the ports between the root and
// the memdev, with the endpoint port last.
func (f *Fake) pathPorts(m *memdev) []string {
	ep, _ := f.endpointOf(m)
	if ep == "" {
		return nil
	}
	real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + ep))
	if err != nil {
		return nil
	}
	rel, _ := filepath.Rel(f.SysRoot(), real)
	var dirs []string
	for dir := rel; dir != "." && dir != rootPath; dir = filepath.Dir(dir) {
		if b := filepath.Base(dir); strings.HasPrefix(b, "port") || strings.HasPrefix(b, "endpoint") {
			dirs = append(dirs, dir)
		}
	}
	slices.Reverse(dirs)
	return dirs
}

// portStack returns the port number of the port in dir and the regions of its
// committed decoders.
func (f *Fake) portStack(dir string) (string, []string) {
	id := strings.TrimPrefix(strings.TrimPrefix(filepath.Base(dir), "port"), "endpoint")
	n, _ := strconv.Atoi(f.Read(dir + "/decoders_committed"))
	var regions []string
	for i := 0; i < n; i++ {
		regions = append(regions, f.Read(fmt.Sprintf("%s/decoder%s.%d/region", dir, id, i)))
	}
	return id, regions
}

// Stack returns the regions of the committed decoders of a port (portN or
// endpointN). A decoder without a region is a hole and gives "".
func (f *Fake) Stack(port string) []string {
	real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + port))
	if err != nil {
		return nil
	}
	rel, _ := filepath.Rel(f.SysRoot(), real)
	_, regions := f.portStack(rel)
	return regions
}

// SetStack sets the committed decoders of a port (portN or endpointN) to the
// regions. A "" region makes a hole.
func (f *Fake) SetStack(port string, regions ...string) {
	real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + port))
	if err != nil {
		f.tb.Fatalf("no port %s", port)
	}
	dir, _ := filepath.Rel(f.SysRoot(), real)
	id := strings.TrimPrefix(strings.TrimPrefix(filepath.Base(dir), "port"), "endpoint")
	for i := 0; i < portDecoders; i++ {
		r := ""
		if i < len(regions) {
			r = regions[i]
		}
		f.Write(fmt.Sprintf("%s/decoder%s.%d/region", dir, id, i), r)
	}
	f.Write(dir+"/decoders_committed", strconv.Itoa(len(regions)))
}

// resetDecoders releases the decoders of a region in every port. A region on
// the top decoder is popped together with the holes below it. Any other
// region leaves a hole.
func (f *Fake) resetDecoders(region string) {
	for _, rel := range f.portDirs() {
		id, regions := f.portStack(rel)
		i := slices.Index(regions, region)
		if i < 0 {
			continue
		}
		f.Write(fmt.Sprintf("%s/decoder%s.%d/region", rel, id, i), "")
		if strings.HasPrefix(filepath.Base(rel), "endpoint") {
			f.Write(fmt.Sprintf("%s/decoder%s.%d/mode", rel, id, i), "none")
		}
		regions[i] = ""
		n := len(regions)
		for n > 0 && regions[n-1] == "" {
			n--
		}
		f.Write(rel+"/decoders_committed", strconv.Itoa(n))
	}
}

// portDirs returns the sysfs directories of the ports and endpoint ports
// under the CXL root, relative to the sysfs root.
func (f *Fake) portDirs() []string {
	var out []string
	_ = filepath.WalkDir(f.P(rootPath), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "decoders_committed" {
			rel, _ := filepath.Rel(f.SysRoot(), filepath.Dir(path))
			out = append(out, rel)
		}
		return nil
	})
	return out
}

// parseArgs returns the options of a command line, such as "-t ram -d
// decoder0.0 -f". A flag without a value maps to "".
func parseArgs(args []string) map[string]string {
	opts := map[string]string{}
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			continue
		}
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			opts[args[i]] = args[i+1]
			i++
		} else {
			opts[args[i]] = ""
		}
	}
	return opts
}

// createRegion runs cxl create-region -t <type> -d <decoder> -m <memdev>
// [-s <size>]. It returns the command output.
func (f *Fake) createRegion(args []string) (string, error) {
	opts := parseArgs(args)
	typ, decoder, name := opts["-t"], opts["-d"], opts["-m"]
	next := f.nextRegionName()
	m := f.memdevByName(name)
	switch {
	case m == nil:
		return "", fmt.Errorf("cxl region: cmd_create_region: %s: no such memdev", name)
	case !f.Exists(m.path+"/driver") || len(f.pathPorts(m)) == 0:
		// The endpoint port is not visible yet.
		return "", fmt.Errorf("cxl region: cmd_create_region: %s: add_dev() failed", next)
	}
	w, ok := window(decoder)
	if !ok || !f.Exists(rootPath+"/"+decoder) {
		return "", fmt.Errorf("cxl region: cmd_create_region: %s: no such root decoder", decoder)
	}
	if w.Type != typ || w.HostBridge != m.spec.HostBridge {
		return "", fmt.Errorf("cxl region: create_region: %s: %s cannot map %s regions of %s", next, decoder, typ, name)
	}
	ports := f.pathPorts(m)
	capacity := map[string]uint64{kernel.RegionRAM: m.spec.Ram, kernel.RegionPmem: m.spec.Pmem}[typ]
	// Like the DPA allocation of an endpoint decoder, a region takes the
	// capacity after the regions of the memdev. Without a size it takes all
	// of the free capacity.
	free := capacity - min(capacity, f.reserved(ports[len(ports)-1], typ))
	size := free
	if s, ok := opts["-s"]; ok {
		v, err := strconv.ParseUint(s, 0, 64)
		if err != nil || v > capacity {
			return "", fmt.Errorf("cxl region: create_region: %s: failed to set size: %w", next, syscall.EINVAL)
		}
		size = v
	}
	switch {
	case size > free || size == 0 && free == 0:
		return "", fmt.Errorf("cxl region: create_region: %s: failed to set size: %w", next, syscall.ENOSPC)
	case size == 0 || size%kernel.RegionAlign != 0:
		return "", fmt.Errorf("cxl region: create_region: %s: failed to set size: %w", next, syscall.EINVAL)
	}
	for _, dir := range ports {
		_, regions := f.portStack(dir)
		if slices.Contains(regions, "") {
			return "", fmt.Errorf("cxl region: create_region: %s: failed to set target0 to %s", next, name)
		}
		if len(regions) >= portDecoders {
			return "", fmt.Errorf("cxl region: create_region: %s: failed to set target0 to %s: no free decoder", next, name)
		}
	}
	start, ok := f.allocate(w, size)
	if !ok {
		return "", fmt.Errorf("cxl region: create_region: %s: failed to set size: %w", next, syscall.ENOSPC)
	}
	// Take the next free decoder in every port, the endpoint's last.
	target := ""
	for _, dir := range ports {
		id, regions := f.portStack(dir)
		k := len(regions)
		f.Write(fmt.Sprintf("%s/decoder%s.%d/region", dir, id, k), next)
		if strings.HasPrefix(filepath.Base(dir), "endpoint") {
			f.Write(fmt.Sprintf("%s/decoder%s.%d/mode", dir, id, k), typ)
			target = fmt.Sprintf("decoder%s.%d", id, k)
		}
		f.Write(dir+"/decoders_committed", strconv.Itoa(k+1))
	}
	dir := rootPath + "/" + decoder + "/" + next
	for file, value := range map[string]string{
		"commit": "1", "devtype": "cxl_region", "interleave_ways": "1", "mode": typ, "locked": "0",
		"resource": fmt.Sprintf("0x%x", start), "size": fmt.Sprintf("0x%x", size), "target0": target,
		"uuid": fmt.Sprintf("675e71d7-179f-4beb-ab43-%012x", start),
	} {
		f.Write(dir+"/"+file, value)
	}
	f.LinkTo("bus/cxl/devices/"+next, dir)
	f.nextRegionNames()
	f.bringUp(next)
	return fmt.Sprintf(`{"region":"%s","resource":"0x%x","size":"%d.00 MiB","type":"%s"}`, next, start, size>>20, typ) +
		"\ncxl region: cmd_create_region: created 1 region\n", nil
}

// reserved returns the bytes of the memdev's capacity of the type typ that
// the regions on the endpoint port dir map.
func (f *Fake) reserved(dir, typ string) uint64 {
	id, regions := f.portStack(dir)
	var sum uint64
	for i, r := range regions {
		if r == "" || f.Read(fmt.Sprintf("%s/decoder%s.%d/mode", dir, id, i)) != typ {
			continue
		}
		m, _ := filepath.Glob(f.P(rootPath + "/*/" + r + "/size"))
		if len(m) > 0 {
			sz, _ := kernel.ParseHex(strings.TrimSpace(readFile(m[0])))
			sum += sz
		}
	}
	return sum
}

// allocate returns the lowest address in the window where size bytes are free
// of regions (first fit). The result is false if no such address exists.
func (f *Fake) allocate(w Window, size uint64) (uint64, bool) {
	var used []kernel.Range
	m, _ := filepath.Glob(f.P(rootPath + "/" + w.Decoder + "/region*"))
	for _, p := range m {
		start, err1 := kernel.ParseHex(strings.TrimSpace(readFile(p + "/resource")))
		sz, err2 := kernel.ParseHex(strings.TrimSpace(readFile(p + "/size")))
		if err1 == nil && err2 == nil && sz > 0 {
			used = append(used, kernel.Range{Start: start, End: start + sz - 1})
		}
	}
	slices.SortFunc(used, func(a, b kernel.Range) int { return cmp.Compare(a.Start, b.Start) })
	next := w.Base
	for _, u := range used {
		if u.Start >= next+size {
			break
		}
		next = max(next, u.End+1)
	}
	if next+size > w.Base+w.Size {
		return 0, false
	}
	return next, true
}

// readFile returns the content of a file, or "" if it cannot be read.
func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// regionWindow returns the window that holds a region and the region's
// address range.
func (f *Fake) regionWindow(region string) (Window, kernel.Range, error) {
	real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + region))
	if err != nil {
		return Window{}, kernel.Range{}, err
	}
	w, ok := window(filepath.Base(filepath.Dir(real)))
	if !ok {
		return Window{}, kernel.Range{}, fmt.Errorf("%s is not under a root decoder", region)
	}
	start, err1 := kernel.ParseHex(f.Read("bus/cxl/devices/" + region + "/resource"))
	size, err2 := kernel.ParseHex(f.Read("bus/cxl/devices/" + region + "/size"))
	if err := errors.Join(err1, err2); err != nil || size == 0 {
		return w, kernel.Range{}, fmt.Errorf("%s has no memory", region)
	}
	return w, kernel.Range{Start: start, End: start + size - 1}, nil
}

// bringUp binds cxl_region to a region. A ram region gets a dax region with
// the device daxN.0 over all its memory, bound to kmem. A pmem region gets an
// nd region.
func (f *Fake) bringUp(region string) {
	rel := "bus/cxl/devices/" + region
	f.LinkTo(rel+"/driver", "bus/cxl/drivers/cxl_region")
	switch f.Read(rel + "/mode") {
	case kernel.RegionRAM:
		f.makeDaxRegion(region)
	case kernel.RegionPmem:
		f.makeNdRegion(region)
	}
}

// takeDown unbinds cxl_region from a region. The region's dax region and dax
// devices, or its nd region, go away. The memory blocks of kmem go with them
// if they are offline and stay if they are online.
func (f *Fake) takeDown(region string) {
	rel := "bus/cxl/devices/" + region
	for _, dax := range f.daxNames(region) {
		if f.daxDriverOf(dax) == kernel.DriverKmem {
			f.removeBlocks(dax)
		}
		f.freeDaxMinor(dax)
		f.Remove("bus/dax/devices/" + dax)
	}
	m, _ := filepath.Glob(f.P(rel + "/dax_region*"))
	for _, p := range m {
		_ = os.RemoveAll(p)
	}
	f.removeNdRegion(region)
	f.Remove(rel + "/driver")
}

// enableRegion runs cxl enable-region.
func (f *Fake) enableRegion(region string) error {
	rel := "bus/cxl/devices/" + region
	if !f.Exists(rel) {
		return fmt.Errorf("cxl region: cmd_enable_region: %s: no such region", region)
	}
	if !f.Exists(rel + "/driver") {
		f.bringUp(region)
	}
	return nil
}

// disableRegion runs cxl disable-region. It first offlines the memory of the
// region's kmem devices. It fails if that fails, for example because a test
// made the offline fail with FailWrite. The decoders stay committed.
func (f *Fake) disableRegion(region string) error {
	if !f.Exists("bus/cxl/devices/" + region) {
		return fmt.Errorf("cxl region: cmd_disable_region: %s: no such region", region)
	}
	for _, dax := range f.daxNames(region) {
		if f.daxDriverOf(dax) != kernel.DriverKmem {
			continue
		}
		for _, b := range f.blocksOf(dax) {
			rel := blockRel(b)
			if !f.Exists(rel+"/state") || f.Read(rel+"/state") == kernel.BlockStateOffline {
				continue
			}
			f.mu.Lock()
			err := takeErr(f.failWr, rel+"/state")
			f.mu.Unlock()
			if err != nil {
				return fmt.Errorf("cxl region: disable_region: %s: unable to offline %s: %w", region, dax, err)
			}
			f.setBlock(b, kernel.BlockStateOffline)
		}
	}
	f.updateNUMANodes()
	f.takeDown(region)
	return nil
}

// destroyRegion runs cxl destroy-region. It refuses a region that is enabled,
// hollow or locked.
func (f *Fake) destroyRegion(region string) error {
	rel := "bus/cxl/devices/" + region
	switch {
	case !f.Exists(rel):
		return fmt.Errorf("cxl region: cmd_destroy_region: %s: no such region", region)
	case len(f.targets(region)) == 0:
		return fmt.Errorf("cxl region: destroy_region: cxl_region_get_target_decoder: %s: error locating decoder for target0", region)
	case f.Read(rel+"/locked") == "1":
		return fmt.Errorf("cxl region: destroy_region: %s: region is locked", region)
	case f.Exists(rel + "/driver"):
		return fmt.Errorf("cxl region: destroy_region: %s active, abort", region)
	}
	f.takeDown(region)
	f.resetDecoders(region)
	f.removeRegion(region)
	return nil
}

// removeRegion removes a region's sysfs directory and link.
func (f *Fake) removeRegion(region string) {
	if real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + region)); err == nil {
		_ = os.RemoveAll(real)
	}
	f.Remove("bus/cxl/devices/" + region)
	f.nextRegionNames()
}

// deleteRegion does what writing a region name to the delete_region file of a
// root decoder does. It deletes the region under the decoder, bound or not,
// and releases its decoders. The package may delete only hollow regions, so
// deleting any other region is a violation (see Violations).
func (f *Fake) deleteRegion(decoder, region string) error {
	f.record("delete_region " + decoder + " " + region)
	real, err := filepath.EvalSymlinks(f.P("bus/cxl/devices/" + region))
	if err != nil || filepath.Base(filepath.Dir(real)) != decoder {
		return syscall.ENODEV
	}
	if len(f.targets(region)) > 0 {
		f.mnt.mu.Lock()
		f.mnt.violate("delete_region of %s, which is not hollow", region)
		f.mnt.mu.Unlock()
	}
	if f.Exists("bus/cxl/devices/" + region + "/driver") {
		f.takeDown(region)
	}
	f.resetDecoders(region)
	f.removeRegion(region)
	return nil
}

// HollowRegion makes a hollow region under the root decoder and returns its
// name. The region looks as the kernel leaves a region whose memdev was
// removed before the region was destroyed: its commit is 0, its target0 is
// empty and it keeps its address range.
func (f *Fake) HollowRegion(decoder string, size uint64) string {
	f.tb.Helper()
	w, ok := window(decoder)
	if !ok {
		f.tb.Fatalf("no root decoder %s", decoder)
	}
	start, ok := f.allocate(w, size)
	if !ok {
		f.tb.Fatalf("no room for %d bytes in %s", size, decoder)
	}
	name := f.nextRegionName()
	dir := rootPath + "/" + decoder + "/" + name
	for file, value := range map[string]string{
		"commit": "0", "devtype": "cxl_region", "interleave_ways": "1", "mode": w.Type, "locked": "0",
		"resource": fmt.Sprintf("0x%x", start), "size": fmt.Sprintf("0x%x", size), "target0": "",
		"uuid": fmt.Sprintf("675e71d7-179f-4beb-ab43-%012x", start),
	} {
		f.Write(dir+"/"+file, value)
	}
	f.LinkTo("bus/cxl/devices/"+name, dir)
	f.nextRegionNames()
	return name
}

// Reboot reboots the node. The node gets a new boot id. It loses all
// regions, dax devices, memory blocks of CXL memory, nd regions, block
// devices, mounts and loop devices. The plugged memdevs come up enabled with
// new endpoint ports. The labels and the data of persistent memdevs stay. The
// fake hands out device numbers again from the start.
func (f *Fake) Reboot() {
	for _, r := range f.regionNames() {
		f.takeDown(r)
		f.removeRegion(r)
	}
	for _, port := range f.allPorts() {
		f.SetStack(port)
	}
	f.blockMu.Lock()
	m, _ := filepath.Glob(f.P("devices/system/memory/memory*"))
	for _, p := range m {
		_ = os.RemoveAll(p)
	}
	f.blockMu.Unlock()
	f.mnt.reboot()
	f.mu.Lock()
	var plugged []*memdev
	for _, md := range f.memdevs {
		if md.name != "" {
			plugged = append(plugged, md)
		}
	}
	f.ids = map[string]map[string]bool{}
	f.mu.Unlock()
	for _, md := range plugged {
		f.removeEndpoint(md)
		f.LinkTo(md.path+"/driver", "bus/cxl/drivers/cxl_mem")
		f.addEndpoint(md)
	}
	f.boot()
	f.updateNUMANodes()
	f.changed()
}

// allPorts returns the names of all ports and endpoint ports.
func (f *Fake) allPorts() []string {
	var out []string
	for _, pattern := range []string{"port*", "endpoint*"} {
		m, _ := filepath.Glob(f.P("bus/cxl/devices/" + pattern))
		for _, p := range m {
			out = append(out, filepath.Base(p))
		}
	}
	return out
}
