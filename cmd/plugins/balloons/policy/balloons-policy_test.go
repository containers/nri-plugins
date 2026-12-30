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
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/balloons"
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

// launchOn16Cpus launches the policy on a machine of 4 NUMA nodes with 4 CPUs
// each, of which the reserved balloon has one. The configurations are merged in
// order.
func launchOn16Cpus(t *testing.T, configs ...string) (*harness.Script, *balloons) {
	s := harness.NewScript(t, e2eishPlugin)
	base := `
config:
  pinCPU: true
  pinMemory: true
  reservedResources:
    cpu: "1"
`
	s.Launch(harness.Topology{{Mem: "2G", Cores: 2, Nodes: 2, Packages: 2}}, append([]string{base}, configs...)...)
	return s, s.Harness().Policy.(*balloons)
}

// TestCompositeBalloonFitsRequests verifies that a composite balloon has
// enough CPUs for its containers when their CPU requests do not divide evenly
// between the components.
func TestCompositeBalloonFitsRequests(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
config:
  balloonTypes:
  - name: part
  - name: pair
    preferNewBalloons: true
    components:
    - balloonType: part
    - balloonType: part
`)
	inPair := map[string]string{balloonKey: "pair"}
	s.CreateBurstable(harness.PodSpec{CPUReq: "2001m", CPULim: "0", Annotations: inPair})
	require.Len(t, s.CPUs("pod0c0"), 4)
	s.CreateBestEffort(harness.PodSpec{Annotations: inPair})
	require.Len(t, s.CPUs("pod1c0"), 2)
}

// sizeTestTypes are the balloon types of the tests of balloon sizes.
const sizeTestTypes = `
config:
  balloonTypes:
  - name: filler
  - name: any
  - name: max1
    maxCPUs: 1
  - name: max2
    maxCPUs: 2
  - name: max4
    maxCPUs: 4
  - name: min1
    minCPUs: 1
  - name: min3
    minCPUs: 3
  - name: min1max2
    minCPUs: 1
    maxCPUs: 2
  - name: fixed3
    minCPUs: 3
    maxCPUs: 3
  - name: fixed5
    minCPUs: 5
    maxCPUs: 5
  - name: never
    minCPUs: -1
    maxCPUs: -1
  - name: pair
    components: [{balloonType: any}, {balloonType: any}]
  - name: pair-max4
    maxCPUs: 4
    components: [{balloonType: any}, {balloonType: any}]
  - name: pair-max5
    maxCPUs: 5
    components: [{balloonType: any}, {balloonType: any}]
  - name: pair-one-min3
    components: [{balloonType: any}, {balloonType: min3}]
  - name: triple-one-max1
    components: [{balloonType: any}, {balloonType: any}, {balloonType: max1}]
`

// newSizeTestBalloon creates a balloon with the components, or a balloon of
// the only type in the list. It resizes the balloon to cpus and leaves free
// CPUs outside of all balloons. It returns nil if there are not enough CPUs.
func newSizeTestBalloon(t *testing.T, p *balloons, types []string, cpus, free int) *Balloon {
	def := p.balloonDefByName(types[0])
	if len(types) > 1 {
		def = &BalloonDef{Name: strings.Join(types, "+")}
		for _, name := range types {
			def.Components = append(def.Components, cfgapi.BalloonDefComponent{DefName: name})
		}
	}
	p.balloons = slices.DeleteFunc(p.balloons, func(bln *Balloon) bool {
		return bln.Def.Name != reservedBalloonDefName && bln.Def.Name != defaultBalloonDefName
	})
	p.freeCpus = p.allowed
	for _, bln := range p.balloons {
		p.freeCpus = p.freeCpus.Difference(bln.Cpus)
	}
	bln, err := p.newBalloon(def, false, nil)
	require.NoError(t, err)
	p.balloons = append(p.balloons, bln)
	require.NoError(t, p.resizeBalloon(bln, 1000*cpus))
	if p.freeCpus.Size() < free {
		return nil
	}
	filler, err := p.newBalloon(p.balloonDefByName("filler"), false, nil)
	require.NoError(t, err)
	p.balloons = append(p.balloons, filler)
	require.NoError(t, p.resizeBalloon(filler, 1000*(p.freeCpus.Size()-free)))
	return bln
}

// exceedsMaxCpus returns true if the balloon or any of its components has
// more CPUs than its MaxCpus.
func exceedsMaxCpus(bln *Balloon) bool {
	return bln.Def.MaxCpus != NoLimit && bln.Cpus.Size() > bln.Def.MaxCpus ||
		slices.ContainsFunc(bln.components, exceedsMaxCpus)
}

// hasEqualComponents returns true if all components of the balloon are of the
// same type. This includes components of components.
func hasEqualComponents(bln *Balloon) bool {
	return !slices.ContainsFunc(bln.components, func(comp *Balloon) bool {
		return comp.Def != bln.components[0].Def || !hasEqualComponents(comp)
	})
}

// requireMaxAvail resizes the balloon to verify that it can have every size up
// to MaxAvailMilliCpus. If all of its components are of the same type, it also
// verifies that the balloon cannot have the next size.
func requireMaxAvail(t *testing.T, p *balloons, bln *Balloon, msg string) {
	maxAvail := bln.MaxAvailMilliCpus(p.freeCpus)
	require.GreaterOrEqual(t, maxAvail, bln.AvailMilliCpus(), msg)
	for mcpus := bln.AvailMilliCpus() + 1000; mcpus <= maxAvail; mcpus += 1000 {
		// The first and the last mCPU of every CPU.
		for _, want := range []int{mcpus - 999, mcpus} {
			require.NoError(t, p.resizeBalloon(bln, want), "%s: resize to %d mCPU", msg, want)
			require.GreaterOrEqual(t, bln.AvailMilliCpus(), want, "%s: resize to %d mCPU", msg, want)
			require.False(t, exceedsMaxCpus(bln), "%s: resize to %d mCPU exceeds maxCPUs", msg, want)
		}
	}
	if !hasEqualComponents(bln) {
		return
	}
	err := p.resizeBalloon(bln, maxAvail+1)
	require.True(t, err != nil || bln.AvailMilliCpus() <= maxAvail || exceedsMaxCpus(bln),
		"%s: max avail is %d mCPU, but the balloon can have %d mCPU", msg, maxAvail, bln.AvailMilliCpus())
}

// TestMaxAvailMilliCpus verifies the largest sizes of balloons.
func TestMaxAvailMilliCpus(t *testing.T) {
	_, p := launchOn16Cpus(t, sizeTestTypes)
	for _, tc := range []struct {
		name  string
		types []string // the balloon type, or the types of the components
		cpus  int
		free  int
		want  int // CPUs
	}{
		{"no limit", []string{"any"}, 1, 5, 6},
		{"no free CPUs", []string{"any"}, 3, 0, 3},
		{"fewer free CPUs than maxCPUs allows", []string{"max4"}, 1, 2, 3},
		{"more free CPUs than maxCPUs allows", []string{"max4"}, 3, 2, 4},
		{"at maxCPUs", []string{"max4"}, 4, 8, 4},
		{"negative maxCPUs", []string{"never"}, 0, 8, 0},

		{"components without limits", []string{"any", "any"}, 2, 4, 6},
		{"no free CPU for one of two components", []string{"any", "any"}, 2, 1, 2},
		{"no free CPU for one of two components of an empty balloon", []string{"any", "any"}, 0, 1, 0},
		{"four components, one of them with a CPU", []string{"min1", "any", "any", "any"}, 0, 11, 12},
		{"components below maxCPUs", []string{"max2", "max2"}, 2, 8, 4},
		{"components at maxCPUs", []string{"max2", "max2"}, 4, 8, 4},
		{"one component with maxCPUs", []string{"max1", "any"}, 0, 8, 2},
		{"minCPUs of a component above maxCPUs of another", []string{"max1", "min3"}, 0, 8, 3},
		{"minCPUs of a component same as the equal share", []string{"min3", "any"}, 0, 3, 6},
		{"minCPUs of a component above the equal share", []string{"min3", "any", "any"}, 0, 3, 3},
		{"components of different fixed sizes", []string{"fixed5", "fixed3"}, 0, 7, 8},
		{"negative maxCPUs of a component", []string{"any", "never"}, 0, 8, 0},
		{"maxCPUs of a composite balloon", []string{"pair-max4"}, 0, 8, 4},
		{"maxCPUs which does not divide between components", []string{"pair-max5"}, 0, 8, 4},

		{"composite components", []string{"pair", "pair"}, 0, 7, 4},
		{"composite components with maxCPUs", []string{"pair-max4", "pair-max4"}, 0, 12, 8},
		{"one composite component with maxCPUs", []string{"pair-max4", "any"}, 0, 12, 8},
		{"composite component with a limited component", []string{"triple-one-max1", "any"}, 0, 14, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bln := newSizeTestBalloon(t, p, tc.types, tc.cpus, tc.free)
			require.NotNil(t, bln)
			require.Equal(t, 1000*tc.want, bln.MaxAvailMilliCpus(p.freeCpus))
			requireMaxAvail(t, p, bln, tc.name)
		})
	}
}

// TestResizeToMaxAvailMilliCpus verifies that balloons can have every size up
// to MaxAvailMilliCpus. It resizes all balloons with up to two components, and
// some with three, for several sizes and numbers of free CPUs.
func TestResizeToMaxAvailMilliCpus(t *testing.T) {
	_, p := launchOn16Cpus(t, sizeTestTypes)
	types := []string{"any", "max1", "max2", "min3", "min1max2", "pair", "pair-max4", "pair-one-min3", "triple-one-max1"}
	balloonTypes := [][]string{}
	for _, a := range types {
		balloonTypes = append(balloonTypes, []string{a})
		for _, b := range types {
			balloonTypes = append(balloonTypes, []string{a, b})
		}
		balloonTypes = append(balloonTypes, []string{a, "any", "max1"}, []string{"min3", a, a})
	}
	for _, names := range balloonTypes {
		for _, cpus := range []int{0, 3} {
			for free := range 6 {
				bln := newSizeTestBalloon(t, p, names, cpus, free)
				if bln == nil || exceedsMaxCpus(bln) {
					continue
				}
				requireMaxAvail(t, p, bln, fmt.Sprintf("%v with %d CPUs, %d free", names, bln.Cpus.Size(), free))
			}
		}
	}
}

// TestNoOversubscribedBalloon verifies that a container goes to a new balloon
// if it needs more CPUs than maxCPUs leaves for it in an existing one.
func TestNoOversubscribedBalloon(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
config:
  balloonTypes:
  - name: upto10
    maxCPUs: 10
  - name: other
`)
	s.CreateGuaranteed(harness.PodSpec{CPU: "9", Annotations: map[string]string{balloonKey: "upto10"}})
	s.CreateGuaranteed(harness.PodSpec{CPU: "4", Annotations: map[string]string{balloonKey: "other"}})
	// Two CPUs are free, but the first balloon can have only one of them.
	s.CreateGuaranteed(harness.PodSpec{CPU: "2", Annotations: map[string]string{balloonKey: "upto10"}})
	require.Len(t, s.CPUs("pod0c0"), 9)
	require.Len(t, s.CPUs("pod2c0"), 2)
	harness.RequireDisjoint(t, s.CPUs("pod0c0"), s.CPUs("pod2c0"))
}

// TestBestEffortNeedsCPU verifies that a best-effort container goes to an
// existing composite balloon if there is no free CPU for every component of
// a new one.
func TestBestEffortNeedsCPU(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
config:
  balloonTypes:
  - name: part
  - name: pair
    preferNewBalloons: true
    components:
    - balloonType: part
    - balloonType: part
  - name: other
`)
	inPair := map[string]string{balloonKey: "pair"}
	s.CreateBestEffort(harness.PodSpec{Annotations: inPair})
	s.CreateGuaranteed(harness.PodSpec{CPU: "12", Annotations: map[string]string{balloonKey: "other"}})
	// Only one CPU is free.
	s.CreateBestEffort(harness.PodSpec{Annotations: inPair})
	require.Len(t, s.CPUs("pod0c0"), 2)
	require.Equal(t, s.CPUs("pod0c0"), s.CPUs("pod2c0"))
}

// TestNoOversubscribedEmptyBalloon verifies that a container does not go to an
// empty balloon if it needs more CPUs than maxCPUs allows.
func TestNoOversubscribedEmptyBalloon(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
config:
  balloonTypes:
  - name: upto2
    minBalloons: 1
    maxCPUs: 2
`)
	inUpto2 := map[string]string{balloonKey: "upto2"}
	s.CreateGuaranteed(harness.PodSpec{CPU: "3", Annotations: inUpto2})
	require.NotContains(t, s.Harness().Running(), "pod0c0")
	s.CreateGuaranteed(harness.PodSpec{CPU: "2", Annotations: inUpto2})
	require.Len(t, s.CPUs("pod1c0"), 2)
}

// TestNoCPUForEmptyBalloon verifies that a container goes to a balloon with
// other containers if no CPU is free for an empty balloon.
func TestNoCPUForEmptyBalloon(t *testing.T) {
	for _, preferNewBalloons := range []bool{false, true} {
		t.Run(fmt.Sprintf("preferNewBalloons=%v", preferNewBalloons), func(t *testing.T) {
			s, p := launchOn16Cpus(t, fmt.Sprintf(`
config:
  balloonTypes:
  - name: two
    minBalloons: 2
    preferNewBalloons: %v
  - name: other
`, preferNewBalloons))
			inTwo := map[string]string{balloonKey: "two"}
			s.CreateGuaranteed(harness.PodSpec{CPU: "3500m", Annotations: inTwo})
			s.CreateGuaranteed(harness.PodSpec{CPU: "11", Annotations: map[string]string{balloonKey: "other"}})
			require.Zero(t, p.freeCpus.Size())
			s.CreateGuaranteed(harness.PodSpec{CPU: "500m", Annotations: inTwo})
			s.CreateBestEffort(harness.PodSpec{Annotations: inTwo})
			require.Len(t, s.CPUs("pod0c0"), 4)
			require.Equal(t, s.CPUs("pod0c0"), s.CPUs("pod2c0"))
			require.Equal(t, s.CPUs("pod0c0"), s.CPUs("pod3c0"))
		})
	}
}

// TestDeflateNeverInflates verifies that a balloon which needs fewer CPUs than
// it has never grows, and that it keeps enough CPUs.
func TestDeflateNeverInflates(t *testing.T) {
	_, p := launchOn16Cpus(t, sizeTestTypes)
	types := []string{"any", "max2", "min1", "min3", "pair", "pair-max4", "pair-one-min3", "triple-one-max1"}
	for _, a := range types {
		for _, b := range types {
			for free := range 9 {
				bln := newSizeTestBalloon(t, p, []string{a, b}, 0, free)
				if maxAvail := bln.MaxAvailMilliCpus(p.freeCpus); maxAvail > bln.AvailMilliCpus() {
					require.NoError(t, p.resizeBalloon(bln, maxAvail))
				}
				for want := bln.AvailMilliCpus(); want >= 0; want -= 500 {
					before := bln.AvailMilliCpus()
					msg := fmt.Sprintf("%s+%s from %d to %d mCPU", a, b, before, want)
					require.NoError(t, p.deflateBalloon(bln, want), msg)
					require.GreaterOrEqual(t, bln.AvailMilliCpus(), want, msg)
					require.LessOrEqual(t, bln.AvailMilliCpus(), before, msg)
				}
			}
		}
	}
}

// TestNoInflateWhenContainerLeaves verifies that a composite balloon does not
// grow when one of its containers is deleted, although one component has no
// CPUs.
func TestNoInflateWhenContainerLeaves(t *testing.T) {
	s, _ := launchOn16Cpus(t, `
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
`)
	inUneven := map[string]string{balloonKey: "uneven"}
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: inUneven})
	s.CreateGuaranteed(harness.PodSpec{CPU: "1", Annotations: inUneven})
	before := s.CPUs("pod1c0")
	require.Len(t, before, 3)
	s.DeletePods("default", "pod0")
	require.Equal(t, before, s.CPUs("pod1c0"))
}

// TestCompositeResizeFailureChangesNothing checks that a composite balloon
// whose second component gets no CPUs leaves everything as it was: its first
// component, the free CPUs, their CPU class, and the idle CPUs which another
// balloon shares.
func TestCompositeResizeFailureChangesNothing(t *testing.T) {
	s, p := launchOn16Cpus(t, cpuClasses, `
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
	s, _ := launchOn16Cpus(t, `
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
	s, _ := launchOn16Cpus(t, `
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
			s, p := launchOn16Cpus(t, cpuClasses, `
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
