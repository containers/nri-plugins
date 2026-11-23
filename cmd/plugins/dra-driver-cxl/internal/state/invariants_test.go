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

package state_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state/statetest"
)

func TestFixtureIsConsistent(t *testing.T) {
	r := statetest.Records()
	for _, v := range state.Check(&r) {
		t.Errorf("%s", v)
	}
}

// Records that may look broken but that the invariants allow.
func TestAllowedRecords(t *testing.T) {
	cut := func(s state.PreparationState) func(r *state.Records) {
		return func(r *state.Records) {
			ref := state.GrantRef{Claim: "cut"}
			r.Preparations = append(r.Preparations, state.Preparation{UID: "cut", Driver: statetest.PoolDriver,
				ClaimName: "demo/c-cut", State: s, Results: []state.Result{{Kind: state.ResultGrant, Request: "mem", Grant: &ref}}})
		}
	}
	for _, tc := range []struct {
		name   string
		change func(r *state.Records)
	}{
		// not journaled yet, or released before the front-end's commit
		{name: "a grant result of a PREPARING preparation without its grant", change: cut(state.PreparationPreparing)},
		{name: "a grant result of an UNPREPARING preparation without its grant", change: cut(state.PreparationUnpreparing)},
		// the recovery released the grants of a cut Prepare, then a reboot
		// made it stale
		{name: "a grant result of a PREPARED_STALE preparation without its grant", change: cut(state.PreparationStale)},
		{
			name: "the whole dax device of a region of an IDLE_KEPT memdev without a user",
			change: func(r *state.Records) {
				r.Grants = slices.DeleteFunc(r.Grants, func(g state.Grant) bool { return g.Serial == statetest.SerialShared })
				r.Preparation(statetest.LocalDriver, statetest.ClaimMixed).State = state.PreparationUnpreparing
				r.Region("region1").DaxDevices[0].Users = nil
				m := r.Memdev(statetest.SerialShared)
				m.Grants = nil
				m.State = state.MemdevIdleKept
			},
		},
		{
			// a start found another mount at the path of the node mount
			name: "unrestored grants on a FOREIGN node mount",
			change: func(r *state.Records) {
				m := &r.Region("region3").Mounts[0]
				m.State = state.MountForeign
				for _, ref := range m.Users {
					r.Grant(ref).State = state.GrantUnrestored
					r.PreparationOf(ref).State = state.PreparationUnrestored
				}
			},
		},
		{
			name:   "a FAILED lease that keeps its lend",
			change: func(r *state.Records) { r.Lease(statetest.LeaseNUMA).State = state.LeaseFailed },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := statetest.Records()
			tc.change(&r)
			for _, v := range state.Check(&r) {
				t.Errorf("%s", v)
			}
		})
	}
}

func TestInvariantViolations(t *testing.T) {
	ref := func(claim string, n int) state.GrantRef { return state.GrantRef{Claim: claim, Result: n} }
	for _, tc := range []struct {
		name      string
		change    func(r *state.Records)
		invariant string
		text      string
	}{
		{
			name: "a stored record in a state without a record",
			change: func(r *state.Records) {
				r.Preparation(statetest.LocalDriver, statetest.ClaimDax).State = state.PreparationNone
			},
			invariant: "records", text: `state "NONE"`,
		},
		{
			name:      "a grant in REQUESTED is stored",
			change:    func(r *state.Records) { r.Grant(ref(statetest.ClaimKept, 0)).State = state.GrantRequested },
			invariant: "records", text: `state "REQUESTED"`,
		},
		{
			name:      "two records of one memdev",
			change:    func(r *state.Records) { r.Memdevs = append(r.Memdevs, r.Memdevs[0].Clone()) },
			invariant: "records", text: "more than one record",
		},
		{
			name: "a region of ours that its memdev does not reference",
			change: func(r *state.Records) {
				r.Memdev(statetest.SerialPoolNUMA).Regions = nil
			},
			invariant: "records", text: "does not reference it",
		},
		{
			name: "a memdev references a foreign region",
			change: func(r *state.Records) {
				m := r.Memdev(statetest.SerialLocal)
				m.Regions = append(m.Regions, "region5")
			},
			invariant: "records", text: "is not one of ours on it",
		},
		{
			name:      "a foreign region owned by us",
			change:    func(r *state.Records) { r.Region("region5").Owner = state.OwnerOurs },
			invariant: "records", text: "with owner",
		},
		{
			name:      "a region of ours without an owner",
			change:    func(r *state.Records) { r.Region("region4").Owner = "" },
			invariant: "records", text: `owner "" is neither`,
		},
		{
			name: "two records of one listed pool",
			change: func(r *state.Records) {
				r.ListedPools = append(r.ListedPools, state.ListedPool{Pool: "p"}, state.ListedPool{Pool: "p"})
			},
			invariant: "records", text: "more than one record",
		},
		{
			name: "two dax devices of one name in a region",
			change: func(r *state.Records) {
				reg := r.Region("region4")
				reg.DaxDevices = append(reg.DaxDevices, reg.DaxDevices[0])
			},
			invariant: "records", text: "more than one record",
		},
		{
			name: "two node mounts of one access in a region",
			change: func(r *state.Records) {
				reg := r.Region("region2")
				reg.Mounts = append(reg.Mounts, reg.Mounts[0])
			},
			invariant: "records", text: "more than one record",
		},
		{
			name: "a grant whose kind is of another source",
			change: func(r *state.Records) {
				r.Grant(state.GrantRef{Claim: statetest.ClaimDax, Result: 0}).Asked.Kind = state.KindPool
			},
			invariant: "records", text: "kind pool of source local",
		},
		{
			name: "a grant that no preparation has",
			change: func(r *state.Records) {
				p := r.Preparation(statetest.LocalDriver, statetest.ClaimDax)
				p.Results = nil
			},
			invariant: "records", text: "belongs to 0 preparation results",
		},
		{
			name: "a grant that its memdev does not list",
			change: func(r *state.Records) {
				r.Memdev(statetest.SerialPoolDax).Grants = nil
			},
			invariant: "records", text: "does not list it",
		},
		{
			name:      "a realised grant on a FOREIGN node mount",
			change:    func(r *state.Records) { r.Region("region3").Mounts[0].State = state.MountForeign },
			invariant: "records", text: "realised on the foreign mount",
		},
		{
			name: "a grant on a memdev of another source",
			change: func(r *state.Records) {
				m := &r.Memdevs[0]
				m.Source = map[state.Source]state.Source{state.SourceLocal: state.SourcePool, state.SourcePool: state.SourceLocal}[m.Source]
			},
			invariant: "records", text: "is of source",
		},
		{
			name: "a dax device that does not list its grant",
			change: func(r *state.Records) {
				r.Region("region0").DaxDevice("dax0.2").Users = []state.GrantRef{ref(statetest.ClaimNUMA, 0)}
			},
			invariant: "records", text: "does not use it",
		},
		{
			name: "a PREPARED preparation with a grant not realised",
			change: func(r *state.Records) {
				r.Grant(ref(statetest.ClaimDax, 0)).State = state.GrantReleasing
			},
			invariant: "records", text: "PREPARED with grant",
		},
		{
			name:      "a lease claim result without its lease claim",
			change:    func(r *state.Records) { r.LeaseClaims = nil },
			invariant: "lease claims", text: "lease claim " + statetest.ClaimLease + " has no record",
		},
		{
			name: "a lease claim result naming another claim",
			change: func(r *state.Records) {
				r.LeaseClaims = append(r.LeaseClaims, state.LeaseClaim{UID: "other", State: state.LeaseClaimOpen})
				for i := range r.Preparations {
					for j := range r.Preparations[i].Results {
						if res := &r.Preparations[i].Results[j]; res.LeaseClaim != nil {
							res.LeaseClaim.UID = "other"
						}
					}
				}
			},
			invariant: "records", text: "names lease claim other",
		},
		{
			name: "a grant result of a PREPARED preparation without its grant",
			change: func(r *state.Records) {
				r.Grants = slices.DeleteFunc(r.Grants, func(g state.Grant) bool { return g.Ref == ref(statetest.ClaimDax, 0) })
			},
			invariant: "records", text: "grant " + statetest.ClaimDax + "/0 has no record",
		},
		{
			name:      "a lease that lends while pending",
			change:    func(r *state.Records) { r.Lease(statetest.LeaseNUMA).State = state.LeasePending },
			invariant: "records", text: "lends while PENDING",
		},
		{
			name: "a region of ours still being created between requests",
			change: func(r *state.Records) {
				reg := r.Region("region4")
				reg.State = state.RegionNoted
			},
			invariant: "users", text: "NOTED between requests",
		},
		{
			name: "a result of kind grant without its grant",
			change: func(r *state.Records) {
				r.Preparation(statetest.LocalDriver, statetest.ClaimDax).Results[0].Grant = nil
			},
			invariant: "records", text: "has 0 parts",
		},
		{
			name: "a dax device without a realised user",
			change: func(r *state.Records) {
				reg := r.Region("region0")
				reg.DaxDevices = append(reg.DaxDevices, state.DaxDevice{Name: "dax0.9", State: state.DaxUnbound, Size: 1 << 27})
			},
			invariant: "users", text: "dax device dax0.9 has no realised or releasing user",
		},
		{
			name: "a dax device whose only user is journaled",
			change: func(r *state.Records) {
				r.Grant(ref(statetest.ClaimNUMA, 0)).State = state.GrantJournaled
				r.Preparation(statetest.LocalDriver, statetest.ClaimNUMA).State = state.PreparationPreparing
			},
			invariant: "users", text: "dax device dax0.1 has no realised",
		},
		{
			name: "a region of ours on a memdev without a record",
			change: func(r *state.Records) {
				r.Regions = append(r.Regions, state.Region{
					NotedName: "region9", Mode: state.RegionRAM, Targets: []state.Serial{0x99},
					Owner: state.OwnerOurs, State: state.RegionNoted,
				})
			},
			invariant: "journaled", text: "target memdev 0x99 has no record",
		},
		{
			name: "a grant whose region is not its intent",
			change: func(r *state.Records) {
				r.Grant(ref(statetest.ClaimNUMA, 0)).Intent.Region = ""
			},
			invariant: "journaled", text: `its intent names ""`,
		},
		{
			name: "a lend without its intent",
			change: func(r *state.Records) {
				r.Grant(ref(statetest.ClaimCompanion, 0)).Intent.Lend = nil
			},
			invariant: "journaled", text: "is not its intent",
		},
		{
			name: "a lend of another requester pod",
			change: func(r *state.Records) {
				g := r.Grant(ref(statetest.ClaimCompanion, 0))
				lend := *g.Got.Lend
				lend.Pod.UID = "other"
				g.Got.Lend = &lend
			},
			invariant: "journaled", text: "is not its intent",
		},
		{
			name: "a lend of another requester container",
			change: func(r *state.Records) {
				g := r.Grant(ref(statetest.ClaimCompanion, 0))
				lend := *g.Got.Lend
				lend.Container = "other"
				g.Got.Lend = &lend
			},
			invariant: "journaled", text: "is not its intent",
		},
		{
			name: "an fs lend of another directory",
			change: func(r *state.Records) {
				g := r.Grant(ref(statetest.ClaimPoolLeaseC, 0))
				lend := *g.Got.Lend
				lend.FSDir = "/other"
				g.Got.Lend = &lend
			},
			invariant: "journaled", text: "is not its intent",
		},
		{
			name: "an fs lend of another name",
			change: func(r *state.Records) {
				g := r.Grant(ref(statetest.ClaimPoolLeaseC, 0))
				lend := *g.Got.Lend
				lend.Name = "other"
				g.Got.Lend = &lend
			},
			invariant: "journaled", text: "is not its intent",
		},
		{
			name: "a mount that no intent names",
			change: func(r *state.Records) {
				r.Grant(ref(statetest.ClaimFs, 0)).Intent.MountPath = ""
			},
			invariant: "journaled", text: "is named by no intent",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := statetest.Records()
			tc.change(&r)
			found := false
			for _, v := range state.Check(&r) {
				if v.Invariant == tc.invariant && strings.Contains(v.Text, tc.text) {
					found = true
				}
			}
			if !found {
				t.Errorf("no %s violation %q in %v", tc.invariant, tc.text, state.Check(&r))
			}
		})
	}
}

func TestCheckStates(t *testing.T) {
	r := statetest.Records()
	if err := state.CheckStates(&r); err != nil {
		t.Errorf("CheckStates of the fixture: %v", err)
	}
	r.Region("region0").DaxDevice("dax0.1").State = "ONLINE"
	err := state.CheckStates(&r)
	if err == nil || !strings.Contains(err.Error(), `region region0 dax device dax0.1: state "ONLINE"`) {
		t.Errorf("CheckStates: %v", err)
	}
}

// TestCheckStatesEveryValue sets every field of the records that has one of a
// few named values to an unknown one, and checks that CheckStates refuses it.
// So a new field of such a type needs a check. Three kinds of fields are
// left out: the driver of a dax device and the mode of a foreign region come
// from the kernel, and the reason of a HELD memdev is for the reader only.
func TestCheckStatesEveryValue(t *testing.T) {
	r := statetest.Records()
	pkg := reflect.TypeFor[state.Source]().PkgPath()
	named := func(typ reflect.Type) bool {
		return typ.Kind() == reflect.String && typ.PkgPath() == pkg && typ != reflect.TypeFor[state.RegionRef]() &&
			typ != reflect.TypeFor[state.DaxDriver]() && typ != reflect.TypeFor[state.HeldReason]()
	}
	// fields has the fields of the types, and false for those that no record
	// of the fixture has.
	fields := map[string]bool{}
	var types func(typ reflect.Type)
	types = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice:
			types(typ.Elem())
		case reflect.Struct:
			for f := range typ.Fields() {
				if !f.IsExported() {
					continue
				}
				if named(f.Type) {
					fields[typ.Name()+"."+f.Name] = false
				}
				types(f.Type)
			}
		}
	}
	types(reflect.TypeOf(r))
	var values func(v reflect.Value, foreign bool)
	values = func(v reflect.Value, foreign bool) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				values(v.Elem(), foreign)
			}
		case reflect.Slice:
			for i := range v.Len() {
				values(v.Index(i), foreign)
			}
		case reflect.Struct:
			if reg, ok := v.Interface().(state.Region); ok {
				foreign = !reg.Ours()
			}
			for f, fv := range v.Fields() {
				if !f.IsExported() {
					continue
				}
				name := v.Type().Name() + "." + f.Name
				if !named(f.Type) || foreign && name == "Region.Mode" {
					values(fv, foreign)
					continue
				}
				fields[name] = true
				old := fv.String()
				fv.SetString("no such value")
				if err := state.CheckStates(&r); err == nil {
					t.Errorf("%s: CheckStates accepts an unknown value", name)
				}
				fv.SetString(old)
			}
		}
	}
	values(reflect.ValueOf(&r), false)
	for name, seen := range fields {
		if !seen {
			t.Errorf("%s: no record of the fixture has it", name)
		}
	}
	if err := state.CheckStates(&r); err != nil {
		t.Errorf("CheckStates of the fixture: %v", err)
	}
}

func TestCheckStatesUnknownValues(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(r *state.Records)
		want   string
	}{
		"grant source":        {func(r *state.Records) { r.Grants[0].Asked.Source = "Pool" }, `unknown source "Pool"`},
		"grant kind":          {func(r *state.Records) { r.Grants[0].Asked.Kind = "pool-sharedd" }, `unknown kind "pool-sharedd"`},
		"grant mode":          {func(r *state.Records) { r.Grants[0].Asked.Mode = "" }, `unknown mode ""`},
		"memdev source":       {func(r *state.Records) { r.Memdevs[0].Source = "remote" }, `unknown source "remote"`},
		"lease device source": {func(r *state.Records) { r.Leases[0].Asked.DeviceSource = "remote" }, `unknown device source "remote"`},
		"mount access":        {func(r *state.Records) { r.Region("region3").Mounts[0].Access = "" }, `region region3: unknown access ""`},
		"lease mode":          {func(r *state.Records) { r.Leases[0].Asked.Mode = "" }, `unknown mode ""`},
	} {
		r := statetest.Records()
		tc.change(&r)
		if err := state.CheckStates(&r); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: CheckStates: %v, want %s", name, err, tc.want)
		}
	}
}
