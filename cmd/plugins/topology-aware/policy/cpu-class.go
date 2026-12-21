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

package topologyaware

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	resourceapi "k8s.io/api/resource/v1"

	cfgapi "github.com/containers/nri-plugins/pkg/apis/config/v1alpha1/resmgr/policy/topologyaware"
	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
)

func (p *policy) validateCpuClasses() error {
	// currently cfgapi.Config.Validate() does enough validation for us.
	return nil
}

// claimMayUseClass tells whether a DRA claim may use the CPU class. A claim
// on a CPU device may not use HP cores, because the policy does not count
// the HP cores that these claims take. The Helm chart's deviceclass.yaml has
// the same test. Change both together.
func claimMayUseClass(cc *cfgapi.CPUClass) bool {
	return cc.PctPriority != "high" && cc.SstClosID == nil && claimMayUseSettings(cc)
}

// claimMayUseSettings tells whether a DRA claim may use the settings of the
// CPU class. Uncore frequencies and turbo priority act on a whole package or
// die. A claim with them would change the CPUs of other workloads. The API
// server refuses a name longer than 64 bytes in the cpuClasses attribute.
func claimMayUseSettings(cc *cfgapi.CPUClass) bool {
	return cc.UncoreMinFreq == 0 && cc.UncoreMaxFreq == 0 && cc.TurboPriority == 0 &&
		len(cc.Name) <= resourceapi.DeviceAttributeMaxValueLength
}

// isHPClass tells whether the CPU class is the HP class of HP DRA devices.
// It has pctPriority high. A claim must be able to use its settings.
func isHPClass(cc *cfgapi.CPUClass) bool {
	return cc.PctPriority == "high" && claimMayUseSettings(cc)
}

// draHPClass returns the class with pctPriority high, or "" if PCT does not
// run in managed mode or a claim may not use the settings of the class. It
// also returns "" if the class is sharedPoolCPUClass. Freed CPUs would then
// get the HP class and take the HP room of claims. We publish HP DRA devices
// only with this class. The configuration has at most one class with
// pctPriority high.
func (p *policy) draHPClass() string {
	if len(p.cpuClasses.PctHpRoom()) == 0 {
		return ""
	}
	for _, cc := range opt.CPUClasses {
		if isHPClass(cc) && cc.Name != opt.SharedPoolCpuClass {
			return cc.Name
		}
	}
	return ""
}

// checkClaimClass returns an error if classes has no class called name, or if
// a DRA claim may not use that class.
func checkClaimClass(classes []*cfgapi.CPUClass, name string) error {
	i := slices.IndexFunc(classes, func(cc *cfgapi.CPUClass) bool { return cc.Name == name })
	if i < 0 {
		return fmt.Errorf("unknown CPU class %q", name)
	}
	if !claimMayUseClass(classes[i]) {
		return fmt.Errorf("a claim may not use CPU class %q: it sets pctPriority high, sstClosID, uncoreMinFreq, uncoreMaxFreq or turboPriority, or its name is longer than %d bytes",
			name, resourceapi.DeviceAttributeMaxValueLength)
	}
	return nil
}

// checkHeldClasses returns an error if a DRA claim holds a CPU class that
// checkClaimClass refuses for the classes of cfg. For a result on an HP
// device, it uses checkHPClass instead.
func checkHeldClasses(cfg *cfgapi.Config, claims map[string]*claim) error {
	for _, uid := range slices.Sorted(maps.Keys(claims)) {
		c := claims[uid]
		for i, class := range c.classes {
			if class == "" {
				continue
			}
			var err error
			if i < len(c.devices) && strings.HasSuffix(c.devices[i], draHPSuffix) {
				err = checkHPClass(cfg, class)
			} else {
				err = checkClaimClass(cfg.CPUClasses, class)
			}
			if err != nil {
				return policyError("DRA claim %s cannot keep its CPU class: %w", uid, err)
			}
		}
	}
	return nil
}

// checkHeldHPDevices returns an error if a DRA claim holds an HP device but the
// node has no HP devices. This happens after a restart if PCT no longer runs
// in managed mode.
func (p *policy) checkHeldHPDevices(claims map[string]*claim) error {
	if p.hpClass != "" {
		return nil
	}
	for _, uid := range slices.Sorted(maps.Keys(claims)) {
		for _, device := range claims[uid].devices {
			if strings.HasSuffix(device, draHPSuffix) {
				return policyError("DRA claim %s cannot keep its HP device %s: PCT does not run in managed mode", uid, device)
			}
		}
	}
	return nil
}

// checkHPClass returns an error unless the CPU class is the HP class in cfg.
// It also returns an error if cfg has no class with pctPriority low, because
// HP devices need one. It returns an error as well if the class is
// sharedPoolCPUClass.
func checkHPClass(cfg *cfgapi.Config, name string) error {
	if !slices.ContainsFunc(cfg.CPUClasses, func(cc *cfgapi.CPUClass) bool {
		return cc.Name == name && isHPClass(cc)
	}) {
		return fmt.Errorf("CPU class %q is not the HP class, or it sets uncoreMinFreq, uncoreMaxFreq or turboPriority, or its name is longer than %d bytes",
			name, resourceapi.DeviceAttributeMaxValueLength)
	}
	if !slices.ContainsFunc(cfg.CPUClasses, func(cc *cfgapi.CPUClass) bool { return cc.PctPriority == "low" }) {
		return fmt.Errorf("HP class %q needs a CPU class with pctPriority low", name)
	}
	if name == cfg.SharedPoolCpuClass {
		return fmt.Errorf("HP class %q may not be sharedPoolCPUClass", name)
	}
	return nil
}

// claimDefaultClass returns the CPU class for a DRA claim result that has no
// class of its own. It is defaultExclusiveCPUClass, or "" if a claim may not
// use it.
func claimDefaultClass() string {
	if checkClaimClass(opt.CPUClasses, opt.DefaultExclusiveCpuClass) != nil {
		return ""
	}
	return opt.DefaultExclusiveCpuClass
}

func (p *policy) setReservedPoolCpuClass() {
	if p.cpuClasses == nil {
		return
	}
	if opt.ReservedPoolCpuClass == "" {
		return
	}
	if err := p.cpuClasses.UseClass(opt.ReservedPoolCpuClass, p.reserved); err != nil {
		log.Errorf("failed to set reserved pool CPU class for %s: %v", p.reserved, err)
	}
}

func (p *policy) resolveCpuClass(ctr cache.Container) (string, bool, error) {
	if p.cpuClasses == nil {
		return "", false, nil
	}

	class, isCtrScoped, err := cpuClassPreference(ctr)
	if err != nil {
		return "", false, err
	}

	if class == "" {
		return "", false, nil
	}

	if !p.cpuClasses.IsKnownClass(class) {
		return "", false, fmt.Errorf("unknown CPU class %q", class)
	}

	return class, isCtrScoped, nil
}

func (p *policy) resetCpuClass(subject string, cpus cpuset.CPUSet) {
	if p.cpuClasses == nil {
		return
	}
	if opt.SharedPoolCpuClass == "" {
		return
	}
	if err := p.cpuClasses.UseClass(opt.SharedPoolCpuClass, cpus); err != nil {
		log.Errorf("%s: failed to reset CPU class for %s: %v", subject, cpus, err)
	}
}

func (p *policy) commitCpuClasses(subject string) {
	if p.cpuClasses == nil {
		return
	}
	if err := p.cpuClasses.Commit(); err != nil {
		log.Errorf("%s: failed to commit CPU class changes: %v", subject, err)
	}
}
