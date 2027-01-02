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

// TestPoolNuma checks a pool device in mode numa. The region has daxN.0
// bound to kmem, and its memory is online as movable on the node of its
// window. The node is fenced before any of the memory is online. The
// Unprepare destroys the region and disables the memdev.
func TestPoolNuma(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	at := v.onlineAtFence()
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeNUMA, state.KindPool))
	g := v.grant("c1", 0)
	if g.State != state.GrantRealised || g.Got.Region != "region0" || g.Got.Dax != "dax0.0" || state.NUMANodeOf(g.Got.NUMANode) != 2 {
		t.Fatalf("grant %+v", g)
	}
	reg := v.records().Region("region0")
	if reg == nil || reg.State != state.RegionOwned || !reg.SetUp || reg.DaxDevices[0].State != state.DaxKmemOnline ||
		len(reg.DaxDevices[0].Users) != 1 {
		t.Fatalf("region %+v", reg)
	}
	if len(v.fenced) != 1 || v.fenced[0] != 2 || !slices.Equal(*at, []string{"2: []"}) {
		t.Fatalf("fenced %v, online at the fences %v", v.fenced, *at)
	}
	snap, _ := v.f.Kernel().Observe(context.Background())
	if online := snap.OnlineBlocks(snap.Region("region0").Range.Blocks(snap.BlockSize)); len(online) == 0 {
		t.Fatal("no memory online")
	}
	// Prepare again. The realised grant verifies and the driver reuses it.
	before := v.f.Commands()
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{poolReq("c1", 0, serialA, state.ModeNUMA, state.KindPool)}); err != nil {
		t.Fatal(err)
	}
	if cmds := v.f.CommandsSince(before); cmds != "" {
		t.Fatalf("a Prepare again ran %q", cmds)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("unprepared")
	if !strings.Contains(v.f.Commands(), "disable-memdev mem0") {
		t.Fatalf("memdev not disabled: %s", v.f.Commands())
	}
}

// TestPoolDax checks a pool device in mode dax. It has device_dax over the
// whole region and is never online. A shared device is the region of every
// claim of it until the last claim goes.
func TestPoolDax(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
	g := v.grant("c1", 0)
	if g.Got.Dax != "dax0.0" || v.records().DaxDevOf(g).IsZero() || v.f.DaxDriver("dax0.0") != kernel.DriverDeviceDax {
		t.Fatalf("grant %+v, driver %s", g, v.f.DaxDriver("dax0.0"))
	}
	if len(v.fenced) != 0 {
		t.Fatalf("fenced %v", v.fenced)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("unprepared")
}

func TestPoolSharedDax(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPoolShared))
	v.mustPrepare(poolDriver, "c2", poolReq("c2", 1, serialA, state.ModeDax, state.KindPoolShared))
	d := v.records().Region("region0").DaxDevice("dax0.0")
	if len(d.Users) != 2 {
		t.Fatalf("users %v", d.Users)
	}
	v.mustUnprepare(poolDriver, "c1")
	if v.records().Region("region0") == nil || strings.Contains(v.f.Commands(), "destroy-region") {
		t.Fatal("the region went with its first claim")
	}
	v.mustUnprepare(poolDriver, "c2")
	v.clean("unprepared")
}

// TestPoolWaitsForMemdev checks that a pool Prepare waits for its memdev to
// appear. A Prepare whose memdev does not appear fails at the deadline and
// leaves nothing.
func TestPoolWaitsForMemdev(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newEnv(t)
		plugged := make(chan struct{})
		go func() {
			defer close(plugged)
			time.Sleep(50 * time.Millisecond)
			v.f.Plug(fake.MemdevSpec{Serial: serialA})
		}()
		// The test waits for the goroutine, also when mustPrepare fails.
		defer func() { <-plugged }()
		v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
		v.mustUnprepare(poolDriver, "c1")

		v.e.opts.Timeouts.Memdev = 100 * time.Millisecond
		before := v.f.Commands()
		start := time.Now()
		err := v.prepare(poolDriver, "c2", poolReq("c2", 0, serialB, state.ModeDax, state.KindPool))
		took := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "0xb1") || took < 100*time.Millisecond {
			t.Fatalf("error %v after %v", err, took)
		}
		if cmds := v.f.CommandsSince(before); cmds != "" {
			t.Fatalf("commands %q", cmds)
		}
		v.check("timed out")
		v.clean("timed out")
		if v.records().Preparation(poolDriver, "c2") != nil {
			t.Fatal("the preparation of the failed Prepare stays")
		}
	})
}

// TestPoolForeignRegion checks that the driver never reuses a region on a
// pool memdev that no record names. It refuses the memdev and names the
// region. It records the region as FOREIGN and the failed grant as
// RELEASING, with the refusal as its Reason. The driver removes the record
// when the region is gone, at a start or at the next Prepare.
func TestPoolForeignRegion(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	k := v.f.Kernel()
	foreign := func() {
		t.Helper()
		d, _ := k.RootDecoder("mem0", kernel.RegionRAM)
		if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem0", Decoder: d, Type: kernel.RegionRAM}); err != nil {
			t.Fatal(err)
		}
	}
	destroy := func(name string) {
		t.Helper()
		if err := k.DestroyRegion(context.Background(), name); err != nil {
			t.Fatal(err)
		}
	}
	wantForeign := func(what string, n int) {
		t.Helper()
		r := v.records()
		if len(r.Regions) != n {
			t.Fatalf("%s: regions %+v", what, r.Regions)
		}
		if n == 1 {
			if reg := r.Regions[0]; reg.Name != "region0" || reg.State != state.RegionForeign || reg.Owner != state.OwnerForeign ||
				!slices.Equal(reg.Targets, []state.Serial{serialA}) {
				t.Fatalf("%s: region %+v", what, reg)
			}
		}
	}
	foreign()
	var reason string
	prev := v.e.afterCommit
	v.e.afterCommit = func() {
		prev()
		if g := v.records().Grant(state.GrantRef{Claim: "c1"}); g != nil && g.State == state.GrantReleasing {
			reason = g.Reason
		}
	}
	before := v.f.Commands()
	err := v.prepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
	const refusal = "memdev mem0 has region region0 that the driver did not create"
	if !errors.Is(err, errForeignRegion) || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("error %v", err)
	}
	if reason != refusal {
		t.Fatalf("reason of the refused grant %q", reason)
	}
	v.e.afterCommit = prev
	if cmds := v.f.CommandsSince(before); strings.Contains(cmds, "region0") {
		t.Fatalf("the foreign region was touched: %s", cmds)
	}
	if r := v.records(); len(r.Grants) > 0 || len(r.Memdevs) > 0 {
		t.Fatalf("records %+v", r)
	}
	wantForeign("refused", 1)
	v.restart()
	wantForeign("a start with the region", 1)
	destroy("region0")
	v.restart()
	wantForeign("a start without the region", 0)

	// The record goes at the next Prepare, which creates a region of the
	// same name.
	foreign()
	if err := v.prepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool)); !errors.Is(err, errForeignRegion) {
		t.Fatalf("error %v", err)
	}
	wantForeign("refused again", 1)
	destroy("region0")
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
	if reg := v.records().Region("region0"); reg == nil || !reg.Ours() || reg.State != state.RegionOwned {
		t.Fatalf("region %+v", reg)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("unprepared")
}

// TestPoolEndpointRetry checks that the driver tries the region creation
// once more when the memdev's endpoint port is not there yet.
func TestPoolEndpointRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newEnv(t)
		v.f.EndpointDelay = 60 * time.Millisecond
		v.f.Plug(fake.MemdevSpec{Serial: serialA})
		v.e.opts.Timeouts.ProbeGrace = time.Millisecond
		v.e.opts.Timeouts.RegionRetry = 200 * time.Millisecond
		v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
		v.mustUnprepare(poolDriver, "c1")
		v.clean("unprepared")
	})
}

// TestPoolReleaseBusy checks that a release fails and keeps the records
// when the memory cannot be offlined (EBUSY). The retry then releases.
func TestPoolReleaseBusy(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeNUMA, state.KindPool))
	snap, _ := v.f.Kernel().Observe(context.Background())
	blocks := snap.Region("region0").Range.Blocks(snap.BlockSize)
	v.f.FailWrite(blockState(blocks[0]), syscall.EBUSY)
	if err := v.unprepare(poolDriver, "c1"); err == nil {
		t.Fatal("a busy release succeeded")
	}
	if g := v.grant("c1", 0); g.State != state.GrantReleasing {
		t.Fatalf("grant %s", g.State)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("released at the retry")
}

// TestPoolLeftDeviceDaxID checks a new region whose daxN.0 device_dax takes
// by an id that another tool left. The driver records the device as found
// and uses it in mode dax.
func TestPoolLeftDeviceDaxID(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.SetDaxID(kernel.DriverDeviceDax, "dax0.0")
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool))
	if d := v.records().Region("region0").DaxDevice("dax0.0"); d.State != state.DaxDeviceDax {
		t.Fatalf("dax device %+v", d)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestPoolLeftDeviceDaxIDNuma is the mode numa case of the same situation.
// The driver switches the daxN.0 that it finds bound to device_dax to kmem
// (DEVICE_DAX -> UNBOUND -> KMEM_OFFLINE) and onlines it.
func TestPoolLeftDeviceDaxIDNuma(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.SetDaxID(kernel.DriverDeviceDax, "dax0.0")
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool))
	if d := v.records().Region("region0").DaxDevice("dax0.0"); d.State != state.DaxKmemOnline {
		t.Fatalf("dax device %+v", d)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestTimeoutDefaults checks that a timeout of 0 or less becomes the
// default.
func TestTimeoutDefaults(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		got := Timeouts{Memdev: d, Holder: d}.withDefaults()
		if got.Memdev != 30*time.Second || got.Holder != 10*time.Second || got.Rollback != time.Minute {
			t.Errorf("%v: %+v", d, got)
		}
	}
}

// TestFenceDeadline checks that the memory goes online anyway when a fence
// does not finish in time.
func TestFenceDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialA})
		v.e.opts.Timeouts.Fence = 20 * time.Millisecond
		// The fence holds the node and never finishes.
		v.e.opts.Fence = func(ctx context.Context, node int) {
			v.fenceMu.Lock()
			v.fenced = append(v.fenced, node)
			v.fenceMu.Unlock()
			<-ctx.Done()
		}
		logs := klogtest.Capture(t, 0)
		v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool))
		if !strings.Contains(logs(), "fencing NUMA node 2 did not finish in 20ms: its memory goes online anyway") {
			t.Fatalf("logs %s", logs())
		}
		v.mustUnprepare(poolDriver, "c")
	})
}

// TestPoolAddDevRetry checks that the driver tries a cxl create-region that
// fails with add_dev once more. It logs the retry with the claim and the DRA
// device of the preparation.
func TestPoolAddDevRetry(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.FailCommand("cxl create-region", fake.ErrAddDev)
	res := grantResult("c1", 0)
	res.Device = "pooled0"
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "c1", Driver: poolDriver, ClaimName: "ns/c1",
			State: state.PreparationPreparing, Results: []state.Result{res}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	logs := klogtest.Capture(t, 3)
	v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialA, state.ModeDax, state.KindPool))
	if out := logs(); !strings.Contains(out, "engine: claim ns/c1: device pooled0: ") || !strings.Contains(out, "retrying once in") {
		t.Fatalf("no retry line in\n%s", out)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("unprepared")
}

// TestPoolRollbackReturnsKept checks that a failed Prepare returns the
// grants that its rollback kept, together with the error. Here the claim's
// second grant finds a foreign region, and the rollback cannot disable the
// memdev of the first grant.
func TestPoolRollbackReturnsKept(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
		t.Fatal(err)
	}
	v.f.FailCommand("cxl disable-memdev", syscall.EBUSY)
	b := poolReq("c", 1, serialB, state.ModeDax, state.KindPool)
	kept, err := v.e.PrepareGrants(context.Background(), []GrantRequest{poolReq("c", 0, serialA, state.ModeDax, state.KindPool), b})
	if !errors.Is(err, errForeignRegion) {
		t.Fatalf("error %v", err)
	}
	if len(kept) != 1 || kept[0].Ref != (state.GrantRef{Claim: "c"}) || kept[0].State != state.GrantReleasing {
		t.Fatalf("kept %+v", kept)
	}
}

// TestPoolRollbackRevokesLend checks that the rollback of a Prepare of a
// companion claim revokes the NUMA node that a grant of an earlier Prepare
// lends. The lend is recorded before it happens, and the revoke comes
// before the memory goes offline. A grant whose revoke fails keeps its memory.
func TestPoolRollbackRevokesLend(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoke fails %v", fail), func(t *testing.T) { testPoolRollbackRevokesLend(t, fail) })
	}
}

func testPoolRollbackRevokesLend(t *testing.T, fail bool) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	companion := poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool)
	companion.Lend = &state.GrantLend{Lease: "0123abcd", Pod: state.PodRef{UID: "p1", Namespace: "ns", Name: "pod"}, Container: "ctr"}
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "c", Driver: poolDriver, ClaimName: "ns/c", Lease: "0123abcd",
			State: state.PreparationPreparing, Results: []state.Result{grantResult("c", 0), grantResult("c", 1)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{companion}); err != nil {
		t.Fatal(err)
	}
	node := state.NUMANodeOf(v.grant("c", 0).Got.NUMANode)
	if err := v.e.RecordLend(context.Background(), state.GrantRef{Claim: "c"}, node); err != nil {
		t.Fatal(err)
	}
	if l := v.grant("c", 0).Got.Lend; l == nil || state.NUMANodeOf(l.NUMANode) != node {
		t.Fatalf("lend %+v", l)
	}
	k := v.f.Kernel()
	region := string(v.grant("c", 0).Got.Region)
	var revoked []string
	v.e.opts.Revoke = func(_ context.Context, ref state.GrantRef, lend state.GrantLend) error {
		blocks, _ := k.RegionBlocks(region)
		online := len(blocks) > 0 && slices.ContainsFunc(blocks, func(b int) bool { return k.MemoryBlock(b).State == kernel.BlockOnline })
		revoked = append(revoked, fmt.Sprintf("%s %s node %d online %v", ref, lend.Lease, state.NUMANodeOf(lend.NUMANode), online))
		if fail {
			return errors.New("injected revoke error")
		}
		return nil
	}
	v.f.FailCommand("cxl create-region", errors.New("cxl region: cmd_create_region: failed"))
	kept, err := v.e.PrepareGrants(context.Background(), []GrantRequest{companion, poolReq("c", 1, serialB, state.ModeDax, state.KindPool)})
	if err == nil {
		t.Fatal("the Prepare did not fail")
	}
	if want := []string{fmt.Sprintf("c/0 0123abcd node %d online true", node)}; !slices.Equal(revoked, want) {
		t.Fatalf("revoked %q, want %q", revoked, want)
	}
	g := v.records().Grant(state.GrantRef{Claim: "c"})
	if !fail {
		if g != nil {
			t.Fatalf("the lent grant is not released: %+v", g)
		}
		return
	}
	// The other grant of the claim lends nothing, so the rollback released
	// it.
	if len(kept) != 1 || g == nil || kept[0].Ref != g.Ref || g.State != state.GrantRealised {
		t.Fatalf("kept %+v, grant %+v", kept, g)
	}
	blocks, _ := k.RegionBlocks(region)
	if len(blocks) == 0 || slices.ContainsFunc(blocks, func(b int) bool { return k.MemoryBlock(b).State != kernel.BlockOnline }) {
		t.Fatalf("the lent memory of %s is not online: blocks %v", region, blocks)
	}
}

// TestPoolRegionLeftDisabledIsSetUpAgain checks that a region that a
// release left disabled, because its cxl destroy-region failed, is enabled
// and set up again for the next grant of its memdev. The Prepare of another
// claim of the shared device succeeds, and the retry of the release leaves
// the region to that claim.
func TestPoolRegionLeftDisabledIsSetUpAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialC})
		v.configure(func(o *Options) { o.Timeouts.Settle = 300 * time.Millisecond })
		v.mustPrepare(poolDriver, "c1", poolReq("c1", 0, serialC, state.ModeDax, state.KindPoolShared))
		v.f.FailCommand("cxl destroy-region", errors.New("cxl region: cmd_destroy_region: failed"))
		if err := v.unprepare(poolDriver, "c1"); err == nil {
			t.Fatal("the release succeeded")
		}
		v.check("release failed")
		v.mustPrepare(poolDriver, "c2", poolReq("c2", 0, serialC, state.ModeDax, state.KindPoolShared))
		v.mustUnprepare(poolDriver, "c1")
		if g := v.grant("c2", 0); v.f.DaxDriver(g.Got.Dax) != "device_dax" {
			t.Fatalf("dax device %s of c2: driver %q", g.Got.Dax, v.f.DaxDriver(g.Got.Dax))
		}
		v.mustUnprepare(poolDriver, "c2")
		v.clean("unprepared")
	})
}

// The start kept the REALISED numa grant of a pool companion claim that a
// process stop cut, and another tool offlined the memory of the Whole device
// before the Prepare again. The grant must not verify then: the Prepare
// onlines the memory again before it returns the NUMA node.
func TestPoolCutCompanionRealisedOfflined(t *testing.T) {
	companion := func() GrantRequest {
		req := poolReq("comp", 0, serialA, state.ModeNUMA, state.KindPool)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		return req
	}
	ref := state.GrantRef{Claim: "comp"}
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.e.afterCommit = func() {
		if g := v.records().Grant(ref); g != nil && g.State == state.GrantRealised {
			panic(fake.ErrCut)
		}
	}
	if !v.cut(func() { _ = v.prepare(poolDriver, "comp", companion()) }) {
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
	if err != nil || len(blocks) == 0 {
		t.Fatal(blocks, err)
	}
	v.mustPrepare(poolDriver, "comp", companion())
	for _, b := range blocks {
		if st := k.MemoryBlock(b).State; st != kernel.BlockOnline {
			t.Fatalf("block %d of %s is %v", b, g.Got.Dax, st)
		}
	}
	v.mustUnprepare(poolDriver, "comp")
	v.clean("unprepared")
}

// Another tool unbound the device of a realised pool dax grant from
// device_dax before the Prepare again, which a kept claim and the kubelet's
// retry of a prepared claim reach. The sysfs numbers of the device stay, but
// /dev/daxN.M does not open without the driver, so the grant must not
// verify: the Prepare binds device_dax again.
func TestPoolDaxUnboundIsBoundAgain(t *testing.T) {
	req := func() GrantRequest { return poolReq("c1", 0, serialA, state.ModeDax, state.KindPool) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c1", req())
	g := v.grant("c1", 0)
	if g.State != state.GrantRealised || g.Got.Dax == "" {
		t.Fatalf("grant %+v", g)
	}
	if err := v.f.Kernel().UnbindDax(context.Background(), g.Got.Dax); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req()}); err != nil {
		t.Fatal(err)
	}
	if d := v.f.DaxDriver(g.Got.Dax); d != kernel.DriverDeviceDax {
		t.Fatalf("%s is bound to %q", g.Got.Dax, d)
	}
	v.mustUnprepare(poolDriver, "c1")
	v.clean("unprepared")
}

// The lend of a companion grant, with its NUMA node, stays on the grant when
// the kubelet's retry prepares the claim again, also when the retry realises
// the grant again because another tool offlined its memory. A later rollback
// revokes the node by it.
func TestPoolRepeatedPrepareKeepsLend(t *testing.T) {
	companion := func() GrantRequest {
		req := poolReq("comp", 0, serialA, state.ModeNUMA, state.KindPool)
		req.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
		return req
	}
	ref := state.GrantRef{Claim: "comp"}
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "comp", companion())
	node := state.NUMANodeOf(v.grant("comp", 0).Got.NUMANode)
	if err := v.e.RecordLend(context.Background(), ref, node); err != nil {
		t.Fatal(err)
	}
	prepareAgain := func() {
		t.Helper()
		if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{companion()}); err != nil {
			t.Fatal(err)
		}
	}
	wantLend := func(what string) {
		t.Helper()
		v.check(what)
		g := v.grant("comp", 0)
		if g.Got.Lend == nil || state.NUMANodeOf(g.Got.Lend.NUMANode) != node || state.NUMANodeOf(g.Intent.Lend.NUMANode) != node {
			t.Fatalf("%s: lend %+v, intent %+v, want node %d", what, g.Got.Lend, g.Intent.Lend, node)
		}
	}
	prepareAgain()
	wantLend("prepared again")

	k := v.f.Kernel()
	bs, _ := k.BlockSize()
	blocks, err := k.DaxDeviceBlocks(v.grant("comp", 0).Got.Dax, bs)
	if err == nil {
		err = k.OfflineBlocks(blocks)
	}
	if err != nil || len(blocks) == 0 {
		t.Fatal(blocks, err)
	}
	prepareAgain()
	wantLend("realised again")
	v.mustUnprepare(poolDriver, "comp")
	v.clean("unprepared")
}

// Another tool unbound the Whole device of a realised pool numa grant from
// kmem, with its memory offline first. The grant does not verify, and the
// Prepare binds kmem again and onlines the memory, instead of failing on
// every retry because the device has no memory blocks.
func TestPoolNumaUnboundIsBoundAgain(t *testing.T) {
	req := func() GrantRequest { return poolReq("n1", 0, serialA, state.ModeNUMA, state.KindPool) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "n1", req())
	g := v.grant("n1", 0)
	k := v.f.Kernel()
	bs, _ := k.BlockSize()
	blocks, err := k.DaxDeviceBlocks(g.Got.Dax, bs)
	if err == nil {
		err = k.OfflineBlocks(blocks)
	}
	if err != nil || len(blocks) == 0 {
		t.Fatal(blocks, err)
	}
	if err := k.UnbindDax(context.Background(), g.Got.Dax); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req()}); err != nil {
		t.Fatal(err)
	}
	g = v.grant("n1", 0)
	if d := v.f.DaxDriver(g.Got.Dax); d != kernel.DriverKmem || g.State != state.GrantRealised {
		t.Fatalf("grant %+v, %s is bound to %q", g, g.Got.Dax, d)
	}
	v.check("bound again")
	v.mustUnprepare(poolDriver, "n1")
	v.clean("unprepared")
}

// Another tool bound the device of a realised pool dax grant to kmem. The
// engine does not take a device that another tool uses: the Prepare fails
// and the device stays as it is.
func TestPoolDaxForeignDriverIsRefused(t *testing.T) {
	req := func() GrantRequest { return poolReq("f1", 0, serialA, state.ModeDax, state.KindPool) }
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "f1", req())
	dax := v.grant("f1", 0).Got.Dax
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

// TestPrepareAfterNewAllocation checks a Prepare of a claim that was allocated
// anew on another memdev while the grant of a cut Prepare is still recorded.
// The Prepare fails and releases the old grant, and the next one succeeds.
func TestPrepareAfterNewAllocation(t *testing.T) {
	for _, s := range []state.GrantState{state.GrantRealising, state.GrantRealised} {
		v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB, HostBridge: 24})
		ref := state.GrantRef{Claim: "c"}
		v.e.afterCommit = func() {
			if g := v.records().Grant(ref); g != nil && g.State == s {
				panic(fake.ErrCut)
			}
		}
		if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)) }) {
			t.Fatal("not cut")
		}
		v.startEngine()
		anew := poolReq("c", 0, serialB, state.ModeDax, state.KindPool)
		if err := v.prepare(poolDriver, "c", anew); err == nil || !strings.Contains(err.Error(), "grant c/0 is still of memdev 0xa1, not of memdev 0xb1") {
			t.Fatalf("%s: Prepare: %v", s, err)
		}
		if r := v.records(); r.Grant(ref) != nil || r.Memdev(serialA) != nil || r.Memdev(serialB) != nil {
			t.Fatalf("%s: left grant %+v, memdevs %+v", s, r.Grant(ref), r.Memdevs)
		}
		v.mustPrepare(poolDriver, "c", anew)
		v.check("prepared on the new memdev")
		v.mustUnprepare(poolDriver, "c")
		v.clean("unprepared")
	}
}
