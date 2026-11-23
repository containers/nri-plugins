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
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// serialQ is a second memdev of persistent memory.
const serialQ = 0x92

// twoPmemEnv returns a node with the memdevs of persistent memory serialP
// (mem0) and serialQ (mem1), each with an ext4 filesystem.
func twoPmemEnv(t *testing.T) *env {
	t.Helper()
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialQ, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.formatPmem("mem1", "ext4")
	return v
}

// qGrant returns the request for a reader of mode fs on serialQ.
func qGrant(uid string, n int) GrantRequest {
	return fsReq(poolReq(uid, n, serialQ, state.ModeFS, state.KindPoolPersistent), true, "")
}

// TestReleaseGroupFirstGone checks that the release handles the case where
// another release took the group's first grant before this release got the
// memdev's queue. The periodic retry of the stale lease binds can do that.
func TestReleaseGroupFirstGone(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "c", fsGrant("c", true, ""))
	refs := []state.GrantRef{{Claim: "gone"}, v.grant("c", 0).Ref}
	ctx, end := v.e.Request(context.Background())
	err := v.e.releaseGroup(ctx, serialP, refs, newReleaseCall(v.e, ReleaseUnprepare, refs))
	end()
	if err != nil {
		t.Fatal(err)
	}
	if g := v.records().Grant(refs[1]); g != nil {
		t.Fatalf("grant %s", g.State)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestReleaseOneHolderDeadline checks that the holder waits of one release
// call end at one deadline. Two held memdevs fail together within about one
// holder wait.
func TestReleaseOneHolderDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := twoPmemEnv(t)
		v.mustPrepare(poolDriver, "c", fsGrant("c", true, ""), qGrant("c", 1))
		devs := []string{v.grant("c", 0).Got.BlockDevice.Name, v.grant("c", 1).Got.BlockDevice.Name}
		for _, dev := range devs {
			v.f.SetHolder(dev, "someone")
		}
		holder := v.e.opts.Timeouts.Holder
		start := time.Now()
		err := v.unprepare(poolDriver, "c")
		took := time.Since(start)
		if err == nil || strings.Count(err.Error(), "is still in use") != 2 {
			t.Fatalf("error %v", err)
		}
		if took > holder*3/2 {
			t.Fatalf("the release took %v, the holder wait is %v", took, holder)
		}
		for _, dev := range devs {
			v.f.SetHolder(dev, "")
		}
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	})
}

// TestReleaseStaleRetryKeepsTheDeadline checks that the holder deadline of a
// release starts after the retry of the stale lease binds. A release after the
// retry that waited for a holder of another memdev leaves the call its own
// holder wait.
func TestReleaseStaleRetryKeepsTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := twoPmemEnv(t)
		busyCompanion(t, v)
		devP := v.grant("c", 0).Got.BlockDevice.Name
		v.f.SetHolder(devP, "someone")
		v.mustPrepare(poolDriver, "r", qGrant("r", 0))
		devQ := v.grant("r", 0).Got.BlockDevice.Name
		v.f.SetHolder(devQ, "briefly")
		holder := v.e.opts.Timeouts.Holder
		time.AfterFunc(holder*3/2, func() { v.f.SetHolder(devQ, "") })
		if err := v.unprepare(poolDriver, "r"); err != nil {
			t.Fatalf("unprepare r: %v", err)
		}
		v.f.SetHolder(devP, "")
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	})
}

// TestReleaseOneCallTogether checks that one call releases the writer and the
// reader of one claim on one memdev together. The release unmounts the node
// mount without a remount read-only first. The release of a claim next to
// another claim's grant says so.
func TestReleaseOneCallTogether(t *testing.T) {
	v := pmemEnv(t, "ext4")
	w := fsGrant("c", false, "")
	r := fsGrant("c", true, "")
	r.Ref.Result = 1
	v.mustPrepare(poolDriver, "c", w, r)
	logs := klogtest.Capture(t, 3)
	v.mustUnprepare(poolDriver, "c")
	if out := logs(); strings.Contains(out, "remounted") || strings.Contains(out, "read-only flag") {
		t.Fatalf("the claim's own reader kept the node mount:\n%s", out)
	}
	v.clean("unprepared")
	v.mustPrepare(poolDriver, "r1", fsGrant("r1", true, ""))
	v.mustPrepare(poolDriver, "r2", fsGrant("r2", true, ""))
	logs = klogtest.Capture(t, 3)
	v.mustUnprepare(poolDriver, "r1")
	if out := logs(); !strings.Contains(out, "memdev 0x91 is still used by another claim") {
		t.Fatalf("no line of the other claim in\n%s", out)
	}
	v.mustUnprepare(poolDriver, "r2")
	v.clean("unprepared")
}

// TestReleaseKeepsNodeMountOfBusyCompanion checks a companion whose Unprepare
// failed on its busy lease bind. The companion still uses its node mount, so
// the Unprepare of another fs claim keeps the node mount. After the holder of
// the bind ended, the repeated Unprepare of the companion unbinds, unmounts
// and releases the memdev.
func TestReleaseKeepsNodeMountOfBusyCompanion(t *testing.T) {
	v := pmemEnv(t, "erofs")
	mnt, target := busyCompanionNextToReader(t, v)
	v.mustUnprepare(poolDriver, "r")
	v.mustBeMounted("after the Unprepare of r", mnt, target)
	v.f.SetBusy(target, false)
	v.mustUnprepare(poolDriver, "c")
	v.mustNotBeMounted("after the Unprepare again of c", mnt, target)
	v.clean("unprepared")
}

// TestReleaseRecordedBlockDeviceOfAnother checks the release of a persistent
// grant whose region a failed release left disabled. If the recorded block
// device name is another memdev's block device now, the release does not wait
// for a holder of it, so the mount of the other memdev does not fail the
// release.
func TestReleaseRecordedBlockDeviceOfAnother(t *testing.T) {
	v := twoPmemEnv(t)
	v.mustPrepare(poolDriver, "q", qGrant("q", 0))
	recorded := *v.grant("q", 0).Got.BlockDevice
	v.f.FailCommand("cxl destroy-region", errors.New("cxl region: cmd_destroy_region: failed"))
	if err := v.unprepare(poolDriver, "q"); err == nil {
		t.Fatal("the release succeeded")
	}
	v.check("release failed")
	v.mustPrepare(localDriver, "p", localPmemReq("p", 0, state.ModeFS, false, ""))
	if bd := v.grant("p", 0).Got.BlockDevice; bd.Name != recorded.Name || bd.Dev == recorded.Dev {
		t.Fatalf("block device of p %+v, of q %+v: not the same name with other numbers", bd, recorded)
	}
	v.mustUnprepare(poolDriver, "q")
	v.mustUnprepare(localDriver, "p")
	v.clean("unprepared")
}

// TestReleaseFailedParts checks the release of local parts that fail. The
// driver never hands out a local part again after its release failed, and it
// keeps the region. The part's grant stays RELEASING until the next Unprepare
// of its claim. A numa part whose memory is offlined in part keeps the rest
// online. A part that fails to delete after its offline is kept too. A part
// keeps its claim KEPT in two cases: its rollback cannot offline it, or a stop
// cut it after the online and its offline fails at the start.
func TestReleaseFailedParts(t *testing.T) {
	newLocal := func(t *testing.T) *env { return newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}) }
	numa := func(uid string, size uint64) GrantRequest { return sliceReq(uid, 0, state.ModeNUMA, size) }
	dax := func(uid string) GrantRequest { return sliceReq(uid, 0, state.ModeDax, 128*mib) }
	wantOnline := func(t *testing.T, v *env, want ...int) {
		t.Helper()
		var online []int
		for b := 74; b < 82; b++ {
			if v.f.BlockState(b) == kernel.BlockStateOnline {
				online = append(online, b)
			}
		}
		if !slices.Equal(online, want) {
			t.Fatalf("online blocks %v, want %v", online, want)
		}
	}
	wantPart := func(t *testing.T, v *env, uid, dax string, size uint64, driver string, st state.GrantState) {
		t.Helper()
		g := v.grant(uid, 0)
		if g == nil || g.State != st || g.Got.Dax != dax || v.f.DaxSize(dax) != size || v.f.DaxDriver(dax) != driver {
			t.Fatalf("grant of %s %+v, %s size %d driver %q", uid, g, dax, v.f.DaxSize(dax), v.f.DaxDriver(dax))
		}
	}
	notHandedOut := func(t *testing.T, v *env, uid, dax string) {
		t.Helper()
		if got := v.grant(uid, 0).Got.Dax; got == dax {
			t.Fatalf("%s of a failed release handed out to %s", dax, uid)
		}
	}
	wantErrText := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || err.Error() != want {
			t.Errorf("error %v, want %q", err, want)
		}
	}

	t.Run("offline fails", func(t *testing.T) {
		v := newLocal(t)
		v.mustPrepare(localDriver, "n1", numa("n1", 256*mib))
		v.mustPrepare(localDriver, "d1", dax("d1"))
		v.f.FailWrite(blockState(75), syscall.EBUSY)
		wantErrText(t, v.unprepare(localDriver, "n1"), "memdev 0x11 (mem0): deleting slice dax0.0: cannot offline its memory (in use?): memory75: offline: device or resource busy")
		wantOnline(t, v, 75)
		wantPart(t, v, "n1", "dax0.0", 256*mib, kernel.DriverKmem, state.GrantReleasing)
		wantPreparation(t, v, localDriver, "n1", state.PreparationUnpreparing)
		v.mustPrepare(localDriver, "n2", numa("n2", 128*mib))
		notHandedOut(t, v, "n2", "dax0.0")
		v.mustUnprepare(localDriver, "n1")
		if v.f.DaxSize("dax0.0") != 0 || strings.Contains(v.f.Commands(), "destroy-region") {
			t.Fatalf("dax0.0 size %d after the retry; commands:\n%s", v.f.DaxSize("dax0.0"), v.f.Commands())
		}
		n2 := v.grant("n2", 0).Got.Dax
		wantOnline(t, v, 77)
		v.f.FailWrite("bus/dax/devices/"+n2+"/size", syscall.EBUSY)
		wantErrText(t, v.unprepare(localDriver, "n2"), "memdev 0x11 (mem0): deleting slice "+n2+": "+n2+": set size 0: device or resource busy")
		wantOnline(t, v)
		wantPart(t, v, "n2", n2, 128*mib, "", state.GrantReleasing)
		v.mustUnprepare(localDriver, "n2")
		v.mustUnprepare(localDriver, "d1")
		v.clean("unprepared")
	})
	t.Run("rollback cannot offline", func(t *testing.T) {
		v := newLocal(t)
		v.mustPrepare(localDriver, "n1", numa("n1", 128*mib))
		v.mustPrepare(localDriver, "d1", dax("d1"))
		v.mustPrepare(localDriver, "d2", dax("d2"))
		v.mustUnprepare(localDriver, "n1")
		// dax0.0 again, on the free blocks 74 and 77.
		v.f.FailWrite(blockState(77), syscall.EIO)
		v.f.FailWrite(blockState(74), nil, syscall.EBUSY)
		wantErrText(t, v.prepare(localDriver, "n4", numa("n4", 256*mib)), "memdev 0x11 (mem0): memory77: online_movable: input/output error")
		wantPart(t, v, "n4", "dax0.0", 256*mib, kernel.DriverKmem, state.GrantReleasing)
		if r := v.f.DaxRanges("dax0.0"); len(r) != 2 || r[0].Start != 74*128*mib || r[1].Start != 77*128*mib {
			t.Fatalf("dax0.0 at %v", r)
		}
		wantOnline(t, v, 74)
		wantPreparation(t, v, localDriver, "n4", state.PreparationKept)
		// The last other claim keeps the region for it.
		v.mustUnprepare(localDriver, "d1")
		v.mustUnprepare(localDriver, "d2")
		if strings.Contains(v.f.Commands(), "destroy-region") {
			t.Fatalf("region released with the part of a failed release:\n%s", v.f.Commands())
		}
		wantRegion(t, v, "region0", state.RegionOwned)
		v.mustUnprepare(localDriver, "n4")
		wantOnline(t, v)
		v.clean("unprepared")
	})
	t.Run("cut after online, offline fails at the start", func(t *testing.T) {
		v := newLocal(t)
		v.mustPrepare(localDriver, "d1", dax("d1"))
		v.f.CutAfter("write " + blockState(75) + " online_movable")
		if !v.cut(func() { _ = v.prepare(localDriver, "n1", numa("n1", 128*mib)) }) {
			t.Fatal("the Prepare was not cut")
		}
		v.f.FailWrite(blockState(75), syscall.EBUSY)
		v.restart()
		wantPart(t, v, "n1", "dax0.1", 128*mib, kernel.DriverKmem, state.GrantRealising)
		wantPreparation(t, v, localDriver, "n1", state.PreparationKept)
		v.mustPrepare(localDriver, "d2", dax("d2"))
		notHandedOut(t, v, "d2", "dax0.1")
		wantOnline(t, v, 75)
		v.mustUnprepare(localDriver, "n1")
		if v.f.DaxExists("dax0.1") {
			t.Fatal("dax0.1 left")
		}
		v.mustUnprepare(localDriver, "d1")
		v.mustUnprepare(localDriver, "d2")
		v.clean("unprepared")
	})
}

// twoBinds prepares the companion claim c with two lease binds on serialP
// and returns their targets.
func twoBinds(t *testing.T, v *env) []string {
	t.Helper()
	dir := filepath.Dir(companionTarget(v))
	var targets []string
	var reqs []GrantRequest
	for n := range 2 {
		r := bindReq("c", filepath.Join(dir, fmt.Sprintf("data%d", n)))
		r.Ref.Result = n
		r.Lend = &state.GrantLend{Lease: fmt.Sprintf("0123abc%d", n), Name: fmt.Sprintf("data%d", n)}
		targets = append(targets, r.BindTarget)
		reqs = append(reqs, r)
	}
	v.mustPrepare(poolDriver, "c", reqs...)
	return targets
}

// TestReleaseTwoBinds checks that one release of two companion grants on the
// same memdev unbinds both lease binds before it waits for the memdev's
// holders. The bind of the second grant holds the block device, so a
// release that unbinds the second grant after the shared node mount went
// would time out on it.
func TestReleaseTwoBinds(t *testing.T) {
	v := pmemEnv(t, "ext4")
	twoBinds(t, v)
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestReleaseTwoBindsBusy checks that a busy bind of one of two companion
// grants stops the release before the node mount goes. The failed bind stays
// STALE and both grants stay users of the node mount. A later release
// finishes.
func TestReleaseTwoBindsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		targets := twoBinds(t, v)
		v.f.SetBusy(targets[1], true)
		start := time.Now()
		err := v.unprepare(poolDriver, "c")
		if err == nil || !strings.Contains(err.Error(), "unmounting") || errors.Is(err, errHolder) {
			t.Fatalf("error %v", err)
		}
		if d := time.Since(start); d >= v.e.opts.Timeouts.Holder {
			t.Fatalf("the release waited %v for a holder", d)
		}
		if b := v.grant("c", 0).Got.Bind; b.State != state.BindAbsent {
			t.Fatalf("bind 0 %+v", b)
		}
		if b := v.grant("c", 1).Got.Bind; b.State != state.BindStale {
			t.Fatalf("bind 1 %+v", b)
		}
		if m := v.mount("c", 0); len(m.Users) != 2 {
			t.Fatalf("mount users %v", m.Users)
		}
		v.f.SetBusy(targets[1], false)
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	})
}

// TestReleaseKeepsRegionOfAnotherMemdev checks that the release of a pool
// grant does not destroy a region that has the name of the grant's region
// but lies on another memdev. Another tool removed our region, and the kernel
// gave its name to a new region of that memdev. The release drops the stale
// record and leaves the new region alone.
func TestReleaseKeepsRegionOfAnotherMemdev(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	v.mustPrepare(poolDriver, "a", poolReq("a", 0, serialA, state.ModeDax, state.KindPool))
	region := string(v.grant("a", 0).Got.Region)
	if err := v.f.Kernel().DisableRegion(context.Background(), region); err != nil {
		t.Fatal(err)
	}
	dropRaw(t, v, region)
	if foreign := rawRegion(t, v, "mem1"); foreign != region {
		t.Fatalf("the foreign region is %s, want the reused name %s", foreign, region)
	}
	v.mustUnprepare(poolDriver, "a")
	if _, err := v.f.Kernel().Region(region); err != nil {
		t.Fatalf("the region of the other memdev is gone: %v", err)
	}
	wantRegion(t, v, region, "")
}

// TestReleaseFlagsOfReplacedDevice checks the release of the last writer of a
// memdev whose namespace was replaced. An old reader that a start left
// unrestored and a new reader on the replacement device remain. The release
// finds the device for the read-only flag from the grant that verifies, so
// the replacement becomes read-only whatever the order of the claims is.
func TestReleaseFlagsOfReplacedDevice(t *testing.T) {
	for _, names := range [][2]string{{"a-old", "z-new"}, {"z-old", "a-new"}} {
		t.Run(names[0], func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			reader := func(uid string) GrantRequest {
				r := poolReq(uid, 0, serialP, state.ModeBlock, state.KindPoolPersistent)
				r.Asked.ReadOnly = true
				return r
			}
			v.mustPrepare(poolDriver, names[0], reader(names[0]))
			v.f.RenamePmem("region0", "pmem3", "259:9")
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: names[0]}}) {
				t.Fatalf("recovered %+v", out)
			}
			v.mustPrepare(poolDriver, names[1], reader(names[1]))
			v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
			pmem := filepath.Join(v.f.DevRoot(), "pmem3")
			if v.f.IsReadOnly(pmem) {
				t.Fatal("the device is read-only with a writer")
			}
			v.mustUnprepare(poolDriver, "w")
			if !v.f.IsReadOnly(pmem) {
				t.Fatal("the release of the last writer left the replacement device read-write")
			}
			v.mustUnprepare(poolDriver, names[0])
			v.mustUnprepare(poolDriver, names[1])
			v.clean("unprepared")
		})
	}
}

// TestReleaseMountCommitFails checks one release call of two grants that share
// a node mount with a surviving claim, when the commit that removes them from
// the mount's users fails. Neither grant may be released then: the second
// grant must not skip the cleanup that the first one failed to commit. The
// repeated Unprepare releases both.
func TestReleaseMountCommitFails(t *testing.T) {
	v := pmemEnv(t, "ext4")
	w := fsGrant("c", false, "")
	r := fsGrant("c", true, "")
	r.Ref.Result = 1
	v.mustPrepare(poolDriver, "c", w, r)
	v.mustPrepare(poolDriver, "s", fsGrant("s", true, ""))
	mnt := v.mount("c", 0).Path
	armed := true
	v.writeFault = func() error {
		// The release of the last writer makes the superblock read-only
		// just before the commit that removes the users.
		if mi, _ := v.f.Kernel().Mounted(mnt); mi != nil && mi.SuperReadOnly() && armed {
			armed = false
			return errors.New("injected write fault")
		}
		return nil
	}
	v.restart()
	if err := v.unprepare(poolDriver, "c"); err == nil || armed {
		t.Fatalf("unprepare error %v, fault armed %v", err, armed)
	}
	v.check("the release failed")
	v.mustUnprepare(poolDriver, "c")
	v.mustUnprepare(poolDriver, "s")
	v.clean("unprepared")
}

// TestStaleWriterGivesNoPermissions checks the grants of one memdev after a
// namespace was replaced: a writer that a start left unrestored on the old
// block device is no writer of the replacement device. Its fs mount is gone
// and the namespace is renamed. Then a reader of the replacement is prepared
// (the device stays read-only), a start recovers the reader (it makes the
// device read-only), and a valid writer is prepared and released (the device
// is read-only again, and so is the node mount that the unrestored grant
// still lists).
func TestStaleWriterGivesNoPermissions(t *testing.T) {
	setup := func(t *testing.T) (*env, string) {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(poolDriver, "old", fsGrant("old", false, ""))
		if err := v.f.Kernel().Unmount(v.mount("old", 0).Path); err != nil {
			t.Fatal(err)
		}
		v.f.RenamePmem("region0", "pmem3", "259:9")
		if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "old"}}) {
			t.Fatalf("recovered %+v", out)
		}
		r := poolReq("r", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
		r.Asked.ReadOnly = true
		v.mustPrepare(poolDriver, "r", r)
		return v, filepath.Join(v.f.DevRoot(), "pmem3")
	}
	wantReadOnly := func(t *testing.T, v *env, pmem, what string) {
		t.Helper()
		if !v.f.IsReadOnly(pmem) {
			t.Fatalf("%s: the replacement device is read-write without a valid writer", what)
		}
	}
	finish := func(v *env) {
		v.mustUnprepare(poolDriver, "r")
		v.mustUnprepare(poolDriver, "old")
		v.clean("unprepared")
	}
	t.Run("prepare", func(t *testing.T) {
		v, pmem := setup(t)
		wantReadOnly(t, v, pmem, "the reader is prepared")
		finish(v)
	})
	t.Run("recover", func(t *testing.T) {
		v, pmem := setup(t)
		if _, err := v.f.Kernel().SetBlockDeviceReadOnly(pmem, false); err != nil {
			t.Fatal(err)
		}
		v.restart()
		wantReadOnly(t, v, pmem, "the start recovered the reader")
		finish(v)
	})
	t.Run("release", func(t *testing.T) {
		v, pmem := setup(t)
		v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
		if v.f.IsReadOnly(pmem) {
			t.Fatal("the replacement device is read-only with a valid writer")
		}
		v.mustUnprepare(poolDriver, "w")
		wantReadOnly(t, v, pmem, "the writer is released")
		finish(v)
	})
}

// TestReleaseLastWriterNextToStaleWriter releases the only valid writer of a
// memdev whose other grant is a writer that a start left unrestored on a
// replaced namespace, with no reader of the replacement. The node mount that
// the unrestored grant lists must be read-only afterwards, as must the device.
func TestReleaseLastWriterNextToStaleWriter(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "old", fsGrant("old", false, ""))
	if err := v.f.Kernel().Unmount(v.mount("old", 0).Path); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "old"}}) {
		t.Fatalf("recovered %+v", out)
	}
	pmem := filepath.Join(v.f.DevRoot(), "pmem3")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	v.mustUnprepare(poolDriver, "w")
	if !v.f.IsReadOnly(pmem) {
		t.Fatal("the replacement device is read-write without a valid writer")
	}
	v.mustUnprepare(poolDriver, "old")
	v.clean("unprepared")
}

// TestReleaseMemdevReplugged checks a memdev that is unplugged under a
// prepared claim and plugged again while the driver runs. The kernel leaves
// the region hollow, and cxl destroy-region refuses such a region. So the
// Unprepare of the memdev's last claim deletes the hollow region. The
// Prepare of a new claim of a local persistent memdev deletes it too before
// it makes a new region, so the hollow region does not keep its address
// range.
func TestReleaseMemdevReplugged(t *testing.T) {
	replug := func(v *env, spec fake.MemdevSpec) {
		v.f.Unplug(spec.Serial)
		v.f.Plug(spec)
	}
	deleted := func(t *testing.T, v *env) {
		t.Helper()
		if !strings.Contains(v.f.Commands(), "delete_region") {
			t.Fatalf("the hollow region was not deleted:\n%s", v.f.Commands())
		}
	}
	t.Run("pool dax", func(t *testing.T) {
		spec := fake.MemdevSpec{Serial: serialA}
		v := newEnv(t, spec)
		v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool))
		replug(v, spec)
		v.mustUnprepare(poolDriver, "c")
		deleted(t, v)
		v.clean("unprepared")
	})
	// The memory of a numa claim stays online when its memdev goes, and
	// the driver does not delete a hollow region with online memory. So
	// the Unprepare tries the deletion once and keeps the region's record.
	t.Run("pool numa", func(t *testing.T) {
		spec := fake.MemdevSpec{Serial: serialA}
		v := newEnv(t, spec)
		v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool))
		region := v.grant("c", 0).Got.Region
		replug(v, spec)
		logs := klogtest.Capture(t, 3)
		v.mustUnprepare(poolDriver, "c")
		tries := linesWithPrefix(logs(), "engine: pool memdev 0xa1: "+string(region)+" has no target decoder")
		if len(tries) != 1 || !strings.Contains(tries[0], "its memdev was removed under it") {
			t.Fatalf("deletions tried: %q", tries)
		}
		wantRegion(t, v, string(region), state.RegionHollowOwned)
		if m := v.records().Memdev(serialA); m == nil || !slices.Equal(m.Hollow, []state.RegionRef{region}) || len(m.Grants) > 0 {
			t.Fatalf("memdev %+v", m)
		}
	})
	t.Run("pool fs", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(poolDriver, "c", fsGrant("c", true, ""))
		mnt := v.mount("c", 0).Path
		replug(v, fake.MemdevSpec{Serial: serialP, Pmem: gib})
		v.mustUnprepare(poolDriver, "c")
		v.mustNotBeMounted("unprepared", mnt)
		deleted(t, v)
		v.clean("unprepared")
	})
	t.Run("local fs", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		a, b := localPmemReq("a", 0, state.ModeFS, true, ""), localPmemReq("b", 0, state.ModeFS, true, "")
		v.mustPrepare(localDriver, "a", a)
		replug(v, fake.MemdevSpec{Serial: serialP, Pmem: gib})
		if err := v.prepare(localDriver, "b", b); err == nil || !strings.Contains(err.Error(), "unprepare them") {
			t.Fatalf("Prepare next to the claim on the hollow region: %v", err)
		}
		v.mustUnprepare(localDriver, "a")
		deleted(t, v)
		v.mustPrepare(localDriver, "b", b)
		v.mustUnprepare(localDriver, "b")
		v.clean("unprepared")
	})
	t.Run("local block", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(localDriver, "a", localPmemReq("a", 0, state.ModeBlock, true, ""))
		replug(v, fake.MemdevSpec{Serial: serialP, Pmem: gib})
		v.mustPrepare(localDriver, "b", localPmemReq("b", 0, state.ModeBlock, true, ""))
		deleted(t, v)
		v.mustUnprepare(localDriver, "a")
		v.mustUnprepare(localDriver, "b")
		v.clean("unprepared")
	})
}
