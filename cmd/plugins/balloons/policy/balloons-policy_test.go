// Copyright 2022 Intel Corporation. All Rights Reserved.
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
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	policy "github.com/containers/nri-plugins/pkg/resmgr/policy"
	harness "github.com/containers/nri-plugins/pkg/testutils/e2eish"
)

func TestChangesBalloons(t *testing.T) {
	tcases := []struct {
		name          string
		opts1         *BalloonsOptions
		opts2         *BalloonsOptions
		expectedValue bool
	}{
		{
			name:          "both options are nil",
			expectedValue: false,
		},
		{
			name:          "one option is nil",
			opts2:         &BalloonsOptions{},
			expectedValue: true,
		},
		{
			name: "reserved pool namespaces differ by len",
			opts1: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{"ns0"},
			},
			opts2: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{},
			},
			expectedValue: true,
		},
		{
			name: "reserved pool namespaces differ by content",
			opts1: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{"ns0"},
			},
			opts2: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{"ns1"},
			},
			expectedValue: true,
		},
		{
			name: "idle cpu classes differ",
			opts1: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{"ns0"},
			},
			opts2: &BalloonsOptions{
				IdleCpuClass:           "icc1",
				ReservedPoolNamespaces: []string{"ns0"},
			},
			expectedValue: false,
		},
		{
			name: "balloon defs differ",
			opts1: &BalloonsOptions{
				IdleCpuClass:           "icc0",
				ReservedPoolNamespaces: []string{"ns0"},
				BalloonDefs:            []*BalloonDef{},
			},
			opts2: &BalloonsOptions{
				IdleCpuClass:           "icc1",
				ReservedPoolNamespaces: []string{"ns0"},
				BalloonDefs:            []*BalloonDef{},
			},
			expectedValue: false,
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			value := changesBalloons(tc.opts1, tc.opts2)
			if value != tc.expectedValue {
				t.Errorf("Expected return value %v but got %v", tc.expectedValue, value)
			}
		})
	}
}

func TestPodResourceDeviceName(t *testing.T) {
	tcases := []struct {
		name             string
		dev              string
		expectedResource string
		expectedOk       bool
	}{
		{
			name:             "pod resource device",
			dev:              "podresourceapi:telco.com/nic",
			expectedResource: "telco.com/nic",
			expectedOk:       true,
		},
		{
			name:             "pod resource device with a glob pattern",
			dev:              "podresourceapi:tech.com/*",
			expectedResource: "tech.com/*",
			expectedOk:       true,
		},
		{
			name:       "pod resource device without a resource name",
			dev:        "podresourceapi:",
			expectedOk: true,
		},
		{
			name: "ordinary device",
			dev:  "/dev/nvme0n1",
		},
		{
			name: "device name containing but not starting with the prefix",
			dev:  "/dev/podresourceapi:nic",
		},
		{
			name: "empty device",
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			resource, ok := podResourceDeviceName(tc.dev)
			if ok != tc.expectedOk {
				t.Errorf("expected ok %v but got %v", tc.expectedOk, ok)
			}
			if resource != tc.expectedResource {
				t.Errorf("expected resource name %q but got %q", tc.expectedResource, resource)
			}
		})
	}
}

// fakeIDContainer implements only the cache.Container method that
// podResourceHintDevName needs. Calling any other method panics.
type fakeIDContainer struct {
	cache.Container
	id string
}

func (f *fakeIDContainer) GetID() string { return f.id }

func TestPodResourceHintDevName(t *testing.T) {
	tcases := []struct {
		name         string
		c            cache.Container
		resourceName string
		expectedName string
	}{
		{
			name:         "container and resource",
			c:            &fakeIDContainer{id: "ctr0"},
			resourceName: "telco.com/nic",
			expectedName: "__podres_ctr0_telco.com/nic",
		},
		{
			name:         "another resource of the same container",
			c:            &fakeIDContainer{id: "ctr0"},
			resourceName: "tech.com/tpu",
			expectedName: "__podres_ctr0_tech.com/tpu",
		},
		{
			name:         "same resource of another container",
			c:            &fakeIDContainer{id: "ctr1"},
			resourceName: "telco.com/nic",
			expectedName: "__podres_ctr1_telco.com/nic",
		},
		{
			name:         "no resource: common prefix of the devices of a container",
			c:            &fakeIDContainer{id: "ctr0"},
			expectedName: "__podres_ctr0_",
		},
		{
			name:         "no container",
			resourceName: "telco.com/nic",
			expectedName: "__podres_unknown_telco.com/nic",
		},
	}
	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			name := podResourceHintDevName(tc.c, tc.resourceName)
			if name != tc.expectedName {
				t.Errorf("expected device name %q but got %q", tc.expectedName, name)
			}
			if !strings.HasPrefix(name, podResourceHintDevPrefix) {
				t.Errorf("device name %q does not start with %q", name, podResourceHintDevPrefix)
			}
			// Devices of a container must be removable by the
			// container's common prefix (see filterOutPrefixDevs).
			if prefix := podResourceHintDevName(tc.c, ""); !strings.HasPrefix(name, prefix) {
				t.Errorf("device name %q does not start with container prefix %q", name, prefix)
			}
		})
	}
}

// TestFilterOutPrefixDevs verifies that the devices of a container can
// be removed from a device list by the container's common prefix,
// leaving devices of other containers and ordinary devices intact.
func TestFilterOutPrefixDevs(t *testing.T) {
	ctr0 := &fakeIDContainer{id: "ctr0"}
	ctr1 := &fakeIDContainer{id: "ctr1"}
	devs := []string{
		podResourceHintDevName(ctr0, "telco.com/nic"),
		"/dev/nvme0n1",
		podResourceHintDevName(ctr1, "telco.com/nic"),
		podResourceHintDevName(ctr0, "tech.com/tpu"),
	}
	expectedDevs := []string{"/dev/nvme0n1", "__podres_ctr1_telco.com/nic"}
	remainingDevs := filterOutPrefixDevs(devs, podResourceHintDevName(ctr0, ""))
	if !slices.Equal(remainingDevs, expectedDevs) {
		t.Errorf("expected remaining devices %v but got %v", expectedDevs, remainingDevs)
	}
}

// TestNoDRAClaims verifies that every DRA claim method returns ErrNoDRAClaims.
func TestNoDRAClaims(t *testing.T) {
	p := &balloons{}

	if _, err := p.AllocateClaim(nil, nil); !errors.Is(err, policy.ErrNoDRAClaims) {
		t.Errorf("AllocateClaim() returned %v, expected %v", err, policy.ErrNoDRAClaims)
	}
	if err := p.ReleaseClaim("a", false); !errors.Is(err, policy.ErrNoDRAClaims) {
		t.Errorf("ReleaseClaim() returned %v, expected %v", err, policy.ErrNoDRAClaims)
	}
	if _, err := p.Claims(); !errors.Is(err, policy.ErrNoDRAClaims) {
		t.Errorf("Claims() returned %v, expected %v", err, policy.ErrNoDRAClaims)
	}
}

// TestCompositeResizeFailureChangesNothing checks that a composite balloon
// whose second component gets no CPUs leaves everything as it was: its first
// component, the free CPUs, their CPU class, and the idle CPUs which another
// balloon shares.
func TestCompositeResizeFailureChangesNothing(t *testing.T) {
	s := harness.NewScript(t, e2eishPlugin)
	s.Launch(testTopology, testBaseConfig, cpuClasses, `
config:
  balloonTypes:
  - name: filler
  - name: sharer
    shareIdleCPUsInSame: system
  - name: part
    cpuClass: fast
  - name: both
    components:
    - balloonType: part
    - balloonType: part
`)
	for _, balloonType := range []string{"both", "filler", "sharer"} {
		s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{balloonKey: balloonType}})
	}
	h := s.Harness()
	p := h.Policy.(*balloons)
	both, filler := p.balloonByContainer(h.Ctrs["pod0c0"]), p.balloonByContainer(h.Ctrs["pod1c0"])

	// The last free CPU is enough for the first component only.
	require.NoError(t, p.resizeBalloon(filler, (filler.Cpus.Size()+p.freeCpus.Size()-1)*1000))
	before := dumpState(p)
	require.Error(t, p.resizeBalloon(both, 4000))
	require.Equal(t, before, dumpState(p))
}

// TestPinningLeavesCPUSharesAlone checks that the policy leaves the CPU
// shares of a container to the kubelet, when it allocates the container and
// when it pins the container again because another one joins its balloon.
func TestPinningLeavesCPUSharesAlone(t *testing.T) {
	s := harness.NewScript(t, e2eishPlugin)
	s.Launch(testTopology, testBaseConfig, `
config:
  balloonTypes:
  - name: flex
`)
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{balloonKey: "flex"}})
	c := s.Harness().Ctrs["pod0c0"]
	cpu := c.GetPendingAdjustment().GetLinux().GetResources().GetCpu()
	require.NotEmpty(t, cpu.GetCpus(), "the policy did not pin pod0c0")
	require.Nil(t, cpu.GetShares(), "the policy set the CPU shares of pod0c0 at its creation")

	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{balloonKey: "flex"}})
	require.Len(t, s.CPUs("pod0c0"), 2, "pod1c0 did not join the balloon of pod0c0")
	cpu = c.PeekPendingUpdate().GetLinux().GetResources().GetCpu()
	require.NotEmpty(t, cpu.GetCpus(), "the policy did not pin pod0c0 again")
	require.Nil(t, cpu.GetShares(), "the policy set the CPU shares of pod0c0 when it pinned it again")
}

// TestNewBalloonTooSmallIsUndone checks that a new balloon which turns out
// too small for a container gives its CPUs back as they were: free, and
// shared as idle CPUs with the balloons which share them.
func TestNewBalloonTooSmallIsUndone(t *testing.T) {
	s := harness.NewScript(t, e2eishPlugin)
	s.Launch(testTopology, testBaseConfig, `
config:
  balloonTypes:
  - name: sharer
    shareIdleCPUsInSame: system
  - name: fixed2
    minCPUs: 2
    maxCPUs: 2
`)
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{balloonKey: "sharer"}})
	before := s.CPUs("pod0c0")
	require.Greater(t, len(before), 1, "pod0c0 does not share idle CPUs")

	// A new fixed2 balloon takes 2 CPUs before it turns out too small.
	s.CreateGuaranteed(harness.PodSpec{CPU: "3", Annotations: map[string]string{balloonKey: "fixed2"}})
	require.NotContains(t, s.Harness().Running(), "pod1c0", "pod1c0 got CPUs although it does not fit")
	require.Equal(t, before, s.CPUs("pod0c0"), "the failed allocation changed the shared idle CPUs")

	// The CPUs are free: a balloon of all the free CPUs takes them.
	s.CreateGuaranteed(harness.PodSpec{CPU: "14", Annotations: map[string]string{balloonKey: "sharer"}})
	require.Len(t, s.CPUs("pod2c0"), 15)
}

// TestNewCompositeBalloonFailureIsUndone checks that a new composite balloon
// which cannot get its CPUs leaves everything as it was: the free CPUs,
// their CPU class, and the idle CPUs which another balloon shares.
func TestNewCompositeBalloonFailureIsUndone(t *testing.T) {
	for _, tc := range []struct {
		name, balloonType string
		freeCpus          int
	}{
		// Both components need 2 CPUs when they are created.
		{"no CPUs to create the last component", "two", 3},
		// Every component needs 2 CPUs when the balloon gets its MinCpus.
		{"no CPUs to resize the last component", "three", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := harness.NewScript(t, e2eishPlugin)
			s.Launch(testTopology, testBaseConfig, cpuClasses, `
config:
  balloonTypes:
  - name: filler
  - name: sharer
    shareIdleCPUsInSame: system
  - name: part
    cpuClass: fast
  - name: part2
    minCPUs: 2
    cpuClass: fast
  - name: two
    components:
    - balloonType: part2
    - balloonType: part2
  - name: three
    minCPUs: 4
    components:
    - balloonType: part
    - balloonType: part
    - balloonType: part
`)
			for _, balloonType := range []string{tc.balloonType, "filler", "sharer"} {
				s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: map[string]string{balloonKey: balloonType}})
			}
			h := s.Harness()
			p := h.Policy.(*balloons)
			c, filler := h.Ctrs["pod0c0"], p.balloonByContainer(h.Ctrs["pod1c0"])

			// The policy tries to create the balloon again when
			// there are too few free CPUs for it.
			require.NoError(t, p.ReleaseResources(c))
			require.NoError(t, p.resizeBalloon(filler, (filler.Cpus.Size()+p.freeCpus.Size()-tc.freeCpus)*1000))
			before := dumpState(p)
			err := p.AllocateResources(c)
			require.Error(t, err)
			require.Equal(t, before, dumpState(p))
		})
	}
}
