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

	"golang.org/x/sys/unix"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestRecoverPreparedVerifies checks the rows of the recovery table. A
// PREPARED claim whose grants verify stays as it is.
func TestRecoverPreparedVerifies(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "n", poolReq("n", 0, serialA, state.ModeNUMA, state.KindPool))
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	before := v.f.Commands()
	out := v.restart()
	if len(out.Released)+len(out.Kept)+len(out.Unrestored) > 0 || v.f.CommandsSince(before) != "" {
		t.Fatalf("recovered %+v, commands %q", out, v.f.CommandsSince(before))
	}
	// The node mount is mounted again when it is gone, as in a new mount
	// namespace.
	direct := v.mount("w", 0).Path
	if err := v.f.Kernel().Unmount(direct); err != nil {
		t.Fatal(err)
	}
	if out := v.restart(); len(out.Unrestored) > 0 {
		t.Fatalf("recovered %+v", out)
	}
	if mi, _ := v.f.Kernel().Mounted(direct); mi == nil {
		t.Fatal("not mounted again")
	}
	v.check("mounted again")
	v.mustUnprepare(poolDriver, "w")
	v.mustUnprepare(poolDriver, "n")
}

// TestRecoverUnrestoredOfTwo checks a claim with grants on two persistent
// memdevs whose block devices are other devices now. The start records the
// first memdev's grant as REALISED_UNRESTORED and the preparation as
// PREPARED_UNRESTORED. It then records the other grant, and the preparation
// stays PREPARED_UNRESTORED.
func TestRecoverUnrestoredOfTwo(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialQ, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.formatPmem("mem1", "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""),
		fsReq(poolReq("w", 1, serialQ, state.ModeFS, state.KindPoolPersistent), false, ""))
	for i := range 2 {
		g := v.grant("w", i)
		if err := v.f.Kernel().Unmount(v.mount("w", i).Path); err != nil {
			t.Fatal(err)
		}
		v.f.RenamePmem(string(g.Got.Region), fmt.Sprintf("pmem%d", 3+i), fmt.Sprintf("259:%d", 9+i))
	}
	both := []state.GrantRef{{Claim: "w"}, {Claim: "w", Result: 1}}
	if out := v.restart(); !slices.Equal(out.Unrestored, both) {
		t.Fatalf("recovered %+v", out)
	}
	wantPreparation(t, v, poolDriver, "w", state.PreparationUnrestored)
	v.mustUnprepare(poolDriver, "w")
	v.clean("unprepared")
}

// TestRecoverCutUnprepare checks a PREPARED claim that a stop cut in its
// Unprepare. The grant is RELEASING at the start. The start releases nothing,
// and the kubelet's Unprepare retry finishes the release.
func TestRecoverCutUnprepare(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool))
	v.cutAfter(1)
	if !v.cut(func() { _ = v.unprepare(poolDriver, "c") }) {
		t.Fatal("not cut")
	}
	out := v.restart()
	if len(out.Released)+len(out.Kept) > 0 {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("c", 0); g.State != state.GrantReleasing {
		t.Fatalf("grant %s", g.State)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverCutPrepare checks a PREPARING claim that a stop cut after the
// driver made its region. The start releases the claim and leaves no region.
// The preparation stays PREPARING with its results for the kubelet's retry,
// which prepares the claim anew.
func TestRecoverCutPrepare(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.After("cxl create-region", func() { panic(fake.ErrCut) })
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	v.f.After("cxl create-region", func() {})
	logs := klogtest.Capture(t, 3)
	out := v.restart()
	if !slices.Equal(out.Released, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	for _, want := range []string{
		"engine: claim ns/c (c), whose Prepare did not finish: releasing devices 0xa1",
		"engine: claim ns/c (c): released, its Prepare again prepares its devices anew",
	} {
		if !strings.Contains(logs(), want) {
			t.Errorf("no %q in\n%s", want, logs())
		}
	}
	if p := v.records().Preparation(poolDriver, "c"); p == nil || p.State != state.PreparationPreparing || len(p.Results) != 1 {
		t.Fatalf("preparation %+v", p)
	}
	if rs := v.f.Kernel().Regions("mem0"); len(rs) != 0 {
		t.Fatalf("regions %v left at the start", rs)
	}
	v.check("recovered")
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool))
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverCutRollback checks a process stop inside a rollback. The start
// releases the grant that the rollback left RELEASING. The preparation stays
// PREPARING for the kubelet's retry.
func TestRecoverCutRollback(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialA})
	v.formatPmem("mem0", "ext4")
	v.f.FailCommand("cxl create-region", nil, errors.New("cxl region: cmd_create_region: failed"))
	ref := state.GrantRef{Claim: "c"}
	v.e.afterCommit = func() {
		if g := v.records().Grant(ref); g != nil && g.State == state.GrantReleasing {
			panic(fake.ErrCut)
		}
	}
	reqs := []GrantRequest{fsGrant("c", true, ""), poolReq("c", 1, serialA, state.ModeDax, state.KindPool)}
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", reqs...) }) {
		t.Fatal("not cut")
	}
	out := v.restart()
	if !slices.Contains(out.Released, ref) || v.records().Grant(ref) != nil {
		t.Fatalf("recovered %+v, grant %+v", out, v.records().Grant(ref))
	}
	if p := v.records().Preparation(poolDriver, "c"); p == nil || p.State != state.PreparationPreparing {
		t.Fatalf("preparation %+v", p)
	}
	if rs := v.f.Kernel().Regions("mem0"); len(rs) > 0 {
		t.Fatalf("regions %v left", rs)
	}
	v.mustPrepare(poolDriver, "c", reqs...)
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverClaimKeptInPart checks that the keep decision for a cut claim is
// per memdev. A claim has grants on two memdevs. The start keeps the grant
// whose region lies below a region of another memdev and releases the other
// grant, and the preparation becomes KEPT. A repeated Prepare realises the
// released part anew and reuses the kept region.
func TestRecoverClaimKeptInPart(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB}, fake.MemdevSpec{Serial: serialC, HostBridge: 24})
	free := poolReq("c", 0, serialC, state.ModeDax, state.KindPool)
	below := poolReq("c", 1, serialA, state.ModeDax, state.KindPool)
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "c", Driver: poolDriver, ClaimName: "ns/c",
			State: state.PreparationPreparing, Results: []state.Result{grantResult("c", 0), grantResult("c", 1)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{free}); err != nil {
		t.Fatal(err)
	}
	// The stop cuts the Prepare after the driver made the second
	// region.
	v.cutAfter(4)
	if !v.cut(func() { _, _ = v.e.PrepareGrants(context.Background(), []GrantRequest{below}) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	above, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM})
	if err != nil {
		t.Fatal(err)
	}
	kept := k.Regions("mem0")
	logs := klogtest.Capture(t, 3)
	out := v.restart()
	if !slices.Equal(out.Released, []state.GrantRef{{Claim: "c"}}) || !slices.Equal(out.Kept, []state.GrantRef{{Claim: "c", Result: 1}}) {
		t.Fatalf("recovered %+v", out)
	}
	lines := logs()
	for _, want := range []string{
		"claim ns/c (c), whose Prepare did not finish: releasing devices 0xc1\n",
		"claim ns/c (c): not releasing its devices at start: " + above + " lie above their regions",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("no %q in\n%s", want, lines)
		}
	}
	if strings.Contains(lines, "released, its Prepare again") {
		t.Errorf("the claim is released whole:\n%s", lines)
	}
	if p := v.records().Preparation(poolDriver, "c"); p.State != state.PreparationKept {
		t.Fatalf("preparation %s", p.State)
	}
	if g := v.grant("c", 1); g.State != state.GrantJournaled || len(kept) != 1 || g.Intent.Region != state.RegionRef(kept[0]) {
		t.Fatalf("grant %+v, kept %v", g, kept)
	}
	if rs := k.Regions("mem2"); len(rs) > 0 {
		t.Fatalf("the released part has %v", rs)
	}
	v.mustPrepare(poolDriver, "c", free, below)
	if g := v.grant("c", 1); g.Got.Region != state.RegionRef(kept[0]) {
		t.Fatalf("the kept region %v is not reused: %+v", kept, g)
	}
	if rs := k.Regions("mem2"); len(rs) != 1 || v.grant("c", 0).Got.Region != state.RegionRef(rs[0]) {
		t.Fatalf("the released part is not realised anew: %v", rs)
	}
	if err := k.DestroyRegion(context.Background(), above); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverKeptReleasedInPart checks a KEPT claim whose two regions lie
// below regions of other memdevs. A later start releases the grant whose
// region has nothing above it any more and keeps the other grant. The next
// start releases that grant too and removes the preparation.
func TestRecoverKeptReleasedInPart(t *testing.T) {
	const serialD = 0xd1
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB},
		fake.MemdevSpec{Serial: serialC, HostBridge: 24}, fake.MemdevSpec{Serial: serialD, HostBridge: 24})
	first := poolReq("c", 0, serialA, state.ModeDax, state.KindPool)
	second := poolReq("c", 1, serialC, state.ModeDax, state.KindPool)
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "c", Driver: poolDriver, ClaimName: "ns/c",
			State: state.PreparationPreparing, Results: []state.Result{grantResult("c", 0), grantResult("c", 1)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{first}); err != nil {
		t.Fatal(err)
	}
	// The stop cuts the Prepare after the driver made the second
	// region.
	v.cutAfter(4)
	if !v.cut(func() { _, _ = v.e.PrepareGrants(context.Background(), []GrantRequest{second}) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	var above []string
	for _, mem := range []string{"mem1", "mem3"} {
		d, _ := k.RootDecoder(mem, kernel.RegionRAM)
		reg, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: mem, Decoder: d, Type: kernel.RegionRAM})
		if err != nil {
			t.Fatal(err)
		}
		above = append(above, reg)
	}
	both := []state.GrantRef{{Claim: "c"}, {Claim: "c", Result: 1}}
	if out := v.restart(); !slices.Equal(out.Kept, both) || len(out.Released) > 0 {
		t.Fatalf("recovered %+v", out)
	}
	for i, want := range []struct {
		released []state.GrantRef
		results  int
	}{{both[1:], 1}, {both[:1], 0}} {
		if err := k.DestroyRegion(context.Background(), above[1-i]); err != nil {
			t.Fatal(err)
		}
		if out := v.restart(); !slices.Equal(out.Released, want.released) {
			t.Fatalf("start %d: recovered %+v", i, out)
		}
		p := v.records().Preparation(poolDriver, "c")
		if want.results == 0 && p != nil || want.results > 0 && (p == nil || p.State != state.PreparationKept || len(p.Results) != want.results) {
			t.Fatalf("start %d: preparation %+v", i, p)
		}
	}
	v.clean("released")
}

// TestRecoverCutPrepareBelow checks that the start keeps (KEPT) a cut pool
// Prepare whose region lies below a region of another memdev. Its Unprepare
// releases it.
func TestRecoverCutPrepareBelow(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	v.cutAfter(4)
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
		t.Fatal(err)
	}
	out := v.restart()
	if !slices.Equal(out.Kept, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	if p := v.records().Preparation(poolDriver, "c"); p.State != state.PreparationKept {
		t.Fatalf("preparation %s", p.State)
	}
	if g := v.grant("c", 0); g.State != state.GrantJournaled {
		t.Fatalf("grant %s", g.State)
	}
	v.mustUnprepare(poolDriver, "c")
	if r := v.records(); len(r.Grants)+len(r.Regions) > 0 {
		t.Fatalf("records %+v", r)
	}
}

// TestRecoverRealisedBelow checks a Prepare that a stop cut after its pool
// grant was REALISED, below a newer region of another memdev. The recovery
// keeps the grant and its region as they are (OWNED, set up) for a repeated
// Prepare, which reuses them.
func TestRecoverRealisedBelow(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	req := poolReq("c", 0, serialA, state.ModeDax, state.KindPool)
	v.beforePrepared = func() { panic(fake.ErrCut) }
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", req) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
		t.Fatal(err)
	}
	out := v.restart()
	if !slices.Equal(out.Kept, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	g := v.grant("c", 0)
	if reg := v.records().Region(g.Got.Region); g.State != state.GrantRealised || reg == nil || reg.State != state.RegionOwned || !reg.SetUp {
		t.Fatalf("grant %s, region %+v", g.State, reg)
	}
	v.check("recovered")
	v.mustPrepare(poolDriver, "c", req)
	if reg := v.records().Region(v.grant("c", 0).Got.Region); reg.State != state.RegionOwned || !reg.SetUp {
		t.Fatalf("prepared again: region %+v", reg)
	}
	v.mustUnprepare(poolDriver, "c")
	if r := v.records(); len(r.Grants)+len(r.Regions) > 0 {
		t.Fatalf("records %+v", r)
	}
}

// TestRecoverRealisedBlockBelowBlockDeviceChanged checks a Prepare of mode
// block that a stop cut after its pool grant was REALISED, below a newer
// region of another memdev. The recovery keeps the grant for a repeated
// Prepare. The repeated Prepare does not reuse the grant when the region's
// block device is another device now, because the grant has no node mount that
// could tell.
func TestRecoverRealisedBlockBelowBlockDeviceChanged(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialA})
	req := poolReq("c", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
	v.beforePrepared = func() { panic(fake.ErrCut) }
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", req) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
		t.Fatal(err)
	}
	if out := v.restart(); !slices.Equal(out.Kept, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("c", 0); g.State != state.GrantRealised || g.Got.BlockDevice == nil {
		t.Fatalf("grant %+v", g)
	}
	dev := v.f.RenamePmem("region0", "pmem3", "259:9")
	v.mustPrepare(poolDriver, "c", req)
	if bd := v.grant("c", 0).Got.BlockDevice; bd == nil || bd.Name != dev || bd.Dev.Major != 259 || bd.Dev.Minor != 9 {
		t.Fatalf("the Prepare again returned the block device %+v, not %s (259:9)", bd, dev)
	}
	v.check("prepared again")
	v.mustUnprepare(poolDriver, "c")
	if r := v.records(); len(r.Grants)+len(r.Regions) > 0 {
		t.Fatalf("records %+v", r)
	}
}

// TestRecoverRealisedOfPreparing checks a PREPARING claim with a REALISED
// grant, cut before the claim was PREPARED. The start releases the claim. It
// keeps a companion claim of mode numa.
func TestRecoverRealisedOfPreparing(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialC, HostBridge: 24})
	if _, err := v.e.PrepareGrants(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	companion := poolReq("comp", 0, serialC, state.ModeNUMA, state.KindPool)
	companion.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	for _, c := range []struct {
		uid string
		req GrantRequest
	}{{"plain", poolReq("plain", 0, serialA, state.ModeNUMA, state.KindPool)}, {"comp", companion}} {
		if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
			doc.Preparations = append(doc.Preparations, state.Preparation{UID: c.uid, Driver: poolDriver,
				State: state.PreparationPreparing, Results: []state.Result{grantResult(c.uid, 0)}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{c.req}); err != nil {
			t.Fatal(err)
		}
	}
	out := v.restart()
	if !slices.Equal(out.Released, []state.GrantRef{{Claim: "plain"}}) {
		t.Fatalf("recovered %+v", out)
	}
	v.mustKeepCut("comp")
	if g := v.grant("comp", 0); g.State != state.GrantRealised {
		t.Fatalf("companion %s", g.State)
	}
	v.mustUnprepare(poolDriver, "comp")
	v.mustUnprepare(poolDriver, "plain")
	v.clean("unprepared")
}

// TestRecoverUnpreparing checks an UNPREPARING claim at the start. The start
// does nothing and does not remount. The Unprepare retry finishes the release.
func TestRecoverUnpreparing(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	v.cutAfter(1)
	if !v.cut(func() { _ = v.unprepare(poolDriver, "w") }) {
		t.Fatal("not cut")
	}
	direct := v.mount("w", 0).Path
	if err := v.f.Kernel().Unmount(direct); err != nil {
		t.Fatal(err)
	}
	if p := v.records().Preparation(poolDriver, "w"); p.State != state.PreparationUnpreparing {
		t.Fatalf("preparation %s", p.State)
	}
	before := v.f.MountCalls("")
	v.restart()
	if after := v.f.MountCalls(""); len(after) != len(before) {
		t.Fatalf("mount calls at the start %v", after[len(before):])
	}
	v.mustUnprepare(poolDriver, "w")
	v.clean("unprepared")
}

// TestRecoverStale checks a claim that was prepared in another boot. The store
// marks it PREPARED_STALE, and the start releases nothing. Its Unprepare
// disables the pool memdev. A repeated Prepare of another claim prepares it
// anew.
func TestRecoverStale(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	v.mustPrepare(poolDriver, "a", poolReq("a", 0, serialA, state.ModeDax, state.KindPool))
	v.mustPrepare(poolDriver, "b", poolReq("b", 0, serialB, state.ModeNUMA, state.KindPool))
	v.f.Reboot()
	before := v.f.Commands()
	out := v.restart()
	if len(out.Released)+len(out.Kept) > 0 || v.f.CommandsSince(before) != "" {
		t.Fatalf("recovered %+v, commands %q", out, v.f.CommandsSince(before))
	}
	for _, uid := range []string{"a", "b"} {
		if p := v.records().Preparation(poolDriver, uid); p.State != state.PreparationStale {
			t.Fatalf("preparation %s %s", uid, p.State)
		}
	}
	v.check("stale")
	v.mustUnprepare(poolDriver, "a")
	if !strings.Contains(v.f.CommandsSince(before), "disable-memdev mem0") {
		t.Fatalf("commands %q", v.f.CommandsSince(before))
	}
	v.mustPrepare(poolDriver, "b", poolReq("b", 0, serialB, state.ModeNUMA, state.KindPool))
	if g := v.grant("b", 0); g.State != state.GrantRealised || g.Got.Region == "" {
		t.Fatalf("prepared anew %+v", g)
	}
	v.mustUnprepare(poolDriver, "b")
	v.clean("unprepared")
}

// TestRecoverKept checks a local claim whose rollback finds a region of
// another memdev above its region. The rollback keeps the region (KEPT). A
// repeated Prepare reuses it, and an Unprepare destroys it.
func TestRecoverKept(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB})
	v.f.After("cxl create-region", func() {
		v.f.After("cxl create-region", func() {})
		k := v.f.Kernel()
		d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
		if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
			t.Error(err)
		}
	})
	v.f.FailWrite("bus/dax/devices/dax0.0/size", syscall.EBUSY)
	if err := v.prepare(localDriver, "k", localReq("k", 0, serialL, state.ModeDax, state.KindLocal, 256*mib)); err == nil {
		t.Fatal("the Prepare succeeded")
	}
	if p := v.records().Preparation(localDriver, "k"); p == nil || p.State != state.PreparationKept {
		t.Fatalf("preparation %+v", p)
	}
	if reg := v.records().Region("region0"); reg == nil || reg.State != state.RegionKept {
		t.Fatalf("region %+v", reg)
	}
	v.mustPrepare(localDriver, "k", localReq("k", 0, serialL, state.ModeDax, state.KindLocal, 256*mib))
	if g := v.grant("k", 0); g.Got.Region != "region0" {
		t.Fatalf("grant %+v", g.Got)
	}
	v.mustUnprepare(localDriver, "k")
	if reg := v.records().Region("region0"); reg != nil {
		t.Fatalf("region %+v", reg)
	}
}

// TestRecoverMemdevGone checks a memdev that is absent at the start. The start
// keeps its records (GONE) for the kubelet's Unprepare, which deletes its
// hollow region. The same holds for the records of a cut Prepare.
func TestRecoverMemdevGone(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool))
	v.f.CutAfter("cxl create-region")
	if !v.cut(func() {
		_ = v.prepare(poolDriver, "cut", poolReq("cut", 0, serialB, state.ModeDax, state.KindPool))
	}) {
		t.Fatal("not cut")
	}
	v.f.Unplug(serialA)
	v.f.Unplug(serialB)
	out := v.restart()
	if !slices.Equal(out.Absent, []state.GrantRef{{Claim: "cut"}}) || len(out.Released) > 0 {
		t.Fatalf("recovered %+v", out)
	}
	for _, serial := range []uint64{serialA, serialB} {
		if m := v.records().Memdev(state.Serial(serial)); m == nil || m.State != state.MemdevGone || len(m.Grants) != 1 {
			t.Fatalf("memdev %+v", m)
		}
	}
	if p := v.records().Preparation(poolDriver, "cut"); p == nil || p.State != state.PreparationPreparing {
		t.Fatalf("preparation %+v", p)
	}
	v.mustUnprepare(poolDriver, "c")
	v.mustUnprepare(poolDriver, "cut")
	v.clean("unprepared")
}

// TestRecoverMemdevBack checks that the records of a memdev that is back at a
// later start become ACTIVE again.
func TestRecoverMemdevBack(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool))
	v.f.Unplug(serialA)
	v.restart()
	if m := v.records().Memdev(serialA); m.State != state.MemdevGone {
		t.Fatalf("memdev %+v", m)
	}
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	v.restart()
	if m := v.records().Memdev(serialA); m.State != state.MemdevActive {
		t.Fatalf("memdev %+v", m)
	}
	v.mustUnprepare(poolDriver, "c")
}

// TestRecoverHollowNoted checks a noted region that a cut cxl create-region
// left hollow. The start makes it HOLLOW_OWNED and deletes it, because its
// memory is offline.
func TestRecoverHollowNoted(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.CutBefore("cxl create-region")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	reg := v.records().Regions[0]
	if reg.State != state.RegionNoted {
		t.Fatalf("region %+v", reg)
	}
	if name := v.f.HollowRegion("decoder0.0", 256*mib); name != reg.NotedName {
		t.Fatalf("hollow %s, noted %s", name, reg.NotedName)
	}
	v.restart()
	finish(t, v, "recovered")
	if strings.Contains(v.f.Commands(), "create-region") || !strings.Contains(v.f.Commands(), "delete_region") {
		t.Fatalf("commands %s", v.f.Commands())
	}
}

// TestRecoverBind checks that a start binds the lease bind of a realised
// companion grant again when the bind is gone. It does not bind again when a
// cut Unprepare of the claim stopped before it released the grants.
func TestRecoverBind(t *testing.T) {
	for _, unpreparing := range []bool{false, true} {
		t.Run(fmt.Sprintf("unpreparing=%v", unpreparing), func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			req := fsGrant("c", true, "")
			req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
			v.mustPrepare(poolDriver, "c", req)
			if unpreparing {
				if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
					p := doc.Preparation(poolDriver, "c")
					return fsm.Apply(&state.PreparationTable, &p.State, state.PreparationUnpreparing, state.TriggerUnprepare)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := v.f.Kernel().Unmount(req.BindTarget); err != nil {
				t.Fatal(err)
			}
			v.restart()
			if mi, _ := v.f.Kernel().Mounted(req.BindTarget); (mi != nil) == unpreparing {
				t.Fatalf("bound again %v", mi != nil)
			}
			v.check("restarted")
			v.mustUnprepare(poolDriver, "c")
			v.clean("unprepared")
		})
	}
}

// TestRecoverBindNotRestored checks a start that cannot bind the lease bind
// of a realised companion grant again. Another mount is at the target, or
// the new bind does not verify. The companion has no filesystem then, so the
// grant becomes REALISED_UNRESTORED and its preparation PREPARED_UNRESTORED,
// with the reason. The start leaves the other mount alone. A repeated Prepare
// fails with the same reason while the fault is there, and the grant stays
// unrestored. When the fault is gone, a repeated Prepare binds the lease bind
// again.
func TestRecoverBindNotRestored(t *testing.T) {
	for _, c := range []struct {
		name, why string
		// fault keeps the start from binding the lease bind again, and mend
		// undoes the fault after the start.
		fault, mend func(t *testing.T, v *env, target string)
	}{
		{"foreign mount", "is a tmpfs mount of tmpfs", func(t *testing.T, v *env, target string) {
			if err := v.f.Kernel().Mount("tmpfs", target, "tmpfs", 0, ""); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, v *env, target string) {
			if mi, _ := v.f.Kernel().Mounted(target); mi == nil || mi.FSType != "tmpfs" {
				t.Fatalf("the foreign mount is %+v", mi)
			}
			if err := v.f.Kernel().Unmount(target); err != nil {
				t.Fatal(err)
			}
		}},
		{"bind fails", "is not a read-only nosuid nodev ext4 mount", func(t *testing.T, v *env, target string) {
			v.f.SetBind("", []string{"rw"})
		}, func(t *testing.T, v *env, target string) {
			if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
				t.Fatalf("the bind that did not verify is %+v", mi)
			}
			v.f.SetBind("", nil)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			req := fsGrant("c", true, "")
			req.BindTarget = filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
			v.mustPrepare(poolDriver, "c", req)
			if err := v.f.Kernel().Unmount(req.BindTarget); err != nil {
				t.Fatal(err)
			}
			c.fault(t, v, req.BindTarget)
			logs := klogtest.Capture(t, 3)
			out := v.restart()
			ref := state.GrantRef{Claim: "c"}
			if !slices.Equal(out.Unrestored, []state.GrantRef{ref}) || out.Why[ref] == nil || !strings.Contains(out.Why[ref].Error(), c.why) {
				t.Fatalf("recovered %+v, want the reason %q", out, c.why)
			}
			wantLog(t, logs(), "engine: claim ns/c: grant c/0: not binding "+req.BindTarget+" again: ")
			wantPreparation(t, v, poolDriver, "c", state.PreparationUnrestored)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err == nil || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("Prepare again with the fault: %v, want the reason %q", err, c.why)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored {
				t.Fatalf("grant %s after the failed Prepare, want it unrestored", g.State)
			}
			v.check("not restored")
			c.mend(t, v, req.BindTarget)
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err != nil {
				t.Fatalf("Prepare again: %v", err)
			}
			if g := v.grant("c", 0); g.State != state.GrantRealised {
				t.Fatalf("grant %s", g.State)
			}
			v.mustBeMounted("bound again", req.BindTarget)
			v.check("restored")
			v.mustUnprepare(poolDriver, "c")
			v.clean("unprepared")
		})
	}
}

// TestRecoverFsRegionGone checks a prepared claim of mode fs whose region
// record the start drops, together with the record of its node mount. Either
// its memdev is gone and the start deletes the hollow region, or its region
// is gone. The grant becomes REALISED_UNRESTORED and its preparation
// PREPARED_UNRESTORED, with the reason, so the claim has no CDI device. The
// start unmounts the node mount of the region. A later start gives the reason
// again. A repeated Prepare fails, and the Unprepare releases the claim.
func TestRecoverFsRegionGone(t *testing.T) {
	for _, c := range []struct {
		name string
		// gone takes the region away while the process is stopped.
		gone func(t *testing.T, v *env, region, mnt string)
	}{
		{"memdev gone", func(t *testing.T, v *env, region, mnt string) {
			v.f.Unplug(serialP)
		}},
		{"region gone", func(t *testing.T, v *env, region, mnt string) {
			k := v.f.Kernel()
			if err := k.Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			if err := k.DestroyRegion(context.Background(), region); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			req := fsGrant("c", true, "")
			v.mustPrepare(poolDriver, "c", req)
			mnt := v.mount("c", 0).Path
			c.gone(t, v, string(v.grant("c", 0).Got.Region), mnt)
			out := v.restart()
			ref := state.GrantRef{Claim: "c"}
			if why := out.Why[ref]; !slices.Equal(out.Unrestored, []state.GrantRef{ref}) || why == nil ||
				!strings.Contains(why.Error(), "the region of its node mount is gone") {
				t.Fatalf("recovered %+v", out)
			}
			wantPreparation(t, v, poolDriver, "c", state.PreparationUnrestored)
			if mi, _ := v.f.Kernel().Mounted(mnt); mi != nil {
				t.Fatalf("%s is still mounted: %+v", mnt, mi)
			}
			out = v.restart()
			if why := out.Why[ref]; len(out.Unrestored) != 0 || why == nil || !strings.Contains(why.Error(), "the region of its node mount is gone") {
				t.Fatalf("recovered again %+v", out)
			}
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{req}); err == nil || !strings.Contains(err.Error(), "has no region") {
				t.Fatalf("Prepare again: %v", err)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored {
				t.Fatalf("grant %s", g.State)
			}
			v.mustUnprepare(poolDriver, "c")
			v.clean("unprepared")
		})
	}
}

// TestRecoverRegionGone checks prepared claims of volatile memory whose region
// record the start drops. Either another tool destroyed the region, or the
// memdev is gone and the start deletes the hollow region. The grant becomes
// REALISED_UNRESTORED and its preparation PREPARED_UNRESTORED, with the reason,
// for a slice and for a whole device. A later start gives the reason again. A
// repeated Prepare fails, and the Unprepare releases the claim.
func TestRecoverRegionGone(t *testing.T) {
	destroyed := func(t *testing.T, v *env, g *state.Grant) { dropRaw(t, v, string(g.Got.Region)) }
	unplugged := func(t *testing.T, v *env, g *state.Grant) { v.f.Unplug(uint64(g.Serial)) }
	for _, c := range []struct {
		name string
		req  GrantRequest
		// gone takes the region away while the process is stopped.
		gone func(t *testing.T, v *env, g *state.Grant)
	}{
		{"local dax slice", sliceReq("c", 0, state.ModeDax, 256*mib), destroyed},
		{"local numa slice", sliceReq("c", 0, state.ModeNUMA, 256*mib), destroyed},
		{"local shared", sharedReq("c"), destroyed},
		{"pool dax", poolReq("c", 0, serialA, state.ModeDax, state.KindPool), destroyed},
		{"pool numa", poolReq("c", 0, serialA, state.ModeNUMA, state.KindPool), destroyed},
		{"pool shared", poolReq("c", 0, serialA, state.ModeDax, state.KindPoolShared), destroyed},
		{"local dax slice, memdev gone", sliceReq("c", 0, state.ModeDax, 256*mib), unplugged},
		{"pool dax, memdev gone", poolReq("c", 0, serialA, state.ModeDax, state.KindPool), unplugged},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialA})
			v.configure(func(o *Options) {
				o.Shared = func(state.Serial) bool { return c.req.Asked.Kind == state.KindLocalShared }
			})
			driver, ref := driverOf(c.req.Asked.Source), state.GrantRef{Claim: "c"}
			v.mustPrepare(driver, "c", c.req)
			c.gone(t, v, v.grant("c", 0))
			out := v.restart()
			if why := out.Why[ref]; !slices.Equal(out.Unrestored, []state.GrantRef{ref}) || why == nil ||
				!strings.Contains(why.Error(), "the region of the grant is gone") {
				t.Fatalf("recovered %+v", out)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored || g.Got.Region != "" || g.Got.Dax != "" {
				t.Fatalf("grant %+v", g)
			}
			wantPreparation(t, v, driver, "c", state.PreparationUnrestored)
			out = v.restart()
			if why := out.Why[ref]; len(out.Unrestored)+len(out.Restored) != 0 || why == nil ||
				!strings.Contains(why.Error(), "the region of the grant is gone") {
				t.Fatalf("recovered again %+v", out)
			}
			if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{c.req}); err == nil || !strings.Contains(err.Error(), "has no region") {
				t.Fatalf("Prepare again: %v", err)
			}
			if g := v.grant("c", 0); g.State != state.GrantUnrestored {
				t.Fatalf("the Prepare again changed the grant: %s", g.State)
			}
			v.mustUnprepare(driver, "c")
			v.clean("unprepared")
		})
	}
}

// TestRecoverForeignMount checks the case where something else is mounted at a
// grant's node mount at the start. The mount becomes FOREIGN, and the driver
// never uses or unmounts it. The grant becomes REALISED_UNRESTORED. The
// release of the device waits for the mount to go.
func TestRecoverForeignMount(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
	g, mnt := v.grant("r", 0), v.mount("r", 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(g.Got.BlockDevice.Name, mnt, "ext4", false, []string{"dax=never"}); err != nil {
		t.Fatal(err)
	}
	out := v.restart()
	if len(out.Unrestored) != 1 {
		t.Fatalf("recovered %+v", out)
	}
	if m := v.records().Region(g.Got.Region).Mount(g.Got.Mount); m.State != state.MountForeign {
		t.Fatalf("mount %+v", m)
	}
	if err := v.unprepare(poolDriver, "r"); err == nil || !strings.Contains(err.Error(), "is still in use") {
		t.Fatalf("unprepare: %v", err)
	}
	if mi, _ := k.Mounted(mnt); mi == nil || mi.Source != g.Got.BlockDevice.Name {
		t.Fatalf("the foreign mount was touched: %+v", mi)
	}
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestRecoverUnverifiedMount checks a repeated Prepare and a start that find
// a mount of the grants' device without DAX at the node mount of unrestored
// claims. The claims stay unrestored, although the device is the right one.
func TestRecoverUnverifiedMount(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "a", fsGrant("a", true, ""))
	v.mustPrepare(poolDriver, "b", fsGrant("b", true, ""))
	mnt, dev := v.mount("a", 0).Path, v.grant("a", 0).Got.BlockDevice.Name
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.SetMountError(dev, syscall.EIO, "")
	v.restart()
	v.f.SetMountError(dev, nil, "")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(dev, mnt, "ext4", false, []string{"dax=never"}); err != nil {
		t.Fatal(err)
	}
	unrestored := func(step string) {
		t.Helper()
		for _, claim := range []string{"a", "b"} {
			if g := v.grant(claim, 0); g.State != state.GrantUnrestored {
				t.Errorf("%s: grant %s is %s", step, claim, g.State)
			}
			wantPreparation(t, v, poolDriver, claim, state.PreparationUnrestored)
		}
	}
	_, err := v.e.PrepareGrants(context.Background(), []GrantRequest{fsGrant("a", true, "")})
	if err == nil || !strings.Contains(err.Error(), "was mounted without DAX") {
		t.Errorf("a Prepare again over the mount: %v", err)
	}
	unrestored("Prepare again")
	a := state.GrantRef{Claim: "a"}
	out := v.restart()
	if why := out.Why[a]; len(out.Restored) != 0 || why == nil || !strings.Contains(why.Error(), "was mounted without DAX") {
		t.Errorf("recovered %+v", out)
	}
	unrestored("restart")
	// The release unmounts the mount of the grants' device.
	v.mustUnprepare(poolDriver, "a")
	v.mustUnprepare(poolDriver, "b")
	v.clean("unprepared")
}

// TestRecoverCutNextToUnrestored checks a cut Prepare whose REALISED grant
// shares the node mount of a prepared claim, when the node mount does not
// mount again at the start. The start releases the grant of the cut Prepare,
// and only the grant of the prepared claim becomes REALISED_UNRESTORED. The
// Prepare again of the cut claim works once the device mounts again.
func TestRecoverCutNextToUnrestored(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "a", fsGrant("a", true, ""))
	cutWhenRealised(v, "b")
	if !v.cut(func() { _ = v.prepare(poolDriver, "b", fsGrant("b", true, "")) }) {
		t.Fatal("not cut")
	}
	mnt, dev := v.mount("a", 0).Path, v.grant("a", 0).Got.BlockDevice.Name
	if err := v.f.Kernel().Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.SetMountError(dev, syscall.EIO, "")
	out := v.restart()
	a, b := state.GrantRef{Claim: "a"}, state.GrantRef{Claim: "b"}
	if !slices.Equal(out.Released, []state.GrantRef{b}) || !slices.Equal(out.Unrestored, []state.GrantRef{a}) || out.Why[b] != nil {
		t.Fatalf("recovered %+v", out)
	}
	wantPreparation(t, v, poolDriver, "b", state.PreparationPreparing)
	v.f.SetMountError(dev, nil, "")
	if err := v.prepare(poolDriver, "b", fsGrant("b", true, "")); err != nil {
		t.Fatalf("Prepare again of the cut claim: %v", err)
	}
	v.check("prepared again")
	finish(t, v, "unprepared")
}

// TestRecoverUnpreparingNextToPrepared checks a claim whose Unprepare
// stopped after its UNPREPARING commit, on the node mount of a prepared
// claim. The start sorts its grant with the grant of the prepared claim. If
// the node mount does not mount again, both grants become
// REALISED_UNRESTORED. If it mounts again after a start that did not mount
// it, both grants become REALISED, and the node mount is read-write for the
// writer of the UNPREPARING claim.
func TestRecoverUnpreparingNextToPrepared(t *testing.T) {
	w, r := state.GrantRef{Claim: "w"}, state.GrantRef{Claim: "r"}
	prepare := func(t *testing.T) (*env, string, string) {
		v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib})
		v.formatPmem("mem0", "ext4")
		v.mustPrepare(localDriver, "w", localPmemReq("w", 0, state.ModeFS, false, ""))
		v.mustPrepare(localDriver, "r", localPmemReq("r", 0, state.ModeFS, true, ""))
		return v, v.mount("w", 0).Path, v.grant("w", 0).Got.BlockDevice.Name
	}
	unpreparing := func(t *testing.T, v *env) {
		if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
			p := doc.Preparation(localDriver, "w")
			return fsm.Apply(&state.PreparationTable, &p.State, state.PreparationUnpreparing, state.TriggerUnprepare)
		}); err != nil {
			t.Fatal(err)
		}
	}
	// lose unmounts the node mount and restarts with mounts of dev failing.
	lose := func(t *testing.T, v *env, mnt, dev string) {
		if err := v.f.Kernel().Unmount(mnt); err != nil {
			t.Fatal(err)
		}
		v.f.SetMountError(dev, syscall.EIO, "")
		if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{r, w}) {
			t.Fatalf("recovered %+v", out)
		}
	}
	t.Run("not mounted again", func(t *testing.T) {
		v, mnt, dev := prepare(t)
		unpreparing(t, v)
		lose(t, v, mnt, dev)
		v.f.SetMountError(dev, nil, "")
		finish(t, v, "unprepared")
	})
	t.Run("mounted again", func(t *testing.T) {
		v, mnt, dev := prepare(t)
		lose(t, v, mnt, dev)
		unpreparing(t, v)
		v.f.SetMountError(dev, nil, "")
		if out := v.restart(); !slices.Equal(out.Restored, []state.GrantRef{r, w}) {
			t.Fatalf("recovered %+v", out)
		}
		if m := v.mount("w", 0); m.State != state.MountedRW {
			t.Fatalf("mount %+v", m)
		}
		finish(t, v, "unprepared")
	})
}

// TestRecoverRealisedKeptInOrder checks a local claim cut after its grant was
// REALISED, with the preparation PREPARING, below a newer pool region. The
// recovery releases the part and keeps the region in order for the claim
// (RELEASING -> JOURNALED).
func TestRecoverRealisedKeptInOrder(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB})
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "n", Driver: localDriver,
			State: state.PreparationPreparing, Results: []state.Result{grantResult("n", 0)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{localReq("n", 0, serialL, state.ModeDax, state.KindLocal, 256*mib)}); err != nil {
		t.Fatal(err)
	}
	v.mustPrepare(poolDriver, "p", poolReq("p", 0, serialB, state.ModeDax, state.KindPool))
	out := v.restart()
	if !slices.Equal(out.Kept, []state.GrantRef{{Claim: "n"}}) {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("n", 0); g.State != state.GrantJournaled || g.Intent.Region == "" || g.Got.Dax != "" {
		t.Fatalf("grant %+v", g)
	}
	if p := v.records().Preparation(localDriver, "n"); p.State != state.PreparationKept {
		t.Fatalf("preparation %s", p.State)
	}
	finish(t, v, "finished")
}

// TestRecoverStaleCut checks that the start does not release a cut Prepare of
// another boot (PREPARED_STALE), because nothing of that boot is left. Its
// Unprepare releases by serial.
func TestRecoverStaleCut(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA})
	v.f.CutAfter("cxl create-region")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	v.f.Reboot()
	before := v.f.Commands()
	v.restart()
	if cmds := v.f.CommandsSince(before); cmds != "" {
		t.Fatalf("commands at the start %q", cmds)
	}
	if p := v.records().Preparation(poolDriver, "c"); p.State != state.PreparationStale {
		t.Fatalf("preparation %s", p.State)
	}
	finish(t, v, "finished")
}

// TestRecoverRebootAfterReleasedCut checks a prepared pool claim and a pool
// claim whose cut Prepare the recovery released (PREPARING without its grant
// record). Both are PREPARED_STALE after a reboot. The records satisfy the
// invariants after the load and the recovery, after the Unprepare of the
// prepared claim, and after the repeated Prepare of the cut claim.
func TestRecoverRebootAfterReleasedCut(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	v.mustPrepare(poolDriver, "p", poolReq("p", 0, serialA, state.ModeNUMA, state.KindPool))
	v.f.CutAfter("cxl create-region")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialB, state.ModeNUMA, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	out := v.restart()
	if len(out.Released) != 1 || v.records().Grant(state.GrantRef{Claim: "c"}) != nil {
		t.Fatalf("recovered %+v, grant %+v", out, v.records().Grant(state.GrantRef{Claim: "c"}))
	}
	if p := v.records().Preparation(poolDriver, "c"); p == nil || p.State != state.PreparationPreparing {
		t.Fatalf("preparation of the released cut %+v", p)
	}
	v.f.Reboot()
	v.restart()
	for _, uid := range []string{"p", "c"} {
		if p := v.records().Preparation(poolDriver, uid); p == nil || p.State != state.PreparationStale {
			t.Fatalf("preparation %s %+v", uid, p)
		}
	}
	v.mustUnprepare(poolDriver, "p")
	v.mustPrepare(poolDriver, "c", poolReq("c", 0, serialB, state.ModeNUMA, state.KindPool))
	if g := v.grant("c", 0); g.State != state.GrantRealised || g.Got.Region == "" {
		t.Fatalf("prepared anew %+v", g)
	}
	finish(t, v, "finished")
}

// TestRecoverRestoreBeforeRelease checks that the start restores the node
// mounts before it releases the cut grants. The release of a cut claim on
// another memdev then finds the prepared claim's node mount mounted again.
func TestRecoverRestoreBeforeRelease(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	direct := v.mount("r", 0).Path
	v.f.CutAfter("cxl create-region")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialA, state.ModeDax, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	k := v.f.Kernel()
	if err := k.Unmount(direct); err != nil {
		t.Fatal(err)
	}
	released := false
	v.f.Before("cxl destroy-region", func() {
		released = true
		if mi, _ := k.Mounted(direct); mi == nil {
			t.Error("a cut grant released before the node mounts were restored")
		}
	})
	v.restart()
	if !released {
		t.Fatal("the cut grant was not released")
	}
	finish(t, v, "finished")
}

// TestRecoverOtherSources checks that Recover leaves the records of a source
// that the engine does not own as they are. An example is an adapter's local
// claim that a stop cut in its Prepare, with its region recorded. Others are
// a KEPT claim whose Unprepare a stop cut after it released the grant, and a
// PREPARED_UNRESTORED claim that a stop cut after its repeated Prepare
// restored the grant. The recovery changes the preparations of the pool at
// the same start, because the node mount of a pool claim is not restored and
// the cut Prepare of another pool claim is released.
func TestRecoverOtherSources(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialL}, fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.formatPmem("mem2", "ext4")
	v.sources = []state.Source{state.SourcePool}
	v.mustPrepare(poolDriver, "u", fsGrant("u", true, state.AccessCached))
	poolMount := v.mount("u", 0).Path
	foreignLoopMount(t, v, "u", false)
	ref := state.GrantRef{Claim: "l"}
	// The node mount directory of a local claim, which no Mount record
	// lists, and a stale lease bind of a local memdev.
	localMount := filepath.Join(v.dir, localDriver, "mounts", "11-direct")
	staleBind := filepath.Join(v.dir, localDriver, "lease-fs", "lc9", "data")
	for _, d := range []string{localMount, staleBind} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cutRef := state.GrantRef{Claim: "c"}
	fsRef, restoredRef := state.GrantRef{Claim: "lfs"}, state.GrantRef{Claim: "lu"}
	if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Preparations = append(doc.Preparations, state.Preparation{UID: "l", Driver: localDriver,
			State: state.PreparationPreparing, Results: []state.Result{grantResult("l", 0)}},
			state.Preparation{UID: "lfs", Driver: localDriver,
				State: state.PreparationPrepared, Results: []state.Result{grantResult("lfs", 0)}},
			state.Preparation{UID: "lu", Driver: localDriver,
				State: state.PreparationUnrestored, Results: []state.Result{grantResult("lu", 0)}},
			state.Preparation{UID: "lk", Driver: localDriver,
				State: state.PreparationKept, Results: []state.Result{grantResult("lk", 0)}},
			state.Preparation{UID: "c", Driver: poolDriver,
				State: state.PreparationPreparing, Results: []state.Result{grantResult("c", 0)}})
		doc.Memdevs = append(doc.Memdevs, state.Memdev{Serial: serialL, Source: state.SourceLocal, State: state.MemdevActive,
			Grants: []state.GrantRef{ref, fsRef, restoredRef}, Regions: []state.RegionRef{"region7"},
			StaleBinds: []string{staleBind}},
			state.Memdev{Serial: serialA, Source: state.SourcePool, State: state.MemdevActive, Grants: []state.GrantRef{cutRef}})
		doc.Grants = append(doc.Grants, state.Grant{Ref: ref, Serial: serialL, State: state.GrantJournaled,
			Asked: state.Asked{Source: state.SourceLocal, Mode: state.ModeDax, Kind: state.KindLocal}},
			state.Grant{Ref: fsRef, Serial: serialL, State: state.GrantRealised,
				Asked: state.Asked{Source: state.SourceLocal, Mode: state.ModeFS, Kind: state.KindLocalPersistent}},
			state.Grant{Ref: restoredRef, Serial: serialL, State: state.GrantRealised,
				Asked: state.Asked{Source: state.SourceLocal, Mode: state.ModeDax, Kind: state.KindLocal}},
			state.Grant{Ref: cutRef, Serial: serialA, State: state.GrantJournaled,
				Asked: state.Asked{Source: state.SourcePool, Mode: state.ModeDax, Kind: state.KindPool}})
		doc.Regions = append(doc.Regions, state.Region{Name: "region7", Mode: state.RegionRAM, Targets: []state.Serial{serialL},
			Owner: state.OwnerOurs, State: state.RegionOwned})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	local := func() string {
		doc := v.st.Snapshot()
		var out []string
		for _, m := range doc.Memdevs {
			if m.Source == state.SourceLocal {
				out = append(out, fmt.Sprintf("%+v", m))
			}
		}
		for _, g := range doc.Grants {
			if g.Asked.Source == state.SourceLocal {
				out = append(out, fmt.Sprintf("%+v", g))
			}
		}
		for _, p := range doc.Preparations {
			if p.Driver == localDriver {
				out = append(out, fmt.Sprintf("%+v", p))
			}
		}
		out = append(out, fmt.Sprintf("%+v", doc.Region("region7")))
		return strings.Join(out, "\n")
	}
	before := local()
	if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "u"}}) || !slices.Equal(out.Released, []state.GrantRef{cutRef}) {
		t.Fatalf("recovered %+v", out)
	}
	if after := local(); after != before {
		t.Fatalf("the records of the local source changed:\n%s\n->\n%s", before, after)
	}
	if err := v.f.Kernel().Unmount(poolMount); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "u")
	err := v.e.ReleaseGrants(context.Background(), []state.GrantRef{ref}, ReleaseUnprepare)
	if err == nil || !strings.Contains(err.Error(), "are not the engine's") {
		t.Fatalf("release of another source: %v", err)
	}
	gen := v.st.Snapshot().Generation
	_, err = v.e.PrepareGrants(context.Background(), []GrantRequest{localReq("l2", 0, serialL, state.ModeDax, state.KindLocal, 256*mib)})
	if err == nil || !strings.Contains(err.Error(), "are not the engine's") || v.st.Snapshot().Generation != gen {
		t.Fatalf("prepare of another source: %v (generation %d -> %d)", err, gen, v.st.Snapshot().Generation)
	}
	// A release of the pool retries only the stale lease binds of its own
	// memdevs.
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	v.mustUnprepare(poolDriver, "r")
	if after := local(); after != before {
		t.Fatalf("the records of the local source changed:\n%s\n->\n%s", before, after)
	}
	for _, d := range []string{localMount, staleBind} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("a directory of the local source: %v", err)
		}
	}
}

// TestRecoverOwnDeviceOtherOptions checks the case where the device of a node
// mount is mounted with other options at the start. The device is still the
// grant's. The grant stays REALISED and the driver logs it. The grant's
// release unmounts the device.
func TestRecoverOwnDeviceOtherOptions(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	g, mnt := v.grant("r", 0), v.mount("r", 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(g.Got.BlockDevice.Name, mnt, "ext4", false, []string{"dax=never"}); err != nil {
		t.Fatal(err)
	}
	logs := klogtest.Capture(t, 3)
	if out := v.restart(); len(out.Unrestored) > 0 {
		t.Fatalf("recovered %+v", out)
	}
	if out := logs(); !strings.Contains(out, "was mounted without DAX") {
		t.Fatalf("not logged:\n%s", out)
	}
	if g := v.grant("r", 0); g.State != state.GrantRealised {
		t.Fatalf("grant %s", g.State)
	}
	v.mustUnprepare(poolDriver, "r")
	if mi, _ := k.Mounted(mnt); mi != nil {
		t.Fatalf("still mounted: %+v", mi)
	}
	v.clean("unprepared")
}

// TestRecoverClaimLines checks that the start logs what it does with each
// claim whose Prepare did not finish. It keeps a companion claim of mode numa
// and logs a line for it.
func TestRecoverClaimLines(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialC, HostBridge: 24},
		fake.MemdevSpec{Serial: serialP, Pmem: gib})
	v.formatPmem("mem2", "ext4")
	companion := poolReq("comp", 0, serialC, state.ModeNUMA, state.KindPool)
	companion.Lend = &state.GrantLend{Lease: "0123abcd", Container: "c"}
	target := filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	for _, c := range []struct {
		uid string
		req GrantRequest
	}{
		{"plain", poolReq("plain", 0, serialA, state.ModeNUMA, state.KindPool)},
		{"comp", companion},
		// The start releases a companion of mode fs, and its bind too.
		{"fscomp", bindReq("fscomp", target)},
	} {
		if err := v.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
			doc.Preparations = append(doc.Preparations, state.Preparation{UID: c.uid, Driver: poolDriver, ClaimName: "ns/" + c.uid,
				State: state.PreparationPreparing, Results: []state.Result{grantResult(c.uid, 0)}})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := v.e.PrepareGrants(context.Background(), []GrantRequest{c.req}); err != nil {
			t.Fatal(err)
		}
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the lease bind is not mounted")
	}
	logs := klogtest.Capture(t, 3)
	recovered := v.restart()
	out := logs()
	for _, want := range []string{
		"claim ns/comp (comp) is a companion claim: its Unprepare releases its devices, its Prepare again reuses them",
		"claim ns/plain (plain), whose Prepare did not finish: releasing devices 0xa1",
		"claim ns/plain (plain): released, its Prepare again prepares its devices anew",
		"claim ns/fscomp (fscomp), whose Prepare did not finish: releasing devices 0x91",
		"claim ns/fscomp (fscomp): released, its Prepare again prepares its devices anew",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "claim ns/fscomp (fscomp) is a companion claim") {
		t.Errorf("the fs companion is kept:\n%s", out)
	}
	if !slices.Contains(recovered.Released, state.GrantRef{Claim: "fscomp"}) || v.records().Grant(state.GrantRef{Claim: "fscomp"}) != nil {
		t.Errorf("the fs companion is not released: %+v", recovered)
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
		t.Errorf("the lease bind of the released companion is mounted: %+v", mi)
	}
	v.mustUnprepare(poolDriver, "fscomp")
	v.mustUnprepare(poolDriver, "comp")
	v.mustUnprepare(poolDriver, "plain")
	v.clean("unprepared")
}

// TestRecoverSweepsBindsBeforeNodeMounts checks that an engine that owns the
// pool's records sweeps only the lease binds that no prepared claim lists and
// whose node mount is in the pool's mounts directory. The start sweeps the
// binds before the node mounts, so that the node mount still tells whose the
// bind is.
func TestRecoverSweepsBindsBeforeNodeMounts(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.sources = []state.Source{state.SourcePool}
	k := v.f.Kernel()
	node := filepath.Join(v.dir, poolDriver, "mounts", "a1-direct")
	bind := filepath.Join(v.dir, localDriver, "lease-fs", "lc4", "data")
	for _, dir := range []string{node, bind} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.FSMount(filepath.Join(v.e.devRoot(), "pmem6"), node, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := k.Mount(node, bind, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	v.restart()
	for _, path := range []string{bind, node} {
		if mi, _ := k.Mounted(path); mi != nil {
			t.Errorf("%s is mounted: %+v", path, mi)
		}
	}
}

// TestRecoverKeepsForeignMountAtTarget checks that a start leaves a mount at
// a lease bind target that is not a lease bind, although no prepared claim
// lists the target. The mount may be alone at the target or above a lease
// bind, which then stays too.
func TestRecoverKeepsForeignMountAtTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	k := v.f.Kernel()
	node := filepath.Join(v.dir, "node")
	alone := filepath.Join(v.dir, localDriver, "lease-fs", "lc5", "data")
	above := filepath.Join(v.dir, localDriver, "lease-fs", "lc6", "data")
	for _, dir := range []string{node, alone, above} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.FSMount(filepath.Join(v.e.devRoot(), "pmem6"), node, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := k.Mount(node, above, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{alone, above} {
		if err := k.Mount("tmpfs", target, "tmpfs", 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	v.restart()
	for _, target := range []string{alone, above} {
		if mi, _ := k.Mounted(target); mi == nil || mi.FSType != "tmpfs" {
			t.Fatalf("the foreign mount at %s is %+v", target, mi)
		}
	}
	if err := k.Unmount(above); err != nil {
		t.Fatal(err)
	}
	v.restart()
	if mi, _ := k.Mounted(above); mi != nil {
		t.Fatalf("the lease bind is mounted: %+v", mi)
	}
}

// TestRecoverUnownedBind checks that a lease bind whose node mount is gone
// belongs to no memdev. The start unmounts it. If that fails, every release
// tries again until the bind is gone.
func TestRecoverUnownedBind(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	k := v.f.Kernel()
	gone := filepath.Join(v.dir, "gone")
	unowned := filepath.Join(v.dir, localDriver, "lease-fs", "lc3", "x")
	for _, dir := range []string{gone, unowned} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.FSMount(filepath.Join(v.e.devRoot(), "pmem6"), gone, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := k.Mount(gone, unowned, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if err := k.Unmount(gone); err != nil {
		t.Fatal(err)
	}
	v.f.SetBusy(unowned, true)
	logs := klogtest.Capture(t, 3)
	v.restart()
	wantLog(t, logs(), unowned+" belongs to no prepared claim, unmounting it",
		"unmounting "+unowned+": device or resource busy; trying again at the next release")
	if mi, _ := k.Mounted(unowned); mi == nil {
		t.Fatal("the busy bind is gone")
	}
	// A release while the bind is busy keeps it. The next release
	// unmounts it.
	v.mustPrepare(poolDriver, "p", poolReq("p", 0, serialA, state.ModeDax, state.KindPool))
	v.mustUnprepare(poolDriver, "p")
	wantLog(t, logs(), "unmounting stale lease bind "+unowned+": device or resource busy")
	if mi, _ := k.Mounted(unowned); mi == nil {
		t.Fatal("the busy bind is gone")
	}
	v.f.SetBusy(unowned, false)
	v.mustPrepare(poolDriver, "p", poolReq("p", 0, serialA, state.ModeDax, state.KindPool))
	v.mustUnprepare(poolDriver, "p")
	wantLog(t, logs(), "unbound stale lease bind "+unowned)
	if mi, _ := k.Mounted(unowned); mi != nil {
		t.Fatalf("the unowned bind is still mounted: %+v", mi)
	}
}

// TestRecoverKeepsNodeMountOfBusyCompanion checks a start between the failed
// Unprepare of a companion on its busy lease bind and its repeated Unprepare.
// The start keeps the companion's node mount and bind.
func TestRecoverKeepsNodeMountOfBusyCompanion(t *testing.T) {
	v := pmemEnv(t, "erofs")
	mnt, target := busyCompanionNextToReader(t, v)
	v.mustUnprepare(poolDriver, "r")
	v.restart()
	v.mustBeMounted("after the start", mnt, target)
	v.f.SetBusy(target, false)
	v.mustUnprepare(poolDriver, "c")
	v.mustNotBeMounted("after the Unprepare again of c", mnt, target)
	v.clean("unprepared")
}

// TestRecoverKeepsNodeMountOfBusyCutCompanion checks a start after a stop
// cut the Prepare of a companion when its grant was REALISED. The start
// cannot release the grant, because its lease bind is busy. So the grant
// stays RELEASING, and the claim becomes KEPT. The start's sweeps keep the
// grant's node mount and bind until the kubelet's Unprepare releases them.
func TestRecoverKeepsNodeMountOfBusyCutCompanion(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := companionTarget(v)
	v.beforePrepared = func() { panic(fake.ErrCut) }
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", bindReq("c", target)) }) {
		t.Fatal("not cut")
	}
	mnt := mountPathOf(v.records(), v.grant("c", 0))
	v.f.SetBusy(target, true)
	if out := v.restart(); !slices.Equal(out.Kept, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	if g := v.grant("c", 0); g.State != state.GrantReleasing || mountPathOf(v.records(), g) != mnt {
		t.Fatalf("grant %+v", g)
	}
	wantPreparation(t, v, poolDriver, "c", state.PreparationKept)
	v.mustBeMounted("after the start", mnt, target)
	v.f.SetBusy(target, false)
	v.mustUnprepare(poolDriver, "c")
	v.mustNotBeMounted("after the Unprepare of c", mnt, target)
	v.clean("unprepared")
}

// TestRecoverCutPrepareOnForeignBelow checks a cut Prepare of a pool claim
// whose memdev has another tool's region below a region of another memdev. The
// Prepare made nothing to keep. The start releases its grant, the claim stays
// PREPARING, and the start leaves the other tool's regions alone.
func TestRecoverCutPrepareOnForeignBelow(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	below := rawRegion(t, v, "mem1")
	above := rawRegion(t, v, "mem0")
	v.cutAfter(1)
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", poolReq("c", 0, serialB, state.ModeDax, state.KindPool)) }) {
		t.Fatal("not cut")
	}
	out := v.restart()
	if len(out.Kept) > 0 || !slices.Equal(out.Released, []state.GrantRef{{Claim: "c"}}) {
		t.Fatalf("recovered %+v", out)
	}
	wantPreparation(t, v, poolDriver, "c", state.PreparationPreparing)
	if m := v.records().Memdev(serialB); m != nil {
		t.Fatalf("memdev %+v", m)
	}
	for _, region := range []string{below, above} {
		if _, err := v.f.Kernel().Region(region); err != nil {
			t.Fatalf("%s: %v", region, err)
		}
	}
	dropRaw(t, v, above)
	dropRaw(t, v, below)
	finish(t, v, "finished")
}

// TestRecoverPoolUnfinishedWriterKeepsMount checks that a start keeps the node
// mount of a pool persistent device read-write. A writer of an Unprepare that
// a stop cut still uses it, next to a reader of a claim that was prepared
// after the stop.
func TestRecoverPoolUnfinishedWriterKeepsMount(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, ""))
	v.cutAfter(1)
	if !v.cut(func() { _ = v.unprepare(poolDriver, "w") }) {
		t.Fatal("not cut")
	}
	v.restart()
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	v.mustUnprepare(poolDriver, "r")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	v.restart()
	if g := v.grant("w", 0); g.State != state.GrantReleasing || !slices.Contains(v.mount("r", 0).Users, g.Ref) {
		t.Fatalf("grant %+v, node mount %+v", g, v.mount("r", 0))
	}
	m := v.mount("r", 0)
	if mi, err := v.f.Kernel().Mounted(m.Path); err != nil || mi == nil || mi.SuperReadOnly() || m.State != state.MountedRW {
		t.Fatalf("node mount %+v, in the kernel %+v (%v)", m, mi, err)
	}
	v.mustUnprepare(poolDriver, "w")
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestRecoverKeptWithoutGrant checks an Unprepare of a KEPT claim that a
// process stop cut after the driver released its grant. The start removes the
// preparation, because nothing is kept any more.
func TestRecoverKeptWithoutGrant(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib}, fake.MemdevSpec{Serial: serialB})
	v.f.After("cxl create-region", func() {
		v.f.After("cxl create-region", func() {})
		k := v.f.Kernel()
		d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
		if _, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM}); err != nil {
			t.Error(err)
		}
	})
	v.f.FailWrite("bus/dax/devices/dax0.0/size", syscall.EBUSY)
	if err := v.prepare(localDriver, "k", localReq("k", 0, serialL, state.ModeDax, state.KindLocal, 256*mib)); err == nil {
		t.Fatal("the Prepare succeeded")
	}
	if p := v.records().Preparation(localDriver, "k"); p == nil || p.State != state.PreparationKept {
		t.Fatalf("preparation %+v", p)
	}
	v.e.afterCommit = func() {
		if v.records().Grant(state.GrantRef{Claim: "k"}) == nil {
			panic(fake.ErrCut)
		}
	}
	if !v.cut(func() { _ = v.unprepare(localDriver, "k") }) {
		t.Fatal("not cut")
	}
	v.restart()
	if p := v.records().Preparation(localDriver, "k"); p != nil {
		t.Fatalf("preparation %+v", p)
	}
	// The region above belongs to another tool.
	if err := v.f.Kernel().DestroyRegion(context.Background(), "region1"); err != nil {
		t.Fatal(err)
	}
	v.clean("unprepared")
}

// TestLocalRemoveDaxNodeDirs checks that the start removes the temporary
// directories of the private dax device nodes that zeroing or a probe of a
// stopped process left.
func TestLocalRemoveDaxNodeDirs(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	var dirs []string
	for _, name := range []string{".cxl-dax-123", ".cxl-dax-4"} {
		dir := filepath.Join(v.f.DevRoot(), name)
		if err := os.MkdirAll(filepath.Join(dir, "dax0.0"), 0o755); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	other := filepath.Join(v.f.DevRoot(), "cxl-dax-kept")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := klogtest.Capture(t, 3)
	v.restart()
	out := logs()
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", dir, err)
		}
		wantLog(t, out, "engine: removed "+dir+", left by a zeroing or an address line probe that did not finish")
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("%s: %v", other, err)
	}
	// A probe that a stop cut in the middle leaves the region to the
	// recovery.
	v.configure(func(o *Options) { probeOptions(v, o) })
	v.f.CutProbe()
	if !v.cut(func() { _ = v.prepare(localDriver, "n", sliceReq("n", 0, state.ModeDax, 256*mib)) }) {
		t.Fatal("not cut")
	}
	out2 := v.restart()
	if !slices.Equal(out2.Released, []state.GrantRef{{Claim: "n"}}) {
		t.Fatalf("recovered %+v", out2)
	}
	finish(t, v, "finished")
}

// TestRecoverBusyBindIsStale checks that the start records a busy lease bind
// as stale, with the memdev of the node mount that it binds. The next release
// unmounts it.
func TestRecoverBusyBindIsStale(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := filepath.Join(v.dir, localDriver, "lease-fs", "lc1", "data")
	v.mustPrepare(poolDriver, "c", bindReq("c", target))
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, ""))
	// The companion's records are gone, because its Unprepare was cut after
	// its bind's record. The bind is not listed.
	if err := v.e.commit(context.Background(), func(r *state.Records) error {
		r.Grant(state.GrantRef{Claim: "c"}).Got.Bind = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v.f.SetBusy(target, true)
	v.restart()
	if m := v.records().Memdev(serialP); len(m.StaleBinds) != 1 || m.StaleBinds[0] != target {
		t.Fatalf("memdev %+v", m)
	}
	v.f.SetBusy(target, false)
	v.mustUnprepare(poolDriver, "r")
	if mi, _ := v.f.Kernel().Mounted(target); mi != nil {
		t.Fatalf("the stale bind is mounted: %+v", mi)
	}
}

// foreignLoopMount replaces the node mount mnt of the grant of claim uid with
// a mount of a loop device over another file, as a foreign mount. It
// returns the loop device, which is writable if rw is true.
func foreignLoopMount(t *testing.T, v *env, uid string, rw bool) kernel.Loop {
	t.Helper()
	mnt := v.mount(uid, 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	return mountForeignLoop(t, v, mnt, rw)
}

// mountForeignLoop mounts a loop device of another file at the free node
// mount mnt and returns the loop device.
func mountForeignLoop(t *testing.T, v *env, mnt string, rw bool) kernel.Loop {
	t.Helper()
	k := v.f.Kernel()
	file := filepath.Join(t.TempDir(), "other.img")
	if err := os.WriteFile(file, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	loop, err := k.ConfigureLoop(file, rw)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(loop.Path(), mnt, "ext4", rw, nil); err != nil {
		t.Fatal(err)
	}
	return loop
}

// TestReleaseForeignMountOfSurvivor checks that the release of one of two
// grants of a foreign node mount neither remounts the foreign filesystem
// read-only nor changes the flags of its loop device. The foreign mount is
// read-write, so a remount read-only would show.
func TestReleaseForeignMountOfSurvivor(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "a", fsGrant("a", true, state.AccessCached))
	v.mustPrepare(poolDriver, "b", fsGrant("b", true, state.AccessCached))
	loop := foreignLoopMount(t, v, "a", true)
	if out := v.restart(); len(out.Unrestored) != 2 {
		t.Fatalf("recovered %+v", out)
	}
	mnt := v.mount("a", 0).Path
	n := mountCalls(v)
	v.mustUnprepare(poolDriver, "a")
	if calls := mountCallsSince(v, n); len(calls) > 0 {
		t.Fatalf("calls %q of the release", calls)
	}
	if mi, _ := v.f.Kernel().Mounted(mnt); mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(loop.Path()) {
		t.Fatalf("the foreign mount was touched: %+v", mi)
	}
}

// TestRecoverKeepsForeignMountWithoutUsers checks a start after the Unprepare
// of the last grant of a FOREIGN node mount, while a block grant keeps the
// region. The FOREIGN record stays with the region, so the start's sweep
// leaves the foreign mount as it is.
func TestRecoverKeepsForeignMountWithoutUsers(t *testing.T) {
	v := pmemEnv(t, "ext4")
	b := poolReq("b", 0, serialP, state.ModeBlock, state.KindPoolPersistent)
	b.Asked.ReadOnly = true
	v.mustPrepare(poolDriver, "b", b)
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
	mnt := v.mount("r", 0).Path
	foreignLoopMount(t, v, "r", false)
	if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "r"}}) {
		t.Fatalf("recovered %+v", out)
	}
	v.mustUnprepare(poolDriver, "r")
	if m := v.records().Region("region0").Mount(state.AccessCached); m == nil || m.State != state.MountForeign {
		t.Fatalf("mount record %+v", m)
	}
	v.restart()
	if mi, _ := v.f.Kernel().Mounted(mnt); mi == nil {
		t.Fatalf("the start unmounted the foreign mount at %s", mnt)
	}
	if err := v.f.Kernel().Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "b")
	v.clean("unprepared")
}

// TestRecoverKeepsForeignMountWithoutRegion checks the starts after the
// region of a foreign node mount is gone, so that no record names the mount
// any more. The Unprepare of the last grant destroys the region, or the
// region is gone at the start that finds the foreign mount. Every start
// leaves the mount as it is, and a new Prepare fails until the mount is
// gone.
func TestRecoverKeepsForeignMountWithoutRegion(t *testing.T) {
	for _, c := range []struct {
		name string
		gone bool
	}{{"unprepared", false}, {"region gone at the start", true}} {
		t.Run(c.name, func(t *testing.T) {
			v := pmemEnv(t, "ext4")
			v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
			mnt := v.mount("r", 0).Path
			loop := foreignLoopMount(t, v, "r", false)
			k := v.f.Kernel()
			if c.gone {
				if err := k.DestroyRegion(context.Background(), "region0"); err != nil {
					t.Fatal(err)
				}
			}
			foreignStays := func(what string) {
				t.Helper()
				if mi, _ := k.Mounted(mnt); mi == nil || mi.Source != loop.Path() {
					t.Fatalf("%s: the foreign mount at %s is %+v", what, mnt, mi)
				}
			}
			if out := v.restart(); !slices.Equal(out.Unrestored, []state.GrantRef{{Claim: "r"}}) {
				t.Fatalf("recovered %+v", out)
			}
			foreignStays("the start with the grant")
			v.mustUnprepare(poolDriver, "r")
			v.clean("unprepared")
			for range 2 {
				v.restart()
				foreignStays("a start without the grant")
			}
			if err := v.prepare(poolDriver, "n", fsGrant("n", true, state.AccessCached)); err == nil || !strings.Contains(err.Error(), "is a ext4 mount of "+loop.Path()) {
				t.Fatalf("prepare over the foreign mount: %v", err)
			}
			foreignStays("the failed Prepare")
			if err := k.Unmount(mnt); err != nil {
				t.Fatal(err)
			}
			v.mustPrepare(poolDriver, "n", fsGrant("n", true, state.AccessCached))
			v.mustUnprepare(poolDriver, "n")
			v.clean("unprepared again")
		})
	}
}

// TestForeignNodeMount checks which mounts in a mounts directory the driver
// may have made. It made a mount of the block device of the memdev that the
// path names, or of a loop device over it. A mount of a pmem block device
// that is gone counts as made by the driver too.
func TestForeignNodeMount(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialA, Pmem: gib})
	v.formatPmem("mem0", "ext4")
	v.formatPmem("mem1", "ext4")
	k := v.f.Kernel()
	deviceOf := func(uid string, serial uint64) *state.BlockDevice {
		t.Helper()
		req := poolReq(uid, 0, serial, state.ModeBlock, state.KindPoolPersistent)
		req.Asked.ReadOnly = true
		v.mustPrepare(poolDriver, uid, req)
		return v.grant(uid, 0).Got.BlockDevice
	}
	own, other := deviceOf("p", serialP), deviceOf("a", serialA)
	gone, file := filepath.Join(v.e.devRoot(), "pmem7"), filepath.Join(t.TempDir(), "pmem8")
	loopOver := func(backing string) string {
		t.Helper()
		loop, err := k.ConfigureLoop(backing, false)
		if err != nil {
			t.Fatal(err)
		}
		return loop.Path()
	}
	for _, path := range []string{gone, file} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	loopOwn, loopOther, loopFile, loopGone, loopReused := loopOver(own.Name), loopOver(other.Name), loopOver(file), loopOver(gone), loopOver(gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// The block device of loopReused is gone, and the block device of the
	// other memdev has its name now.
	v.f.Write("block/"+filepath.Base(loopReused)+"/loop/backing_file", "/"+filepath.Base(other.Name)+" (deleted)")
	snap, err := k.Observe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ownNum, otherNum := devNumOf(own.Dev), devNumOf(other.Dev)
	for _, c := range []struct {
		name, base, source, devNum string
		foreign                    bool
	}{
		{"the block device", "91-direct", own.Name, ownNum, false},
		{"btrfs on the block device", "91-direct", own.Name, "0:77", false},
		{"a loop device over the block device", "91-cached", loopOwn, "7:0", false},
		{"a block device that is gone", "91-direct", gone, "259:7", false},
		{"a block device that is gone, its name reused", "91-direct", other.Name, "259:7", false},
		{"a loop device over a block device that is gone", "91-cached", loopGone, "7:3", false},
		{"a loop device over a block device that is gone, its name reused", "91-cached", loopReused, "7:4", false},
		{"the block device of another memdev", "91-direct", other.Name, otherNum, true},
		{"btrfs on the block device of another memdev", "91-direct", other.Name, "0:77", true},
		{"a loop device over the block device of another memdev", "91-cached", loopOther, "7:1", true},
		{"a loop device over a file", "91-cached", loopFile, "7:2", true},
		{"a loop device at the path of access direct", "91-direct", loopOwn, "7:0", true},
		{"the block device at the path of access cached", "91-cached", own.Name, ownNum, true},
		{"another block device", "91-direct", "/dev/sda1", "8:1", true},
		{"no block device", "91-direct", "tmpfs", "0:78", true},
		{"a path without an access", "91", own.Name, ownNum, true},
		{"a path without a serial", "data-direct", own.Name, ownNum, true},
	} {
		mi := &kernel.MountInfo{Target: filepath.Join(v.e.opts.MountsDirs[state.SourcePool], c.base), Source: c.source, DevNum: c.devNum, Root: "/", FSType: "ext4"}
		if foreign := v.e.foreignNodeMount(snap, mi); foreign != c.foreign {
			t.Errorf("%s: foreign %v, want %v", c.name, foreign, c.foreign)
		}
		// A bind of a subdirectory is not a mount that the driver made,
		// except that btrfs shows the subvolume's path as the root.
		mi.Root = "/sub"
		if !v.e.foreignNodeMount(snap, mi) {
			t.Errorf("%s, a subdirectory: not foreign", c.name)
		}
		mi.FSType = "btrfs"
		if foreign := v.e.foreignNodeMount(snap, mi); foreign != c.foreign {
			t.Errorf("%s, a btrfs subvolume: foreign %v, want %v", c.name, foreign, c.foreign)
		}
	}
}

// TestRecoverForeignLoopFlags checks that a start leaves the read-only flag
// of the loop device of a foreign cached mount as it is, although the grants
// of the memdev is a writer.
func TestRecoverForeignLoopFlags(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "w", fsGrant("w", false, state.AccessCached))
	loop := foreignLoopMount(t, v, "w", false)
	if out := v.restart(); len(out.Unrestored) != 1 {
		t.Fatalf("recovered %+v", out)
	}
	if !v.f.IsReadOnly(loop.Path()) {
		t.Fatalf("the start made the foreign loop device %s writable", loop.Path())
	}
	if err := v.f.Kernel().Unmount(v.mount("w", 0).Path); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "w")
}

// TestRecoverForeignGoneNotMounted checks that a foreign mount that went
// away after a start is not replaced by a mount of the driver. The mount
// record stays FOREIGN until the Unprepare of its grants, so that the
// release does not meet a live mount that it skips.
func TestRecoverForeignGoneNotMounted(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
	g, mnt := v.grant("r", 0), v.mount("r", 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(g.Got.BlockDevice.Name, mnt, "ext4", false, []string{"dax=never"}); err != nil {
		t.Fatal(err)
	}
	v.restart()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	n := mountCalls(v)
	if out := v.restart(); len(out.Restored) != 0 {
		t.Fatalf("recovered %+v", out)
	}
	wantMountCalls(t, v, n)
	if g := v.grant("r", 0); g.State != state.GrantUnrestored {
		t.Fatalf("grant %s", g.State)
	}
	if m := v.records().Region(g.Got.Region).Mount(g.Got.Mount); m.State != state.MountForeign {
		t.Fatalf("mount %+v", m)
	}
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestPrepareForeignGoneNotMounted checks that a Prepare of another claim
// does not mount the driver's filesystem at a node mount whose record is
// FOREIGN, also after the foreign mount went away. The Prepare fails before
// it mounts anything, so the Unprepare of the unrestored grant finds no
// mount of the driver that holds the block device.
func TestPrepareForeignGoneNotMounted(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "r", fsGrant("r", true, state.AccessCached))
	g, mnt := v.grant("r", 0), v.mount("r", 0).Path
	k := v.f.Kernel()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	if err := k.FSMount(g.Got.BlockDevice.Name, mnt, "ext4", false, []string{"dax=never"}); err != nil {
		t.Fatal(err)
	}
	v.restart()
	if err := k.Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	n := mountCalls(v)
	if err := v.prepare(poolDriver, "n", fsGrant("n", true, state.AccessCached)); !errors.Is(err, errForeignMount) {
		t.Fatalf("prepare: %v", err)
	}
	wantMountCalls(t, v, n)
	v.mustUnprepare(poolDriver, "r")
	v.clean("unprepared")
}

// TestReleaseForeignAfterUnrestored checks the start that finds a foreign
// mount at a node mount that an earlier start left unrestored. The mount
// record becomes FOREIGN although the grants were unrestored already, so the
// release of one of two grants leaves the foreign mount and its loop device
// as they are.
func TestReleaseForeignAfterUnrestored(t *testing.T) {
	v := pmemEnv(t, "ext4")
	v.mustPrepare(poolDriver, "a", fsGrant("a", true, state.AccessCached))
	v.mustPrepare(poolDriver, "b", fsGrant("b", true, state.AccessCached))
	mnt := v.mount("a", 0).Path
	if err := v.f.Kernel().Unmount(mnt); err != nil {
		t.Fatal(err)
	}
	v.f.RenamePmem("region0", "pmem3", "259:9")
	if out := v.restart(); len(out.Unrestored) != 2 {
		t.Fatalf("recovered %+v", out)
	}
	v.f.RenamePmem("region0", "pmem0", "259:1")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	loop := mountForeignLoop(t, v, mnt, true)
	if out := v.restart(); len(out.Restored) != 0 {
		t.Fatalf("recovered %+v", out)
	}
	if m := v.mount("a", 0); m.State != state.MountForeign {
		t.Fatalf("mount %+v", m)
	}
	n := mountCalls(v)
	v.mustUnprepare(poolDriver, "a")
	if calls := mountCallsSince(v, n); len(calls) > 0 {
		t.Fatalf("calls %q of the release", calls)
	}
	if mi, _ := v.f.Kernel().Mounted(mnt); mi == nil || mi.SuperReadOnly() || v.f.IsReadOnly(loop.Path()) {
		t.Fatalf("the foreign mount was touched: %+v", mi)
	}
}

// TestRecoverKeptCutMount checks the recovery that keeps a grant of mode fs
// whose Prepare stopped right after it recorded its node mount, with a
// region of another memdev above its pmem region. The grant becomes
// JOURNALED and holds the region through its intent, so the node mount is
// not its any more: the mount record loses the grant as a user, and goes
// when no user is left. The repeated Prepare mounts it again.
func TestRecoverKeptCutMount(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialA})
	v.formatPmem("mem0", "ext4")
	ref := state.GrantRef{Claim: "c"}
	v.e.afterCommit = func() {
		if g := v.records().Grant(ref); g != nil && g.State == state.GrantRealising && g.Got.Mount != "" {
			panic(fake.ErrCut)
		}
	}
	req := fsGrant("c", true, "")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", req) }) {
		t.Fatal("not cut")
	}
	v.e.afterCommit = nil
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	above, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM})
	if err != nil {
		t.Fatal(err)
	}
	out := v.restart()
	if !slices.Contains(out.Kept, ref) {
		t.Fatalf("recovered %+v", out)
	}
	g := v.grant("c", 0)
	if g.State != state.GrantJournaled || g.Got.Mount != "" {
		t.Fatalf("grant %+v", g)
	}
	if reg := v.records().Region(g.Intent.Region); reg == nil || len(reg.Mounts) != 0 {
		t.Fatalf("region %+v", reg)
	}
	v.mustPrepare(poolDriver, "c", req)
	if err := k.DestroyRegion(context.Background(), above); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverKeptRealisedMount checks the recovery that keeps a grant of
// mode fs whose Prepare stopped after the grant became REALISED and before
// the preparation became PREPARED, with a region of another memdev above
// its pmem region. The realised grant stays as it is, and so does its node
// mount: the start's sweep does not unmount it, and the repeated Prepare
// reuses it.
func TestRecoverKeptRealisedMount(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialP, Pmem: gib}, fake.MemdevSpec{Serial: serialA})
	v.formatPmem("mem0", "ext4")
	ref := state.GrantRef{Claim: "c"}
	v.e.afterCommit = func() {
		r := v.records()
		if g := r.Grant(ref); g != nil && g.State == state.GrantRealised && !r.PreparationOf(ref).Prepared() {
			panic(fake.ErrCut)
		}
	}
	req := fsGrant("c", true, "")
	if !v.cut(func() { _ = v.prepare(poolDriver, "c", req) }) {
		t.Fatal("not cut")
	}
	v.e.afterCommit = nil
	k := v.f.Kernel()
	d, _ := k.RootDecoder("mem1", kernel.RegionRAM)
	above, err := k.CreateRegion(context.Background(), kernel.CreateRegionRequest{Memdev: "mem1", Decoder: d, Type: kernel.RegionRAM})
	if err != nil {
		t.Fatal(err)
	}
	out := v.restart()
	if !slices.Contains(out.Kept, ref) {
		t.Fatalf("recovered %+v", out)
	}
	g := v.grant("c", 0)
	if g.State != state.GrantRealised || g.Got.Mount == "" {
		t.Fatalf("grant %+v", g)
	}
	path := mountPathOf(v.records(), g)
	if mi, err := k.Mounted(path); err != nil || mi == nil {
		t.Fatalf("the node mount %s is gone: %+v, %v", path, mi, err)
	}
	v.mustPrepare(poolDriver, "c", req)
	if err := k.DestroyRegion(context.Background(), above); err != nil {
		t.Fatal(err)
	}
	v.mustUnprepare(poolDriver, "c")
	v.clean("unprepared")
}

// TestRecoverIdleMemdevGoneAndBack checks that an idle shared local memdev
// that was removed and plugged in again can be prepared. The start without the
// memdev deletes its hollow region and drops its record. If the deletion
// fails, the next start does both.
func TestRecoverIdleMemdevGoneAndBack(t *testing.T) {
	for _, deleteErr := range []error{nil, syscall.EBUSY} {
		v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.configure(func(o *Options) { sharedOptions(v, o) })
		v.mustPrepare(localDriver, "c1", sharedReq("c1"))
		v.mustUnprepare(localDriver, "c1")
		v.f.Unplug(serialL)
		if deleteErr != nil {
			v.f.FailWrite("bus/cxl/devices/decoder0.0/delete_region", deleteErr)
		}
		v.restart()
		m := v.records().Memdev(serialL)
		if deleteErr == nil && m != nil || deleteErr != nil && (m == nil || m.State != state.MemdevGone) {
			t.Errorf("delete error %v: memdev %+v after the start without it", deleteErr, m)
		}
		v.f.Plug(fake.MemdevSpec{Serial: serialL, Ram: gib})
		v.restart()
		v.mustPrepare(localDriver, "c2", sharedReq("c2"))
		v.mustUnprepare(localDriver, "c2")
		releaseIdleShared(v)
		v.clean("released")
	}
}

// TestRecoverOrderUnreadable checks a start that releases the cut Prepares of
// two memdevs while it cannot read the endpoint of the upper one. It cannot
// tell then which region is on top. It keeps both regions for the kubelet and
// leaves no hole in the decoders.
func TestRecoverOrderUnreadable(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialA}, fake.MemdevSpec{Serial: serialB})
	for _, c := range []struct {
		claim  string
		serial uint64
	}{{"a", serialA}, {"b", serialB}} {
		v.e.afterCommit = func() {
			if g := v.records().Grant(state.GrantRef{Claim: c.claim}); g != nil && g.State == state.GrantRealised {
				panic(fake.ErrCut)
			}
		}
		if !v.cut(func() {
			_ = v.prepare(poolDriver, c.claim, poolReq(c.claim, 0, c.serial, state.ModeDax, state.KindPool))
		}) {
			t.Fatal("not cut")
		}
		v.startEngine()
	}
	above, err := v.f.Kernel().RegionsAbove("mem0")
	if err != nil || len(above) != 1 {
		t.Fatalf("above mem0: %v %v", above, err)
	}
	uport := v.f.P("bus/cxl/devices/" + v.f.Kernel().Memdev(serialB).Endpoint + "/uport")
	target, err := os.Readlink(uport)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(uport), os.WriteFile(uport, nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	recoverUnchecked(t, v)
	if err := errors.Join(os.Remove(uport), os.Symlink(target, uport)); err != nil {
		t.Fatal(err)
	}
	if holes, err := v.f.Kernel().DecoderHoles("mem1"); err != nil || len(holes) > 0 {
		t.Fatalf("holes %v %v", holes, err)
	}
	if a, b := v.f.Kernel().Regions("mem0"), v.f.Kernel().Regions("mem1"); len(a) != 1 || len(b) != 1 {
		t.Fatalf("regions %v %v", a, b)
	}
	v.restart()
	v.clean("the next start")
}
