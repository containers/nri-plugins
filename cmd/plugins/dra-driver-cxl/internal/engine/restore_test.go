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
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestRecoverRestoresFlags checks that the start makes the superblock of a
// node mount and the read-only flag of its block device what the prepared
// uses derive. A node mount that is gone is mounted again read-write for a
// writer, and the block device that was left read-only becomes writable
// first. A read-write superblock without a writer, as when a stop cut the
// Prepare of the writer after its remount read-write, becomes read-only,
// and then the block device does. A read-only superblock under a writer
// becomes read-write, with the block device first. If a node mount is gone
// and its block device is another device now, the start does not mount it
// again, and it logs the line that the observer counts.
func TestRecoverRestoresFlags(t *testing.T) {
	for _, source := range sources {
		t.Run(string(source), func(t *testing.T) {
			driver := driverOf(source)
			v := pmemEnv(t, "ext4")
			k := v.f.Kernel()
			pmem := filepath.Join(v.f.DevRoot(), "pmem0")
			wantFlags := func(what, mnt string, readOnly bool) {
				t.Helper()
				mi, err := k.Mounted(mnt)
				if err != nil || mi == nil || mi.SuperReadOnly() != readOnly || v.f.IsReadOnly(pmem) != readOnly {
					t.Fatalf("%s: node mount %+v (%v), block device read-only %v, want read-only %v", what, mi, err, v.f.IsReadOnly(pmem), readOnly)
				}
			}
			v.mustPrepare(driver, "w", fsUse(source, "w", false, ""))
			v.mustPrepare(driver, "r", fsUse(source, "r", true, ""))
			direct := v.mount("w", 0).Path

			// The mount is gone and its block device is read-only. The start
			// mounts it again read-write.
			if err := k.Unmount(direct); err != nil {
				t.Fatal(err)
			}
			if _, err := k.SetBlockDeviceReadOnly(pmem, true); err != nil {
				t.Fatal(err)
			}
			n := mountCalls(v)
			v.restart()
			wantMountCalls(t, v, n, "blkroset "+pmem+" 0", "fsmount "+pmem+" "+direct+" ext4 rw dax=always")
			wantFlags("mounted again", direct, false)

			// The writer is gone, and its repeated Prepare was cut after the
			// remount read-write. The start makes the superblock read-only.
			v.mustUnprepare(driver, "w")
			v.f.CutMount(direct)
			if !v.cut(func() { _ = v.prepare(driver, "w", fsUse(source, "w", false, "")) }) {
				t.Fatal("not cut")
			}
			wantFlags("cut", direct, false)
			n = mountCalls(v)
			if out := v.restart(); !slices.Equal(out.Released, []state.GrantRef{{Claim: "w"}}) {
				t.Fatalf("recovered %+v", out)
			}
			wantMountCalls(t, v, n, "syncfs "+direct, "remount "+direct+" ro", "blkroset "+pmem+" 1")
			wantFlags("remounted read-only", direct, true)

			// A writer is back, and the superblock and the block device were
			// made read-only behind it. The start makes them read-write.
			v.mustPrepare(driver, "w", fsUse(source, "w", false, ""))
			if err := k.Remount(direct, false); err != nil {
				t.Fatal(err)
			}
			if _, err := k.SetBlockDeviceReadOnly(pmem, true); err != nil {
				t.Fatal(err)
			}
			n = mountCalls(v)
			v.restart()
			wantMountCalls(t, v, n, "blkroset "+pmem+" 0", "remount "+direct+" rw")
			wantFlags("remounted read-write", direct, false)
			if viol := v.f.Violations(); len(viol) > 0 {
				t.Fatalf("violations %v", viol)
			}

			// The mount is gone and the block device is another device. The
			// start does not mount it again.
			if err := k.Unmount(direct); err != nil {
				t.Fatal(err)
			}
			v.f.RenamePmem("region0", "pmem3", "259:9")
			logs := klogtest.Capture(t, 3)
			n = mountCalls(v)
			out := v.restart()
			wantMountCalls(t, v, n)
			if !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "r"}, {Claim: "w"}}) {
				t.Fatalf("recovered %+v", out)
			}
			changed := "memdev 0x91: its fsdax namespace is namespace0.0 with " + filepath.Join(v.f.DevRoot(), "pmem3") +
				" (259:9), not namespace0.0 with " + pmem + " (259:1) as prepared"
			// A pool claim is unrestored because of its node mount, with the
			// line that the observer counts. A local claim is unrestored
			// because of its block device, with the line of its memdev
			// only.
			want := "not restoring " + direct + ": " + changed
			line, notRemounted := "engine: claim ns/r: "+want, true
			if source == state.SourceLocal {
				want, line, notRemounted = changed, "engine: local memdev 0x91 (mem0): "+changed, false
			}
			for _, ref := range out.Unrestored {
				if why := out.Why[ref]; why == nil || why.Error() != want {
					t.Errorf("%s unrestored for %v, want %q", ref, why, want)
				}
			}
			lines := logs()
			wantLog(t, lines, line)
			counted := ""
			for _, l := range strings.Split(lines, "\n") {
				if (strings.Contains(l, "not restoring") || strings.Contains(l, "not binding")) && counted == "" {
					counted = l
				}
			}
			switch {
			case notRemounted && counted == "":
				t.Errorf("no line that the observer counts in\n%s", lines)
			case !notRemounted && counted != "":
				t.Errorf("the start logged %q, which the observer counts", counted)
			}
			if mi, _ := k.Mounted(direct); mi != nil {
				t.Fatalf("mounted again: %+v", mi)
			}
			v.mustUnprepare(driver, "w")
			v.mustUnprepare(driver, "r")
			v.clean("unprepared")
		})
	}
}

// TestRecoverUnrestored checks a PREPARED claim whose block device is
// another device now. Its grant becomes REALISED_UNRESTORED and its
// preparation PREPARED_UNRESTORED. A repeated Prepare fails while the claim
// does not verify, and its Unprepare releases it.
func TestRecoverUnrestored(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	direct := v.mount("w", 0).Path
	if err := v.f.Kernel().Unmount(direct); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	out := v.restart()
	if !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "w"}}) {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("w", 0); g.State != state.GrantUnrestored {
		t.Fatalf("grant %s", g.State)
	}
	if p := v.records().Preparation(poolDriver, "w"); p.State != state.PreparationUnrestored {
		t.Fatalf("preparation %s", p.State)
	}
	if m := v.records().Region("region0").Mount(state.AccessDirect); m.State != state.MountUnrestored {
		t.Fatalf("mount %+v", m)
	}
	v.check("unrestored")
	// A later start that finds the other block device still leaves both
	// grants unrestored.
	ref := state.GrantRef{Claim: "w"}
	if out := v.restart(); len(out.Unrestored) > 0 || out.Why[ref] == nil {
		t.Fatalf("recovered again %+v", out)
	}
	if p := v.records().Preparation(poolDriver, "w"); p.State != state.PreparationUnrestored {
		t.Fatalf("preparation again %s", p.State)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{fsGrant("w", false, "")}); err == nil ||
		!strings.Contains(err.Error(), "cannot be restored") {
		t.Fatalf("Prepare again: %v", err)
	}
	if g := v.grant("w", 0); g.State != state.GrantUnrestored {
		t.Fatalf("the Prepare again released the grant: %s", g.State)
	}
	// The release waits for the holders of the region's block device now,
	// not of the block device as prepared.
	logs := klogtest.Capture(t, 3)
	v.mustUnprepare(poolDriver, "w")
	want := fmt.Sprintf("claim ns/w: its node mount %s was not restored at start; the release of pool memdev 0x91 waits for the holders of %s, the block device of its region now, not of %s",
		direct, filepath.Join(v.f.DevRoot(), "pmem3"), filepath.Join(v.f.DevRoot(), "pmem0"))
	if out := logs(); !strings.Contains(out, want) {
		t.Fatalf("no %q in\n%s", want, out)
	}
	v.clean("unprepared")
}

// TestRestoreWriterReadOnly checks the repeated Prepares of a writer and a
// reader that a start left unrestored, while their node mount is read-only
// and the kernel refuses to remount it read-write. The writer stays
// unrestored, also when the Prepare of the reader restores the reader, and
// the record says that the mount is read-only. The next Prepare of the writer
// restores it when the kernel remounts the filesystem.
func TestRestoreWriterReadOnly(t *testing.T) {
	v := pmemEnv(t, "ext4")
	w, r := fsGrant("w", false, ""), fsGrant("r", true, "")
	v.mustPrepare(poolDriver, "w", w)
	v.mustPrepare(poolDriver, "r", r)
	k, mnt, bd := v.f.Kernel(), v.mount("w", 0).Path, *v.grant("w", 0).Got.BlockDevice
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 2 {
		t.Fatalf("recovered %+v", out)
	}
	v.f.RenamePmem("region0", filepath.Base(bd.Name), devNumOf(bd.Dev))
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(bd.Name, mnt, "ext4", false, []string{"dax=always"}); err != nil {
		t.Fatal(err)
	}
	v.f.SetRemountError(mnt, syscall.EROFS)

	prepare := func(req GrantRequest) error {
		_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req})
		return err
	}
	want := func(what string, writer, reader state.GrantState, mount state.MountState) {
		t.Helper()
		if g := v.grant("w", 0); g.State != writer {
			t.Errorf("%s: writer %s, want %s", what, g.State, writer)
		}
		if g := v.grant("r", 0); g.State != reader {
			t.Errorf("%s: reader %s, want %s", what, g.State, reader)
		}
		if m := v.mount("w", 0); m.State != mount {
			t.Errorf("%s: mount %s, want %s", what, m.State, mount)
		}
		v.check(what)
	}
	if err := prepare(r); err != nil {
		t.Fatal(err)
	}
	want("reader restored", state.GrantUnrestored, state.GrantRealised, state.MountedRO)
	if err := prepare(w); !errors.Is(err, errReadOnlyMount) {
		t.Fatalf("error %v, want %v", err, errReadOnlyMount)
	}
	want("writer refused", state.GrantUnrestored, state.GrantRealised, state.MountedRO)
	v.f.SetRemountError(mnt, nil)
	if err := prepare(w); err != nil {
		t.Fatal(err)
	}
	want("writer restored", state.GrantRealised, state.GrantRealised, state.MountedRW)
	v.mustUnprepare(poolDriver, "w")
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestRecoverWriterReadOnly checks the starts of the driver while the node
// mount of an unrestored writer is read-only and the kernel refuses to
// remount it read-write. The writer stays unrestored with the reason, and
// the record says that the mount is mounted. A start restores the writer when
// the kernel remounts the filesystem. The reader of the second case is
// restored at once, and the block device stays read-only for it.
func TestRecoverWriterReadOnly(t *testing.T) {
	for _, reader := range []bool{false, true} {
		t.Run(fmt.Sprintf("reader=%v", reader), func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			w := fsGrant("w", false, "")
			v.mustPrepare(poolDriver, "w", w)
			claims := 1
			if reader {
				v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
				claims = 2
			}
			k, mnt, bd := v.f.Kernel(), v.mount("w", 0).Path, *v.grant("w", 0).Got.BlockDevice
			if err := k.Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			v.f.RenamePmem("region0", "pmem3", "259:9")
			if out := v.restart(); len(out.Unrestored) != claims {
				t.Fatalf("recovered %+v", out)
			}
			v.f.RenamePmem("region0", filepath.Base(bd.Name), devNumOf(bd.Dev))
			if err := os.MkdirAll(mnt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := k.FSMount(bd.Name, mnt, "ext4", false, []string{"dax=always"}); err != nil {
				t.Fatal(err)
			}
			v.f.SetRemountError(mnt, syscall.EROFS)

			out := v.restart()
			if len(out.Restored) != claims-1 || !errors.Is(out.Why[w.Ref], errReadOnlyMount) {
				t.Fatalf("recovered %+v", out)
			}
			if g, m := v.grant("w", 0), v.mount("w", 0); g.State != state.GrantUnrestored || m.State != state.MountedRO {
				t.Fatalf("writer %s, mount %s", g.State, m.State)
			}
			wantPreparation(t, v, poolDriver, "w", state.PreparationUnrestored)
			if reader && !v.f.IsReadOnly(bd.Name) {
				t.Fatalf("%s is read-write without a restored writer", bd.Name)
			}
			v.f.SetRemountError(mnt, nil)
			if out := v.restart(); len(out.Restored) != 1 || len(out.Why) != 0 {
				t.Fatalf("recovered %+v", out)
			}
			wantPreparation(t, v, poolDriver, "w", state.PreparationPrepared)
			if mi, _ := k.Mounted(mnt); mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(bd.Name) {
				t.Fatalf("node mount of a restored writer %+v", mi)
			}
			v.mustUnprepare(poolDriver, "w")
			if reader {
				v.mustUnprepare(poolDriver, "r")
			}
			v.clean("unprepared")
		})
	}
}

// TestRecoverWriterUnreadable checks a start that cannot read the memdev of
// the region of a prepared writer. The writer's block device may still be the
// region's, so the filesystem and the block device stay read-write for the
// running pod. The release of the writer makes them read-only for the reader.
func TestRecoverWriterUnreadable(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	k, mnt, bd := v.f.Kernel(), v.mount("w", 0).Path, v.grant("w", 0).Got.BlockDevice.Name
	show := hide(v, "bus/cxl/devices/region0/target0")
	recoverUnchecked(t, v)
	if mi, _ := k.Mounted(mnt); mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(bd) {
		t.Fatalf("a start that cannot read the memdev made the writer's filesystem read-only: %+v", mi)
	}
	wantPreparation(t, v, poolDriver, "w", state.PreparationPrepared)
	show()
	v.restart()
	v.mustUnprepare(poolDriver, "w")
	if mi, _ := k.Mounted(mnt); mi == nil || !mi.SuperReadOnly() || !v.f.IsReadOnly(bd) {
		t.Fatalf("the filesystem is read-write without a writer: %+v", mi)
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestRecordNodeMountUnrestoredUser checks a new claim that mounts the
// replacement block device of a memdev while an older grant of the same node
// mount is unrestored because its block device changed. The older grant
// records the old device, so it stays REALISED_UNRESTORED and its
// preparation stays PREPARED_UNRESTORED.
func TestRecordNodeMountUnrestoredUser(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	if err := v.f.Kernel().Unmount(v.mount("w", 0).Path); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 1 {
		t.Fatalf("recovered %+v", out)
	}
	v.mustPrepare(poolDriver, "n", fsGrant("n", false, ""))
	if g := v.grant("w", 0); g.State != state.GrantUnrestored {
		t.Fatalf("the old grant is %s on the replacement device", g.State)
	}
	wantPreparation(t, v, poolDriver, "w", state.PreparationUnrestored)
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{fsGrant("w", false, "")}); err == nil {
		t.Fatal("Prepare again of the old grant succeeded")
	}
	if g := v.grant("w", 0); g.State != state.GrantUnrestored {
		t.Fatalf("the Prepare again made the old grant %s", g.State)
	}
}

// TestRecoverMountOfReplacedDevice checks a start that finds a mount of the
// replacement block device at the node mount of an unrestored grant. The
// replacement has the old name and other device numbers. A new claim
// mounted it, and its Unprepare left the mount, because the old grant lists
// it. The mount is not the old grant's filesystem, so the start leaves the
// grant unrestored, also for a cached mount on a loop device.
func TestRecoverMountOfReplacedDevice(t *testing.T) {
	for _, access := range []state.Access{state.AccessDirect, state.AccessCached} {
		t.Run(string(access), func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			v.mustPrepare(poolDriver, "old", fsGrant("old", false, access))
			mnt := v.mount("old", 0).Path
			if err := v.f.Kernel().Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			v.f.RenamePmem("region0", "pmem0", "259:9")
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "old"}}) {
				t.Fatalf("recovered %+v", out)
			}
			v.mustPrepare(poolDriver, "new", fsGrant("new", true, access))
			v.mustUnprepare(poolDriver, "new")
			before, _ := v.f.Kernel().Mounted(mnt)
			if before == nil {
				t.Fatal("the Unprepare of the new claim left no mount")
			}
			ref := state.GrantRef{Claim: "old"}
			if out := v.restart(); len(out.Restored) > 0 || out.Why[ref] == nil || !strings.Contains(out.Why[ref].Error(), "259:1") {
				t.Fatalf("recovered %+v", out)
			}
			if g := v.grant("old", 0); g.State != state.GrantUnrestored {
				t.Fatalf("the old grant is %s on the replacement's mount", g.State)
			}
			wantPreparation(t, v, poolDriver, "old", state.PreparationUnrestored)
			if mi, _ := v.f.Kernel().Mounted(mnt); mi == nil || mi.Source != before.Source {
				t.Fatalf("the mount changed: %+v", mi)
			}
		})
	}
}

// TestRecoverRestored checks that the driver mounts an unrestored grant
// again once its block device is the one prepared. A repeated Prepare does
// it, and the grant becomes REALISED with its mount MOUNTED_RW. The next
// start does it for a reader, and its mount becomes MOUNTED_RO.
func TestRecoverRestored(t *testing.T) {
	for _, writer := range []bool{true, false} {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(poolDriver, "c", fsGrant("c", !writer, ""))
		g, mnt := v.grant("c", 0), v.mount("c", 0).Path
		if err := v.f.Kernel().Unmount(mnt); err != nil {
			t.Fatal(err)
		}
		v.f.RenamePmem("region0", "pmem3", "259:9")
		if out := v.restart(); len(out.Unrestored) != 1 {
			t.Fatalf("recovered %+v", out)
		}
		v.f.RenamePmem("region0", "pmem0", "259:1")
		if writer {
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{fsGrant("c", false, "")}); err != nil {
				t.Fatal(err)
			}
		} else if out := v.restart(); len(out.Restored) != 1 {
			t.Fatalf("restored %+v", out)
		}
		want := state.MountedRO
		if writer {
			want = state.MountedRW
		}
		if g := v.grant("c", 0); g.State != state.GrantRealised {
			t.Fatalf("grant %s", g.State)
		}
		if m := v.records().Region(g.Got.Region).Mount(g.Got.Mount); m.State != want {
			t.Fatalf("mount %+v", m)
		}
		v.mustUnprepare(poolDriver, "c")
	}
}

// TestRestoredBind checks an fs companion grant that lost its node mount
// and lease bind in a new mount namespace, and whose node mount a start
// cannot mount again. A repeated Prepare mounts the node mount and binds
// it again.
func TestRestoredBind(t *testing.T) {
	v := pmemEnv(t, "ext4")
	req := fsGrant("c", true, "")
	req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	v.mustPrepare(poolDriver, "c", req)
	k := v.f.Kernel()
	for _, mnt := range []string{req.BindTarget, v.mount("c", 0).Path} {
		if err := k.Unmount(mnt); err != nil {
			t.Fatal(err)
		}
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 1 {
		t.Fatalf("recovered %+v", out)
	}
	v.f.RenamePmem("region0", "pmem0", "259:1")
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
		t.Fatal(err)
	}
	if mi, _ := k.Mounted(req.BindTarget); mi == nil {
		t.Fatal("not bound again")
	}
	v.check("restored")
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRestoredBindForeign checks a repeated Prepare of an unrestored fs
// companion whose lease bind target holds another filesystem now. The
// Prepare fails, because the companion has no lease bind to lend from, and
// the foreign mount stays.
func TestRestoredBindForeign(t *testing.T) {
	v := pmemEnv(t, "ext4")
	req := fsGrant("c", true, "")
	req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	v.mustPrepare(poolDriver, "c", req)
	k := v.f.Kernel()
	for _, mnt := range []string{req.BindTarget, v.mount("c", 0).Path} {
		if err := k.Unmount(mnt); err != nil {
			t.Fatal(err)
		}
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 1 {
		t.Fatalf("recovered %+v", out)
	}
	v.f.RenamePmem("region0", "pmem0", "259:1")
	if err := k.Mount("tmpfs", req.BindTarget, "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err == nil {
		t.Fatal("Prepare again succeeded without the lease bind")
	}
	if mi, _ := k.Mounted(req.BindTarget); mi == nil || mi.FSType != "tmpfs" {
		t.Fatalf("the foreign mount is %+v", mi)
	}
	if err := k.Unmount(req.BindTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
		t.Fatalf("Prepare again without the foreign mount: %v", err)
	}
	if mi, _ := k.Mounted(req.BindTarget); mi == nil || mi.FSType == "tmpfs" {
		t.Fatalf("not bound: %+v", mi)
	}
	v.check("restored")
}

// TestRecoverPoolBlockChanged checks a pool block grant whose block device
// is not its region's block device at a start. The grant becomes
// REALISED_UNRESTORED, because the start verifies every grant kind, and its
// preparation becomes PREPARED_UNRESTORED. A repeated Prepare restores the
// grant once the block device is the prepared one again.
func TestRecoverPoolBlockChanged(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.mustPrepare(poolDriver, "b", poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent))
	v.f.RenamePmem("region0", "pmem3", "259:9")
	out := v.restart()
	if !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "b"}}) || out.Why[state.GrantRef{Claim: "b"}] == nil {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("b", 0); g.State != state.GrantUnrestored {
		t.Fatalf("grant %s", g.State)
	}
	wantPreparation(t, v, poolDriver, "b", state.PreparationUnrestored)
	req := poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err == nil || !strings.Contains(err.Error(), "as prepared") {
		t.Fatalf("Prepare again with another block device: %v", err)
	}
	v.f.RenamePmem("region0", "pmem0", "259:0")
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
		t.Fatalf("Prepare again: %v", err)
	}
	if g := v.grant("b", 0); g.State != state.GrantRealised {
		t.Fatalf("grant %s after the Prepare again", g.State)
	}
	v.mustUnprepare(poolDriver, "b")
	v.clean("unprepared")
}

// TestRecoverLoopRecorded checks two cases. When the start mounts a cached
// node mount again on another loop device, it records that loop device.
// When a repeated Prepare mounts an unrestored node mount again, it makes
// the mount's other grants REALISED too.
func TestRecoverLoopRecorded(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r1", fsGrant("r1", true, state.AccessCached))
	v.mustPrepare(poolDriver, "r2", fsGrant("r2", true, state.AccessCached))
	mnt := v.mount("r1", 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	// Another loop device takes the number of the old one.
	other := filepath.Join(v.dir, "other")
	if err := os.WriteFile(other, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := k.ConfigureLoop(other, false); err != nil {
		t.Fatal(err)
	}
	v.restart()
	g := v.grant("r1", 0)
	m := v.records().Region(g.Got.Region).Mount(g.Got.Mount)
	if mi, _ := k.Mounted(mnt); mi == nil || mi.Source != m.Loop || m.Path != mnt {
		t.Fatalf("mounted %+v, mount %+v, grant %+v", mi, m, g.Got)
	}
	// The grant is unrestored because its block device is not the one
	// prepared.
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 2 {
		t.Fatalf("recovered %+v", out)
	}
	v.f.RenamePmem("region0", "pmem0", "259:1")
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{fsGrant("r1", true, state.AccessCached)}); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"r1", "r2"} {
		if g := v.grant(uid, 0); g.State != state.GrantRealised {
			t.Fatalf("grant %s: %s", uid, g.State)
		}
	}
	// The front-end makes the preparation of r1, after PrepareGrants.
	if p := v.records().Preparation(poolDriver, "r2"); p.State != state.PreparationPrepared {
		t.Fatalf("preparation r2: %s", p.State)
	}
	v.mustUnprepare(poolDriver, "r1")
	v.mustUnprepare(poolDriver, "r2")
	v.clean("unprepared")
}

// TestRecoverRestoredBlock checks that a start restores a block grant that
// the previous start left unrestored, once the namespace's block device is
// the one prepared. The grant becomes REALISED and its preparation PREPARED
// without a Prepare again, because the grant has no node mount that a start
// would mount.
func TestRecoverRestoredBlock(t *testing.T) {
	for _, source := range sources {
		t.Run(string(source), func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			driver := driverOf(source)
			req := localPmemReq("b", 0, state.ModeBlock, true, "")
			if source == state.SourcePool {
				req = poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
				req.Asked.ReadOnly = true
			}
			v.mustPrepare(driver, "b", req)
			v.f.RenamePmem("region0", "pmem3", "259:9")
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "b"}}) {
				t.Fatalf("recovered %+v", out)
			}
			if p := v.records().Preparation(driver, "b"); p.State != state.PreparationUnrestored {
				t.Fatalf("preparation %s", p.State)
			}
			v.f.RenamePmem("region0", "pmem0", "259:1")
			if out := v.restart(); !slices.Equal(out.Restored, []state.GrantRef{{Claim: "b"}}) {
				t.Fatalf("restored %+v", out)
			}
			if g := v.grant("b", 0); g.State != state.GrantRealised {
				t.Fatalf("grant %s", g.State)
			}
			if p := v.records().Preparation(driver, "b"); p.State != state.PreparationPrepared {
				t.Fatalf("preparation %s", p.State)
			}
			v.mustUnprepare(driver, "b")
			v.clean("unprepared")
		})
	}
}

// TestRecoverBlockGrantsEachIdentity checks a start that finds grants of one
// memdev with different recorded block devices: an old grant that is
// unrestored because the namespace was replaced, and a new grant on the
// replacement. The start judges each grant by its own record, whatever the
// order of the grants is. The old grant stays unrestored and the new one
// stays realised.
func TestRecoverBlockGrantsEachIdentity(t *testing.T) {
	for _, names := range [][2]string{{"a-old", "z-new"}, {"z-old", "a-new"}} {
		t.Run(names[0], func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			oldRef, newRef := state.GrantRef{Claim: names[0]}, state.GrantRef{Claim: names[1]}
			req := func(uid string) GrantRequest {
				r := poolReq(uid, 0, serialP, state.ModeBlock, state.KindPoolPersistent)
				r.Asked.ReadOnly = true
				return r
			}
			v.mustPrepare(poolDriver, names[0], req(names[0]))
			v.f.RenamePmem("region0", "pmem3", "259:9")
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{oldRef}) {
				t.Fatalf("recovered %+v", out)
			}
			v.mustPrepare(poolDriver, names[1], req(names[1]))
			pmem := filepath.Join(v.f.DevRoot(), "pmem3")
			for range 2 {
				if _, err := v.f.Kernel().SetBlockDeviceReadOnly(pmem, false); err != nil {
					t.Fatal(err)
				}
				out := v.restart()
				if !v.f.IsReadOnly(pmem) {
					t.Fatal("the start did not set the replacement device read-only")
				}
				if len(out.Unrestored) > 0 || len(out.Restored) > 0 || out.Why[oldRef] == nil || out.Why[newRef] != nil {
					t.Fatalf("recovered %+v", out)
				}
				if g := v.grant(names[0], 0); g.State != state.GrantUnrestored {
					t.Fatalf("old grant %s", g.State)
				}
				if g := v.grant(names[1], 0); g.State != state.GrantRealised {
					t.Fatalf("new grant %s", g.State)
				}
				wantPreparation(t, v, poolDriver, names[0], state.PreparationUnrestored)
				wantPreparation(t, v, poolDriver, names[1], state.PreparationPrepared)
			}
			v.mustUnprepare(poolDriver, names[0])
			v.mustUnprepare(poolDriver, names[1])
			v.clean("unprepared")
		})
	}
}

// TestRecoverSharedMountEachIdentity checks a start that finds two users of
// one node mount with different recorded block devices: an old grant that is
// unrestored because the namespace was replaced, and a new grant that mounted
// the replacement device. The start verifies the mount against the user whose
// record matches the device now, whatever the order of the grants is. The new
// grant stays realised, the mount stays ours, and the old grant stays
// unrestored.
func TestRecoverSharedMountEachIdentity(t *testing.T) {
	for _, names := range [][2]string{{"a-old", "z-new"}, {"z-old", "a-new"}} {
		t.Run(names[0], func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			oldRef, newRef := state.GrantRef{Claim: names[0]}, state.GrantRef{Claim: names[1]}
			v.mustPrepare(poolDriver, names[0], fsGrant(names[0], false, ""))
			direct := v.mount(names[0], 0).Path
			if err := v.f.Kernel().Unmount(direct); err != nil {
				t.Fatal(err)
			}
			v.f.RenamePmem("region0", "pmem3", "259:9")
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{oldRef}) {
				t.Fatalf("recovered %+v", out)
			}
			v.mustPrepare(poolDriver, names[1], fsGrant(names[1], false, ""))
			for range 2 {
				out := v.restart()
				if len(out.Unrestored) > 0 || len(out.Restored) > 0 || out.Why[newRef] != nil {
					t.Fatalf("recovered %+v", out)
				}
				if g := v.grant(names[0], 0); g.State != state.GrantUnrestored {
					t.Fatalf("old grant %s", g.State)
				}
				if g := v.grant(names[1], 0); g.State != state.GrantRealised {
					t.Fatalf("new grant %s", g.State)
				}
				if m := v.mount(names[1], 0); m.State != state.MountedRW {
					t.Fatalf("mount %+v", m)
				}
				wantPreparation(t, v, poolDriver, names[0], state.PreparationUnrestored)
				wantPreparation(t, v, poolDriver, names[1], state.PreparationPrepared)
			}
			v.mustUnprepare(poolDriver, names[0])
			v.mustUnprepare(poolDriver, names[1])
			v.clean("unprepared")
		})
	}
}
