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

package resmgr

import (
	"context"
	"testing"

	nriapi "github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
)

// updatePolicy counts the resource updates it is asked for.
type updatePolicy struct {
	releasePolicy
	updates int
	// during runs in UpdateResources, before the policy answers.
	during func(c cache.Container)
}

func (p *updatePolicy) UpdateResources(c cache.Container) error {
	p.updates++
	if p.during != nil {
		p.during(c)
	}
	return nil
}

// guaranteedResources are the resources the kubelet gives a guaranteed
// container of milliCPU and 100M of memory, as an update carries them.
func guaranteedResources(milliCPU int64) *nriapi.LinuxResources {
	quota, period := cache.MilliCPUToQuota(milliCPU)
	return &nriapi.LinuxResources{
		Cpu: &nriapi.LinuxCPU{
			Shares: nriapi.UInt64(cache.MilliCPUToShares(milliCPU)),
			Quota:  nriapi.Int64(quota),
			Period: nriapi.UInt64(period),
		},
		Memory: &nriapi.LinuxMemory{
			Limit: nriapi.Int64(100 << 20),
		},
	}
}

// newUpdateTest returns a resource manager with a guaranteed container of 1
// CPU, which the policy has pinned to CPUs 2-3, and the policy.
func newUpdateTest(t *testing.T) (*resmgr, *updatePolicy, cache.Container) {
	t.Helper()

	m, _ := newTestUpdate(t, &testStub{})
	pol := &updatePolicy{}
	m.policy = pol
	m.nri.byname = map[string]cache.Container{}
	m.cache.DeleteContainer("test-container")

	c, err := m.cache.InsertContainer(&nriapi.Container{
		Id:           "ctr",
		PodSandboxId: "test-pod",
		Name:         "ctr",
		State:        cache.ContainerStateRunning,
		Linux:        &nriapi.LinuxContainer{Resources: guaranteedResources(1000)},
	})
	require.NoError(t, err)
	c.SetCpusetCpus("2-3")
	c.SetCpusetMems("0")
	c.ClearPendingUpdate()

	return m, pol, c
}

// updateContainer sends an UpdateContainer of the container with the
// resources.
func updateContainer(m *resmgr, c cache.Container, res *nriapi.LinuxResources) ([]*nriapi.ContainerUpdate, error) {
	return m.nri.UpdateContainer(context.Background(), testPodSandbox(),
		&nriapi.Container{Id: c.GetID(), PodSandboxId: c.GetPodID(), Name: c.GetName()}, res)
}

// updateOf returns the update of the container in a reply.
func updateOf(t *testing.T, updates []*nriapi.ContainerUpdate, c cache.Container) *nriapi.ContainerUpdate {
	t.Helper()
	for _, u := range updates {
		if u.GetContainerId() == c.GetID() {
			return u
		}
	}
	require.FailNow(t, "no update in the reply", "container %s, reply %v", c.GetID(), updates)
	return nil
}

// setPolicyValues gives the container values that differ from those of
// guaranteedResources.
func setPolicyValues(c cache.Container) {
	c.SetCPUShares(512)
	c.SetCPUQuota(30000)
	c.SetCPUPeriod(50000)
	c.SetMemoryLimit(50 << 20)
	c.SetMemorySwap(60 << 20)
}

// requirePolicyValues verifies that the update has the values of
// setPolicyValues and the cpuset of newUpdateTest.
func requirePolicyValues(t *testing.T, u *nriapi.ContainerUpdate) {
	t.Helper()
	expected := &nriapi.LinuxResources{
		Cpu: &nriapi.LinuxCPU{
			Shares: nriapi.UInt64(512),
			Quota:  nriapi.Int64(30000),
			Period: nriapi.UInt64(50000),
			Cpus:   "2-3",
			Mems:   "0",
		},
		Memory: &nriapi.LinuxMemory{
			Limit: nriapi.Int64(50 << 20),
			Swap:  nriapi.Int64(60 << 20),
		},
	}
	actual := u.GetLinux().GetResources()
	require.True(t, proto.Equal(expected, actual), "expected %v, got %v", expected, actual)
}

// TestUpdateContainerIdenticalUpdate checks the reply to an update that
// repeats the requirements of the container: it has the values that the
// policy has set, and only them.
func TestUpdateContainerIdenticalUpdate(t *testing.T) {
	t.Run("the policy has set all values", func(t *testing.T) {
		m, pol, c := newUpdateTest(t)
		pol.during = setPolicyValues
		_, err := updateContainer(m, c, guaranteedResources(2000))
		require.NoError(t, err)

		for range 2 {
			updates, err := updateContainer(m, c, guaranteedResources(2000))
			require.NoError(t, err)
			require.Equal(t, 1, pol.updates, "the repetition reached the policy")
			requirePolicyValues(t, updateOf(t, updates, c))
		}
	})

	t.Run("the policy has set only the cpuset", func(t *testing.T) {
		m, pol, c := newUpdateTest(t)
		_, err := updateContainer(m, c, guaranteedResources(2000))
		require.NoError(t, err)

		// The runtime applies the values of the kubelet, so the resize
		// stays.
		updates, err := updateContainer(m, c, guaranteedResources(2000))
		require.NoError(t, err)
		require.Equal(t, 1, pol.updates, "the repetition reached the policy")
		reply := updateOf(t, updates, c).GetLinux().GetResources()
		require.Equal(t, "2-3", reply.GetCpu().GetCpus())
		require.Nil(t, reply.GetCpu().GetQuota())
		require.Nil(t, reply.GetMemory().GetLimit())
		require.Equal(t, int64(200000), c.GetCPUQuota())
	})
}
