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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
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

// When another request holds the queue of a memdev with stale lease binds,
// the retry of those binds waits for a later release. The release of a
// grant of another memdev does not wait for the queue.
func TestReleaseStaleRetrySkipsBusyQueue(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	target := busyCompanion(t, v)
	v.mustPrepare(poolDriver, "a", poolReq("a", 0, serialA, state.ModeDax, state.KindPool))
	leave, err := v.e.acquire(context.Background(), serialP)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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
