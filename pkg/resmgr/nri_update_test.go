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
	"errors"
	"os"
	"path/filepath"
	"testing"

	nriapi "github.com/containerd/nri/pkg/api"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/policy"
)

// updatePolicy counts the resource updates it is asked for, and refuses them
// with err. If shares is set, it gives an updated container those CPU shares.
// It saves the cache while it decides, as the topology-aware policy does.
type updatePolicy struct {
	releasePolicy
	updates  int
	err      error
	shares   int64
	cache    cache.Cache
	cacheDir string
	// during runs in UpdateResources, before the policy answers.
	during func(c cache.Container)
	// zoneReads counts the reads of the topology zones, which the resource
	// manager does when it updates the node resources.
	zoneReads int
	forgets   int
}

func (p *updatePolicy) GetTopologyZones() []*policy.TopologyZone {
	p.zoneReads++
	return nil
}

func (p *updatePolicy) ForgetRefusedUpdates() { p.forgets++ }

func (p *updatePolicy) UpdateResources(c cache.Container) error {
	p.updates++
	if p.during != nil {
		p.during(c)
	}
	if p.err == nil && p.shares != 0 {
		c.SetCPUShares(p.shares)
	}
	if err := p.cache.Save(); err != nil {
		return err
	}
	return p.err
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

	cacheDir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.Mkdir(cacheDir, 0700))
	m, _ := newTestUpdateIn(t, &testStub{}, cacheDir)
	pol := &updatePolicy{cache: m.cache, cacheDir: cacheDir}
	m.policy = pol
	m.nri.byname = map[string]cache.Container{}
	m.cache.DeleteContainer("test-container")

	return m, pol, addContainer(t, m, "ctr")
}

// addContainer adds a guaranteed container of 1 CPU, which the policy has
// pinned to CPUs 2-3, to the cache.
func addContainer(t *testing.T, m *resmgr, id string) cache.Container {
	t.Helper()

	res := guaranteedResources(1000)
	res.Cpu.Cpus = "2-3"
	res.Cpu.Mems = "0"
	c, err := m.cache.InsertContainer(&nriapi.Container{
		Id:           id,
		PodSandboxId: "test-pod",
		Name:         id,
		State:        cache.ContainerStateRunning,
		Linux:        &nriapi.LinuxContainer{Resources: res},
	})
	require.NoError(t, err)
	return c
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

func readCacheFile(t *testing.T, pol *updatePolicy) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pol.cacheDir, "cache"))
	require.NoError(t, err)
	return string(data)
}

func requestOf(c cache.Container) int64 {
	qty := c.GetResourceRequirements().Requests[corev1.ResourceCPU]
	return qty.MilliValue()
}

func TestUpdateContainerCommitsAcceptedUpdate(t *testing.T) {
	m, pol, c := newUpdateTest(t)

	updates, err := updateContainer(m, c, guaranteedResources(2000))
	require.NoError(t, err)
	require.Equal(t, 1, pol.updates)
	require.Equal(t, int64(2000), requestOf(c))
	_, pending := c.GetResourceUpdates()
	require.False(t, pending, "an accepted update is still pending")
	require.Equal(t, 1, pol.zoneReads, "the node resources were not updated")

	// The reply repeats the cpuset which the policy left as it was.
	cpu := updateOf(t, updates, c).GetLinux().GetResources().GetCpu()
	require.Equal(t, "2-3", cpu.GetCpus())
	require.Equal(t, "0", cpu.GetMems())
}

// TestUpdateContainerRefusalKeepsOnlyRealChanges checks that a refused update
// leaves an update pending for another container only if the policy moved
// the container.
func TestUpdateContainerRefusalKeepsOnlyRealChanges(t *testing.T) {
	m, pol, c := newUpdateTest(t)
	same, moved, waiting := addContainer(t, m, "same"), addContainer(t, m, "moved"), addContainer(t, m, "waiting")
	waiting.SetCpusetCpus("1")
	pol.err = errors.New("no room")
	pol.during = func(cache.Container) {
		// The policy sets a container to its values, as it does when it
		// gives the others back what they had.
		same.SetCpusetCpus(same.GetCpusetCpus())
		same.SetCpusetMems(same.GetCpusetMems())
		moved.SetCpusetMems("0-1")
	}

	_, err := updateContainer(m, c, guaranteedResources(2000))
	require.Error(t, err)
	require.Nil(t, c.PeekPendingUpdate())
	require.Nil(t, same.PeekPendingUpdate(), "an update without changes is pending")
	require.Equal(t, "0-1", moved.PeekPendingUpdate().GetLinux().GetResources().GetCpu().GetMems(), "a moved container has no update")
	require.Equal(t, "1", waiting.PeekPendingUpdate().GetLinux().GetResources().GetCpu().GetCpus(), "an update that was pending is lost")
}

func TestUpdateContainerRetriesRefusedUpdate(t *testing.T) {
	m, pol, c := newUpdateTest(t)
	pol.err = errors.New("no room")
	require.NoError(t, m.cache.Save())
	before := readCacheFile(t, pol)

	for i := 1; i <= 2; i++ {
		_, err := updateContainer(m, c, guaranteedResources(2000))
		require.Error(t, err, "UpdateContainer #%d succeeded", i)
		require.Equal(t, i, pol.updates)
		require.Equal(t, int64(1000), requestOf(c))
		_, pending := c.GetResourceUpdates()
		require.False(t, pending, "a refused update is still pending")
		require.Equal(t, int64(100000), c.GetCPUQuota())
		// The kubelet repeats a refused update again and again.
		require.Nil(t, c.PeekPendingUpdate(), "a refused update left an update for the runtime")
		require.Equal(t, before, readCacheFile(t, pol), "a refused update changed the cache file")
		require.Zero(t, pol.zoneReads, "a refused update updated the node resources")
	}

	// Once the policy accepts the retry, it is committed.
	pol.err = nil
	_, err := updateContainer(m, c, guaranteedResources(2000))
	require.NoError(t, err)
	require.Equal(t, int64(2000), requestOf(c))
	// The file has the update, although the policy saved the cache before
	// the update was accepted.
	loaded, err := cache.NewCache(cache.Options{CacheDir: pol.cacheDir})
	require.NoError(t, err)
	lc, ok := loaded.LookupContainer(c.GetID())
	require.True(t, ok)
	require.Equal(t, int64(2000), requestOf(lc), "the saved cache does not have the accepted update")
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

// TestUpdateContainersForgetsRefusedUpdates tests that the policy can ask for
// the update of containers after it has changed them on its own, and then it
// is ready to take a refused update again.
func TestUpdateContainersForgetsRefusedUpdates(t *testing.T) {
	m, pol, _ := newUpdateTest(t)
	require.NoError(t, m.UpdateContainers())
	require.Equal(t, 1, pol.forgets)
}
