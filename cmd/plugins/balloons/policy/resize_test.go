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
	"bytes"
	"cmp"
	"testing"

	"github.com/stretchr/testify/require"

	logger "github.com/containers/nri-plugins/pkg/log"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
)

// resizeConfig has a balloon type of a fixed size, one which grows and
// shrinks freely, one of which there can be only one balloon, and one which
// has an empty balloon from the start.
const resizeConfig = `
config:
  balloonTypes:
  - name: fixed4
    minCPUs: 4
    maxCPUs: 4
  - name: dynamic
  - name: single
    maxCPUs: 3
    maxBalloons: 1
  - name: pre
    minBalloons: 1
    maxBalloons: 1
    maxCPUs: 2
`

// createIn creates a guaranteed pod of one container with the CPU in a
// balloon of the type.
func createIn(s *harness.Script, balloonType, cpu string) {
	s.CreateGuaranteed(harness.PodSpec{CPU: cpu, Annotations: map[string]string{balloonKey: balloonType}})
}

// cpuResources are the resources of a guaranteed container with the CPU.
func cpuResources(milliCPU int64) harness.Resources {
	return harness.Resources{CPUReq: milliCPU, CPULim: milliCPU}
}

// resize resizes the first container of a pod in place to milliCPU, as the
// resize-cpu helper of the e2e tests does, and returns the error of the
// policy if it refuses the resize.
func resize(s *harness.Script, pod string, milliCPU int64) error {
	return s.Harness().ResizeContainer(pod, pod+"c0", cpuResources(milliCPU))
}

// policyOf returns the policy of the script.
func policyOf(s *harness.Script) *balloons {
	return s.Harness().Policy.(*balloons)
}

// requestOf returns the committed CPU request of a container, in mCPU.
func requestOf(s *harness.Script, ctr string) int {
	return policyOf(s).containerRequestedMilliCpus(s.Harness().Ctrs[ctr].GetID())
}

// balloonOf returns the name of the balloon of a container.
func balloonOf(s *harness.Script, ctr string) string {
	bln := policyOf(s).balloonByContainer(s.Harness().Ctrs[ctr])
	if bln == nil {
		return ""
	}
	return bln.PrettyName()
}

// cpusets returns the CPUs of every running container.
func cpusets(s *harness.Script) map[string]harness.Set {
	cpus := map[string]harness.Set{}
	for _, name := range s.Harness().Running() {
		cpus[name] = s.CPUs(name)
	}
	return cpus
}

// requireRoom checks that no balloon has fewer CPUs than CPU requests.
func requireRoom(t *testing.T, s *harness.Script) {
	t.Helper()
	p := policyOf(s)
	for _, bln := range p.balloons {
		require.GreaterOrEqual(t, p.freeMilliCpus(bln), 0, "balloon %s has too few CPUs", bln)
	}
}

// resizeStep is a resize of the first container of a pod, and what the policy
// does for it.
type resizeStep struct {
	pod     string
	res     harness.Resources
	balloon string // the balloon of the container after the resize
	cpus    int    // the number of CPUs of the container, if not 0
	mems    int    // the number of memory nodes of the container, if not 0
	fits    bool   // the resize changes nothing, not even the updates for the runtime
}

// TestResizeAccepted checks the resizes which the policy accepts. The other
// containers keep their CPUs in all of them, and a container that stays in its
// balloon stays in the same Balloon.
func TestResizeAccepted(t *testing.T) {
	both := `
config:
  balloonTypes:
  - name: part-a
    maxCPUs: 2
    cpuClass: fast
  - name: part-b
    maxCPUs: 2
    cpuClass: fast
  - name: both
    components:
    - balloonType: part-a
    - balloonType: part-b
`
	for _, tc := range []struct {
		name   string
		config string
		create func(t *testing.T, s *harness.Script)
		steps  []resizeStep
	}{{
		name: "fits in the balloon",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "1")
		},
		steps: []resizeStep{{pod: "pod0", res: cpuResources(2000), balloon: "fixed4[0]", cpus: 4, fits: true}},
	}, {
		// A composite balloon sets every CPU again if it is resized to
		// the size it has.
		name:   "fits in a composite balloon",
		config: both,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "both", "500m")
			createIn(s, "both", "500m")
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(1500), balloon: "both[0]", cpus: 2, fits: true}},
	}, {
		// The memory nodes follow the balloon to new NUMA nodes, and they stay
		// when the balloon shrinks.
		name: "inflates and deflates the balloon",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "dynamic", "1")
			createIn(s, "fixed4", "1")
		},
		steps: []resizeStep{
			{pod: "pod0", res: cpuResources(3000), balloon: "dynamic[0]", cpus: 3},
			{pod: "pod0", res: cpuResources(1000), balloon: "dynamic[0]", cpus: 1},
			{pod: "pod0", res: cpuResources(5000), balloon: "dynamic[0]", cpus: 5, mems: 4},
			{pod: "pod0", res: cpuResources(1000), balloon: "dynamic[0]", cpus: 1, mems: 4},
		},
	}, {
		// The balloon grows to exactly the CPUs it can have.
		name:   "inflates to maxCPUs",
		create: func(t *testing.T, s *harness.Script) { createIn(s, "single", "1") },
		steps:  []resizeStep{{pod: "pod0", res: cpuResources(3000), balloon: "single[0]", cpus: 3}},
	}, {
		name: "moves to a new balloon",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "2")
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(4000), balloon: "fixed4[1]", cpus: 4}},
	}, {
		// The balloon has 3 CPUs and there are free CPUs for the resize,
		// but maxCPUs allows only one of them.
		name: "moves to a new balloon because of maxCPUs",
		config: `
config:
  balloonTypes:
  - name: capped
    maxCPUs: 4
  - name: filler
`,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "capped", "2500m")
			createIn(s, "capped", "500m")
			createIn(s, "filler", "10")
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(2000), balloon: "capped[1]", cpus: 2}},
	}, {
		name:   "moves to a new composite balloon because of maxCPUs of the components",
		config: both,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "both", "2500m")
			createIn(s, "both", "500m")
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(2000), balloon: "both[1]", cpus: 2}},
	}, {
		name: "moves to an existing balloon",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "fixed4", "3")
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "1")
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(2000), balloon: "fixed4[1]", cpus: 4}},
	}, {
		// All 3 CPUs of the balloon are in its second component. An equal
		// share for both components would take one more CPU.
		name: "shrinks in a composite balloon with unequal components",
		config: `
config:
  balloonTypes:
  - name: part
  - name: part3
    minCPUs: 3
  - name: uneven
    maxCPUs: 3
    components:
    - balloonType: part
    - balloonType: part3
`,
		create: func(t *testing.T, s *harness.Script) { createIn(s, "uneven", "2") },
		steps:  []resizeStep{{pod: "pod0", res: cpuResources(1000), balloon: "uneven[0]", cpus: 3}},
	}, {
		// 2001 mCPU does not divide evenly between the two components.
		name:   "grows and shrinks in a composite balloon",
		config: both,
		create: func(t *testing.T, s *harness.Script) { createIn(s, "both", "1") },
		steps: []resizeStep{
			{pod: "pod0", res: cpuResources(2001), balloon: "both[0]", cpus: 4},
			{pod: "pod0", res: cpuResources(1000), balloon: "both[0]", cpus: 2},
		},
	}, {
		name: "gets a CPU request, then changes only the CPU limit and the memory",
		create: func(t *testing.T, s *harness.Script) {
			s.CreateBurstable(harness.PodSpec{CPUReq: "0", CPULim: "0", Annotations: map[string]string{balloonKey: "dynamic"}})
		},
		steps: []resizeStep{
			{pod: "pod0", res: harness.Resources{CPUReq: 2000, CPULim: 3000, MemReq: 100e6, MemLim: 200e6}, balloon: "dynamic[0]", cpus: 2},
			{pod: "pod0", res: harness.Resources{CPUReq: 2000, CPULim: 4000, MemReq: 200 << 20, MemLim: 400 << 20}, balloon: "dynamic[0]", cpus: 2},
		},
	}, {
		// The kubelet gives a request of 1 mCPU the smallest CPU shares, which
		// the cache takes for no request.
		name:   "shrinks to no CPU request",
		create: func(t *testing.T, s *harness.Script) { createIn(s, "dynamic", "2") },
		steps:  []resizeStep{{pod: "pod0", res: cpuResources(0), balloon: "dynamic[0]", cpus: 1}},
	}, {
		name: "is in no balloon",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "dynamic", "1")
			s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{cache.PreserveCpuKey: "true"}})
		},
		steps: []resizeStep{{pod: "pod1", res: cpuResources(3000), balloon: ""}},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := launchOn16Cpus(t, cpuClasses, cmp.Or(tc.config, resizeConfig))
			tc.create(t, s)
			for _, step := range tc.steps {
				ctr := step.pod + "c0"
				before := cpusets(s)
				for name := range before {
					// The runtime has taken the adjustment of the creation.
					s.Harness().Ctrs[name].GetPendingAdjustment()
				}
				bln := p.balloonByContainer(s.Harness().Ctrs[ctr])

				require.NoError(t, s.Harness().ResizeContainer(step.pod, ctr, step.res))
				require.Equal(t, int(step.res.CPUReq), requestOf(s, ctr))
				require.Equal(t, step.balloon, balloonOf(s, ctr))
				if bln != nil && bln.PrettyName() == step.balloon {
					require.Same(t, bln, p.balloonByContainer(s.Harness().Ctrs[ctr]), "the container moved")
				}
				if step.cpus != 0 {
					require.Len(t, s.CPUs(ctr), step.cpus)
				}
				if step.mems != 0 {
					require.Len(t, s.Mems(ctr), step.mems)
				}
				requireRoom(t, s)
				for name, cpus := range before {
					if name != ctr {
						require.Equal(t, cpus, s.CPUs(name), "the CPUs of %s changed", name)
						if step.fits {
							require.Nil(t, s.Harness().Ctrs[name].PeekPendingUpdate(), "%s got an update", name)
						}
					}
				}
			}
		})
	}
}

// TestResizeMoveTakesCPUsOfOldBalloon checks that a container can move to a
// new balloon which needs the CPUs that its old balloon gives up. Without
// them, the node has too few free CPUs for the new balloon.
func TestResizeMoveTakesCPUsOfOldBalloon(t *testing.T) {
	s, p := launchOn16Cpus(t, `
config:
  balloonTypes:
  - name: capped
    maxCPUs: 4
  - name: filler
`)
	createIn(s, "capped", "1")
	createIn(s, "capped", "2")
	createIn(s, "filler", "10")
	require.Equal(t, 2, p.freeCpus.Size(), "the move would not need the CPUs of the old balloon")

	require.NoError(t, resize(s, "pod1", 4000))
	require.Equal(t, "capped[1]", balloonOf(s, "pod1c0"))
	require.Len(t, s.CPUs("pod1c0"), 4)
	require.Len(t, s.CPUs("pod0c0"), 1)
	requireRoom(t, s)
}

// TestResizeRefusedChangesNothing checks that a resize which no balloon can
// take is refused, and that the policy and the cache are then exactly as they
// were before it.
func TestResizeRefusedChangesNothing(t *testing.T) {
	sharing := `
config:
  balloonTypes:
  - name: sharer
    shareIdleCPUsInSame: system
  - name: fixed4
    minCPUs: 4
    maxCPUs: 4
  - name: dynamic
`
	for _, tc := range []struct {
		name     string
		config   string
		create   func(t *testing.T, s *harness.Script)
		pod      string
		milliCPU int64
		reason   string // in the error
	}{{
		// The attempt to move takes CPUs which the sharer shares as idle
		// CPUs, before it finds that a new balloon is too small.
		name:   "the move takes idle CPUs from the sharer",
		config: sharing,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "sharer", "1")
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "1")
			createIn(s, "dynamic", "2")
		},
		pod: "pod1", milliCPU: 5000, reason: "fixed4[0]",
	}, {
		// The move releases the container first. That deletes its
		// balloon, so the undo must create it again with the same number
		// and CPUs.
		name:   "alone in its balloon",
		config: sharing,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "sharer", "1")
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "4")
		},
		pod: "pod2", milliCPU: 6000, reason: "fixed4[1]",
	}, {
		// The release of the container frees CPUs, which the sharer takes
		// as idle CPUs for a while.
		name:   "the release frees CPUs that the sharer takes",
		config: sharing,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "fixed4", "1")
			createIn(s, "fixed4", "4")
			createIn(s, "fixed4", "4")
			createIn(s, "dynamic", "2")
			createIn(s, "sharer", "1")
		},
		pod: "pod1", milliCPU: 5000, reason: "fixed4[1]",
	}, {
		// The memory nodes of a container grow with its balloon but do not
		// shrink with it. The attempt allocates its memory again.
		name: "with memory nodes which grew before",
		config: `
config:
  balloonTypes:
  - name: cap6
    maxCPUs: 6
`,
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "cap6", "1")
			require.NoError(t, resize(s, "pod0", 6000))
			require.NoError(t, resize(s, "pod0", 1000))
			require.Greater(t, len(s.Mems("pod0c0")), 1, "the memory nodes of pod0c0 shrank with its balloon")
		},
		pod: "pod0", milliCPU: 7000, reason: "cap6[0]",
	}, {
		// The move empties the balloon, which then looks like a balloon for a
		// new container.
		name: "in a balloon which stays when it is empty",
		create: func(t *testing.T, s *harness.Script) {
			createIn(s, "pre", "1")
		},
		pod: "pod0", milliCPU: 3000, reason: "pre[0]",
	}, {
		name: "in a composite balloon beyond its components",
		config: `
config:
  balloonTypes:
  - name: part-a
    maxCPUs: 2
    cpuClass: fast
  - name: part-b
    maxCPUs: 2
    cpuClass: fast
  - name: both
    maxBalloons: 1
    components:
    - balloonType: part-a
    - balloonType: part-b
`,
		create: func(t *testing.T, s *harness.Script) { createIn(s, "both", "1") },
		pod:    "pod0", milliCPU: 5000, reason: "both[0]",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := launchOn16Cpus(t, cpuClasses, cmp.Or(tc.config, resizeConfig))
			tc.create(t, s)
			before := dumpState(p)

			err := resize(s, tc.pod, tc.milliCPU)
			require.ErrorContains(t, err, "cannot resize container")
			require.ErrorContains(t, err, tc.reason)
			require.Equal(t, before, dumpState(p))
			requireRoom(t, s)
		})
	}
}

// TestResizeShrinkMakesRoomForRefused checks that a resize which is refused
// for lack of room succeeds when another container of the balloon shrinks.
func TestResizeShrinkMakesRoomForRefused(t *testing.T) {
	s, _ := launchOn16Cpus(t, resizeConfig)
	createIn(s, "single", "1")
	createIn(s, "single", "2")
	require.Error(t, resize(s, "pod0", 2000))

	// The harness retries the refused resize after the shrink, as the
	// kubelet does.
	require.NoError(t, resize(s, "pod1", 1000))
	require.Equal(t, 2000, requestOf(s, "pod0c0"))
	require.Len(t, s.CPUs("pod0c0"), 3)
	require.Equal(t, s.CPUs("pod0c0"), s.CPUs("pod1c0"))
}

// TestResizeSurvivesSyncAndReconfigure checks that a resized container keeps
// its new size when the policy allocates all containers again at a
// synchronization and at a change of the configuration.
func TestResizeSurvivesSyncAndReconfigure(t *testing.T) {
	s, p := launchOn16Cpus(t, resizeConfig)
	createIn(s, "dynamic", "1")
	require.NoError(t, resize(s, "pod0", 3000))
	require.Len(t, s.CPUs("pod0c0"), 3)

	ctrs := []cache.Container{s.Harness().Ctrs["pod0c0"]}
	require.NoError(t, p.Sync(ctrs, ctrs))
	require.Len(t, s.CPUs("pod0c0"), 3)

	cfg := p.bpoptions.DeepCopy()
	cfg.BalloonDefs = append(cfg.BalloonDefs, &BalloonDef{Name: "another"})
	require.NoError(t, p.Reconfigure(cfg))
	require.Len(t, s.CPUs("pod0c0"), 3)
}

// TestResizeMoveLeavesSchedulingToCreation checks that a new container gets
// the scheduling class of its balloon, and that a container which moves to
// another balloon does not try to apply the scheduling class of the balloon.
// The runtime takes scheduling parameters only at the creation of the
// container, and the cache logs an error for an attempt later.
func TestResizeMoveLeavesSchedulingToCreation(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
config:
  schedulingClasses:
  - name: realtime
    policy: fifo
    priority: 42
  balloonTypes:
  - name: fixed4
    minCPUs: 4
    maxCPUs: 4
    schedulingClass: realtime
`)
	createIn(s, "fixed4", "1")
	createIn(s, "fixed4", "2")
	scheduler := s.Harness().Ctrs["pod0c0"].GetPendingAdjustment().GetLinux().GetScheduler()
	require.Equal(t, int32(42), scheduler.GetPriority(), "pod0c0 did not get the scheduling class of its balloon")
	log := &bytes.Buffer{}
	defer logger.SetOutput(logger.SetOutput(log))

	require.NoError(t, resize(s, "pod1", 4000))
	require.Equal(t, "fixed4[1]", balloonOf(s, "pod1c0"), "the container did not move")
	require.NotContains(t, log.String(), "scheduling")
}
