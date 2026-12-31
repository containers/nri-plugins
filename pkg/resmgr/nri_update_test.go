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
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/policy"
)

// updatePolicy counts the resource updates it is asked for, and refuses them
// with err. It saves the cache while it decides, as the topology-aware policy
// does.
type updatePolicy struct {
	releasePolicy
	updates  int
	err      error
	cache    cache.Cache
	cacheDir string
	// during runs in UpdateResources, before the policy answers, and in
	// ReleaseResources.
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

func (p *updatePolicy) ReleaseResources(c cache.Container) error {
	if p.during != nil {
		p.during(c)
	}
	return nil
}

func (p *updatePolicy) UpdateResources(c cache.Container) error {
	p.updates++
	if p.during != nil {
		p.during(c)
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

	c, err := m.cache.InsertContainer(&nriapi.Container{
		Id:           id,
		PodSandboxId: "test-pod",
		Name:         id,
		State:        cache.ContainerStateRunning,
		Linux:        &nriapi.LinuxContainer{Resources: guaranteedResources(1000)},
	})
	require.NoError(t, err)
	c.SetCpusetCpus("2-3")
	c.SetCpusetMems("0")
	c.ClearPendingUpdate()
	c.ClearPending(cache.NRI)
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

func readCacheFile(t *testing.T, pol *updatePolicy) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(pol.cacheDir, "cache"))
	require.NoError(t, err)
	return string(data)
}

// loadContainer returns the container as the cache file has it.
func loadContainer(t *testing.T, pol *updatePolicy, id string) cache.Container {
	t.Helper()
	loaded, err := cache.NewCache(cache.Options{CacheDir: pol.cacheDir})
	require.NoError(t, err)
	c, ok := loaded.LookupContainer(id)
	require.True(t, ok)
	return c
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

	// The reply repeats the cpuset, which the policy left as it was.
	cpu := updateOf(t, updates, c).GetLinux().GetResources().GetCpu()
	require.Equal(t, "2-3", cpu.GetCpus())
	require.Equal(t, "0", cpu.GetMems())

	// The policy sees the values of the kubelet, and the reply has those that
	// it sets.
	pol.during = func(c cache.Container) {
		require.Equal(t, int64(300000), c.GetCPUQuota())
		setPolicyValues(c)
	}
	updates, err = updateContainer(m, c, guaranteedResources(3000))
	require.NoError(t, err)
	require.Equal(t, int64(3000), requestOf(c))
	requirePolicyValues(t, updateOf(t, updates, c))
}

// TestUpdateContainerRefusalKeepsOnlyRealChanges checks that a refused update
// leaves an update pending for another container only if the policy changed
// the container.
func TestUpdateContainerRefusalKeepsOnlyRealChanges(t *testing.T) {
	m, pol, c := newUpdateTest(t)
	m.cache.ConfigureRDTControl(true)
	m.cache.ConfigureBlockIOControl(true)
	same, waiting := addContainer(t, m, "same"), addContainer(t, m, "waiting")
	waiting.SetCpusetCpus("1")
	changes := map[string]func(cache.Container){
		"shares":  func(c cache.Container) { c.SetCPUShares(512) },
		"quota":   func(c cache.Container) { c.SetCPUQuota(30000) },
		"period":  func(c cache.Container) { c.SetCPUPeriod(50000) },
		"cpus":    func(c cache.Container) { c.SetCpusetCpus("5") },
		"mems":    func(c cache.Container) { c.SetCpusetMems("0-1") },
		"limit":   func(c cache.Container) { c.SetMemoryLimit(50 << 20) },
		"swap":    func(c cache.Container) { c.SetMemorySwap(60 << 20) },
		"rdt":     func(c cache.Container) { c.SetRDTClass("gold") },
		"blockio": func(c cache.Container) { c.SetBlockIOClass("fast") },
	}
	for name := range changes {
		addContainer(t, m, name)
	}
	expected := map[string]*nriapi.ContainerUpdate{}
	pol.err = errors.New("no room")
	pol.during = func(cache.Container) {
		// The policy sets a container to its values, as it does when it
		// gives the others back what they had.
		same.SetCPUShares(same.GetCPUShares())
		same.SetCpusetCpus(same.GetCpusetCpus())
		same.SetCpusetMems(same.GetCpusetMems())
		for name, change := range changes {
			changed, _ := m.cache.LookupContainer(name)
			change(changed)
			expected[name] = proto.Clone(changed.PeekPendingUpdate()).(*nriapi.ContainerUpdate)
		}
	}

	_, err := updateContainer(m, c, guaranteedResources(2000))
	require.Error(t, err)
	require.Nil(t, c.PeekPendingUpdate())
	require.Nil(t, same.PeekPendingUpdate(), "an update without changes is pending")
	require.Equal(t, "1", waiting.PeekPendingUpdate().GetLinux().GetResources().GetCpu().GetCpus(), "an update that was pending is lost")
	for name := range changes {
		changed, _ := m.cache.LookupContainer(name)
		require.True(t, proto.Equal(expected[name], changed.PeekPendingUpdate()), "%s: expected %v, got %v",
			name, expected[name], changed.PeekPendingUpdate())
		require.True(t, changed.HasPending(cache.NRI), name)
	}
}

func TestUpdateContainerRetriesRefusedUpdate(t *testing.T) {
	m, pol, c := newUpdateTest(t)
	setPolicyValues(c)
	c.ClearPendingUpdate()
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
		require.Equal(t, int64(30000), c.GetCPUQuota())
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
	require.Equal(t, int64(2000), requestOf(loadContainer(t, pol, c.GetID())),
		"the saved cache does not have the accepted update")
}

// TestPolicyValuesAreSaved checks that the cache file has the values that a
// policy sets in any container, whatever makes the policy set them.
func TestPolicyValuesAreSaved(t *testing.T) {
	for name, event := range map[string]func(m *resmgr, c cache.Container, set func()) error{
		"a container is resized": func(m *resmgr, c cache.Container, _ func()) error {
			_, err := updateContainer(m, c, guaranteedResources(2000))
			return err
		},
		"a container stops": func(m *resmgr, c cache.Container, _ func()) error {
			_, err := m.nri.StopContainer(context.Background(), testPodSandbox(), &nriapi.Container{Id: c.GetID()})
			return err
		},
		"the policy acts on its own": func(m *resmgr, _ cache.Container, set func()) error {
			set()
			return m.UpdateContainers()
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, pol, c := newUpdateTest(t)
			other := addContainer(t, m, "other")
			require.NoError(t, m.cache.Save())
			set := func() { setPolicyValues(other) }
			pol.during = func(cache.Container) { set() }

			require.NoError(t, event(m, c, set))
			saved := loadContainer(t, pol, "other")
			require.Equal(t, int64(512), saved.GetCPUShares())
			require.Equal(t, int64(30000), saved.GetCPUQuota())
			require.Equal(t, int64(50<<20), saved.GetMemoryLimit())
		})
	}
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

// TestUpdateContainersForgetsRefusedUpdates tests that the policy can ask for
// the update of containers after it has changed them on its own, and then it
// is ready to take a refused update again.
func TestUpdateContainersForgetsRefusedUpdates(t *testing.T) {
	m, pol, _ := newUpdateTest(t)
	require.NoError(t, m.UpdateContainers())
	require.Equal(t, 1, pol.forgets)
}
