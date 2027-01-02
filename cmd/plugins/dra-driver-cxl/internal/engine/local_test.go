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
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// The parts of a local memdev. The first part is daxN.0 of the region, its
// Whole device resized. The next parts are new dax devices. Numa parts go
// online movable on the node that the engine fenced before. Dax parts are
// device_dax and zeroed. The Unprepare of the last part destroys the
// region.
func TestLocal(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	at := v.onlineAtFence()
	v.mustPrepare(localDriver, "n1", localReq("n1", 0, serialL, state.ModeNUMA, state.KindLocal, 256*mib))
	g := v.grant("n1", 0)
	if g.Got.Dax != "dax0.0" || state.NUMANodeOf(g.Got.NUMANode) != 2 || v.f.DaxDriver("dax0.0") != kernel.DriverKmem {
		t.Fatalf("numa part %+v", g.Got)
	}
	if !slices.Equal(v.fenced, []int{2}) || !slices.Equal(*at, []string{"2: []"}) {
		t.Fatalf("fenced %v, online at the fences %v", v.fenced, *at)
	}
	v.mustPrepare(localDriver, "d1", localReq("d1", 0, serialL, state.ModeDax, state.KindLocal, 200*mib))
	g = v.grant("d1", 0)
	if g.Got.Dax != "dax0.1" || g.Got.Size != 256*mib || v.f.DaxDriver("dax0.1") != kernel.DriverDeviceDax {
		t.Fatalf("dax part %+v", g.Got)
	}
	if z := v.f.Zeroed(); len(z) != 1 || !strings.HasPrefix(z[0], fmt.Sprintf("%d:%d ", v.records().DaxDevOf(g).Major, v.records().DaxDevOf(g).Minor)) {
		t.Fatalf("zeroed %v", z)
	}
	v.mustUnprepare(localDriver, "n1")
	if d := v.records().Region("region0").DaxDevice("dax0.0"); d == nil || d.State != state.DaxSeed {
		t.Fatalf("dax0.0 after its part went: %+v", d)
	}
	// The engine sizes the seed again for the next part.
	v.mustPrepare(localDriver, "n2", localReq("n2", 0, serialL, state.ModeNUMA, state.KindLocal, 128*mib))
	if g := v.grant("n2", 0); g.Got.Dax != "dax0.0" {
		t.Fatalf("part of the seed %+v", g.Got)
	}
	if !slices.Equal(*at, []string{"2: []", "2: []"}) {
		t.Fatalf("online at the fences %v", *at)
	}
	v.mustUnprepare(localDriver, "d1")
	v.mustUnprepare(localDriver, "n2")
	v.clean("unprepared")
	if strings.Contains(v.f.Commands(), "disable-memdev") {
		t.Fatal("a local memdev was disabled")
	}
}

// A local memdev configured shared gives every claim the Whole device of its
// region, as device_dax, zeroed once. The engine keeps the region while the
// memdev is configured shared, and otherwise releases it at the last claim.
func TestLocalShared(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	shared := true
	v.e.opts.Shared = func(state.Serial) bool { return shared }
	v.mustPrepare(localDriver, "s1", localReq("s1", 0, serialL, state.ModeDax, state.KindLocalShared, gib))
	v.mustPrepare(localDriver, "s2", localReq("s2", 0, serialL, state.ModeDax, state.KindLocalShared, gib))
	if z := v.f.Zeroed(); len(z) != 1 {
		t.Fatalf("zeroed %v", z)
	}
	if d := v.records().Region("region0").DaxDevice("dax0.0"); !d.Whole || len(d.Users) != 2 || d.State != state.DaxDeviceDax {
		t.Fatalf("whole device %+v", d)
	}
	v.mustUnprepare(localDriver, "s1")
	v.mustUnprepare(localDriver, "s2")
	if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevIdleKept {
		t.Fatalf("memdev %+v", m)
	}
	v.check("idle shared")
	// The memdev is configured shared again later. The kept region is not
	// zeroed again.
	v.mustPrepare(localDriver, "s3", localReq("s3", 0, serialL, state.ModeDax, state.KindLocalShared, gib))
	if z := v.f.Zeroed(); len(z) != 1 {
		t.Fatalf("zeroed again %v", z)
	}
	shared = false
	v.mustUnprepare(localDriver, "s3")
	v.clean("not configured shared any more")
}

// A local grant on a pool serial is refused before anything is touched.
func TestLocalGuard(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Provenance = append(doc.Provenance, state.Provenance{Serial: serialA, State: state.ProvenancePool})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := v.f.Commands()
	err := v.prepare(localDriver, "l1", localReq("l1", 0, serialA, state.ModeDax, state.KindLocal, 256*mib))
	if err == nil || !strings.Contains(err.Error(), "pool device") {
		t.Fatalf("error %v", err)
	}
	if cmds := v.f.CommandsSince(before); cmds != "" {
		t.Fatalf("commands %q", cmds)
	}
	v.clean("refused")
}

// A local grant on a serial that became a pool device is refused before the
// engine releases the idle region that the driver kept on the memdev, so the
// refusal leaves the kernel objects untouched.
func TestLocalGuardBeforeIdleRelease(t *testing.T) {
	for _, kind := range []state.GrantKind{state.KindLocal, state.KindLocalShared} {
		t.Run(string(kind), func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			v.e.opts.Shared = func(state.Serial) bool { return true }
			v.mustPrepare(localDriver, "s1", localReq("s1", 0, serialL, state.ModeDax, state.KindLocalShared, gib))
			v.mustUnprepare(localDriver, "s1")
			if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevIdleKept {
				t.Fatalf("memdev %+v", m)
			}
			if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
				doc.Provenance = append(doc.Provenance, state.Provenance{Serial: serialL, State: state.ProvenancePool})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := v.f.Commands()
			err := v.prepare(localDriver, "l1", localReq("l1", 0, serialL, state.ModeDax, kind, gib))
			if err == nil || !strings.Contains(err.Error(), "pool device") {
				t.Fatalf("error %v", err)
			}
			if cmds := v.f.CommandsSince(before); cmds != "" {
				t.Fatalf("commands %q", cmds)
			}
			if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevIdleKept {
				t.Fatalf("memdev %+v", m)
			}
			wantRegion(t, v, "region0", state.RegionOwned)
		})
	}
}

// The engine tries once more a region creation of a local memdev that fails
// with add_dev. A second failure fails the grant and leaves nothing. The
// engine refuses a region that the driver did not create and leaves it
// untouched. It does not find a memdev that is gone.
func TestLocalRegionErrors(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	ctx := context.Background()
	req := localReq("l1", 0, serialL, state.ModeDax, state.KindLocal, 128*mib)
	refused := func(what, want string, is error) {
		t.Helper()
		before := v.f.Commands()
		err := v.prepare(localDriver, "l1", req)
		if !errors.Is(err, is) || err.Error() != want {
			t.Fatalf("%s: error %v, want %q", what, err, want)
		}
		if cmds := v.f.CommandsSince(before); cmds != "" {
			t.Fatalf("%s: commands %q", what, cmds)
		}
	}

	v.f.FailCommand("cxl create-region", fake.ErrAddDev)
	v.mustPrepare(localDriver, "l1", req)
	if n := strings.Count(v.f.Commands(), "cxl create-region"); n != 2 {
		t.Fatalf("region created %d times:\n%s", n, v.f.Commands())
	}
	v.mustUnprepare(localDriver, "l1")

	v.f.FailCommand("cxl create-region", fake.ErrAddDev, fake.ErrAddDev)
	if err := v.prepare(localDriver, "l1", req); err == nil || err.Error() != "memdev 0x11 (mem0): cxl region: cmd_create_region: region0: add_dev() failed" {
		t.Fatalf("error %v", err)
	}
	wantPreparation(t, v, localDriver, "l1", "")
	v.clean("add_dev twice")

	k := v.f.Kernel()
	d, err := k.RootDecoder("mem0", kernel.RegionRAM)
	if err != nil {
		t.Fatal(err)
	}
	region, err := k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionRAM})
	if err != nil {
		t.Fatal(err)
	}
	refused("foreign region", "memdev mem0 has region region0 that the driver did not create", errForeignRegion)
	if err := k.DestroyRegion(ctx, region); err != nil {
		t.Fatal(err)
	}

	v.f.Unplug(serialL)
	refused("memdev gone", "no memdev with the serial 0x11", kernel.ErrNotFound)
	v.clean("refused")
}

// A first part whose set-up fails leaves nothing. The failures are: the
// region does not come up in devdax mode, its zeroing fails, kmem cannot be
// bound, the memory does not go online, the part rounded up to whole memory
// blocks does not fit, or the memory block size cannot be read. A later part
// that fails to resize, to come up in devdax mode or to go online goes
// alone. A part that fails to delete stays with its claim until a retry.
func TestLocalSliceFailures(t *testing.T) {
	enable := errors.New("device_dax: enable failed")
	numa := func(uid string, size uint64) GrantRequest {
		return localReq(uid, 0, serialL, state.ModeNUMA, state.KindLocal, size)
	}
	dax := func(uid string) GrantRequest {
		return localReq(uid, 0, serialL, state.ModeDax, state.KindLocal, 128*mib)
	}
	noDevdax := func(v *env) {
		v.f.FailWrite("bus/dax/drivers/device_dax/new_id", enable)
		v.f.FailWrite("bus/dax/drivers/device_dax/bind", enable)
	}
	failed := func(t *testing.T, v *env, uid string, req GrantRequest, want string) {
		t.Helper()
		if err := v.prepare(localDriver, uid, req); err == nil || err.Error() != want {
			t.Fatalf("error %v, want %q", err, want)
		}
		for b := 74; b < 82; b++ {
			if v.f.BlockState(b) == kernel.BlockStateOnline {
				t.Fatalf("memory%d online", b)
			}
		}
	}
	for _, tc := range []struct {
		name string
		fail func(v *env)
		req  GrantRequest
		err  string
	}{
		{"no devdax", noDevdax, dax("l1"), "bind dax0.0 to device_dax: device_dax: enable failed"},
		{"zeroing", func(v *env) { v.f.ZeroErr = errors.New("mmap: no such device") }, dax("l1"),
			"memdev 0x11 (mem0): zeroing dax0.0: mmap: no such device"},
		{"kmem bind", func(v *env) { v.f.FailWrite("bus/dax/drivers/kmem/bind", syscall.EIO) }, numa("l1", 128*mib),
			"memdev 0x11 (mem0): bind dax0.0 to kmem: input/output error"},
		{"online", func(v *env) { v.f.FailWrite(blockState(75), syscall.EIO) }, numa("l1", 256*mib),
			"memdev 0x11 (mem0): memory75: online_movable: input/output error"},
		{"no room for whole blocks", func(v *env) { v.f.SetBlockSize(2 * gib) }, numa("l1", 128*mib),
			"memdev 0x11 (mem0): no room for the slice: 1073741824 bytes free in region0, the slice needs 2147483648"},
		{"block size unreadable", func(v *env) { v.f.Write("devices/system/memory/block_size_bytes", "bogus") }, dax("l1"),
			`cannot parse the memory block size "bogus" in <sys>/devices/system/memory/block_size_bytes`},
	} {
		t.Run("first part "+tc.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			tc.fail(v)
			failed(t, v, "l1", tc.req, strings.ReplaceAll(tc.err, "<sys>", v.f.SysRoot()))
			wantPreparation(t, v, localDriver, "l1", "")
			if strings.Contains(v.f.Commands(), "disable-memdev") {
				t.Fatal("a local memdev was disabled")
			}
			v.clean("failed")
		})
	}
	t.Run("later part", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.mustPrepare(localDriver, "d1", dax("d1"))
		for _, tc := range []struct {
			fail func()
			req  GrantRequest
			err  string
		}{
			{func() { v.f.FailWrite("bus/dax/devices/dax0.1/size", syscall.EIO) }, dax("d2"),
				"memdev 0x11 (mem0): dax0.1: set size 134217728: input/output error"},
			{func() { noDevdax(v) }, dax("d2"), "memdev 0x11 (mem0): bind dax0.1 to device_dax: device_dax: enable failed"},
			{func() { v.f.FailWrite(blockState(76), syscall.EIO) }, numa("d2", 256*mib),
				"memdev 0x11 (mem0): memory76: online_movable: input/output error"},
		} {
			tc.fail()
			failed(t, v, "d2", tc.req, tc.err)
			if v.f.DaxExists("dax0.1") {
				t.Fatalf("dax0.1 left after %q", tc.err)
			}
		}
		if v.f.DaxDriver("dax0.0") != kernel.DriverDeviceDax || v.f.DaxSize("dax0.0") != 128*mib || len(v.records().Grants) != 1 {
			t.Fatalf("dax0.0 %s %d, grants %+v", v.f.DaxDriver("dax0.0"), v.f.DaxSize("dax0.0"), v.records().Grants)
		}
		v.mustUnprepare(localDriver, "d1")
		v.clean("unprepared")
	})
	t.Run("part that fails to delete", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.mustPrepare(localDriver, "d1", dax("d1"))
		v.mustPrepare(localDriver, "d2", dax("d2"))
		d2 := v.grant("d2", 0).Got.Dax
		v.f.FailWrite("bus/cxl/devices/region0/dax_region0/dax_region/delete", syscall.EBUSY)
		if err := v.unprepare(localDriver, "d2"); err == nil || err.Error() != "memdev 0x11 (mem0): deleting slice dax0.1: region0: delete dax0.1: device or resource busy" {
			t.Fatalf("error %v", err)
		}
		if g := v.grant("d2", 0); !v.f.DaxExists(d2) || g == nil || g.State != state.GrantReleasing {
			t.Fatalf("after a failed release: %s exists %v, grant %+v", d2, v.f.DaxExists(d2), g)
		}
		v.mustUnprepare(localDriver, "d2")
		if v.f.DaxExists(d2) {
			t.Fatalf("%s left", d2)
		}
		v.mustUnprepare(localDriver, "d1")
		v.clean("unprepared")
	})
}

// Failures leave nothing of a part while the engine places, binds or onlines
// the part on the whole blocks of a region that does not start at a block
// boundary. The failures are: the misplaced first-fit device cannot be
// deleted, the placed device cannot be mapped or bound to kmem, the region
// cannot be read, the memory blocks of kmem never appear, and the free
// memory is only across block boundaries.
func TestLocalPlacementFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bs = 512 * mib
		v := newEnv(t)
		v.f.SetBlockSize(bs)
		v.f.Plug(fake.MemdevSpec{Serial: serialL, Ram: 2 * gib})
		numa := localReq("n1", 0, serialL, state.ModeNUMA, state.KindLocal, bs)
		dax := localReq("n1", 0, serialL, state.ModeDax, state.KindLocal, bs)
		failed := func(what string, req GrantRequest, want string) {
			t.Helper()
			if err := v.prepare(localDriver, "n1", req); err == nil || err.Error() != want {
				t.Fatalf("%s: error %v, want %q", what, err, want)
			}
			for b := 18; b < 23; b++ {
				if v.f.BlockState(b) == kernel.BlockStateOnline {
					t.Fatalf("%s: memory%d online", what, b)
				}
			}
			if devs := v.f.Kernel().DaxDevices("region0"); len(devs) > 2 {
				t.Fatalf("%s: dax devices %v", what, devs)
			}
		}

		v.f.FailWrite("bus/dax/devices/dax0.0/size", nil, syscall.EIO)
		failed("first-fit device not deleted", numa, "memdev 0x11 (mem0): dax0.0: set size 0: input/output error")
		v.clean("first-fit device not deleted")

		v.mustPrepare(localDriver, "d1", localReq("d1", 0, serialL, state.ModeDax, state.KindLocal, bs))
		d1 := v.grant("d1", 0).Got.Dax
		v.f.FailWrite("bus/dax/devices/dax0.2/mapping", syscall.EIO)
		failed("not mapped", numa, "memdev 0x11 (mem0): dax0.2: map 0x280000000-0x29fffffff: input/output error")
		v.f.FailWrite("bus/dax/drivers/kmem/bind", syscall.EIO)
		failed("not bound", numa, "memdev 0x11 (mem0): bind dax0.2 to kmem: input/output error")

		size := v.f.Read("bus/cxl/devices/region0/size")
		v.f.Before("write bus/dax/devices/dax0.0/size 0", func() { v.f.Write("bus/cxl/devices/region0/size", "bogus") })
		err := v.prepare(localDriver, "n1", dax)
		v.f.Write("bus/cxl/devices/region0/size", size)
		// The available size that the fake wrote while the size was bogus.
		free := uint64(0)
		for _, g := range v.f.Gaps("region0") {
			free += g.Size()
		}
		v.f.Write("bus/cxl/devices/region0/dax_region0/dax_region/available_size", fmt.Sprint(free))
		if want := `memdev 0x11 (mem0): cannot parse region region0 resource "0x250000000" size "bogus"`; err == nil || err.Error() != want {
			t.Fatalf("region unreadable: error %v, want %q", err, want)
		}
		v.check("region unreadable")

		v.f.NoKmemBlocks, v.prepareTimeout = true, 50*time.Millisecond
		failed("no memory blocks", numa, "memdev 0x11 (mem0): dax0.2: 0 of 1 memory blocks appeared: context deadline exceeded")
		v.f.NoKmemBlocks, v.prepareTimeout = false, 0

		// The free memory is left only across block boundaries.
		v.mustPrepare(localDriver, "d2", localReq("d2", 0, serialL, state.ModeDax, state.KindLocal, bs))
		v.mustPrepare(localDriver, "d3", localReq("d3", 0, serialL, state.ModeDax, state.KindLocal, bs))
		err = v.prepare(localDriver, "n1", numa)
		if want := "memdev 0x11 (mem0): no room for the slice: no 536870912 bytes of whole free memory blocks in region0 " +
			"(free [0x250000000-0x25fffffff 0x2c0000000-0x2cfffffff], memory block size 536870912)"; !errors.Is(err, kernel.ErrNoRoom) || err.Error() != want {
			t.Fatalf("no whole blocks: error %v, want %q", err, want)
		}
		v.check("no whole blocks")
		v.mustUnprepare(localDriver, "d2")
		v.mustUnprepare(localDriver, "d3")

		if v.f.DaxSize("dax0.0") != 0 || v.f.DaxDriver("dax0.0") != "" || len(v.records().Grants) != 1 ||
			v.f.DaxDriver(d1) != kernel.DriverDeviceDax || v.f.DaxSize(d1) != bs {
			t.Fatalf("dax0.0 %d %q, %s %d %q, grants %+v", v.f.DaxSize("dax0.0"), v.f.DaxDriver("dax0.0"),
				d1, v.f.DaxSize(d1), v.f.DaxDriver(d1), v.records().Grants)
		}
		v.mustUnprepare(localDriver, "d1")
		v.clean("unprepared")
	})
}

// The engine places the parts of a region that does not start at a memory
// block boundary on whole blocks. It deletes a part that first-fit put
// across a boundary (daxN.0 goes back to the seed) and makes it again
// through the mapping.
func TestLocalSlicesOnWholeBlocks(t *testing.T) {
	v := newEnv(t)
	v.f.SetBlockSize(512 * mib)
	v.f.Plug(fake.MemdevSpec{Serial: serialL, Ram: 4 * gib})
	v.mustPrepare(localDriver, "n1", localReq("n1", 0, serialL, state.ModeNUMA, state.KindLocal, 512*mib))
	v.mustPrepare(localDriver, "n2", localReq("n2", 0, serialL, state.ModeDax, state.KindLocal, 512*mib))
	for _, uid := range []string{"n1", "n2"} {
		g := v.grant(uid, 0)
		for _, r := range v.f.DaxRanges(g.Got.Dax) {
			if !r.Aligned(512 * mib) {
				t.Fatalf("%s: %s at %v", uid, g.Got.Dax, r)
			}
		}
	}
	v.mustUnprepare(localDriver, "n1")
	v.mustUnprepare(localDriver, "n2")
	v.clean("unprepared")
}

// The engine deletes a new part that first-fit put across a block boundary,
// because another dax device took the memory before it. Then it places the
// part on the first whole free blocks.
func TestLocalNewSliceMisplaced(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "n1", localReq("n1", 0, serialL, state.ModeDax, state.KindLocal, 128*mib))
	k := v.f.Kernel()
	ctx := context.Background()
	stray, err := k.CreateDaxDevice(ctx, "region0", 64*mib)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.prepare(localDriver, "n2", localReq("n2", 0, serialL, state.ModeDax, state.KindLocal, 128*mib)); err != nil {
		t.Fatal(err)
	}
	g := v.grant("n2", 0)
	for _, r := range v.f.DaxRanges(g.Got.Dax) {
		if !r.Aligned(128 * mib) {
			t.Fatalf("%s at %v", g.Got.Dax, r)
		}
	}
	if err := k.DeleteDaxDevice(ctx, "region0", stray); err != nil {
		t.Fatal(err)
	}
	v.check("placed")
	v.mustUnprepare(localDriver, "n2")
	v.mustUnprepare(localDriver, "n1")
	v.clean("unprepared")
}

// When the record of a new slice fails to commit, the engine deletes the
// slice's dax device again, or sets the size of daxN.0 to 0. The slice of
// another claim keeps the region, and the region keeps the room for the
// kubelet's repeated Prepare.
func TestLocalSliceCommitFails(t *testing.T) {
	for _, c := range []struct {
		name string
		// setup prepares the claim d1, which keeps the region.
		setup func(v *env)
		// write is the kernel write after which the commit of the record
		// fails.
		write string
		// stray is the dax device of another tool that setup made.
		stray string
	}{
		{"a new device", func(v *env) {
			v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 512*mib))
		}, "write bus/dax/devices/dax0.1/size", ""},
		{"the seed", func(v *env) {
			v.mustPrepare(localDriver, "d0", sliceReq("d0", 0, state.ModeDax, 512*mib))
			v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 512*mib))
			v.mustUnprepare(localDriver, "d0")
		}, "write bus/dax/devices/dax0.0/size", ""},
		{"a placed device", func(v *env) {
			// The stray device makes first-fit place the slice across a
			// block boundary, so the engine places the slice again.
			v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 128*mib))
			if _, err := v.f.Kernel().CreateDaxDevice(context.Background(), "region0", 64*mib); err != nil {
				v.t.Fatal(err)
			}
		}, "write bus/dax/devices/dax0.2/mapping", "dax0.1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			fail := false
			v.writeFault = func() error {
				if fail {
					fail = false
					return errors.New("injected write fault")
				}
				return nil
			}
			v.restart()
			c.setup(v)
			kept := v.f.Kernel().DaxDevices("region0")
			v.f.After(c.write, func() { fail = true })
			if err := v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 512*mib)); err == nil || fail {
				t.Fatalf("prepare error %v, fault armed %v", err, fail)
			}
			got := v.f.Kernel().DaxDevices("region0")
			size, want := v.f.DaxSize("dax0.0"), v.records().Region("region0").DaxDevice("dax0.0").Size
			if !slices.Equal(got, kept) || size != want {
				t.Fatalf("dax devices %v and dax0.0 of %d bytes, want %v and %d bytes", got, size, kept, want)
			}
			if c.stray != "" {
				if err := v.f.Kernel().DeleteDaxDevice(context.Background(), "region0", c.stray); err != nil {
					t.Fatal(err)
				}
			}
			v.check("the commit failed")
			v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 512*mib))
			v.mustUnprepare(localDriver, "n")
			v.mustUnprepare(localDriver, "d1")
			v.clean("unprepared")
		})
	}
}

// daxTrail records the states of a region's dax device record after each
// commit of the node's engine, one entry per change: "<state> whole|part
// users=<n> size=<kernel size>".
type daxTrail struct {
	region state.RegionRef
	dax    string
	steps  []string
}

// trail starts the trail of the region's dax device on the node's engine.
func (v *env) trail(region, dax string) *daxTrail {
	tr := &daxTrail{region: state.RegionRef(region), dax: dax}
	prev := v.e.afterCommit
	v.e.afterCommit = func() {
		step := "none"
		if reg := v.records().Region(tr.region); reg != nil {
			if d := reg.DaxDevice(tr.dax); d != nil {
				kind := "part"
				if d.Whole {
					kind = "whole"
				}
				step = fmt.Sprintf("%s %s users=%d size=%d", d.State, kind, len(d.Users), v.f.DaxSize(tr.dax))
			}
		}
		if n := len(tr.steps); n == 0 || tr.steps[n-1] != step {
			tr.steps = append(tr.steps, step)
		}
		prev()
	}
	return tr
}

// want fails the test unless the trail has the steps want in order. Then it
// starts the trail again.
func (tr *daxTrail) want(t *testing.T, want ...string) {
	t.Helper()
	i := 0
	for _, s := range tr.steps {
		if i < len(want) && s == want[i] {
			i++
		}
	}
	if i < len(want) {
		t.Fatalf("%s of %s: steps\n  %s\nwant in order\n  %s", tr.dax, tr.region, strings.Join(tr.steps, "\n  "), strings.Join(want, "\n  "))
	}
	tr.steps = nil
}

// The Whole device rows of the local paths, as the records show after each
// commit. The daxN.0 of a new region is KMEM_OFFLINE, and the set-up makes it
// the Whole device for device_dax, through UNBOUND. The first part reuses it
// (DEVICE_DAX -> UNBOUND). Its release makes it the seed (SEED), and the
// next part sizes the seed again (SEED -> UNBOUND). The set-up spans the
// first device of a KEPT region again when a cut resize left it smaller.
func TestLocalWholeDeviceRows(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB})
	tr := v.trail("region0", "dax0.0")
	v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 256*mib))
	tr.want(t, "KMEM_OFFLINE whole users=0 size=1073741824", "DEVICE_DAX whole users=0 size=1073741824",
		"UNBOUND part users=1 size=268435456", "DEVICE_DAX part users=1 size=268435456")
	if reg := v.records().Region("region0"); !reg.SetUp || reg.WholeDevice() != nil {
		t.Fatalf("region %+v", reg)
	}
	v.mustPrepare(localDriver, "d2", sliceReq("d2", 0, state.ModeDax, 256*mib))
	v.mustUnprepare(localDriver, "d1")
	tr.want(t, "SEED part users=0 size=0")
	v.mustPrepare(localDriver, "n3", sliceReq("n3", 0, state.ModeNUMA, 256*mib))
	tr.want(t, "UNBOUND part users=1 size=268435456", "KMEM_OFFLINE part users=1 size=268435456", "KMEM_ONLINE part users=1 size=268435456")
	v.mustUnprepare(localDriver, "n3")
	v.mustUnprepare(localDriver, "d2")
	v.clean("unprepared")

	// A cut after the resize of the first part, below a newer region. The
	// region is KEPT with daxN.0 smaller and unbound.
	v.f.CutAfter("write bus/dax/devices/dax0.0/size")
	if !v.cut(func() { _ = v.prepare(localDriver, "k", sliceReq("k", 0, state.ModeDax, 256*mib)) }) {
		t.Fatal("not cut")
	}
	above := rawRegion(t, v, "mem1")
	if out := v.restart(); !slices.Equal(out.Kept, []state.GrantRef{{Claim: "k"}}) {
		t.Fatalf("recovered %+v", out)
	}
	wantRegion(t, v, "region0", state.RegionKept)
	if size, drv := v.f.DaxSize("dax0.0"), v.f.DaxDriver("dax0.0"); size != 256*mib || drv != "" {
		t.Fatalf("dax0.0 of %d bytes, driver %q", size, drv)
	}
	logs := klogtest.Capture(t, 3)
	tr = v.trail("region0", "dax0.0")
	v.mustPrepare(localDriver, "k", sliceReq("k", 0, state.ModeDax, 256*mib))
	tr.want(t, "DEVICE_DAX whole users=0 size=1073741824", "UNBOUND part users=1 size=268435456")
	wantLog(t, logs(), "engine: local memdev 0x11 (mem0): set up kept region0 (devdax, dax dax0.0, NUMA node 2) in ")
	dropRaw(t, v, above)
	v.mustUnprepare(localDriver, "k")
	v.clean("unprepared")
}

// A release releases the local grants by the serial of their memdev, the
// last result of a claim on a memdev first. The other grants stay where they
// are.
func TestLocalOrder(t *testing.T) {
	r := &state.Records{}
	add := func(uid string, n int, serial state.Serial, source state.Source) state.GrantRef {
		ref := state.GrantRef{Claim: uid, Result: n}
		r.Grants = append(r.Grants, state.Grant{Ref: ref, Serial: serial, Asked: state.Asked{Source: source}})
		return ref
	}
	p0 := add("p", 0, serialA, state.SourcePool)
	c0 := add("c", 0, 0x22, state.SourceLocal)
	c1 := add("c", 1, serialL, state.SourceLocal)
	p1 := add("p", 1, serialB, state.SourcePool)
	c2 := add("c", 2, 0x22, state.SourceLocal)
	c3 := add("c", 3, serialL, state.SourceLocal)
	gone := state.GrantRef{Claim: "x"}
	got := localOrder(r, []state.GrantRef{p0, c0, c1, p1, gone, c2, c3})
	if want := []state.GrantRef{p0, c3, c1, p1, gone, c2, c0}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}

// The release of a claim with parts on two local memdevs, as the kernel sees
// it. The memdev with the lower serial goes first, and the last part of a
// memdev goes first.
func TestLocalReleaseOrder(t *testing.T) {
	const serialM = 0x22
	v := newEnv(t, fake.MemdevSpec{Serial: serialM, Ram: gib, HostBridge: 24}, fake.MemdevSpec{Serial: serialL, Ram: gib})
	reqs := []GrantRequest{
		localReq("c", 0, serialM, state.ModeDax, state.KindLocal, 256*mib),
		localReq("c", 1, serialL, state.ModeDax, state.KindLocal, 256*mib),
		localReq("c", 2, serialM, state.ModeDax, state.KindLocal, 256*mib),
		localReq("c", 3, serialL, state.ModeDax, state.KindLocal, 256*mib),
	}
	v.mustPrepare(localDriver, "c", reqs...)
	part := func(n int) string {
		g := v.grant("c", n)
		return fmt.Sprintf("%s %s", g.Got.Region, g.Got.Dax)
	}
	parts := []string{part(3), part(1), part(2), part(0)}
	logs := klogtest.Capture(t, 3)
	before := v.f.Commands()
	v.mustUnprepare(localDriver, "c")
	var deleted []string
	for _, l := range linesWithPrefix(logs(), "engine: local memdev ") {
		if _, rest, ok := strings.Cut(l, ": claim c: deleted slice "); ok {
			dax, _, _ := strings.Cut(rest, " ")
			deleted = append(deleted, dax)
		}
	}
	var want []string
	for _, p := range parts {
		want = append(want, strings.Fields(p)[1])
	}
	if !slices.Equal(deleted, want) {
		t.Fatalf("deleted %v, want %v (parts %v)", deleted, want, parts)
	}
	// The region of the memdev with the lower serial goes first.
	cmds := v.f.CommandsSince(before)
	regL, regM := strings.Fields(parts[0])[0], strings.Fields(parts[2])[0]
	if l, m := strings.Index(cmds, "destroy-region "+regL), strings.Index(cmds, "destroy-region "+regM); l < 0 || m < l {
		t.Fatalf("commands %s", cmds)
	}
	v.clean("unprepared")
}

// The engine refuses a local grant on a memdev that other claims' grants use
// in another way. It refuses before it touches anything, and the error says
// why.
func TestLocalKindConflicts(t *testing.T) {
	sharedPmem := func(uid string, shared bool) GrantRequest {
		req := localPmemReq(uid, 0, state.ModeFS, true, "")
		req.Facts.Shared = shared
		return req
	}
	for _, c := range []struct {
		name  string
		spec  fake.MemdevSpec
		first GrantRequest
		req   GrantRequest
		want  string
	}{
		{"local on local-shared", fake.MemdevSpec{Serial: serialL, Ram: gib}, sharedReq("u1"), sliceReq("x", 0, state.ModeDax, 256*mib),
			"memdev 0x11 (mem0): used as a local-shared device by claims [u1]; a local request cannot use it"},
		{"local-shared on local", fake.MemdevSpec{Serial: serialL, Ram: gib}, sliceReq("n1", 0, state.ModeNUMA, 256*mib), sharedReq("x"),
			"memdev 0x11 (mem0): used as a local device by claims [n1]; a local-shared request cannot use it"},
		{"local on local-persistent", fake.MemdevSpec{Serial: serialP, Pmem: gib}, sharedPmem("w", false),
			localReq("x", 0, serialP, state.ModeDax, state.KindLocal, 256*mib),
			"memdev 0x91 (mem0): used as a local-persistent device by claims [w]; a local request cannot use it"},
		{"shared on persistent", fake.MemdevSpec{Serial: serialP, Pmem: gib}, sharedPmem("w", false),
			localReq("x", 0, serialP, state.ModeDax, state.KindLocalShared, gib),
			"memdev 0x91 (mem0): used as a local-persistent device by claims [w]; a local-shared request cannot use it"},
		{"local-persistent on local", fake.MemdevSpec{Serial: serialL, Ram: gib}, sliceReq("n1", 0, state.ModeNUMA, 256*mib),
			localReq("x", 0, serialL, state.ModeBlock, state.KindLocalPersistent, 0),
			"memdev 0x11 (mem0): used as a local device by claims [n1]; a local-persistent request cannot use it"},
		{"persistent on shared", fake.MemdevSpec{Serial: serialL, Ram: gib}, sharedReq("u1"),
			localReq("x", 0, serialL, state.ModeBlock, state.KindLocalPersistent, 0),
			"memdev 0x11 (mem0): used as a local-shared device by claims [u1]; a local-persistent request cannot use it"},
		{"unshared on shared persistent", fake.MemdevSpec{Serial: serialP, Pmem: gib}, sharedPmem("w", true), sharedPmem("x", false),
			"memdev 0x91 (mem0): used as a shared local-persistent device by claims [w]; it is not shared now (sharedMemdevs)"},
		{"shared on unshared persistent", fake.MemdevSpec{Serial: serialP, Pmem: gib}, sharedPmem("w", false), sharedPmem("x", true),
			"memdev 0x91 (mem0): used as a not shared local-persistent device by claims [w]; it is shared now (sharedMemdevs)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, c.spec)
			v.configure(func(o *Options) { o.Shared = func(state.Serial) bool { return true } })
			if c.spec.Pmem > 0 {
				v.formatPmem("mem0", "ext4")
			}
			v.mustPrepare(localDriver, c.first.Ref.Claim, c.first)
			before := v.f.Commands()
			gen := v.st.Snapshot().Generation
			_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{c.req})
			var kind *localKindError
			if !errors.As(err, &kind) || err.Error() != c.want {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if cmds := v.f.CommandsSince(before); cmds != "" || v.st.Snapshot().Generation != gen {
				t.Fatalf("commands %q, generation %d -> %d", cmds, gen, v.st.Snapshot().Generation)
			}
			v.check("refused")
			v.mustUnprepare(localDriver, c.first.Ref.Claim)
			releaseIdleShared(v)
			v.clean("unprepared")
		})
	}
}

// A local memdev that no grant uses, but whose region is of another kind
// (an idle shared one), is released first for a grant of another kind. The
// engine drops its record.
func TestLocalKindIdleReleasedFirst(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.configure(func(o *Options) { o.Shared = func(state.Serial) bool { return true } })
	v.mustPrepare(localDriver, "s", sharedReq("s"))
	v.mustUnprepare(localDriver, "s")
	if m := v.records().Memdev(serialL); m == nil || m.State != state.MemdevIdleKept {
		t.Fatalf("memdev %+v", m)
	}
	logs := klogtest.Capture(t, 3)
	v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
	out := logs()
	wantLog(t, out, "engine: local memdev 0x11 (mem0): destroyed region0 in ", "engine: local memdev 0x11 (mem0): created region0 ")
	if i, j := strings.Index(out, "destroyed region0 in "), strings.Index(out, "created region0 "); j < i {
		t.Fatalf("the region was not released first:\n%s", out)
	}
	if m := v.records().Memdev(serialL); m.Facts.Shared || m.State != state.MemdevActive {
		t.Fatalf("memdev %+v", m)
	}
	if z := v.f.Zeroed(); len(z) != 2 {
		t.Fatalf("zeroed %v", z)
	}
	v.mustUnprepare(localDriver, "n")
	v.clean("unprepared")
}

// stepTime is the time that a step takes, as a log line shows it.
var stepTime = regexp.MustCompile(`in [0-9]+\.[0-9]+ms`)

// wantMessages fails the test unless every wanted line is a message in the
// log. "in <t>" in a wanted line stands for the time of a step.
func wantMessages(t *testing.T, logs string, want ...string) {
	t.Helper()
	var msgs []string
	for _, l := range strings.Split(logs, "\n") {
		if _, msg, ok := strings.Cut(l, "] "); ok {
			msgs = append(msgs, stepTime.ReplaceAllString(msg, "in <t>"))
		}
	}
	for _, w := range want {
		if !slices.Contains(msgs, w) {
			t.Errorf("no %q in\n  %s", w, strings.Join(msgs, "\n  "))
		}
	}
}

// The log lines of the local grants, as the documentation quotes them. They
// show the region created, and the parts created, zeroed, onlined (with the
// rounded size), offlined and deleted, and the region released. For a shared
// device they show that it is zeroed once, released with the claims left, and
// kept idle. For a persistent device they show that it is released with the
// claims left, kept at a start, and kept idle below a newer region.
func TestLocalLogLines(t *testing.T) {
	const memdev = "engine: local memdev 0x11 (mem0): "
	t.Run("local", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 100*mib))
		v.mustPrepare(localDriver, "d", sliceReq("d", 0, state.ModeDax, 128*mib))
		v.mustUnprepare(localDriver, "d")
		v.mustUnprepare(localDriver, "n")
		out := logs()
		wantMessages(t, out,
			memdev+"created region0 (devdax, dax dax0.0, NUMA node 2) in <t>",
			memdev+"destroyed region0 in <t>",
			memdev+"claim n: created slice dax0.0 mode numa size 134217728 at [0x250000000-0x257ffffff] in <t>",
			memdev+"claim n: onlined slice dax0.0 mode numa size 134217728 blocks [74] NUMA node 2 in <t>",
			memdev+"claim n: offlined slice dax0.0 mode numa size 134217728 blocks [74] in <t>",
			memdev+"claim n: deleted slice dax0.0 mode numa size 134217728 in <t>",
			memdev+"claim d: zeroed slice dax0.1 mode dax size 134217728 in <t>",
			memdev+"claim d: created slice dax0.1 mode dax size 134217728 at [0x258000000-0x25fffffff] in <t>",
			memdev+"claim d: deleted slice dax0.1 mode dax size 134217728 in <t>",
			memdev+"claim n: slice of 104857600 bytes rounded up to 134217728 (memory block size 134217728, align 2097152)")
	})
	t.Run("shared", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.configure(func(o *Options) { o.Shared = func(state.Serial) bool { return true } })
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "s1", sharedReq("s1"))
		v.mustPrepare(localDriver, "s2", sharedReq("s2"))
		v.mustUnprepare(localDriver, "s1")
		v.mustUnprepare(localDriver, "s2")
		out := logs()
		wantMessages(t, out,
			memdev+"zeroed new shared dax0.0 size 1073741824 in <t>",
			memdev+"keeping region0 and dax0.0 of the idle shared device",
			memdev+"claim s1: released shared dax0.0, claims left [s2]",
			memdev+"claim s2: released shared dax0.0, claims left []")
		if n := strings.Count(out, "zeroed new shared "); n != 1 {
			t.Errorf("%d lines of the zeroing", n)
		}
		releaseIdleShared(v)
		v.clean("released")
	})
	t.Run("persistent", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialB})
		v.formatPmem("mem0", "ext4")
		pmem := filepath.Join(v.f.DevRoot(), "pmem0")
		const memdev = "engine: local memdev 0x91 (mem0): "
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
		v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
		v.mustUnprepare(localDriver, "w")
		v.restart()
		above := rawRegion(t, v, "mem1")
		v.mustUnprepare(localDriver, "r")
		out := logs()
		wantMessages(t, out,
			memdev+"claim w: released persistent "+pmem+", claims left [r]",
			memdev+"keeping persistent region0, claims [r]",
			memdev+"keeping region0 of the idle persistent device: region1 lie above it, its release would leave a hole in the decoders of their ports")
		if strings.Contains(out, "claim r: released persistent") {
			t.Errorf("the release of the last claim says the claims left:\n%s", out)
		}
		dropRaw(t, v, above)
		v.restart()
		v.clean("released")
	})
	t.Run("persistent region created", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
		v.formatPmem("mem0", "ext4")
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
		wantMessages(t, logs(), "engine: local memdev 0x91 (mem0): created region0 (pmem, nvdimm region0) in <t>")
		v.mustUnprepare(localDriver, "w")
		v.clean("unprepared")
	})
}

// Timeouts.LocalSettle bounds how long a local grant waits for the kernel
// to set up its region: the nd region of a pmem region, or the dax device of
// a ram region bound to its driver. A pool grant waits for Timeouts.Settle.
func TestLocalSettle(t *testing.T) {
	t.Run("pmem", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
			v.formatPmem("mem0", "ext4")
			v.configure(func(o *Options) { o.Timeouts.LocalSettle = 50 * time.Millisecond })
			if got := v.e.opts.Timeouts; got.LocalSettle != 50*time.Millisecond || got.Settle != time.Minute {
				t.Fatalf("timeouts %+v", got)
			}
			v.f.PmemDelay = 200 * time.Millisecond
			start := time.Now()
			err := v.prepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
				t.Fatalf("error %v after %v", err, time.Since(start))
			}
			v.f.PmemDelay = 0
			v.check("rolled back")
			v.clean("rolled back")
			// The pool grant of the same device waits longer.
			v.f.PmemDelay = 100 * time.Millisecond
			v.mustPrepare(poolDriver, "p", fsGrant("p", false, ""))
			v.mustUnprepare(poolDriver, "p")
			v.clean("unprepared")
		})
	})
	t.Run("ram", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialA})
			v.configure(func(o *Options) { o.Timeouts.LocalSettle = 50 * time.Millisecond })
			// The kernel binds daxN.0 of a new ram region to kmem after cxl
			// create-region returns. The kernel then removes the driver link
			// and bind makes it again.
			const link = "bus/dax/devices/dax0.0/driver"
			bind := func() { v.f.LinkTo(link, "bus/dax/drivers/kmem") }
			v.f.After("cxl create-region", func() {
				v.f.Remove(link)
				// The device is bound when the rollback releases the region.
				v.f.Before("cxl disable-region", bind)
			})
			start := time.Now()
			err := v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib))
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no dax device bound to a driver appeared in region0") ||
				time.Since(start) > 2*time.Second {
				t.Fatalf("error %v after %v", err, time.Since(start))
			}
			v.check("rolled back")
			v.clean("rolled back")
			// The pool grant waits longer, until the bind after 100 ms.
			v.f.After("cxl create-region", func() {
				v.f.Remove(link)
				time.AfterFunc(100*time.Millisecond, bind)
			})
			start = time.Now()
			v.mustPrepare(poolDriver, "p", poolReq("p", 0, serialA, state.ModeNUMA, state.KindPool))
			if took := time.Since(start); took < 100*time.Millisecond {
				t.Fatalf("the pool grant was prepared in %v, before its dax device was bound", took)
			}
			v.mustUnprepare(poolDriver, "p")
			v.clean("unprepared")
		})
	})
}

// Timeouts.LocalSettle also bounds the wait of a mode numa slice for the
// memory blocks that kmem adds. Without it, a Prepare without a deadline
// would wait for blocks that never come and hold the queue of the memdev.
func TestLocalSettleSliceBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		// A first slice sets up the region, so that only the second one waits.
		v.mustPrepare(localDriver, "d", sliceReq("d", 0, state.ModeDax, 256*mib))
		v.configure(func(o *Options) { o.Timeouts.LocalSettle = 50 * time.Millisecond })
		v.f.NoKmemBlocks = true
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib)) }()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "memory blocks appeared") {
				t.Fatalf("error %v after %v", err, time.Since(start))
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the Prepare waits for memory blocks without a bound")
		}
		v.f.NoKmemBlocks = false
		v.check("rolled back")
		v.configure(nil)
		v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib))
		v.mustUnprepare(localDriver, "n")
		v.mustUnprepare(localDriver, "d")
		v.clean("unprepared")
	})
}

// The start keeps the numa part of a companion claim that a process stop
// cut. A new Prepare reuses the part when it went online, with the same dax
// device and node and no second part. When the part did not go online, the
// Prepare deletes it and makes a new part.
func TestLocalCutCompanionPart(t *testing.T) {
	companion := func() GrantRequest {
		req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		return req
	}
	ref := state.GrantRef{Claim: "comp"}
	t.Run("online", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
		v.e.afterCommit = func() {
			r := v.records()
			if g := r.Grant(ref); g != nil && g.Got.Dax != "" {
				if d := r.Region(g.Got.Region).DaxDevice(g.Got.Dax); d != nil && d.State == state.DaxKmemOnline {
					panic(fake.ErrCut)
				}
			}
		}
		if !v.cut(func() { _ = v.prepare(localDriver, "comp", companion()) }) {
			t.Fatal("not cut")
		}
		v.restart()
		v.mustKeepCut(ref.Claim)
		dax := v.grant("comp", 0).Got.Dax
		devices := v.f.Kernel().DaxDevices("region0")
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "comp", companion())
		g := v.grant("comp", 0)
		if g.Got.Dax != dax || state.NUMANodeOf(g.Got.NUMANode) != 2 || g.State != state.GrantRealised {
			t.Fatalf("grant %+v, the part was %s", g, dax)
		}
		if got := v.f.Kernel().DaxDevices("region0"); !slices.Equal(got, devices) {
			t.Fatalf("dax devices %v, were %v", got, devices)
		}
		if out := logs(); strings.Contains(out, "claim comp: created slice") || strings.Contains(out, "claim comp: deleted slice") {
			t.Fatalf("a second part:\n%s", out)
		}
		v.mustUnprepare(localDriver, "comp")
		v.mustUnprepare(localDriver, "n")
		v.clean("unprepared")
	})
	t.Run("not online", func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
		v.f.CutAfter("write bus/dax/drivers/kmem/bind")
		if !v.cut(func() { _ = v.prepare(localDriver, "comp", companion()) }) {
			t.Fatal("not cut")
		}
		v.restart()
		v.mustKeepCut(ref.Claim)
		dax := v.grant("comp", 0).Got.Dax
		if dax == "" || v.f.DaxDriver(dax) != kernel.DriverKmem {
			t.Fatalf("the cut part %q (%s)", dax, v.f.DaxDriver(dax))
		}
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(localDriver, "comp", companion())
		out2 := logs()
		deleted, created := strings.Index(out2, "claim comp: deleted slice "+dax+" "), strings.Index(out2, "claim comp: created slice ")
		if deleted < 0 || created < deleted {
			t.Fatalf("the cut part is not deleted before a new one:\n%s", out2)
		}
		if g := v.grant("comp", 0); v.f.DaxDriver(g.Got.Dax) != kernel.DriverKmem || g.State != state.GrantRealised {
			t.Fatalf("grant %+v", g)
		}
		v.mustUnprepare(localDriver, "comp")
		v.mustUnprepare(localDriver, "n")
		v.clean("unprepared")
	})
}

// A process stop cut the Prepare of a numa companion before its region was
// made, and the start kept the companion. It holds no region. The region
// that another claim of the memdev makes goes with that claim, cut or
// unprepared.
func TestLocalCutCompanionHoldsNoNewRegion(t *testing.T) {
	for _, cut := range []bool{true, false} {
		t.Run(map[bool]string{true: "cut", false: "unprepared"}[cut], func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
			req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
			v.f.CutBefore("cxl create-region")
			if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
				t.Fatal("not cut")
			}
			v.restart()
			v.mustKeepCut("comp")
			if cut {
				v.f.CutAfter("cxl create-region")
				if !v.cut(func() { _ = v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib)) }) {
					t.Fatal("not cut")
				}
				v.restart()
			} else {
				v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
				v.mustUnprepare(localDriver, "n")
			}
			if regions := v.f.Kernel().Regions(v.f.Memdev(serialL)); len(regions) > 0 {
				t.Fatalf("regions left %v", regions)
			}
			v.mustUnprepare(localDriver, "n")
			v.mustUnprepare(localDriver, "comp")
			v.clean("unprepared")
		})
	}
}

// A process stop cut the Prepare of a numa companion after its region was
// made or set up and before it got its part, and the start kept the
// companion. Its Unprepare fails. The region's whole dax device counts as
// used by the releasing grant, whether a record names it yet (set up, cxl
// destroy-region fails) or not (made, cxl disable-region fails). The retry
// releases everything.
func TestLocalCutCompanionRegionReleaseFails(t *testing.T) {
	for _, setUp := range []bool{false, true} {
		t.Run(map[bool]string{false: "made", true: "set up"}[setUp], func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
			req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
			if setUp {
				v.e.afterCommit = func() {
					if reg := v.records().Region("region0"); reg != nil && reg.SetUp {
						panic(fake.ErrCut)
					}
				}
			} else {
				v.f.CutAfter("cxl create-region")
			}
			if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
				t.Fatal("not cut")
			}
			v.restart()
			v.mustKeepCut("comp")
			v.f.FailCommand(map[bool]string{false: "cxl disable-region", true: "cxl destroy-region"}[setUp], errors.New("failed"))
			if err := v.unprepare(localDriver, "comp"); err == nil {
				t.Fatal("the release did not fail")
			}
			v.check("the release failed")
			v.mustUnprepare(localDriver, "comp")
			v.clean("unprepared")
		})
	}
}

// The Prepare of a numa companion enabled again a region that a failed
// release left disabled, and a process stop cut it before the set-up. The
// start kept the companion. The region's whole dax device, recorded as the
// seed, counts as used.
func TestLocalCutCompanionEnabledRegion(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib))
	v.f.FailCommand("cxl destroy-region", errors.New("failed"))
	if err := v.unprepare(localDriver, "n"); err == nil {
		t.Fatal("the release did not fail")
	}
	req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
	req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	v.e.afterCommit = func() {
		r := v.records()
		if reg := r.Region("region0"); reg != nil && reg.State == state.RegionOwned && !reg.SetUp && r.Grant(state.GrantRef{Claim: "comp"}) != nil {
			panic(fake.ErrCut)
		}
	}
	if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustKeepCut("comp")
	v.mustUnprepare(localDriver, "comp")
	v.mustUnprepare(localDriver, "n")
	v.clean("unprepared")
}

// The region of a numa companion that a start kept is gone. The next region
// of the memdev gets its name, and the companion does not hold that region. A
// process stop cuts the Prepare that makes it, and the start destroys it.
func TestLocalCutNextToCompanionWithoutRegion(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	comp := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
	comp.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	cut := func(cmd string, fn func()) {
		t.Helper()
		v.f.CutAfter(cmd)
		if !v.cut(fn) {
			t.Fatalf("not cut after %s", cmd)
		}
		v.restart()
	}
	cut("cxl create-region", func() { _ = v.prepare(localDriver, "comp", comp) })
	v.mustKeepCut("comp")
	cut("cxl destroy-region", func() { _ = v.unprepare(localDriver, "comp") })
	cut("cxl create-region", func() { _ = v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib)) })
	if rs := v.f.Kernel().Regions("mem0"); len(rs) != 0 {
		t.Errorf("regions %v left at the start", rs)
	}
	v.mustUnprepare(localDriver, "n")
	v.mustUnprepare(localDriver, "comp")
	v.clean("unprepared")
}

// A process stop cut the Prepare of a numa companion while it made its part
// next to another claim's part. The start kept the companion, with its dax
// device CREATING. Its Unprepare rolls that part back and releases
// everything.
func TestLocalCutCompanionCreatingPart(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
	req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
	req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	v.e.afterCommit = func() {
		for _, reg := range v.records().Regions {
			for _, d := range reg.DaxDevices {
				if d.State == state.DaxCreating {
					panic(fake.ErrCut)
				}
			}
		}
	}
	if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustKeepCut("comp")
	v.mustUnprepare(localDriver, "comp")
	v.mustUnprepare(localDriver, "n")
	v.clean("unprepared")
}

// TestLocalReleaseKeepsSliceOfAnotherRegion checks that the release of a
// local slice leaves the dax device alone when the region of the grant is
// gone and the kernel gave its name to a region of another memdev. Another
// tool removed our region. The release drops the stale records, does not
// offline or delete the device of the other region, and releases the
// memdev.
func TestLocalReleaseKeepsSliceOfAnotherRegion(t *testing.T) {
	for _, mode := range []state.Mode{state.ModeDax, state.ModeNUMA} {
		t.Run(string(mode), func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB, Ram: gib})
			v.mustPrepare(localDriver, "c", localReq("c", 0, serialL, mode, state.KindLocal, 128*mib))
			region, dax := string(v.grant("c", 0).Got.Region), v.grant("c", 0).Got.Dax
			k := v.f.Kernel()
			if mode == state.ModeNUMA {
				bs, _ := k.BlockSize()
				blocks, err := k.DaxDeviceBlocks(dax, bs)
				if err == nil {
					err = k.OfflineBlocks(blocks)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := k.DisableRegion(context.Background(), region); err != nil {
				t.Fatal(err)
			}
			if err := k.DestroyRegion(context.Background(), region); err != nil {
				t.Fatal(err)
			}
			if foreign := rawRegion(t, v, "mem1"); foreign != region {
				t.Fatalf("the foreign region is %s, want the reused name %s", foreign, region)
			}
			other := dax
			if err := k.ResizeDaxDevice(context.Background(), other, 128*mib); err != nil {
				t.Fatal(err)
			}
			size := v.f.DaxSize(other)
			v.mustUnprepare(localDriver, "c")
			if !v.f.DaxExists(other) || v.f.DaxSize(other) != size {
				t.Fatalf("the device %s of the other region: exists %v, size %d, want %d", other, v.f.DaxExists(other), v.f.DaxSize(other), size)
			}
			if _, err := k.Region(region); err != nil {
				t.Fatalf("the region of the other memdev is gone: %v", err)
			}
			wantRegion(t, v, region, "")
			if gs := v.records().Grants; len(gs) != 0 {
				t.Fatalf("grants left: %+v", gs)
			}
		})
	}
}

// The start kept the online numa part of a companion claim that a process
// stop cut, and another tool changed the part before the Prepare again. The
// Prepare must not lend the node of a part whose memory is offline or gone.
// It makes a new part instead, and it does not delete a device that replaced
// the part. (A device that replaces the part under its name is not tested:
// the kernel gives it the same device numbers, and I2 forbids an unrecorded
// device in a region of ours.)
func TestLocalCutCompanionPartChanged(t *testing.T) {
	companion := func() GrantRequest {
		req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		return req
	}
	ref := state.GrantRef{Claim: "comp"}
	ctx := context.Background()
	for _, change := range []string{"offlined", "deleted"} {
		t.Run(change, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
			v.e.afterCommit = func() {
				r := v.records()
				if g := r.Grant(ref); g != nil && g.Got.Dax != "" {
					if d := r.Region(g.Got.Region).DaxDevice(g.Got.Dax); d != nil && d.State == state.DaxKmemOnline {
						panic(fake.ErrCut)
					}
				}
			}
			if !v.cut(func() { _ = v.prepare(localDriver, "comp", companion()) }) {
				t.Fatal("not cut")
			}
			v.restart()
			v.mustKeepCut(ref.Claim)
			g := v.grant("comp", 0)
			region, dax := string(g.Got.Region), g.Got.Dax
			k := v.f.Kernel()
			bs, _ := k.BlockSize()
			blocks, err := k.DaxDeviceBlocks(dax, bs)
			if err == nil {
				err = k.OfflineBlocks(blocks)
			}
			if err == nil && change != "offlined" {
				err = k.DeleteDaxDevice(ctx, region, dax)
			}
			if err != nil {
				t.Fatal(err)
			}
			v.mustPrepare(localDriver, "comp", companion())
			g = v.grant("comp", 0)
			if g.State != state.GrantRealised || v.f.DaxDriver(g.Got.Dax) != kernel.DriverKmem {
				t.Fatalf("grant %+v", g)
			}
			info, err := k.DaxDevice(g.Got.Dax)
			if err != nil || len(info.Blocks) == 0 {
				t.Fatalf("the new part %s: %+v, %v", g.Got.Dax, info, err)
			}
			for _, b := range info.Blocks {
				if st := k.MemoryBlock(b).State; st != kernel.BlockOnline {
					t.Fatalf("block %d of the new part %s is %v", b, g.Got.Dax, st)
				}
			}
			v.mustUnprepare(localDriver, "comp")
			v.mustUnprepare(localDriver, "n")
		})
	}
}

// A process stop cut a numa companion claim after its grant became REALISED,
// and another tool offlined the memory of its part before the Prepare again.
// The grant must not verify then: the Prepare makes a new part and lends the
// node of that part, not of a part without memory.
func TestLocalCutCompanionRealisedPartOfflined(t *testing.T) {
	companion := func() GrantRequest {
		req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		return req
	}
	ref := state.GrantRef{Claim: "comp"}
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
	v.e.afterCommit = func() {
		if g := v.records().Grant(ref); g != nil && g.State == state.GrantRealised {
			panic(fake.ErrCut)
		}
	}
	if !v.cut(func() { _ = v.prepare(localDriver, "comp", companion()) }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustKeepCut(ref.Claim)
	g := v.grant("comp", 0)
	if g.State != state.GrantRealised {
		t.Fatalf("grant %+v", g)
	}
	k := v.f.Kernel()
	bs, _ := k.BlockSize()
	blocks, err := k.DaxDeviceBlocks(g.Got.Dax, bs)
	if err == nil {
		err = k.OfflineBlocks(blocks)
	}
	if err != nil {
		t.Fatal(err)
	}
	v.mustPrepare(localDriver, "comp", companion())
	g = v.grant("comp", 0)
	if g.State != state.GrantRealised {
		t.Fatalf("grant %+v", g)
	}
	info, err := k.DaxDevice(g.Got.Dax)
	if err != nil || len(info.Blocks) == 0 {
		t.Fatalf("the part %s: %+v, %v", g.Got.Dax, info, err)
	}
	for _, b := range info.Blocks {
		if st := k.MemoryBlock(b).State; st != kernel.BlockOnline {
			t.Fatalf("block %d of the part %s is %v", b, g.Got.Dax, st)
		}
	}
	v.mustUnprepare(localDriver, "comp")
	v.mustUnprepare(localDriver, "n")
}

// The Prepare of a companion whose REALISED part does not verify releases the
// part to make a new one. While the lend of the part cannot be revoked, the
// Prepare fails and the part stays.
func TestLocalCompanionMadeAgainRevokeFails(t *testing.T) {
	ref := state.GrantRef{Claim: "comp"}
	req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
	req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	cutWhenRealised(v, "comp")
	if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustKeepCut(ref.Claim)
	if err := v.e.RecordLend(context.Background(), ref, 2); err != nil {
		t.Fatal(err)
	}
	k, dax := v.f.Kernel(), v.grant("comp", 0).Got.Dax
	bs, _ := k.BlockSize()
	blocks, err := k.DaxDeviceBlocks(dax, bs)
	if err != nil || len(blocks) < 2 {
		t.Fatal(blocks, err)
	}
	// The part does not verify with one block offline.
	if err := k.OfflineBlocks(blocks[:1]); err != nil {
		t.Fatal(err)
	}
	revokeErr := errors.New("injected revoke error")
	fail := true
	v.e.opts.Revoke = func(context.Context, state.GrantRef, state.GrantLend) error {
		if fail {
			return revokeErr
		}
		return nil
	}
	if err := v.prepare(localDriver, "comp", req); !errors.Is(err, revokeErr) {
		t.Fatalf("error %v", err)
	}
	g := v.grant("comp", 0)
	if g.State != state.GrantRealised || g.Got.Dax != dax || g.Got.Lend == nil || v.f.DaxSize(dax) == 0 {
		t.Fatalf("grant %+v, %s has %d bytes", g, dax, v.f.DaxSize(dax))
	}
	if b := k.MemoryBlock(blocks[1]); b.State != kernel.BlockOnline {
		t.Fatalf("the lent memory is not online: %+v", b)
	}
	fail = false
	v.mustPrepare(localDriver, "comp", req)
	v.mustUnprepare(localDriver, "comp")
	v.clean("unprepared")
}

// The Prepare that makes a new part for a REALISED companion, because
// another tool offlined the memory of the old one, stops at any of its
// commits. The start keeps the companion, and the next Prepare must not reuse
// a part whose memory is not online. The lease of the companion had lent the
// NUMA node of the old part, so the Prepare revokes the lend before it
// deletes the old part.
func TestLocalCutCompanionMadeAgainCut(t *testing.T) {
	ref := state.GrantRef{Claim: "comp"}
	online := func(v *env, dax string) bool {
		k := v.f.Kernel()
		info, err := k.DaxDevice(dax)
		return err == nil && info.Driver == kernel.DriverKmem && len(info.Blocks) > 0 &&
			!slices.ContainsFunc(info.Blocks, func(b int) bool { return k.MemoryBlock(b).State != kernel.BlockOnline })
	}
	for n, cut := 1, true; cut; n++ {
		req := sliceReq("comp", 0, state.ModeNUMA, 256*mib)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib))
		cutWhenRealised(v, "comp")
		if !v.cut(func() { _ = v.prepare(localDriver, "comp", req) }) {
			t.Fatal("not cut")
		}
		v.restart()
		v.mustKeepCut(ref.Claim)
		if err := v.e.RecordLend(context.Background(), ref, 2); err != nil {
			t.Fatal(err)
		}
		k, dax := v.f.Kernel(), v.grant("comp", 0).Got.Dax
		bs, _ := k.BlockSize()
		blocks, err := k.DaxDeviceBlocks(dax, bs)
		if err == nil {
			err = k.OfflineBlocks(blocks)
		}
		if err != nil || len(blocks) == 0 {
			t.Fatal(blocks, err)
		}
		var revoked []bool
		v.e.opts.Revoke = func(_ context.Context, _ state.GrantRef, lend state.GrantLend) error {
			revoked = append(revoked, state.NUMANodeOf(lend.NUMANode) == 2 && v.f.DaxSize(dax) > 0)
			return nil
		}
		v.cutAfter(n)
		cut = v.cut(func() { _ = v.prepare(localDriver, "comp", req) })
		v.cutAt = 0
		if !slices.Equal(revoked, []bool{true}) {
			t.Fatalf("commit %d: revoked %v", n, revoked)
		}
		if cut {
			v.restart()
			v.mustPrepare(localDriver, "comp", req)
		}
		if g := v.grant("comp", 0); g.State != state.GrantRealised || !online(v, g.Got.Dax) {
			t.Fatalf("commit %d: grant %+v without online memory", n, g)
		}
		v.mustUnprepare(localDriver, "comp")
		v.mustUnprepare(localDriver, "n")
		v.clean("unprepared")
	}
}

// Another tool unbound the dax device of a local dax part of a prepared
// claim from device_dax before the Prepare again. The sysfs numbers stay, but
// /dev/daxN.M does not open without the driver, so the grant does not
// verify. The engine does not make the part of a prepared claim anew: the
// Prepare fails and changes nothing. It passes when device_dax has the
// device again.
func TestLocalDaxUnboundOfPreparedIsKept(t *testing.T) {
	ctx := context.Background()
	req := func() GrantRequest { return localReq("d1", 0, serialL, state.ModeDax, state.KindLocal, 200*mib) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "d1", req())
	g := v.grant("d1", 0)
	if g.State != state.GrantRealised || g.Got.Dax == "" {
		t.Fatalf("grant %+v", g)
	}
	k, zeroed := v.f.Kernel(), len(v.f.Zeroed())
	if err := k.UnbindDax(ctx, g.Got.Dax); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(ctx, []GrantRequest{req()}); err == nil || !strings.Contains(err.Error(), "is bound to") {
		t.Fatalf("error %v", err)
	}
	if again := v.grant("d1", 0); again.State != state.GrantRealised || again.Got.Dax != g.Got.Dax || len(v.f.Zeroed()) != zeroed {
		t.Fatalf("grant %+v, zeroed %v", again, v.f.Zeroed())
	}
	v.check("refused")
	if err := k.BindDax(ctx, g.Got.Dax, kernel.DriverDeviceDax); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(ctx, []GrantRequest{req()}); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(localDriver, "d1")
	v.clean("unprepared")
}

// Another tool unbound kmem from the dax device of a realised numa slice
// while its memory was online. The kernel cannot remove online memory, so
// the unbound device keeps its memory blocks online. The Unprepare offlines
// the blocks and deletes the device.
func TestLocalUnboundSliceOnlineIsDeleted(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "d", sliceReq("d", 0, state.ModeDax, 256*mib))
	v.mustPrepare(localDriver, "n", sliceReq("n", 0, state.ModeNUMA, 256*mib))
	dax := v.grant("n", 0).Got.Dax
	k := v.f.Kernel()
	info, err := k.DaxDevice(dax)
	if err != nil || len(info.Blocks) == 0 {
		t.Fatalf("the slice %s: %+v, %v", dax, info, err)
	}
	v.f.Remove("bus/dax/devices/" + dax + "/driver")
	v.mustUnprepare(localDriver, "n")
	if v.f.DaxExists(dax) {
		t.Fatalf("%s is left", dax)
	}
	for _, b := range info.Blocks {
		if st := k.MemoryBlock(b).State; st == kernel.BlockOnline {
			t.Fatalf("block %d of the deleted slice %s is online", b, dax)
		}
	}
	v.mustUnprepare(localDriver, "d")
	v.clean("unprepared")
}

// shrunkDaxEnv returns a node with the claim d1 of two dax parts, and a
// function that makes the next write of the store fail. A Prepare of the
// claim failed, and its rollback could not commit the release of the first
// part, so the part is still REALISED and the claim is KEPT. Then another
// tool shrank the part and bound it to device_dax again. The device keeps
// its numbers.
func shrunkDaxEnv(t *testing.T, reqs ...GrantRequest) (*env, func()) {
	t.Helper()
	ctx := context.Background()
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	fail := false
	v.writeFault = func() error {
		if fail {
			fail = false
			return errors.New("injected write fault")
		}
		return nil
	}
	v.restart()
	v.f.Before("write bus/dax/devices/dax0.1/size", func() { fail = true })
	v.f.FailWrite("bus/dax/devices/dax0.1/size", syscall.EIO)
	if err := v.prepare(localDriver, "d1", reqs...); err == nil || fail {
		t.Fatalf("prepare error %v, fault armed %v", err, fail)
	}
	g := v.grant("d1", 0)
	if p := v.records().Preparation(localDriver, "d1"); g.State != state.GrantRealised || p == nil || p.State != state.PreparationKept {
		t.Fatalf("grant %+v of %+v", g, p)
	}
	k := v.f.Kernel()
	major, minor, err := k.DaxDevNumbers(g.Got.Dax)
	if err == nil {
		err = k.ResizeDaxDevice(ctx, g.Got.Dax, 256*mib)
	}
	if err == nil {
		err = k.BindDax(ctx, g.Got.Dax, kernel.DriverDeviceDax)
	}
	if err != nil {
		t.Fatal(err)
	}
	if ma, mi, _ := k.DaxDevNumbers(g.Got.Dax); ma != major || mi != minor {
		t.Fatalf("%s is %d:%d after the resize, was %d:%d", g.Got.Dax, ma, mi, major, minor)
	}
	return v, func() { fail = true }
}

// The shrunk part of shrunkDaxEnv does not verify, so the kubelet's repeated
// Prepare makes the part anew with the asked size.
func TestLocalDaxShrunkIsMadeAgain(t *testing.T) {
	reqs := []GrantRequest{sliceReq("d1", 0, state.ModeDax, 512*mib), sliceReq("d1", 1, state.ModeDax, 256*mib)}
	v, _ := shrunkDaxEnv(t, reqs...)
	v.mustPrepare(localDriver, "d1", reqs...)
	g := v.grant("d1", 0)
	if size := v.f.DaxSize(g.Got.Dax); size != 512*mib || g.Got.Size != 512*mib {
		t.Fatalf("grant %+v, %s has %d bytes", g.Got, g.Got.Dax, size)
	}
	v.mustUnprepare(localDriver, "d1")
	v.clean("unprepared")
}

// The Prepare that makes the shrunk part of shrunkDaxEnv anew does not
// finish the zeroing of the new part, and the release of the part may not
// commit either. The next Prepare must not reuse the part, because the part
// may have the data of another claim. It makes a new part and zeroes it.
func TestLocalDaxMadeAgainNotZeroed(t *testing.T) {
	for _, c := range []struct {
		name string
		// stop stops the process before the zeroing. Otherwise the zeroing
		// fails.
		stop bool
		// fault makes the commit of the release fail, in the rollback or in
		// the next start.
		fault bool
	}{
		{"stop", true, false},
		{"stop, release not committed", true, true},
		{"zeroing fails", false, false},
		{"zeroing fails, release not committed", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			reqs := []GrantRequest{sliceReq("d1", 0, state.ModeDax, 512*mib), sliceReq("d1", 1, state.ModeDax, 256*mib)}
			v, failWrite := shrunkDaxEnv(t, reqs...)
			if c.stop {
				v.cutZeroing(false)
				if !v.cut(func() { _ = v.prepare(localDriver, "d1", reqs...) }) {
					t.Fatal("not cut")
				}
				_ = v.st.Close()
				v.open()
				if c.fault {
					failWrite()
				}
				if _, err := v.e.Recover(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				v.onZero = func() {
					v.f.ZeroErr = errors.New("injected zeroing error")
					if c.fault {
						failWrite()
					}
				}
				if err := v.prepare(localDriver, "d1", reqs...); err == nil || !strings.Contains(err.Error(), "injected zeroing error") {
					t.Fatalf("error %v", err)
				}
				v.f.ZeroErr = nil
			}
			if g := v.records().Grant(state.GrantRef{Claim: "d1"}); (g != nil) != c.fault || g != nil && g.State == state.GrantRealised {
				t.Fatalf("grant %+v", g)
			}
			zeroed := len(v.f.Zeroed())
			v.mustPrepare(localDriver, "d1", reqs...)
			if z := v.f.Zeroed()[zeroed:]; len(z) != 2 || !strings.Contains(z[0], " 536870912 ") {
				t.Fatalf("zeroed %v", z)
			}
			v.mustUnprepare(localDriver, "d1")
			v.clean("unprepared")
		})
	}
}

// Another tool unbound the Whole device of a realised local shared grant
// from device_dax before the Prepare again. The grant does not verify, and
// the Prepare binds device_dax again instead of returning a device that does
// not open.
func TestLocalSharedDaxUnboundIsBoundAgain(t *testing.T) {
	req := func() GrantRequest { return localReq("s1", 0, serialL, state.ModeDax, state.KindLocalShared, gib) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "s1", req())
	g := v.grant("s1", 0)
	if g.State != state.GrantRealised || g.Got.Dax == "" {
		t.Fatalf("grant %+v", g)
	}
	if err := v.f.Kernel().UnbindDax(context.Background(), g.Got.Dax); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req()}); err != nil {
		t.Fatal(err)
	}
	g = v.grant("s1", 0)
	if d := v.f.DaxDriver(g.Got.Dax); d != kernel.DriverDeviceDax || g.State != state.GrantRealised {
		t.Fatalf("grant %+v, %s is bound to %q", g, g.Got.Dax, d)
	}
	v.mustUnprepare(localDriver, "s1")
	v.clean("unprepared")
}

// Another tool disabled the region of a realised local shared grant. The
// Prepare again enables the region and sets it up again, but its zeroing
// fails. The next Prepare must not reuse the grant before it zeroed the
// memory.
func TestLocalSharedSetUpAgainNotZeroed(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "s1", sharedReq("s1"))
	if err := v.f.Kernel().DisableRegion(context.Background(), string(v.grant("s1", 0).Got.Region)); err != nil {
		t.Fatal(err)
	}
	prepareAgain := func() error {
		_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{sharedReq("s1")})
		return err
	}
	v.f.ZeroErr = errors.New("injected zeroing error")
	if err := prepareAgain(); err == nil || !strings.Contains(err.Error(), "injected zeroing error") {
		t.Fatalf("error %v", err)
	}
	v.f.ZeroErr = nil
	for range 2 {
		if err := prepareAgain(); err != nil {
			t.Fatal(err)
		}
		// One zeroing for the new region, and one after it was set up again.
		if z := v.f.Zeroed(); len(z) != 2 {
			t.Fatalf("zeroed %v", z)
		}
	}
	v.check("set up again")
	v.mustUnprepare(localDriver, "s1")
	v.clean("unprepared")
}

// deletedSlice clears the dax device of the grant for the seed daxN.0 too,
// because the device lists no user afterwards.
func TestDeletedSliceClearsGotDax(t *testing.T) {
	for dax, st := range map[string]state.DaxDeviceState{"dax0.0": state.DaxUnbound, "dax0.1": state.DaxCreating} {
		ref := state.GrantRef{Claim: "x"}
		r := &state.Records{
			Regions: []state.Region{{Name: "region0", DaxDevices: []state.DaxDevice{{Name: dax, State: st, Users: []state.GrantRef{ref}}}}},
			Grants:  []state.Grant{{Ref: ref, Got: state.Got{Region: "region0", Dax: dax}}},
		}
		if err := deletedSlice(r, ref, "region0", dax); err != nil {
			t.Fatal(dax, err)
		}
		if g := r.Grant(ref); g.Got.Dax != "" {
			t.Errorf("%s: Got.Dax %q after deletedSlice", dax, g.Got.Dax)
		}
	}
}

// Another tool bound the Whole device of a realised local shared grant to
// kmem. The engine does not take a device that another tool uses: the
// Prepare fails instead of returning a /dev/daxN.0 that does not open, and
// the device stays as it is.
func TestLocalSharedDaxForeignDriverIsRefused(t *testing.T) {
	req := func() GrantRequest { return localReq("s1", 0, serialL, state.ModeDax, state.KindLocalShared, gib) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.mustPrepare(localDriver, "s1", req())
	dax := v.grant("s1", 0).Got.Dax
	k := v.f.Kernel()
	if err := k.UnbindDax(context.Background(), dax); err != nil {
		t.Fatal(err)
	}
	if err := k.BindDax(context.Background(), dax, kernel.DriverKmem); err != nil {
		t.Fatal(err)
	}
	_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req()})
	if err == nil || !strings.Contains(err.Error(), "not device_dax") {
		t.Fatalf("error %v", err)
	}
	if d := v.f.DaxDriver(dax); d != kernel.DriverKmem {
		t.Fatalf("%s is bound to %q", dax, d)
	}
}

// shrinkWhole shrinks a dax device to 128 MiB and binds it to device_dax
// again, as another tool would. The device keeps its numbers.
func shrinkWhole(t *testing.T, v *env, dax string) {
	t.Helper()
	k := v.f.Kernel()
	err := k.ResizeDaxDevice(context.Background(), dax, 128*mib)
	if err == nil {
		err = k.BindDax(context.Background(), dax, kernel.DriverDeviceDax)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// A Prepare refuses the whole dax device of a region after another tool
// shrank it: a claim must not get less memory than its grant says. The
// Prepare that the kubelet repeats and the Prepare of another claim of a
// shared memdev both fail, and neither changes the device. When the device
// has its size again, both pass.
func TestWholeDaxShrunkIsRefused(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		driver string
		memdev fake.MemdevSpec
		req    func(uid string) GrantRequest
		shared bool
	}{
		{"local shared", localDriver, fake.MemdevSpec{Serial: serialL, Ram: gib}, sharedReq, true},
		{"pool", poolDriver, fake.MemdevSpec{Serial: serialA}, func(uid string) GrantRequest {
			return poolReq(uid, 0, serialA, state.ModeDax, state.KindPool)
		}, false},
		{"pool shared", poolDriver, fake.MemdevSpec{Serial: serialA}, func(uid string) GrantRequest {
			return poolReq(uid, 0, serialA, state.ModeDax, state.KindPoolShared)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newEnv(t, tc.memdev)
			v.mustPrepare(tc.driver, "c1", tc.req("c1"))
			dax := v.grant("c1", 0).Got.Dax
			k := v.f.Kernel()
			full, err := k.DaxDeviceSize(dax)
			if err != nil {
				t.Fatal(err)
			}
			shrinkWhole(t, v, dax)

			refused := func(what string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "another tool resized it") {
					t.Fatalf("%s: error %v", what, err)
				}
				if size, err := k.DaxDeviceSize(dax); err != nil || size != 128*mib {
					t.Fatalf("%s: %s has %d bytes: %v", what, dax, size, err)
				}
				if d := k.DaxDriver(dax); d != kernel.DriverDeviceDax {
					t.Fatalf("%s: %s is bound to %q", what, dax, d)
				}
			}
			_, err = v.e.PrepareGrants(ctx, []GrantRequest{tc.req("c1")})
			refused("the claim again", err)
			if tc.shared {
				refused("another claim", v.prepare(tc.driver, "c2", tc.req("c2")))
				if g := v.records().Grant(state.GrantRef{Claim: "c2"}); g != nil {
					t.Fatalf("the refused claim has the grant %+v", g)
				}
			}

			if err := k.ResizeDaxDevice(ctx, dax, full); err != nil {
				t.Fatal(err)
			}
			if err := k.BindDax(ctx, dax, kernel.DriverDeviceDax); err != nil {
				t.Fatal(err)
			}
			if _, err := v.e.PrepareGrants(ctx, []GrantRequest{tc.req("c1")}); err != nil {
				t.Fatal(err)
			}
			if tc.shared {
				v.mustPrepare(tc.driver, "c2", tc.req("c2"))
				if g := v.grant("c2", 0); g.Got.Dax != dax || g.Got.Size != full {
					t.Fatalf("grant %+v, want %s of %d bytes", g, dax, full)
				}
			}
			finish(t, v, tc.name)
		})
	}
}

// A rollback kept the region of a shared local memdev, and another tool
// shrank its dax device and bound it to device_dax. The next Prepare sets
// the region up again and refuses the device too. When no driver has the
// device, the Prepare gives it all the memory of the region again.
func TestKeptWholeDaxShrunkIsRefused(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB})
	regionAboveNext(t, v, "mem1")
	v.f.ZeroErr = errors.New("injected zeroing fault")
	if err := v.prepare(localDriver, "s1", sharedReq("s1")); err == nil {
		t.Fatal("the Prepare succeeded")
	}
	v.f.ZeroErr = nil
	wantRegion(t, v, "region0", state.RegionKept)
	shrinkWhole(t, v, "dax0.0")
	if err := v.prepare(localDriver, "s1", sharedReq("s1")); err == nil || !strings.Contains(err.Error(), "another tool resized it") {
		t.Fatalf("error %v", err)
	}
	wantRegion(t, v, "region0", state.RegionKept)
	if z := v.f.Zeroed(); len(z) != 0 {
		t.Fatalf("zeroed %v", z)
	}
	if err := v.f.Kernel().UnbindDax(context.Background(), "dax0.0"); err != nil {
		t.Fatal(err)
	}
	v.mustPrepare(localDriver, "s1", sharedReq("s1"))
	if g := v.grant("s1", 0); g.Got.Size != gib {
		t.Fatalf("grant %+v", g)
	}
	if z := v.f.Zeroed(); len(z) != 1 {
		t.Fatalf("zeroed %v", z)
	}
	dropRaw(t, v, "region1")
	finish(t, v, "prepared")
}

// TestLocalSliceUnreadable checks that a Prepare fails when it cannot read
// the new dax device of a slice, and that the rollback deletes the device.
// The next Prepare makes the slice with its device numbers.
func TestLocalSliceUnreadable(t *testing.T) {
	for _, mode := range []state.Mode{state.ModeNUMA, state.ModeDax} {
		t.Run(string(mode), func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
			v.mustPrepare(localDriver, "d1", sliceReq("d1", 0, state.ModeDax, 256*mib))
			req := sliceReq("d2", 0, mode, 256*mib)
			v.unreadableWhen("bus/dax/devices/dax0.1/dev", func(r *state.Records) bool {
				g := r.Grant(req.Ref)
				return g != nil && g.Got.Dax == "dax0.1"
			})
			err := v.prepare(localDriver, "d2", req)
			if err == nil || !strings.Contains(err.Error(), "dax0.1: dev: ") {
				t.Fatalf("error %v, want the unreadable dev of dax0.1", err)
			}
			if g := v.records().Grant(req.Ref); g != nil || v.f.DaxExists("dax0.1") {
				t.Fatalf("the rollback left the grant %+v, dax0.1 exists %v", g, v.f.DaxExists("dax0.1"))
			}
			v.mustPrepare(localDriver, "d2", req)
			g := v.grant("d2", 0)
			if d := v.records().Region(g.Got.Region).DaxDevice(g.Got.Dax); d == nil || d.Dev.IsZero() {
				t.Fatalf("the record of %s: %+v", g.Got.Dax, d)
			}
			v.mustUnprepare(localDriver, "d2")
			v.mustUnprepare(localDriver, "d1")
			v.clean("unprepared")
		})
	}
}

// TestLocalSliceRoomUnreadable checks that a Prepare that cannot read the
// size of the unused daxN.0 fails with that error. It must not count the
// device as empty, because the region then seems to have no room.
func TestLocalSliceRoomUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	req := sliceReq("d1", 0, state.ModeDax, 256*mib)
	v.unreadableWhen("bus/dax/devices/dax0.0/size", func(r *state.Records) bool {
		reg := r.Region("region0")
		return reg != nil && reg.SetUp
	})
	err := v.prepare(localDriver, "d1", req)
	if err == nil || errors.Is(err, kernel.ErrNoRoom) || !strings.Contains(err.Error(), "dax0.0: size: ") {
		t.Fatalf("error %v, want the unreadable size of dax0.0", err)
	}
	v.mustPrepare(localDriver, "d1", req)
	v.mustUnprepare(localDriver, "d1")
	v.clean("unprepared")
}

// TestLocalSharedUnreadableSize checks that a Prepare of a shared memdev
// fails when it cannot read the size of the device for the grant. It must
// not give the claim a device of 0 bytes.
func TestLocalSharedUnreadableSize(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	v.configure(func(o *Options) { o.Shared = func(state.Serial) bool { return true } })
	v.unreadableWhen("bus/dax/devices/dax0.0/size", func(r *state.Records) bool {
		reg := r.Region("region0")
		return reg != nil && reg.Zeroed
	})
	err := v.prepare(localDriver, "s1", sharedReq("s1"))
	if err == nil || !strings.Contains(err.Error(), "dax0.0: ") {
		t.Fatalf("error %v, want the unreadable size of dax0.0", err)
	}
	v.mustPrepare(localDriver, "s1", sharedReq("s1"))
	if g := v.grant("s1", 0); g.Got.Size != gib {
		t.Fatalf("the grant got %d bytes, want %d", g.Got.Size, gib)
	}
	v.mustUnprepare(localDriver, "s1")
}
