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
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// charRegions returns a snapshot with two regions of memdevs that the
// driver does not manage: region0 on node 2 and region1 on node 3. The
// snapshot has the NUMA nodes 0, 2 and 3.
func charRegions() *kernel.Snapshot {
	s := &kernel.Snapshot{NUMANodes: pubNodes(0, 2, 3), Memdevs: []kernel.MemdevInfo{pubMem("mem0", 0xb0, 1<<30, 0), pubMem("mem1", 0xb1, 1<<30, 0)}}
	pubRegion(s, "region0", 2, 1<<30, 0xb0)
	pubRegion(s, "region1", 3, 1<<30, 0xb1)
	return s
}

// TestCharIgnoreRegions checks that a region in ignoreRegions is not
// published and that the driver logs the reason at klog V(4). The node of
// the ignored region still counts as a CXL node, not as DRAM.
func TestCharIgnoreRegions(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	cfg := PublishConfig{IgnoreRegions: []string{"region0"}}
	devs := BuildDevices(cfg, charRegions(), nil, nil, nil)
	if got := pubNames(devs); !slices.Equal(got, []string{"dram", "region1-numa3"}) {
		t.Fatalf("published %v", got)
	}
	if dram := devs[device.DRAMDeviceName].Dev.(*DRAM); !slices.Equal(dram.NUMANodes, []int{0}) {
		t.Fatalf("DRAM nodes %v: the node of an ignored region is not DRAM", dram.NUMANodes)
	}
	wantLogLineText(t, logs(), `- ignoring region device "region0": region name "region0"`)
}

// TestCharIgnoreNodes checks that a region on a node in ignoreNUMANodes is
// not published and that the driver logs the reason at klog V(4). If both
// ignoreRegions and ignoreNUMANodes refuse a region, the driver logs only
// the ignoreRegions reason.
func TestCharIgnoreNodes(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	cfg := PublishConfig{IgnoreNUMANodes: []int{3}}
	devs := BuildDevices(cfg, charRegions(), nil, nil, nil)
	if got := pubNames(devs); !slices.Equal(got, []string{"dram", "region0-numa2"}) {
		t.Fatalf("published %v", got)
	}
	wantLogLineText(t, logs(), `- ignoring region device "region1": region is on NUMA node 3`)

	logs = klogtest.Capture(t, 4)
	cfg = PublishConfig{IgnoreRegions: []string{"region0"}, IgnoreNUMANodes: []int{2}}
	devs = BuildDevices(cfg, charRegions(), nil, nil, nil)
	if got := pubNames(devs); !slices.Equal(got, []string{"dram", "region1-numa3"}) {
		t.Fatalf("published %v", got)
	}
	out := logs()
	wantLogLineText(t, out, `- ignoring region device "region0": region name "region0"`)
	if strings.Contains(out, "region is on NUMA node 2") {
		t.Fatalf("region0 logged with a second reason:\n%s", out)
	}
}

// TestCharPublishOrder checks that the node's ResourceSlice lists the
// scanned devices sorted by name, so two Resources calls return equal
// results. It also checks that a periodic rescan that finds the same
// devices does not log a change.
func TestCharPublishOrder(t *testing.T) {
	names := []string{"memdev-a5", device.DRAMDeviceName, "memdev-a1", "region0-numa2", device.LeaseDeviceName}
	devs := devicesInfo{
		"memdev-a5":            {Name: "memdev-a5", Dev: &Memdev{Name: "mem5", Serial: 0xa5, Size: 1 << 30, NUMAAffinity: -1, BlockSize: pubBlockSize}},
		device.DRAMDeviceName:  {Name: device.DRAMDeviceName, Dev: &DRAM{NUMANodes: []int{0}, Size: 1 << 30}},
		"memdev-a1":            {Name: "memdev-a1", Dev: &Memdev{Name: "mem1", Serial: 0xa1, Size: 1 << 30, NUMAAffinity: -1, BlockSize: pubBlockSize}},
		"region0-numa2":        {Name: "region0-numa2", Dev: &Region{Name: "region0", Size: 1 << 30, NUMANode: 2}},
		device.LeaseDeviceName: {Name: device.LeaseDeviceName, Dev: &Lease{}},
	}
	p := pubPublisher(t, publishOptions{NodeName: pubNode})
	p.SetDevices(devs)
	order := func() []string {
		var out []string
		for _, d := range p.Resources().Pools[pubNode].Slices[0].Devices {
			out = append(out, d.Name)
		}
		return out
	}
	want := slices.Sorted(slices.Values(names))
	if first, second := order(), order(); !slices.Equal(first, want) || !slices.Equal(second, want) {
		t.Fatalf("published %v and %v, expected %v in that order", first, second, want)
	}
	if !reflect.DeepEqual(p.Resources(), p.Resources()) {
		t.Fatal("two calls of Resources differ")
	}

	q := pubPublisher(t, publishOptions{
		Config:   PublishConfig{IgnoreDRAM: true, PublishLeaseDevice: true},
		NodeName: pubNode,
		Scan:     pubNoScan,
	})
	q.Rescan(context.Background(), false)
	logs := klogtest.Capture(t, 4)
	q.Rescan(context.Background(), true)
	out := logs()
	if strings.Contains(out, "the periodic rescan changed the devices") {
		t.Fatalf("a periodic rescan of the same devices changed them:\n%s", out)
	}
	wantLogLineText(t, out, "publisher: rescanning devices")
}

// TestCharPersistentCapacityOfRAMMemdev checks that the driver publishes a
// memdev with RAM and persistent capacity as an unshared local memdev with
// its RAM size. The driver logs the unused persistent capacity at klog
// V(3).
func TestCharPersistentCapacityOfRAMMemdev(t *testing.T) {
	logs := klogtest.Capture(t, 3)
	m := pubMemdev()
	m.PmemSize = 256 * pubMiB
	devs := BuildDevices(PublishConfig{IgnoreDRAM: true, local: LocalConfig{Managed: true}}, &kernel.Snapshot{Memdevs: []kernel.MemdevInfo{m}}, nil, nil,
		&localRecords{BlockSize: pubBlockSize})
	dev, ok := devs[pubLocalDeviceName]
	if !ok {
		t.Fatalf("published %v", pubNames(devs))
	}
	md, ok := dev.Dev.(*Memdev)
	if !ok || md.Persistent || md.Size != pubRegionSize || md.BlockSize != pubBlockSize {
		t.Fatalf("memdev %+v", dev.Dev)
	}
	attrs := LocalMemdevDevice(pubLocalDeviceName, md).Attributes
	if p := attrs[device.AttrPersistent].BoolValue; p == nil || *p {
		t.Fatalf("attributes %+v", attrs)
	}
	if bs := attrs[device.AttrMemoryBlockSize].IntValue; bs == nil || *bs != pubBlockSize {
		t.Fatalf("attributes %+v", attrs)
	}
	wantLogLineText(t, logs(), `- memdev "mem0": persistent capacity of a memdev with RAM capacity is not used`)
}
