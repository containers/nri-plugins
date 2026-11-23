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

package main

// These tests cover the fencing modes, the exact check O5, the dnuma kind
// with its two claims, and the cpuset.mems coverage strings (A36-A40).

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	m "github.com/askervin/gofmbt/gofmbt"
)

// fencingConfig returns the full profile in a fencing mode. The profile
// has no "any" slots, because it is not online.
func fencingConfig(t *testing.T, mode FencingRun) *Config {
	t.Helper()
	cfg := testConfig(t, "full", false)
	cfg.Fencing = mode
	return cfg
}

// memsCase sets cpuset.mems.effective of one container in an observation.
// It also names the verdict that the check must give.
type memsCase struct {
	vm, pod, mems string
	status        VStatus
	want          string
}

func checkMemsCases(t *testing.T, s *State, cases []memsCase) {
	t.Helper()
	o := observation(t, s)
	v, _ := checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	for _, c := range cases {
		o := observation(t, s)
		ctrOf(t, o, c.vm, c.pod).MemsEffective = c.mems
		v, _ := checkState(s, o, "")
		if v.Status != c.status || !strings.Contains(v.Msg, c.want) {
			t.Errorf("%s %s %q: verdict %s %q, want %s with %q; diffs:\n  %s", c.vm, c.pod, c.mems, v.Status, v.Msg, c.status, c.want, strings.Join(v.Diffs, "\n  "))
		}
	}
}

// TestFencingExactAllowedMems checks that in allowed-mems mode each
// container gets exactly the DRAM nodes plus the nodes it claims. The test
// uses four kinds of container. One claims node 3 while node 2 is fenced
// and has memory. One claims node 2. One is a plain container. One is a
// dnuma container.
func TestFencingExactAllowedMems(t *testing.T) {
	cfg := fencingConfig(t, FencingAM)
	s := steps(t, newState(cfg), "create lnuma@vm0#0", "create xnuma-c@vm0#0", "create plain@vm0#0", "settle")
	if got := s.fenceNUMANodes(s.Drv[VM0].F); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("vm0 fenced %v, want [2 3]", got)
	}
	checkMemsCases(t, s, []memsCase{
		{"vm0", "mbt-xnuma-c", "0,1,3", VOK, "ok"},
		{"vm0", "mbt-xnuma-c", "0-3", VWait, "has fenced CXL node 2"},
		{"vm0", "mbt-xnuma-c", "0-1", VWait, "lacks its NUMA node 3"},
		{"vm0", "mbt-xnuma-c", "1,3", VWait, "lacks DRAM NUMA node 0"},
		{"vm0", "mbt-xnuma-c", "0,1,3,4", VWait, "has node 4"},
		{"vm0", "mbt-lnuma", "0-2", VOK, "ok"},
		{"vm0", "mbt-lnuma", "0-3", VWait, "has fenced CXL node 3"},
		{"vm0", "mbt-plain", "0-1", VOK, "ok"},
		{"vm0", "mbt-plain", "0,1,3", VWait, "has fenced CXL node 3"},
	})
	// A dnuma container claims both CXL nodes (A39).
	s = steps(t, newState(cfg), "create dnuma@vm1#0", "create plain@vm1#0", "settle")
	wantPhase(t, s, "dnuma@vm1#0", Running)
	if e, m := s.claimNUMANodes(cfg.slotIndex("dnuma@vm1#0")), s.memNUMANodes(VM1); e.String() != "2,3" || m.String() != "2,3" {
		t.Fatalf("E %s M %s, want 2,3 and 2,3", e, m)
	}
	checkMemsCases(t, s, []memsCase{
		{"vm1", "mbt-dnuma", "0-3", VOK, "ok"},
		{"vm1", "mbt-dnuma", "0-2", VWait, "lacks its NUMA node 3"},
		{"vm1", "mbt-dnuma", "0,1,3", VWait, "lacks its NUMA node 2"},
		{"vm1", "mbt-plain", "0-1", VOK, "ok"},
		{"vm1", "mbt-plain", "0-2", VWait, "has fenced CXL node 2"},
	})
	// A steered container gets its node and no CXL node that has no memory.
	s = steps(t, newState(cfg), "create lsteer@vm2#0", "create xnuma-c@vm2#0", "settle")
	checkMemsCases(t, s, []memsCase{
		{"vm2", "mbt-lsteer", "0,2", VOK, "ok"},
		{"vm2", "mbt-lsteer", "0-2", VOK, "ok"},
		{"vm2", "mbt-lsteer", "0", VWait, "lacks its NUMA node 2"},
	})
	s = steps(t, newState(cfg), "create lsteer@vm2#0", "settle")
	checkMemsCases(t, s, []memsCase{
		{"vm2", "mbt-lsteer", "0,2,3", VWait, "has CXL node 3"},
	})
	// A held numa lease lends its node to the lease container and to its
	// companion container.
	s = steps(t, newState(cfg), "create lease@vm1#0", "settle", "lease-get lease@vm1#0 numa", "settle")
	checkMemsCases(t, s, []memsCase{
		{"vm1", "mbt-lease", "0-2", VOK, "ok"},
		{"vm1", "mbt-lease", "0-1", VWait, "lacks its NUMA node 2"},
		{"vm1", "cxl-lease", "0-2", VWait, "has fenced CXL node 2"},
	})
}

// TestFencingRule checks memsRule directly. A node in FMaybe may be in the
// allowed set or out of it. A node without memory is never in the set.
func TestFencingRule(t *testing.T) {
	d := numaSetOf([]int{0, 1})
	n2, n3 := numaBit(2), numaBit(3)
	for _, c := range []struct {
		mode           FenceMode
		e, f, fm, m    numaSet
		steered, loose bool
		must, allowed  string
	}{
		{FenceAM, 0, n2, 0, n2, false, false, "0,1", "0,1"},
		{FenceAM, n3, n2 | n3, 0, n2 | n3, false, false, "0,1,3", "0,1,3"},
		{FenceAM, 0, 0, n2, n2, false, false, "0,1", "0,1,2"},
		{FenceAM, 0, 0, 0, n3, false, false, "0,1,3", "0,1,3"}, // (M \ F)
		{FenceNone, 0, 0, 0, n2 | n3, false, false, "0,1,2,3", "0,1,2,3"},
		{FenceNone, n2, 0, 0, n2, false, false, "0,1,2", "0,1,2"},
		{FenceNone, n2, 0, 0, n2 | n3, true, false, "2", "0,1,2,3"},
		{FenceNone, 0, 0, 0, n2, false, true, "0,1", "0,1,2"},
		{FenceAM, n2, n2, 0, n2, true, false, "2", "0,1,2"},
	} {
		r := memsRule(c.mode, d, c.e, c.f, c.fm, c.m, c.steered, c.loose)
		if r.must.String() != c.must || r.allowed.String() != c.allowed {
			t.Errorf("%+v: %s, want %s and at most %s", c, r, c.must, c.allowed)
		}
	}
}

// TestFencingExactNone checks that in mode none every container gets the
// DRAM nodes plus all nodes with memory, whatever it claims.
func TestFencingExactNone(t *testing.T) {
	cfg := fencingConfig(t, FencingNone)
	s := steps(t, newState(cfg), "create lnuma@vm0#0", "create xnuma-c@vm0#0", "create plain@vm0#0", "settle")
	for v := VM(0); v < nVMs; v++ {
		if s.Drv[v].F != 0 || s.Drv[v].FMaybe != 0 {
			t.Fatalf("driver %s fences %v %v with fencing none", v, s.fenceNUMANodes(s.Drv[v].F), s.fenceNUMANodes(s.Drv[v].FMaybe))
		}
	}
	checkMemsCases(t, s, []memsCase{
		{"vm0", "mbt-plain", "0-3", VOK, "ok"},
		{"vm0", "mbt-plain", "0-1", VWait, "lacks CXL NUMA node 2 with memory"},
		{"vm0", "mbt-xnuma-c", "0,1,3", VWait, "lacks CXL NUMA node 2 with memory"},
		{"vm0", "mbt-lnuma", "0-3", VOK, "ok"},
	})
	s = steps(t, newState(cfg), "create lease@vm1#0", "create dnuma@vm1#0", "settle", "lease-get lease@vm1#0 numa", "settle")
	checkMemsCases(t, s, []memsCase{
		{"vm1", "mbt-dnuma", "0-3", VOK, "ok"},
		{"vm1", "mbt-dnuma", "0-2", VWait, "lacks its NUMA node 3"},
		{"vm1", "mbt-lease", "0-3", VOK, "ok"},
		{"vm1", "mbt-lease", "0-2", VWait, "lacks CXL NUMA node 3 with memory"},
		{"vm1", "cxl-lease", "0-3", VOK, "ok"},
	})
	// A node without memory is never in the set.
	s = steps(t, newState(cfg), "create plain@vm2#0", "settle")
	checkMemsCases(t, s, []memsCase{
		{"vm2", "mbt-plain", "0-1", VOK, "ok"},
		{"vm2", "mbt-plain", "0-2", VWait, "has CXL node 2"},
	})
}

// TestFencingSwitch checks that fencing-switch flips the mode and restarts
// every driver (A37). The containers that exist at the switch to none stay
// loose until the test creates them again. After the switch back, every
// container is exact again.
func TestFencingSwitch(t *testing.T) {
	sw := mustAct(t, fencingConfig(t, FencingSwitch), "fencing-switch")
	if s := newState(fencingConfig(t, FencingAM)); s.allowed(sw) || slices.Contains(allActs(s.cfg), sw) {
		t.Fatalf("fencing-switch without --fencing switch")
	}
	cfg := fencingConfig(t, FencingSwitch)
	if !slices.Contains(allActs(cfg), sw) {
		t.Fatalf("no fencing-switch with --fencing switch")
	}
	// A window allows one fencing-switch, also after its other steps.
	steps(t, newState(cfg), "fencing-switch", "!fencing-switch", "create plain@vm0#0", "!fencing-switch", "settle", "fencing-switch")
	s := steps(t, newState(cfg), "create lnuma@vm0#0", "create plain@vm0#0", "create lsteer@vm2#0", "create lease@vm1#0", "settle", "lease-get lease@vm1#0 numa", "settle")
	if s.Fence != FenceAM || s.Drv[VM0].F == 0 {
		t.Fatalf("switch starts in allowed-mems:\n%s", s.dump())
	}
	n := steps(t, s, "fencing-switch")
	for v := VM(0); v < nVMs; v++ {
		d := &n.Drv[v]
		if !d.Restarted || d.PodGen != s.Drv[v].PodGen+1 || d.F != 0 || d.FMaybe != 0 || d.PodBefore != s.Drv[v].Pod {
			t.Fatalf("driver %s after the switch: %+v", v, *d)
		}
	}
	if n.Fence != FenceNone || !slotOf(t, n, "plain@vm0#0").Loose || !slotOf(t, n, "lease@vm1#0").CompLoose || slotOf(t, n, "lsteer@vm2#0").Steer != SteerOff {
		t.Fatalf("after the switch to none:\n%s", n.dump())
	}
	// A driver kill in the window leaves an armed watcher, so no switch is
	// allowed.
	steps(t, n, "driver-kill vm1", "!fencing-switch")
	n = steps(t, n, "settle")
	checkMemsCases(t, n, []memsCase{
		{"vm0", "mbt-plain", "0-1", VOK, "ok"}, // the set from allowed-mems
		{"vm0", "mbt-plain", "0-2", VOK, "ok"}, // the set without fencing
		{"vm0", "mbt-plain", "0,2", VWait, "lacks DRAM NUMA node 1"},
		{"vm0", "mbt-plain", "0,1,3", VWait, "has CXL node 3"},
		{"vm1", "cxl-lease", "0-1", VOK, "ok"},
		{"vm1", "cxl-lease", "0-2", VOK, "ok"},
		{"vm2", "mbt-lsteer", "0,2", VOK, "ok"}, // the set that its manager gives
	})
	// A container that the test creates again is exact.
	n = steps(t, n, "crash plain@vm0#0", "settle")
	if slotOf(t, n, "plain@vm0#0").Loose || !slotOf(t, n, "lnuma@vm0#0").Loose {
		t.Fatalf("after the crash:\n%s", n.dump())
	}
	checkMemsCases(t, n, []memsCase{
		{"vm0", "mbt-plain", "0-2", VOK, "ok"},
		{"vm0", "mbt-plain", "0-1", VWait, "lacks CXL NUMA node 2 with memory"},
	})
	// After the switch back, the first fence pass makes every container exact.
	n = steps(t, n, "fencing-switch", "settle")
	if n.Fence != FenceAM || slotOf(t, n, "lnuma@vm0#0").Loose || slotOf(t, n, "lease@vm1#0").CompLoose {
		t.Fatalf("after the switch to allowed-mems:\n%s", n.dump())
	}
	if got := n.fenceNUMANodes(n.Drv[VM0].F); !slices.Equal(got, []int{2}) {
		t.Fatalf("vm0 fenced %v after the switch, want [2] (reseeded)", got)
	}
	checkMemsCases(t, n, []memsCase{
		{"vm0", "mbt-plain", "0-1", VOK, "ok"},
		{"vm0", "mbt-plain", "0-2", VWait, "has fenced CXL node 2"},
		{"vm1", "cxl-lease", "0-2", VWait, "has fenced CXL node 2"},
	})
	// C2: the switch counts as a fault of every pod, with its direction.
	fc := faultContext(s, sw)
	if !slices.Contains(fc, "fault fencing-switch>none plain") || !slices.Contains(fc, "fault fencing-switch>none lease-numa") {
		t.Fatalf("C2 of the switch: %q", fc)
	}
	if fc := faultContext(n, sw); !slices.Contains(fc, "fault fencing-switch>none lnuma") {
		t.Fatalf("C2 of the switch back: %q", fc)
	}
}

// TestFencingSwitchAfterHoleClears checks a blocked pod whose hole is
// cleared in the window of a switch to none. Kubelet's retry can create its
// container before the switch, so the container may keep the cpuset.mems
// from allowed-mems (A37).
func TestFencingSwitchAfterHoleClears(t *testing.T) {
	cfg := testConfig(t, "full", true)
	cfg.Fencing = FencingSwitch
	s := steps(t, newState(cfg),
		"create xnuma-a@vm2#0", "settle", "create sdax-a@vm2#0", "settle", // vm2/hb0 [a-pooled0,a-shared0]
		"delete xnuma-a@vm2#0", "settle", // [hole,a-shared0]
		"create xdax-a@vm2#0", "settle") // blocked
	wantPhase(t, s, "xdax-a@vm2#0", Blocked)
	s = steps(t, s, "delete sdax-a@vm2#0", "fencing-switch", "settle")
	wantPhase(t, s, "xdax-a@vm2#0", Unblocking)
	n, err := applyAdoption(s, "phase=xdax-a@vm2#0:running stack=vm2/hb0:a-pooled0")
	if err != nil {
		t.Fatal(err)
	}
	n = steps(t, n, "create lnuma@vm2#0", "settle") // memory on node 2
	checkMemsCases(t, n, []memsCase{
		{"vm2", "mbt-xdax-a", "0-1", VOK, "ok"}, // created before the switch
		{"vm2", "mbt-xdax-a", "0-2", VOK, "ok"}, // created after it
		{"vm2", "mbt-xdax-a", "0,2", VWait, "lacks DRAM NUMA node 1"},
	})
}

// TestFencingExecutorEvidence checks the executor side of A36-A39. The done
// line of fencing-switch names the new mode. The driver log names the
// driver's mode. In mode none, a lease-put narrows nothing. The check
// fails on a driver that narrows (A38).
func TestFencingExecutorEvidence(t *testing.T) {
	cfg := fencingConfig(t, FencingSwitch)
	s := steps(t, newState(cfg), "create lnuma@vm1#0", "settle")
	sw := mustAct(t, cfg, "fencing-switch")
	n := s.apply(sw)
	e := expectDone(s, n, sw, int(n.Steps))
	for _, c := range []struct {
		js     string
		status VStatus
	}{{`{"fencing":"none"}`, VOK}, {`{}`, VFail}, {`{"fencing":"allowed-mems"}`, VFail}} {
		d, err := parseDone(0, []byte(c.js))
		if err != nil {
			t.Fatal(err)
		}
		if v := checkDone(e, d); v.Status != c.status {
			t.Fatalf("done %s: %s %q, want %s", c.js, v.Status, v.Msg, c.status)
		}
	}
	// A requester that the test creates in mode none is not loose.
	n = steps(t, n, "settle", "create lease@vm1#0", "settle", "lease-get lease@vm1#0 numa", "settle", "lease-put lease@vm1#0", "settle")
	o := observation(t, n)
	v, _ := checkState(n, o, "")
	wantVerdict(t, v, VOK, "ok")
	ctrOf(t, o, "vm1", "mbt-lease").MemsEffective = "0-1" // a revoke that narrows the set (A38)
	v, _ = checkState(n, o, "")
	wantVerdict(t, v, VWait, "lacks CXL NUMA node 2 with memory")
	o = observation(t, n)
	am := "allowed-mems"
	o.VMs["vm2"].DriverLog.Fencing = &am
	v, _ = checkState(n, o, "")
	wantVerdict(t, v, VWait, "driver vm2: fencing allowed-mems, want none")
	o.VMs["vm2"].DriverLog.Fencing = nil
	v, _ = checkState(n, o, "")
	wantVerdict(t, v, VWait, "driver vm2: fencing not logged, want none")
	// The executor reports two claims for a dnuma pod. Claim c0 is local and
	// has a null attached field. Claim c1 is c-pooled0.
	s = steps(t, newState(fencingConfig(t, FencingAM)), "create dnuma@vm0#0", "settle")
	o = observation(t, s)
	p := podOf(t, o, "dnuma@vm0#0")
	p.Claims[0].Attached = nil
	p.Claims[0].Devices[0].Pool = "vm0-cxl"
	p.Claim = &p.Claims[0]
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
}

// TestDualOccupancy checks the kind dnuma. A dnuma pod claims one local
// block and c-pooled0. It stays Pending until both are free and waits for
// both at once. Then it runs with both regions and gets the environment
// of both claims.
func TestDualOccupancy(t *testing.T) {
	cfg := fencingConfig(t, FencingAM)
	i := cfg.slotIndex("dnuma@vm1#0")
	if i < 0 || cfg.slotIndex("dnuma@vm0#0") < 0 || cfg.slotIndex("xnuma-c@vm0#0") < 0 || cfg.slotIndex("xnuma-c@vm2#0") < 0 {
		t.Fatalf("profile full without the slots of A39")
	}
	if sl := &cfg.Slots[i]; sl.KindName() != "dnuma" || sl.Label() != "dnuma_vm1_0" || sl.Dev != pooledDev(PoolC) || !sl.holdsRes(localRes(VM1)) {
		t.Fatalf("slot %+v", *sl)
	}
	// vm1 has two blocks. Two pods take them, so dnuma waits for a block.
	s := steps(t, newState(cfg), "create lnuma@vm1#0", "create ldax@vm1#0", "settle", "create dnuma@vm1#0")
	wantPhase(t, s, "dnuma@vm1#0", Pending)
	// The dnuma pod waits for both resources, so no other claim may take
	// either of them.
	s = steps(t, s, "!create xnuma-c@vm0#0", "!create ldax@vm1#1", "settle")
	// When a block goes, the dnuma pod gets both resources.
	s = steps(t, s, "delete lnuma@vm1#0")
	wantPhase(t, s, "dnuma@vm1#0", Starting)
	s = steps(t, s, "settle")
	wantPhase(t, s, "dnuma@vm1#0", Running)
	wantStack(t, s, stackIndex(VM1, HB0), "[local]")
	wantStack(t, s, stackIndex(VM1, HB1), "[c-pooled0]")
	if held, _ := s.localUse(VM1); held != 2 {
		t.Fatalf("vm1 local blocks %d, want 2", held)
	}
	// The dnuma pod holds c-pooled0, so xnuma-c waits.
	s = steps(t, s, "create xnuma-c@vm2#0")
	wantPhase(t, s, "xnuma-c@vm2#0", Pending)
	s = steps(t, s, "settle")
	o := observation(t, s)
	v, _ := checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	// The environment has the variables of both claims (O6).
	in := o.Inspect["dnuma@vm1#0"]
	if in == nil || in.Env["CXL_C1EE2001_NUMA_NODE"] != "3" || in.Env["CXL_C100E2E1_NUMA_NODE"] != "2" || in.Env["CXL_C1EE2001_SIZE"] != "268435456" {
		t.Fatalf("env %v", in)
	}
	o.Inspect["dnuma@vm1#0"].Env["CXL_C100E2E1_NUMA_NODE"] = "3"
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VFail, "CXL_C100E2E1_NUMA_NODE=3, want 2")
	// The pod needs both claims, in either order.
	o = observation(t, s)
	p := podOf(t, o, "dnuma@vm1#0")
	p.Claims[0], p.Claims[1] = p.Claims[1], p.Claims[0]
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	p.Claims = p.Claims[:1]
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VFail, "want its two (A39)")
	// The local claim is in state.json and the pool claim is in the pool
	// state.
	o = observation(t, s)
	st := o.VMs["vm1"].State
	st.Prepared[localDriver] = slices.DeleteFunc(st.Prepared[localDriver], func(u string) bool { return strings.HasSuffix(u, "-local") })
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VWait, "of cxl.nri.io is not prepared")
	// Both nodes need a MemTotal.
	o = observation(t, s)
	o.VMs["vm1"].Nodes["3"] = ObsNUMANode{MemTotal: 0}
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VWait, "vm1: NUMA node 3 MemTotal 0")
	// A delete frees both regions, and the waiter of c-pooled0 gets it.
	s = steps(t, s, "delete dnuma@vm1#0")
	wantPhase(t, s, "xnuma-c@vm2#0", Starting)
	s = steps(t, s, "settle")
	wantStack(t, s, stackIndex(VM1, HB1), "[]")
	if held, _ := s.localUse(VM1); held != 1 {
		t.Fatalf("vm1 local blocks %d, want 1", held)
	}
	// A crash restarts the pod like lnuma. The model has no write or read
	// for it.
	s = steps(t, s, "create dnuma@vm0#0", "settle")
	wantPhase(t, s, "dnuma@vm0#0", Pending) // (xnuma-c holds c-pooled0)
	s = steps(t, s, "delete xnuma-c@vm2#0", "settle", "crash dnuma@vm0#0", "settle")
	if ss := slotOf(t, s, "dnuma@vm0#0"); ss.Phase != Running || ss.Restarts != 1 {
		t.Fatalf("dnuma after its crash: %+v", *ss)
	}
	if slices.Contains(allActs(cfg), mustAct(t, cfg, "write dnuma@vm0#0")) {
		t.Fatalf("write of dnuma generated")
	}
}

// TestDualNeverBlocked checks that a dnuma pod is never Blocked. The model
// has no step after which a decoder hole could refuse a Prepare of the
// pod. It also allows no delete before the pod is bound.
func TestDualNeverBlocked(t *testing.T) {
	cfg := fencingConfig(t, FencingAM)
	s := steps(t, newState(cfg), "create xnuma-c@vm0#0", "settle", "create sdax-c@vm0#0", "settle", "delete xnuma-c@vm0#0", "settle")
	wantStack(t, s, stackIndex(VM0, HB1), "[hole,c-shared0]")
	if a := mustAct(t, cfg, "create dnuma@vm0#0"); !s.allowed(a) || s.enabled(a) {
		t.Fatalf("create dnuma over a hole: allowed %v enabled %v", s.allowed(a), s.enabled(a))
	}
	// When the hole clears, the create is fine.
	s = steps(t, s, "delete sdax-c@vm0#0", "settle", "create dnuma@vm0#0")
	// The model does not delete the pod before it is bound.
	s = steps(t, s, "!delete dnuma@vm0#0", "settle", "delete dnuma@vm0#0", "settle")
	// A step in the same window could make a hole before the Prepare. So
	// the model refuses the create.
	steps(t, s, "create xnuma-c@vm0#0", "settle", "create sdax-c@vm0#0", "settle", "delete xnuma-c@vm0#0", "!create dnuma@vm0#0")
	// A controller kill while the pod starts leaves both claims prepared
	// or neither of them.
	cfg2 := testConfig(t, "full", true)
	s = steps(t, newState(cfg2), "create dnuma@vm1#0", "ctrl-kill c", "settle")
	for _, a := range alts(s) {
		ss := slotOf(t, a, "dnuma@vm1#0")
		pool, local := a.Stacks[stackIndex(VM1, HB1)].contains(devKey(pooledDev(PoolC))), a.Stacks[stackIndex(VM1, HB0)].contains(rkLocal)
		if pool != local || (ss.Phase == Running) != pool {
			t.Fatalf("an outcome with one claim prepared:\n%s", a.dump())
		}
	}
	if len(alts(s)) < 2 {
		t.Fatalf("want both outcomes of the kill, got %d", len(alts(s)))
	}
}

// TestMemsStrings checks the cpuset.mems strings of a settle (A40). The
// planner gets them as C2 strings.
func TestMemsStrings(t *testing.T) {
	cfg := fencingConfig(t, FencingAM)
	s := steps(t, newState(cfg), "create lnuma@vm0#0", "create xnuma-c@vm0#0", "create plain@vm0#0", "settle")
	got := memsStrings(s)
	want := []string{"mems|am|e=-|f=2,3|m=2,3", "mems|am|e=2|f=2,3|m=2,3", "mems|am|e=3|f=2,3|m=2,3"}
	if !slices.Equal(got, want) {
		t.Fatalf("mems strings %q, want %q", got, want)
	}
	s = steps(t, newState(cfg), "create dnuma@vm1#0", "settle")
	if got, want := memsStrings(s), []string{"mems|am|e=2,3|f=2,3|m=2,3"}; !slices.Equal(got, want) {
		t.Fatalf("mems strings %q, want %q", got, want)
	}
	cfg = fencingConfig(t, FencingNone)
	s = steps(t, newState(cfg), "create xnuma-c@vm0#0", "create plain@vm2#0", "settle")
	if got, want := memsStrings(s), []string{"mems|none|e=-|f=-|m=-", "mems|none|e=3|f=-|m=3"}; !slices.Equal(got, want) {
		t.Fatalf("mems strings %q, want %q", got, want)
	}
	mm := newMbtModel(cfg)
	cs := newCovStrings(mm, Coverage{W: [4]int{1, 2, 1, 0}})
	n := steps(t, newState(cfg), "create xnuma-c@vm0#0")
	settle := Act{Verb: VSettle, Slot: -1, VM: VMAny, Pool: noPool}
	strs := cs.computeStep(m.NewStep(n, mm.actions[mm.byAct[settle]], n.apply(settle)))
	if !slices.Contains(strs, "C2.0|mems|none|e=3|f=-|m=3") || !slices.Contains(strs, "C2.1|mems|none|e=3|f=-|m=3") {
		t.Fatalf("settle step strings %q", strs)
	}
}

// TestFencingHeaderAndExpectation checks that the fencing mode is in the
// header of the steps file and in the expectations (A36).
func TestFencingHeaderAndExpectation(t *testing.T) {
	fs := flag.NewFlagSet("online", flag.ContinueOnError)
	var c commonFlags
	c.register(fs, true)
	if err := fs.Parse([]string{"--fencing", "switch"}); err != nil {
		t.Fatal(err)
	}
	o, err := c.options(true, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if o.cfg.Fencing != FencingSwitch || !strings.Contains(o.header, "--fencing switch") {
		t.Fatalf("fencing %s, header %q", o.cfg.Fencing, o.header)
	}
	// A replay takes the mode from the header. A file without a mode uses
	// allowed-mems.
	fs2 := flag.NewFlagSet("online", flag.ContinueOnError)
	var c2 commonFlags
	c2.register(fs2, true)
	_, header := readSteps("# mbt-cxl online\n# " + o.header + "\nsettle\n")
	if err := applyHeader(fs2, header, &bytes.Buffer{}); err != nil || c2.fencing != "switch" {
		t.Fatalf("fencing %q from the header (%v)", c2.fencing, err)
	}
	if err := fs.Parse([]string{"--fencing", "both"}); err == nil {
		if _, err := c.options(true, &bytes.Buffer{}); err == nil {
			t.Fatalf("--fencing both accepted")
		}
	}
	// The expectation of a state after a switch to none keeps its mode.
	cfg := fencingConfig(t, FencingSwitch)
	s := steps(t, newState(cfg), "create plain@vm0#0", "create lease@vm1#0", "settle", "lease-get lease@vm1#0 dax", "fencing-switch", "settle")
	e := s.expect(int(s.Steps), "settle")
	js, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var back Expectation
	if err := json.Unmarshal(js, &back); err != nil {
		t.Fatal(err)
	}
	r, err := back.state()
	if err != nil {
		t.Fatal(err)
	}
	if r.Fence != FenceNone || !slotOf(t, r, "plain@vm0#0").Loose || !slotOf(t, r, "lease@vm1#0").CompLoose {
		t.Fatalf("round trip:\n%s\nfrom %s", r.dump(), js)
	}
	if r.key() != s.key() {
		t.Fatalf("keys differ after the round trip:\n%s\n%s", r.dump(), s.dump())
	}
}

// TestStepsFileHeader checks how a replay and generate --from take the
// model from the steps file header. The --fencing and --reboot flags in
// the header also configure the cluster (code.var.sh). If the command line
// contradicts them, the result is an error. The header does not replace
// the command line flags. A header without these flags does not come from
// this mbt-cxl. A file without a header takes the model from the command
// line.
func TestStepsFileHeader(t *testing.T) {
	parse := func(header string, args ...string) (*commonFlags, error) {
		t.Helper()
		fs := flag.NewFlagSet("online", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		c := &commonFlags{}
		c.register(fs, true)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		_, h := readSteps(header + "settle\n")
		return c, applyHeader(fs, h, io.Discard)
	}
	const hdr = "# mbt-cxl online seed=1\n# --profile full --seed 1 --avoid \"\" --fencing switch --reboot=guest --steps 9\n"
	const old = "# mbt-cxl online seed=1\n# --profile full --seed 1 --avoid \"\" --steps 9\n"
	for _, tc := range []struct {
		header  string
		args    []string
		err     string
		fencing string
		reboot  string
	}{
		{hdr, nil, "", "switch", "guest"},
		{hdr, []string{"--fencing=switch", "--reboot=guest"}, "", "switch", "guest"},
		{hdr, []string{"--fencing", "none"}, "--fencing=none of the command line, but the steps file is of --fencing=switch", "", ""},
		{hdr, []string{"--reboot=qemu"}, "--reboot=qemu of the command line, but the steps file is of --reboot=guest", "", ""},
		// An empty MBT_REBOOT cannot run a file with reboots.
		{hdr, []string{"--reboot="}, "--reboot= of the command line, but the steps file is of --reboot=guest", "", ""},
		// A header without these flags does not come from this mbt-cxl.
		{old, nil, "the header of the steps file has no --", "", ""},
		{old, []string{"--fencing", "allowed-mems", "--reboot="}, "the header of the steps file has no --", "", ""},
		{"", []string{"--fencing", "none", "--reboot=qemu"}, "", "none", "qemu"},
	} {
		c, err := parse(tc.header, tc.args...)
		switch {
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%q %v: error %v, want %q", tc.header, tc.args, err, tc.err)
		case tc.err == "" && err != nil:
			t.Errorf("%q %v: %v", tc.header, tc.args, err)
		case tc.err == "" && (c.fencing != tc.fencing || c.reboot != tc.reboot):
			t.Errorf("%q %v: --fencing %q --reboot %q, want %q %q", tc.header, tc.args, c.fencing, c.reboot, tc.fencing, tc.reboot)
		}
	}
	// The other model flags in the header replace the command line flags
	// and print a message. The command line keeps --steps, --seed and the
	// facts about the cluster (--local-blocks).
	fs := flag.NewFlagSet("online", flag.ContinueOnError)
	var c commonFlags
	c.register(fs, true)
	if err := fs.Parse([]string{"--profile", "full", "--steps", "7", "--avoid", "crash"}); err != nil {
		t.Fatal(err)
	}
	_, h := readSteps("# mbt-cxl online seed=1\n# --profile small --seed 9 --avoid \"\" --avoid-holes=true --local-blocks vm2=8,vm1=1,vm0=2 --steps 40 --plan-ahead=true --fencing allowed-mems --reboot=\nsettle\n")
	var msgs bytes.Buffer
	if err := applyHeader(fs, h, &msgs); err != nil {
		t.Fatal(err)
	}
	if c.profile != "small" || c.avoid != "" || !c.avoidHoles || c.localBlocks != "vm2=8,vm1=2,vm0=2" || c.steps != 7 || c.seed != 0 {
		t.Fatalf("flags %+v", c)
	}
	if !strings.Contains(msgs.String(), `--profile "full" of the command line replaced by "small"`) {
		t.Fatalf("no message: %q", msgs.String())
	}
	// online --replay and generate --from refuse to start on a contradiction.
	file := filepath.Join(t.TempDir(), "mbt-steps.txt")
	if err := os.WriteFile(file, []byte(hdr+"settle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"online", "--replay", file, "--fencing", "none"}, {"generate", "--from", file, "--reboot=qemu"}} {
		var out, errb bytes.Buffer
		if rc := run(args, strings.NewReader(""), &out, &errb); rc != 2 || !strings.Contains(errb.String(), "configures the cluster too") {
			t.Fatalf("%v: exit %d, %q", args, rc, errb.String())
		}
	}
}
