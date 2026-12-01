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
	"slices"
	"testing"

	nriapi "github.com/containerd/nri/pkg/api"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/control"
	"github.com/containers/nri-plugins/pkg/resmgr/policy"
)

// releasePolicy records the containers whose resources it is asked to release.
type releasePolicy struct {
	testPolicy
	released []string
}

func (p *releasePolicy) ReleaseResources(c cache.Container) error {
	p.released = append(p.released, c.GetID())
	return nil
}

func (*releasePolicy) GetTopologyZones() []*policy.TopologyZone            { return nil }
func (*releasePolicy) GetExtendedResources() map[string]*resource.Quantity { return nil }
func (*releasePolicy) ActivePolicy() string                                { return "test" }

// newReleaseTest returns a resource manager with one pod and one container of
// that pod in each of the given states.
func newReleaseTest(t *testing.T, states ...cache.ContainerState) (*resmgr, *releasePolicy, []cache.Container) {
	t.Helper()

	m, _ := newTestUpdate(t, &testStub{})
	pol := &releasePolicy{}
	m.policy = pol

	ctl, err := control.NewControl(m.cache)
	if err != nil {
		t.Fatalf("failed to create control: %v", err)
	}
	m.control = ctl

	// newTestUpdate's own container is running; it is not part of these tests.
	m.cache.DeleteContainer("test-container")

	ctrs := []cache.Container{}
	for i, state := range states {
		c, err := m.cache.InsertContainer(&nriapi.Container{
			Id:           "ctr-" + string(rune('a'+i)),
			PodSandboxId: "test-pod",
			Name:         "ctr-" + string(rune('a'+i)),
		}, cache.WithContainerState(state))
		if err != nil {
			t.Fatalf("failed to insert container: %v", err)
		}
		ctrs = append(ctrs, c)
	}

	return m, pol, ctrs
}

func testPodSandbox() *nriapi.PodSandbox {
	return &nriapi.PodSandbox{Id: "test-pod", Name: "test-pod", Namespace: "default"}
}

// A container the runtime failed to create after we allocated is left Created,
// and the runtime sends only the pod's events for it. Removing the pod must
// release it, and nothing else.
func TestRemovePodSandboxReleasesUnstoppedContainers(t *testing.T) {
	m, pol, ctrs := newReleaseTest(t,
		cache.ContainerStateCreated, // created, never started: holds an allocation
		cache.ContainerStateRunning, // running, never stopped: holds an allocation
		cache.ContainerStateExited,  // stopped: already released
		cache.ContainerStateStale,   // allocation failed: holds nothing
	)

	if err := m.nri.RemovePodSandbox(context.Background(), testPodSandbox()); err != nil {
		t.Fatalf("RemovePodSandbox failed: %v", err)
	}

	want := []string{ctrs[0].GetID(), ctrs[1].GetID()}
	slices.Sort(pol.released)
	if !slices.Equal(pol.released, want) {
		t.Errorf("released %v, want %v", pol.released, want)
	}
}

func TestStopPodSandboxReleasesUnstoppedContainers(t *testing.T) {
	m, pol, ctrs := newReleaseTest(t, cache.ContainerStateCreated, cache.ContainerStateExited)

	if err := m.nri.StopPodSandbox(context.Background(), testPodSandbox()); err != nil {
		t.Fatalf("StopPodSandbox failed: %v", err)
	}
	if !slices.Equal(pol.released, []string{ctrs[0].GetID()}) {
		t.Errorf("released %v, want [%s]", pol.released, ctrs[0].GetID())
	}
	if state := ctrs[0].GetState(); state != cache.ContainerStateExited {
		t.Errorf("released container is in state %v, want exited", state)
	}

	// The pod's removal after that must not release it a second time.
	if err := m.nri.RemovePodSandbox(context.Background(), testPodSandbox()); err != nil {
		t.Fatalf("RemovePodSandbox failed: %v", err)
	}
	if len(pol.released) != 1 {
		t.Errorf("released %v, want one release in total", pol.released)
	}
}

func TestRemoveContainerReleasesUnstoppedContainer(t *testing.T) {
	m, pol, ctrs := newReleaseTest(t, cache.ContainerStateCreated, cache.ContainerStateExited)

	for _, c := range ctrs {
		err := m.nri.RemoveContainer(context.Background(), testPodSandbox(),
			&nriapi.Container{Id: c.GetID(), PodSandboxId: "test-pod", Name: c.GetName()})
		if err != nil {
			t.Fatalf("RemoveContainer(%s) failed: %v", c.GetID(), err)
		}
	}

	if !slices.Equal(pol.released, []string{ctrs[0].GetID()}) {
		t.Errorf("released %v, want [%s]", pol.released, ctrs[0].GetID())
	}
	if _, ok := m.cache.LookupContainer(ctrs[0].GetID()); ok {
		t.Errorf("removed container is still in the cache")
	}
}
