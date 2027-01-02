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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestPersistentBind tests that a mode fs companion grant binds its lease at
// the target after the node mount, and unbinds it at the release.
func TestPersistentBind(t *testing.T) {
	v := pmemEnv(t, "ext4")
	req := fsGrant("c", true, "")
	req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	req.Lend = &state.GrantLend{Lease: "0123abcd", Name: "data"}
	v.mustPrepare(poolDriver, "c", req)
	g := v.grant("c", 0)
	if g.Got.Bind == nil || g.Got.Bind.State != state.BindBound || g.Got.Lend == nil {
		t.Fatalf("grant %+v", g.Got)
	}
	if !slices.ContainsFunc(v.f.MountTable(), func(m kernel.MountInfo) bool { return m.Target == req.BindTarget }) {
		t.Fatalf("not bound: %+v", v.f.MountTable())
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// A lease bind that is busy at its release, because a file on it is mapped,
// becomes STALE and the release fails. A later release unbinds it.
func TestPersistentBindBusy(t *testing.T) {
	v := pmemEnv(t, "ext4")
	req := fsGrant("c", true, "")
	req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	req.Lend = &state.GrantLend{Lease: "0123abcd", Name: "data"}
	v.mustPrepare(poolDriver, "c", req)
	v.f.SetBusy(req.BindTarget, true)
	err := v.unprepare(poolDriver, "c")
	if err == nil || !strings.Contains(err.Error(), "lease 0123abcd: unmounting") {
		t.Fatalf("error %v", err)
	}
	if b := v.grant("c", 0).Got.Bind; b.State != state.BindStale {
		t.Fatalf("bind %+v", b)
	}
	if m := v.records().Memdev(serialP); len(m.StaleBinds) != 1 {
		t.Fatalf("stale %+v", m.StaleBinds)
	}
	v.f.SetBusy(req.BindTarget, false)
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// The checks of a lease bind. A mount at the target that is not a bind of
// the node mount is neither used nor unmounted, and the grant fails. A new
// bind without the flags or the root of the node mount is unmounted again.
// The bind of another lease is not used. A bind of the node mount that
// already exists, from a Prepare that a stop cut, is used. Another mount
// stacked on a bind stops the unbind.
func TestPersistentBindChecks(t *testing.T) {
	setup := func(t *testing.T) (v *env, target, node string) {
		v = pmemEnv(t, "ext4")
		target = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
		node = filepath.Join(v.dir, poolDriver, "mounts", "91-direct")
		return v, target, node
	}
	tmpfs := func(t *testing.T, v *env, target string) {
		t.Helper()
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := v.f.Kernel().Mount("tmpfs", target, "tmpfs", 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, v *env, uid, target, want string) {
		t.Helper()
		if err := v.prepare(poolDriver, uid, bindReq(uid, target)); err == nil || err.Error() != want {
			t.Fatalf("error %v, want %q", err, want)
		}
	}
	t.Run("a target that a start does not sweep", func(t *testing.T) {
		v, _, _ := setup(t)
		root := filepath.Join(v.dir, localDriver, "lease-fs")
		for target, want := range map[string]string{
			root + "/lc1/..":         `invalid name ".."`,
			v.dir + "/elsewhere/lc1": "the lease bind " + v.dir + "/elsewhere/lc1 is not in a directory of a lease claim in " + root,
			root + "/data":           "the lease bind " + root + "/data is not in a directory of a lease claim in " + root,
			root + "/../lc1/data":    "the lease bind " + root + "/../lc1/data is not in a directory of a lease claim in " + root,
		} {
			refused(t, v, "c", target, "grant c/0: "+want)
		}
		v.configure(func(o *Options) { o.LeaseFsRoot = "" })
		refused(t, v, "c", root+"/lc1/data", "grant c/0: the lease bind "+root+"/lc1/data: no directory for lease binds is set")
		if _, err := os.Lstat(v.dir + "/elsewhere"); !os.IsNotExist(err) {
			t.Errorf("the engine made the directory of a refused target: %v", err)
		}
		v.clean("refused")
	})
	t.Run("another mount at the target", func(t *testing.T) {
		v, target, node := setup(t)
		tmpfs(t, v, target)
		refused(t, v, "c", target, "memdev 0x91: "+target+" is a tmpfs mount of tmpfs, not of "+node)
		if mi, _ := v.f.Kernel().Mounted(target); mi == nil || mi.FSType != "tmpfs" {
			t.Fatalf("the mount at the target was used or unmounted: %+v", mi)
		}
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		finish(t, v, "unprepared")
	})
	for _, bind := range []struct {
		name  string
		root  string
		flags []string
	}{
		{"bind without the flags", "", []string{"ro", "relatime"}},
		{"bind of another root", "/sub", nil},
	} {
		t.Run(bind.name, func(t *testing.T) {
			v, target, node := setup(t)
			v.f.SetBind(bind.root, bind.flags)
			refused(t, v, "c", target, "memdev 0x91: the bind of "+node+" at "+target+" is not a read-only nosuid nodev ext4 mount")
			if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
				t.Fatalf("the bad bind stays: %+v", mi)
			}
			v.f.SetBind("", nil)
			finish(t, v, "unprepared")
		})
	}
	t.Run("bind of another lease", func(t *testing.T) {
		v, target, _ := setup(t)
		v.mustPrepare(poolDriver, "c", bindReq("c", target))
		refused(t, v, "d", target, "memdev 0x91: "+target+" is the bind of another lease")
		finish(t, v, "unprepared")
	})
	t.Run("bind of another lease, unmounted", func(t *testing.T) {
		v, target, _ := setup(t)
		v.mustPrepare(poolDriver, "c", bindReq("c", target))
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		refused(t, v, "d", target, "memdev 0x91: "+target+" is the bind of another lease")
		if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
			t.Fatalf("the second grant bound the target: %+v", mi)
		}
		finish(t, v, "unprepared")
	})
	t.Run("bind there already, then stacked", func(t *testing.T) {
		v, target, node := setup(t)
		v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
		// The bind of a Prepare that a stop cut.
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := v.f.Kernel().BindReadOnly(node, target); err != nil {
			t.Fatal(err)
		}
		logs := klogtest.Capture(t, 3)
		v.mustPrepare(poolDriver, "c", bindReq("c", target))
		wantLog(t, logs(), "engine: lease 0123abcd: "+node+" is bound at "+target+" already")
		tmpfs(t, v, target)
		if err := v.unprepare(poolDriver, "c"); err == nil || err.Error() != "lease 0123abcd: "+target+" is a tmpfs mount of tmpfs, not a lease bind" {
			t.Fatalf("error %v", err)
		}
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		finish(t, v, "unprepared")
	})
}

// Two grants that name one bind target at the same time must not both bind
// it. The first grant stops after its check of the target, and the second
// grant starts then. The second must not pass its check before the first has
// made its bind, so the target keeps one bind and the second grant fails.
func TestBindLeaseSameTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	var grants [2]pmemGrant
	for i := range grants {
		node := filepath.Join(v.dir, "node", strconv.Itoa(i))
		if err := os.MkdirAll(node, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := v.f.Kernel().Mount("tmpfs"+strconv.Itoa(i), node, "tmpfs", 0, ""); err != nil {
			t.Fatal(err)
		}
		grants[i] = pmemGrant{serial: state.Serial(0x91 + i), readOnly: true, nodeMount: node}
	}
	checked, release, reached := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var errs [2]error
	var wg sync.WaitGroup
	run := func(i int, other func(string) bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = v.e.bindLease(&grants[i], target, other)
		}()
	}
	run(0, func(string) bool {
		close(checked)
		<-release
		return false
	})
	<-checked
	run(1, func(string) bool {
		close(reached)
		return false
	})
	select {
	case <-reached:
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("both or none of the binds succeeded: %v, %v", errs[0], errs[1])
	}
	n := 0
	for _, m := range v.f.MountTable() {
		if m.Target == target {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d mounts at the target: %+v", n, v.f.MountTable())
	}
}

// A bind shares the superblock of its node mount, so it has the same device
// numbers, the anonymous number of a btrfs too. A mount with the source, root,
// type and flags of the bind but other numbers is the filesystem of a replaced
// device and not the bind.
func TestIsLeaseBindDevNum(t *testing.T) {
	for _, c := range []struct {
		name, node, bind string
		want             bool
	}{
		{"same block device", "259:0", "259:0", true},
		{"same anonymous number", "0:41", "0:41", true},
		{"replaced device", "259:0", "259:1", false},
		{"other anonymous number", "0:41", "0:42", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			node := &kernel.MountInfo{DevNum: c.node, Root: "/", FSType: "ext4", Source: "/dev/pmem0", MountFlags: []string{"rw"}}
			bind := &kernel.MountInfo{DevNum: c.bind, Root: "/", FSType: "ext4", Source: "/dev/pmem0", MountFlags: []string{"ro", "nosuid", "nodev"}}
			if got := isLeaseBind(bind, node, true); got != c.want {
				t.Fatalf("isLeaseBind %v, want %v", got, c.want)
			}
		})
	}
}

// Another filesystem stacked on a lease bind is not the driver's: neither the
// release of the grant nor the retry of a stale bind unmounts it. The release
// fails, and it unbinds once the stacked mount is gone.
func TestUnbindStackedMount(t *testing.T) {
	stack := func(t *testing.T, v *env, target string) {
		t.Helper()
		node, _ := v.f.Kernel().Mounted(mountPathOf(v.records(), v.grant("c", 0)))
		if node == nil {
			t.Fatal("no node mount")
		}
		// An ext4 filesystem of another device, with the flags of a lease bind.
		other := filepath.Join(filepath.Dir(node.Source), "pmemz")
		if err := v.f.Kernel().Mount(other, target, "ext4", syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV, ""); err != nil {
			t.Fatal(err)
		}
	}
	mustStay := func(t *testing.T, v *env, target string) {
		t.Helper()
		if mi, _ := v.f.Kernel().Mounted(target); mi == nil || !strings.HasSuffix(mi.Source, "pmemz") {
			t.Fatalf("the stacked mount was unmounted: %+v", mi)
		}
	}
	t.Run("release", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		target := companionTarget(v)
		v.mustPrepare(poolDriver, "c", bindReq("c", target))
		stack(t, v, target)
		if err := v.unprepare(poolDriver, "c"); err == nil || !strings.Contains(err.Error(), "not a lease bind") {
			t.Fatalf("error %v", err)
		}
		mustStay(t, v, target)
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	})
	t.Run("stale", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		target := busyCompanion(t, v)
		stack(t, v, target)
		v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
		mustStay(t, v, target)
		if m := v.records().Memdev(serialP); m == nil || len(m.StaleBinds) != 1 {
			t.Fatalf("memdev %+v", m)
		}
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
		v.mustNotBeMounted("after the pass", target)
		v.mustUnprepare(poolDriver, "c")
		v.clean("released after the stale bind")
	})
}

// A stale lease bind with a second bind of the node mount stacked on it
// needs two unmounts. The retry of the stale bind unmounts both, so it
// forgets the bind only when the target is free, and the release that the
// bind held back finishes.
func TestRetryStaleStackedBinds(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	v.mustPrepare(poolDriver, "c", bindReq("c", target))
	if err := v.f.Kernel().BindReadOnly(mountPathOf(v.records(), v.grant("c", 0)), target); err != nil {
		t.Fatal(err)
	}
	v.f.SetBusy(target, true)
	if err := v.unprepare(poolDriver, "c"); err == nil {
		t.Fatal("a busy unbind succeeded")
	}
	v.f.SetBusy(target, false)
	v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
	v.mustNotBeMounted("after the pass", target)
	if m := v.records().Memdev(serialP); m != nil && len(m.StaleBinds) > 0 {
		t.Fatalf("memdev %+v", m)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("released after the stale bind")
}

// When another request holds the queue of a memdev with stale lease binds,
// the retry of those binds waits for a later release. The release of a
// grant of another memdev does not wait for the queue.
func TestReleaseStaleRetrySkipsBusyQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		v.f.Plug(fake.MemdevSpec{Serial: serialA})
		target := busyCompanion(t, v)
		v.mustPrepare(poolDriver, "a", poolReq("a", 0, serialA, state.ModeDax, state.KindPool))
		leave, err := v.e.acquire(context.Background(), serialP)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err = v.e.ReleaseGrants(ctx, []state.GrantRef{{Claim: "a"}}, ReleaseUnprepare)
		leave()
		if err != nil || ctx.Err() != nil {
			t.Fatalf("release of a: %v (%v)", err, ctx.Err())
		}
		if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
			t.Fatal("the stale bind of the held memdev was unmounted")
		}
		v.mustUnprepare(poolDriver, "a")
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	})
}

// The release of a grant of another memdev unmounts a stale lease bind
// again. Then the engine releases the grant that the bind left RELEASING,
// and the memdev with it.
func TestReleaseRetriesStaleBindsOfEveryMemdev(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	target := busyCompanion(t, v)
	logs := klogtest.Capture(t, 3)
	v.mustPrepare(poolDriver, "a", poolReq("a", 0, serialA, state.ModeDax, state.KindPool))
	v.mustUnprepare(poolDriver, "a")
	out := logs()
	for _, want := range []string{"unbound stale lease bind " + target, "memdev 0x91 (mem0): disabled"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if g := v.records().Grant(state.GrantRef{Claim: "c"}); g != nil {
		t.Fatalf("grant %+v", g)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("released after the stale bind")
}

// The periodic pass unmounts a stale lease bind when its holder is gone,
// without a release. It releases the grant that the bind left RELEASING,
// and the memdev. A bind that is still busy stays for the next pass.
func TestRetryStalePeriodic(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := busyCompanion(t, v)
	v.f.SetBusy(target, true)
	v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
	v.mustBeMounted("a busy stale bind after the pass", target)
	if m := v.records().Memdev(serialP); m == nil || len(m.StaleBinds) != 1 {
		t.Fatalf("memdev %+v", m)
	}
	v.f.SetBusy(target, false)
	logs := klogtest.Capture(t, 3)
	v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
	v.mustNotBeMounted("after the pass", target)
	if out := logs(); !strings.Contains(out, "memdev 0x91 (mem0): disabled") {
		t.Errorf("the memdev is not released:\n%s", out)
	}
	if m := v.records().Memdev(serialP); m != nil {
		t.Fatalf("memdev record %+v", m)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("released by the periodic pass")
}

// The idle release of a memdev follows the release policy for its source
// and facts. The pool rows release a pool persistent memdev, and its region
// goes even below a region of another memdev. The local persistent row
// would keep the memdev and so block the removal of the device.
func TestIdleKindOfSource(t *testing.T) {
	v := newEnv(t)
	for _, c := range []struct {
		source   state.Source
		facts    state.MemdevFacts
		shared   bool
		want     Kind
		wantIdle Decision
	}{
		{state.SourcePool, state.MemdevFacts{Persistent: true}, false, KindPoolPersistent, Destroy},
		{state.SourcePool, state.MemdevFacts{Shared: true}, false, KindPoolShared, Destroy},
		{state.SourcePool, state.MemdevFacts{}, false, KindPool, Destroy},
		{state.SourceLocal, state.MemdevFacts{Persistent: true}, false, KindLocalPersistentNew, InOrderIdle},
		{state.SourceLocal, state.MemdevFacts{}, false, KindLocal, Destroy},
	} {
		m := &state.Memdev{Serial: 0x77, Source: c.source, Facts: c.facts}
		kind := v.e.idleKind(m, c.shared)
		if kind != c.want || Policy(ReleaseIdle, kind, nil) != c.wantIdle {
			t.Errorf("%s memdev %+v: kind %q, idle decision %q; want %q, %q", c.source, c.facts, kind, Policy(ReleaseIdle, kind, nil), c.want, c.wantIdle)
		}
	}
}

// The release of a grant does not unmount a lease bind that another
// prepared grant lists too.
func TestReleaseBindOfAnotherClaim(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	v.mustPrepare(poolDriver, "c", bindReq("c", target))
	if err := v.e.commit(context.Background(), func(r *state.Records) error {
		g := r.Grant(state.GrantRef{Claim: "c"}).Clone()
		g.Ref = state.GrantRef{Claim: "d"}
		r.Grants = append(r.Grants, g)
		r.Memdev(serialP).Grants = append(r.Memdev(serialP).Grants, g.Ref)
		reg := r.Region(g.Got.Region)
		m := reg.Mount(g.Got.Mount)
		m.Users = append(m.Users, g.Ref)
		r.Preparations = append(r.Preparations, state.Preparation{UID: "d", Driver: poolDriver,
			State: state.PreparationPrepared, Results: []state.Result{grantResult("d", 0)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	logs := klogtest.Capture(t, 3)
	v.mustUnprepare(poolDriver, "c")
	if out := logs(); !strings.Contains(out, "is the bind of another prepared claim, not unmounting it") {
		t.Fatalf("no skip line in\n%s", out)
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the bind of the other claim is gone")
	}
}

// A new Prepare of a realised grant, as after a Prepare that a stop cut,
// reuses the grant only while the kernel has what the grant got. A lease
// bind that is gone is bound again. A node mount that another mount covers
// fails the Prepare, so the claim does not get the other filesystem.
func TestPrepareAgainVerifiesMounts(t *testing.T) {
	again := func(v *env, req GrantRequest) error {
		_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req})
		return err
	}
	t.Run("lease bind gone", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		target := filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
		req := bindReq("c", target)
		v.mustPrepare(poolDriver, "c", req)
		if err := v.f.Kernel().Unmount(target); err != nil {
			t.Fatal(err)
		}
		if err := again(v, req); err != nil {
			t.Fatal(err)
		}
		if mi, err := v.f.Kernel().Mounted(target); err != nil || mi == nil {
			t.Fatalf("the lease bind is not there again: %+v %v", mi, err)
		}
		finish(t, v, "unprepared")
	})
	t.Run("node mount covered", func(t *testing.T) {
		v := pmemEnv(t, "ext4")
		node := filepath.Join(v.dir, poolDriver, "mounts", "91-direct")
		req := fsGrant("r", true, "")
		v.mustPrepare(poolDriver, "r", req)
		if err := v.f.Kernel().Mount("tmpfs", node, "tmpfs", 0, ""); err != nil {
			t.Fatal(err)
		}
		if err := again(v, req); err == nil || !strings.Contains(err.Error(), "is a tmpfs mount of tmpfs") {
			t.Fatalf("a Prepare again over a covered node mount: %v", err)
		}
		if err := v.f.Kernel().Unmount(node); err != nil {
			t.Fatal(err)
		}
		finish(t, v, "unprepared")
	})
}

// TestRecoverCutOwnedTarget checks that the recovery of a cut Prepare does
// not unmount a lease bind that another prepared claim has. The cut
// claim's grant is JOURNALED with the target of the other claim's lease bind
// in its intent, because the check of the name comes after the commit of the
// intent.
func TestRecoverCutOwnedTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	v.mustPrepare(poolDriver, "c1", bindReq("c1", target))
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "c2", Driver: poolDriver, ClaimName: "ns/c2",
			State: state.PreparationPreparing, Results: []state.Result{grantResult("c2", 0)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := bindReq("c2", target)
	req.Lend = &state.GrantLend{Lease: "0123abce", Name: "data"}
	ctx, end := v.e.Request(context.Background())
	err := v.e.journal(ctx, &req)
	end()
	if err != nil {
		t.Fatal(err)
	}
	v.restart()
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the recovery unmounted the lease bind of another claim")
	}
	if b := v.grant("c1", 0).Got.Bind; b.State != state.BindBound {
		t.Fatalf("bind %+v", b)
	}
	v.mustUnprepare(poolDriver, "c1")
	finish(t, v, "recovered")
}

// TestRollbackUnbindsIntentOnly checks the rollback of a Prepare whose last
// commit fails after the lease bind. The store discards the commit, so the
// grant has no Got.Bind and its intent names the mounted bind. The rollback
// must unbind it, or the release waits for the block device that it holds.
func TestRollbackUnbindsIntentOnly(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	armed := true
	v.writeFault = func() error {
		if mi, _ := v.f.Kernel().Mounted(target); mi != nil && armed {
			armed = false
			return errors.New("injected write fault")
		}
		return nil
	}
	v.restart()
	if err := v.prepare(poolDriver, "c", bindReq("c", target)); err == nil || armed {
		t.Fatalf("prepare error %v, fault armed %v", err, armed)
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
		t.Fatal("the rollback left the lease bind mounted")
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRollbackKeepsForeignMountAtTarget checks that the rollback of a Prepare
// does not unmount what is at the bind target when the bind check refused it.
// The mount there is of the same block device but is not a lease bind of the
// node mount (it lacks nosuid and nodev), so it is not ours.
func TestRollbackKeepsForeignMountAtTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	dev := filepath.Join(v.e.devRoot(), v.grant("r", 0).Got.BlockDevice.Name)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.f.Kernel().FSMount(dev, target, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := v.prepare(poolDriver, "c", bindReq("c", target)); err == nil || !strings.Contains(err.Error(), "not of") {
		t.Fatalf("prepare over a foreign mount: %v", err)
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the rollback unmounted a foreign mount")
	}
}

// TestRollbackNoNodeMountKeepsTarget checks that the rollback of a Prepare
// that fails before it has a node mount leaves alone what is mounted at the
// bind target. The engine binds only after it has committed the node mount,
// so nothing at the target can be this grant's lease bind. The mount here is
// of the node's block device, and a foreign user mounted it.
func TestRollbackNoNodeMountKeepsTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.Access(api.AccessDirect)))
	dev := filepath.Join(v.e.devRoot(), v.grant("r", 0).Got.BlockDevice.Name)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := v.f.Kernel().FSMount(dev, target, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	// A read-write claim with the other access fails in checkNodeRules,
	// before the node mount.
	req := fsGrant("c", false, state.Access(api.AccessCached))
	req.BindTarget = target
	req.Lend = &state.GrantLend{Lease: "0123abcd", Name: "data"}
	if err := v.prepare(poolDriver, "c", req); err == nil || !strings.Contains(err.Error(), "second time") {
		t.Fatalf("prepare error %v", err)
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the rollback unmounted a mount that is not this grant's bind")
	}
}

// TestRemountRestoresCompanionBind checks that the Prepare of a claim that
// mounts the node mount again restores a lease companion of the mount only
// together with its lease bind. The companion is restored when its bind is
// made again ("bound"). When something else is mounted at its target, it
// stays unrestored, and its own Prepare restores it once the target is free
// ("target taken").
func TestRemountRestoresCompanionBind(t *testing.T) {
	for _, taken := range []bool{false, true} {
		name := "bound"
		if taken {
			name = "target taken"
		}
		t.Run(name, func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			target := companionTarget(v)
			rreq, creq := fsGrant("r", true, ""), bindReq("c", target)
			v.mustPrepare(poolDriver, "r", rreq)
			v.mustPrepare(poolDriver, "c", creq)
			node, dev := v.mount("r", 0).Path, v.grant("r", 0).Got.BlockDevice.Name
			k := v.f.Kernel()
			for _, mnt := range []string{target, node} {
				if err := k.Unmount(mnt); err != nil {
					t.Fatal(err)
				}
			}
			v.f.SetMountError(dev, syscall.EIO, "")
			if out := v.restart(); len(out.Unrestored) != 2 {
				t.Fatalf("recovered %+v", out)
			}
			v.f.SetMountError(dev, nil, "")
			if taken {
				if err := k.Mount("tmpfs", target, "tmpfs", 0, ""); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{rreq}); err != nil {
				t.Fatal(err)
			}
			if g := v.grant("r", 0); g.State != state.GrantRealised {
				t.Fatalf("grant of r %s", g.State)
			}
			mi, err := k.Mounted(target)
			if err != nil {
				t.Fatal(err)
			}
			if !taken {
				if mi == nil || mi.FSType != "ext4" {
					t.Fatalf("the lease bind is %+v", mi)
				}
				if g := v.grant("c", 0); g.State != state.GrantRealised {
					t.Fatalf("grant of c %s, want it restored with its bind", g.State)
				}
				wantPreparation(t, v, poolDriver, "c", state.PreparationPrepared)
				finish(t, v, "unprepared")
				return
			}
			if mi == nil || mi.FSType != "tmpfs" {
				t.Fatalf("the foreign mount is %+v", mi)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored {
				t.Fatalf("grant of c %s, want it unrestored without its bind", g.State)
			}
			wantPreparation(t, v, poolDriver, "c", state.PreparationUnrestored)
			if err := k.Unmount(target); err != nil {
				t.Fatal(err)
			}
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{creq}); err != nil {
				t.Fatal(err)
			}
			if mi, err := k.Mounted(target); err != nil || mi == nil || mi.FSType != "ext4" {
				t.Fatalf("the lease bind is %+v %v", mi, err)
			}
			if g := v.grant("c", 0); g.State != state.GrantRealised {
				t.Fatalf("grant of c %s", g.State)
			}
			finish(t, v, "unprepared")
		})
	}
}

// TestRemountBindFails checks a repeated Prepare of an unrestored companion
// that mounts the node mount again and then cannot bind its lease bind,
// because something else is mounted at the target. The companion stays
// unrestored. The node mount is recorded as it is mounted, and the reader of
// the node mount is restored. So the Unprepare of the companion unmounts the
// node mount with its last user, and a Prepare after the fault restores a
// writing companion on its read-write node mount.
func TestRemountBindFails(t *testing.T) {
	for _, tc := range []struct {
		name           string
		writer, reader bool
	}{
		{name: "alone"},
		{name: "with a reader", reader: true},
		{name: "writer", writer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			target := companionTarget(v)
			creq := bindReq("c", target)
			creq.Asked.ReadOnly = !tc.writer
			v.mustPrepare(poolDriver, "c", creq)
			if tc.reader {
				v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
			}
			node, dev := v.mount("c", 0).Path, v.grant("c", 0).Got.BlockDevice.Name
			k := v.f.Kernel()
			for _, mnt := range []string{target, node} {
				if err := k.Unmount(mnt); err != nil {
					t.Fatal(err)
				}
			}
			v.f.SetMountError(dev, syscall.EIO, "")
			v.restart()
			if m := v.mount("c", 0); m.State != state.MountUnrestored {
				t.Fatalf("mount %s after the start", m.State)
			}
			v.f.SetMountError(dev, nil, "")
			if err := k.Mount("tmpfs", target, "tmpfs", 0, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{creq}); err == nil || !strings.Contains(err.Error(), "is a tmpfs mount of tmpfs") {
				t.Fatalf("Prepare again: %v", err)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored {
				t.Fatalf("grant of c %s, want it unrestored without its bind", g.State)
			}
			wantPreparation(t, v, poolDriver, "c", state.PreparationUnrestored)
			mounted := state.MountedRO
			if tc.writer {
				mounted = state.MountedRW
			}
			if m := v.mount("c", 0); m.State != mounted {
				t.Fatalf("mount %s, want it recorded as it is mounted, %s", m.State, mounted)
			}
			if tc.reader {
				if g := v.grant("r", 0); g.State != state.GrantRealised {
					t.Fatalf("grant of r %s, want it restored with the node mount", g.State)
				}
				wantPreparation(t, v, poolDriver, "r", state.PreparationPrepared)
			}
			if !tc.writer {
				// The node mount of a writer that is not restored is
				// read-write, as after a start that cannot bind the
				// writer's lease bind again, and I6 reports that.
				v.check("not bound")
			}
			if err := k.Unmount(target); err != nil {
				t.Fatal(err)
			}
			if tc.writer {
				if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{creq}); err != nil {
					t.Fatalf("Prepare after the fault: %v", err)
				}
				if g, m := v.grant("c", 0), v.mount("c", 0); g.State != state.GrantRealised || m.State != state.MountedRW {
					t.Fatalf("grant of c %s on mount %s after the fault", g.State, m.State)
				}
				v.check("bound again")
			}
			v.mustUnprepare(poolDriver, "c")
			if mi, _ := k.Mounted(node); (mi != nil) != tc.reader {
				t.Fatalf("node mount mounted %v after the Unprepare of c", mi != nil)
			}
			finish(t, v, "unprepared")
		})
	}
}

// A rollback that a busy lease bind held back is finished by the periodic
// pass, as a rollback. The region of the local memdev lies below a newer
// region of another memdev, so the rollback keeps it for the claim and the
// grant becomes JOURNALED. The periodic pass has the trigger of an Unprepare,
// which the table does not allow for this transition.
func TestRetryStaleRollbackKeepsRegion(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialB})
	v.formatPmem("mem0", "ext4")
	regionAboveNext(t, v, "mem1")
	target := companionTarget(v)
	v.f.SetBusy(target, true)
	bind := localPmemReq("c", 0, state.ModeFS, true, "")
	bind.BindTarget = target
	bind.Lend = &state.GrantLend{Lease: "0123abcd", Name: "data"}
	// A writer of the block device is not allowed next to a reader.
	if err := v.prepare(localDriver, "c", bind, localPmemReq("c", 1, state.ModeBlock, false, "")); err == nil {
		t.Fatal("the Prepare succeeded")
	}
	ref := state.GrantRef{Claim: "c"}
	if g := v.records().Grant(ref); g == nil || g.State != state.GrantReleasing || g.Got.Bind == nil || g.Got.Bind.State != state.BindStale {
		t.Fatalf("grant %+v", g)
	}
	v.f.SetBusy(target, false)
	v.e.RetryStaleBinds(context.Background(), state.TriggerUnprepare)
	v.mustNotBeMounted("after the pass", target)
	if g := v.records().Grant(ref); g != nil {
		t.Fatalf("grant %+v", g)
	}
	// The refused grant held the memdev's region, which the rollback kept.
	ref.Result = 1
	if g := v.records().Grant(ref); g == nil || g.State != state.GrantJournaled || g.Intent.Region != "region0" {
		t.Fatalf("grant %+v", g)
	}
	dropRaw(t, v, "region1")
	v.mustUnprepare(localDriver, "c")
	v.clean("unprepared")
}
