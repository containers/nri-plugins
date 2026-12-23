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

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
)

// updatePolicy counts the resource updates it is asked for. If shares is set,
// it gives an updated container those CPU shares.
type updatePolicy struct {
	releasePolicy
	updates int
	shares  int64
}

func (p *updatePolicy) UpdateResources(c cache.Container) error {
	p.updates++
	if p.shares != 0 {
		c.SetCPUShares(p.shares)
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

	res := guaranteedResources(1000)
	res.Cpu.Cpus = "2-3"
	res.Cpu.Mems = "0"
	c, err := m.cache.InsertContainer(&nriapi.Container{
		Id:           "ctr",
		PodSandboxId: "test-pod",
		Name:         "ctr",
		State:        cache.ContainerStateRunning,
		Linux:        &nriapi.LinuxContainer{Resources: res},
	})
	require.NoError(t, err)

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

// TestUpdateContainerIdenticalUpdate checks the reply to an update that
// repeats the requirements of the container: it carries only what the policy
// sets, and the cache takes the other values of the update.
func TestUpdateContainerIdenticalUpdate(t *testing.T) {
	m, pol, c := newUpdateTest(t)
	pol.shares = 512

	updates, err := updateContainer(m, c, guaranteedResources(2000))
	require.NoError(t, err)
	require.Equal(t, uint64(512), updateOf(t, updates, c).GetLinux().GetResources().GetCpu().GetShares().GetValue())

	// The kubelet repeats the update, after its restart for instance, and
	// it can add a value which is not a part of the requirements.
	res := guaranteedResources(2000)
	res.Memory.Swap = nriapi.Int64(300 << 20)
	updates, err = updateContainer(m, c, res)
	require.NoError(t, err)
	require.Equal(t, 1, pol.updates, "the repetition reached the policy")
	// The reply repeats what the policy set. The other values are left
	// to the runtime, which applies those of the update.
	reply := updateOf(t, updates, c).GetLinux().GetResources()
	require.Equal(t, uint64(512), reply.GetCpu().GetShares().GetValue())
	require.Equal(t, "2-3", reply.GetCpu().GetCpus())
	require.Nil(t, reply.GetCpu().GetQuota())
	require.Nil(t, reply.GetMemory().GetLimit())
	require.Nil(t, reply.GetMemory().GetSwap())
	require.Equal(t, int64(300<<20), c.GetMemorySwap())
}
