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

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestCreateRegionNeedsNextName checks that createRegion refuses to create a region when the name of the next region
// is unreadable. The driver cannot note the region before cxl create-region
// then, and a stop after the command would leave a region that no record
// names. The Prepare fails with no command and no record, and it succeeds
// when the root decoder offers the name again.
func TestCreateRegionNeedsNextName(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	req := localReq("l1", 0, serialL, state.ModeDax, state.KindLocal, 128*mib)
	attr := "devices/platform/ACPI0017:00/root0/decoder0.0/create_ram_region"
	next := v.f.Read(attr)
	v.f.Remove(attr)

	before := v.f.Commands()
	err := v.prepare(localDriver, "l1", req)
	if err == nil || !strings.Contains(err.Error(), "create_ram_region") {
		t.Fatalf("error %v, want the unreadable name of the next region", err)
	}
	if cmds := v.f.CommandsSince(before); strings.Contains(cmds, "create-region") {
		t.Fatalf("a region created without a note:\n%s", cmds)
	}
	wantPreparation(t, v, localDriver, "l1", "")
	v.clean("next name unreadable")

	v.f.Write(attr, next)
	v.mustPrepare(localDriver, "l1", req)
	v.mustUnprepare(localDriver, "l1")
	v.clean("next name readable again")
}

// unreadable lists the attributes that tell the memdev of a region. The
// memdev is not known when one of them cannot be read. The kernel removes
// the serial number of a memdev before it clears the target of the region
// when the memdev is removed.
var unreadable = []struct{ name, format string }{
	{"serial", "bus/cxl/devices/%[1]s/serial"},
	{"target", "bus/cxl/devices/%[2]s/target0"},
}

// hide removes the sysfs attribute rel. It returns the function that brings
// the attribute back.
func hide(v *env, rel string) func() {
	val := v.f.Read(rel)
	v.f.Remove(rel)
	return func() { v.f.Write(rel, val) }
}

// recoverUnchecked restarts the process like env.restart, without the check
// of the invariants, which cannot read the memdev either.
func recoverUnchecked(t *testing.T, v *env) {
	t.Helper()
	_ = v.st.Close()
	v.open()
	if _, err := v.e.Recover(context.Background()); err != nil {
		t.Fatalf("recover: %v", err)
	}
}

// TestRecoverMemdevUnreadable checks a start that cannot read the memdev of
// a region that exists, for example because the memdev is being removed. The
// region keeps its record. So the Unprepare releases the region when the
// memdev is readable again, and deletes the hollow region when the memdev
// was removed.
func TestRecoverMemdevUnreadable(t *testing.T) {
	for _, c := range []struct {
		name string
		req  GrantRequest
		cut  bool
	}{
		{"local slice", localReq("c", 0, serialA, state.ModeDax, state.KindLocal, 128*mib), false},
		{"local shared", localReq("c", 0, serialA, state.ModeDax, state.KindLocalShared, 0), false},
		{"pool dax", poolReq("c", 0, serialA, state.ModeDax, state.KindPool), false},
		{"pool block", poolReq("c", 0, serialA, state.ModeBlock, state.KindPoolPersistent), false},
		{"noted region", poolReq("c", 0, serialA, state.ModeDax, state.KindPool), true},
	} {
		for _, u := range unreadable {
			for _, removed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, removed=%v", c.name, u.name, removed), func(t *testing.T) {
					v := newEnv(t, fake.MemdevSpec{Serial: serialA, Ram: gib, Pmem: gib})
					driver := driverOf(c.req.Asked.Source)
					if c.cut {
						v.f.CutAfter("cxl create-region")
						if !v.cut(func() { _ = v.prepare(driver, "c", c.req) }) {
							t.Fatal("not cut")
						}
					} else {
						v.mustPrepare(driver, "c", c.req)
					}
					show := hide(v, fmt.Sprintf(u.format, "mem0", "region0"))
					logs := klogtest.Capture(t, 3)
					recoverUnchecked(t, v)
					wantLog(t, logs(), "engine: cannot read the memdev of region0 now: keeping its record")
					wantRegion(t, v, "region0", state.RegionOwned)
					show()
					if removed {
						v.f.Unplug(serialA)
					} else {
						v.restart()
					}
					v.mustUnprepare(driver, "c")
					releaseIdleShared(v)
					v.clean("unprepared")
				})
			}
		}
	}
}

// TestRecoverListingUnreadable checks a start that cannot list the CXL
// devices, so that its observation has no memdev and no region. The start
// does not take them as gone: the region keeps its record and the claim
// stays prepared. Otherwise the region would never be released. A later
// start that can list the devices finds everything as it was.
func TestRecoverListingUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "c", sliceReq("c", 0, state.ModeDax, 256*mib))
	// a link to itself cannot be listed, and it is not missing
	dir := v.f.P("bus/cxl/devices")
	if err := os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("devices", dir); err != nil {
		t.Fatal(err)
	}
	logs := klogtest.Capture(t, 3)
	recoverUnchecked(t, v)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".saved", dir); err != nil {
		t.Fatal(err)
	}
	wantLog(t, logs(), "engine: cannot read the memdev of region0 now: keeping its record")
	wantRegion(t, v, "region0", state.RegionOwned)
	if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevActive {
		t.Fatalf("memdev %+v", m)
	}
	if g := v.grant("c", 0); g.State != state.GrantRealised || g.Got.Region != "region0" || g.Got.Dax == "" {
		t.Fatalf("grant %+v", g)
	}
	wantPreparation(t, v, localDriver, "c", state.PreparationPrepared)
	v.restart()
	v.mustUnprepare(localDriver, "c")
	v.clean("unprepared")
}

// TestRecoverIdleMemdevUnreadable checks a start that cannot read the serial
// of an idle memdev with a kept region. The start does not take the memdev
// as gone. A GONE memdev without grants stays GONE, and then every Prepare
// on it fails until a reboot.
func TestRecoverIdleMemdevUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.configure(func(o *Options) { sharedOptions(v, o) })
	v.mustPrepare(localDriver, "c1", sharedReq("c1"))
	v.mustUnprepare(localDriver, "c1")
	rel := "bus/cxl/devices/mem0/serial"
	serial := v.f.Read(rel)
	v.f.Write(rel, "unreadable")
	recoverUnchecked(t, v)
	v.f.Write(rel, serial)
	if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevIdleKept {
		t.Fatalf("memdev %+v", m)
	}
	v.restart()
	v.mustPrepare(localDriver, "c2", sharedReq("c2"))
	v.mustUnprepare(localDriver, "c2")
	releaseIdleShared(v)
	v.clean("unprepared")
}

// TestSharedRegionOfOtherClaimNotZeroed checks that a Prepare does not set the
// region of a shared local memdev up again, which zeroes it, while another
// claim uses it. The region may be disabled by another tool, or its driver
// link cannot be read.
func TestSharedRegionOfOtherClaimNotZeroed(t *testing.T) {
	prepare := func(t *testing.T) *env {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.configure(func(o *Options) { sharedOptions(v, o) })
		v.mustPrepare(localDriver, "c1", sharedReq("c1"))
		return v
	}
	zeroedOnce := func(t *testing.T, v *env) {
		t.Helper()
		if z := v.f.Zeroed(); len(z) != 1 {
			t.Errorf("zeroed %v, want the region once", z)
		}
		wantRegion(t, v, "region0", state.RegionOwned)
	}
	t.Run("disabled by another tool", func(t *testing.T) {
		v := prepare(t)
		if err := v.f.Kernel().DisableRegion(context.Background(), "region0"); err != nil {
			t.Fatal(err)
		}
		err := v.prepare(localDriver, "c2", sharedReq("c2"))
		if err == nil || !strings.Contains(err.Error(), "region0 is disabled, but the claims [ns/c1] use it") {
			t.Errorf("Prepare: %v", err)
		}
		zeroedOnce(t, v)
	})
	t.Run("driver link unreadable", func(t *testing.T) {
		v := prepare(t)
		driver := v.f.P("bus/cxl/devices/region0/driver")
		target, err := os.Readlink(driver)
		if err != nil {
			t.Fatal(err)
		}
		link := func(to string) {
			if err := os.Remove(driver); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(to, driver); err != nil {
				t.Fatal(err)
			}
		}
		link("driver")
		err = v.prepare(localDriver, "c2", sharedReq("c2"))
		link(target)
		zeroedOnce(t, v)
		if err != nil {
			v.mustPrepare(localDriver, "c2", sharedReq("c2"))
			zeroedOnce(t, v)
		}
		v.mustUnprepare(localDriver, "c2")
		v.mustUnprepare(localDriver, "c1")
		releaseIdleShared(v)
		v.clean("unprepared")
	})
}

// TestDisabledRegionNextToStaleClaim checks that a Prepare sets the region up
// again that a failed release left disabled, also when a claim of another
// boot is still recorded on the memdev. That claim has nothing of this boot.
func TestDisabledRegionNextToStaleClaim(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.mustPrepare(localDriver, "old", localPmemReq("old", 0, state.ModeFS, true, ""))
	_ = v.st.Close()
	v.f.Reboot()
	v.restart()
	wantPreparation(t, v, localDriver, "old", state.PreparationStale)
	v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
	v.f.FailCommand("cxl destroy-region", errors.New("cxl region: cmd_destroy_region: failed"))
	if err := v.unprepare(localDriver, "w"); err == nil {
		t.Fatal("the release succeeded")
	}
	v.mustPrepare(localDriver, "b", localPmemReq("b", 0, state.ModeBlock, false, ""))
	for _, c := range []string{"b", "w", "old"} {
		v.mustUnprepare(localDriver, c)
	}
	v.clean("unprepared")
}

// foreignRegion creates a ram region of 256 MiB on the memdev through the
// kernel, as another tool would. It returns the region and a function that
// makes the target decoder of the region unreadable (on is true) or readable
// again.
func foreignRegion(t *testing.T, v *env, memdev string) (string, func(on bool)) {
	t.Helper()
	k := v.f.Kernel()
	d, err := k.RootDecoder(memdev, kernel.RegionRAM)
	if err != nil {
		t.Fatal(err)
	}
	region, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: memdev, Decoder: d, Type: kernel.RegionRAM, Size: 256 * mib})
	if err != nil {
		t.Fatal(err)
	}
	target := v.f.P("bus/cxl/devices/" + region + "/target0")
	decoder, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	return region, func(on bool) {
		err := os.Remove(target)
		if err == nil && on {
			err = os.Mkdir(target, 0o755)
		} else if err == nil {
			err = os.WriteFile(target, decoder, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestPrepareRegionsUnreadable checks that a Prepare makes no region on a
// memdev while it cannot read the regions of the memdev. The memdev has a
// region that the driver did not create, and room for another one.
func TestPrepareRegionsUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	region, unreadable := foreignRegion(t, v, "mem0")
	req := sliceReq("l1", 0, state.ModeDax, 256*mib)
	unreadable(true)
	before := v.f.Commands()
	err := v.prepare(localDriver, "l1", req)
	if err == nil || !strings.Contains(err.Error(), "memdev mem0: cannot tell whether it has a region that the driver did not create: ") {
		t.Errorf("Prepare: %v", err)
	}
	if cmds := v.f.CommandsSince(before); cmds != "" {
		t.Errorf("commands %q", cmds)
	}
	unreadable(false)
	if err := v.prepare(localDriver, "l1", req); !errors.Is(err, errForeignRegion) {
		t.Errorf("Prepare when the regions can be read: %v", err)
	}
	dropRaw(t, v, region)
	v.mustPrepare(localDriver, "l1", req)
	v.mustUnprepare(localDriver, "l1")
	v.clean("unprepared")
}

// TestReleaseRegionsUnreadable checks that a release does not disable a pool
// memdev while it cannot read the regions of the memdev. Another tool made a
// region there.
func TestReleaseRegionsUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
	var region string
	var unreadable func(on bool)
	v.f.After("cxl destroy-region", func() {
		region, unreadable = foreignRegion(t, v, "mem0")
		unreadable(true)
	})
	err := v.unprepare(poolDriver, "c1")
	if err == nil || !strings.Contains(err.Error(), "not disabling it: ") {
		t.Errorf("Unprepare: %v", err)
	}
	unreadable(false)
	v.mustUnprepare(poolDriver, "c1")
	if cmds := v.f.Commands(); strings.Contains(cmds, "disable-memdev") {
		t.Errorf("cxl disable-memdev ran on the memdev with %s:\n%s", region, cmds)
	}
	dropRaw(t, v, region)
	v.restart()
	v.clean("unprepared")
}

// TestRecoverUnownedOfAnotherUnreadable checks that a start deletes no dax
// device of a region whose memdev it cannot read. Another tool released our
// region here, and the kernel gave its name to a region of another memdev.
// The devices of that region are not ours.
func TestRecoverUnownedOfAnotherUnreadable(t *testing.T) {
	for _, u := range unreadable {
		t.Run(u.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB, Ram: gib})
			v.mustPrepare(localDriver, "c", sliceReq("c", 0, state.ModeDax, 256*mib))
			region := string(v.grant("c", 0).Got.Region)
			k := v.f.Kernel()
			if err := k.DisableRegion(context.Background(), region); err != nil {
				t.Fatal(err)
			}
			dropRaw(t, v, region)
			if foreign := rawRegion(t, v, "mem1"); foreign != region {
				t.Fatalf("the foreign region is %s, want the reused name %s", foreign, region)
			}
			first := k.DaxDevices(region)[0]
			if err := k.ResizeDaxDevice(context.Background(), first, 256*mib); err != nil {
				t.Fatal(err)
			}
			other, err := k.CreateDaxDevice(context.Background(), region, 256*mib)
			if err != nil {
				t.Fatal(err)
			}
			show := hide(v, fmt.Sprintf(u.format, "mem1", region))
			recoverUnchecked(t, v)
			if !v.f.DaxExists(other) {
				t.Fatalf("the start deleted %s of the region of another memdev", other)
			}
			show()
			v.restart()
			wantRegion(t, v, region, "")
			if !v.f.DaxExists(other) {
				t.Fatalf("the second start deleted %s of the region of another memdev", other)
			}
			v.mustUnprepare(localDriver, "c")
		})
	}
}

// TestPrepareMemdevUnreadable checks a Prepare on a local memdev whose region
// has a memdev that cannot be read. The Prepare fails and forgets nothing,
// and it succeeds when the memdev is readable again.
func TestPrepareMemdevUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "c1", sharedReq("c1"))
	show := hide(v, "bus/cxl/devices/region0/target0")
	if err := v.prepare(localDriver, "c2", sharedReq("c2")); err == nil || !strings.Contains(err.Error(), "cannot read the memdev of region0 now") {
		t.Fatalf("error %v, want the unreadable memdev", err)
	}
	wantRegion(t, v, "region0", state.RegionOwned)
	show()
	v.mustPrepare(localDriver, "c2", sharedReq("c2"))
	if g := v.grant("c1", 0); g.Got.Region != "region0" || g.Got.Dax != v.grant("c2", 0).Got.Dax {
		t.Fatalf("grant %+v", g)
	}
	v.mustUnprepare(localDriver, "c1")
	v.mustUnprepare(localDriver, "c2")
	releaseIdleShared(v)
	v.clean("unprepared")
}

// TestPrepareSliceMemdevUnreadable checks the Prepare of a second slice
// while the memdev of the region cannot be read. The error says so and does
// not call the region gone. The Prepare succeeds when the memdev is readable
// again.
func TestPrepareSliceMemdevUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 256*mib))
	show := hide(v, "bus/cxl/devices/region0/target0")
	err := v.prepare(localDriver, "d2", sliceReq("d2", 0, state.ModeDax, 256*mib))
	if err == nil || !strings.Contains(err.Error(), "cannot read the memdev of region0 now") || strings.Contains(err.Error(), "gone") {
		t.Fatalf("error %v, want the unreadable memdev", err)
	}
	wantRegion(t, v, "region0", state.RegionOwned)
	show()
	v.mustPrepare(localDriver, "d2", sliceReq("d2", 0, state.ModeDax, 256*mib))
	v.mustUnprepare(localDriver, "d2")
	v.mustUnprepare(localDriver, "d1")
	v.clean("unprepared")
}

// TestReleaseMemdevUnreadable checks an Unprepare that cannot read the memdev
// of the claim's region. It fails and keeps the records, and it does not
// touch the region. The repeated Unprepare releases the region when the
// memdev is readable again.
func TestReleaseMemdevUnreadable(t *testing.T) {
	for _, c := range []struct {
		name string
		req  GrantRequest
	}{
		{"local slice", localReq("c", 0, serialA, state.ModeDax, state.KindLocal, 128*mib)},
		{"pool dax", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)},
		{"pool block", poolReq("c", 0, serialA, state.ModeBlock, state.KindPoolPersistent)},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialA, Ram: gib, Pmem: gib})
			driver := driverOf(c.req.Asked.Source)
			v.mustPrepare(driver, "c", c.req)
			show := hide(v, "bus/cxl/devices/region0/target0")
			if dev, err := v.e.currentBlockDevice(serialA); c.req.Asked.Kind.Persistent() && err == nil {
				// Without a block device, the release would not wait for
				// its holders.
				t.Fatalf("block device %q of the region and no error", dev)
			}
			before := v.f.Commands()
			if err := v.unprepare(driver, "c"); err == nil || !strings.Contains(err.Error(), "cannot read the memdev of region0 now") {
				t.Fatalf("error %v, want the unreadable memdev", err)
			}
			if cmds := v.f.CommandsSince(before); cmds != "" {
				t.Fatalf("commands %q", cmds)
			}
			wantRegion(t, v, "region0", state.RegionOwned)
			show()
			v.mustUnprepare(driver, "c")
			v.clean("unprepared")
		})
	}
}

// TestWholeDeviceUnreadable checks that a Prepare fails when it cannot read
// the size or the device numbers of the whole dax device of a new region. It
// must not record the size 0, because no grant of the device would verify
// against it. The next Prepare reads the device and records it.
func TestWholeDeviceUnreadable(t *testing.T) {
	type tc struct {
		name, driver string
		req          GrantRequest
		shared       bool
	}
	for _, c := range []tc{
		{"pool dax", poolDriver, poolReq("c", 0, serialA, state.ModeDax, state.KindPool), false},
		{"pool numa", poolDriver, poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool), false},
		{"local shared", localDriver, sharedReq("c"), true},
	} {
		for _, attr := range []string{"size", "dev"} {
			t.Run(c.name+" "+attr, func(t *testing.T) {
				v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialL, Ram: gib})
				if c.shared {
					v.configure(func(o *Options) { o.Shared = func(state.Serial) bool { return true } })
				}
				rel := "bus/dax/devices/dax0.0/" + attr
				if c.req.Asked.Mode == state.ModeNUMA {
					// kmem has the new device already, so the engine reads it
					// right after it recorded it.
					v.unreadableWhen(rel, func(r *state.Records) bool {
						reg := r.Region("region0")
						return reg != nil && !reg.SetUp && reg.DaxDevice("dax0.0") != nil
					})
				} else {
					// The engine reads the device after the last write of
					// the switch from kmem to device_dax.
					v.f.After("write bus/dax/drivers/device_dax/remove_id", func() { v.unreadable(rel) })
				}
				err := v.prepare(c.driver, "c", c.req)
				if err == nil || !strings.Contains(err.Error(), "dax0.0: "+attr+": ") {
					t.Fatalf("error %v, want the unreadable %s of dax0.0", err, attr)
				}
				v.mustPrepare(c.driver, "c", c.req)
				g := v.grant("c", 0)
				d := v.records().Region(g.Got.Region).DaxDevice(g.Got.Dax)
				if d == nil || d.Size == 0 || d.Size != v.f.DaxSize(g.Got.Dax) || d.Dev.IsZero() {
					t.Fatalf("the record of %s: %+v, the kernel has %d bytes", g.Got.Dax, d, v.f.DaxSize(g.Got.Dax))
				}
				if err := v.e.verifyGrant(g); err != nil {
					t.Fatal(err)
				}
				v.mustUnprepare(c.driver, "c")
			})
		}
	}
}

// TestDisabledRegionUnderPreparedClaim checks the Prepare of a second claim
// on a memdev whose region another tool disabled under a prepared claim. For
// every kind of memdev the Prepare fails, runs no command and zeroes nothing,
// also after a start. It works after the Unprepare of the first claim.
func TestDisabledRegionUnderPreparedClaim(t *testing.T) {
	pmem := fake.MemdevSpec{Serial: serialP, Pmem: gib}
	for _, c := range []struct {
		name   string
		spec   fake.MemdevSpec
		driver string
		shared bool
		req    func(uid string, second bool) GrantRequest
	}{
		{"local slices", fake.MemdevSpec{Serial: serialL, Ram: gib}, localDriver, false,
			func(uid string, _ bool) GrantRequest { return sliceReq(uid, 0, state.ModeDax, 256*mib) }},
		{"local shared", fake.MemdevSpec{Serial: serialL, Ram: gib}, localDriver, true,
			func(uid string, _ bool) GrantRequest { return sharedReq(uid) }},
		{"pool shared", fake.MemdevSpec{Serial: serialC, HostBridge: 24}, poolDriver, false,
			func(uid string, _ bool) GrantRequest {
				return poolReq(uid, 0, serialC, state.ModeDax, state.KindPoolShared)
			}},
		{"local persistent fs", pmem, localDriver, false,
			func(uid string, second bool) GrantRequest { return localPmemReq(uid, 0, state.ModeFS, second, "") }},
		{"local persistent block", pmem, localDriver, false,
			func(uid string, _ bool) GrantRequest { return localPmemReq(uid, 0, state.ModeBlock, true, "") }},
		{"pool persistent fs", pmem, poolDriver, false,
			func(uid string, second bool) GrantRequest { return fsGrant(uid, second, "") }},
	} {
		for _, restart := range []bool{false, true} {
			name := c.name
			if restart {
				name += ", start"
			}
			t.Run(name, func(t *testing.T) {
				v := newEnv(t, c.spec)
				if c.spec.Pmem > 0 {
					v.formatPmem("mem0", "ext4")
				}
				if c.shared {
					v.configure(func(o *Options) { sharedOptions(v, o) })
				}
				v.mustPrepare(c.driver, "c1", c.req("c1", false))
				if err := v.f.Kernel().DisableRegion(context.Background(), string(v.grant("c1", 0).Got.Region)); err != nil {
					t.Fatal(err)
				}
				if restart {
					_ = v.st.Close()
					v.open()
					if _, err := v.e.Recover(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				cmds, zeroed := v.f.Commands(), len(v.f.Zeroed())
				err := v.prepare(c.driver, "c2", c.req("c2", true))
				if err == nil || !strings.Contains(err.Error(), "region0 is disabled, but the claims [ns/c1] use it") {
					t.Errorf("Prepare: %v", err)
				}
				if got := v.f.CommandsSince(cmds); got != "" || len(v.f.Zeroed()) != zeroed {
					t.Errorf("commands %q, zeroed %v", got, v.f.Zeroed()[zeroed:])
				}
				if err := v.unprepare(c.driver, "c1"); err != nil {
					t.Fatal(err)
				}
				v.mustPrepare(c.driver, "c2", c.req("c2", true))
				v.mustUnprepare(c.driver, "c2")
				if c.shared {
					releaseIdleShared(v)
				}
				v.clean("unprepared")
			})
		}
	}
}
