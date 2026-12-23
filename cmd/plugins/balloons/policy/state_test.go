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

package balloons

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/containers/nri-plugins/pkg/resmgr/cpuclass"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
)

// testTopology is the n4c16 topology of the e2e tests: 2 packages of 2
// NUMA nodes of 2 cores of 2 threads.
var testTopology = harness.Topology{{Mem: "2G", Cores: 2, Nodes: 2, Packages: 2}}

// testBaseConfig is the helm values the tests of this package share.
const testBaseConfig = `
config:
  pinCPU: true
  pinMemory: true
  reservedResources:
    cpu: "1"
`

// cpuClasses is a configuration of the CPU classes fast and slow, and slow as
// the class of the idle CPUs.
const cpuClasses = `
config:
  idleCPUClass: slow
  cpuClasses:
  - name: fast
    minFreq: 3000000
    maxFreq: 3000000
  - name: slow
    minFreq: 1000000
    maxFreq: 1000000
`

// stateDumpSkip are the types and fields that dumpState leaves out: what
// never changes after the launch, and what may differ after a restore. Read
// this list when you add a field to the policy.
var stateDumpSkip = []string{
	"*balloons.cpuTreeNode", "*balloons.BalloonDef", "*balloons.BalloonsOptions", "*balloons.Meters",
	"*policy.BackendOptions", "sync.RWMutex", "cpuallocator.CPUAllocator",
	"cache.cache.Pods", "cache.cache.Cfg", "cache.container.cache", "time.Time",
}

// dumpState returns everything which can be reached from the policy as text.
func dumpState(p *balloons) string {
	// The dump includes the CPU class handler, which records every write.
	// CPUs whose class was changed and changed back are written again.
	p.commitCpuClasses()
	return harness.Dump(p, stateDumpSkip...)
}

// launchStateTest launches a policy with containers in every kind of balloon.
// The containers of pod5 and pod6 are in no balloon.
func launchStateTest(t *testing.T) (*harness.Harness, *balloons) {
	const config = `
config:
  pinMemory: true
  balloonTypes:
  - name: fixed
    minCPUs: 2
    maxCPUs: 4
    cpuClass: fast
    preferNewBalloons: true
    shareIdleCPUsInSame: numa
  - name: grouped
    groupBy: ${pod/namespace}
    loads:
    - avx
    shareIdleCPUsInSame: package
  - name: part0
    cpuClass: fast
    preferCloseToDevices:
    - /sys/devices/system/node/node0
  - name: part3
    cpuClass: fast
    preferCloseToDevices:
    - /sys/devices/system/node/node3
  - name: both
    components:
    - balloonType: part0
    - balloonType: part3
  loadClasses:
  - name: avx
    level: core
    overloadsLevelInBalloon: true
`
	s := harness.NewScript(t, e2eishPlugin)
	s.Launch(testTopology, testBaseConfig, cpuClasses, config)
	in := func(balloonType string) map[string]string {
		return map[string]string{balloonKey: balloonType}
	}
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: in("fixed")})                 // pod0
	s.CreateGuaranteed(harness.PodSpec{CPU: "2", ContCount: 2, Annotations: in("grouped")}) // pod1
	s.CreateBurstable(harness.PodSpec{CPUReq: "500m", Annotations: in("both")})             // pod2
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: in("fixed")})                 // pod3
	s.CreateBestEffort(harness.PodSpec{})                                                   // pod4

	s.CreateGuaranteed(harness.PodSpec{CPU: "2", Annotations: in("fixed")}) // pod5
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: in("both")})  // pod6

	h := s.Harness()
	p := h.Policy.(*balloons)
	require.NoError(t, p.ReleaseResources(h.Ctrs["pod5c0"]))
	require.NoError(t, p.ReleaseResources(h.Ctrs["pod6c0"]))
	return h, p
}

func TestRestoreStateRestoresEverything(t *testing.T) {
	h, p := launchStateTest(t)
	// hint gives the allocators of all balloons a CPU class hint, as a
	// CPU class handler does when a balloon is resized.
	hint := func(name string) {
		pref := []cpuclass.CpuPreference{{Name: name, Cpus: []cpuset.CPUSet{p.freeCpus}}}
		hints := cpuclass.AllocationHints{Prefer: pref, Avoid: pref}
		for _, bln := range p.balloons {
			for _, b := range append([]*Balloon{bln}, bln.components...) {
				if b.cpuTreeAlloc != nil {
					mergeCpuClassHints(&b.cpuTreeAlloc.options, &fakeHintProvider{script: []cpuclass.AllocationHints{hints}}, cpuclass.AllocationIntent{})
				}
			}
		}
	}
	hint("before")
	change := map[string]func(){
		"change hints": func() { hint("after") },
		"assign and release containers": func() {
			c := h.Ctrs["pod1c0"]
			require.NoError(t, p.releaseResources(h.Ctrs["pod0c0"]))
			require.NoError(t, p.releaseResources(h.Ctrs["pod2c0"]))
			require.NoError(t, p.releaseResources(c))
			require.NoError(t, p.resizeBalloon(p.balloonByContainer(h.Ctrs["pod3c0"]), 4000))
			require.NoError(t, p.allocateResources(c))
			require.NoError(t, p.allocateResources(h.Ctrs["pod5c0"]))
			require.NoError(t, p.allocateResources(h.Ctrs["pod6c0"]))
		},
		"resize balloons": func() {
			for _, bln := range slices.Clone(p.balloons) {
				_ = p.resizeBalloon(bln, 3000)
			}
			for _, bln := range slices.Clone(p.balloons) {
				_ = p.resizeBalloon(bln, 1000)
			}
		},
		"change balloons in place": func() {
			// No function of the policy changes these sets and maps
			// in place today. A saved state must not share them
			// with the balloons anyway.
			for _, bln := range p.balloons {
				for _, b := range append([]*Balloon{bln}, bln.components...) {
					b.Mems.Add(99)
					b.Groups["changed"]++
					b.LoadedVirtDevs["changed"] = struct{}{}
					if b.cpuTreeAlloc != nil {
						b.cpuTreeAlloc.cacheCloseCpuSets["changed"] = nil
					}
				}
			}
		},
	}
	for name, f := range change {
		t.Run(name, func(t *testing.T) {
			before := dumpState(p)
			kept := slices.Clone(p.balloons)
			restore := p.saveState()
			f()
			require.NotEqual(t, before, harness.Dump(p, stateDumpSkip...), "the test changes nothing")
			restore()
			require.Equal(t, before, dumpState(p))
			// The balloons are the same objects, because the callers of
			// the policy functions keep pointers to them.
			require.Len(t, p.balloons, len(kept))
			for i, bln := range kept {
				require.Same(t, bln, p.balloons[i])
			}
		})
	}
}

// TestRestoreStateAgain tests that a saved state can be restored again, and
// that states can be saved inside each other.
func TestRestoreStateAgain(t *testing.T) {
	h, p := launchStateTest(t)
	release := func() {
		require.NoError(t, p.releaseResources(h.Ctrs["pod0c0"]))
		require.NoError(t, p.releaseResources(h.Ctrs["pod1c0"]))
	}
	before := dumpState(p)
	restore := p.saveState()
	release()
	require.NotEqual(t, before, dumpState(p), "the test changes nothing")
	restore()
	require.Equal(t, before, dumpState(p))

	release()
	restoreInner := p.saveState()
	require.NoError(t, p.releaseResources(h.Ctrs["pod3c0"]))
	restoreInner()
	require.NotNil(t, p.balloonByContainer(h.Ctrs["pod3c0"]))
	restore()
	require.Equal(t, before, dumpState(p))
}
