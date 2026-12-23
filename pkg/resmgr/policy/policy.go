// Copyright 2019 Intel Corporation. All Rights Reserved.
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

package policy

import (
	"bytes"
	"fmt"
	"sort"
	"sync"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	specs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/prometheus/client_golang/prometheus"

	logger "github.com/containers/nri-plugins/pkg/log"
	system "github.com/containers/nri-plugins/pkg/sysfs"
	// nrt "github.com/k8stopologyawareschedwg/noderesourcetopology-api/pkg/apis/topology/v1alpha1"
)

// Domain represents a hardware resource domain that can be policied by a backend.
type Domain string

const (
	// DomainCPU is the CPU resource domain.
	DomainCPU Domain = "CPU"
	// DomainMemory is the memory resource domain.
	DomainMemory Domain = "Memory"
	// DomainHugePage is the hugepages resource domain.
	DomainHugePage Domain = "HugePages"
	// DomainCache is the CPU cache resource domain.
	DomainCache Domain = "Cache"
	// DomainMemoryBW is the memory resource bandwidth.
	DomainMemoryBW Domain = "MBW"
)

// Constraint describes constraint of one hardware domain
type Constraint any

// ConstraintSet describes, per hardware domain, the resources available for a policy.
type ConstraintSet map[Domain]Constraint

// Options describes policy options
type Options struct {
	// Owner is the resource manager running the policy.
	Owner Owner
}

// Owner is what a policy can ask of the resource manager running it.
type Owner interface {
	// The resource manager holds the lock while the policy handles NRI
	// requests other than Synchronize, DRA claims and reconfiguration.
	// A policy takes it itself only for work it starts on its own, like
	// a timer firing.
	sync.Locker
	// UpdateContainers pushes the pending container changes to the runtime.
	// It must be called without the lock held.
	UpdateContainers() error
	// DRAEnabled tells whether DRA is enabled. Without it the devices a
	// policy publishes go nowhere.
	DRAEnabled() bool
	// PublishDRADevices publishes the given DRA devices, replacing the ones
	// published before. A policy calls it whenever its devices change. The
	// devices are copied, so the policy is free to change them afterwards.
	PublishDRADevices([]resourceapi.Device) error
	// DRAListAttributesSupported tells whether DRA devices may have
	// attributes with a list of values. The API server rejects them without
	// the DRAListTypeAttributes feature gate.
	DRAListAttributesSupported() bool
}

// BackendOptions describes the options for a policy backend instance
type BackendOptions struct {
	// System provides system/HW/topology information
	System system.System
	// System state/cache
	Cache cache.Cache
	// Owner is the resource manager running the policy.
	Owner Owner
	// Config is the policy-specific configuration.
	Config any
}

// CreateFn is the type for functions used to create a policy instance.
type CreateFn func(*BackendOptions) Backend

const (
	// ExportedResources is the basename of the file container resources are exported to.
	ExportedResources = "resources.sh"
	// ExportSharedCPUs is the shell variable used to export shared container CPUs.
	ExportSharedCPUs = "SHARED_CPUS"
	// ExportIsolatedCPUs is the shell variable used to export isolated container CPUs.
	ExportIsolatedCPUs = "ISOLATED_CPUS"
	// ExportExclusiveCPUs is the shell variable used to export exclusive container CPUs.
	ExportExclusiveCPUs = "EXCLUSIVE_CPUS"
	// ExportClaimedCPUs is the shell variable used to export the CPUs of the DRA
	// claims of a container.
	ExportClaimedCPUs = "CLAIMED_CPUS"
	// ExportClaimedMems is the shell variable for the memory nodes of the DRA
	// claims a container holds.
	ExportClaimedMems = "CLAIMED_MEMS"
)

// Backend is the policy (decision making logic) interface exposed by implementations.
//
// A backends operates in a set of policy domains. Currently each policy domain
// corresponds to some particular hardware resource (CPU, memory, cache, etc).
type Backend interface {
	// Name gets the well-known name of this policy.
	Name() string
	// Description gives a verbose description about the policy implementation.
	Description() string
	// Setup initializes the policy backend with the given options.
	Setup(*BackendOptions) error
	// Reconfigure the policy backend.
	Reconfigure(any) error
	// Start up and sycnhronizes the policy, using the given cache and resource constraints.
	Start() error
	// Sync synchronizes the policy, allocating/releasing the given containers.
	Sync([]cache.Container, []cache.Container) error
	// AllocateResources allocates resources to/for a container.
	AllocateResources(cache.Container) error
	// ReleaseResources release resources of a container.
	ReleaseResources(cache.Container) error
	// UpdateResources updates resource allocations of a container. The container
	// has the new CPU and memory values of the kubelet already, except for the
	// cpuset. A policy that wants other values must set them, even if it has set
	// them before.
	UpdateResources(cache.Container) error
	// ContainerStarted tells the policy that a container has started.
	ContainerStarted(cache.Container) error
	// ExportResourceData provides resource data to export for the container.
	// It stays up to date, unlike the edits of AllocateClaim, which are fixed
	// when the container starts. A policy tells a container what its DRA
	// claims gave it here. dra.ContainerClaims finds those claims.
	ExportResourceData(cache.Container) map[string]string
	// GetTopologyZones returns the policy/pool data for 'topology zone' CRDs.
	GetTopologyZones() []*TopologyZone
	// GetExtendedResources returns the node-level extended
	// resources this policy manages on the local Node. The map
	// communicates both what to publish and what the policy owns,
	// so that the agent can reconcile node state without any
	// policy-specific knowledge:
	//   - A non-nil value publishes (or replaces) the named
	//     resource with the given capacity.
	//   - A nil value marks the key as "owned but not published":
	//     if the key is a plain resource name it is removed when
	//     present; if the key contains '*' it is an ownership
	//     pattern and every matching resource currently on the
	//     Node that the policy is not publishing is removed.
	// Returning nil or an empty map means the policy owns and
	// publishes nothing.
	GetExtendedResources() map[string]*resource.Quantity
	// AllocateClaim allocates resources for a claim being prepared. results
	// are the claim's allocation results, already filtered to the devices of
	// our own driver. The returned container edits correspond to results one
	// by one, so that edits[i] belongs to results[i]. A policy with nothing to
	// add for the containers returns no edits at all.
	//
	// A policy which takes no claim configs refuses a claim that has some. A
	// policy gets the configs of a claim with dra.ClaimConfigs.
	//
	// The policy records whatever it needs to release the claim again later,
	// keyed by the claim UID, saves those records and reads them back on
	// startup. Unlike container allocations they cannot be rebuilt from the
	// running containers: a claim may have no container yet.
	//
	// Preparing a claim is not a one-off event: kubelet asks again for a
	// second pod using the claim, and again after a restart. A claim the
	// policy has already allocated must therefore allocate nothing further
	// and return the same edits as the first time.
	//
	// The policy is also the last line of defense against handing the same
	// resources to two different claims, which it can be because it alone
	// knows what it has already given out. Kubernetes tries hard to prevent
	// this, but a force-deleted pod can have its replacement's claim prepared
	// before its own containers are gone.
	AllocateClaim(
		claim *resourceapi.ResourceClaim,
		results []resourceapi.DeviceRequestAllocationResult,
	) ([]specs.ContainerEdits, error)
	// ReleaseClaim releases the resources the policy allocated for the claim
	// with the given UID. Releasing a claim the policy has no record of is
	// not an error. If undo is true, the claim failed to be prepared before
	// the containers got the updates allocating it made, and the policy also
	// undoes what allocating it changed for other claims and containers.
	ReleaseClaim(uid types.UID, undo bool) error
	// Claims returns the UIDs of the policy claims. A policy without DRA
	// support returns ErrNoDRAClaims.
	Claims() ([]types.UID, error)
}

// Policy is the exposed interface for container resource allocations decision making.
type Policy interface {
	// ActivePolicy returns the name of the policy backend in use.
	ActivePolicy() string
	// Start starts up policy, prepare for serving resource management requests.
	Start(any) error
	// Reconfigure the policy.
	Reconfigure(any) error
	// Sync synchronizes the state of the active policy.
	Sync([]cache.Container, []cache.Container) error
	// AllocateResources allocates resources to a container.
	AllocateResources(cache.Container) error
	// ReleaseResources releases resources of a container.
	ReleaseResources(cache.Container) error
	// UpdateResources updates resource allocations of a container.
	UpdateResources(cache.Container) error
	// ForgetRefusedUpdates makes UpdateResources ask the policy again about
	// the updates that it refused. The caller calls it when the policy
	// changed its allocations on its own.
	ForgetRefusedUpdates()
	// ContainerStarted tells the active policy that a container has started.
	ContainerStarted(cache.Container) error
	// ExportResourceData exports/updates resource data for the container.
	ExportResourceData(cache.Container)
	// GetTopologyZones returns the policy/pool data for 'topology zone' CRDs.
	GetTopologyZones() []*TopologyZone
	// GetExtendedResources returns the node-level extended
	// resources the active policy manages on the local Node.
	GetExtendedResources() map[string]*resource.Quantity
	// AllocateClaim allocates resources for a claim being prepared.
	AllocateClaim(
		claim *resourceapi.ResourceClaim,
		results []resourceapi.DeviceRequestAllocationResult,
	) ([]specs.ContainerEdits, error)
	// ReleaseClaim releases the resources allocated for the given claim, and
	// undoes what allocating it changed if undo is true.
	ReleaseClaim(uid types.UID, undo bool) error
	// Claims returns the UIDs of the active policy claims. It returns
	// ErrNoDRAClaims if the active policy does not support DRA.
	Claims() ([]types.UID, error)
}

// Metrics is the interface we expect policy-specific metrics to implement.
type Metrics interface {
	Describe(chan<- *prometheus.Desc)
	Collect(chan<- prometheus.Metric)
}

// Node resource topology resource and attribute names.
// XXX TODO(klihub): We'll probably need to add similar unified consts
//
//	for resource types (socket, die, NUMA node, etc.) and use them
//	in policies (for instance for TA pool 'kind's)
const (
	// MemoryResource is the resource name for memory
	MemoryResource = "memory"
	// CPUResource is the resource name for CPU
	CPUResource = "cpu"
	// MemsetAttribute is the attribute name for assignable memory set
	MemsetAttribute = "memory set"
	// CPUsAttribute is the attribute name for the assignable CPU set
	CPUsAttribute = "cpuset"
	// SharedCPUsAttribute is the attribute name for the assignable shared CPU set
	SharedCPUsAttribute = "shared cpuset"
	// ReservedCPUsAttribute is the attribute name for assignable the reserved CPU set
	ReservedCPUsAttribute = "reserved cpuset"
	// IsolatedCPUsAttribute is the attribute name for the assignable isolated CPU set
	IsolatedCPUsAttribute = "isolated cpuset"
	// ExcessCPUsAttribute is the attribute name for CPUs that
	// have been allocated yet not requested. For instance,
	// containers in a balloon request 1300 mCPU in total, so at
	// least 2 CPUs must be allocated to the balloon. This results
	// in excess 700 mCPUs available for bursting, for instance.
	ExcessCPUsAttribute = "excess cpus"
	// ComponentCPUsAttribute lists CPUs of components of a composite balloon
	ComponentCPUsAttribute = "component cpusets"
	// Exporting containers as topology subzones
	ContainerAllocationZoneType = "allocation for container"
)

// TopologyZone provides policy-/pool-specific data for 'node resource topology' CRs.
type TopologyZone struct {
	Name       string
	Parent     string
	Type       string
	Resources  []*ZoneResource
	Attributes []*ZoneAttribute
}

// ZoneResource is a resource available in some TopologyZone.
type ZoneResource struct {
	Name        string
	Capacity    resource.Quantity
	Allocatable resource.Quantity
	Available   resource.Quantity
}

// ZoneAttribute represents additional, policy-specific information about a zone.
type ZoneAttribute struct {
	Name  string
	Value string
}

// Policy instance/state.
type policy struct {
	options  Options                  // policy options
	cache    cache.Cache              // system state cache
	active   Backend                  // our active backend
	system   system.System            // system/HW/topology info
	scollect *SystemCollector         // system metrics collector
	refused  map[string]refusedUpdate // the updates the backend refused, by container ID
}

// refusedUpdate is a resource update that the backend refused. The policy
// answers a repeated update with the same error until something that can
// change the answer happens.
type refusedUpdate struct {
	requirements v1.ResourceRequirements
	err          error
}

// Out logger instance.
var log logger.Logger = logger.NewLogger("policy")

// NewPolicy creates a policy instance using the given backend.
func NewPolicy(backend Backend, cache cache.Cache, o *Options) (Policy, error) {
	log.Infof("creating '%s' policy...", backend.Name())

	p := &policy{
		cache:   cache,
		options: *o,
		active:  backend,
		refused: map[string]refusedUpdate{},
	}

	sys, err := system.DiscoverSystem()
	if err != nil {
		return nil, policyError("failed to discover system topology: %v", err)
	}
	p.system = sys

	return p, nil
}

func (p *policy) ActivePolicy() string {
	if p.active != nil {
		return p.active.Name()
	}
	return ""
}

// Start starts up policy, preparing it for serving requests.
func (p *policy) Start(cfg any) error {
	log.Infof("activating '%s' policy...", p.active.Name())

	if err := p.active.Setup(&BackendOptions{
		Cache:  p.cache,
		System: p.system,
		Owner:  p.options.Owner,
		Config: cfg,
	}); err != nil {
		return err
	}

	scollect, err := p.newSystemCollector()
	if err != nil {
		return err
	}
	p.scollect = scollect

	return p.active.Start()
}

// Reconfigure the policy.
func (p *policy) Reconfigure(cfg any) error {
	p.ForgetRefusedUpdates()
	scollect, err := p.newSystemCollector()
	if err != nil {
		return err
	}
	p.scollect = scollect
	return p.active.Reconfigure(cfg)
}

// Sync synchronizes the active policy state.
func (p *policy) Sync(add []cache.Container, del []cache.Container) error {
	p.ForgetRefusedUpdates()
	defer p.scollect.Update()
	return p.active.Sync(add, del)
}

// AllocateResources allocates resources for a container.
func (p *policy) AllocateResources(c cache.Container) error {
	p.ForgetRefusedUpdates()
	defer p.scollect.Update()
	return p.active.AllocateResources(c)
}

// ReleaseResources release resources of a container.
func (p *policy) ReleaseResources(c cache.Container) error {
	p.ForgetRefusedUpdates()
	defer p.scollect.Update()
	return p.active.ReleaseResources(c)
}

// UpdateResources updates resource allocations of a container. It answers
// an update that the backend refused with the same error without asking the
// backend again.
func (p *policy) UpdateResources(c cache.Container) error {
	requirements, _ := c.GetResourceUpdates()
	if r, ok := p.refused[c.GetID()]; ok && equality.Semantic.DeepEqual(r.requirements, requirements) {
		return r.err
	}

	defer p.scollect.Update()
	err := p.active.UpdateResources(c)
	if err != nil {
		p.refused[c.GetID()] = refusedUpdate{requirements, err}
	} else {
		p.ForgetRefusedUpdates()
	}
	return err
}

// ForgetRefusedUpdates forgets the refused updates.
func (p *policy) ForgetRefusedUpdates() {
	clear(p.refused)
}

// AllocateClaim allocates resources for a claim being prepared.
func (p *policy) AllocateClaim(
	claim *resourceapi.ResourceClaim,
	results []resourceapi.DeviceRequestAllocationResult,
) ([]specs.ContainerEdits, error) {
	p.ForgetRefusedUpdates()
	defer p.scollect.Update()
	return p.active.AllocateClaim(claim, results)
}

// ReleaseClaim releases the resources allocated for the given claim.
func (p *policy) ReleaseClaim(uid types.UID, undo bool) error {
	p.ForgetRefusedUpdates()
	defer p.scollect.Update()
	return p.active.ReleaseClaim(uid, undo)
}

// Claims returns the UIDs of the active policy claims. It returns
// ErrNoDRAClaims if the active policy does not support DRA.
func (p *policy) Claims() ([]types.UID, error) {
	return p.active.Claims()
}

// ContainerStarted tells the active policy that a container has started.
func (p *policy) ContainerStarted(c cache.Container) error {
	return p.active.ContainerStarted(c)
}

// ExportResourceData exports/updates resource data for the container.
func (p *policy) ExportResourceData(c cache.Container) {
	buf := &bytes.Buffer{}

	data := p.active.ExportResourceData(c)
	keys := []string{}
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		value := data[key]
		if _, err := fmt.Fprintf(buf, "%s=%q\n", key, value); err != nil {
			log.Errorf("container %s: failed to export resource data (%s=%q)",
				c.PrettyName(), key, value)
			buf.Reset()
			break
		}
	}

	err := p.cache.WriteFile(c.GetID(), ExportedResources, 0644, buf.Bytes())
	if err != nil {
		log.Warnf("container %s: failed to export resource data: %v", c.PrettyName(), err)
	}
}

// GetTopologyZones returns the policy/pool data for 'topology zone' CRDs.
func (p *policy) GetTopologyZones() []*TopologyZone {
	return p.active.GetTopologyZones()
}

// GetExtendedResources returns the node-level extended resources
// the active policy manages on the local Node.
func (p *policy) GetExtendedResources() map[string]*resource.Quantity {
	return p.active.GetExtendedResources()
}
