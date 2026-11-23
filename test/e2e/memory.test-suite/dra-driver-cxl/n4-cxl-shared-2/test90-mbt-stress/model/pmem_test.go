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

// These tests cover the persistent devices (A22-A27): the model rules, the
// oracle invariants P1-P11, the generation limits and determinism.

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func pdevOf(s *State, d DevID) *PDev { return &s.PDev[pmemIndex(d)] }

// doneOf applies a non-settle action to a state. It runs the action against
// the simulated SUT, which takes the state as its truth, and checks the
// done observation. It returns the new state and the observation.
func doneOf(t *testing.T, s *State, line string) (*State, *DoneObs) {
	t.Helper()
	a := mustAct(t, s.cfg, line)
	if !s.enabled(a) {
		t.Fatalf("%q not enabled in\n%s", line, s.dump())
	}
	n := s.apply(a)
	sm := newSim(s.cfg, 1)
	sm.truth = s
	d := sm.do(int(n.Steps), a)
	if v := checkDone(expectDone(s, n, a, int(n.Steps)), d); v.Status != VOK {
		t.Fatalf("%s: %s", line, v.Msg)
	}
	return adoptDone(n, a, d), d
}

// TestPmemWriterFirst checks a writer that comes first. Its Prepare makes
// the namespace on a fresh device. Then pwrite img puts the erofs and the
// token on the device. A reader that comes later mounts the device and
// reads the token. This works also on another VM, because both VMs use one
// pair of backing files.
func TestPmemWriterFirst(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "settle")
	wantPhase(t, s, "pwr-c@vm0#0", Running)
	if pd := pdevOf(s, cPmem0); pd.NS != TriYes || pd.FS != TriNo || pd.Raw != tokZero {
		t.Fatalf("after the writer's Prepare: %+v", *pd)
	}
	wantStack(t, s, stackIndex(VM0, HB1), "[c-pmem0]")
	s, d := doneOf(t, s, "pwrite pwr-c@vm0#0 img")
	tok := "mbt-" + strconv.Itoa(int(s.Steps))
	if d.Status != 0 || d.Text == nil || *d.Text != tok {
		t.Fatalf("pwrite: %+v", d)
	}
	if pd := pdevOf(s, cPmem0); pd.FS != TriYes || pd.Tok.Text != tok || pd.Raw.Text != tok {
		t.Fatalf("after pwrite: %+v", *pd)
	}
	// A reader cannot have the device while the writer holds it.
	s = steps(t, s, "create pfsd-c@vm2#0", "settle")
	wantPhase(t, s, "pfsd-c@vm2#0", Pending)
	s = steps(t, s, "delete pwr-c@vm0#0", "settle")
	wantPhase(t, s, "pfsd-c@vm2#0", Running)
	wantStack(t, s, stackIndex(VM2, HB1), "[c-pmem0]")
	wantStack(t, s, stackIndex(VM0, HB1), "[]")
	s, d = doneOf(t, s, "pread pfsd-c@vm2#0")
	if d.Text == nil || *d.Text != tok {
		t.Fatalf("pread: %+v", d)
	}
	// A read-only claim refuses writes and changes nothing (P11).
	n, d := doneOf(t, s, "pwrite pfsd-c@vm2#0 img")
	if d.Status == 0 || n.PDev != s.PDev {
		t.Fatalf("pwrite on a reader: status %d, %+v", d.Status, n.PDev)
	}
	// A pfsc reader on the same VM makes a second node mount (cached) and
	// uses the same region.
	s = steps(t, s, "create pfsc-c@vm2#0", "settle")
	wantPhase(t, s, "pfsc-c@vm2#0", Running)
	wantStack(t, s, stackIndex(VM2, HB1), "[c-pmem0]")
}

// TestPmemReaderBeforeWriter checks a reader that comes before any writer.
// The driver refuses the reader because the device has no namespace. The
// reader keeps its share and so keeps every writer out. It stays Refused
// until the test deletes it. Then the writer gets the device. The pbad
// config makes the driver refuse the reader without making a region.
func TestPmemReaderBeforeWriter(t *testing.T) {
	s := stateAfter(t, "fullp", true, "create pfsd-c@vm1#0", "create pbad-c@vm0#0", "settle")
	wantPhase(t, s, "pfsd-c@vm1#0", Refused)
	wantPhase(t, s, "pbad-c@vm0#0", Refused)
	wantStack(t, s, stackIndex(VM1, HB1), "[]")
	s = steps(t, s, "create pwr-c@vm2#0", "settle", "kubelet-restart vm1", "driver-kill vm1", "settle")
	wantPhase(t, s, "pwr-c@vm2#0", Pending)
	wantPhase(t, s, "pfsd-c@vm1#0", Refused)
	if pdevOf(s, cPmem0).NS != TriNo {
		t.Fatalf("the namespace came without a writer")
	}
	// The oracle accepts Refused, fails on Running and waits while the
	// event is missing.
	o := observation(t, s)
	v, _ := checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	o = observation(t, s)
	podOf(t, o, "pfsd-c@vm1#0").Events, podOf(t, o, "pfsd-c@vm1#0").Event = nil, nil
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VWait, `no Warning event with "no fsdax namespace"`)
	o = observation(t, s)
	podOf(t, o, "pbad-c@vm0#0").Phase = "Running"
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VFail, "Running, but its Prepare must be refused (writable only exclusively)")
	s = steps(t, s, "delete pfsd-c@vm1#0", "delete pbad-c@vm0#0", "settle")
	wantPhase(t, s, "pwr-c@vm2#0", Running)
	if pdevOf(s, cPmem0).NS != TriYes {
		t.Fatalf("no namespace after the writer")
	}
	// A pbro reader needs only the namespace, but an fs reader needs the
	// erofs. The window releases the device only at its end, so each window
	// has one candidate.
	s = steps(t, s, "delete pwr-c@vm2#0", "create pbro-c@vm1#0", "settle", "create pfsd-c@vm2#0", "settle")
	wantPhase(t, s, "pbro-c@vm1#0", Running)
	wantPhase(t, s, "pfsd-c@vm2#0", Refused)
}

// TestPmemLeaseBusy checks an fs lease whose file is held. After lease-put
// the lease stays Releasing until unhold (LeaseBusy). Its bind, node mount
// and region stay, and pread works. If the requester crashes, the holder
// ends too.
func TestPmemLeaseBusy(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 img")
	s = steps(t, s, "delete pwr-c@vm2#0", "create plse@vm2#0", "settle", "kubelet-restart vm0", "settle")
	s, d := doneOf(t, s, "lease-get plse@vm2#0 pfd")
	if d.Lease == nil {
		t.Fatalf("no lease")
	}
	steps(t, s, "!lease-get plse@vm2#0 pbr") // a slot has one persistent lease
	s = steps(t, s, "settle")
	wantStack(t, s, stackIndex(VM2, HB1), "[c-pmem0]")
	s, _ = doneOf(t, s, "hold plse@vm2#0")
	s, d = doneOf(t, s, "lease-put plse@vm2#0")
	if d.Status == 0 || s.Slots[s.cfg.slotIndex("plse@vm2#0")].Lease != LeaseBusy {
		t.Fatalf("lease-put of a held lease: status %d", d.Status)
	}
	s = steps(t, s, "settle", "kubelet-restart vm2", "driver-kill vm2", "settle")
	if ss := slotOf(t, s, "plse@vm2#0"); ss.Lease != LeaseBusy || !ss.Hold {
		t.Fatalf("busy lease after faults: %+v", ss)
	}
	wantStack(t, s, stackIndex(VM2, HB1), "[c-pmem0]")
	v, _ := checkState(s, observation(t, s), "")
	wantVerdict(t, v, VOK, "ok")
	s, d = doneOf(t, s, "pread plse@vm2#0")
	if d.Text == nil || *d.Text == "" {
		t.Fatalf("pread of a busy lease: %+v", d)
	}
	// No other share of the device is possible meanwhile, so a writer waits.
	s = steps(t, s, "create pwr-c@vm0#0", "settle")
	wantPhase(t, s, "pwr-c@vm0#0", Pending)
	n := steps(t, s, "unhold plse@vm2#0", "settle")
	if ss := slotOf(t, n, "plse@vm2#0"); ss.Lease != LeaseNone {
		t.Fatalf("lease after unhold: %+v", ss)
	}
	wantPhase(t, n, "pwr-c@vm0#0", Running)
	wantStack(t, n, stackIndex(VM2, HB1), "[]")
	// A crash of the requester ends the holder and releases the lease.
	c := steps(t, s, "crash plse@vm2#0", "settle")
	if ss := slotOf(t, c, "plse@vm2#0"); ss.Lease != LeaseNone || ss.Hold {
		t.Fatalf("lease after the crash: %+v", ss)
	}
}

// TestPmemTokensAcrossFaults checks that the token stays across VMs,
// crashes and every fault. Only pwipe makes the device fresh again, and
// only when the device has no attachments.
func TestPmemTokensAcrossFaults(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm0#0 img")
	want := *pdevOf(s, cPmem0)
	steps(t, s, "!pwipe c c-pmem0")
	s = steps(t, s, "delete pwr-c@vm0#0", "settle", "kubelet-restart vm0", "settle", "create pfsd-c@vm1#0", "create pfsc-c@vm2#0", "create pbro-c@vm0#0", "settle",
		"crash pfsd-c@vm1#0", "driver-kill vm2", "containerd-restart vm0", "settle", "driver-restart vm1", "ctrl-kill c", "server-restart c", "settle",
		"kubelet-restart vm1", "ctrl-start c", "ctrl-restart c", "settle")
	for _, sl := range []string{"pfsd-c@vm1#0", "pfsc-c@vm2#0", "pbro-c@vm0#0"} {
		wantPhase(t, s, sl, Running)
		_, d := doneOf(t, s, "pread "+sl)
		if d.Text == nil || *d.Text != want.Tok.Text {
			t.Fatalf("pread %s: %v, want %s", sl, d.Text, want.Tok.Text)
		}
	}
	if pd := pdevOf(s, cPmem0); pd.NS != want.NS || pd.FS != want.FS || pd.Tok != want.Tok || pd.Raw != want.Raw {
		t.Fatalf("content after faults %+v, want %+v", *pd, want)
	}
	// The claims may be deallocated after the settle that saw their pods
	// gone. The detach lags with them, so the test needs one more window.
	s = steps(t, s, "delete pfsd-c@vm1#0", "delete pfsc-c@vm2#0", "delete pbro-c@vm0#0", "!pwipe c c-pmem0", "settle", "!pwipe c c-pmem0",
		"kubelet-restart vm0", "settle", "pwipe c c-pmem0")
	if pd := pdevOf(s, cPmem0); *pd != freshPDev {
		t.Fatalf("after pwipe: %+v", *pd)
	}
	// After a junk write the device has no erofs, so the driver refuses
	// readers.
	s = steps(t, s, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 junk")
	s = steps(t, s, "delete pwr-c@vm2#0", "create pfsd-c@vm2#0", "settle")
	wantPhase(t, s, "pfsd-c@vm2#0", Refused)
}

// TestPmemDecoderHoles checks that persistent regions belong to the hb1
// stack (A9). A hole blocks a persistent Prepare, even one that the driver
// would refuse later. That Prepare stays blocked first. The driver refuses
// it when the hole clears.
func TestPmemDecoderHoles(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create xnuma-c@vm1#0", "settle", "create pfsd-c@vm1#0", "settle")
	wantStack(t, s, stackIndex(VM1, HB1), "[c-pooled0]")
	wantPhase(t, s, "pfsd-c@vm1#0", Refused)
	// A writer comes first and its region goes on top of the stack.
	w := stateAfter(t, "pmem", true, "create xnuma-c@vm1#0", "create sdax-c@vm0#0", "settle", "create pwr-c@vm2#0", "settle")
	wantStack(t, w, stackIndex(VM2, HB1), "[c-pmem0]")
	// A hole below a persistent region: c-pooled0 is under the c-pmem0 of a
	// reader on vm1.
	h := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "settle")
	h, _ = doneOf(t, h, "pwrite pwr-c@vm0#0 img")
	h = steps(t, h, "delete pwr-c@vm0#0", "create xnuma-c@vm1#0", "settle", "create pfsd-c@vm1#0", "settle")
	wantStack(t, h, stackIndex(VM1, HB1), "[c-pooled0,c-pmem0]")
	h = steps(t, h, "delete xnuma-c@vm1#0", "settle")
	wantStack(t, h, stackIndex(VM1, HB1), "[hole,c-pmem0]")
	// Another reader of the device on vm1 shares the region, so the hole does
	// not block it.
	h = steps(t, h, "create pfsc-c@vm1#0", "settle")
	wantPhase(t, h, "pfsc-c@vm1#0", Running)
	// A reader that the driver will refuse is blocked first when a hole is in
	// the way.
	r := stateAfter(t, "fullp", true, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle")
	wantStack(t, r, stackIndex(VM1, HB1), "[hole,c-shared0]")
	r = steps(t, r, "create pfsd-c@vm1#0", "settle")
	wantPhase(t, r, "pfsd-c@vm1#0", Blocked)
	r = steps(t, r, "delete sdax-c@vm1#0", "settle")
	wantPhase(t, r, "pfsd-c@vm1#0", Refused)
	wantStack(t, r, stackIndex(VM1, HB1), "[]")
	// The oracle accepts the transient region that the retry of a refused
	// claim puts on top.
	o := observation(t, r)
	for j := range o.VMs["vm1"].Ports {
		p := &o.VMs["vm1"].Ports[j]
		if p.HB != nil && *p.HB == "hb1" {
			p.Decoders = append(p.Decoders, ObsDecoder{Name: "decoder3.0", Region: "region16"})
			p.Committed++
		}
	}
	o.VMs["vm1"].Regions = append(o.VMs["vm1"].Regions, ObsRegion{Name: "region16", Serials: []string{formatSerial(devices[cPmem0].Serial)}, Mode: "pmem"})
	v, _ := checkState(r, o, "")
	wantVerdict(t, v, VOK, "ok")
}

// TestPmemOracleInvariants checks the oracle invariants of A26 against the
// simulated observation of a state with every persistent part. The
// observation passes, and each deviation fails exactly one check.
func TestPmemOracleInvariants(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 img")
	s = steps(t, s, "delete pwr-c@vm2#0", "create plse@vm1#0", "settle", "kubelet-restart vm0", "settle", "create pfsd-c@vm1#0", "create pfsc-c@vm1#0", "create pbro-c@vm0#0", "settle")
	s, _ = doneOf(t, s, "lease-get plse@vm1#0 pfc")
	s = steps(t, s, "settle")
	base := observation(t, s)
	v, adopted := checkState(s, base, "")
	wantVerdict(t, v, VOK, "ok")
	if pd := pdevOf(adopted, cPmem0); pd.UUID == "" || pd.LSAHash == "" || pd.HeadHash == "" {
		t.Fatalf("not adopted: %+v", *pd)
	}
	s = adopted
	vmPart := func(o *Observation, vm string, field *json.RawMessage, f func(x any) any, into any) {
		if err := json.Unmarshal(*field, into); err != nil {
			t.Fatal(err)
		}
		*field = rawJSON(f(into))
	}
	poolClaims := func(change func(c *ObsPoolClaim)) func(o *Observation) {
		return func(o *Observation) {
			var m map[string]ObsPoolClaim
			vmPart(o, "vm0", &o.VMs["vm0"].PoolClaims, func(any) any {
				for k, c := range m {
					change(&c)
					m[k] = c
				}
				return m
			}, &m)
		}
	}
	otherBlockDevice := "/dev/pmem7"
	cases := []struct {
		name   string
		change func(o *Observation)
		status VStatus
		msg    string
	}{
		{"P5 namespace without a UUID", func(o *Observation) {
			var m []ObsPmemRegion
			vmPart(o, "vm0", &o.VMs["vm0"].Pmem, func(any) any {
				m[0].Namespaces[0].UUID = nil
				return m
			}, &m)
		}, VWait, "has no mode, map, UUID or block device yet"},
		{"P4 pool claim on another block device", poolClaims(func(c *ObsPoolClaim) { c.Devices[0].BlockDevice = &otherBlockDevice }),
			VWait, "on /dev/pmem7, the namespace's is /dev/pmem0"},
		{"P4 pool claim without a block device", poolClaims(func(c *ObsPoolClaim) { c.Devices[0].BlockDevice = nil }),
			VWait, "want one device with a block device"},
		{"P4 pool claim without a device", poolClaims(func(c *ObsPoolClaim) { c.Devices = nil }),
			VWait, "want one device with a block device"},
		{"P1 stale node mount", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm0", &o.VMs["vm0"].FSMounts, func(any) any {
				return append(m, ObsMount{Target: simPoolMounts + "/c1ae2002-direct", Source: "/dev/pmem0", Fstype: "erofs", Superopts: "ro,dax=always", Vfsopts: "ro,nosuid,nodev"})
			}, &m)
		}, VWait, "stale node mount"},
		{"P1 node mount gone", func(o *Observation) { o.VMs["vm1"].FSMounts = json.RawMessage("[]") }, VWait, "no node mount c1ae2002-direct"},
		{"P1 direct without dax", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].FSMounts, func(any) any {
				for j := range m {
					m[j].Superopts = "ro"
				}
				return m
			}, &m)
		}, VWait, "want /dev/pmem* with dax=always"},
		{"P1 direct mount of another device", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].FSMounts, func(any) any {
				for j := range m {
					if m[j].Backing == nil {
						m[j].Source = "/dev/pmem1"
					}
				}
				return m
			}, &m)
		}, VWait, "c1ae2002-direct: /dev/pmem1, want /dev/pmem0, the block device of its namespace"},
		{"P1 cached mount over another device", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].FSMounts, func(any) any {
				for j := range m {
					if m[j].Backing != nil {
						back := "/dev/pmem1"
						m[j].Backing = &back
					}
				}
				return m
			}, &m)
		}, VWait, "c1ae2002-cached: loop device /dev/loop0 over /dev/pmem1, want /dev/pmem0, the block device of its namespace"},
		{"P1 stacked node mounts", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].FSMounts, func(any) any {
				for j := range m {
					if m[j].Backing == nil {
						m[j].Count = 2
					}
				}
				return m
			}, &m)
		}, VWait, "c1ae2002-direct: 2 stacked mounts, want one"},
		{"P1 second node mount of a device and access", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].FSMounts, func(any) any {
				for j := range m {
					if m[j].Backing == nil {
						d := m[j]
						d.Target = simPoolMounts + "/x/c1ae2002-direct"
						return append(m, d)
					}
				}
				return m
			}, &m)
		}, VWait, "x/c1ae2002-direct, a second node mount c1ae2002-direct"},
		{"P2 stacked lease binds", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].LeaseBinds, func(any) any {
				for j := range m {
					m[j].Count = 2
				}
				return m
			}, &m)
		}, VWait, "2 stacked mounts, want one"},
		{"P2 bind left", func(o *Observation) {
			var m []ObsMount
			vmPart(o, "vm1", &o.VMs["vm1"].LeaseBinds, func(any) any {
				return append(m, ObsMount{Target: simLeaseFS + "/x/old", Source: "/dev/loop0", Fstype: "erofs", Vfsopts: "ro,nosuid,nodev"})
			}, &m)
		}, VWait, "bind left"},
		{"P3 loop left", func(o *Observation) {
			back := "/dev/pmem0"
			o.VMs["vm0"].Loops = rawJSON([]ObsLoop{{Name: "loop7", Backing: &back}})
		}, VWait, "loop devices over pmem"},
		{"P3 loop of no node mount instead of the one of the cached mount", func(o *Observation) {
			var l []ObsLoop
			vmPart(o, "vm1", &o.VMs["vm1"].Loops, func(any) any {
				l[0].Name = "loop7"
				return l
			}, &l)
		}, VWait, "loop device loop7 over pmem of no cached node mount"},
		{"P4 leaked region", func(o *Observation) {
			sz := uint64(256 * mi)
			o.VMs["vm2"].Pmem = rawJSON([]ObsPmemRegion{{Region: "region9", Serials: []string{formatSerial(devices[cPmem0].Serial)}, Size: &sz}})
		}, VWait, "no claim of it is prepared here (leaked region?)"},
		{"P5 UUID changed", func(o *Observation) {
			var r []ObsPmemRegion
			vmPart(o, "vm1", &o.VMs["vm1"].Pmem, func(any) any {
				u := "other"
				r[0].Namespaces[0].UUID = &u
				return r
			}, &r)
		}, VFail, "namespace lost"},
		{"P5 labels changed", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].LSAHash = "beef"
			o.PDevs = rawJSON(m)
		}, VFail, "the LSA changed"},
		{"P6 token changed", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			x := "mbt-0"
			m["c-pmem0"].Token = &x
			o.PDevs = rawJSON(m)
		}, VFail, "data changed"},
		{"P6 token not read", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].Token = nil
			o.PDevs = rawJSON(m)
		}, VWait, "c-pmem0: token not read"},
		{"P6 bytes not read", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].Raw = nil
			o.PDevs = rawJSON(m)
		}, VWait, "c-pmem0: bytes 0-63 not read"},
		{"P5 no LSA hash", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].LSAHash = ""
			o.PDevs = rawJSON(m)
		}, VWait, "c-pmem0: no hashes"},
		{"P6 no data hash", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].HeadHash = ""
			o.PDevs = rawJSON(m)
		}, VWait, "c-pmem0: no hashes"},
		{"P6 erofs gone", func(o *Observation) {
			var m map[string]*ObsPDev
			_ = json.Unmarshal(o.PDevs, &m)
			m["c-pmem0"].Erofs = false
			o.PDevs = rawJSON(m)
		}, VWait, "erofs false, want true"},
		{"P7 kernel", func(o *Observation) {
			o.VMs["vm1"].Kernel = rawJSON(ObsKernel{Lines: []string{"BUG: unable to handle page fault"}, Bad: 1})
		}, VFail, "kernel: 1 new BUG/Oops/WARNING"},
		{"P8 orphan lease dir", func(o *Observation) {
			o.VMs["vm0"].LeaseDirs = rawJSON(ObsLeaseDirs{Leases: []string{"gone-uid"}})
		}, VWait, "leases/gone-uid of no prepared lease claim"},
		{"P8 orphan lease-fs dir", func(o *Observation) {
			o.VMs["vm0"].LeaseDirs = rawJSON(ObsLeaseDirs{LeaseFS: map[string][]string{"gone-uid": {"mbt"}}})
		}, VWait, "lease-fs/gone-uid of no prepared lease claim"},
		{"P10 CDI of a block reader rw", func(o *Observation) {
			var m map[string]ObsCDIDevice
			vmPart(o, "vm0", &o.VMs["vm0"].CDIPool, func(any) any {
				for k, d := range m {
					rw := "rw"
					d.DeviceNodes[0].Permissions = &rw
					m[k] = d
				}
				return m
			}, &m)
		}, VWait, "permissions rw"},
		{"P10 CDI of a block reader without permissions", func(o *Observation) {
			var m map[string]ObsCDIDevice
			vmPart(o, "vm0", &o.VMs["vm0"].CDIPool, func(any) any {
				for k, d := range m {
					d.DeviceNodes[0].Permissions = nil
					m[k] = d
				}
				return m
			}, &m)
		}, VWait, "permissions rwm"},
		{"P10 CDI bind of the direct node mount for a cached claim", func(o *Observation) {
			var m map[string]ObsCDIDevice
			vmPart(o, "vm1", &o.VMs["vm1"].CDIPool, func(any) any {
				for k, d := range m {
					if len(d.Mounts) == 1 && d.Mounts[0].ContainerPath == "/models" {
						d.Mounts[0].HostPath = simPoolMounts + "/c1ae2002-direct"
						m[k] = d
					}
				}
				return m
			}, &m)
		}, VWait, "bind of " + simPoolMounts + "/c1ae2002-direct, want its node mount c1ae2002-cached"},
		{"P10 CDI bind outside the node mounts", func(o *Observation) {
			var m map[string]ObsCDIDevice
			vmPart(o, "vm1", &o.VMs["vm1"].CDIPool, func(any) any {
				for k, d := range m {
					if len(d.Mounts) == 1 && d.Mounts[0].ContainerPath == "/models" {
						d.Mounts[0].HostPath = "/tmp/c1ae2002-cached"
						m[k] = d
					}
				}
				return m
			}, &m)
		}, VWait, "bind of /tmp/c1ae2002-cached, want its node mount c1ae2002-cached"},
		{"null part", func(o *Observation) { o.VMs["vm1"].Pmem = json.RawMessage("null") }, VWait, "pmem not observed (null)"},
		{"absent part: not checked", func(o *Observation) { o.VMs["vm1"].FSMounts = nil }, VOK, "ok"},
	}
	for _, c := range cases {
		o := observation(t, s)
		c.change(o)
		js, _ := json.Marshal(o)
		o2, _ := parseObservation(js)
		v, _ := checkState(s, o2, "")
		if v.Status != c.status || !strings.Contains(v.Msg+strings.Join(v.Diffs, "|"), c.msg) {
			t.Errorf("%s: verdict %s %q, want %s with %q; diffs %v", c.name, v.Status, v.Msg, c.status, c.msg, v.Diffs)
		}
	}
	// P10 inspect: an fs container with a /dev/pmem* node, and a container
	// with a wrong environment.
	for _, slot := range []string{"pfsd-c@vm1#0", "pbro-c@vm0#0"} {
		sm := newSim(s.cfg, 1)
		sm.truth = s
		o := sm.observe(int(s.Steps), 1)
		in := o.Inspect[slot]
		if in == nil {
			t.Fatalf("no inspection of %s", slot)
		}
		if slot == "pfsd-c@vm1#0" {
			in.PmemNodes = []string{"/dev/pmem0"}
		} else {
			in.Env["CXL_C1AE2002_READ_ONLY"] = "0"
		}
		v, _ := checkState(s, o, "")
		wantVerdict(t, v, VFail, slot)
	}
	// P10 inspect: a container mount that is not its node mount or its
	// lease bind. The container keeps its mounts, so this fails. While the
	// lease is on its way to Ready, the inspection is repeated, so this
	// waits.
	for _, c := range []struct {
		name   string
		slot   string
		change func(m *ObsMount, in *ObsInspect)
		status VStatus
		msg    string
	}{
		{"the direct node mount for a cached claim", "pfsc-c@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.Source, m.MajMin = "/dev/pmem0", "259:0" },
			VFail, "/models is /dev/pmem0 (259:0) root /, want /dev/loop0 (7:0) root /"},
		{"another filesystem on the same source", "pfsd-c@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.MajMin = "259:1" }, VFail, "want /dev/pmem0 (259:0)"},
		{"a subdirectory of the node mount", "pfsd-c@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.Root = "/sub" }, VFail, "root /sub, want"},
		{"a writable fs claim mount", "pfsd-c@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.Vfsopts = "rw,nosuid,nodev" }, VFail, "want a read-only nosuid nodev erofs"},
		{"a writable lease mount", "plse@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.Vfsopts = "rw,nosuid,nodev" }, VFail, "want a read-only nosuid nodev erofs"},
		{"the direct node mount for a cached lease", "plse@vm1#0", func(m *ObsMount, _ *ObsInspect) { m.Source, m.MajMin = "/dev/pmem0", "259:0" },
			VFail, "want /dev/loop0 (7:0) root / of " + simLeaseFS},
		{"a wrong mount of a lease that is Lending", "plse@vm1#0", func(m *ObsMount, in *ObsInspect) {
			m.Root = "/sub"
			list, _ := in.leases()
			list[0].State = "Lending"
			in.Leases = rawJSON(list)
		}, VWait, "is Lending"},
	} {
		sm := newSim(s.cfg, 1)
		sm.truth = s
		o := sm.observe(int(s.Steps), 1)
		in := o.Inspect[c.slot]
		if in == nil {
			t.Fatalf("no inspection of %s", c.slot)
		}
		m := in.Mount
		if m == nil {
			m = &in.Mounts[0]
		}
		c.change(m, in)
		v, _ := checkState(s, o, "")
		if v.Status != c.status || !strings.Contains(v.Msg+strings.Join(v.Diffs, "|"), c.msg) {
			t.Errorf("P10 %s: verdict %s %q, want %s with %q; diffs %v", c.name, v.Status, v.Msg, c.status, c.msg, v.Diffs)
		}
	}
}

// TestPmemGenerationLimits checks the generation limits of A27 and the
// limits of the model itself.
func TestPmemGenerationLimits(t *testing.T) {
	off := stateAfter(t, "pmem", false)
	steps(t, off, "!driver-kill-at vm0 region", "!hold pfsd-c@vm1#0", "!pwrite pwr-c@vm0#0 img")
	on := stateAfter(t, "pmem", true)
	steps(t, on, "driver-kill-at vm0 region", "!driver-kill-at vm0 ns", "pwipe c c-pmem0")
	// pwipe is not allowed while a claim may allocate or an attachment is
	// left.
	steps(t, on, "create pfsd-c@vm1#0", "!pwipe c c-pmem0")
	k := steps(t, on, "ctrl-kill c", "create pwr-c@vm0#0", "settle", "ctrl-start c", "settle", "delete pwr-c@vm0#0", "settle")
	steps(t, k, "!pwipe c c-pmem0", "kubelet-restart vm0", "settle", "pwipe c c-pmem0")
	// hold needs a Running fs kind and is not allowed twice.
	w := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "settle")
	steps(t, w, "!hold pwr-c@vm0#0", "pwrite pwr-c@vm0#0 junk", "!pwrite pbro-c@vm0#0 img")
	// The model does not make a pbro when the window leaves the outcome of
	// its Prepare open.
	n := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "create pbro-c@vm0#0")
	wantPhase(t, n, "pbro-c@vm0#0", Pending)
	steps(t, n, "!delete pwr-c@vm0#0")
	// The model allows no lease-get while a watcher is armed on the VM. It
	// also allows none with a reader that the content refuses.
	l := stateAfter(t, "pmem", true, "create plse@vm1#0", "settle")
	steps(t, l, "lease-get plse@vm1#0 pbw", "!lease-get plse@vm1#0 pfd", "!lease-get plse@vm1#0 pbr")
	steps(t, l, "driver-kill-at vm1 region", "!lease-get plse@vm1#0 pbw")
	// Off-line, the model does not mix a Refused claim with a pool-c region
	// change on its VM.
	r := stateAfter(t, "pmem", false, "create pfsd-c@vm1#0", "settle")
	wantPhase(t, r, "pfsd-c@vm1#0", Refused)
	steps(t, r, "!create xnuma-c@vm1#0", "create sdax-c@vm0#0")
	// MBT_AVOID accepts the persistent verbs.
	cfg := testConfig(t, "pmem", true)
	cfg.Avoid = []string{"pwipe", "driver-kill-at", "hold"}
	for _, a := range allActs(cfg) {
		if a.Verb == VPWipe || a.Verb == VDriverKillAt || a.Verb == VHold {
			t.Fatalf("%s not avoided", a.name(cfg))
		}
	}
	if err := checkAvoid(cfg.Avoid); err != nil {
		t.Fatal(err)
	}
}

// TestPmemDriverKillAt checks driver-kill-at. The settle of a window with a
// Prepare at the marker has two outcomes: one with the kill (restarts +1)
// and one without. The observation decides. The oracle disarms an armed
// watcher whose state the observation does not show 70 s after the settle
// that first saw it.
func TestPmemDriverKillAt(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm0#0 img")
	s = steps(t, s, "delete pwr-c@vm0#0", "settle", "driver-kill-at vm1 mount", "create pfsd-c@vm1#0", "settle")
	if len(s.Alts) != 1 || s.Drv[VM1].KillAt == 0 || s.Alts[0].Drv[VM1].Restarts != 1 || s.Alts[0].Drv[VM1].KillAt != 0 {
		t.Fatalf("outcomes:\n%s", dumpAlts(s))
	}
	now := time.Unix(1800000000, 0)
	v, adopted, alt := checkAltsSince(s, observation(t, s.Alts[0]), "", now, now, defaultUnblock)
	if v.Status != VOK || alt != 1 {
		t.Fatalf("the kill: %s %s alt %d", v.Status, v.Msg, alt)
	}
	wantPhase(t, adopted, "pfsd-c@vm1#0", Running)
	if rec := adoptionRecord(s, alt, adopted); !strings.Contains(rec, "alt=1") {
		t.Fatalf("record %q", rec)
	}
	// A watcher that did not fire stays armed, and the oracle disarms it
	// later.
	notFired := s.clone()
	v, armed, _ := checkAltsSince(s, observation(t, notFired), "", now, now, defaultUnblock)
	wantVerdict(t, v, VOK, "ok")
	if armed.Drv[VM1].KillAt == 0 || armed.Drv[VM1].KillAtAt != now.Unix() {
		t.Fatalf("not armed: %+v", armed.Drv[VM1])
	}
	later := steps(t, armed, "crash pfsd-c@vm1#0", "settle")
	v, disarmed := checkStateAt(later, observation(t, later), "", now.Add(80*time.Second), defaultUnblock)
	wantVerdict(t, v, VOK, "ok")
	if disarmed.Drv[VM1].KillAt != 0 || !strings.Contains(adoptionRecord(later, 0, disarmed), "killat=vm1:off") {
		t.Fatalf("not disarmed: %+v", disarmed.Drv[VM1])
	}
	// A window without a Prepare at the marker has one outcome.
	n := steps(t, stateAfter(t, "pmem", true), "driver-kill-at vm2 ns", "create pfsd-c@vm1#0", "settle")
	if len(n.Alts) != 0 {
		t.Fatalf("a kill without its marker:\n%s", dumpAlts(n))
	}
}

// TestPmemNamespaceAdopted checks this case: the test deletes a writer, or
// kills its controller, while the writer may have made the namespace. The
// namespace stays open. The oracle adopts the namespace from pdevs.
func TestPmemNamespaceAdopted(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "delete pwr-c@vm0#0", "settle")
	if pd := pdevOf(s, cPmem0); pd.NS != TriMaybe {
		t.Fatalf("ns %v", pd.NS)
	}
	steps(t, s, "!create pbro-c@vm0#0", "create pfsd-c@vm1#0")
	for _, ns := range []Tri{TriYes, TriNo} {
		truth := s.clone()
		pdevOf(truth, cPmem0).NS = ns
		o := observation(t, truth)
		v, adopted := checkState(s, o, "")
		wantVerdict(t, v, VOK, "ok")
		if pdevOf(adopted, cPmem0).NS != ns || !strings.Contains(adoptionRecord(s, 0, adopted), "pns=c-pmem0:"+triName(ns)) {
			t.Fatalf("adopted %v", pdevOf(adopted, cPmem0).NS)
		}
	}
}

// TestPmemDeletedWriterNamespace checks a writer that is stalled (A19) or
// unblocking when the test kills its controller and deletes it in one
// window. The promotion or the retry may have come before the kill, so
// the writer may have made the namespace. The namespace stays open, and
// the oracle adopts it from pdevs.
func TestPmemDeletedWriterNamespace(t *testing.T) {
	// adoptNo settles s on a device without a namespace.
	adoptNo := func(s *State, d DevID) *State {
		truth := s.clone()
		pdevOf(truth, d).NS = TriNo
		v, adopted := checkState(s, observation(t, truth), "")
		wantVerdict(t, v, VOK, "ok")
		if pd := pdevOf(adopted, d); pd.NS != TriNo || pd.LSAHash == "" {
			t.Fatalf("adopted %s: ns %v, LSA hash %q", d, pd.NS, pd.LSAHash)
		}
		return adopted
	}
	// The scheduler still holds c-pmem0 for the deleted claim, so the
	// next writer stalls.
	held := adoptNo(stateAfter(t, "pmem", true, "create pwr-c@vm0#0", "delete pwr-c@vm0#0", "settle"), cPmem0)
	stalled := steps(t, held, "create pwr-c@vm2#0")
	wantPhase(t, stalled, "pwr-c@vm2#0", Stalled)
	// A hole blocks the writer, and the window that clears the hole
	// makes it unblocking.
	hole := stateAfter(t, "fullp", true, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle",
		"delete xnuma-c@vm1#0", "settle", "create xpb-c@vm1#0", "settle", "delete sdax-c@vm1#0", "settle")
	wantPhase(t, hole, "xpb-c@vm1#0", Unblocking)
	unblocking := adoptNo(hole, cPmem1)
	for _, tc := range []struct {
		s    *State
		slot string
		dev  DevID
	}{{stalled, "pwr-c@vm2#0", cPmem0}, {unblocking, "xpb-c@vm1#0", cPmem1}} {
		n := steps(t, tc.s, "ctrl-kill c", "delete "+tc.slot, "settle")
		if pd := pdevOf(n, tc.dev); pd.NS != TriMaybe || pd.LSAHash != "" {
			t.Fatalf("%s deleted after ctrl-kill: %s ns %v, LSA hash %q, want an open namespace", tc.slot, tc.dev, pd.NS, pd.LSAHash)
		}
	}
}

// TestPmemExpectationRoundTrip checks that an expectation keeps the
// persistent state through its JSON form.
func TestPmemExpectationRoundTrip(t *testing.T) {
	s := stateAfter(t, "fullp", true, "create pwr-c@vm0#0", "create plse@vm1#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm0#0 img")
	s = steps(t, s, "delete pwr-c@vm0#0", "settle", "create pfsd-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "lease-get plse@vm1#0 pfd")
	s, _ = doneOf(t, s, "hold plse@vm1#0")
	s, _ = doneOf(t, s, "lease-put plse@vm1#0")
	s = steps(t, s, "driver-kill-at vm2 region", "create pbad-c@vm0#0", "settle")
	e := s.expect(int(s.Steps), "settle")
	back, err := e.state()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e, back.expect(int(s.Steps), "settle")) {
		a, _ := json.Marshal(e)
		b, _ := json.Marshal(back.expect(int(s.Steps), "settle"))
		t.Fatalf("round trip:\n%s\n%s", a, b)
	}
}

// TestPmemWalk runs random walks that take every enabled action. The
// simulated SUT answers from the model, and the oracle checks every settle
// and done line.
func TestPmemWalk(t *testing.T) {
	n := 20
	if testing.Short() {
		n = 4
	}
	for _, profile := range []string{"pmem", "fullp"} {
		for seed := int64(1); seed <= int64(n); seed++ {
			if msg, lines := pmemWalk(t, profile, true, seed, 200); msg != "" {
				t.Fatalf("%s seed %d: %s\nsteps:\n  %s", profile, seed, msg, strings.Join(lines, "\n  "))
			}
		}
	}
}

// pmemWalk runs a random walk of a profile's enabled actions against the
// simulated SUT. The SUT answers from the model. The oracle checks every
// settle and done line. pmemWalk returns the first failure with the steps
// so far.
func pmemWalk(t *testing.T, profile string, online bool, seed int64, steps int) (string, []string) {
	t.Helper()
	cfg := testConfig(t, profile, online)
	cfg.Unsettled = 3
	acts := allActs(cfg)
	rng := rand.New(rand.NewSource(seed))
	sm := newSim(cfg, seed)
	st := newState(cfg)
	now := time.Unix(1800000000, 0)
	var lines []string
	settle := Act{Verb: VSettle, Slot: -1, VM: VMAny, Pool: noPool}
	for n := 1; n <= steps || st.Unsettled > 0; n++ {
		var a Act
		var next *State
		if n > steps {
			a, next = settle, st.next(settle)
		} else {
			var cand []Act
			var nexts []*State
			for _, x := range acts {
				if p := st.next(x); p != nil {
					cand, nexts = append(cand, x), append(nexts, p)
				}
			}
			j := rng.Intn(len(cand))
			a, next = cand[j], nexts[j]
		}
		lines = append(lines, a.name(cfg))
		now = now.Add(5 * time.Second)
		if a.Verb == VSettle {
			sm.do(n, a)
			o := sm.observe(n, 1)
			v, adopted := checkStateAt(next, o, "", now, defaultUnblock)
			if v.Status != VOK {
				return v.Msg + "\n  " + strings.Join(v.Diffs, "\n  ") + "\nmodel:\n" + st.dump() + "\ntruth:\n" + sm.truth.dump(), lines
			}
			st = adopted
			continue
		}
		d := sm.do(n, a)
		if v := checkDone(expectDone(st, next, a, n), d); v.Status != VOK {
			return v.Msg, lines
		}
		st = adoptDone(next, a, d)
	}
	return "", lines
}

// TestPmemOnline runs the on-line loop over the protocol with the
// persistent profiles, including the teardown. It runs against the
// simulated SUT and against the reference model of the pool side.
func TestPmemOnline(t *testing.T) {
	for _, c := range []struct {
		profile string
		ref     bool
	}{{"pmem", false}, {"pmem", true}, {"fullp", true}} {
		o := testOpts(t, c.profile, size(80, 12), 2, true)
		o.seed = 21
		sm := newSim(o.cfg, 21)
		if c.ref {
			sm = sm.withRef(121)
			o.now = sm.refWall
		}
		logs, err := runSim(t, o, sm)
		if err != nil || sm.sawEnd == "" {
			t.Fatalf("%s (ref %v): %v, sim end %q fail %q\n%s", c.profile, c.ref, err, sm.sawEnd, sm.sawFail, logs)
		}
	}
}

// TestPmemCoverageStrings checks that C2 sees faults in the persistent
// phases and states: refused claims, busy and held fs leases, held mounts,
// the device content and the markers of driver-kill-at. C4 sees the device
// content and its users.
func TestPmemCoverageStrings(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 img")
	s = steps(t, s, "delete pwr-c@vm2#0", "create plse@vm1#0", "create pbro-c@vm0#0", "settle", "kubelet-restart vm0", "settle")
	s, _ = doneOf(t, s, "lease-get plse@vm1#0 pfd")
	s = steps(t, s, "settle", "create pfsd-c@vm1#0", "settle")
	s, _ = doneOf(t, s, "hold plse@vm1#0")
	s, _ = doneOf(t, s, "hold pfsd-c@vm1#0")
	s, _ = doneOf(t, s, "lease-put plse@vm1#0")
	got := strings.Join(faultContext(s, mustAct(t, s.cfg, "driver-kill-at vm1 mount")), "|")
	for _, want := range []string{"fault driver-kill-at:mount plse-pfd-busy-held running", "fault driver-kill-at:mount pfsd-held running",
		"fault driver-kill-at:mount c-pmem0 ns-yes fs-yes"} {
		if !strings.Contains(got, want) {
			t.Fatalf("no %q in %s", want, got)
		}
	}
	r := stateAfter(t, "fullp", true, "create pbad-c@vm0#0", "settle")
	if got := strings.Join(faultContext(r, mustAct(t, r.cfg, "ctrl-kill c")), "|"); !strings.Contains(got, "fault ctrl-kill pbad refused") {
		t.Fatalf("no refused context in %s", got)
	}
	if got := strings.Join(c1Strings(s.cfg, mustAct(t, s.cfg, "driver-kill-at vm0 ns"), 3), "|"); got != "C1.fault driver-kill-at:ns" {
		t.Fatalf("C1 %s", got)
	}
	if a := strings.Join(s.abstract(), "; "); !strings.Contains(a, "dev c-pmem0 lease-pfd.busy.hold,pbro.run,pfsd.run.hold ns-yes fs-yes") {
		t.Fatalf("C4 %s", a)
	}
}

// TestPmemKillAtBind checks A29 d and A30. A lease-get of an fs lease,
// while driver-kill-at bind is armed on its VM, can end in two ways. It
// returns 0 with the lease Ready. Or it returns nonzero (EOF), with the
// lease released or still Lending until kubelet's retry makes it Ready. The
// oracle accepts and adopts all of these, with and without the kill. The
// model generates the "bind" marker.
func TestPmemKillAtBind(t *testing.T) {
	found := false
	for _, a := range allActs(testConfig(t, "pmem", true)) {
		found = found || (a.Verb == VDriverKillAt && a.argName() == "bind")
	}
	if !found {
		t.Fatalf("driver-kill-at bind not generated")
	}
	s := stateAfter(t, "pmem", true, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 img")
	s = steps(t, s, "delete pwr-c@vm2#0", "create plse@vm1#0", "settle", "kubelet-restart vm0", "settle", "driver-kill-at vm1 bind")
	steps(t, s, "lease-get plse@vm1#0 pfd")
	steps(t, steps(t, stateAfter(t, "pmem", true, "create plse@vm1#0", "settle"), "driver-kill-at vm1 region"), "!lease-get plse@vm1#0 pbw")
	a := mustAct(t, s.cfg, "lease-get plse@vm1#0 pfd")
	n := s.apply(a)
	e := expectDone(s, n, a, int(n.Steps))
	if e.Done.Status != "either" {
		t.Fatalf("expectation %+v", e.Done)
	}
	id := "L1"
	for _, c := range []struct {
		d    DoneObs
		open bool
		rec  string
		alts int // kept/released x not fired/fired
	}{{DoneObs{Status: 0, Lease: &id}, false, "lease=plse@vm1#0:L1", 2}, {DoneObs{Status: 1}, true, "lopen=plse@vm1#0:failed", 4}} {
		if v := checkDone(e, &c.d); v.Status != VOK {
			t.Fatalf("done %+v: %s", c.d, v.Msg)
		}
		got := adoptDone(n, a, &c.d)
		ss := got.Slots[got.cfg.slotIndex("plse@vm1#0")]
		if ss.Lease != LeaseHeld || ss.LeaseOpen != c.open || !strings.Contains(adoptionRecord(n, 0, got), c.rec) {
			t.Fatalf("adopted %+v, record %q", ss, adoptionRecord(n, 0, got))
		}
		back, err := applyAdoption(n, adoptionRecord(n, 0, got))
		if err != nil || back.Slots[back.cfg.slotIndex("plse@vm1#0")].LeaseOpen != c.open {
			t.Fatalf("record not applied: %v", err)
		}
		if c.open {
			// The model allows nothing on a lease that is still Lending (A30).
			steps(t, got, "!pread plse@vm1#0", "!hold plse@vm1#0", "!lease-put plse@vm1#0")
		}
		st := steps(t, got, "settle")
		if len(alts(st)) != c.alts {
			t.Fatalf("outcomes:\n%s", dumpAlts(st))
		}
		for _, w := range alts(st) {
			truth := w.clone()
			v, adopted := checkState(st, observation(t, truth), "")
			wantVerdict(t, v, VOK, "ok")
			lease := slotOf(t, adopted, "plse@vm1#0").Lease
			if lease != slotOf(t, w, "plse@vm1#0").Lease || adopted.Drv[VM1].Restarts != w.Drv[VM1].Restarts {
				t.Fatalf("adopted lease %v restarts %d, want those of %s", lease, adopted.Drv[VM1].Restarts, w.dump())
			}
			if lease == LeaseNone {
				wantStack(t, adopted, stackIndex(VM1, HB1), "[]")
				// The oracle sees a bind that the driver left behind (A29 d).
				o := observation(t, truth)
				o.VMs["vm1"].LeaseBinds = rawJSON([]ObsMount{{Target: simLeaseFS + "/u/mbt", Source: "/dev/pmem0", Fstype: "erofs", Vfsopts: "ro,nosuid,nodev"}})
				v, _ = checkState(st, o, "")
				wantVerdict(t, v, VWait, "bind left")
				// The broker releases the failed lease and lists it Failed
				// until its companion is gone (A29 d).
				o = observation(t, truth)
				o.Inspect["plse@vm1#0"].Leases = rawJSON([]ObsLease{{Lease: "L1", State: "Failed", Mode: "fs"}})
				ov := o.VMs["vm1"]
				ov.State.Leases = append(ov.State.Leases, ObsStoredLease{ID: "L1", Mode: "fs", State: "Failed", Pod: podOf(t, o, "plse@vm1#0").Name})
				v, _ = checkState(st, o, "")
				wantVerdict(t, v, VWait, "state.json: lease L1 (Failed) of plse@vm1#0, want none")
			}
			if lease == LeaseHeld && c.open {
				// The lease is kept and kubelet has not retried yet (A33). The
				// lease is Lending and the requester's container has no mount yet.
				o := observation(t, truth)
				in := o.Inspect["plse@vm1#0"]
				in.Mounts = []ObsMount{}
				in.Leases = rawJSON([]ObsLease{{Lease: "L1", State: "Lending", Mode: "fs"}})
				v, _ = checkState(st, o, "")
				wantVerdict(t, v, VWait, "its lease L1 is Lending")
				in.Leases = rawJSON([]ObsLease{{Lease: "L1", State: "Ready", Mode: "fs"}})
				v, _ = checkState(st, o, "")
				wantVerdict(t, v, VFail, "an fs lease it cannot see")
				// kubelet's retry made the lease Ready and the requester sees its
				// mount. The companion is not Running yet, so the settle waits and
				// the inspection does not deviate (FP5V).
				o = observation(t, truth)
				for j := range o.Companions {
					if o.Companions[j].Node == "vm1" {
						o.Companions[j].Phase = "Pending"
						o.Companions[j].Containers = []ObsPodContainer{{Name: "pause", State: "waiting"}}
					}
				}
				v, _ = checkState(st, o, "")
				wantVerdict(t, v, VWait, "of plse@vm1#0: phase Pending")
				for _, d := range v.Diffs {
					if strings.HasPrefix(d, "inspect ") {
						t.Fatalf("a deviation of the inspection: %s", d)
					}
				}
			}
		}
	}
}

// TestPmemStalledRefusedThroughHole checks a stalled reader whose Prepare
// the driver refuses. The scheduler promotes the reader through a hole on
// its stack. The reader is blocked first (fuzz, fullp seed 181).
func TestPmemStalledRefusedThroughHole(t *testing.T) {
	s := stateAfter(t, "fullp", true, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle",
		"create pfsc-c@vm2#0", "delete pfsc-c@vm2#0", "settle", "create pfsd-c@vm1#0", "settle")
	wantStack(t, s, stackIndex(VM1, HB1), "[hole,c-shared0]")
	wantPhase(t, s, "pfsd-c@vm1#0", Stalled)
	truth := s.clone()
	truth.Slots[truth.cfg.slotIndex("pfsd-c@vm1#0")].Phase = Blocked
	v, adopted := checkState(s, observation(t, truth), "")
	wantVerdict(t, v, VOK, "ok")
	wantPhase(t, adopted, "pfsd-c@vm1#0", Blocked)
	truth.Slots[truth.cfg.slotIndex("pfsd-c@vm1#0")].Phase = Refused
	v, _ = checkState(s, observation(t, truth), "")
	if v.Status == VOK {
		t.Fatalf("refused through a hole accepted")
	}
}

// TestPmemKillAtState checks the state of the watcher on the observe line
// (A30). A done line without firing disarms the watcher at once. A watcher
// that is not done stays armed, also after killAtDisarm, because
// MBT_KILLAT_TIMEOUT may be longer. A report that the watcher fired needs
// the outcome with the kill.
func TestPmemKillAtState(t *testing.T) {
	s := steps(t, stateAfter(t, "pmem", true), "driver-kill-at vm2 ns", "create pfsd-c@vm1#0", "settle")
	o := observation(t, s)
	o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":false,"done":true,"expired":true}`)
	v, adopted := checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	if adopted.Drv[VM2].KillAt != 0 || !strings.Contains(adoptionRecord(s, 0, adopted), "killat=vm2:off") {
		t.Fatalf("not disarmed: %+v", adopted.Drv[VM2])
	}
	o = observation(t, s)
	o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":false,"done":false}`)
	if _, adopted = checkState(s, o, ""); adopted.Drv[VM2].KillAt == 0 {
		t.Fatalf("disarmed while not done")
	}
	now := time.Unix(1800000000, 0)
	_, armed := checkStateAt(s, o, "", now, defaultUnblock)
	later := steps(t, armed, "delete pfsd-c@vm1#0", "settle")
	lo := observation(t, later)
	lo.VMs["vm2"].KillAt = o.VMs["vm2"].KillAt
	if _, adopted = checkStateAt(later, lo, "", now.Add(2*killAtDisarm*time.Second), defaultUnblock); adopted.Drv[VM2].KillAt == 0 {
		t.Fatalf("disarmed while not done, %d s after the first settle", 2*killAtDisarm)
	}
	o = observation(t, s)
	o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":true,"done":true}`)
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VWait, "driver-kill-at fired, want the outcome with the kill")
}

// TestPmemKillAtDisarm checks A31. A driver-kill, driver-restart or
// containerd-restart disarms the watcher of its VM (done, fired false,
// "disarmed by VERB"). kubelet-restart does not. A report that the watcher
// fired must account for its restart. A refused claim retries and makes the
// region at any time. So if the VM has such a claim, the settle has the
// outcome with the kill. The model does not generate a driver fault that
// would disarm a watcher that may have fired.
func TestPmemKillAtDisarm(t *testing.T) {
	for _, verb := range []string{"driver-restart vm2", "driver-kill vm2", "containerd-restart vm2"} {
		s := steps(t, stateAfter(t, "pmem", true), "driver-kill-at vm2 region", verb)
		if s.Drv[VM2].KillAt != 0 {
			t.Fatalf("%s: still armed", verb)
		}
		s = steps(t, s, "settle", "kubelet-restart vm2", "create pfsd-c@vm2#0", "settle")
		if len(s.Alts) != 0 {
			t.Fatalf("%s: a kill after the disarm:\n%s", verb, dumpAlts(s))
		}
		o := observation(t, s)
		o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":false,"done":true,"reason":"disarmed by ` + strings.Fields(verb)[0] + `"}`)
		v, _ := checkState(s, o, "")
		wantVerdict(t, v, VOK, "ok")
	}
	k := steps(t, stateAfter(t, "pmem", true), "driver-kill-at vm2 region", "kubelet-restart vm2")
	if k.Drv[VM2].KillAt == 0 {
		t.Fatalf("kubelet-restart disarmed")
	}
	// A refused reader on vm2 and a watcher armed at region.
	r := steps(t, stateAfter(t, "pmem", true, "create pfsd-c@vm2#0", "settle"), "driver-kill-at vm2 region")
	wantPhase(t, r, "pfsd-c@vm2#0", Refused)
	steps(t, r, "!driver-restart vm2", "!driver-kill vm2", "!containerd-restart vm2", "kubelet-restart vm2")
	r = steps(t, r, "create pfsc-c@vm1#0", "settle")
	if len(r.Alts) != 1 || r.Alts[0].Drv[VM2].Restarts != 1 {
		t.Fatalf("no outcome with the kill of a refused claim's retry:\n%s", dumpAlts(r))
	}
	o := observation(t, r.Alts[0])
	o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":true,"done":true,"reason":"fired"}`)
	v, adopted := checkState(r, o, "")
	wantVerdict(t, v, VOK, "ok")
	if adopted.Drv[VM2].Restarts != 1 || adopted.Drv[VM2].KillAt != 0 {
		t.Fatalf("adopted %+v", adopted.Drv[VM2])
	}
}

// TestPmemBusyLeaseCompanionTerminating checks that the companion of a busy
// fs lease is Terminating and its pause container has ended, as the pod
// status says. The oracle does not need to observe a running container of
// the companion, because A11 goes by the container states. A running
// container that the observation lacks makes the settle wait.
func TestPmemBusyLeaseCompanionTerminating(t *testing.T) {
	s := stateAfter(t, "pmem", true, "create pwr-c@vm2#0", "settle")
	s, _ = doneOf(t, s, "pwrite pwr-c@vm2#0 img")
	// The scheduler may deallocate the claim of the writer one window after
	// its pod.
	s = steps(t, s, "delete pwr-c@vm2#0", "create plse@vm2#0", "settle", "kubelet-restart vm0", "settle")
	s, _ = doneOf(t, s, "lease-get plse@vm2#0 pfd")
	s = steps(t, s, "settle")
	s, _ = doneOf(t, s, "hold plse@vm2#0")
	s, _ = doneOf(t, s, "lease-put plse@vm2#0")
	pred := steps(t, s, "settle")
	if ss := slotOf(t, pred, "plse@vm2#0"); ss.Lease != LeaseBusy {
		t.Fatalf("plse@vm2#0 lease %v, want busy", ss.Lease)
	}
	o := observation(t, pred)
	companion := ""
	for j := range o.Companions {
		c := &o.Companions[j]
		if c.Node != "vm2" {
			continue
		}
		companion = c.Name
		c.Deleting = true
		c.Containers = []ObsPodContainer{{Name: "pause", State: "terminated"}}
	}
	if companion == "" {
		t.Fatalf("no companion of plse@vm2#0 in the observation")
	}
	ov := o.VMs["vm2"]
	kept := ov.Containers[:0]
	for _, c := range ov.Containers {
		if c.Pod != companion {
			kept = append(kept, c)
		}
	}
	ov.Containers = kept
	v, _ := checkState(pred, o, "")
	wantVerdict(t, v, VOK, "ok")
	for j := range o.Companions {
		for k := range o.Companions[j].Containers {
			o.Companions[j].Containers[k].State = "running"
		}
	}
	v, _ = checkState(pred, o, "")
	wantVerdict(t, v, VWait, "no container of companion "+companion+" observed")
}

// TestPmemKillAtAfterSettle checks a late Prepare. A Prepare can come at any
// time. So it may fire the watcher after the settle that saw the watcher
// armed. The next window keeps that possibility when its claim goes away
// (A32: a refused claim, and also a blocked one). A settle that sees the
// watcher armed again starts afresh. A volatile claim never marks the
// watcher.
func TestPmemKillAtAfterSettle(t *testing.T) {
	// c-pmem0 has a namespace and no erofs, so pfsc-c is refused.
	r := stateAfter(t, "fullp", true, "create pwr-c@vm0#0", "settle", "delete pwr-c@vm0#0", "settle", "create pfsc-c@vm0#0", "settle")
	wantPhase(t, r, "pfsc-c@vm0#0", Refused)
	a := steps(t, r, "driver-kill-at vm0 ns", "settle")
	if a.Drv[VM0].KillAt != markerNS+1 || a.Drv[VM0].KillMay || !killAlt(a, VM0) {
		t.Fatalf("settled vm0 driver %+v:\n%s", a.Drv[VM0], dumpAlts(a))
	}
	s := steps(t, a, "create plain@vm0#0")
	if !s.Drv[VM0].KillMay {
		t.Fatalf("a step after the settle: vm0 driver %+v", s.Drv[VM0])
	}
	s = steps(t, s, "delete pfsc-c@vm0#0", "!containerd-restart vm0", "!driver-kill vm0", "!driver-restart vm0")
	if s.Drv[VM0].KillAt == 0 || !s.Drv[VM0].KillMay {
		t.Fatalf("after the delete: vm0 driver %+v", s.Drv[VM0])
	}
	// The delete is the first step of the window, so the retry may have come
	// before it.
	d := steps(t, a, "delete pfsc-c@vm0#0", "!containerd-restart vm0")
	for _, x := range []*State{s, d} {
		k := steps(t, x, "settle")
		var kill *State
		for _, y := range alts(k) {
			if y.Drv[VM0].KillMay {
				t.Fatalf("settled with KillMay:\n%s", dumpAlts(k))
			}
			if y.Drv[VM0].KillAt == 0 && y.Drv[VM0].Restarts > k.Drv[VM0].Restarts {
				kill = y
			}
		}
		if kill == nil {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(k))
		}
		o := observation(t, kill)
		o.VMs["vm0"].KillAt = json.RawMessage(`{"armed":true,"fired":true,"done":true,"reason":"fired"}`)
		v, adopted := checkState(k, o, "")
		wantVerdict(t, v, VOK, "ok")
		if dr := adopted.Drv[VM0]; dr.Restarts != 1 || dr.KillAt != 0 {
			t.Fatalf("adopted %+v", dr)
		}
		// The watcher is armed and has not fired, and no claim is left to fire
		// it.
		n := steps(t, k, "containerd-restart vm0")
		if n.Drv[VM0].KillAt != 0 || n.Drv[VM0].KillMay {
			t.Fatalf("containerd-restart: vm0 driver %+v", n.Drv[VM0])
		}
	}
	// A reader that a hole blocks and that the test deletes. Its retry makes
	// the region.
	w := stateAfter(t, "fullp", true, "create pwr-c@vm0#0", "settle", "pwrite pwr-c@vm0#0 img", "delete pwr-c@vm0#0", "settle")
	h := steps(t, w, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle", "create pfsd-c@vm1#0", "settle")
	wantPhase(t, h, "pfsd-c@vm1#0", Blocked)
	h = steps(t, h, "driver-kill-at vm1 region", "settle")
	wantPhase(t, h, "pfsd-c@vm1#0", Blocked)
	b := steps(t, h, "delete pfsd-c@vm1#0", "!driver-kill vm1", "settle")
	if !killAlt(b, VM1) {
		t.Fatalf("blocked, deleted: no outcome with the kill:\n%s", dumpAlts(b))
	}
	// Volatile claims never mark the watcher.
	v := steps(t, stateAfter(t, "fullp", true), "driver-kill-at vm1 region", "settle", "create xnuma-c@vm1#0", "delete xnuma-c@vm1#0")
	if v.Drv[VM1].KillMay {
		t.Fatalf("volatile: vm1 driver %+v", v.Drv[VM1])
	}
	steps(t, v, "driver-kill vm1")
}

// TestPmemDriverSlack checks that the driver pod has slack at a kubelet
// restart (A34) in only two cases. In the first case, the window had a
// driver-kill that no step waited out. The driver container may then be
// created again. A kubelet-restart waits for the driver. In the second case,
// an armed watcher may have fired before the kubelet restart. The slack
// applies once per kill, on the VM's own driver. The expectation carries
// the slack, and the settle adopts and records it.
func TestPmemDriverSlack(t *testing.T) {
	for _, c := range []struct {
		lines []string
		slack [nVMs]uint8
	}{
		{[]string{"driver-kill vm2", "kubelet-restart vm2"}, [nVMs]uint8{VM2: 1}},
		{[]string{"driver-kill vm2", "kubelet-restart vm2", "kubelet-restart vm2"}, [nVMs]uint8{VM2: 1}},
		// A second kill has a back-off, so the container is created again
		// later.
		{[]string{"driver-kill vm2", "create plain@vm2#0", "kubelet-restart vm2"}, [nVMs]uint8{VM2: 1}},
		{[]string{"driver-kill vm2", "driver-kill vm1", "kubelet-restart vm1"}, [nVMs]uint8{VM1: 1}},
		{[]string{"driver-kill vm2", "kubelet-restart vm1"}, [nVMs]uint8{}},
		{[]string{"kubelet-restart vm2", "driver-kill vm2"}, [nVMs]uint8{}},
		{[]string{"containerd-restart vm2", "kubelet-restart vm2"}, [nVMs]uint8{}},
		{[]string{"driver-restart vm2", "kubelet-restart vm2"}, [nVMs]uint8{}},
	} {
		s := stateAfter(t, "fullp", true, c.lines...)
		for v := VM(0); v < nVMs; v++ {
			if s.Drv[v].Slack != c.slack[v] {
				t.Fatalf("%v: %s driver %+v, want slack %d", c.lines, v, s.Drv[v], c.slack[v])
			}
		}
		k := steps(t, s, "settle")
		for v := VM(0); v < nVMs; v++ {
			if d := k.Drv[v]; d.Slack != c.slack[v] || d.Creating || d.KillSlack {
				t.Fatalf("%v: settled %s driver %+v", c.lines, v, d)
			}
		}
	}
	s := stateAfter(t, "fullp", true, "driver-kill vm2", "kubelet-restart vm2", "settle")
	for _, c := range []struct {
		restarts int
		status   VStatus
		msg      string
	}{{1, VOK, "ok"}, {2, VOK, "ok"}, {3, VWait, "has 3 restarts, want 1 (up to +1"}, {0, VWait, "has 0 restarts, want 1 (up to +1"}} {
		o := observation(t, s)
		o.Drivers["vm2"].Restarts = c.restarts
		v, adopted := checkState(s, o, "")
		wantVerdict(t, v, c.status, c.msg)
		if c.status == VOK {
			if d := adopted.Drv[VM2]; int(d.Restarts) != c.restarts || d.Slack != 0 {
				t.Fatalf("adopted %+v", d)
			}
			rec := adoptionRecord(s, 0, adopted)
			if !strings.Contains(" "+rec+" ", " restarts=vm2:"+strconv.Itoa(c.restarts)+"+0 ") {
				t.Fatalf("adoption record %q", rec)
			}
			// A replay applies the record and gets the same restarts and no
			// slack.
			re, err := applyAdoption(s, rec)
			if err != nil {
				t.Fatal(err)
			}
			if d := re.Drv[VM2]; int(d.Restarts) != c.restarts || d.Slack != 0 {
				t.Fatalf("%d restarts: replayed vm2 driver %+v", c.restarts, d)
			}
		}
	}
	// The same through the JSON expectation, as `check` does.
	js, _ := json.Marshal(s.expect(int(s.Steps), "settle"))
	e := &Expectation{}
	if err := json.Unmarshal(js, e); err != nil {
		t.Fatal(err)
	}
	o := observation(t, s)
	o.Drivers["vm2"].Restarts = 2
	wantVerdict(t, checkSettle(e, o), VOK, "ok")
	// Without the slack, an extra restart still makes the settle wait (A34).
	n := stateAfter(t, "fullp", true, "kubelet-restart vm2", "driver-kill vm2", "settle")
	o = observation(t, n)
	o.Drivers["vm2"].Restarts = 2
	v, _ := checkState(n, o, "")
	wantVerdict(t, v, VWait, "driver vm2: pod nri-dra-driver-cxl-vm2-0 has 2 restarts, want 1")
	if strings.Contains(v.Msg, "up to") {
		t.Fatalf("a slack note without slack: %q", v.Msg)
	}
	// A watcher may have fired before the kubelet restart (A31: the retry of
	// a refused reader makes its region). The world in which it fired has one
	// more restart. The other world has none.
	r := stateAfter(t, "fullp", true, "create pfsd-c@vm2#0", "settle", "driver-kill-at vm2 region", "kubelet-restart vm2")
	wantPhase(t, r, "pfsd-c@vm2#0", Refused)
	if d := r.Drv[VM2]; !d.KillSlack || d.Slack != 0 {
		t.Fatalf("vm2 driver %+v, want kubelet restarted after a possible kill", d)
	}
	r = steps(t, r, "settle")
	if len(r.Alts) != 1 || r.Drv[VM2].Restarts != 0 || r.Drv[VM2].Slack != 0 || r.Alts[0].Drv[VM2].Restarts != 1 || r.Alts[0].Drv[VM2].Slack != 1 {
		t.Fatalf("outcomes:\n%s", dumpAlts(r))
	}
	for _, c := range []struct {
		restarts int
		fired    bool
		status   VStatus
	}{{2, true, VOK}, {1, true, VOK}, {3, true, VWait}, {0, false, VOK}} {
		o := observation(t, r)
		o.Drivers["vm2"].Restarts = c.restarts
		o.VMs["vm2"].KillAt = json.RawMessage(`{"armed":true,"fired":` + strconv.FormatBool(c.fired) + `,"done":` + strconv.FormatBool(c.fired) + `}`)
		v, adopted := checkState(r, o, "")
		if v.Status != c.status {
			t.Fatalf("%d restarts, fired %v: verdict %s %q, want %s", c.restarts, c.fired, v.Status, v.Msg, c.status)
		}
		if c.status == VOK && int(adopted.Drv[VM2].Restarts) != c.restarts {
			t.Fatalf("%d restarts, fired %v: adopted %+v", c.restarts, c.fired, adopted.Drv[VM2])
		}
	}
	// A kubelet restart before any Prepare that could fire the watcher gives
	// no slack.
	q := stateAfter(t, "fullp", true, "driver-kill-at vm2 region", "kubelet-restart vm2", "create pfsd-c@vm2#0", "settle")
	for _, a := range alts(q) {
		if a.Drv[VM2].Slack != 0 {
			t.Fatalf("slack of a kill after the kubelet restart:\n%s", dumpAlts(q))
		}
	}
	if !killAlt(q, VM2) {
		t.Fatalf("no outcome with the kill:\n%s", dumpAlts(q))
	}
}

// killAlt tells if an outcome of the settle s has the kill of the watcher
// that was armed on v. In that outcome the watcher fired, so it is disarmed
// and the driver restarted.
func killAlt(s *State, v VM) bool {
	for _, a := range alts(s) {
		if a.Drv[v].KillAt == 0 && a.Drv[v].Restarts > s.Drv[v].Restarts {
			return true
		}
	}
	return false
}

// TestPmemKillAtUnplacedPrepares checks A32 and the other Prepares that the
// window does not show. A persistent Prepare may show the marker of the
// watcher on its VM in these cases:
//   - the Prepare of an "any" pod (on the host where the pod lands)
//   - the promotion of a stalled contender
//   - the retry of an unblocking pod
//   - the retry of a blocked pod (region: its create-region makes the
//     region before the hole refuses it)
//   - the retry of a refused claim (region, and ns from the labels of the
//     device).
//
// The marker ns is any namespace with a size in a new region. A reader's
// namespace counts too, because it comes from the labels. A region that is
// gone and back in the window is new to the watcher. Volatile kinds show no
// marker because they make ram regions.
func TestPmemKillAtUnplacedPrepares(t *testing.T) {
	written := []string{"create pwr-c@vm0#0", "settle", "pwrite pwr-c@vm0#0 img", "delete pwr-c@vm0#0", "settle"}
	w := stateAfter(t, "fullp", true, written...)
	if pd := w.PDev[pmemIndex(cPmem0)]; pd.NS != TriYes || pd.FS != TriYes {
		t.Fatalf("c-pmem0 ns %v fs %v", pd.NS, pd.FS)
	}
	// c-pmem0 has a namespace and no erofs.
	r := stateAfter(t, "fullp", true, "create pwr-c@vm0#0", "settle", "delete pwr-c@vm0#0", "settle")
	if pd := r.PDev[pmemIndex(cPmem0)]; pd.NS != TriYes || pd.FS != TriNo {
		t.Fatalf("c-pmem0 ns %v fs %v", pd.NS, pd.FS)
	}
	// The stack vm1/hb1 is [hole,c-shared0], and a reader is blocked through
	// the hole.
	h := steps(t, w, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle", "create pfsd-c@vm1#0", "settle")
	wantStack(t, h, stackIndex(VM1, HB1), "[hole,c-shared0]")
	wantPhase(t, h, "pfsd-c@vm1#0", Blocked)
	t.Run("any", func(t *testing.T) {
		// The kill happens only on the VM where the reader lands.
		s := steps(t, w, "driver-kill-at vm1 mount", "create pfsd-c@any#0", "!driver-kill vm1", "!containerd-restart vm1", "settle")
		if !killAlt(s, VM1) {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(s))
		}
		for _, a := range alts(s) {
			if ss := slotOf(t, a, "pfsd-c@any#0"); a.Drv[VM1].KillAt == 0 && ss.Node != VM1 {
				t.Fatalf("the kill of vm1 with the reader on %s", ss.Node)
			}
		}
	})
	t.Run("reader-ns", func(t *testing.T) {
		// The new region of a reader gets its namespace from the labels.
		if s := steps(t, w, "driver-kill-at vm2 ns", "create pfsd-c@vm2#0", "settle"); !killAlt(s, VM2) {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(s))
		}
	})
	t.Run("refused", func(t *testing.T) {
		// The probe of a refused claim shows ns and not mount, and its retries
		// do so at any time.
		if s := steps(t, r, "driver-kill-at vm2 mount", "create pfsd-c@vm2#0", "driver-kill vm2", "settle"); killAlt(s, VM2) {
			t.Fatalf("mount of a refused claim:\n%s", dumpAlts(s))
		}
		s := steps(t, r, "driver-kill-at vm2 ns", "create pfsd-c@vm2#0", "settle")
		wantPhase(t, s, "pfsd-c@vm2#0", Refused)
		if !killAlt(s, VM2) {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(s))
		}
		steps(t, s, "!driver-kill vm2", "!driver-restart vm2", "kubelet-restart vm2")
	})
	t.Run("blocked", func(t *testing.T) {
		// The marker is region and not ns because the hole leaves no nd
		// region.
		steps(t, h, "driver-kill-at vm1 region", "!driver-kill vm1")
		steps(t, h, "driver-kill-at vm1 ns", "driver-kill vm1")
	})
	t.Run("unblocking", func(t *testing.T) {
		// The retry is a whole Prepare.
		u := steps(t, h, "delete sdax-c@vm1#0", "settle")
		wantPhase(t, u, "pfsd-c@vm1#0", Unblocking)
		if s := steps(t, u, "driver-kill-at vm1 mount", "!driver-kill vm1", "settle"); !killAlt(s, VM1) {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(s))
		}
	})
	t.Run("stalled", func(t *testing.T) {
		// The scheduler holds a contender, and its promotion may land on any
		// host.
		st := steps(t, w, "create pfsc-c@vm2#0", "delete pfsc-c@vm2#0", "settle", "create pfsd-c@any#0", "settle")
		wantPhase(t, st, "pfsd-c@any#0", Stalled)
		for _, v := range []VM{VM0, VM1, VM2} {
			if s := steps(t, st, "driver-kill-at "+v.String()+" mount", "!driver-kill "+v.String(), "settle"); !killAlt(s, v) {
				t.Fatalf("on %s: no outcome with the kill:\n%s", v, dumpAlts(s))
			}
		}
	})
	t.Run("gone-and-back", func(t *testing.T) {
		g := steps(t, w, "create pfsd-c@vm1#0", "settle")
		if s := steps(t, g, "driver-kill-at vm1 region", "delete pfsd-c@vm1#0", "create pfsc-c@vm1#0", "!driver-kill vm1", "settle"); !killAlt(s, VM1) {
			t.Fatalf("no outcome with the kill:\n%s", dumpAlts(s))
		}
	})
	t.Run("volatile", func(t *testing.T) {
		if s := steps(t, w, "driver-kill-at vm1 region", "create xnuma-c@vm1#0", "create sdax-c@vm1#0", "driver-kill vm1", "settle"); killAlt(s, VM1) {
			t.Fatalf("a kill at a volatile region:\n%s", dumpAlts(s))
		}
	})
}

// TestPmemUnblockedWriterNamespace checks a writer that a hole blocks and
// that a window then clears. The writer is unblocking. Its retry may come
// at any time. The retry makes the namespace on a device without one (NS
// maybe, adopted from pdevs). If the observation shows the writer Running,
// the writer has made the namespace (fuzz, fullp seed 7985).
func TestPmemUnblockedWriterNamespace(t *testing.T) {
	h := stateAfter(t, "fullp", true, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle", "create xpb-c@vm1#0", "settle")
	wantStack(t, h, stackIndex(VM1, HB1), "[hole,c-shared0]")
	wantPhase(t, h, "xpb-c@vm1#0", Blocked)
	if pd := h.PDev[pmemIndex(cPmem1)]; pd.NS != TriNo {
		t.Fatalf("blocked: c-pmem1 ns %v", pd.NS)
	}
	u := steps(t, h, "delete sdax-c@vm1#0", "settle")
	wantPhase(t, u, "xpb-c@vm1#0", Unblocking)
	if pd := u.PDev[pmemIndex(cPmem1)]; pd.NS != TriMaybe {
		t.Fatalf("unblocking: c-pmem1 ns %v, want maybe", pd.NS)
	}
	truth := u.clone()
	truth.Slots[truth.cfg.slotIndex("xpb-c@vm1#0")].Phase = Running
	truth.Stacks[stackIndex(VM1, HB1)] = Stack{}
	truth.Stacks[stackIndex(VM1, HB1)].push(devKey(cPmem1))
	truth.madeNamespace(cPmem1)
	v, adopted := checkState(u, observation(t, truth), "")
	wantVerdict(t, v, VOK, "ok")
	wantPhase(t, adopted, "xpb-c@vm1#0", Running)
	if pd := adopted.PDev[pmemIndex(cPmem1)]; pd.NS != TriYes {
		t.Fatalf("adopted c-pmem1 ns %v, want yes", pd.NS)
	}
}

// TestPmemStalledWriterThroughHole checks a writer that the scheduler holds
// (A19) and promotes through a hole on its stack. The writer is Blocked.
// Its Prepare fails at the region, before any namespace (pool_persistent.go
// preparePersistent). So the oracle must not take the writer as Running and
// make the namespace. The simulator's truth must not make a namespace
// either, when the reference binds such a writer. Seen in fuzz, fullp
// --refpool-len 120 seeds 1452, 2264, 3780: "the LSA changed ... without a
// writer's Prepare".
func TestPmemStalledWriterThroughHole(t *testing.T) {
	hole := []string{"create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle"}
	held := []string{"create xpf-c@vm0#0", "delete xpf-c@vm0#0", "settle"}
	stalled := append(append(append([]string(nil), hole...), held...), "create xpb-c@vm1#0", "settle")
	s := stateAfter(t, "fullp", true, stalled...)
	wantStack(t, s, stackIndex(VM1, HB1), "[hole,c-shared0]")
	wantPhase(t, s, "xpb-c@vm1#0", Stalled)
	if pd := pdevOf(s, cPmem1); pd.NS != TriMaybe {
		t.Fatalf("stalled writer: c-pmem1 ns %v, want maybe", pd.NS)
	}
	truth := s.clone()
	truth.Slots[truth.cfg.slotIndex("xpb-c@vm1#0")].Phase = Blocked
	pdevOf(truth, cPmem1).NS = TriNo
	v, adopted := checkState(s, observation(t, truth), "")
	wantVerdict(t, v, VOK, "ok")
	wantPhase(t, adopted, "xpb-c@vm1#0", Blocked)
	if pd := pdevOf(adopted, cPmem1); pd.NS != TriNo {
		t.Fatalf("adopted c-pmem1 ns %v, want no", pd.NS)
	}
	// Against the reference, the writer is stalled for 30 s. The settle
	// waits for its promotion, and the truth has the writer Blocked without
	// a namespace. A writer that the test creates after the hold ended is
	// Starting in the model and in the truth.
	var sm *sim
	dbgPred = func(_ *State, s *sim) { sm = s }
	defer func() { dbgPred = nil }()
	starting := append(append(append([]string(nil), held...), hole...), "create xpb-c@vm1#0", "settle")
	for _, w := range []time.Duration{0, 30 * time.Second} {
		for seed := int64(1); seed <= 10; seed++ {
			for _, script := range [][]string{stalled, starting} {
				if f := refScript(t, "fullp", seed, w, script...); f != nil {
					t.Fatalf("--stall-window %s:\n%s", w, f)
				}
				x := sm.truth.cfg.slotIndex("xpb-c@vm1#0")
				if ph, ns := sm.truth.Slots[x].Phase, pdevOf(sm.truth, cPmem1).NS; ph == Blocked && ns != TriNo {
					t.Fatalf("--stall-window %s, seed %d: the truth's blocked writer made a namespace (%v)", w, seed, ns)
				}
			}
		}
	}
}

// TestPmemRefusedThroughHole checks a refused reader whose decoder stack
// gets a hole later. Kubelet's retries of its Prepare fail on the hole,
// because the driver makes the region first. Their events can push the
// refusal out of the newest events, so the oracle accepts the text of the
// hole too, but only while the hole is there.
func TestPmemRefusedThroughHole(t *testing.T) {
	s := stateAfter(t, "fullp", true, "create pfsd-c@vm1#0", "settle")
	wantPhase(t, s, "pfsd-c@vm1#0", Refused)
	holeEvent := func(o *Observation) {
		p := podOf(t, o, "pfsd-c@vm1#0")
		ev := ObsEvent{Reason: "FailedPrepareDynamicResources", Message: "cxl region: cmd_create_region: created 0 regions (" + blockedText + ": ...)"}
		p.Event, p.Events = &ev, []ObsEvent{ev}
	}
	o := observation(t, s)
	holeEvent(o)
	v, _ := checkState(s, o, "")
	wantVerdict(t, v, VWait, `no Warning event with "no fsdax namespace"`)
	s = steps(t, s, "create xnuma-c@vm1#0", "settle", "create sdax-c@vm1#0", "settle", "delete xnuma-c@vm1#0", "settle")
	wantStack(t, s, stackIndex(VM1, HB1), "[hole,c-shared0]")
	wantPhase(t, s, "pfsd-c@vm1#0", Refused)
	o = observation(t, s)
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
	o = observation(t, s)
	holeEvent(o)
	v, _ = checkState(s, o, "")
	wantVerdict(t, v, VOK, "ok")
}
