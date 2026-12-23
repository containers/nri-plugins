// Copyright 2026 Intel Corporation. All Rights Reserved.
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

//go:build !e2eish_generate

package topologyaware

import (
	"testing"
	"time"

	nri "github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
)

// TestRefusedUpdateChangesNothing checks that a container update which the
// policy refuses leaves everything as it was: the grant of the container
// with its cold start timer, the free CPUs of the pools, the memory zones,
// and the cpusets of all containers, with no update pending for any of them.
// It tries containers with exclusive, shared, reserved and isolated CPUs,
// with CPUs claimed through DRA and one in its cold start, each with an
// update which the kubelet repeats many times. The timer of the cold start
// must keep running, and it must stop when an update is accepted.
func TestRefusedUpdateChangesNothing(t *testing.T) {
	const memoryTypes = `OVERRIDE_SYS_MEMORY_TYPE={"2": "DRAM", "3": "PMEM"}`
	if harness.Reexec(t, memoryTypes) {
		return
	}
	s := harness.NewScript(t, e2eishPlugin)
	s.SetCmdline("isolcpus=1,2")
	s.Launch(genN4c16, genN4c16BaseConfig, `
config:
  dra:
    enabled: true
  reservedResources:
    cpu: cpuset:0
extraEnv:
  OVERRIDE_SYS_MEMORY_TYPE: '''{"2": "DRAM", "3": "PMEM"}'''
`)
	annotated := func(key, value string) map[string]string {
		return map[string]string{key + ".resource-policy.nri.io/pod": value}
	}
	s.CreateGuaranteed(harness.PodSpec{CPU: "2"})                                                           // exclusive CPUs
	s.CreateBurstable(harness.PodSpec{CPUReq: "300m", CPULim: "600m", MemLim: "100M"})                      // shared CPUs
	s.CreateGuaranteed(harness.PodSpec{CPU: "1500m"})                                                       // exclusive and shared CPUs
	s.CreateGuaranteed(harness.PodSpec{CPU: "50m", Annotations: annotated("prefer-reserved-cpus", "true")}) // reserved CPUs
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: annotated("prefer-isolated-cpus", "true")})   // an isolated CPU
	s.CreateClaimTemplate("default", e2eishClaimTemplate("claimed", 2, 3))                                  // CPUs claimed through DRA
	e2eishClaimPod(s, "claimed")
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{ // in its cold start
		"cold-start.resource-policy.nri.io/pod":  "{ duration: 30s }",
		"memory-type.resource-policy.nri.io/pod": "DRAM,PMEM",
	}})
	h := s.Harness()
	p := h.Policy.(*policy)
	require.Len(t, h.Running(), 7)

	// The policy gives the memory back as it does after a restart: with
	// a new memory request for the zone which the container had. So the
	// age and the affinity of the request can differ, and the memory
	// allocator counts the changes.
	skip := []string{
		"*policyapi.BackendOptions", "system.System", "cpuallocator.CPUAllocator", "*topologyaware.TopologyAwareMetrics",
		"cache.cache.Pods", "cache.cache.Cfg", "cache.container.cache", "sync.RWMutex", "time.Time",
		"libmem.Allocator.nodes", "libmem.Allocator.masks", "libmem.Allocator.custom",
		"libmem.Allocator.version", "libmem.Request.created", "libmem.Request.affinity",
	}
	// update does what the resource manager does with an update of the CPU
	// request of a container to milli mCPU.
	update := func(c cache.Container, milli int64) error {
		restore := c.SaveResources()
		restoreUnchanged := cache.SaveResourcesOfOthers(h.Cache, c)
		quota, period := cache.MilliCPUToQuota(milli)
		c.SetResourceUpdates(&nri.LinuxResources{Cpu: &nri.LinuxCPU{
			Shares: nri.UInt64(cache.MilliCPUToShares(milli)),
			Quota:  nri.Int64(quota),
			Period: nri.UInt64(period),
		}})
		if err := p.UpdateResources(c); err != nil {
			restore()
			restoreUnchanged()
			return err
		}
		c.CommitResourceUpdates()
		return nil
	}
	for _, name := range h.Running() {
		if name == "claimedc0" {
			// An update of a container with claimed CPUs is not
			// refused.
			continue
		}
		t.Run(name, func(t *testing.T) {
			c := h.Ctrs[name]
			// The runtime has taken the updates that are pending, so that the
			// dumps show the ones that the refusals leave.
			for _, o := range h.Ctrs {
				o.GetPendingAdjustment()
				o.ClearPendingUpdate()
			}
			before := harness.Dump(p, skip...)
			timer := coldStartTimer(p, c)
			for range 100 {
				// An update for 100 CPUs, which do not exist.
				require.Error(t, update(c, 100000))
			}
			require.Equal(t, before, harness.Dump(p, skip...))
			// The cold start goes on with the same timer, which
			// still runs: Reset tells whether it did.
			require.Same(t, timer, coldStartTimer(p, c))
			if timer != nil {
				require.True(t, timer.Reset(30*time.Second), "the refused updates stopped the cold start timer")
			}
		})
	}

	// An accepted update ends the cold start.
	c := h.Ctrs["pod6c0"]
	timer := coldStartTimer(p, c)
	require.NotNil(t, timer)
	require.NoError(t, update(c, 2000))
	require.False(t, timer.Stop(), "the cold start timer still runs after an accepted update")
}

func coldStartTimer(p *policy, c cache.Container) *time.Timer {
	g, _ := p.allocations.getGrant(c.GetID())
	return g.(*grant).coldStartTimer
}
