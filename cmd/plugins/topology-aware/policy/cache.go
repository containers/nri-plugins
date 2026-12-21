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
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/resmgr/cpuclass"
	libmem "github.com/containers/nri-plugins/pkg/resmgr/lib/memory"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
)

const (
	keyAllocations = "allocations"
	keyConfig      = "config"
	keyClaimPrefix = "claim:"
)

func (p *policy) saveAllocations() {
	p.cache.SetPolicyEntry(keyAllocations, cache.Cacheable(&p.allocations))
	if err := p.cache.Save(); err != nil {
		log.Warnf("failed to save allocations to cache: %v", err)
	}
}

func (p *policy) restoreAllocations(allocations *allocations) error {
	if err := p.checkHeldHPDevices(allocations.claims); err != nil {
		return err
	}

	savedAllocations := allocations.clone()
	p.allocations = p.newAllocations()
	// The count goes on from the old one, because a count from zero could end
	// up at the count we last applied. It also grows by one, so that we write
	// the IRQ affinity for the new allowed CPUs. We do this even if no grant or
	// claim has an IRQ affinity any more. A count of zero stays zero, because
	// then we never wrote an IRQ affinity.
	p.allocations.irqCnt = allocations.irqCnt
	if allocations.irqCnt != 0 {
		p.allocations.irqCnt++
	}

	// Claims go first, so that reinstating the grants neither allocates nor
	// pins shared containers to claimed CPUs.
	if err := p.reinstateClaims(allocations.claims); err != nil {
		p.allocations = savedAllocations
		p.saveAllocations()
		return err
	}
	// The containers get their CPU classes below. So this is the HP room
	// that the claims leave them.
	rooms := p.hpRooms(cpuset.New(), cpuset.New())

	//
	// Try to reinstate all grants with the exact same resource assignments
	// as saved. If that fails, release and try to reallocate all corresponding
	// containers with pool hints pointing to the currently assigned pools. If
	// this fails too, save the original allocations unchanged to the cache and
	// return an error.
	//

	if err := p.reinstateGrants(allocations.grants); err != nil {
		log.Errorf("failed to reinstate grants verbatim: %v", err)
		containers, poolHints := allocations.getContainerPoolHints()
		if err := p.reallocateResources(containers, poolHints); err != nil {
			p.allocations = savedAllocations
			p.saveAllocations() // undo any potential changes in saved cache
			return err
		}
	}

	// A reallocated container can get other HP CPUs than it had.
	if err := p.checkContainerHPRoom(rooms); err != nil {
		p.allocations = savedAllocations
		p.saveAllocations()
		return err
	}

	return nil
}

// restoreClaims restores the DRA claims saved before a restart. A claim whose
// pool is gone or whose CPUs we cannot grant any more moves to other CPUs of
// the same devices. So does an HP claim whose CPUs do not fit in the HP room
// any more. An HP claim moves only within the HP room. Claims on smaller HP
// devices get the HP room first. A claim keeps the memory nodes it had. It
// fails if a device has too few CPUs for a claim. It also fails if the nodes
// of a claim have too little memory for it. It fails if a claim may not use
// its CPU class any more. It fails if a claim holds an HP device but the node
// has none.
func (p *policy) restoreClaims() error {
	saved := p.newAllocations()
	if !p.cache.GetPolicyEntry(keyAllocations, &saved) {
		return nil
	}
	if err := checkHeldClasses(opt, saved.claims); err != nil {
		return err
	}
	if err := p.checkHeldHPDevices(saved.claims); err != nil {
		return err
	}

	// Only the claims are restored. Sync() allocates every running
	// container again, but nothing prepares a claim again, and a claim
	// may have no container yet.

	// Claims which keep their CPUs go first, so that a claim which moves
	// cannot take the CPUs of another one.
	moving := saved.lost
	uids := p.hpRoomOrder(saved.claims)
	for _, uid := range uids {
		if _, ok := moving[uid]; ok {
			continue
		}
		if err := p.reinstateClaim(uid, saved.claims[uid]); err != nil {
			moving[uid] = err
		}
	}
	for _, uid := range uids {
		why, ok := moving[uid]
		if !ok {
			continue
		}
		if err := p.moveClaim(uid, saved.claims[uid], why); err != nil {
			return err
		}
	}
	// The memory of a claim does not move. The start fails if the nodes of a
	// claim no longer have room for its memory.
	for _, uid := range slices.Sorted(maps.Keys(p.allocations.claims)) {
		if err := p.reinstateClaimMemory(uid, p.allocations.claims[uid]); err != nil {
			return err
		}
	}

	p.saveAllocations()
	return nil
}

// hpRoomOrder returns the UIDs of the claims in the order they get HP room.
// A claim on a smaller HP device goes first. A claim on a larger HP device
// can move to the HP room of more punits. A claim without HP CPUs takes no
// HP room. So it goes first.
func (p *policy) hpRoomOrder(claims map[string]*claim) []string {
	size := func(c *claim) int {
		n := 0
		for _, device := range c.devices {
			if cpus, _ := p.draDeviceCPUs(device); p.isHPDevice(device) && (n == 0 || cpus.Size() < n) {
				n = cpus.Size()
			}
		}
		return n
	}
	uids := slices.Sorted(maps.Keys(claims))
	slices.SortStableFunc(uids, func(a, b string) int { return size(claims[a]) - size(claims[b]) })
	return uids
}

// reinstateClaims restores the given claim grants.
func (p *policy) reinstateClaims(claims map[string]*claim) error {
	// This restores the CPUs of the claims only. libmem still holds their
	// memory.
	for uid, c := range claims {
		if err := p.reinstateClaim(uid, c); err != nil {
			return err
		}
	}
	return nil
}

// checkContainerHPRoom returns an error if the containers take more HP CPUs
// in a punit than rooms leaves them.
func (p *policy) checkContainerHPRoom(rooms []cpuclass.HpRoom) error {
	used := cpuset.New()
	for _, g := range p.allocations.grants {
		used = used.Union(p.grantHPCPUs(g))
	}
	return p.checkHPRoom(rooms, used)
}

// grantHPCPUs returns the CPUs that get the HP class from the grant. A
// container gets its CPU class only with pinned CPUs.
func (p *policy) grantHPCPUs(g Grant) cpuset.CPUSet {
	if p.hpClass == "" || !opt.PinCPU || g.CPUClass() != p.hpClass {
		return cpuset.New()
	}
	return g.ExclusiveCPUs()
}

// checkHPRoom returns an error if the container HP CPUs in used take more of a
// punit than the room that rooms leaves there. It checks only the punits where
// a claim holds HP CPUs. More HP CPUs in other punits harm no claim.
func (p *policy) checkHPRoom(rooms []cpuclass.HpRoom, used cpuset.CPUSet) error {
	if used.IsEmpty() {
		return nil
	}
	claimed := cpuset.New()
	for _, c := range p.allocations.claims {
		claimed = claimed.Union(p.hpCPUs(c))
	}
	for _, room := range rooms {
		if room.CPUs.Intersection(claimed).IsEmpty() {
			continue
		}
		if n := used.Intersection(room.CPUs).Size(); n > room.Left {
			return policyError("too many HP CPUs of containers in punit %s: %d, DRA claims leave HP room for %d",
				room.CPUs, n, room.Left)
		}
	}
	return nil
}

// reinstateClaim restores a claim grant and sets the claim's CPU classes on its
// CPUs. It fails if the claim's HP CPUs do not fit in the HP room.
func (p *policy) reinstateClaim(uid string, c *claim) error {
	// A reserved CPU can also be isolated, and Reserve() would then take it
	// for the isolated part of the claim.
	if reserved := c.ExclusiveCPUs().Intersection(p.reserved); !reserved.IsEmpty() {
		return policyError("failed to reinstate DRA claim %s: can't reserve CPUs %s because they are reserved",
			uid, reserved)
	}
	// The room can be smaller than before, for example if fewer CPUs are
	// available.
	if !p.fitHPRoom(map[string]*claim{uid: c}) {
		return policyError("failed to reinstate DRA claim %s: its HP CPUs %s do not fit in the HP room",
			uid, p.hpCPUs(c))
	}
	if _, err := c.GetCPUNode().FreeSupply().Reserve(c.Grant, nil); err != nil {
		return policyError("failed to reinstate DRA claim %s: %w", uid, err)
	}
	p.allocations.addClaim(uid, c)
	// initialize() has reset every CPU's class.
	p.useClaimClasses(uid, c)
	return nil
}

// reinstateGrants tries to restore the given grants exactly as such.
func (p *policy) reinstateGrants(grants map[string]Grant) error {
	// TODO(klihub):
	//    Our grant reinstating is now too simplistic. restoreMemOffer
	//    blindly assumes it can take offers for known containers. But
	//    during reconfiguration (as opposed to restarts) we already
	//    have existing allocations for known containers, so we can't
	//    ask for offers for them. We could try to Reallocate() here,
	//    but the later parts on these code paths expect offers, not
	//    container zone updates. So the simplest for now is to just
	//    release memory for all grants... we'll then ask for offers
	//    for them with affinity to the zone they had been allocated
	//    to...

	for id, grant := range grants {
		if err := p.releaseMem(id); err != nil && !errors.Is(err, libmem.ErrUnknownRequest) {
			log.Errorf("failed to release memory for grant %s: %v", grant, err)
		}
	}

	for _, grant := range grants {
		c := grant.GetContainer()

		class, _, err := p.resolveCpuClass(c)
		switch {
		case err != nil:
			log.Warnf("%s: resetting CPU class (%q) due to error: %v",
				c.PrettyName(), grant.CPUClass(), err)
			grant.SetCPUClass("")
		case class != grant.CPUClass():
			log.Warnf("%s: updating CPU class from %q to %q in reinstated grant",
				c.PrettyName(), grant.CPUClass(), class)
			grant.SetCPUClass(class)
		}

		pool := grant.GetCPUNode()
		supply := pool.FreeSupply()

		o, err := p.restoreMemOffer(grant)
		if err != nil {
			return policyError("failed to get libmem offer for pool %q, grant of %s: %w",
				pool.Name(), c.PrettyName(), err)
		}

		updates, err := supply.Reserve(grant, o)
		if err != nil {
			return policyError("failed to update pool %q with CPU grant of %q: %v",
				pool.Name(), c.PrettyName(), err)
		}

		for uID, uZone := range updates {
			if ug, ok := p.allocations.getGrant(uID); !ok {
				log.Errorf("failed to update grant %s to memory zone to %s, grant not found",
					uID, uZone)
			} else {
				ug.SetMemoryZone(uZone)
				if opt.PinMemory {
					ug.GetContainer().SetCpusetMems(ug.CpusetMems().MemsetString())
				}
				log.Infof("updated grant %s to memory zone %s", uID, uZone)
			}
		}

		log.Infof("updated pool %q with reinstated CPU grant of %q, memory zone %s",
			pool.Name(), c.PrettyName(), grant.GetMemoryZone())

		p.allocations.addGrant(grant)
		p.applyGrant(grant)
	}

	p.updateSharedAllocations(nil)

	return nil
}

type cachedGrant struct {
	PrettyName string
	Exclusive  string
	Part       int
	CPUType    cpuType
	CPUClass   string
	Container  string
	Pool       string
	MemoryPool libmem.NodeMask
	MemType    memoryType
	MemSize    int64
	ColdStart  time.Duration
	Irqs       *IrqAffinity
	// Results are the CPUs of each allocation result of a DRA claim.
	Results []string `json:",omitempty"`
	// Devices are the devices of the claim results.
	Devices []string `json:",omitempty"`
	// Memory has the size and the nodes of each claim result.
	Memory []claimMemory `json:",omitempty"`
	// MemoryPolicies are the memory policies of the claim results.
	MemoryPolicies []*cfgapi.MemoryPolicy `json:",omitempty"`
	// CPUClasses are the claim results' CPU classes.
	CPUClasses []string `json:",omitempty"`
	// IrqAffinities are the claim results' IRQ affinities.
	IrqAffinities []*IrqAffinity `json:",omitempty"`
}

func newCachedGrant(cg Grant) *cachedGrant {
	ccg := &cachedGrant{}
	if c := cg.GetContainer(); c != nil {
		ccg.PrettyName = c.PrettyName()
		ccg.Container = c.GetID()
	}
	ccg.Exclusive = cg.ExclusiveCPUs().String()
	ccg.Part = cg.CPUPortion()
	ccg.CPUType = cg.CPUType()
	ccg.CPUClass = cg.CPUClass()
	ccg.Pool = cg.GetCPUNode().Name()
	ccg.MemoryPool = cg.GetMemoryZone()
	ccg.MemType = cg.MemoryType()
	ccg.MemSize = cg.GetMemorySize()
	ccg.ColdStart = cg.ColdStart()
	ccg.Irqs = cg.IrqAffinity()

	return ccg
}

func (ccg *cachedGrant) ToGrant(policy *policy) (Grant, error) {
	node, ok := policy.nodes[ccg.Pool]
	if !ok {
		return nil, policyError("cache error: failed to restore %v, unknown pool/node", *ccg)
	}

	var container cache.Container
	if ccg.Container != "" {
		container, ok = policy.cache.LookupContainer(ccg.Container)
		if !ok {
			return nil, policyError("cache error: failed to restore %v, unknown container", *ccg)
		}
	}

	g := newGrant(
		node,
		container,
		ccg.CPUType,
		ccg.CPUClass,
		cpuset.MustParse(ccg.Exclusive),
		ccg.Part,
		ccg.MemType,
		ccg.Irqs,
		ccg.ColdStart,
	)

	g.SetMemoryZone(ccg.MemoryPool)
	g.SetMemorySize(ccg.MemSize)

	return g, nil
}

func (cg *grant) MarshalJSON() ([]byte, error) {
	return json.Marshal(newCachedGrant(cg))
}

func (cg *grant) UnmarshalJSON(data []byte) error {
	ccg := cachedGrant{}

	if err := json.Unmarshal(data, &ccg); err != nil {
		return policyError("failed to restore grant: %v", err)
	}

	cg.exclusive = cpuset.MustParse(ccg.Exclusive)

	return nil
}

func (a *allocations) MarshalJSON() ([]byte, error) {
	cgrants := make(map[string]*cachedGrant)
	for id, cg := range a.grants {
		cgrants[id] = newCachedGrant(cg)
	}
	for uid, c := range a.claims {
		ccg := newCachedGrant(c.Grant)
		for _, cpus := range c.results {
			ccg.Results = append(ccg.Results, cpus.String())
		}
		ccg.Devices = c.devices
		ccg.Memory = c.memory
		ccg.MemoryPolicies = c.mpols
		ccg.CPUClasses = c.classes
		ccg.IrqAffinities = c.irqs
		cgrants[keyClaimPrefix+uid] = ccg
	}

	return json.Marshal(cgrants)
}

func (a *allocations) UnmarshalJSON(data []byte) error {
	cgrants := make(map[string]*cachedGrant)
	if err := json.Unmarshal(data, &cgrants); err != nil {
		return policyError("failed to restore allocations: %v", err)
	}

	a.grants = make(map[string]Grant, 32)
	a.claims = make(map[string]*claim)
	a.lost = make(map[string]error)
	for id, ccg := range cgrants {
		uid, isClaim := strings.CutPrefix(id, keyClaimPrefix)
		g, err := ccg.ToGrant(a.policy)
		switch {
		case err != nil && isClaim:
			// Nothing rebuilds a claim, so we keep its results. When we
			// restore the claim, it moves to other CPUs of the same devices.
			a.lost[uid] = policyError("failed to reinstate DRA claim %s: unknown pool %s", uid, ccg.Pool)
		case err != nil:
			log.Errorf("removing unresolvable cached grant %v: %v", *ccg, err)
			continue
		default:
			log.Debugf("resolved cache grant: %v", g.String())
		}
		if !isClaim {
			a.grants[id] = g
			continue
		}
		c := &claim{Grant: g, memory: ccg.Memory, mpols: ccg.MemoryPolicies, classes: ccg.CPUClasses,
			irqs: ccg.IrqAffinities}
		for _, value := range ccg.Results {
			cpus, err := cpuset.Parse(value)
			if err != nil {
				log.Errorf("failed to restore the results of DRA claim %s: %v", uid, err)
				c.results = nil
				break
			}
			c.results = append(c.results, cpus)
		}
		c.devices = ccg.Devices
		if len(c.devices) == 0 {
			c.devices = a.policy.numaDevices(c.results)
		}
		a.claims[uid] = c
	}

	return nil
}

func (a *allocations) Get() any {
	return a
}

func (a *allocations) Set(value any) {
	var from *allocations

	switch val := value.(type) {
	case allocations:
		from = &val
	case *allocations:
		from = val
	}

	a.grants = make(map[string]Grant, 32)
	maps.Copy(a.grants, from.grants)
	a.claims = make(map[string]*claim)
	maps.Copy(a.claims, from.claims)
}

func (a *allocations) Dump(logfn func(format string, args ...any), prefix string) {
	for _, cg := range a.grants {
		logfn(prefix+"%s", cg)
	}
	for uid, cg := range a.claims {
		logfn(prefix+"%s: %s", uid, cg)
	}
}
