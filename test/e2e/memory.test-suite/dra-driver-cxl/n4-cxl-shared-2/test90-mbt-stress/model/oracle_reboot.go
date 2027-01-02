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

// The oracle of A44 checks the boot IDs, the device nodes of the
// containers and the memory of the node of a numa claim. The device node
// check does not need a reboot. A container that started with the CDI
// devices of an old boot or of another claim has a node that is not the
// current device of its claim (A44). For example, an rw container of
// c-pmem1 must not read c-pmem0.

import (
	"path"
	"strconv"
	"strings"
)

// checkBoot checks that the boot ID of a VM changes with every
// node-reboot of the VM and never otherwise (A44). It works on-line only,
// because an off-line expectation does not know the boot IDs.
func (k *checker) checkBoot(v VM, ov *ObsVM) {
	d := &k.st.Drv[v]
	switch {
	case ov.BootID == "":
		k.notef("vms.%s.bootID not observed: no check of its boots (A44)", v)
	case d.BootBefore != "" && ov.BootID == d.BootBefore:
		k.failf("%s: boot id %s as before its node-reboot (A44)", v, ov.BootID)
	case d.BootBefore == "" && d.Boot != "" && ov.BootID != d.Boot:
		k.failf("%s: boot id %s, want %s: the VM booted without a node-reboot (A44)", v, ov.BootID, d.Boot)
	}
}

// devNodeOf returns the CXL device nodes that the container of the pod in
// slot sl must have (A44). It returns the serial and the kind (dax or
// pmem) of the device of the pod's claim. It also returns how many nodes
// the container must have: 1 for dax and block kinds, and 0 for others.
// The count -1 means that the oracle checks only that the nodes are
// current devices. This is the case for lease kinds, because the device
// of a lease is an fd and the node belongs to its companion.
func devNodeOf(sl *Slot) (serial uint64, kind string, want int) {
	switch k := sl.Kind; {
	case k.leaseKind():
		return 0, "", -1
	case k == KLDax:
		return localSerial, "dax", 1
	case k.dax():
		return devices[sl.Dev].Serial, "dax", 1
	case k.blockKind():
		return devices[sl.Dev].Serial, "pmem", 1
	}
	return 0, "", 0
}

// cxlDevs returns the CXL devices of a VM ("cxlDevices") by name. It
// returns false, with a wait or a note, when the observation has none.
func (k *checker) cxlDevs(v VM, ov *ObsVM) (map[string]*ObsCXLDev, bool) {
	var devs []ObsCXLDev
	ok, absent, err := rawPart(ov.CXLDevs, &devs)
	switch {
	case absent:
		k.notef("vms.%s.cxlDevices not observed: no check of the containers' device nodes (A44)", v)
		return nil, false
	case err != nil:
		k.waitf("%s: cxlDevices: %v", v, err)
		return nil, false
	case !ok:
		k.waitf("%s: cxlDevices not read (null)", v)
		return nil, false
	}
	byName := map[string]*ObsCXLDev{}
	for j := range devs {
		byName[devs[j].Name] = &devs[j]
	}
	return byName, true
}

// serial returns the memdev serial of the region of a CXL device.
func (d *ObsCXLDev) serial() uint64 {
	s := d.Serial
	if s == "" && len(d.Serials) > 0 {
		s = d.Serials[0]
	}
	x, _ := parseSerial(s)
	return x
}

// dev returns the major:minor numbers of the device.
func (d *ObsCXLDev) dev() string  { return devNumbers(d.Dev, d.Major, d.Minor) }
func (n *ObsDevNode) dev() string { return devNumbers(n.Dev, n.Major, n.Minor) }

// cxlNodeType returns the type of the device node at path p: c for a dax
// device, b for a pmem block device. Their major:minor numbers are in
// separate namespaces, so the type is part of the identity of the node.
func cxlNodeType(p string) string {
	if strings.HasPrefix(path.Base(p), "pmem") {
		return "b"
	}
	return "c"
}

// cxlNode tells if a device node path of a container names a CXL device
// (dax or pmem). The test ignores all other device nodes.
func cxlNode(p string) bool {
	b := path.Base(p)
	return strings.HasPrefix(b, "dax") || strings.HasPrefix(b, "pmem")
}

// checkDevNodes checks the dax and pmem device nodes of a VM (A44). Every
// /dev/dax* and /dev/pmem* in the container of a pod that is Running on
// the VM must be a device of the VM. It must have the same name and
// major:minor.
// Except for lease kinds, the node must also belong to the memdev of the
// pod's claim. A dax or block pod has exactly that one node. A stale node
// is from another boot or another claim. It makes the oracle wait, so the
// settle fails at its timeout.
func (k *checker) checkDevNodes(v VM, ov *ObsVM) {
	byName, ok := k.cxlDevs(v, ov)
	if !ok {
		return
	}
	podSlot := map[string]int{}
	for i, p := range k.cur {
		if p != nil {
			podSlot[p.Name] = i
		}
	}
	for j := range ov.Containers {
		c := &ov.Containers[j]
		i, isSlot := podSlot[c.Pod]
		if !isSlot {
			continue
		}
		ss, sl := &k.rs.Slots[i], k.rs.slot(i)
		if ss.Phase != Running || ss.Node != v {
			continue
		}
		var nodes []ObsDevNode
		ok, absent, err := rawPart(c.DevNodes, &nodes)
		switch {
		case absent:
			k.notef("vms.%s.containers[].devices not observed: no check of the containers' device nodes (A44)", v)
			continue
		case err != nil:
			k.waitf("%s: container of %s: devices: %v", v, sl.Name, err)
			continue
		case !ok:
			k.waitf("%s: container of %s: devices not read (null)", v, sl.Name)
			continue
		}
		serial, kind, want := devNodeOf(sl)
		mine := 0
		for x := range nodes {
			nd := &nodes[x]
			if !cxlNode(nd.Path) {
				continue
			}
			d := byName[path.Base(nd.Path)]
			switch {
			case d == nil:
				k.waitf("%s: container of %s: device node %s (%s) is no CXL device of the VM (stale, A44)", v, sl.Name, nd.Path, nd.dev())
			case nd.Type != cxlNodeType(nd.Path):
				k.waitf("%s: container of %s: device node %s is of type %q, a CXL device node of that name is %q (A44)", v, sl.Name, nd.Path, nd.Type, cxlNodeType(nd.Path))
			case d.dev() == "":
				k.waitf("%s: container of %s: device node %s is %s, the numbers of the VM's %s not read (A44)", v, sl.Name, nd.Path, nd.dev(), d.Name)
			case d.dev() != nd.dev():
				k.waitf("%s: container of %s: device node %s is %s, the VM's %s is %s (stale, A44)", v, sl.Name, nd.Path, nd.dev(), d.Name, d.dev())
			case want < 0:
			case d.Kind != kind || d.serial() != serial:
				k.waitf("%s: container of %s: device node %s is the %s device of %s, not its claim's (%s of %s)", v, sl.Name, nd.Path, d.Kind, formatSerial(d.serial()), kindOr(kind), formatSerial(serial))
			default:
				mine++
			}
		}
		if want >= 0 && mine != want {
			k.waitf("%s: container of %s: %d device nodes of its claim (%s of %s), want %d (A44)", v, sl.Name, mine, kindOr(kind), formatSerial(serial), want)
		}
	}
}

// kindOr returns kind, or "none" if kind is empty.
func kindOr(kind string) string {
	if kind == "" {
		return "none"
	}
	return kind
}

// checkInspectDevices checks the env of an inspected pod (A44). The
// CXL_<KEY>_NUMA_NODE of a numa claim must have memory on the VM of the
// pod. The CXL_<KEY>_DAX or _PATH of a dax or block claim must be the
// current device of its claim there. A failure is fatal like the other env
// checks, because the oracle does not repeat an inspection.
func (k *checker) checkInspectDevices(i int, in *ObsInspect) {
	ss, sl := &k.rs.Slots[i], k.rs.slot(i)
	ov := k.o.VMs[ss.Node.String()]
	if ov == nil {
		return
	}
	for key, val := range in.Env {
		if !strings.HasPrefix(key, "CXL_") || !strings.HasSuffix(key, "_NUMA_NODE") || ov.Nodes == nil {
			continue
		}
		n, err := strconv.Atoi(val)
		if err != nil {
			continue // envDiffs reports it
		}
		if ov.Nodes[val].MemTotal == 0 {
			// This is a wait. The MemTotal check of O3 for the
			// predicted node says the same at every poll, and this
			// check says it only with the inspection.
			k.waitf("env of %s: %s=%d has no memory on %s (A44)", sl.Name, key, n, ss.Node)
		}
	}
	serial, kind, want := devNodeOf(sl)
	if want <= 0 {
		return
	}
	var devs []ObsCXLDev
	if ok, _, _ := rawPart(ov.CXLDevs, &devs); !ok {
		return
	}
	suffix := "_DAX"
	if kind == "pmem" {
		suffix = "_PATH"
	}
	val, ok := in.Env["CXL_"+serialKey(serial)+suffix]
	if !ok {
		return // envDiffs reports it
	}
	for j := range devs {
		if d := &devs[j]; d.Name == path.Base(val) && d.Kind == kind && d.serial() == serial {
			return
		}
	}
	k.failf("env of %s: CXL_%s%s=%s is no %s device of %s on %s now (stale, A44)", sl.Name, serialKey(serial), suffix, val, kind, formatSerial(serial), ss.Node)
}
