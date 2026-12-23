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

package fake_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"fmt"

	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// cut runs fn and tells whether it stopped with ErrCut.
func cut(t *testing.T, fn func()) (stopped bool) {
	t.Helper()
	defer func() {
		switch r := recover(); r {
		case nil:
		case fake.ErrCut:
			stopped = true
		default:
			panic(r)
		}
	}()
	fn()
	return false
}

// TestHooks checks the hooks that tests can set on the fake. A hook stops the
// process before or after a command or a write, makes a command or a write
// fail, or runs a function before or after a write. Each hook fires once.
func TestHooks(t *testing.T) {
	f := fake.New(t)
	f.Plug(fake.MemdevSpec{Serial: 0xc1}) // mem0
	k := f.Kernel()
	ctx := context.Background()
	req := kernel.CreateRegionRequest{Memdev: "mem0", Decoder: "decoder0.0", Type: kernel.RegionRAM}

	f.CutBefore("cxl create-region")
	if !cut(t, func() { _, _ = k.CreateRegion(ctx, req) }) || strings.Contains(f.Commands(), "create-region") {
		t.Fatalf("not stopped before:\n%s", f.Commands())
	}
	f.CutAfter("cxl create-region")
	if !cut(t, func() { _, _ = k.CreateRegion(ctx, req) }) || !f.Exists("bus/cxl/devices/region0") {
		t.Fatalf("not stopped after:\n%s", f.Commands())
	}
	f.FailCommand("cxl disable-region", fake.ErrAddDev, nil)
	if err := k.DisableRegion(ctx, "region0"); !errors.Is(err, fake.ErrAddDev) {
		t.Fatalf("expected the failure, got %v", err)
	}
	if err := k.DisableRegion(ctx, "region0"); err != nil {
		t.Fatalf("the second disable-region failed: %v", err)
	}
	noErr(t, k.EnableRegion(ctx, "region0"))
	f.FailWrite("bus/dax/devices/dax0.0/size", syscall.EIO)
	noErr(t, k.UnbindDax(ctx, "dax0.0"))
	if err := k.ResizeDaxDevice(ctx, "dax0.0", 2<<20); !errors.Is(err, syscall.EIO) {
		t.Fatalf("expected the write failure, got %v", err)
	}
	var order []string
	f.Before("write bus/dax/devices/dax0.0/size", func() { order = append(order, "before") })
	f.After("write bus/dax/devices/dax0.0/size", func() { order = append(order, "after") })
	noErr(t, k.ResizeDaxDevice(ctx, "dax0.0", 2<<20))
	noErr(t, k.ResizeDaxDevice(ctx, "dax0.0", 4<<20))
	if strings.Join(order, ",") != "before,after" {
		t.Fatalf("hooks %v", order)
	}
	f.CutAfter("write bus/dax/devices/dax0.0/size 0")
	if !cut(t, func() { _ = k.ResizeDaxDevice(ctx, "dax0.0", 0) }) || f.DaxSize("dax0.0") != 0 {
		t.Fatalf("not stopped after the write: size %d", f.DaxSize("dax0.0"))
	}
	// Check the stop after a mount at a target.
	dir := filepath.Join(t.TempDir(), "m")
	noErr(t, os.MkdirAll(dir, 0o755))
	f.CutMount(dir)
	if !cut(t, func() { _ = k.Mount("tmpfs", dir, "tmpfs", 0, "") }) || len(f.MountTable()) != 1 {
		t.Fatalf("not stopped after the mount: %+v", f.MountTable())
	}
}

// TestReboot checks that a reboot gives the node a new boot id and removes the
// regions, dax devices, memory blocks and mounts of the old boot. The memdevs
// come up enabled again.
func TestReboot(t *testing.T) {
	f := fake.New(t)
	f.Plug(fake.MemdevSpec{Serial: 0xc1})
	k := f.Kernel()
	ctx := context.Background()
	d, err := k.RootDecoder("mem0", kernel.RegionRAM)
	noErr(t, err)
	_, err = k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionRAM})
	noErr(t, err)
	noErr(t, k.OnlineBlocks([]int{74}, true))
	boot := f.BootID()
	f.Reboot()
	s, err := k.Observe(ctx)
	noErr(t, err)
	if b, _ := k.BootID(); b == boot || len(s.Regions) != 0 || len(s.DaxDevices) != 0 || f.BlockState(74) != "" || len(s.Memdevs) != 1 || s.Memdevs[0].State != kernel.MemdevReady {
		t.Fatalf("after the reboot: %+v", s)
	}
	if st := f.Stack("port1"); len(st) != 0 {
		t.Fatalf("port1 after the reboot %v", st)
	}
	if n, _ := s.NUMANode(2); n.HasMemory {
		t.Fatalf("node 2 has memory after the reboot")
	}
}

// TestKernelRules checks that the fake follows these kernel rules, which the
// package guards against:
//   - Offlining an offline memory block fails with EINVAL.
//   - disable-region offlines the memory of kmem and fails if it cannot.
//   - Binding device_dax without its id fails with ENODEV.
//   - The mapping of a bound dax device can be written.
//   - delete_region deletes a bound region. It is a violation if the region
//     is not hollow.
//   - A mount that would change the read-only state of a superblock fails
//     with EBUSY.
func TestKernelRules(t *testing.T) {
	f := fake.New(t)
	f.Plug(fake.MemdevSpec{Serial: 0xc1}) // mem0
	k := f.Kernel()
	ctx := context.Background()
	write := func(rel, val string) error { return f.WriteAttr(f.P(rel), val) }
	region, err := k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: "decoder0.0", Type: kernel.RegionRAM})
	noErr(t, err)
	if err := write("devices/system/memory/memory74/state", kernel.BlockStateOffline); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("offline of an offline block: %v", err)
	}
	noErr(t, k.OnlineBlocks([]int{74}, true))
	f.FailWrite("devices/system/memory/memory74/state", syscall.EBUSY)
	if _, err := f.Exec(ctx, "cxl", "disable-region", region); !errors.Is(err, syscall.EBUSY) || f.BlockState(74) != kernel.BlockStateOnline {
		t.Fatalf("disable-region with memory that cannot be offlined: %v, memory74 %q", err, f.BlockState(74))
	}
	if _, err := f.Exec(ctx, "cxl", "disable-region", region); err != nil || f.BlockState(74) != "" || f.DaxExists("dax0.0") {
		t.Fatalf("disable-region: %v, memory74 %q", err, f.BlockState(74))
	}

	_, err = f.Exec(ctx, "cxl", "enable-region", region)
	noErr(t, err)
	noErr(t, k.ResizeDaxDevice(ctx, "dax0.0", 2<<20))
	if err := write("bus/dax/drivers/"+kernel.DriverDeviceDax+"/bind", "dax0.0"); !errors.Is(err, syscall.ENODEV) {
		t.Fatalf("bind of device_dax without the id: %v", err)
	}
	noErr(t, k.BindDax(ctx, "dax0.0", kernel.DriverDeviceDax))
	g := f.Gaps(region)[0]
	noErr(t, write("bus/dax/devices/dax0.0/mapping", fmt.Sprintf("%#x-%#x", g.Start, g.Start+2<<20-1)))
	if size := f.DaxSize("dax0.0"); size != 4<<20 {
		t.Fatalf("size %d after the mapping of a bound device", size)
	}
	noErr(t, write("bus/cxl/devices/decoder0.0/delete_region", region))
	if v := f.Violations(); f.Exists("bus/cxl/devices/"+region) || f.DaxExists("dax0.0") || len(v) != 1 {
		t.Fatalf("delete_region of a bound region: violations %q", v)
	}

	source := filepath.Join(f.DevRoot(), "pmem9")
	targets := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	for _, d := range targets {
		noErr(t, os.MkdirAll(d, 0o755))
	}
	noErr(t, k.Mount(source, targets[0], "erofs", syscall.MS_RDONLY, ""))
	if err := k.Mount(source, targets[1], "erofs", 0, ""); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("read-write mount of a read-only superblock: %v", err)
	}
	if err := k.FSMount(source, targets[1], "erofs", true, nil); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("read-write fsmount of a read-only superblock: %v", err)
	}
	noErr(t, k.FSMount(source, targets[1], "erofs", false, nil))
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestDaxMinorsReused checks that disabling a region frees the minors of its
// dax devices, so that enabling it again gives the device the same number.
func TestDaxMinorsReused(t *testing.T) {
	f := fake.New(t)
	f.Plug(fake.MemdevSpec{Serial: 0xc1}) // mem0
	ctx := context.Background()
	region, err := f.Kernel().CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: "decoder0.0", Type: kernel.RegionRAM})
	noErr(t, err)
	num := f.Read("bus/dax/devices/dax0.0/dev")
	_, err = f.Exec(ctx, "cxl", "disable-region", region)
	noErr(t, err)
	_, err = f.Exec(ctx, "cxl", "enable-region", region)
	noErr(t, err)
	if got := f.Read("bus/dax/devices/dax0.0/dev"); got != num || num == "" {
		t.Fatalf("dax0.0 has device number %q after enable-region, was %q", got, num)
	}
}

// TestMountFlags checks that a mount is read-write unless MS_RDONLY is set.
func TestMountFlags(t *testing.T) {
	f := fake.New(t)
	k := f.Kernel()
	source := filepath.Join(f.DevRoot(), "pmem9")
	targets := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	for _, d := range targets {
		noErr(t, os.MkdirAll(d, 0o755))
	}
	noErr(t, k.Mount(source, targets[0], "ext4", 0, ""))
	noErr(t, k.Mount(source, targets[1], "ext4", 0, ""))
	for _, mi := range f.MountTable() {
		if mi.SuperReadOnly() || mi.MountFlags[0] != "rw" {
			t.Fatalf("a mount without MS_RDONLY: %+v", mi)
		}
	}
}

// TestRemountForeign checks that a remount changes the superblock in the
// mount namespaces of other processes, as in the kernel.
func TestRemountForeign(t *testing.T) {
	f := fake.New(t)
	k := f.Kernel()
	source := filepath.Join(f.DevRoot(), "pmem9")
	target := filepath.Join(t.TempDir(), "a")
	noErr(t, os.MkdirAll(target, 0o755))
	noErr(t, k.FSMount(source, target, "ext4", true, nil))
	f.AddForeign(300, source, "/run/cxl/fs/x", "ext4", false)
	noErr(t, k.Remount(target, false))
	data, err := os.ReadFile(filepath.Join(f.ProcRoot(), "300", "mountinfo"))
	noErr(t, err)
	mounts, err := kernel.ParseMountInfo(strings.NewReader(string(data)))
	noErr(t, err)
	if len(mounts) != 1 || !mounts[0].SuperReadOnly() {
		t.Fatalf("mounts in the other namespace after the remount: %+v", mounts)
	}
}

// TestRemountWriters checks that a remount read-only fails while a file is
// open for writing under any mount of the superblock, also in the mount
// namespace of another process.
func TestRemountWriters(t *testing.T) {
	f := fake.New(t)
	k := f.Kernel()
	source := filepath.Join(f.DevRoot(), "pmem9")
	target := filepath.Join(t.TempDir(), "a")
	noErr(t, os.MkdirAll(target, 0o755))
	noErr(t, k.FSMount(source, target, "ext4", true, nil))
	f.AddForeign(300, source, "/run/cxl/fs/x", "ext4", false)
	f.SetWriting("/run/cxl/fs/x", true)
	if err := k.Remount(target, false); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("remount read-only with a writer in another namespace: %v, want EBUSY", err)
	}
	f.SetWriting("/run/cxl/fs/x", false)
	noErr(t, k.Remount(target, false))
}

// TestAutoclearForeign checks that an autoclear loop device stays while a
// mount in another mount namespace uses it, and goes away with that mount.
func TestAutoclearForeign(t *testing.T) {
	f := fake.New(t)
	k := f.Kernel()
	noErr(t, os.MkdirAll(f.DevRoot(), 0o755))
	image := filepath.Join(t.TempDir(), "image")
	noErr(t, os.WriteFile(image, make([]byte, 4096), 0o644))
	loop, err := k.ConfigureLoop(image, false)
	noErr(t, err)
	target := filepath.Join(t.TempDir(), "a")
	noErr(t, os.MkdirAll(target, 0o755))
	noErr(t, k.Mount(loop.Path(), target, "erofs", syscall.MS_RDONLY, ""))
	noErr(t, loop.Close())
	f.AddForeign(300, loop.Path(), "/run/cxl/fs/x", "erofs", true)
	noErr(t, k.Unmount(target))
	if _, err := os.Lstat(loop.Path()); err != nil {
		t.Fatalf("the loop device is gone while a container mounts it: %v", err)
	}
	f.RemoveForeign(300)
	if _, err := os.Lstat(loop.Path()); err == nil {
		t.Fatal("the loop device stays after the last mount is gone")
	}
}

// TestRegionCapacity checks that the regions of a memdev share its capacity:
// a region needs free capacity, and destroying a region frees it.
func TestRegionCapacity(t *testing.T) {
	f := fake.New(t)
	f.Plug(fake.MemdevSpec{Serial: 0xc1, Ram: 512 << 20}) // mem0
	k := f.Kernel()
	ctx := context.Background()
	create := func(size uint64) (string, error) {
		return k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: "decoder0.0", Type: kernel.RegionRAM, Size: size})
	}
	_, err := create(256 << 20)
	noErr(t, err)
	if _, err := create(512 << 20); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("a region larger than the free capacity: got error %v, want ENOSPC", err)
	}
	second, err := create(0)
	noErr(t, err)
	if got := f.Read("bus/cxl/devices/" + second + "/size"); got != "0x10000000" {
		t.Fatalf("the default size of the second region is %s, want the free 256 MiB", got)
	}
	if _, err := create(0); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("a region without free capacity: got error %v, want ENOSPC", err)
	}
	_, err = k.DestroyRegionInOrder(ctx, "mem0", second)
	noErr(t, err)
	if _, err := create(256 << 20); err != nil {
		t.Fatalf("a region in the capacity of a destroyed region: %v", err)
	}
}

// TestAutoclearOpen checks that an autoclear loop device stays while the
// handle of ConfigureLoop is open, and goes away at the last close.
func TestAutoclearOpen(t *testing.T) {
	f := fake.New(t)
	k := f.Kernel()
	noErr(t, os.MkdirAll(f.DevRoot(), 0o755))
	image := filepath.Join(t.TempDir(), "image")
	noErr(t, os.WriteFile(image, make([]byte, 4096), 0o644))
	loop, err := k.ConfigureLoop(image, false)
	noErr(t, err)
	target := filepath.Join(t.TempDir(), "a")
	noErr(t, os.MkdirAll(target, 0o755))
	noErr(t, k.Mount(loop.Path(), target, "erofs", syscall.MS_RDONLY, ""))
	noErr(t, k.Unmount(target))
	if _, err := os.Lstat(loop.Path()); err != nil {
		t.Fatalf("the loop device is gone while its handle is open: %v", err)
	}
	noErr(t, loop.Close())
	if _, err := os.Lstat(loop.Path()); err == nil {
		t.Fatal("the loop device stays after the last close")
	}
}

// endpoints returns the names of the endpoint ports.
func endpoints(f *fake.Fake) []string {
	m, _ := filepath.Glob(f.P("bus/cxl/devices/endpoint*"))
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	return m
}

// waitReady waits until the memdevs are READY and returns their endpoints.
func waitReady(t *testing.T, f *fake.Fake, serials ...uint64) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var eps []string
	for _, s := range serials {
		_, err := f.Kernel().WaitMemdev(ctx, s, kernel.MemdevReady)
		noErr(t, err)
		eps = append(eps, f.Kernel().Memdev(s).Endpoint)
	}
	return eps
}

// TestEndpointProbesShareSwitch checks that delayed probes of memdevs behind
// a switch create one switch port, and that every memdev gets an endpoint.
func TestEndpointProbesShareSwitch(t *testing.T) {
	for range 10 {
		f := fake.New(t)
		f.EndpointDelay = 5 * time.Millisecond
		ports, _ := filepath.Glob(f.P("bus/cxl/devices/port*"))
		var serials []uint64
		for s := uint64(1); s <= 6; s++ {
			f.Plug(fake.MemdevSpec{Serial: s, Switch: true})
			serials = append(serials, s)
		}
		waitReady(t, f, serials...)
		after, _ := filepath.Glob(f.P("bus/cxl/devices/port*"))
		if len(after) != len(ports)+1 {
			t.Fatalf("ports %d -> %d, want one new switch port", len(ports), len(after))
		}
		if eps := endpoints(f); len(eps) != len(serials) {
			t.Fatalf("endpoints %v for %d memdevs", eps, len(serials))
		}
	}
}

// TestEndpointRebindInDelay checks that a memdev that is disabled and
// enabled again before its first probe ends gets one endpoint port.
func TestEndpointRebindInDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fake.New(t)
		f.EndpointDelay = 50 * time.Millisecond
		k := f.Kernel()
		ctx := context.Background()
		f.Plug(fake.MemdevSpec{Serial: 1})
		noErr(t, k.DisableMemdev(ctx, "mem0"))
		time.Sleep(f.EndpointDelay / 5)
		noErr(t, k.EnableMemdev(ctx, "mem0"))
		waitReady(t, f, 1)
		time.Sleep(3 * f.EndpointDelay)
		if eps := endpoints(f); len(eps) != 1 {
			t.Fatalf("endpoints %v, want one", eps)
		}
		noErr(t, k.DisableMemdev(ctx, "mem0"))
		if eps := endpoints(f); len(eps) != 0 {
			t.Fatalf("endpoints %v after disable, want none", eps)
		}
	})
}

// TestEndpointIDsUnique checks that overlapping probes give the memdevs
// different endpoint ports.
func TestEndpointIDsUnique(t *testing.T) {
	for range 10 {
		f := fake.New(t)
		f.EndpointDelay = 5 * time.Millisecond
		var serials []uint64
		for s := uint64(1); s <= 6; s++ {
			f.Plug(fake.MemdevSpec{Serial: s})
			serials = append(serials, s)
		}
		seen := map[string]bool{}
		for _, ep := range waitReady(t, f, serials...) {
			if seen[ep] {
				t.Fatalf("endpoint %s of two memdevs", ep)
			}
			seen[ep] = true
		}
	}
}
