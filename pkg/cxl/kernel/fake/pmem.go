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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// This file models the persistent memory of the fake. A pmem region has an nd
// region on the nd bus of nvdimm-bridge0. The fake probes it in the kernel's
// order: it binds the region, registers the namespace from the labels or as
// the seed, and adds the pfn device and its block device last. The file also
// models ndctl create-namespace. The labels and the data of a memdev outlive
// its regions and reboots.

// dataOffset is the offset of the data in an fsdax namespace with map mem.
// The block device of such a namespace is that much smaller than the
// namespace.
const dataOffset = 2 << 20

// ndRel returns the sysfs directory of the nd region of a CXL region,
// relative to the sysfs root.
func ndRel(region string) string {
	return ndBus + "/" + region
}

// regionSerial returns the serial of a region's memdev. The result is false
// if the region has no memdev.
func (f *Fake) regionSerial(region string) (uint64, bool) {
	for _, t := range f.targets(region) {
		if m := f.memdevByEndpoint(t); m != nil {
			return m.spec.Serial, true
		}
	}
	return 0, false
}

// Labels tells whether the labels of the memdev with the serial hold an fsdax
// namespace.
func (f *Fake) Labels(serial uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.labels[serial]
}

// SetLabels sets whether the labels of the memdev with the serial hold an
// fsdax namespace.
func (f *Fake) SetLabels(serial uint64, fsdax bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.labels[serial] = fsdax
}

// makeNdRegion makes the nd region of a pmem region and probes it. If
// PmemDelay is 0, it probes before it returns. Otherwise it probes in the
// background.
func (f *Fake) makeNdRegion(region string) {
	f.Write("bus/cxl/devices/"+region+"/pmem_"+region+"/uevent", "")
	size := f.Read("bus/cxl/devices/" + region + "/size")
	n, _ := strconv.ParseUint(strings.TrimPrefix(size, "0x"), 16, 64)
	f.Write(ndRel(region)+"/size", strconv.FormatUint(n, 10))
	f.LinkTo("bus/nd/devices/"+region, ndRel(region))
	serial, _ := f.regionSerial(region)
	gen := f.nextNdGen(region)
	if f.PmemDelay <= 0 {
		f.probeNdRegion(region, gen, serial, n)
		return
	}
	f.probes.Go(func() {
		f.probeNdRegion(region, gen, serial, n)
	})
}

// nextNdGen advances the generation of the nd region of a CXL region and
// returns the new generation. Probes of older generations stop.
func (f *Fake) nextNdGen(region string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ndGen[region]++
	return f.ndGen[region]
}

// ndProbing tells whether the probe of generation gen may go on. It returns
// true if the nd region of a CXL region exists and has generation gen. It
// returns false for a removed nd region, and for one that was removed and
// made again under the same name.
func (f *Fake) ndProbing(region string, gen int) bool {
	f.mu.Lock()
	cur := f.ndGen[region]
	f.mu.Unlock()
	return cur == gen && f.Exists(ndRel(region))
}

// probeNdRegion makes the nd region and its namespace appear in the kernel's
// order. First it binds the region. Then it adds namespaceN.0, from the labels
// or as the seed. Last it adds the pfn device and the block device of an
// fsdax namespace. It stops as soon as the nd region no longer has generation
// gen.
func (f *Fake) probeNdRegion(region string, gen int, serial, size uint64) {
	nd := ndRel(region)
	time.Sleep(f.PmemDelay)
	if !f.ndProbing(region, gen) {
		return
	}
	f.Write(nd+"/init_namespaces", "1/1")
	f.LinkTo(nd+"/driver", "bus/nd/drivers/nd_region")
	time.Sleep(f.PmemDelay)
	if !f.ndProbing(region, gen) {
		return
	}
	ns := nd + "/namespace" + strings.TrimPrefix(region, "region") + ".0"
	f.Write(ns+"/holder", "")
	f.Write(ns+"/mode", "raw")
	f.LinkTo("bus/nd/devices/"+filepath.Base(ns), ns)
	if !f.Labels(serial) {
		f.Write(ns+"/size", "0")
		return
	}
	// nd_pmem probes the namespace first, and the pfn device claims it
	// later.
	f.Write(ns+"/size", strconv.FormatUint(size, 10))
	f.LinkTo(ns+"/driver", "bus/nd/drivers/nd_pmem")
	time.Sleep(f.PmemDelay)
	if f.ndProbing(region, gen) {
		f.Fsdax(region, "pfn"+strings.TrimPrefix(region, "region")+".1")
	}
}

// Fsdax turns namespaceN.0 of the nd region of a CXL region into an fsdax
// namespace with map mem, held by the pfn device. It gives the namespace a
// block device pmemK, with the next free name and the next device numbers,
// and returns the block device (/dev/pmemK). The kernel names the block device
// after the id of the nd region (nvdimm_namespace_disk_name), so no two
// namespaces get the same name. The fake chooses the name and publishes the
// class link under one lock.
func (f *Fake) Fsdax(region, pfn string) string {
	nd := ndRel(region)
	ns := nd + "/namespace" + strings.TrimPrefix(region, "region") + ".0"
	size, _ := strconv.ParseUint(f.Read(nd+"/size"), 10, 64)
	f.Write(ns+"/size", strconv.FormatUint(size, 10))
	f.Write(ns+"/holder", pfn)
	f.Write(ns+"/mode", "memory")
	f.Remove(ns + "/driver")
	f.LinkTo("bus/nd/devices/"+filepath.Base(ns), ns)
	pd := nd + "/" + pfn
	f.Write(pd+"/mode", "ram")
	f.LinkTo("bus/nd/devices/"+pfn, pd)
	f.LinkTo(pd+"/driver", "bus/nd/drivers/nd_pmem")
	serial, _ := f.regionSerial(region)
	if m, _ := filepath.Glob(f.P(pd + "/block/pmem*")); len(m) > 0 {
		dev := filepath.Join(f.DevRoot(), filepath.Base(m[0]))
		f.mnt.addBlockDevice(dev, serial)
		return dev
	}
	// The name is free until its class link exists, and the minor is taken
	// once. Two probes must not choose the same name.
	f.pmemMu.Lock()
	defer f.pmemMu.Unlock()
	blk := f.freeName("class/block/pmem", 0)
	minor := f.pmemMinor
	f.pmemMinor++
	dev := fmt.Sprintf("%d:%d", pmemMajor, minor)
	f.mnt.addBlockDevice(filepath.Join(f.DevRoot(), blk), serial)
	f.Write("dev/block/"+dev+"/uevent", "MAJOR="+strconv.Itoa(pmemMajor)+"\nMINOR="+strconv.Itoa(minor)+"\nDEVNAME="+blk)
	// An observer finds the block device by this directory, so the
	// directory appears complete and after the device node.
	const hidden = "/.block/"
	f.Write(pd+hidden+blk+"/dev", dev)
	f.Write(pd+hidden+blk+"/size", strconv.FormatUint((size-dataOffset)/512, 10))
	f.Write(pd+hidden+blk+"/ro", "0")
	if err := os.Rename(f.P(pd+hidden), f.P(pd+"/block")); err != nil {
		f.tb.Fatal(err)
	}
	f.LinkTo("class/block/"+blk, pd+"/block/"+blk)
	return filepath.Join(f.DevRoot(), blk)
}

// removeNdRegion removes the nd region of a CXL region together with its
// namespaces, pfn devices and block devices. The labels stay.
func (f *Fake) removeNdRegion(region string) {
	nd := ndRel(region)
	if !f.Exists(nd) {
		return
	}
	f.nextNdGen(region)
	m, _ := filepath.Glob(f.P(nd + "/*/block/*"))
	for _, p := range m {
		blk := filepath.Base(p)
		dev := strings.TrimSpace(readFile(p + "/dev"))
		f.Remove("class/block/" + blk)
		if dev != "" {
			f.Remove("dev/block/" + dev)
		}
		f.mnt.removeBlockDevice(filepath.Join(f.DevRoot(), blk))
	}
	links, _ := filepath.Glob(f.P("bus/nd/devices/*"))
	for _, l := range links {
		if real, err := filepath.EvalSymlinks(l); err != nil || real == f.P(nd) || strings.HasPrefix(real, f.P(nd)+"/") {
			_ = os.Remove(l)
		}
	}
	f.Remove(nd)
	f.Remove("bus/cxl/devices/" + region + "/pmem_" + region)
}

// createNamespace runs ndctl create-namespace -f -r <nd region> -m fsdax
// -M mem [-e <namespace>]. It writes an fsdax namespace to the labels.
func (f *Fake) createNamespace(args []string) (string, error) {
	opts := parseArgs(args)
	region := opts["-r"]
	if !f.Exists(ndRel(region)) {
		return "", fmt.Errorf("ndctl: create-namespace: %s: no such region", region)
	}
	if serial, ok := f.regionSerial(region); ok {
		f.SetLabels(serial, true)
	}
	dev := f.Fsdax(region, "pfn"+strings.TrimPrefix(region, "region")+".0")
	ns := "namespace" + strings.TrimPrefix(region, "region") + ".0"
	size, _ := strconv.ParseUint(f.Read(ndRel(region)+"/size"), 10, 64)
	return fmt.Sprintf(`{"dev":"%s","mode":"fsdax","map":"mem","size":%d,"uuid":"ac26f016-7aa3-446c-8719-78f2d546ebed","sector_size":512,"align":2097152,"blockdev":"%s"}`,
		ns, size-dataOffset, filepath.Base(dev)) + "\n", nil
}

// RenamePmem gives the block device of a region's fsdax namespace the name
// and the device numbers dev ("259:N") and returns its device node. A new
// boot or a new probe can rename a block device in the same way.
func (f *Fake) RenamePmem(region, name, dev string) string {
	f.tb.Helper()
	m, _ := filepath.Glob(f.P(ndRel(region) + "/pfn*/block/pmem*"))
	if len(m) == 0 {
		f.tb.Fatalf("%s has no fsdax block device", region)
	}
	old := m[0]
	pfn, _ := filepath.Rel(f.SysRoot(), filepath.Dir(filepath.Dir(old)))
	size := strings.TrimSpace(readFile(old + "/size"))
	oldName := filepath.Base(old)
	if num := strings.TrimSpace(readFile(old + "/dev")); num != "" {
		f.Remove("dev/block/" + num)
	}
	f.Remove("class/block/" + oldName)
	_ = os.RemoveAll(old)
	f.mnt.mu.Lock()
	serial := f.mnt.devices[filepath.Join(f.DevRoot(), oldName)]
	f.mnt.mu.Unlock()
	f.mnt.removeBlockDevice(filepath.Join(f.DevRoot(), oldName))
	f.Write(pfn+"/block/"+name+"/dev", dev)
	f.Write(pfn+"/block/"+name+"/size", size)
	f.LinkTo("class/block/"+name, pfn+"/block/"+name)
	ma, mi, _ := strings.Cut(dev, ":")
	f.Write("dev/block/"+dev+"/uevent", "MAJOR="+ma+"\nMINOR="+mi+"\nDEVNAME="+name)
	f.mnt.addBlockDevice(filepath.Join(f.DevRoot(), name), serial)
	return filepath.Join(f.DevRoot(), name)
}
