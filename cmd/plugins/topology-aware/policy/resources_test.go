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

package topologyaware

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/containers/nri-plugins/pkg/agent/podresapi"
	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	policyapi "github.com/containers/nri-plugins/pkg/resmgr/policy"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
	"github.com/containers/nri-plugins/pkg/topology"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"

	"github.com/stretchr/testify/require"
)

// testMachine is a machine to set up a policy on.
type testMachine struct {
	topo harness.Topology
	host harness.Host
}

var (
	// l3Machine has 2 sockets of 16 CPUs, each with 2 L3 caches of 8 CPUs.
	// With CPU 0 reserved, its pools are:
	//
	//	root
	//	|-- socket #0: L3 cache #0 (1-7), L3 cache #1 (8-15)
	//	`-- socket #1: L3 cache #2 (16-23), L3 cache #3 (24-31)
	l3Machine = testMachine{
		topo: harness.Topology{{Packages: 2, Cores: 8, Mem: "2G"}},
		host: harness.Host{Caches: l3Caches("0-7", "8-15", "16-23", "24-31")},
	}

	// straddlingMachine has 2 sockets of 2 NUMA nodes of 8 CPUs, with L3
	// caches of which some straddle 2 NUMA nodes. NUMA node #0 has CPUs
	// 0-7 but only the L3 caches 0-2 and 3-5, so CPUs 6-7 are in none of
	// its L3 cache pools.
	straddlingMachine = testMachine{
		topo: harness.Topology{{Packages: 2, Nodes: 2, Cores: 4, Mem: "2G"}},
		host: harness.Host{Caches: l3Caches("0-2", "3-5", "6-9", "10-12", "13-15",
			"16-18", "19-21", "22-25", "26-28", "29-31")},
	}
)

// l3Caches returns the cache overrides of a host with the given L3 caches.
func l3Caches(cpusets ...string) string {
	return `[{"cpusets": ["` + strings.Join(cpusets, `", "`) + `"], "level": 3, "size": "32M"}]`
}

// sliceTestPolicy sets up a policy on the machine, with CPU 0 reserved.
func sliceTestPolicy(t *testing.T, m testMachine) *policy {
	t.Helper()

	p := New().(*policy)
	err := p.Setup(&policyapi.BackendOptions{
		Cache:  &mockCache{returnValue2ForLookupContainer: true},
		System: harness.NewMachine(t, m.topo, m.host),
		Config: &cfgapi.Config{ReservedResources: cfgapi.Constraints{cfgapi.CPU: "cpuset:0"}},
	})
	require.NoError(t, err, "policy setup")

	return p
}

// hintedCtr is a container with pod resource topology hints.
type hintedCtr struct {
	*mockContainer
	hints topology.Hints
}

func (c *hintedCtr) GetTopologyHints() topology.Hints {
	return c.hints
}

// sliceTestCtr returns a container which requests cpu. With hints, it is a
// container which picks its CPUs by those pod resource topology hints.
func sliceTestCtr(name string, qos v1.PodQOSClass, cpu string, hints ...string) cache.Container {
	rl := v1.ResourceList{
		v1.ResourceCPU:    resource.MustParse(cpu),
		v1.ResourceMemory: resource.MustParse("100Mi"),
	}
	c := &mockContainer{
		name:                                  name,
		returnValueForGetID:                   name,
		returnValueForQOSClass:                qos,
		returnValueForGetResourceRequirements: v1.ResourceRequirements{Requests: rl, Limits: rl},
		pod: &mockPod{
			name:                      name,
			returnValueFotGetQOSClass: qos,
			annotations:               map[string]string{},
		},
	}
	if len(hints) == 0 {
		return c
	}

	annotated(c, pickResourcesByHints, "true")
	h := &hintedCtr{mockContainer: c, hints: topology.Hints{}}
	for i, cpus := range hints {
		provider := fmt.Sprintf("%sdevice-%d", podresapi.HintProvider, i)
		h.hints[provider] = topology.Hint{Provider: provider, CPUs: cpus}
	}
	return h
}

// annotated returns c with the pod annotation key set to value.
func annotated(c cache.Container, key, value string) cache.Container {
	c.(*mockContainer).pod.(*mockPod).annotations[key+"/pod"] = value
	return c
}

// grantShared grants each pool a burstable container of the given CPU.
func grantShared(t *testing.T, p *policy, shared map[string]string) {
	t.Helper()

	for _, pool := range slices.Sorted(maps.Keys(shared)) {
		_, err := p.allocatePool(sliceTestCtr("shared-"+pool, v1.PodQOSBurstable, shared[pool]), pool)
		require.NoError(t, err, "shared grant in %s", pool)
	}
}

// requireNoOvercommit fails the test if any pool has negative free shared CPU.
func requireNoOvercommit(t *testing.T, p *policy) {
	t.Helper()

	for _, n := range p.pools {
		require.GreaterOrEqual(t, n.FreeSupply().AllocatableSharedCPU(true), 0,
			"free shared CPU of %s", n.Name())
	}
}

// Slicing CPUs off the root must leave every pool below it enough whole
// CPUs for its shared grants, whether those are in L3 cache or socket pools.
func TestExclusiveSlicingKeepsSharedCPUs(t *testing.T) {
	// The root can slice 5+6+6+6 CPUs off the L3 cache pools, and 11+12
	// CPUs off the socket pools.
	const sliceable = 23

	type testCase struct {
		name   string
		shared map[string]string // shared grants by pool
	}

	for _, tc := range []testCase{
		{
			name: "L3 cache pools",
			shared: map[string]string{
				"socket #0/L3 cache #0": "1500m",
				"socket #0/L3 cache #1": "1500m",
				"socket #1/L3 cache #2": "1500m",
				"socket #1/L3 cache #3": "1500m",
			},
		},
		{
			name: "socket pools",
			shared: map[string]string{
				"socket #0": "4000m",
				"socket #1": "4000m",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPolicy(t, l3Machine)
			grantShared(t, p, tc.shared)

			cpus, err := p.root.FreeSupply().SliceableCPUs()
			require.NoError(t, err, "sliceable CPUs of root")
			require.Equal(t, sliceable, cpus.Size(), "number of sliceable CPUs of root")

			g, err := p.allocatePool(sliceTestCtr("excl", v1.PodQOSGuaranteed, "14"), "")
			require.NoError(t, err, "exclusive grant")
			require.Equal(t, "root", g.GetCPUNode().Name(), "pool of exclusive grant")

			requireNoOvercommit(t, p)
		})
	}
}

// Slicing CPUs off the root by topology hints must keep 2 CPUs of each hint,
// from a socket which has room for all the CPUs of the request, and from a
// socket which has room for fewer.
func TestExclusiveSlicingKeepsHintedCPUs(t *testing.T) {
	type testCase struct {
		name   string
		shared string // shared grant in socket #0
		cpu    string // exclusive CPUs requested
		hints  []string
	}

	for _, tc := range []testCase{
		{
			name:   "socket with room for 4 of 4 CPUs",
			shared: "11000m",
			cpu:    "4",
			hints:  []string{"1-7", "8-15"},
		},
		{
			name:   "socket with room for 3 of 4 CPUs",
			shared: "12000m",
			cpu:    "4",
			hints:  []string{"12-13", "24-25"},
		},
		{
			name:   "socket with room for 4 of 6 CPUs",
			shared: "11000m",
			cpu:    "6",
			hints:  []string{"1-7", "8-15", "24-25"},
		},
		{
			name:   "socket with room for 7 of 8 CPUs",
			shared: "8000m",
			cpu:    "8",
			hints:  []string{"1-7", "8-11", "12-15", "24-27"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPolicy(t, l3Machine)
			grantShared(t, p, map[string]string{"socket #0": tc.shared})

			g, err := p.allocatePool(sliceTestCtr("hinted", v1.PodQOSGuaranteed, tc.cpu, tc.hints...), "root")
			require.NoError(t, err, "hinted exclusive grant")

			for _, h := range tc.hints {
				got := g.ExclusiveCPUs().Intersection(cpuset.MustParse(h))
				require.Equal(t, 2, got.Size(), "CPUs of hint %s in exclusive grant %s",
					h, g.ExclusiveCPUs())
			}

			requireNoOvercommit(t, p)
		})
	}
}

// SliceableCPUs() of a pool must offer at most the free whole CPUs of the
// pool, including its CPUs in none of its children. Slicing CPUs for a
// request must offer all CPUs of a non-leaf pool with room for the request.
func TestSliceableCPUs(t *testing.T) {
	type testCase struct {
		name      string
		machine   testMachine
		shared    map[string]string // shared grants by pool
		pool      string            // pool to slice CPUs off
		cnt       int               // CPUs to slice, 0 for SliceableCPUs()
		wantCount int               // number of sliceable CPUs, if no wantCPUs
		wantCPUs  string            // sliceable CPUs
	}

	for _, tc := range []testCase{
		{
			name:      "root with room for the request",
			machine:   l3Machine,
			shared:    map[string]string{"root": "17000m"},
			pool:      "root",
			cnt:       14,
			wantCount: 31,
		},
		{
			name:      "root without room for the request",
			machine:   l3Machine,
			shared:    map[string]string{"root": "17000m"},
			pool:      "root",
			cnt:       15,
			wantCount: 14,
		},
		{
			name:      "root with shared grants",
			machine:   l3Machine,
			shared:    map[string]string{"root": "17000m"},
			pool:      "root",
			wantCount: 14,
		},
		{
			name:      "socket with shared grants",
			machine:   l3Machine,
			shared:    map[string]string{"socket #0": "14000m"},
			pool:      "socket #0",
			wantCount: 1,
		},
		{
			name:     "socket with L3 caches straddling NUMA nodes",
			machine:  straddlingMachine,
			pool:     "socket #0",
			wantCPUs: "1-15",
		},
		{
			name:     "NUMA node with CPUs in none of its L3 caches",
			machine:  straddlingMachine,
			pool:     "NUMA node #0",
			wantCPUs: "1-7",
		},
		{
			name:    "NUMA node with only CPUs in none of its L3 caches free",
			machine: straddlingMachine,
			shared: map[string]string{
				"NUMA node #0/L3 cache #0": "2000m",
				"NUMA node #0/L3 cache #1": "3000m",
			},
			pool:     "NUMA node #0",
			wantCPUs: "6-7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPolicy(t, tc.machine)
			grantShared(t, p, tc.shared)

			var (
				node = p.nodes[tc.pool]
				s    = node.FreeSupply().(*supply)
				cpus cpuset.CPUSet
				err  error
			)
			if tc.cnt == 0 {
				cpus, err = s.SliceableCPUs()
			} else {
				cpus, err = s.sliceableCPUs(node, tc.cnt, nil)
			}
			require.NoError(t, err, "sliceable CPUs of %s", tc.pool)

			if tc.wantCPUs != "" {
				require.Equal(t, tc.wantCPUs, cpus.String(), "sliceable CPUs of %s", tc.pool)
			} else {
				require.Equal(t, tc.wantCount, cpus.Size(), "number of sliceable CPUs of %s", tc.pool)
			}
			if tc.cnt == 0 {
				require.Equal(t, cpus.Size(), s.SliceableCPUCount(), "SliceableCPUCount() of %s", tc.pool)
			}
		})
	}
}

// A pool must score sufficient for an exclusive request if and only if it
// can slice enough whole CPUs for it, so that the request goes to a pool
// which can slice it, or fails cleanly. A pool can have enough free milli-CPU
// but too few whole CPUs in its L3 cache pools, or have free whole CPUs in
// none of them.
func TestExclusiveSlicingWholeCPUs(t *testing.T) {
	// L3 caches #0-#1 keep 2 CPUs each for 1500m: socket #0 has 12000m free
	// but 5+6 whole CPUs. L3 caches #2-#3 keep 3 CPUs each for 2500m: socket
	// #1 has 11000m free. The root has 23000m free but 21 whole CPUs.
	l3Shared := map[string]string{
		"socket #0/L3 cache #0": "1500m",
		"socket #0/L3 cache #1": "1500m",
		"socket #1/L3 cache #2": "2500m",
		"socket #1/L3 cache #3": "2500m",
	}

	type testCase struct {
		name     string
		machine  testMachine
		shared   map[string]string // shared grants by pool
		cpu      string            // exclusive CPUs requested
		pool     string            // pool to allocate from, "" for the best one
		accepted []string          // pools which must score sufficient
		rejected []string          // pools which must score insufficient
		wantPool string            // pool of the grant
		wantCPUs string            // CPUs of the grant, if known
		wantErr  string            // error of the allocation
	}

	for _, tc := range []testCase{
		{
			name:     "socket with too few whole CPUs",
			machine:  l3Machine,
			shared:   l3Shared,
			cpu:      "12",
			accepted: []string{"root"},
			rejected: []string{"socket #0", "socket #1"},
			wantPool: "root",
		},
		{
			name:     "root with too few whole CPUs",
			machine:  l3Machine,
			shared:   l3Shared,
			cpu:      "22",
			pool:     "root",
			rejected: []string{"root", "socket #0", "socket #1"},
			wantErr:  "23000m available, 21 sliceable",
		},
		{
			// NUMA node #0 has 2000m free, in CPUs 6-7.
			name:    "NUMA node with free CPUs in none of its L3 caches",
			machine: straddlingMachine,
			shared: map[string]string{
				"NUMA node #0/L3 cache #0": "2000m",
				"NUMA node #0/L3 cache #1": "3000m",
			},
			cpu:      "2",
			pool:     "NUMA node #0",
			accepted: []string{"NUMA node #0"},
			rejected: []string{"NUMA node #0/L3 cache #0", "NUMA node #0/L3 cache #1"},
			wantPool: "NUMA node #0",
			wantCPUs: "6-7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPolicy(t, tc.machine)
			grantShared(t, p, tc.shared)

			ctr := sliceTestCtr("excl", v1.PodQOSGuaranteed, tc.cpu)
			req, err := p.newRequest(ctr, p.memAllocator.Masks().AvailableTypes())
			require.NoError(t, err, "exclusive request")

			scores, _ := p.sortPoolsByScore(req, nil)
			for _, pool := range tc.accepted {
				require.GreaterOrEqual(t, scores[p.nodes[pool].NodeID()].SharedCapacity(), 0,
					"shared capacity of %s", pool)
			}
			for _, pool := range tc.rejected {
				require.Negative(t, scores[p.nodes[pool].NodeID()].SharedCapacity(),
					"shared capacity of %s", pool)
			}

			g, err := p.allocatePool(ctr, tc.pool)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, "exclusive grant")
			} else {
				require.NoError(t, err, "exclusive grant")
				require.Equal(t, tc.wantPool, g.GetCPUNode().Name(), "pool of exclusive grant")
				if tc.wantCPUs != "" {
					require.Equal(t, tc.wantCPUs, g.ExclusiveCPUs().String(), "CPUs of exclusive grant")
				}
			}

			requireNoOvercommit(t, p)
		})
	}
}

// checkSliceable verifies for every pool that SliceableCPUCount() is the
// number of CPUs in SliceableCPUs(), with or without preferred CPUs, that
// no pool gets more of them than it can give up, and that slicing all of
// them, or the same number of CPUs picked for a request of that many,
// overcommits no pool.
func checkSliceable(t *testing.T, p *policy, when string, hinted []cpuset.CPUSet) {
	t.Helper()

	for _, pool := range p.pools {
		s := pool.FreeSupply().(*supply)
		cnt := s.SliceableCPUCount()
		for _, pref := range [][]cpuset.CPUSet{nil, hinted} {
			all, err := s.sliceableCPUs(pool, math.MaxInt, pref)
			require.NoError(t, err, "%s: sliceable CPUs of %s", when, pool.Name())
			require.Equal(t, cnt, all.Size(), "%s: number of sliceable CPUs %s of %s, preferring %v",
				when, all, pool.Name(), pref)

			checkWithinLimits(t, pool, all, when)
			checkNoOvercommit(t, p, pool, all, when)

			some, err := s.sliceableCPUs(pool, cnt, pref)
			require.NoError(t, err, "%s: sliceable CPUs of %s for %d", when, pool.Name(), cnt)
			require.GreaterOrEqual(t, some.Size(), cnt, "%s: number of sliceable CPUs %s of %s for %d, preferring %v",
				when, some, pool.Name(), cnt, pref)

			sliced, err := s.takeCPUs(&some, nil, cnt, nonePrio)
			require.NoError(t, err, "%s: taking %d sliceable CPUs of %s", when, cnt, pool.Name())

			checkNoOvercommit(t, p, pool, sliced, when)
		}
	}
}

// checkWithinLimits verifies that neither pool nor any pool below it has
// more of cpus than its free whole CPUs.
func checkWithinLimits(t *testing.T, pool Node, cpus cpuset.CPUSet, when string) {
	t.Helper()

	ps := pool.FreeSupply()
	part := cpus.Intersection(ps.SharableCPUs())
	require.LessOrEqual(t, part.Size(), max(0, ps.AllocatableSharedCPU(true)/1000),
		"%s: sliceable CPUs %s of %s, above its free whole CPUs", when, part, pool.Name())

	for _, c := range pool.Children() {
		checkWithinLimits(t, c, cpus, when)
	}
}

// checkNoOvercommit verifies that slicing cpus off pool overcommits no pool
// which is not overcommitted already.
func checkNoOvercommit(t *testing.T, p *policy, pool Node, cpus cpuset.CPUSet, when string) {
	t.Helper()

	for _, n := range p.pools {
		ns := n.FreeSupply()
		if 1000*ns.SharableCPUs().Size()-n.GrantedSharedCPU() < 0 {
			continue
		}
		after := 1000*ns.SharableCPUs().Difference(cpus).Size() - n.GrantedSharedCPU()
		require.GreaterOrEqual(t, after, 0, "%s: free shared CPU of %s after slicing %s off %s",
			when, n.Name(), cpus, pool.Name())
	}
}

// checkScoreMatchesAllocation verifies for every pool that GetScore() finds
// enough capacity for a request if and only if AllocateCPU() succeeds.
func checkScoreMatchesAllocation(t *testing.T, p *policy, when string, ctr cache.Container) {
	t.Helper()

	req, err := p.newRequest(ctr, p.memAllocator.Masks().AvailableTypes())
	require.NoError(t, err, "%s: request", when)

	for _, pool := range p.pools {
		s := pool.FreeSupply().(*supply)
		sufficient := s.GetScore(req).SharedCapacity() >= 0
		g, err := s.AllocateCPU(req)
		if err == nil {
			s.ReleaseCPU(g)
		}

		if sufficient {
			require.NoError(t, err, "%s: grant from %s, which scores sufficient", when, pool.Name())
		} else {
			require.Error(t, err, "%s: grant from %s, which scores insufficient", when, pool.Name())
		}
	}
}

// Random grants and releases on 3 machines, one with CPUs of NUMA nodes in
// none of their L3 cache pools, checking after every step that no pool is
// overcommitted, that the sliceable count and set agree, and that scoring
// agrees with allocation.
func TestSliceableRandomGrants(t *testing.T) {
	type testCase struct {
		name    string
		machine testMachine
	}

	for _, tc := range []testCase{
		{
			name:    "2 sockets x 2 L3 caches",
			machine: l3Machine,
		},
		{
			name: "isolated CPUs",
			machine: testMachine{
				topo: l3Machine.topo,
				host: harness.Host{Caches: l3Machine.host.Caches, Isolated: "4-7"},
			},
		},
		{
			name:    "L3 caches straddling NUMA nodes",
			machine: straddlingMachine,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := sliceTestPolicy(t, tc.machine)

			var (
				rnd  = rand.New(rand.NewPCG(1, 2))
				live []cache.Container
			)
			poolCPUs := func() string {
				return p.pools[rnd.IntN(len(p.pools))].GetSupply().SharableCPUs().String()
			}
			for i := range 300 {
				var (
					name = fmt.Sprintf("ctr-%d", i)
					hint = p.pools[rnd.IntN(len(p.pools))].Name()
					ctr  cache.Container
				)
				if rnd.IntN(5) == 0 {
					hint = ""
				}
				switch r := rnd.IntN(100); {
				case r < 25 && len(live) > 0:
					k := rnd.IntN(len(live))
					p.releasePool(live[k])
					live = append(live[:k], live[k+1:]...)
				case r < 60:
					cpu := fmt.Sprintf("%dm", 1+rnd.IntN(5000))
					ctr = sliceTestCtr(name, v1.PodQOSBurstable, cpu)
				case r < 65:
					cpu := fmt.Sprint(1 + rnd.IntN(12))
					ctr = sliceTestCtr(name, v1.PodQOSGuaranteed, cpu)
				case r < 70:
					cpu := fmt.Sprint(1 + rnd.IntN(3))
					ctr = annotated(sliceTestCtr(name, v1.PodQOSGuaranteed, cpu),
						preferIsolatedCPUsKey, "true")
				case r < 80:
					cpu := fmt.Sprint(2 + rnd.IntN(11))
					ctr = sliceTestCtr(name, v1.PodQOSGuaranteed, cpu, poolCPUs(), poolCPUs())
				default:
					cpu := fmt.Sprintf("%d%03dm", 1+rnd.IntN(12), 1+rnd.IntN(999))
					ctr = annotated(sliceTestCtr(name, v1.PodQOSGuaranteed, cpu),
						preferSharedCPUsKey, "false")
				}

				when := fmt.Sprintf("step #%d", i)
				if ctr != nil {
					if ctr.GetQOSClass() == v1.PodQOSGuaranteed {
						checkScoreMatchesAllocation(t, p, when, ctr)
					}
					if _, err := p.allocatePool(ctr, hint); err == nil {
						live = append(live, ctr)
					}
				}

				requireNoOvercommit(t, p)
				hinted := []cpuset.CPUSet{cpuset.MustParse(poolCPUs()), cpuset.MustParse(poolCPUs())}
				checkSliceable(t, p, when, hinted)
			}
			t.Logf("%d live containers after 300 steps", len(live))
		})
	}
}
