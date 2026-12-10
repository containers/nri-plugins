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
	"slices"
	"strconv"

	"github.com/containers/nri-plugins/pkg/irq"
	"github.com/containers/nri-plugins/pkg/topology"
	"github.com/containers/nri-plugins/pkg/utils/cpuset"
	"sigs.k8s.io/yaml"
)

type IrqAffinity struct {
	Claim   []string `json:"claim,omitempty"`
	Devices []string `json:"devices,omitempty"`
	Mask    []string `json:"mask,omitempty"`
	Mode    IrqMode  `json:"mode,omitempty"`
}

type IrqMode string

const (
	// IrqAffinityModeDefault is the default IRQ affinity mode.
	IrqClaimFirst  IrqMode = "claim-first"
	IrqMaskFirst   IrqMode = "mask-first"
	IrqModeDefault IrqMode = IrqMaskFirst
)

func parseIrqAffinity(raw []byte) (*IrqAffinity, error) {
	parsed := &IrqAffinity{}
	if err := yaml.Unmarshal(raw, parsed); err != nil {
		return nil, fmt.Errorf("invalid IRQ affinity %q: %w", string(raw), err)
	}
	if err := parsed.validate(); err != nil {
		return nil, err
	}

	return parsed, nil
}

// validate sets the default mode for an empty mode. It returns an error for
// an unknown mode or a pattern that matches an IRQ we may not control.
func (a *IrqAffinity) validate() error {
	switch a.Mode {
	case "":
		a.Mode = IrqModeDefault
	case IrqClaimFirst, IrqMaskFirst:
	default:
		return fmt.Errorf("invalid IRQ affinity mode %q (valid modes: %v)", a.Mode,
			[]IrqMode{IrqMaskFirst, IrqClaimFirst})
	}

	_, err := irq.ValidateReferencedInterrupts(append(append([]string{}, a.Claim...), a.Mask...))
	return err
}

// sameIrqAffinity reports whether two IRQ affinities are the same. Two nil
// affinities are the same.
func sameIrqAffinity(a, b *IrqAffinity) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Mode == b.Mode && slices.Equal(a.Claim, b.Claim) && slices.Equal(a.Mask, b.Mask)
}

func addIrqAffinityForHints(a *IrqAffinity, hints topology.Hints) error {
	if len(hints) == 0 || a == nil || len(a.Devices) == 0 {
		return nil
	}

	if err := irq.ValidateAllowedPatterns(a.Devices); err != nil {
		return fmt.Errorf("invalid IRQ affinity devices pattern: %w", err)
	}

	for source, h := range hints {
		for _, num := range h.IRQs {
			irq, err := irq.Interrupt(num)
			switch {
			case err != nil:
				log.Errorf("irq: skipping %s-hinted IRQ %d: %v", source, num, err)
				continue
			case !irq.IsAllowed():
				log.Warnf("irq: skipping denied %s-hinted IRQ %d", source, num)
				continue
			}

			matched := false
			for _, p := range a.Devices {
				if irq.Match(p) {
					matched = true
					break
				}
			}
			if !matched {
				log.Debugf("irq: skipping unmatched %s-hinted IRQ %d (%q)",
					source, num, irq.Description())
				continue
			}

			log.Infof("irq: claim matching %s-hinted IRQ %d (%q)",
				source, num, irq.Description())
			a.Claim = append(a.Claim, strconv.Itoa(irq.Num()))
		}
	}

	return nil
}

// irqUser is a container or a DRA claim result with an IRQ affinity, and the
// CPUs the affinity applies to.
type irqUser struct {
	name string
	irqs *IrqAffinity
	cpus cpuset.CPUSet
}

// irqUsers returns the containers and the DRA claim results that have an IRQ
// affinity and CPUs for it.
func (p *policy) irqUsers() []irqUser {
	var users []irqUser
	for _, g := range p.allocations.grants {
		if irqs := g.IrqAffinity(); irqs != nil && !g.ExclusiveCPUs().IsEmpty() {
			users = append(users, irqUser{g.GetContainer().PrettyName(), irqs, g.ExclusiveCPUs()})
		}
	}
	for uid, c := range p.allocations.claims {
		for i, irqs := range c.irqs {
			if irqs != nil && i < len(c.results) && !c.results[i].IsEmpty() {
				users = append(users, irqUser{fmt.Sprintf("DRA claim %s result %d", uid, i), irqs, c.results[i]})
			}
		}
	}
	return users
}

// irqCpus returns the CPUs of users that pre-mask, claim and mask the IRQ.
func irqCpus(hwIrq *irq.Irq, users []irqUser) (preMask, claim, mask cpuset.CPUSet) {
	preMask, claim, mask = cpuset.New(), cpuset.New(), cpuset.New()
	for _, u := range users {
		for _, c := range u.irqs.Claim {
			if !hwIrq.Match(c) {
				continue
			}
			claim = claim.Union(u.cpus)
			log.Debugf("irq: %s claims %s", u.name, hwIrq.String())
		}
		for _, m := range u.irqs.Mask {
			if !hwIrq.Match(m) {
				continue
			}
			if u.irqs.Mode == IrqClaimFirst {
				preMask = preMask.Union(u.cpus)
				log.Debugf("irq: %s pre-masks %s", u.name, hwIrq.String())
			} else {
				mask = mask.Union(u.cpus)
				log.Debugf("irq: %s masks %s", u.name, hwIrq.String())
			}
		}
	}

	return preMask, claim, mask
}

func (p *policy) applyIrqAffinity(user string) {
	if applied, current := p.irqCnt, p.allocations.irqState(); applied != current {
		log.Debugf("%s: updating active IRQ affinity (applied: %d, current: %d)",
			user, applied, current)
	} else {
		log.Debugf("%s: no change in active IRQ affinity, skipping update...", user)
		return
	}

	hwIrqs, err := irq.Interrupts()
	if err != nil {
		log.Errorf("failed to read HW interrupts: %v", err)
		return
	}

	users := p.irqUsers()
	for _, hwIrq := range hwIrqs {
		current, err := hwIrq.AffinityCpus()
		if err != nil {
			log.Errorf("%s: failed to read affinity: %v", hwIrq.String(), err)
			continue
		}

		preMask, claim, mask := irqCpus(hwIrq, users)

		if both := claim.Intersection(mask); !both.IsEmpty() {
			log.Warnf("%s: both claimed and masked for cpus %s, will give claims priority",
				hwIrq.String(), both.String())
			mask = mask.Difference(both)
		}

		cpus := p.allowed.Difference(preMask)
		if !claim.IsEmpty() {
			cpus = cpus.Intersection(claim)
		}
		if !mask.IsEmpty() {
			cpus = cpus.Difference(mask)
		}

		if cpus.Equals(current) {
			continue
		}

		if err := hwIrq.SetAffinityCpus(cpus); err != nil {
			log.Errorf("%s: failed to set affinity to cpus %s (for %s): %v",
				hwIrq.String(), cpus.String(), user, err)
		}
	}

	p.irqCnt = p.allocations.irqState()
}
