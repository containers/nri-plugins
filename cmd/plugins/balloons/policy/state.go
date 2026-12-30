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

package balloons

import (
	"maps"
	"slices"

	"github.com/containers/nri-plugins/pkg/utils/cpuset"
)

// saveState saves the state of the policy and returns a function which
// restores it. The state is everything which changes when the policy
// assigns, releases or moves containers, and when it creates, resizes or
// deletes balloons: the balloons with their CPUs and containers, the free
// CPUs, the memory of the containers, and the resources of the containers
// in the cache.
//
// This makes it safe to try a change which has many steps and can fail at
// any of them:
//
//	restore := p.saveState()
//	if err := p.changeInManySteps(); err != nil {
//		restore()
//	}
//
// A saved state does not change, so restore can be called many times, and
// states can be saved inside each other. To drop a saved state, just
// forget it.
func (p *balloons) saveState() (restore func()) {
	balloons := slices.Clone(p.balloons)
	freeCpus := p.freeCpus
	memory := p.memAllocator.Clone()
	containers := []func(){}
	for _, c := range p.cch.GetContainers() {
		containers = append(containers, c.SaveResources())
	}
	// Save every balloon, component balloons included, and its CPU
	// allocator, because a resize changes their options.
	saved := map[*Balloon]Balloon{}
	allocators := map[*cpuTreeAllocator]cpuTreeAllocator{}
	var save func(blns []*Balloon)
	save = func(blns []*Balloon) {
		for _, bln := range blns {
			saved[bln] = bln.clone()
			if bln.cpuTreeAlloc != nil {
				allocators[bln.cpuTreeAlloc] = bln.cpuTreeAlloc.clone()
			}
			save(bln.components)
		}
	}
	save(p.balloons)

	return func() {
		classes := p.cpusByClass()

		p.balloons = slices.Clone(balloons)
		p.freeCpus = freeCpus
		p.memAllocator = memory.Clone()
		for _, restoreContainer := range containers {
			restoreContainer()
		}
		// The balloons and the allocators stay the same objects.
		for bln, b := range saved {
			*bln = b.clone()
		}
		for ta, a := range allocators {
			*ta = a.clone()
		}

		// The CPUs whose class is not the saved one get their class back.
		// This assumes that the CPU class handler has each CPU in the
		// class that cpusByClass reported. Every function that changes
		// the CPUs of a balloon or the free CPUs keeps this true, even
		// when it fails.
		if p.cpuClasses == nil {
			return
		}
		for class, cpus := range p.cpusByClass() {
			if cpus = cpus.Difference(classes[class]); !cpus.IsEmpty() {
				if err := p.cpuClasses.UseClass(class, cpus); err != nil {
					log.Warnf("failed to restore class %q of CPUs %q: %v", class, cpus, err)
				}
			}
		}
	}
}

// clone returns a copy of a balloon which shares only the CPU allocator and
// the component balloons with the original.
func (bln Balloon) clone() Balloon {
	bln.Mems = bln.Mems.Clone()
	podIDs := make(map[string][]string, len(bln.PodIDs))
	for podID, ctrIDs := range bln.PodIDs {
		podIDs[podID] = slices.Clone(ctrIDs)
	}
	bln.PodIDs = podIDs
	bln.Groups = maps.Clone(bln.Groups)
	bln.LoadedVirtDevs = maps.Clone(bln.LoadedVirtDevs)
	return bln
}

// clone returns a copy of a CPU allocator which shares only the CPU tree
// with the original.
func (ta cpuTreeAllocator) clone() cpuTreeAllocator {
	ta.options.preferCloseToDevices = slices.Clone(ta.options.preferCloseToDevices)
	ta.options.preferFarFromDevices = slices.Clone(ta.options.preferFarFromDevices)
	// As in NewAllocator, the CPU sets of the virtual devices double as
	// the cache of the CPU sets close to devices.
	ta.options.virtDevCpusets = maps.Clone(ta.options.virtDevCpusets)
	ta.cacheCloseCpuSets = ta.options.virtDevCpusets
	return ta
}

// cpusByClass returns the CPUs of every CPU class: the CPUs of the balloons
// in the classes of the balloons, and the free CPUs in the idle class.
func (p *balloons) cpusByClass() map[string]cpuset.CPUSet {
	classes := map[string]cpuset.CPUSet{
		p.resolveCpuClassName(p.bpoptions.IdleCpuClass): p.freeCpus,
	}
	var add func(blns []*Balloon)
	add = func(blns []*Balloon) {
		for _, bln := range blns {
			if len(bln.components) > 0 {
				add(bln.components)
				continue
			}
			class := p.resolveCpuClassName(bln.Def.CpuClass)
			classes[class] = classes[class].Union(bln.Cpus)
		}
	}
	add(p.balloons)
	return classes
}
