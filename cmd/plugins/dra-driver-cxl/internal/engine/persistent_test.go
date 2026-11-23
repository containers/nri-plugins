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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestPersistentBlockWriter checks that a writable block grant creates the
// device's fsdax namespace and leaves the block device read-write. Its
// release destroys the region and disables the memdev. The namespace stays
// in the labels.
func TestPersistentBlockWriter(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.mustPrepare(poolDriver, "b1", poolReq("b1", 0, serialP, state.ModeBlock, state.KindPoolPersistent))
	g := v.grant("b1", 0)
	if g.Got.BlockDevice == nil || g.Got.Namespace == "" || g.Intent.NdRegion == "" || v.f.IsReadOnly(g.Got.BlockDevice.Name) {
		t.Fatalf("grant %+v", g)
	}
	// The block writer needs the device alone, so a reader is refused.
	err := v.prepare(poolDriver, "b2", fsGrant("b2", true, ""))
	if err == nil || !strings.Contains(err.Error(), "mode block read-write needs the device alone on this node") {
		t.Fatalf("error %v", err)
	}
	v.mustUnprepare(poolDriver, "b1")
	v.clean("unprepared")
	if !v.f.Labels(serialP) {
		t.Fatal("the labels went with the region")
	}
}

// TestPersistentBlockWriterMadeReadOnly checks a repeated Prepare of a writer
// of mode block after another tool set its block device read-only. The
// Prepare makes the device read-write again, also when it restores a grant
// that a start left unrestored. If the kernel refuses that, the Prepare fails
// and keeps the grant as it was.
func TestPersistentBlockWriterMadeReadOnly(t *testing.T) {
	for _, want := range []state.GrantState{state.GrantRealised, state.GrantUnrestored} {
		t.Run(string(want), func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
			req := poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
			v.mustPrepare(poolDriver, "b", req)
			bd := *v.grant("b", 0).Got.BlockDevice
			dev := bd.Name
			if want == state.GrantUnrestored {
				v.f.RenamePmem("region0", "pmem3", "259:9")
				v.restart()
				v.f.RenamePmem("region0", filepath.Base(dev), devNumOf(bd.Dev))
			}
			if _, err := v.f.Kernel().SetBlockDeviceReadOnly(dev, true); err != nil {
				t.Fatal(err)
			}
			v.f.SetReadOnlyError(dev, syscall.EACCES)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("error %v, want %v", err, syscall.EACCES)
			}
			if g := v.grant("b", 0); g.State != want {
				t.Fatalf("grant %s after the failed Prepare, want %s", g.State, want)
			}
			v.f.SetReadOnlyError(dev, nil)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
				t.Fatal(err)
			}
			if v.f.IsReadOnly(dev) {
				t.Fatalf("%s of a writer is read-only", dev)
			}
			if g := v.grant("b", 0); g.State != state.GrantRealised {
				t.Fatalf("grant %s", g.State)
			}
			v.mustUnprepare(poolDriver, "b")
			v.clean("unprepared")
		})
	}
}

// TestPersistentReaderNeedsNamespace checks that a reader of a device that
// no writer formatted is refused, because the device has no fsdax
// namespace.
func TestPersistentReaderNeedsNamespace(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	err := v.prepare(poolDriver, "r1", fsGrant("r1", true, ""))
	if err == nil || !strings.Contains(err.Error(), "no fsdax namespace") {
		t.Fatalf("error %v", err)
	}
	v.check("refused")
	v.clean("refused")
}

// TestPersistentFsReadWrite checks ext4 read-write. The writer mounts it
// read-write with DAX and a reader joins the mount. The writer's release
// makes the mount read-only, and the reader's release unmounts it.
func TestPersistentFsReadWrite(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	g := v.grant("w", 0)
	direct := filepath.Join(v.dir, poolDriver, "mounts", "91-direct")
	m := v.records().Region(g.Got.Region).Mount(state.AccessDirect)
	if m == nil || m.Path != direct || g.Got.Mount != state.AccessDirect || m.FSType != "ext4" || g.Intent.MountPath != direct {
		t.Fatalf("grant %+v, mount %+v", g.Got, m)
	}
	if m.State != state.MountedRW {
		t.Fatalf("mount %+v", m)
	}
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	if m := v.records().Region(g.Got.Region).Mount(state.AccessDirect); len(m.Users) != 2 || m.State != state.MountedRW {
		t.Fatalf("mount %+v", m)
	}
	v.mustUnprepare(poolDriver, "w")
	if m := v.records().Region(g.Got.Region).Mount(state.AccessDirect); m.State != state.MountedRO {
		t.Fatalf("mount after the writer %+v", m)
	}
	if !v.f.IsReadOnly(g.Got.BlockDevice.Name) {
		t.Fatal("block device writable without a writer")
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
	if len(v.f.Violations()) > 0 {
		t.Fatalf("violations %v", v.f.Violations())
	}
}

// TestPersistentFsWriterMadeReadOnly checks a repeated Prepare of a writer of
// mode fs after something made its node mount read-only, for example another
// tool with mount -o remount,ro. The grant does not verify, so the Prepare
// remounts the filesystem read-write. If the kernel refuses that, the Prepare
// fails with the reason.
func TestPersistentFsWriterMadeReadOnly(t *testing.T) {
	for _, access := range []state.Access{state.AccessDirect, state.AccessCached} {
		t.Run(string(access), func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			req := fsGrant("w", false, access)
			v.mustPrepare(poolDriver, "w", req)
			m := *v.mount("w", 0)
			if err := v.f.Kernel().Remount(m.Path, false); err != nil {
				t.Fatal(err)
			}
			v.f.SetRemountError(m.Path, syscall.EROFS)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("error %v, want %v", err, syscall.EROFS)
			}
			v.f.SetRemountError(m.Path, nil)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
				t.Fatal(err)
			}
			mi, _ := v.f.Kernel().Mounted(m.Path)
			if mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(v.grant("w", 0).Got.BlockDevice.Name) || m.Loop != "" && v.f.IsReadOnly(m.Loop) {
				t.Fatalf("node mount of a writer %+v", mi)
			}
			v.check("prepared again")
			v.mustUnprepare(poolDriver, "w")
			v.clean("unprepared")
		})
	}
}

// TestPersistentFsReadOnly checks erofs read-only with access cached. The
// mount uses a read-only loop device over the block device, with
// dax=never.
func TestPersistentFsReadOnly(t *testing.T) {
	v := pmemEnv(t, "erofs")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
	g, m := v.grant("r", 0), v.mount("r", 0)
	if g.Got.Mount != state.AccessCached || m.Loop == "" || m.FSType != "erofs" {
		t.Fatalf("grant %+v, mount %+v", g.Got, m)
	}
	err := v.prepare(poolDriver, "w", fsGrant("w", false, state.AccessCached))
	want := "erofs is a read-only filesystem: set readOnly: true"
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("error %v", err)
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestPersistentDefaults checks the defaults of a reader. Without an access
// it gets direct on a type with DAX and cached on the other types. A
// read-only type is mounted with mount(2) and the other types with the new
// mount API. The fsTypes option lets in the types that it lists. A block
// reader makes the block device read-only.
func TestPersistentDefaults(t *testing.T) {
	for _, tc := range []struct {
		typ     string
		access  state.Access
		syscall string
	}{
		{"erofs", state.AccessDirect, "mount "},
		{"squashfs", state.AccessCached, "mount "},
		{"ext4", state.AccessDirect, "fsmount "},
		{"xfs", state.AccessDirect, "fsmount "},
		{"btrfs", state.AccessCached, "fsmount "},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			v := pmemEnv(t, tc.typ)
			v.configure(func(o *Options) { o.FSTypes = []string{tc.typ} })
			n := mountCalls(v)
			v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
			if g := v.grant("r", 0); g.Got.Mount != tc.access {
				t.Fatalf("access %q, want %q", g.Got.Mount, tc.access)
			}
			var mounts []string
			for _, c := range mountCallsSince(v, n) {
				if strings.HasPrefix(c, "mount ") || strings.HasPrefix(c, "fsmount ") {
					mounts = append(mounts, c)
				}
			}
			if len(mounts) != 1 || !strings.HasPrefix(mounts[0], tc.syscall) {
				t.Fatalf("mounts %q, want one %q", mounts, tc.syscall)
			}
			v.mustUnprepare(poolDriver, "r")
			v.clean("unprepared")
		})
	}
	t.Run("block reader", func(t *testing.T) {
		v := pmemEnv(t, "")
		v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeBlock, true, ""))
		if g := v.grant("r", 0); g.Got.BlockDevice == nil || !v.f.IsReadOnly(g.Got.BlockDevice.Name) {
			t.Fatalf("block reader on a writable device: %+v", g.Got)
		}
		v.mustUnprepare(localDriver, "r")
		v.clean("unprepared")
	})
}

// TestPersistentRefusesSecondAccess checks that the driver refuses a
// read-write claim with access cached for a device that a reader mounts
// with access direct only. The refusal has the text that the e2e tests
// expect. It mounts and changes nothing.
func TestPersistentRefusesSecondAccess(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessDirect))
	n := mountCalls(v)
	err := v.prepare(poolDriver, "w", fsGrant("w", false, state.AccessCached))
	want := "memdev " + api.FormatSerial(serialP) + ": it is mounted with access direct only on this node: " +
		"a read-write claim with access cached would mount it a second time"
	if err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	// The refusal mounts and changes nothing. The reader's read-only node
	// mount stays the only one, on the read-only block device.
	wantMountCalls(t, v, n)
	direct := v.mount("r", 0).Path
	if mounts := v.f.MountTable(); len(mounts) != 1 || mounts[0].Target != direct || !mounts[0].SuperReadOnly() {
		t.Fatalf("mounts %+v", mounts)
	}
	if !v.f.IsReadOnly(filepath.Join(v.f.DevRoot(), "pmem0")) {
		t.Fatal("block device writable after the refusal")
	}
	v.mustUnprepare(poolDriver, "r")
}

// TestPersistentRules checks the rules of a persistent device. It checks
// the refusals and their texts before anything is mounted, and the cases
// that the rules let through.
func TestPersistentRules(t *testing.T) {
	fs := func(uid string, readOnly bool, access state.Access, fsType string) GrantRequest {
		req := localPmemReq(uid, 0, state.ModeFS, readOnly, access)
		req.Asked.FSType = fsType
		return req
	}
	// shared makes req a request for a device that other hosts may use.
	shared := func(req GrantRequest, coherent bool) GrantRequest {
		req.SingleHost, req.Facts.Coherent = false, coherent
		return req
	}
	reader := func(uid string, access state.Access) func(v *env, dev string) {
		return func(v *env, dev string) { v.mustPrepare(localDriver, uid, fs(uid, true, access, "")) }
	}
	known := []string{"erofs", "squashfs", "ext4", "xfs", "btrfs", "gfs2"}
	for _, tc := range []struct {
		name  string
		image string
		// fsTypes are the types that the node allows. nil means all known
		// types.
		fsTypes []string
		setup   func(v *env, dev string)
		req     GrantRequest
		// err is the refusal. $DEV stands for the block device. "" means no
		// refusal.
		err string
	}{
		{name: "type not allowed", image: "ext4", fsTypes: []string{"erofs", "squashfs"}, req: fs("x", true, "", ""),
			err: "memdev 0x91: filesystem type ext4 is not allowed on this node (fsTypes: erofs, squashfs)"},
		{name: "no type allowed", image: "erofs", fsTypes: []string{}, req: fs("x", true, "", ""),
			err: "memdev 0x91: filesystem type erofs is not allowed on this node (fsTypes: none)"},
		{name: "type without a block device", fsTypes: append(slices.Clone(known), "tmpfs"), req: fs("x", true, "", "tmpfs"),
			err: "memdev 0x91: filesystem type tmpfs does not mount a block device"},
		{name: "read-only type written", image: "erofs", req: fs("x", false, "", ""),
			err: "memdev 0x91: erofs is a read-only filesystem: set readOnly: true"},
		{name: "direct without DAX", image: "btrfs", req: fs("x", true, state.AccessDirect, ""),
			err: "memdev 0x91: btrfs has no DAX: use access cached"},
		{name: "single-host type written by hosts", image: "gfs2-nolock", req: shared(fs("x", false, "", "gfs2"), true),
			err: "memdev 0x91: read-write on several hosts needs a cluster filesystem on coherent memory: gfs2 with lock_nolock is a single-host filesystem"},
		{name: "cluster type on memory that is not coherent", image: "gfs2", req: shared(fs("x", false, "", "gfs2"), false),
			err: "memdev 0x91: read-write on several hosts needs a cluster filesystem on coherent memory: the device is not coherent between hosts"},
		{name: "cluster type written by hosts", image: "gfs2", req: shared(fs("x", false, "", "gfs2"), true)},
		{name: "cached next to a direct writer", image: "ext4", req: fs("x", true, state.AccessCached, ""),
			setup: func(v *env, dev string) { v.mustPrepare(localDriver, "w", fs("w", false, state.AccessDirect, "")) },
			err:   "memdev 0x91: it is mounted read-write with access direct on this node: access cached would mount it a second time"},
		{name: "writer next to both accesses", image: "ext4", req: fs("x", false, state.AccessDirect, ""),
			setup: func(v *env, dev string) {
				reader("r1", state.AccessDirect)(v, dev)
				reader("r2", state.AccessCached)(v, dev)
			},
			err: "memdev 0x91: it is mounted with access direct and cached on this node: a read-write claim needs one access only"},
		{name: "direct writer next to a cached reader", image: "ext4", req: fs("x", false, state.AccessDirect, ""), setup: reader("r", state.AccessCached),
			err: "memdev 0x91: it is mounted with access cached only on this node: a read-write claim with access direct would mount it a second time"},
		{name: "block writer next to a reader", image: "ext4", req: localPmemReq("x", 0, state.ModeBlock, false, ""), setup: reader("r", ""),
			err: "memdev 0x91: mode block read-write needs the device alone on this node"},
		{name: "btrfs writer next to a reader", image: "btrfs", req: fs("x", false, "", ""), setup: reader("r", ""),
			err: "memdev 0x91: btrfs is mounted read-only on this node and cannot be remounted read-write: a read-write claim waits until the read-only claims of the node are gone"},
		{name: "reader of a dirty ext4", image: "ext4-dirty", req: fs("x", true, "", ""),
			err: "memdev 0x91: ext4 on $DEV needs recovery (it was not unmounted cleanly): a read-only mount cannot recover it, a read-write claim on one node does"},
		{name: "reader of an xfs that the mount finds dirty", image: "xfs", req: fs("x", true, "", ""),
			setup: func(v *env, dev string) {
				// The block device is there while a block reader holds the
				// device.
				v.mustPrepare(localDriver, "b", localPmemReq("b", 0, state.ModeBlock, true, ""))
				v.f.SetDirty(dev, true)
			},
			err: "memdev 0x91: xfs on $DEV needs recovery (it was not unmounted cleanly): a read-only mount cannot recover it, a read-write claim on one node does"},
		{name: "writer of a dirty ext4", image: "ext4-dirty", req: fs("x", false, "", "")},
		{name: "mount refused", image: "ext4", req: fs("x", true, "", ""),
			setup: func(v *env, dev string) {
				v.f.SetMountError(dev, syscall.EINVAL, "e ext4: unsupported blocksize for DAX")
			},
			err: "memdev 0x91: $DEV has no ext4 filesystem: invalid argument: e ext4: unsupported blocksize for DAX"},
		{name: "mount of the loop device refused", image: "ext4", req: fs("x", true, state.AccessCached, ""),
			setup: func(v *env, dev string) { v.f.SetMountError(filepath.Join(v.f.DevRoot(), "loop0"), syscall.EINVAL, "") },
			err:   "memdev 0x91: $DEV has no ext4 filesystem: invalid argument"},
		{name: "superblock without DAX", image: "ext4", req: fs("x", true, "", ""),
			setup: func(v *env, dev string) { v.f.SetSuperOpts(dev, "ro", "dax=never") },
			err:   "memdev 0x91: ext4 on $DEV was mounted without DAX"},
		{name: "no known filesystem", req: fs("x", true, "", ""),
			err: "memdev 0x91: $DEV has no filesystem of a type that the driver knows (erofs, squashfs, ext4, xfs, btrfs or gfs2): set device.fsType"},
		{name: "type other than the node mount's", image: "ext4", req: fs("x", true, "", "xfs"), setup: reader("r", ""),
			err: "memdev 0x91: $DEV has a filesystem of type ext4, not xfs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := pmemEnv(t, tc.image)
			fsTypes := tc.fsTypes
			if fsTypes == nil {
				fsTypes = known
			}
			v.configure(func(o *Options) { o.FSTypes = fsTypes })
			dev := filepath.Join(v.f.DevRoot(), "pmem0")
			if tc.setup != nil {
				tc.setup(v, dev)
			}
			mounts, loops := len(v.f.MountTable()), len(v.f.Kernel().LoopDevices())
			err := v.prepare(localDriver, "x", tc.req)
			switch {
			case tc.err == "" && err != nil:
				t.Fatal(err)
			case tc.err != "" && (err == nil || err.Error() != strings.ReplaceAll(tc.err, "$DEV", dev)):
				t.Fatalf("error %v, want %q", err, tc.err)
			case tc.err != "" && (len(v.f.MountTable()) != mounts || len(v.f.Kernel().LoopDevices()) != loops):
				t.Fatalf("mounts %+v, loop devices %v after a refusal", v.f.MountTable(), v.f.Kernel().LoopDevices())
			}
			finish(t, v, "finished")
			entries, _ := os.ReadDir(filepath.Join(v.dir, localDriver, "mounts"))
			if len(v.f.MountTable()) != 0 || len(v.f.Kernel().LoopDevices()) != 0 || len(entries) != 0 {
				t.Fatalf("left: mounts %+v loops %v dirs %v", v.f.MountTable(), v.f.Kernel().LoopDevices(), entries)
			}
		})
	}
}

// TestPersistentWithoutPmem checks that the driver refuses a persistent
// grant of a memdev without persistent memory.
func TestPersistentWithoutPmem(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	err := v.prepare(poolDriver, "x", fsReq(poolReq("x", 0, serialA, state.ModeFS, state.KindPoolPersistent), true, ""))
	if want := "memdev 0xa1: mem0 has no persistent memory"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	finish(t, v, "unprepared")
}

// TestPersistentRemountReadWriteFails checks that a remount read-write that
// the filesystem refuses makes both block devices of a cached xfs read-only
// again. It also checks that a read-only xfs is mounted with nouuid.
func TestPersistentRemountReadWriteFails(t *testing.T) {
	v := pmemEnv(t, "xfs")
	v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, state.AccessCached))
	m := v.mount("r", 0)
	if c := v.f.MountCalls("fsmount"); m.Loop == "" || !slices.Equal(c, []string{"fsmount " + m.Loop + " " + m.Path + " xfs ro dax=never,nouuid"}) {
		t.Fatalf("mounts %q, loop device %q", c, m.Loop)
	}
	v.f.SetRemountError(m.Path, syscall.EINVAL)
	err := v.prepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, state.AccessCached))
	if want := "memdev 0x91: remounting " + m.Path + " read-write: invalid argument"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	if !v.f.IsReadOnly(filepath.Join(v.f.DevRoot(), "pmem0")) || !v.f.IsReadOnly(m.Loop) {
		t.Fatal("block devices writable after a failed remount read-write")
	}
	if mi, _ := v.f.Kernel().Mounted(m.Path); mi == nil || !mi.SuperReadOnly() {
		t.Fatalf("node mount %+v", mi)
	}
	v.mustUnprepare(localDriver, "r")
	v.clean("unprepared")
	if len(v.f.Violations()) > 0 {
		t.Fatalf("violations %v", v.f.Violations())
	}
}

// TestPersistentUnexplainedSuperblocks checks the refusals for a superblock
// of the device that no grant of the node explains. Such a superblock is a
// mount of the block device or of a loop device over it in another mount
// namespace. It makes the driver refuse a writer, a fresh mount of a
// writable type and a block writer. If the superblock is read-write, the
// driver also refuses a reader that would make the block device read-only.
// The driver refuses before it mounts anything. It prepares the same claim
// once that mount is gone. A copy of a node mount in a container, or a bind
// of it elsewhere, is explained. Superblocks that the driver cannot read
// make it refuse any use.
func TestPersistentUnexplainedSuperblocks(t *testing.T) {
	fsClaim := func(uid string, readOnly bool) GrantRequest {
		return localPmemReq(uid, 0, state.ModeFS, readOnly, "")
	}
	blockClaim := func(uid string, readOnly bool) GrantRequest {
		return localPmemReq(uid, 0, state.ModeBlock, readOnly, "")
	}
	unexplained := func(src, ro, target string) string {
		return "memdev 0x91: $DEV has a superblock that no claim of this node explains (" + src + " mounted " + ro + " in pid 4242 at " +
			target + "): it is not used until that mount is gone"
	}
	notReadOnly := "memdev 0x91: not making $DEV read-only: $DEV is mounted read-write in pid 4242 at /mnt/x"
	for _, c := range []struct {
		name  string
		image string
		// held is a claim that the test prepares before the mount
		// elsewhere, if any.
		held GrantRequest
		// target is the mount elsewhere. It mounts a loop device over the
		// block device if loop is true. No target means no such mount.
		target   string
		loop, ro bool
		// hidden makes the superblocks unreadable.
		hidden bool
		req    GrantRequest
		// err is the refusal. $DEV stands for the block device, $SRC for
		// the source of the mount elsewhere, and $PROC for the procfs. ""
		// means no refusal.
		err string
	}{
		{name: "writer", image: "ext4", target: "/mnt/x", req: fsClaim("x", false), err: unexplained("$DEV", "rw", "/mnt/x")},
		{name: "reader of a writable type", image: "ext4", target: "/mnt/x", req: fsClaim("x", true), err: unexplained("$DEV", "rw", "/mnt/x")},
		{name: "block writer", image: "ext4", target: "/mnt/x", req: blockClaim("x", false), err: unexplained("$DEV", "rw", "/mnt/x")},
		{name: "block writer, read-only mount", image: "ext4", target: "/mnt/x", ro: true, req: blockClaim("x", false),
			err: unexplained("$DEV", "ro", "/mnt/x")},
		{name: "block reader", image: "ext4", target: "/mnt/x", req: blockClaim("x", true), err: notReadOnly},
		{name: "block reader, read-only mount", image: "ext4", target: "/mnt/x", ro: true, req: blockClaim("x", true)},
		// A btrfs superblock has a device number of its own.
		{name: "block writer, btrfs", image: "btrfs", target: "/mnt/x", req: blockClaim("x", false), err: unexplained("$DEV", "rw", "/mnt/x")},
		{name: "block reader, btrfs", image: "btrfs", target: "/mnt/x", req: blockClaim("x", true), err: notReadOnly},
		{name: "remount read-write, loop device", image: "ext4", held: fsClaim("r", true), target: "/mnt/old", loop: true, ro: true,
			req: fsClaim("x", false), err: unexplained("$SRC", "ro", "/mnt/old")},
		{name: "remount read-write, bind of the node mount", image: "ext4", held: fsClaim("r", true), target: "/run/cxl/fs/ro", ro: true,
			req: fsClaim("x", false)},
		{name: "writer, copy of the node mount in a container", image: "ext4", held: fsClaim("w", false), target: "/data",
			req: fsClaim("x", false)},
		{name: "writer, superblocks unreadable", image: "ext4", hidden: true, req: fsClaim("x", false),
			err: "open $PROC/self/mountinfo: no such file or directory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialB})
			v.formatPmem("mem0", c.image)
			v.configure(func(o *Options) { o.FSTypes = []string{"ext4", "btrfs"} })
			dev := filepath.Join(v.f.DevRoot(), "pmem0")
			// The region stays idle under a region above it. Its block
			// device stays writable, as a block writer leaves it.
			v.mustPrepare(localDriver, "b", blockClaim("b", false))
			above := rawRegion(t, v, "mem1")
			v.mustUnprepare(localDriver, "b")
			if c.held.Ref.Claim != "" {
				v.mustPrepare(localDriver, c.held.Ref.Claim, c.held)
			}
			src := dev
			var loop kernel.Loop
			if c.loop {
				var err error
				if loop, err = v.f.Kernel().ConfigureLoop(dev, false); err != nil {
					t.Fatal(err)
				}
				src = loop.Path()
			}
			if c.target != "" {
				v.f.AddForeign(4242, src, c.target, c.image, c.ro)
			}
			v.f.HideProc(c.hidden)
			n := mountCalls(v)
			err := v.prepare(localDriver, "x", c.req)
			v.f.HideProc(false)
			want := strings.NewReplacer("$DEV", dev, "$SRC", src, "$PROC", v.f.ProcRoot()).Replace(c.err)
			switch {
			case c.err == "" && err != nil:
				t.Fatal(err)
			case c.err != "" && (err == nil || err.Error() != want):
				t.Fatalf("error %v, want %q", err, want)
			case c.err != "":
				if calls := mountCallsSince(v, n); len(calls) > 0 {
					t.Fatalf("calls %q of a refused Prepare", calls)
				}
				v.f.RemoveForeign(4242)
				if loop != nil {
					if err := loop.Clear(); err != nil {
						t.Fatal(err)
					}
				}
				v.mustPrepare(localDriver, "x", c.req)
			}
			v.f.RemoveForeign(4242)
			for _, p := range v.records().Preparations {
				v.mustUnprepare(localDriver, p.UID)
			}
			dropRaw(t, v, above)
			v.restart()
			v.check("finished")
			v.clean("finished")
			if viol := v.f.Violations(); len(viol) > 0 {
				t.Fatalf("violations %v", viol)
			}
		})
	}
}

// fsUse returns the request for a grant of mode fs of the claim uid on the
// persistent memdev serialP of the source.
func fsUse(source state.Source, uid string, readOnly bool, access state.Access) GrantRequest {
	if source == state.SourceLocal {
		return localPmemReq(uid, 0, state.ModeFS, readOnly, access)
	}
	return fsGrant(uid, readOnly, access)
}

// mountCalls returns the number of mount table system calls on the node so
// far.
func mountCalls(v *env) int {
	return len(v.f.MountCalls(""))
}

// mountCallsSince returns the mount table system calls on the node after
// the first n.
func mountCallsSince(v *env, n int) []string {
	return slices.Clone(v.f.MountCalls("")[n:])
}

// wantMountCalls fails the test unless the mount table system calls on the
// node after the first n are want.
func wantMountCalls(t *testing.T, v *env, n int, want ...string) {
	t.Helper()
	if got := mountCallsSince(v, n); !slices.Equal(got, want) {
		t.Fatalf("calls\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestPersistentCachedOrder checks the order of the steps for a cached
// ext4, which is on a writable loop device. A reader makes the block device
// read-only, attaches the loop device read-write, and makes it read-only
// before the mount. A writer makes the block device writable, then the loop
// device, and then the superblock. The release of the writer writes the
// data out, makes the superblock read-only, and then makes the loop device
// and the block device read-only. A read-only type is on a read-only loop
// device.
func TestPersistentCachedOrder(t *testing.T) {
	for _, source := range sources {
		t.Run(string(source), func(t *testing.T) {
			driver := driverOf(source)
			v := pmemEnv(t, "ext4")
			cached := filepath.Join(v.dir, driver, "mounts", "91-cached")
			pmem, loop := filepath.Join(v.f.DevRoot(), "pmem0"), filepath.Join(v.f.DevRoot(), "loop0")
			n := mountCalls(v)
			v.mustPrepare(driver, "r", fsUse(source, "r", true, state.AccessCached))
			if m := v.mount("r", 0); m.Loop != loop || m.Path != cached {
				t.Fatalf("mount %+v", m)
			}
			wantMountCalls(t, v, n, "blkroset "+pmem+" 1", "loop "+loop+" "+pmem+" rw", "blkroset "+loop+" 1",
				"fsmount "+loop+" "+cached+" ext4 ro dax=never", "loop-close "+loop)
			n = mountCalls(v)
			v.mustPrepare(driver, "w", fsUse(source, "w", false, state.AccessCached))
			wantMountCalls(t, v, n, "blkroset "+pmem+" 0", "blkroset "+loop+" 0", "remount "+cached+" rw")
			n = mountCalls(v)
			v.mustUnprepare(driver, "w")
			wantMountCalls(t, v, n, "syncfs "+cached, "remount "+cached+" ro", "blkroset "+loop+" 1", "blkroset "+pmem+" 1")
			v.mustUnprepare(driver, "r")
			if mounts, loops := v.f.MountTable(), v.f.Kernel().LoopDevices(); len(mounts) != 0 || len(loops) != 0 {
				t.Fatalf("left: mounts %+v loops %+v", mounts, loops)
			}
			v.clean("unprepared")
			if len(v.f.Violations()) > 0 {
				t.Fatalf("violations %v", v.f.Violations())
			}
		})
	}
	t.Run("read-only type", func(t *testing.T) {
		v := pmemEnv(t, "erofs")
		pmem, loop := filepath.Join(v.f.DevRoot(), "pmem0"), filepath.Join(v.f.DevRoot(), "loop0")
		n := mountCalls(v)
		v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
		if got := v.f.MountCalls("loop "); !slices.Equal(got, []string{"loop " + loop + " " + pmem}) {
			t.Fatalf("loop devices %q of the calls %q", got, mountCallsSince(v, n))
		}
		v.mustUnprepare(poolDriver, "r")
		v.clean("unprepared")
	})
}

// TestPersistentLogLines checks that the driver logs the node mounts and
// the read-only flags of the block devices, each once and in order.
func TestPersistentLogLines(t *testing.T) {
	prefix := "engine: pool memdev " + api.FormatSerial(serialP) + ": "
	wantLines := func(t *testing.T, logs string, want ...string) {
		t.Helper()
		if got := linesWithPrefix(logs, prefix); !slices.Equal(got, want) {
			t.Fatalf("log lines\n  %s\nexpected\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	t.Run("writer alone", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		logs := klogtest.Capture(t, 3)
		direct := filepath.Join(v.dir, poolDriver, "mounts", "91-direct")
		v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
		v.mustUnprepare(poolDriver, "w")
		pmem := v.f.DevRoot() + "/pmem0"
		wantLines(t, logs(),
			prefix+"mounted "+pmem+" at "+direct+" (ext4, rw, dax=always)",
			prefix+"unmounted "+direct)
	})
	t.Run("cached reader and writer", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		logs := klogtest.Capture(t, 3)
		cached := filepath.Join(v.dir, poolDriver, "mounts", "91-cached")
		pmem, loop := v.f.DevRoot()+"/pmem0", v.f.DevRoot()+"/loop0"
		v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
		v.mustPrepare(poolDriver, "w", fsGrant("w", false, state.AccessCached))
		v.mustUnprepare(poolDriver, "w")
		v.mustUnprepare(poolDriver, "r")
		wantLines(t, logs(),
			prefix+pmem+" read-only",
			prefix+loop+" read-only",
			prefix+"mounted "+loop+" at "+cached+" (ext4, ro, dax=never)",
			prefix+pmem+" read-write",
			prefix+loop+" read-write",
			prefix+"remounted "+cached+" read-write",
			prefix+"remounted "+cached+" read-only",
			prefix+loop+" read-only",
			prefix+pmem+" read-only",
			prefix+"unmounted "+cached)
	})
}

// TestPersistentReleasingGrants checks that a grant of a local persistent
// memdev whose release failed holds the device until the release is done.
// Two cases hold it: the node mount of a reader whose unmount is busy, and
// the read-write superblock of a writer whose remount read-only is busy.
// The rules of one node refuse the Prepares of other claims next to such a
// grant, and these refusals mount and change nothing. A reader of the node
// mount reuses it as it is.
func TestPersistentReleasingGrants(t *testing.T) {
	refused := func(t *testing.T, v *env, req GrantRequest, want string) {
		t.Helper()
		n := mountCalls(v)
		if err := v.prepare(localDriver, req.Ref.Claim, req); err == nil || err.Error() != want {
			t.Errorf("claim %s: error %v, want %q", req.Ref.Claim, err, want)
		}
		if calls := mountCallsSince(v, n); len(calls) > 0 {
			t.Errorf("claim %s: calls %q of a refused Prepare", req.Ref.Claim, calls)
		}
	}
	t.Run("node mount of a reader", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, state.AccessCached))
		cached := v.mount("r", 0).Path
		v.f.SetBusy(cached, true)
		if err := v.unprepare(localDriver, "r"); err == nil || !strings.Contains(err.Error(), "unmounting "+cached+": device or resource busy") {
			t.Fatalf("error %v", err)
		}
		refused(t, v, localPmemReq("w", 0, state.ModeFS, false, state.AccessDirect),
			"memdev 0x91: it is mounted with access cached only on this node: a read-write claim with access direct would mount it a second time")
		v.f.SetBusy(cached, false)
		finish(t, v, "finished")
		if viol := v.f.Violations(); len(viol) > 0 {
			t.Fatalf("violations %v", viol)
		}
	})
	t.Run("superblock of a writer", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
		v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
		direct := v.mount("w", 0).Path
		v.f.SetWriting(direct, true)
		if err := v.unprepare(localDriver, "w"); err == nil || !strings.Contains(err.Error(), "remounting "+direct+" read-only: device or resource busy") {
			t.Fatalf("error %v", err)
		}
		other := "memdev " + api.FormatSerial(serialP) + ": it is mounted read-write with access direct on this node: " +
			"access cached would mount it a second time"
		refused(t, v, localPmemReq("c", 0, state.ModeFS, true, state.AccessCached), other)
		refused(t, v, localPmemReq("w2", 0, state.ModeFS, false, state.AccessCached), other)
		// A reader of the node mount reuses it as it is, read-write.
		n := mountCalls(v)
		v.mustPrepare(localDriver, "r2", localPmemReq("r2", 0, state.ModeFS, true, state.AccessDirect))
		if calls := mountCallsSince(v, n); len(calls) > 0 {
			t.Errorf("calls %q of the reader", calls)
		}
		if mi, _ := v.f.Kernel().Mounted(direct); mi == nil || mi.SuperReadOnly() {
			t.Errorf("node mount %+v", mi)
		}
		v.f.SetWriting(direct, false)
		finish(t, v, "finished")
		if viol := v.f.Violations(); len(viol) > 0 {
			t.Fatalf("violations %v", viol)
		}
	})
}

// TestPersistentRemountReadOnlyFails checks the Unprepare of a writer whose
// remount read-only fails. The Unprepare does not finish. Its claim stays
// UNPREPARING and its grant RELEASING through a start. The start leaves the
// read-write node mount as it is for the kubelet's retry. The retry makes
// the node mount and the block device read-only for the reader. The remount
// read-only fails closed when the driver cannot read the superblocks.
func TestPersistentRemountReadOnlyFails(t *testing.T) {
	v := pmemEnv(t, "ext4")
	dev := filepath.Join(v.f.DevRoot(), "pmem0")
	v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
	v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
	direct := v.mount("w", 0).Path
	writable := func(what string) {
		t.Helper()
		if mi, _ := v.f.Kernel().Mounted(direct); mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(dev) {
			t.Fatalf("%s: node mount %+v, block device read-only %v", what, mi, v.f.IsReadOnly(dev))
		}
		wantPreparation(t, v, localDriver, "w", state.PreparationUnpreparing)
		if g := v.grant("w", 0); g.State != state.GrantReleasing {
			t.Fatalf("%s: grant %+v", what, g)
		}
	}
	v.f.SetWriting(direct, true)
	if err := v.unprepare(localDriver, "w"); err == nil || err.Error() != "releasing w/0 (memdev 0x91): memdev 0x91: remounting "+direct+" read-only: device or resource busy" {
		t.Fatalf("error %v", err)
	}
	writable("failed remount read-only")
	n := mountCalls(v)
	v.restart()
	writable("restarted")
	wantMountCalls(t, v, n)
	v.f.SetWriting(direct, false)
	v.mustUnprepare(localDriver, "w")
	if mi, _ := v.f.Kernel().Mounted(direct); mi == nil || !mi.SuperReadOnly() || !v.f.IsReadOnly(dev) {
		t.Fatalf("remounted read-only: node mount %+v, block device read-only %v", mi, v.f.IsReadOnly(dev))
	}
	v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
	v.f.HideProc(true)
	err := v.unprepare(localDriver, "w")
	v.f.HideProc(false)
	if want := "releasing w/0 (memdev 0x91): memdev 0x91: not making " + dev + " read-only: its superblocks: open " + v.f.ProcRoot() + ": no such file or directory"; err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
	v.check("superblocks unreadable")
	finish(t, v, "finished")
	if viol := v.f.Violations(); len(viol) > 0 {
		t.Fatalf("violations %v", viol)
	}
}

// TestPersistentStaleGrantHoldsNothing checks that a claim of mode fs of
// another boot (PREPARED_STALE) has nothing mounted. The one-node rules do
// not count it. The driver prepares a new reader next to a stale writer and
// a new writer next to a stale reader.
func TestPersistentStaleGrantHoldsNothing(t *testing.T) {
	for _, c := range []struct {
		name         string
		stale, newer bool
		want         state.MountState
	}{
		{"stale writer, new reader", false, true, state.MountedRO},
		{"stale reader, new writer", true, false, state.MountedRW},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
			v.formatPmem("mem0", "ext4")
			v.mustPrepare(localDriver, "old", localPmemReq("old", 0, state.ModeFS, c.stale, ""))
			v.f.Reboot()
			v.restart()
			wantPreparation(t, v, localDriver, "old", state.PreparationStale)
			v.mustPrepare(localDriver, "new", localPmemReq("new", 0, state.ModeFS, c.newer, ""))
			if m := v.mount("new", 0); m.State != c.want {
				t.Fatalf("node mount %+v, want %s", m, c.want)
			}
			v.mustUnprepare(localDriver, "old")
			v.mustUnprepare(localDriver, "new")
			v.clean("unprepared")
		})
	}
}

// TestPersistentUnmountedGrantHoldsNothing checks that a writer whose
// Unprepare failed after its node mount was unmounted has nothing mounted.
// The one-node rules do not count it, so the driver prepares a reader next
// to it. The retry of the Unprepare leaves the reader's mount.
func TestPersistentUnmountedGrantHoldsNothing(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
	v.f.FailCommand("cxl disable-region", errors.New("cxl region: cmd_disable_region: failed"))
	if err := v.unprepare(localDriver, "w"); err == nil {
		t.Fatal("the release succeeded")
	}
	v.check("release failed")
	v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
	if m := v.mount("r", 0); m.State != state.MountedRO {
		t.Fatalf("node mount %+v", m)
	}
	v.mustUnprepare(localDriver, "w")
	if m := v.mount("r", 0); m.State != state.MountedRO {
		t.Fatalf("node mount after the retry %+v", m)
	}
	v.mustUnprepare(localDriver, "r")
	v.clean("unprepared")
}

// TestPersistentReleaseIgnoresGoneBlockDevice checks a claim of mode fs
// whose Unprepare a process stop cut after the driver destroyed its region.
// The claim keeps the block device of that region in its record. A writer
// of a new region next to a reader goes away, and the block device is
// read-only again. The block device may have the same name now, so the
// driver reads what it is from the records of the current uses, not from
// that claim's record.
func TestPersistentReleaseIgnoresGoneBlockDevice(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.mustPrepare(localDriver, "a", localPmemReq("a", 0, state.ModeFS, true, ""))
	v.f.CutAfter("cxl destroy-region")
	if !v.cut(func() { _ = v.unprepare(localDriver, "a") }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
	v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
	v.mustUnprepare(localDriver, "w")
	if g := v.grant("r", 0); !v.f.IsReadOnly(g.Got.BlockDevice.Name) {
		t.Fatalf("%s is read-write without a writer", g.Got.BlockDevice.Name)
	}
	v.mustUnprepare(localDriver, "r")
	v.mustUnprepare(localDriver, "a")
	v.clean("unprepared")
}

// TestPersistentReleaseWithoutRegion checks that the release of a
// persistent grant whose region a cut release destroyed does not wait for a
// holder of its block device. A memdev without a region gives no
// warning.
func TestPersistentReleaseWithoutRegion(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	v.f.CutAfter("cxl destroy-region")
	if !v.cut(func() { _ = v.unprepare(poolDriver, "w") }) {
		t.Fatal("not cut")
	}
	logs := klogtest.Capture(t, 3)
	v.restart()
	v.mustUnprepare(poolDriver, "w")
	if !strings.Contains(logs(), "has no region of the driver now: its release waits for no holder") {
		t.Fatalf("no release without a region in the log:\n%s", logs())
	}
	for _, l := range strings.Split(logs(), "\n") {
		if strings.HasPrefix(l, "W") && strings.Contains(l, "has no region") {
			t.Errorf("warning %q", l)
		}
	}
	v.clean("unprepared")
}

// TestPersistentReleaseCutProbing checks that the release of a grant of a
// cut Prepare without a block device record fails while the namespaces of
// its region do not settle. Then the driver does not know the block device,
// so it cannot wait for a holder of it. The region stays until the
// Unprepare finds the block device and no holder.
func TestPersistentReleaseCutProbing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.configure(func(o *Options) { o.Timeouts.Restore = 100 * time.Millisecond })
		v.f.CutAfter("cxl create-region")
		if !v.cut(func() { _ = v.prepare(poolDriver, "r", fsGrant("r", true, "")) }) {
			t.Fatal("not cut")
		}
		pmem := filepath.Join(v.f.DevRoot(), "pmem0")
		v.f.SetHolder(pmem, "dm-0")
		v.f.Write("bus/nd/devices/region0/init_namespaces", "2/2")
		logs := klogtest.Capture(t, 3)
		v.restart()
		wantLog(t, logs(), "region0: namespaces still probing (1 of 2 namespaces registered)")
		if rs := v.f.Kernel().Regions("mem0"); !slices.Equal(rs, []string{"region0"}) {
			t.Fatalf("regions %v", rs)
		}
		v.f.Write("bus/nd/devices/region0/init_namespaces", "1/1")
		v.f.SetHolder(pmem, "")
		v.mustUnprepare(poolDriver, "r")
		v.clean("unprepared")
	})
}

// TestPersistentRefusedHeldForeign checks the Prepare of a persistent memdev
// that has a pmem region of another tool, whose block device is held. The
// driver refuses the memdev, and the rollback does not wait for the holder,
// because it releases no region. So nothing of the claim is left. The release
// of the driver's own region still waits for the holder of its block device.
func TestPersistentRefusedHeldForeign(t *testing.T) {
	for _, req := range []GrantRequest{
		localPmemReq("c", 0, state.ModeBlock, false, ""),
		localPmemReq("c", 0, state.ModeFS, true, ""),
		poolReq("c", 0, serialP, state.ModeBlock, state.KindPoolPersistent),
		fsGrant("c", true, ""),
	} {
		t.Run(string(req.Asked.Source)+" "+string(req.Asked.Mode), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				v := pmemEnv(t, "ext4")
				v.configure(func(o *Options) { o.Timeouts.Holder = 100 * time.Millisecond })
				driver, pmem := driverOf(req.Asked.Source), filepath.Join(v.f.DevRoot(), "pmem0")
				k := v.f.Kernel()
				d, err := k.RootDecoder("mem0", kernel.RegionPmem)
				if err != nil {
					t.Fatal(err)
				}
				region, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionPmem})
				if err != nil {
					t.Fatal(err)
				}
				v.f.SetHolder(pmem, "dm-0")
				if holder, err := k.Holder(pmem); holder == "" || err != nil {
					t.Fatalf("%s is not held: %q, %v", pmem, holder, err)
				}
				if err := v.prepare(driver, "c", req); !errors.Is(err, errForeignRegion) {
					t.Fatalf("Prepare: %v", err)
				}
				v.check("refused")
				wantPreparation(t, v, driver, "c", "")
				if r := v.records(); len(r.Grants)+len(r.Memdevs) > 0 {
					t.Fatalf("records left: grants %+v memdevs %+v", r.Grants, r.Memdevs)
				}
				if rs := k.Regions("mem0"); !slices.Equal(rs, []string{region}) {
					t.Fatalf("regions %v, want %s of the other tool", rs, region)
				}
				// The other tool removes its region, and the driver makes its own.
				v.f.SetHolder(pmem, "")
				dropRaw(t, v, region)
				v.mustPrepare(driver, "c", req)
				v.f.SetHolder(v.grant("c", 0).Got.BlockDevice.Name, "dm-0")
				if err := v.unprepare(driver, "c"); err == nil || !strings.Contains(err.Error(), "is still in use") {
					t.Fatalf("Unprepare of a held block device: %v", err)
				}
				v.f.SetHolder(v.grant("c", 0).Got.BlockDevice.Name, "")
				v.mustUnprepare(driver, "c")
				v.clean("unprepared")
			})
		})
	}
}

// TestFsSignatureType checks the filesystem type of a block device from its
// signatures and the declared type, and the texts of the refusals.
func TestFsSignatureType(t *testing.T) {
	const dev = "/dev/pmem0"
	for _, tc := range []struct {
		types    []string
		declared string
		fsType   string
		err      string
	}{
		{[]string{"ext4"}, "", "ext4", ""},
		{[]string{"ext4"}, "ext4", "ext4", ""},
		{[]string{"ext4"}, "xfs", "", "memdev 0xc1ae0001: /dev/pmem0 has a filesystem of type ext4, not xfs"},                                   // P3
		{[]string{"btrfs"}, "f2fs", "", "memdev 0xc1ae0001: /dev/pmem0 has a filesystem of type btrfs, not f2fs"},                               // P3 unknown
		{[]string{"ext4", "xfs"}, "xfs", "xfs", ""},                                                                                             // several, declared
		{[]string{"ext4", "xfs"}, "", "", "memdev 0xc1ae0001: /dev/pmem0 has signatures of several filesystems (ext4, xfs): set device.fsType"}, // P2
		{[]string{"ext4", "xfs"}, "btrfs", "", "has signatures of several filesystems (ext4, xfs)"},
		{nil, "", "", "memdev 0xc1ae0001: /dev/pmem0 has no filesystem of a type that the driver knows (erofs, squashfs, ext4, xfs, btrfs or gfs2): set device.fsType"}, // P1
		{nil, "f2fs", "f2fs", ""}, // mounted as declared
		{nil, "xfs", "", "memdev 0xc1ae0001: /dev/pmem0 has no filesystem of type xfs (no signature of a type that the driver knows)"}, // P3b
	} {
		got, err := fsType(kernel.FSSignature{Types: tc.types}, "0xc1ae0001", dev, tc.declared)
		switch {
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%v %q: error %v, expected %q", tc.types, tc.declared, err, tc.err)
		case tc.err == "" && err != nil:
			t.Errorf("%v %q: %v", tc.types, tc.declared, err)
		case tc.err == "" && got != tc.fsType:
			t.Errorf("%v %q: %s, expected %s", tc.types, tc.declared, got, tc.fsType)
		}
	}
}

// TestFsSignatureCluster checks that gfs2 with lock_dlm is a cluster
// filesystem and that the other types are single-host, with the reason.
func TestFsSignatureCluster(t *testing.T) {
	for _, tc := range []struct {
		sig    kernel.FSSignature
		fsType string
		ok     bool
		why    string
	}{
		{kernel.FSSignature{Types: []string{"gfs2"}, Gfs2LockProto: kernel.Gfs2LockProtoDLM}, "gfs2", true, ""},
		{kernel.FSSignature{Types: []string{"gfs2"}, Gfs2LockProto: "lock_nolock"}, "gfs2", false, "gfs2 with lock_nolock is a single-host filesystem"},
		{kernel.FSSignature{Types: []string{"gfs2"}}, "gfs2", false, "gfs2 without a lock protocol is a single-host filesystem"},
		{kernel.FSSignature{Types: []string{"ext4"}}, "ext4", false, "ext4 is a single-host filesystem"},
		{kernel.FSSignature{Types: []string{"erofs"}}, "f2fs", false, "f2fs is a single-host filesystem"},
	} {
		if ok, why := cluster(tc.sig, tc.fsType); ok != tc.ok || why != tc.why {
			t.Errorf("%+v %s: %v %q", tc.sig, tc.fsType, ok, why)
		}
	}
}

// TestPersistentMountOfReplacedDevice checks a direct node mount whose source
// names the block device of the grant, but whose superblock has other device
// numbers: the namespace was replaced and the new block device got the old
// name. The mount belongs to the old device, so a new grant on the
// replacement does not reuse it, and the mount stays as it is.
func TestPersistentMountOfReplacedDevice(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "old", fsGrant("old", false, ""))
	mnt := v.mount("old", 0).Path
	v.f.RenamePmem("region0", "pmem0", "259:9")
	if err := v.prepare(poolDriver, "new", fsGrant("new", true, "")); err == nil {
		t.Fatal("the new grant reused the mount of the old device")
	} else if !strings.Contains(err.Error(), "259:1") {
		t.Fatalf("the error does not name the device numbers: %v", err)
	}
	if mi, err := v.f.Kernel().Mounted(mnt); err != nil || mi == nil {
		t.Fatalf("the mount of the old device is gone: %v", err)
	}
}

// TestReleaseCoveredNodeMount checks that a release leaves a mount alone
// that another filesystem put over a node mount after Prepare. The driver
// cannot reach its own mount below it, so the release fails and kubelet
// retries. It does not unmount the foreign filesystem, and does not make
// it read-only. After the foreign mount is gone, the release succeeds.
func TestReleaseCoveredNodeMount(t *testing.T) {
	cover := func(t *testing.T, v *env, mnt string) {
		t.Helper()
		node, _ := v.f.Kernel().Mounted(mnt)
		if node == nil {
			t.Fatal("no node mount")
		}
		other := filepath.Join(filepath.Dir(node.Source), "pmemz")
		if err := v.f.Kernel().Mount(other, mnt, "ext4", 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	stays := func(t *testing.T, v *env, mnt string) {
		t.Helper()
		mi, _ := v.f.Kernel().Mounted(mnt)
		if mi == nil || !strings.HasSuffix(mi.Source, "pmemz") || mi.SuperReadOnly() {
			t.Fatalf("the foreign mount was changed: %+v", mi)
		}
	}
	for _, source := range sources {
		driver := driverOf(source)
		t.Run(string(source)+"/last", func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			v.mustPrepare(driver, "r", fsUse(source, "r", false, state.AccessCached))
			mnt := v.mount("r", 0).Path
			cover(t, v, mnt)
			if err := v.unprepare(driver, "r"); err == nil || !strings.Contains(err.Error(), "not a mount of") {
				t.Fatalf("error %v", err)
			}
			stays(t, v, mnt)
			if err := v.f.Kernel().Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			v.mustUnprepare(driver, "r")
			v.clean("released")
		})
		t.Run(string(source)+"/reader", func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			v.mustPrepare(driver, "r", fsUse(source, "r", true, state.AccessCached))
			v.mustPrepare(driver, "w", fsUse(source, "w", false, state.AccessCached))
			mnt := v.mount("r", 0).Path
			cover(t, v, mnt)
			n := mountCalls(v)
			if err := v.unprepare(driver, "w"); err == nil || !strings.Contains(err.Error(), "not a mount of") {
				t.Fatalf("error %v", err)
			}
			stays(t, v, mnt)
			wantMountCalls(t, v, n)
			if err := v.f.Kernel().Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			v.mustUnprepare(driver, "w")
			v.mustUnprepare(driver, "r")
			v.clean("released")
		})
	}
}

// TestReleaseOldUserOfReusedName checks the release of a grant that a start
// left unrestored on a block device that was replaced by one with the same
// name and other device numbers. A new grant mounts the replacement at the
// node mount path, which names the memdev, and is released first. The old
// grant's release then finds a mount of the memdev's block device now and
// unmounts it, because the mount is the one the old grant lists.
func TestReleaseOldUserOfReusedName(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "old", fsGrant("old", false, ""))
	mnt := v.mount("old", 0).Path
	if err := v.f.Kernel().Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem0", "259:9")
	if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "old"}}) {
		t.Fatalf("recovered %+v", out)
	}
	v.mustPrepare(poolDriver, "new", fsGrant("new", true, ""))
	v.mustUnprepare(poolDriver, "new")
	if mi, _ := v.f.Kernel().Mounted(mnt); mi == nil || mi.DevNum != "259:9" {
		t.Fatalf("the mount of the replacement: %+v", mi)
	}
	v.mustUnprepare(poolDriver, "old")
	if mi, _ := v.f.Kernel().Mounted(mnt); mi != nil {
		t.Fatalf("the mount is left: %+v", mi)
	}
	v.clean("unprepared")
}

// TestRollbackIntentOnlyCachedMount checks the rollback of a Prepare whose
// commit of the node mount fails after the cached mount was made. The store
// discards the commit, so the grant records no mount and its intent names
// the mount path. The release must find the mount on its loop device as a
// cached mount of the grant, unmount it and leave nothing behind.
func TestRollbackIntentOnlyCachedMount(t *testing.T) {
	v := pmemEnv(t, "ext4")
	mnt := v.e.nodeMountPath(state.SourcePool, serialP, api.AccessCached)
	armed := true
	v.writeFault = func() error {
		if mi, _ := v.f.Kernel().Mounted(mnt); mi != nil && armed {
			armed = false
			return errors.New("injected write fault")
		}
		return nil
	}
	v.restart()
	if err := v.prepare(poolDriver, "c", fsGrant("c", false, state.AccessCached)); err == nil || armed {
		t.Fatalf("prepare error %v, fault armed %v", err, armed)
	}
	v.mustUnprepare(poolDriver, "c")
	if mi, _ := v.f.Kernel().Mounted(mnt); mi != nil {
		t.Fatalf("the release left the mount: %+v", mi)
	}
	v.clean("unprepared")
}

// TestPersistentRollbackKeepsSubdirectoryBind checks that the rollback of a
// Prepare that a bind of a subdirectory at the node mount path refused does
// not unmount the bind.
func TestPersistentRollbackKeepsSubdirectoryBind(t *testing.T) {
	v := pmemEnv(t, "ext4")
	// A claim of mode block keeps the region and its block device.
	block := poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
	block.Asked.ReadOnly = true
	v.mustPrepare(poolDriver, "b", block)
	k := v.f.Kernel()
	node := v.e.nodeMountPath(state.SourcePool, serialP, api.AccessDirect)
	other := filepath.Join(v.dir, "other")
	for _, dir := range []string{node, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.FSMount(v.grant("b", 0).Got.BlockDevice.Name, other, "ext4", false, []string{daxAlways}); err != nil {
		t.Fatal(err)
	}
	v.f.SetBind("/sub", nil)
	if err := k.Mount(other, node, "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	v.f.SetBind("", nil)
	err := v.prepare(poolDriver, "r", fsGrant("r", true, ""))
	if err == nil || !strings.Contains(err.Error(), "not of the whole filesystem") {
		t.Fatalf("a Prepare over a bind of a subdirectory: %v", err)
	}
	if mi, _ := k.Mounted(node); mi == nil || mi.Root != "/sub" {
		t.Fatalf("the rollback left %+v at the node mount path", mi)
	}
	for _, mnt := range []string{node, other} {
		if err := k.Unmount(mnt); err != nil {
			t.Fatal(err)
		}
	}
	v.mustUnprepare(poolDriver, "b")
	v.clean("unprepared")
}

// TestPersistentNodeMountRoot checks that a bind of a subdirectory of the
// filesystem at the node mount path is not the node mount, although its
// source, device numbers and options are the filesystem's. A Prepare again
// fails and does not expose the subdirectory, and the release leaves the
// bind.
func TestPersistentNodeMountRoot(t *testing.T) {
	v := pmemEnv(t, "ext4")
	req := fsGrant("r", true, "")
	v.mustPrepare(poolDriver, "r", req)
	node := v.mount("r", 0).Path
	k := v.f.Kernel()
	other := filepath.Join(v.dir, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := k.Mount(node, other, "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if err := k.Unmount(node); err != nil {
		t.Fatal(err)
	}
	v.f.SetBind("/sub", nil)
	if err := k.Mount(other, node, "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	v.f.SetBind("", nil)
	_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req})
	if err == nil || !strings.Contains(err.Error(), "is a mount of /sub in the ext4 filesystem, not of the whole filesystem") {
		t.Fatalf("a Prepare again over a bind of a subdirectory: %v", err)
	}
	if err := v.unprepare(poolDriver, "r"); err == nil || !strings.Contains(err.Error(), "not of the whole filesystem") {
		t.Fatalf("an Unprepare over a bind of a subdirectory: %v", err)
	}
	if mi, _ := k.Mounted(node); mi == nil || mi.Root != "/sub" {
		t.Fatalf("the Unprepare left %+v at the node mount path", mi)
	}
	for _, mnt := range []string{node, other} {
		if err := k.Unmount(mnt); err != nil {
			t.Fatal(err)
		}
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}
