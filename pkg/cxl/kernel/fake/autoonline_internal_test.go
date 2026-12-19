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
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// TestAutoOnlineNUMATotals checks that the NUMA totals are those of the
// blocks that are online once every simulated udev probe has ended. The
// probes online their blocks at the same time, and each one scans the blocks
// and publishes the totals: a scan that ends late must not overwrite the
// total of a newer scan.
func TestAutoOnlineNUMATotals(t *testing.T) {
	const blocks = 32
	for range 20 {
		f := New(t)
		f.AutoOnline = 1
		var list []int
		for b := 74; b < 74+blocks; b++ {
			list = append(list, b)
		}
		f.AddBlocks(list...)
		for _, b := range list {
			f.udevOnline(b)
		}
		f.probes.Wait()
		bs := f.blockSize()
		want := "Node 2 MemTotal:       " + strconv.FormatUint(blocks*bs>>10, 10) + " kB"
		if got := strings.TrimSpace(f.Read("devices/system/node/node2/meminfo")); got != want {
			t.Fatalf("meminfo %q, want %q", got, want)
		}
	}
}

// TestAutoOnlineRemovedBlock checks that a simulated udev probe does not
// bring a memory block back after kmem removed it. The probe reads the state
// of the block a moment after its hot-add, and the unbind of kmem may remove
// the block between the read and the write. A block that the probe onlined
// first stays, as the kernel keeps online memory. A block that the probe
// wrote after its removal has no node directory, which addBlocks creates.
func TestAutoOnlineRemovedBlock(t *testing.T) {
	for delay := time.Duration(0); delay <= 3*time.Millisecond; delay += 250 * time.Microsecond {
		f := New(t)
		f.AutoOnline = 1
		if name := f.Plug(MemdevSpec{Serial: 1}); name != "mem0" {
			t.Fatalf("plugged %s, expected mem0", name)
		}
		k := f.Kernel()
		d, err := k.RootDecoder("mem0", kernel.RegionRAM)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionRAM}); err != nil {
			t.Fatal(err)
		}
		// The hot-add of kmem started a probe for each block of dax0.0.
		time.Sleep(delay)
		f.setDaxDriver("dax0.0", "")
		f.probes.Wait()
		for _, b := range []int{74, 75} {
			if f.Exists(blockRel(b)) && !f.Exists(blockRel(b)+"/node2") {
				t.Fatalf("delay %v: memory%d is back after kmem removed it", delay, b)
			}
		}
	}
}
