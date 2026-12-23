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

package topologyaware

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/containers/nri-plugins/pkg/irq"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
	"k8s.io/apimachinery/pkg/api/resource"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/cpuallocator"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/cpuclass"
	libmem "github.com/containers/nri-plugins/pkg/resmgr/lib/memory"

	policyapi "github.com/containers/nri-plugins/pkg/resmgr/policy"
	system "github.com/containers/nri-plugins/pkg/sysfs"
)

const (
	// PolicyName is the name of this policy.
	PolicyName = "topology-aware"
	// PolicyDescription is a short description of this policy.
	PolicyDescription = "A policy for prototyping memory tiering."

	// CPU class extended resource domain.
	CpuClassResourceDomain = "cpuclass.resource-policy.nri.io"
)

// allocations is our cache.Cachable for saving resource allocations in the cache.
type allocations struct {
	policy *policy           // policy back pointer
	grants map[string]Grant  // container grants by container ID
	claims map[string]*claim // DRA claims by claim UID
	irqCnt int               // number of grant and claim additions/deletions with IRQ affinity
	lost   map[string]error  // DRA claims whose pool is gone, by claim UID
}

// policy is our runtime state for this policy.
type policy struct {
	options      *policyapi.BackendOptions // options we were created or reconfigured with
	cfg          *cfgapi.Config
	cache        cache.Cache               // pod/container cache
	sys          system.System             // system/HW topology info
	cpuGroups    []draCPUGroup             // groups of CPUs we publish as DRA devices
	memGroups    []draMemGroup             // groups of memory we publish as DRA devices
	allowed      cpuset.CPUSet             // bounding set of CPUs we're allowed to use
	reserved     cpuset.CPUSet             // system-/kube-reserved CPUs
	reserveCnt   int                       // number of CPUs to reserve if given as resource.Quantity
	isolated     cpuset.CPUSet             // (our allowed set of) isolated CPUs
	nodes        map[string]Node           // pool nodes by name
	pools        []Node                    // pre-populated node slice for scoring, etc...
	root         Node                      // root of our pool/partition tree
	nodeCnt      int                       // number of pools
	depth        int                       // tree depth
	allocations  allocations               // container pool assignments
	cpuAllocator cpuallocator.CPUAllocator // CPU allocator used by the policy
	memAllocator *libmem.Allocator         // memory allocator user by the policy
	cpuClasses   *cpuclass.Handler         // CPU class handler (cpufreq, SST/PCT, etc.)
	hpClass      string                    // CPU class of the HP DRA devices, or "" for none
	metrics      *TopologyAwareMetrics     // metrics provided by this policy
	irqCnt       int                       // last applied [allocations.]irqCnt
}

var opt = &cfgapi.Config{}

// Make sure policy implements the policy.Backend interface.
var _ policyapi.Backend = &policy{}

// Whether we have coldstart forced off due to PMEM in movable memory zones.
var coldStartOff bool

// New creates a new uninitialized topology-aware policy instance.
func New() policyapi.Backend {
	return &policy{}
}

// Setup initializes the topology-aware policy instance.
func (p *policy) Setup(opts *policyapi.BackendOptions) error {
	var err error

	irq.BlockWrites()
	defer irq.UnblockWrites()

	cfg, ok := opts.Config.(*cfgapi.Config)
	if !ok {
		return policyError("failed initialize %s policy: config of wrong type %T",
			PolicyName, opts.Config)
	}
	log.Infof("initial configuration: %+v", cfg)

	p.cfg = cfg
	p.cache = opts.Cache
	p.sys = opts.System
	p.cpuGroups = draCPUGroups(opts.System)
	p.memGroups = draMemGroups(opts.System)
	p.options = opts
	p.cpuAllocator = cpuallocator.NewCPUAllocator(opts.System)
	p.memAllocator, err = libmem.NewAllocator(libmem.WithSystemNodes(opts.System))
	if err != nil {
		return policyError("failed to initialize %s policy: %w", err)
	}

	if err := p.checkDRAValues(cfg.CPUClasses); err != nil {
		return policyError("failed to initialize %s policy: %w", PolicyName, err)
	}

	opt = cfg
	defaultPrio = cfg.DefaultCPUPriority.Value()

	if err := p.initialize(); err != nil {
		return policyError("failed to initialize %s policy: %w", PolicyName, err)
	}

	if err := p.registerImplicitAffinities(); err != nil {
		return policyError("failed to initialize %s policy: %w", PolicyName, err)
	}

	if err := p.restoreClaims(); err != nil {
		return policyError("failed to initialize %s policy: %w", PolicyName, err)
	}

	// Setup writes the CPU classes only when it succeeds. A failed setup
	// would otherwise put the shared pool's class on the running claims'
	// CPUs. PCT writes its CLOS associations at once, so this holds only for
	// the other class settings. Setup writes no IRQ affinity, because the
	// running containers have no grants until Sync. Sync writes it.
	p.commitCpuClasses("setup")

	log.Infof("***** default CPU priority is %s", defaultPrio)

	return nil
}

// Name returns the name of this policy.
func (p *policy) Name() string {
	return PolicyName
}

// Description returns the description for this policy.
func (p *policy) Description() string {
	return PolicyDescription
}

// Start prepares this policy for accepting allocation/release requests.
func (p *policy) Start() error {
	// Turn coldstart forcibly off if we have movable non-DRAM memory.
	// Note that although this can change dynamically we only check it
	// during startup and trust users to either not fiddle with memory
	// or restart us if they do.
	p.checkColdstartOff()

	p.root.Dump("<post-start>")
	p.checkAllocations("  <post-start>")

	m, err := p.NewTopologyAwareMetrics()
	if err != nil {
		log.Errorf("****** failed to create topology-aware metrics during Start(): %v", err)
		return err
	}
	p.metrics = m

	p.publishDRADevices()

	return nil
}

// Sync synchronizes the state of this policy.
func (p *policy) Sync(add []cache.Container, del []cache.Container) error {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	log.Debugf("synchronizing state...")
	for _, c := range del {
		if err := p.ReleaseResources(c); err != nil {
			log.Warnf("failed to release resources for %s: %v", c.PrettyName(), err)
		}
	}
	for _, c := range add {
		if err := p.AllocateResources(c); err != nil {
			log.Warnf("failed to allocate resources for %s: %v", c.PrettyName(), err)
		}
	}

	p.checkAllocations("  <post-sync>")

	// A Sync with no containers also writes the IRQ affinity of the claims
	// restored after a restart.
	p.applyIrqAffinity("sync")

	return nil
}

func (p *policy) checkAllocations(format string, args ...any) {
	var (
		prefix  = fmt.Sprintf(format, args...)
		cpuExcl = 0
		cpuPart = 0
		mem     = int64(0)
		ctr     = map[string]Grant{}
		dup     = map[string][]Grant{}
	)

	for uid, g := range p.allocations.claims {
		log.Debugf("%s %s (%s)", prefix, g, uid)
		cpuExcl += g.ExclusiveCPUs().Size()
	}

	for _, g := range p.allocations.grants {
		log.Debugf("%s %s (%s)", prefix, g, g.GetContainer().GetID())
		full := g.ExclusiveCPUs().Size()
		part := g.CPUPortion()
		cpuExcl += full
		cpuPart += part

		mem += g.GetMemorySize()

		_, ok := p.cache.LookupContainer(g.GetContainer().GetID())
		if !ok {
			log.Errorf("%s   %s STALE container among allocations, not found in cache", prefix, g)
		}

		key := g.GetContainer().PrettyName()
		old, ok := ctr[key]
		if ok {
			if len(dup[key]) == 0 {
				dup[key] = []Grant{old, g}
			} else {
				dup[key] = append(dup[key], g)
			}
		} else {
			ctr[key] = g
		}
	}

	for key, grants := range dup {
		log.Errorf("%s DUPLICATE allocation entries for container %s", prefix, key)
		for _, g := range grants {
			log.Errorf("%s   %s (%s)", prefix, g, g.GetContainer().GetID())
		}
	}

	log.Infof("%s total CPU granted: %dm (%d exclusive + %dm shared), total memory granted: %s",
		prefix, 1000*cpuExcl+cpuPart, cpuExcl, cpuPart, prettyMem(mem))

}

// AllocateResources is a resource allocation request for this policy.
func (p *policy) AllocateResources(container cache.Container) error {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	log.Debugf("allocating resources for %s (%s)...", container.PrettyName(), container.GetID())

	defer p.commitCpuClasses(container.PrettyName())
	defer p.applyIrqAffinity(container.PrettyName())

	err := p.allocateResources(container, "")
	if err != nil {
		return err
	}

	p.root.Dump("<post-alloc>")
	p.checkAllocations("  <post-alloc %s>", container.PrettyName())

	p.metrics.Update()

	return nil
}

func (p *policy) allocateResources(container cache.Container, poolHint string) error {
	grant, err := p.allocatePool(container, poolHint)
	if err != nil {
		return policyError("failed to allocate resources for %s: %v",
			container.PrettyName(), err)
	}
	p.applyGrant(grant)
	p.updateSharedAllocations(&grant)

	return nil
}

// ReleaseResources is a resource release request for this policy.
func (p *policy) ReleaseResources(container cache.Container) error {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	log.Debugf("releasing resources for %s (%s)...", container.PrettyName(), container.GetID())

	defer p.commitCpuClasses(container.PrettyName())
	defer p.applyIrqAffinity(container.PrettyName())

	if grant, found := p.releasePool(container); found {
		p.updateSharedAllocations(&grant)
	}

	p.root.Dump("<post-release>")
	p.checkAllocations("  <post-release %s>", container.PrettyName())

	p.metrics.Update()

	return nil
}

// UpdateResources is a resource allocation update request for this policy.
func (p *policy) UpdateResources(container cache.Container) error {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	log.Debugf("updating (reallocating) container %s...", container.PrettyName())

	defer p.commitCpuClasses(container.PrettyName())
	defer p.applyIrqAffinity(container.PrettyName())

	grant, found := p.allocations.getGrant(container.GetID())
	if !found {
		log.Warnf("can't find allocation to update for %s", container.PrettyName())
		return p.AllocateResources(container)
	}
	// The release stops the cold start timer of the grant. The timer is
	// taken aside, because a refused update must not end the cold start.
	coldStart := grant.ClearTimer()
	p.releasePool(container)
	p.updateSharedAllocations(&grant)

	poolHint := grant.GetCPUNode().Name()
	err := p.allocateResources(container, poolHint)
	if err != nil {
		// The runtime applies nothing of a refused update, so the
		// container gets back the resources it had.
		if rerr := p.reinstateGrants(map[string]Grant{container.GetID(): grant}); rerr != nil {
			log.Errorf("failed to give %s its resources back: %v", container.PrettyName(), rerr)
		}
		grant.AddTimer(coldStart)
		p.saveAllocations()
		return err
	}
	if coldStart != nil {
		coldStart.Stop()
	}

	p.root.Dump("<post-update>")
	p.checkAllocations("  <post-update %s>", container.PrettyName())

	p.metrics.Update()

	return nil
}

// ContainerStarted triggers the cold start period of the container, if it has one.
func (p *policy) ContainerStarted(c cache.Container) error {
	return p.triggerColdStart(c)
}

// GetTopologyZones returns the policy/pool data for 'topology zone' CRDs.
func (p *policy) GetTopologyZones() []*policyapi.TopologyZone {
	zones := []*policyapi.TopologyZone{}

	for _, pool := range p.pools {
		zone := &policyapi.TopologyZone{
			Name:      pool.Name(),
			Type:      string(pool.Kind()),
			Resources: []*policyapi.ZoneResource{},
		}
		if !pool.IsRootNode() {
			zone.Parent = pool.Parent().Name()
		}

		total := pool.GetSupply().(*supply)
		free := pool.FreeSupply().(*supply)

		memZone := libmem.NewNodeMask(pool.GetMemset(memoryAll).Members()...)
		capacity := p.memAllocator.ZoneCapacity(memZone)
		available := p.memAllocator.ZoneFree(memZone)

		memory := &policyapi.ZoneResource{
			Name:        policyapi.MemoryResource,
			Capacity:    *resource.NewQuantity(capacity, resource.DecimalSI),
			Allocatable: *resource.NewQuantity(capacity, resource.DecimalSI),
			Available:   *resource.NewQuantity(available, resource.DecimalSI),
		}
		zone.Resources = append(zone.Resources, memory)

		attributes := []*policyapi.ZoneAttribute{
			{
				Name:  policyapi.MemsetAttribute,
				Value: pool.GetMemset(memoryAll).String(),
			},
		}

		cpu := &policyapi.ZoneResource{
			Name: policyapi.CPUResource,
			Capacity: *resource.NewMilliQuantity(
				1000*int64(total.SharableCPUs().Union(total.ReservedCPUs()).Size()),
				resource.DecimalSI),
			Allocatable: *resource.NewMilliQuantity(
				1000*int64(total.SharableCPUs().Union(total.ReservedCPUs()).Size()),
				resource.DecimalSI),
			Available: *resource.NewMilliQuantity(int64(free.AllocatableSharedCPU()),
				resource.DecimalSI),
		}
		zone.Resources = append(zone.Resources, cpu)

		attributes = append(attributes, &policyapi.ZoneAttribute{
			Name:  policyapi.SharedCPUsAttribute,
			Value: free.SharableCPUs().String(),
		})
		if !total.ReservedCPUs().IsEmpty() {
			attributes = append(attributes, &policyapi.ZoneAttribute{
				Name:  policyapi.ReservedCPUsAttribute,
				Value: total.ReservedCPUs().String(),
			})
		}
		if !free.IsolatedCPUs().IsEmpty() {
			attributes = append(attributes, &policyapi.ZoneAttribute{
				Name:  policyapi.IsolatedCPUsAttribute,
				Value: total.IsolatedCPUs().String(),
			})
		}

		zone.Attributes = attributes

		zones = append(zones, zone)
	}

	return zones
}

// GetExtendedResources returns the node-level extended resources
// to publish for this policy.
func (p *policy) GetExtendedResources() map[string]*resource.Quantity {
	// Own the entire domain unconditionally: any key under it
	// that we do not explicitly publish below must be removed.
	out := map[string]*resource.Quantity{
		CpuClassResourceDomain + "/*": nil,
	}
	// Experimental cpuClass.PublishExtendedResource publishes only PCT capacity.
	if p.cpuClasses == nil || !p.cpuClasses.PctActive() || p.cfg == nil {
		return out
	}
	for _, cc := range p.cfg.CPUClasses {
		if cc == nil || !cc.PublishExtendedResource {
			continue
		}
		if cc.PctPriority == "" && cc.SstClosID == nil {
			log.Warnf("ignoring publishExtendedResource on non-PCT cpuClass %q", cc.Name)
			continue
		}
		free := max(p.cpuClasses.PctFreeClassCapacity(cc.Name, cpuset.New()), 0)
		out[CpuClassResourceDomain+"/"+cc.Name] = resource.NewQuantity(int64(free), resource.DecimalSI)
	}
	return out
}

// ExportResourceData provides resource data to export for the container.
func (p *policy) ExportResourceData(c cache.Container) map[string]string {
	grant, ok := p.allocations.getGrant(c.GetID())
	if !ok {
		return nil
	}

	data := map[string]string{}
	shared := grant.SharedCPUs().String()
	isolated := grant.ExclusiveCPUs().Intersection(grant.GetCPUNode().GetSupply().IsolatedCPUs())
	exclusive := grant.ExclusiveCPUs().Difference(isolated).String()

	if grant.SharedPortion() > 0 && shared != "" {
		data[policyapi.ExportSharedCPUs] = shared
	}
	if isolated.String() != "" {
		data[policyapi.ExportIsolatedCPUs] = isolated.String()
	}
	if exclusive != "" {
		data[policyapi.ExportExclusiveCPUs] = exclusive
	}
	if claimed := grant.ClaimedCPUs(); !claimed.IsEmpty() {
		data[policyapi.ExportClaimedCPUs] = claimed.String()
	}
	if claimed := grant.ClaimedMems(); claimed != 0 {
		data[policyapi.ExportClaimedMems] = claimed.MemsetString()
	}

	mems := grant.GetMemoryZone()
	dram := mems.And(p.memAllocator.Masks().NodesByTypes(libmem.TypeMaskDRAM))
	pmem := mems.And(p.memAllocator.Masks().NodesByTypes(libmem.TypeMaskPMEM))
	hbm := mems.And(p.memAllocator.Masks().NodesByTypes(libmem.TypeMaskHBM))
	data["ALL_MEMS"] = mems.MemsetString()
	if dram.Size() > 0 {
		data["DRAM_MEMS"] = dram.MemsetString()
	}
	if pmem.Size() > 0 {
		data["PMEM_MEMS"] = pmem.MemsetString()
	}
	if hbm.Size() > 0 {
		data["HBM_MEMS"] = hbm.MemsetString()
	}

	return data
}

// reallocateResources reallocates the given containers using the given pool hints
func (p *policy) reallocateResources(containers []cache.Container, pools map[string]string) error {
	errs := []error{}

	log.Infof("reallocating resources...")

	cache.SortContainers(containers)

	for _, c := range containers {
		p.releasePool(c)
	}
	for _, c := range containers {
		log.Debugf("reallocating resources for %s (%s)...", c.PrettyName(), c.GetID())

		grant, err := p.allocatePool(c, pools[c.GetID()])
		if err != nil {
			errs = append(errs, err)
		} else {
			p.applyGrant(grant)
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	p.updateSharedAllocations(nil)

	return nil
}

func (p *policy) Reconfigure(newCfg any) error {
	irq.BlockWrites()
	defer irq.UnblockWrites()

	cfg, ok := newCfg.(*cfgapi.Config)
	if !ok {
		return policyError("got config of wrong type %T", newCfg)
	}

	log.Infof("updated configuration: %+v", cfg)

	// The checks go before initialize(), because initialize() writes the
	// new CPU classes to the hardware.
	if err := checkHeldClasses(cfg, p.allocations.claims); err != nil {
		return policyError("failed to reconfigure: %v", err)
	}
	if err := p.checkDRAValues(cfg.CPUClasses); err != nil {
		return policyError("failed to reconfigure: %v", err)
	}

	savedPolicy := *p
	allocations := savedPolicy.allocations.clone()

	opt = cfg
	p.cfg = cfg
	defaultPrio = cfg.DefaultCPUPriority.Value()

	defer p.commitCpuClasses("reconfigure")
	defer p.applyIrqAffinity("reconfigure")

	if err := p.initialize(); err != nil {
		p.revertConfig(savedPolicy)
		return policyError("failed to reconfigure: %v", err)
	}

	if err := p.registerImplicitAffinities(); err != nil {
		p.revertConfig(savedPolicy)
		return policyError("failed to reconfigure: %v", err)
	}

	for _, grant := range allocations.all() {
		if err := grant.RefetchNodes(); err != nil {
			p.revertConfig(savedPolicy)
			return policyError("failed to reconfigure: %v", err)
		}
	}

	log.Warnf("updating existing allocations...")
	if err := p.restoreAllocations(&allocations); err != nil {
		p.revertConfig(savedPolicy)
		return policyError("failed to reconfigure: %v", err)
	}

	p.root.Dump("<post-config>")
	p.checkAllocations("  <post-config>")

	m, err := p.NewTopologyAwareMetrics()
	if err != nil {
		log.Errorf("****** failed to create topology-aware metrics during reconfigure: %v", err)
		return err
	}
	p.metrics = m

	return nil
}

// revertConfig goes back to the configuration and the allocations of saved
// after a failed reconfiguration. initialize() may have written the new CPU
// classes to the hardware. So the old configuration is initialized again.
// If that fails, the policy keeps the pools and the allocations of saved.
func (p *policy) revertConfig(saved policy) {
	allocations := saved.allocations.clone()
	restore := func() {
		*p = saved
		opt = p.cfg
		defaultPrio = p.cfg.DefaultCPUPriority.Value()
	}
	restore()

	err := p.initialize()
	if err == nil {
		err = p.registerImplicitAffinities()
	}
	for _, grant := range allocations.all() {
		if err == nil {
			err = grant.RefetchNodes()
		}
	}
	if err == nil {
		err = p.restoreAllocations(&allocations)
	}
	if err != nil {
		// initialize() has dropped the grants and the claims. The old pools
		// still hold them. So the policy keeps the old pools. The CPU
		// classes on the hardware may then differ.
		log.Errorf("failed to go back to the old configuration, keeping its allocations: %v", err)
		restore()
		p.saveAllocations()
	}
}

// Initialize or reinitialize the policy.
func (p *policy) initialize() error {
	p.nodes = nil
	p.pools = nil
	p.root = nil
	p.nodeCnt = 0
	p.depth = 0
	p.allocations = p.newAllocations()
	p.cpuClasses = nil
	p.hpClass = ""

	if err := p.checkConstraints(); err != nil {
		return err
	}

	if err := p.buildPoolsByTopology(); err != nil {
		return err
	}

	opt.UnlimitedBurstable = p.findExistingTopologyLevel(opt.UnlimitedBurstable)

	if len(opt.CPUClasses) > 0 {
		cc, err := cpuclass.New(p.options.System)
		if err != nil {
			return policyError("failed to create CPU class handler: %w", err)
		}
		p.cpuClasses = cc

		if err := p.cpuClasses.Configure(cpuclass.ConfigSpec{
			Classes:     opt.CPUClasses,
			TurboDomain: "package",
			Allowed:     p.allowed,
		}); err != nil {
			return policyError("failed to configure CPU class handler: %w", err)
		}

		if err := p.validateCpuClasses(); err != nil {
			return policyError("failed to validate CPU classes: %w", err)
		}

		p.resetCpuClass("initialize", p.allowed)
		p.setReservedPoolCpuClass()
		p.hpClass = p.draHPClass()

		owner := p.options.Owner
		if owner.DRAEnabled() && !owner.DRAListAttributesSupported() && len(draCPUClasses(opt.CPUClasses)) > 0 {
			log.Warnf("the API server does not accept DRA list attributes: claims through a CPU class DeviceClass cannot be scheduled on this node")
		}
		if owner.DRAEnabled() && opt.DefaultExclusiveCpuClass != "" && claimDefaultClass() == "" {
			log.Infof("DRA claims do not get defaultExclusiveCPUClass %q: a claim may not use it",
				opt.DefaultExclusiveCpuClass)
		}
	}

	if _, err := irq.SetAllowedInterrupts(opt.ControllableInterrupts); err != nil {
		return policyError("failed to set controllable interrupts: %w", err)
	}

	return nil
}

// Check the constraints passed to us.
func (p *policy) checkConstraints() error {
	amount, kind := p.cfg.AvailableResources.Get(cfgapi.CPU)
	switch kind {
	case cfgapi.AmountCPUSet:
		cset, err := amount.ParseCPUSet()
		if err != nil {
			return fmt.Errorf("failed to parse available CPU cpuset '%s': %w", amount, err)
		}
		p.allowed = cset

	case cfgapi.AmountExcludeCPUSet:
		cset, err := amount.ParseCPUSet()
		if err != nil {
			return fmt.Errorf("failed to parse available CPU cpuset '%s': %w", amount, err)
		}
		p.allowed = p.sys.CPUSet().Difference(cset)

	case cfgapi.AmountQuantity:
		return fmt.Errorf("can't handle CPU resources given as resource.Quantity (%v)", amount)
	case cfgapi.AmountAbsent:
		// Available CPUs not specified, default to system CPUs.
		p.allowed = p.sys.CPUSet()
	}
	// Allocation of only online CPUs is allowed.
	p.allowed = p.allowed.Intersection(p.sys.OnlineCPUs())

	p.isolated = p.sys.Isolated().Intersection(p.allowed)

	amount, kind = p.cfg.ReservedResources.Get(cfgapi.CPU)
	switch kind {
	case cfgapi.AmountAbsent:
		return policyError("cannot start without CPU reservation")

	case cfgapi.AmountCPUSet, cfgapi.AmountExcludeCPUSet:
		cset, err := amount.ParseCPUSet()
		if err != nil {
			return fmt.Errorf("failed to parse reserved CPU cpuset '%s': %w", amount, err)
		}
		if kind == cfgapi.AmountExcludeCPUSet {
			p.reserved = p.allowed.Difference(cset)
		} else {
			p.reserved = cset
		}

		// check that all reserved CPUs are in the allowed set
		if !p.reserved.Difference(p.allowed).IsEmpty() {
			return policyError("invalid reserved cpuset %s, some CPUs (%s) are not "+
				"part of the online allowed cpuset (%s)", p.reserved,
				p.reserved.Difference(p.allowed), p.allowed)
		}
		// check that if any reserved CPUs are isolated, it is the sole reserved CPU
		if isolated := p.reserved.Intersection(p.isolated); !isolated.IsEmpty() {
			if !p.reserved.Equals(isolated) {
				return policyError("invalid reserved cpuset %s, mixes isolated (%s) and normal (%s)",
					p.reserved, isolated, p.reserved.Difference(isolated))
			}
			if isolated.Size() > 1 {
				return policyError("invalid reserved cpuset %s, multiple isolated CPUs (%s)",
					p.reserved, isolated)
			}
			log.Warnf("reserved CPU %s is isolated", p.reserved)
		}

	case cfgapi.AmountQuantity:
		qty, err := amount.ParseQuantity()
		if err != nil {
			return fmt.Errorf("failed to parse reserved CPU quantity '%s': %w", amount, err)
		}

		p.reserveCnt = (int(qty.MilliValue()) + 999) / 1000
		// Use CpuAllocator to pick reserved CPUs from the allowed ones but
		// avoiding isolated CPUs. The picked CPUs are not removed from the
		// allowed set.
		from := p.allowed.Difference(p.isolated)
		cset, err := p.cpuAllocator.AllocateCpus(&from, p.reserveCnt, normalPrio.Option())
		if err != nil {
			return policyError("cannot reserve %dm CPUs for ReservedResources from AvailableResources: %s", qty.MilliValue(), err)
		}
		p.reserved = cset
	}

	if p.reserved.IsEmpty() {
		return policyError("cannot start without CPU reservation")
	}

	log.Infof("using reserved cpuset %s", p.reserved)

	return nil
}

func (p *policy) findExistingTopologyLevel(level cfgapi.CPUTopologyLevel) cfgapi.CPUTopologyLevel {
	for _, pool := range p.pools {
		l := pool.Kind().TopologyLevel()
		if l.Value() == level.Value() {
			return l
		}
		if l.Value() < level.Value() {
			log.Warnf("no pool of kind %q (%q), using %q instead",
				level, NodeKindForTopologyLevel(level), l)
			return l
		}
	}

	return cfgapi.CPUTopologyLevelPackage
}

func (p *policy) checkColdstartOff() {
	for _, id := range p.sys.NodeIDs() {
		node := p.sys.Node(id)
		if node.GetMemoryType() == system.MemoryTypePMEM {
			if !node.HasNormalMemory() {
				coldStartOff = true
				log.Errorf("coldstart forced off: NUMA node #%d does not have normal memory", id)
				return
			}
		}
	}
}

// newAllocations returns a new initialized empty set of allocations.
func (p *policy) newAllocations() allocations {
	return allocations{policy: p, grants: make(map[string]Grant), claims: make(map[string]*claim)}
}

// clone creates a copy of the allocation.
func (a *allocations) clone() allocations {
	o := a.policy.newAllocations()
	o.irqCnt = a.irqCnt
	for id, grant := range a.grants {
		o.grants[id] = grant.Clone()
	}
	clones := map[*claim]*claim{}
	for uid, c := range a.claims {
		o.claims[uid] = c.clone(clones)
	}
	return o
}

// clone returns a copy of the claim and of the claims of its moves, with one
// copy of each claim in clones.
func (c *claim) clone(clones map[*claim]*claim) *claim {
	// A move back finds its claim by pointer, so each claim has one copy.
	if o, ok := clones[c]; ok {
		return o
	}
	o := &claim{
		Grant:   c.Clone(),
		results: slices.Clone(c.results),
		devices: slices.Clone(c.devices),
		memory:  slices.Clone(c.memory),
		mpols:   slices.Clone(c.mpols),
		classes: slices.Clone(c.classes),
		irqs:    slices.Clone(c.irqs),
	}
	clones[c] = o
	// A claim moved back may then move back the claims it moved.
	for uid, m := range c.moves {
		if o.moves == nil {
			o.moves = map[string]claimMove{}
		}
		o.moves[uid] = claimMove{from: m.from.clone(clones), to: m.to.clone(clones)}
	}
	return o
}

// all returns the container grants and the claim grants.
func (a *allocations) all() []Grant {
	grants := slices.Collect(maps.Values(a.grants))
	for _, c := range a.claims {
		grants = append(grants, c.Grant)
	}
	return grants
}

func (a *allocations) addGrant(g Grant) {
	a.grants[g.GetContainer().GetID()] = g
	if g.IrqAffinity() != nil {
		a.irqCnt++
	}
}

func (a *allocations) getGrant(ctrID string) (Grant, bool) {
	g, ok := a.grants[ctrID]
	return g, ok
}

func (a *allocations) delGrant(ctrID string) (Grant, bool) {
	g, ok := a.grants[ctrID]
	if ok {
		delete(a.grants, ctrID)
		if g.IrqAffinity() != nil {
			a.irqCnt++
		}
	}
	return g, ok
}

// addClaim adds or replaces a DRA claim. A claim with an IRQ affinity counts
// as an IRQ affinity change, because its CPUs may be new.
func (a *allocations) addClaim(uid string, c *claim) {
	a.claims[uid] = c
	if c.irqs != nil {
		a.irqCnt++
	}
}

// delClaim deletes a DRA claim.
func (a *allocations) delClaim(uid string) {
	if c, ok := a.claims[uid]; ok {
		delete(a.claims, uid)
		if c.irqs != nil {
			a.irqCnt++
		}
	}
}

func (a *allocations) irqState() int {
	return a.irqCnt
}

// getContainerPoolHints creates container pool hints for the current grants.
func (a *allocations) getContainerPoolHints() ([]cache.Container, map[string]string) {
	containers := make([]cache.Container, 0, len(a.grants))
	hints := make(map[string]string)
	for _, grant := range a.grants {
		c := grant.GetContainer()
		containers = append(containers, c)
		hints[c.GetID()] = grant.GetCPUNode().Name()
	}
	return containers, hints
}
