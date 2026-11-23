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

package kernel_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// TestListingUnreadable checks that a directory that cannot be listed is an
// error, and not an empty directory.
func TestListingUnreadable(t *testing.T) {
	t.Run("CXL devices", func(t *testing.T) {
		f, k := stackNode(t)
		makeLoop(t, f.P("bus/cxl/devices"))
		if _, err := k.FindMemdev(serial0); err == nil || errors.Is(err, kernel.ErrNotFound) {
			t.Fatalf("FindMemdev: %v", err)
		}
		if a, err := k.RegionsAbove("mem0"); err == nil || a != nil {
			t.Fatalf("RegionsAbove %v %v", a, err)
		}
		if s := observe(t, k); len(s.Errors) == 0 {
			t.Fatalf("no errors in the observation: %+v", s)
		}
	})
	t.Run("block devices", func(t *testing.T) {
		f, k := newNode(t)
		noErr(t, os.MkdirAll(f.P("class"), 0o755))
		makeLoop(t, f.P("class/block"))
		dev := f.DevRoot() + "/pmem0"
		h, err := k.Holder(dev)
		wantErr(t, err, nil, "the loop devices")
		if h != "" {
			t.Fatalf("holder %q", h)
		}
		_, err = k.ObserveTopology(context.Background())
		noErr(t, err)
	})
}

// TestFindMemdevSerialUnreadable checks that a memdev whose serial cannot be
// read makes FindMemdev unable to tell that a serial is absent. The other
// memdevs are still found.
func TestFindMemdevSerialUnreadable(t *testing.T) {
	f, k := stackNode(t)
	makeUnreadable(t, f, "bus/cxl/devices/mem0/serial")
	_, err := k.FindMemdev(serial0)
	wantErr(t, err, nil, "mem0: serial")
	if errors.Is(err, kernel.ErrNotFound) {
		t.Fatalf("FindMemdev: %v", err)
	}
	name, err := k.FindMemdev(serial1)
	noErr(t, err)
	if name != "mem1" {
		t.Fatalf("FindMemdev: %q", name)
	}
}

// TestWaitUnreadable checks that the waits tell about a failed read. A wait
// for the objects of one region returns the error at once. The wait for a
// memdev goes on, because the unreadable memdev may be another one, and its
// error names the failed read.
func TestWaitUnreadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, k := stackNode(t)
		r := "region0"
		dax, err := k.WaitDaxRegion(ctxTimeout(t, time.Minute), r)
		noErr(t, err)
		ctx := ctxTimeout(t, time.Minute)
		// a file that is no link cannot be read as one
		driver := f.P("bus/dax/devices/" + dax + "/driver")
		noErr(t, os.Remove(driver))
		noErr(t, os.WriteFile(driver, nil, 0o644))
		_, err = k.WaitDaxRegion(ctx, r)
		wantErr(t, err, syscall.EINVAL, r)
		makeLoop(t, f.P("bus/cxl/devices/"+r))
		_, err = k.WaitFirstDax(ctx, r)
		wantErr(t, err, syscall.ELOOP, r)
		noErr(t, ctx.Err())

		makeUnreadable(t, f, "bus/cxl/devices/mem0/serial")
		_, err = k.WaitMemdev(ctxTimeout(t, time.Second), serial0, kernel.MemdevBound)
		wantErr(t, err, context.DeadlineExceeded, "mem0: serial")
		name, err := k.WaitMemdev(ctx, serial1, kernel.MemdevBound)
		noErr(t, err)
		if name != "mem1" {
			t.Fatalf("WaitMemdev: %q", name)
		}
	})
}

// TestLookupUnreadable checks that an object that cannot be looked up is not
// taken as missing, so that it is not released or forgotten.
func TestLookupUnreadable(t *testing.T) {
	ctx := context.Background()
	t.Run("region", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		makeLoop(t, f.P("bus/cxl/devices/"+r))
		before := f.Commands()
		if err := k.DestroyRegion(ctx, r); err == nil {
			t.Fatal("DestroyRegion: no error")
		}
		if err := k.DeleteHollowRegion(r); err == nil {
			t.Fatal("DeleteHollowRegion: no error")
		}
		if err := k.EnableRegion(ctx, r); err == nil || errors.Is(err, kernel.ErrNotFound) {
			t.Fatalf("EnableRegion: %v", err)
		}
		if _, err := k.Region(r); errors.Is(err, kernel.ErrNotFound) {
			t.Fatalf("Region: %v", err)
		}
		if f.Commands() != before {
			t.Fatalf("commands:\n%s", f.CommandsSince(before))
		}
		_, err := k.ObserveTopology(ctx)
		wantErr(t, err, nil, r)
	})
	t.Run("dax device", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		dax, err := k.WaitDaxRegion(ctxTimeout(t, time.Minute), r)
		noErr(t, err)
		makeLoop(t, f.P("bus/dax/devices/"+dax))
		if _, err := k.DaxDevice(dax); err == nil || errors.Is(err, kernel.ErrNotFound) {
			t.Fatalf("DaxDevice: %v", err)
		}
	})
	t.Run("dax driver", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		dax, err := k.WaitDaxRegion(ctxTimeout(t, time.Minute), r)
		noErr(t, err)
		// a file that is no link cannot be read as one
		driver := f.P("bus/dax/devices/" + dax + "/driver")
		noErr(t, os.Remove(driver))
		noErr(t, os.WriteFile(driver, nil, 0o644))
		wantErr(t, k.UnbindDax(ctx, dax), nil, "unbind "+dax)
		_, err = k.DaxDevice(dax)
		wantErr(t, err, nil, dax+": driver")
	})
	t.Run("dax driver after the unbind", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		dax, err := k.WaitDaxRegion(ctxTimeout(t, time.Minute), r)
		noErr(t, err)
		driver := f.P("bus/dax/devices/" + dax + "/driver")
		f.After("write bus/dax/drivers/"+k.DaxDriver(dax)+"/unbind", func() {
			_ = os.Remove(driver)
			noErr(t, os.WriteFile(driver, nil, 0o644))
		})
		wantErr(t, k.UnbindDax(ctx, dax), nil, "unbind "+dax)
	})
	t.Run("memdev driver", func(t *testing.T) {
		f, k := newNode(t)
		makeLoop(t, f.P("bus/cxl/devices/mem0/driver"))
		wantErr(t, k.DisableMemdev(ctx, "mem0"), nil, "mem0/driver")
		_, err := k.ObserveTopology(ctx)
		wantErr(t, err, nil, "mem0/driver")
		// A memdev whose state is not known is not UNBOUND.
		if m := k.Memdev(serial0); m.State != kernel.MemdevAbsent {
			t.Errorf("memdev %+v", m)
		}
		_, err = k.WaitMemdev(ctxTimeout(t, 20*time.Millisecond), serial0, kernel.MemdevBound)
		wantErr(t, err, context.DeadlineExceeded, "mem0/driver")
	})
	t.Run("memdev driver at enable", func(t *testing.T) {
		f, k := newNode(t)
		makeLoop(t, f.P("bus/cxl/devices/mem0/driver"))
		before := f.Commands()
		wantErr(t, k.EnableMemdev(ctx, "mem0"), syscall.ELOOP, "mem0")
		if f.Commands() != before {
			t.Fatalf("commands:\n%s", f.CommandsSince(before))
		}
	})
	t.Run("region driver", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		makeLoop(t, f.P("bus/cxl/devices/"+r+"/driver"))
		before := f.Commands()
		// A caller may set a DISABLED region up anew, so a failed read must
		// not make a region DISABLED.
		info, err := k.Region(r)
		noErr(t, err)
		if info.State != kernel.RegionEnabled {
			t.Fatalf("state %s", info.State)
		}
		wantErr(t, k.EnableRegion(ctx, r), syscall.ELOOP, r)
		if f.Commands() != before {
			t.Fatalf("commands:\n%s", f.CommandsSince(before))
		}
		_, err = k.ObserveTopology(ctx)
		wantErr(t, err, syscall.ELOOP, r+"/driver")
	})
	t.Run("target decoder", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		f.Unplug(serial0)
		makeUnreadable(t, f, "bus/cxl/devices/"+r+"/target0")
		before := f.Commands()
		wantErr(t, k.DeleteHollowRegion(r), syscall.EISDIR, "cannot tell whether it is hollow")
		if f.Commands() != before {
			t.Fatalf("commands:\n%s", f.CommandsSince(before))
		}
	})
	t.Run("regions of a memdev", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		got, err := k.MemdevRegions("mem0")
		noErr(t, err)
		if !slices.Equal(got, []string{r}) {
			t.Fatalf("regions %v", got)
		}
		// A caller that makes a region or disables the memdev must not take
		// a region that it cannot read for no region.
		makeUnreadable(t, f, "bus/cxl/devices/"+r+"/target0")
		_, err = k.MemdevRegions("mem0")
		wantErr(t, err, syscall.EISDIR, r+"/target0")
		if got := k.Regions("mem0"); len(got) != 0 {
			t.Fatalf("regions %v", got)
		}
	})
	t.Run("namespace holder driver", func(t *testing.T) {
		f, k, dev := fsdaxNode(t)
		_ = dev
		nds := observe(t, k).Pmem
		nd := nds[0].Name
		var holder string
		for _, ns := range nds[0].Namespaces {
			if ns.Holder != "" {
				holder = ns.Holder
			}
		}
		makeLoop(t, f.P("bus/nd/devices/"+holder+"/driver"))
		_, why, err := k.ProbeNamespaces(nd)
		noErr(t, err)
		if !strings.Contains(why, holder+"/driver: ") || !strings.Contains(why, "too many levels") {
			t.Fatalf("why %q", why)
		}
	})
	t.Run("endpoint of a failed creation", func(t *testing.T) {
		f, k := newNode(t)
		d, err := k.RootDecoder("mem0", kernel.RegionRAM)
		noErr(t, err)
		ep := k.Memdev(serial0).Endpoint
		// a file that is no link cannot be read as one
		uport := f.P("bus/cxl/devices/" + ep + "/uport")
		noErr(t, os.Remove(uport))
		noErr(t, os.WriteFile(uport, nil, 0o644))
		f.FailCommand("cxl create-region", errors.New("injected"))
		_, err = k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionRAM})
		if err == nil || errors.Is(err, kernel.ErrEndpointNotReady) {
			t.Fatalf("CreateRegion: %v", err)
		}
	})
	t.Run("dax driver after the bind", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		dax, err := k.WaitDaxRegion(ctxTimeout(t, time.Minute), r)
		noErr(t, err)
		noErr(t, k.UnbindDax(ctx, dax))
		driver := f.P("bus/dax/devices/" + dax + "/driver")
		f.After("write bus/dax/drivers/"+kernel.DriverKmem+"/bind", func() {
			_ = os.Remove(driver)
			noErr(t, os.WriteFile(driver, nil, 0o644))
		})
		wantErr(t, k.BindDax(ctx, dax, kernel.DriverKmem), syscall.EINVAL, "bind "+dax)
	})
	t.Run("loop devices of an observation", func(t *testing.T) {
		f, k := newNode(t)
		noErr(t, os.MkdirAll(f.P("class"), 0o755))
		makeLoop(t, f.P("class/block"))
		s := observe(t, k)
		if !slices.ContainsFunc(s.Errors, func(e string) bool { return strings.HasPrefix(e, "loop devices: ") }) {
			t.Fatalf("errors %q", s.Errors)
		}
	})
	t.Run("memory block", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		noErr(t, k.WaitRegionBlocks(ctxTimeout(t, time.Minute), r))
		blocks, err := k.RegionBlocks(r)
		noErr(t, err)
		makeLoop(t, f.P(fmt.Sprintf("devices/system/memory/memory%d/state", blocks[0])))
		got, err := k.RegionBlocks(r)
		noErr(t, err)
		if !slices.Equal(got, blocks) {
			t.Fatalf("blocks %v, want %v", got, blocks)
		}
		before := f.Commands()
		if err := k.DestroyRegion(ctx, r); err == nil || f.Commands() != before {
			t.Fatalf("DestroyRegion: %v\n%s", err, f.CommandsSince(before))
		}
	})
	t.Run("memory zone", func(t *testing.T) {
		f, k := newNode(t)
		r := createRegion(t, k, "mem0", kernel.RegionRAM, 0)
		noErr(t, k.WaitRegionBlocks(ctxTimeout(t, time.Minute), r))
		blocks, err := k.RegionBlocks(r)
		noErr(t, err)
		noErr(t, k.OnlineBlocks(blocks, true))
		makeLoop(t, f.P(fmt.Sprintf("devices/system/memory/memory%d/valid_zones", blocks[0])))
		wantErr(t, k.OnlineBlocks(blocks, true), nil, "cannot tell its zone")
	})
}

// failingRdevice is a Sys whose LoopRdevice does not find the node of the
// loop device, after it has run before.
type failingRdevice struct {
	kernel.Sys
	before func()
}

func (s failingRdevice) LoopRdevice(string) (uint64, error) {
	s.before()
	return 0, fs.ErrNotExist
}

// TestLoopBackingUnreadable checks that a loop device whose backing cannot be
// read again is not taken as gone.
func TestLoopBackingUnreadable(t *testing.T) {
	f, k, dev := fsdaxNode(t)
	loop, err := k.ConfigureLoop(dev, false)
	noErr(t, err)
	t.Cleanup(func() { _ = loop.Close() })
	backing := f.P("block/loop0/loop/backing_file")
	content, err := os.ReadFile(backing)
	noErr(t, err)
	k.Sys = failingRdevice{Sys: k.Sys, before: func() {
		noErr(t, os.Remove(backing))
		noErr(t, os.Mkdir(backing, 0o755))
	}}
	t.Cleanup(func() {
		_ = os.Remove(backing)
		_ = os.WriteFile(backing, content, 0o644)
	})
	_, err = k.LoopBackingFile("loop0")
	wantErr(t, err, nil, "the block device of the backing file")
}
