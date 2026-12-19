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

package main

// The node-reboot VM action reboots vm0 or vm1 (A41-A44). It is a guest
// reboot or a qemu restart. After the boot, kubelet prepares again a claim
// that was prepared in the earlier boot (A42, A43). The new boot releases
// the leases of the earlier boot and deletes their companions.
//
// The step is synchronous. The executor returns when the VM runs its new
// boot and the driver is ready (A15). The pods come back later, when
// kubelet has retried, so the settle that must come next waits for them.
// Only synchronous steps (write, read and so on, on pods elsewhere) may
// come between the reboot and that settle. The window belongs to the
// reboot alone.
//
// What the boot does to the model:
//   - Every pod on the VM keeps its UID and the allocations of its claims.
//     The container of a Running pod restarts once (+1). A pod without a
//     claim may restart once more (Slack 1, adopted). Its container does
//     not wait for the driver, so the first kubelet of the boot may have
//     created it before it was stopped (kubelet started twice in the
//     boot, A43). The driver pod gets +1 and Slack 1 too.
//   - The decoder stacks of the VM are empty at the boot. Kubelet prepares
//     every claim again in an order that the model does not know. The
//     first Prepares fail before the driver registers, and then kubelet
//     backs off. The window plays the prepares in slot order, with no hole
//     in the stacks and every prepare succeeding. A stack with two or more
//     regions is marked Reorder, and the oracle adopts the observed order
//     (the adoption of A9). Off-line nothing adopts the order, so the
//     generator creates a node-reboot there only when no stack of the VM
//     gets two regions.
//   - A Blocked pod is prepared then (no hole). It is Running and has no
//     restart because it had no container. A refused pod stays Refused,
//     because the content of a persistent device survives and the refusal
//     of A25 stands.
//   - The leases of the VM are released, because their fds, binds and
//     lent memory went away with the boot. The broker of the new boot
//     drops them at its start, and its first reconcile deletes their
//     companions. A waiter for what they held gets it. After the boot, a
//     Prepare of a companion's claim fails before it touches a device
//     (OnLending: no such lease, A42), so it makes no region.
//   - Volatile dax content is the token or zeros until a write or a read
//     (Token.OrZero). The ldax slices are new (zeros). The numa memory is
//     online again with unknown bytes. Persistent content stays.
//   - F of the VM holds the numa nodes of the claims that are prepared in
//     the new boot, because the driver starts with none prepared. The
//     lsteer containers are steered, because they are created after the
//     driver is up. No container is loose.
//   - Attachments stay the same after a guest reboot. A qemu restart
//     drops them in the pool servers, and the controllers attach them
//     again (A44) to the same set at the settle. The executor attaches the
//     local memdev again (A42).
//   - The armed driver-kill-at watcher of the driver is disarmed (A42).
//     The boot ID must change (A44).
//
// The generator creates a node-reboot (see rebootOK) only when three things
// hold. The window is empty, so a settle came last. No armed watcher of the
// VM may have fired (A31, A32). Every pool controller runs with its slices.
// The generator also requires that no pod that is or may be on the VM waits
// for either of two things. One is a retry or a promotion that comes at an
// unknown time (Unblocking, Stalled). The other is an attach (Attaching,
// Either, Unsched). Whether that wait ended before the boot decides if the
// container restarts. Pods that are being deleted or started exist only in
// a window. Pending pods are not bound, so the boot does not touch them.

// rebootOK tells if the generator may create a node-reboot of VM v (see
// above).
func (s *State) rebootOK(v VM) bool {
	if s.cfg.Reboot == RebootNone || !rebootVM(v) || s.Unsettled != 0 || s.killAtMayHaveFired(v) || s.Drv[v].Killed {
		return false
	}
	for p := range s.Ctrl {
		if !s.Ctrl[p].Up || s.Ctrl[p].ResourceSlices != SlicesPresent {
			return false
		}
	}
	for i := range s.Slots {
		if !s.mayLandOn(i, v) {
			continue
		}
		switch s.Slots[i].Phase {
		case Absent, Running, Pending, Blocked, Refused:
		default:
			return false
		}
	}
	return true
}

// nodeReboot applies a node-reboot of VM v to the state (see above).
func (n *State) nodeReboot(v VM) {
	d := &n.Drv[v]
	d.KillAt, d.KillAtAt, d.KillMay, d.KillSlack = 0, 0, false, false // A42
	d.Restarts = inc8(d.Restarts)
	d.Inc++
	d.Slack = inc8(d.Slack)
	d.Creating = false
	d.Rebooted = true
	d.Reboots = inc8(d.Reboots)
	if d.BootBefore == "" {
		d.BootBefore = d.Boot
	}
	d.Boot = ""
	for b := Bridge(0); b < nBridges; b++ {
		n.Stacks[stackIndex(v, b)] = Stack{}
	}
	var released []int
	for i := range n.Slots {
		ss, sl := &n.Slots[i], n.slot(i)
		if sl.Kind.leaseKind() && sl.VM == v && ss.Lease != LeaseNone {
			ss.Lease, ss.LeaseOpen = LeaseReleasing, false
			released = append(released, i)
		}
		if ss.Node != v {
			continue
		}
		// The new containers hold nothing and are not loose.
		ss.Hold, ss.Loose, ss.CompLoose = false, false, false
		switch ss.Phase {
		case Running:
			ss.Phase = Restarting
			ss.Restarts = inc8(ss.Restarts)
			if !sl.Kind.claimed() {
				ss.Slack = inc8(ss.Slack)
			}
		case Blocked:
			if ss.Refuse {
				// Its retry is refused, because no hole is in the way.
				ss.Phase = Refused
				continue
			}
		default:
			continue
		}
		n.prepareEvent(i, -1)
		if sl.Kind == KLSteer {
			// The model is strict here on purpose. The container is
			// created after its Prepare, which comes after the new
			// driver registered. A driver that serves a Prepare before
			// its NRI plugin is up leaves the container unsteered. This
			// is the race of the driver after a boot (A43). A run with
			// such a driver fails here, as intended. SteerAny would
			// hide the race.
			ss.Steer = SteerOn
		}
		switch {
		case sl.Kind == KLDax:
			n.setSlotData(i, tokZero)
		case sl.Kind == KXNUMA || sl.Kind == KDNUMA:
			n.Data[sl.Dev] = tokUnknown
		case sl.Kind.dax() && ss.Phase == Restarting:
			n.Data[sl.Dev] = orZero(n.Data[sl.Dev])
		}
	}
	for _, i := range released {
		r := localRes(v)
		if n.slot(i).Kind == KPlse {
			r = Res(cPmem0)
		}
		n.promote(r, -1, false)
	}
	var def uint8
	if n.Fence == FenceAM {
		for i := range n.Slots {
			ss, sl := &n.Slots[i], n.slot(i)
			if ss.Node != v || !sl.Kind.numa() || (ss.Phase != Restarting && ss.Phase != Blocked) {
				continue
			}
			for _, node := range sl.numaNodes(n.cfg) {
				def |= n.fenceBit(node)
			}
		}
	}
	d.F, d.FMaybe = def, 0
	for b := Bridge(0); b < nBridges; b++ {
		if si := stackIndex(v, b); len(n.windowKeys(si)) > 1 {
			n.Reorder |= 1 << uint(si)
		}
	}
}

// windowKeys returns the regions that the prepares of the window make on
// stack si, in issue order. The probe of a refused claim makes none.
func (s *State) windowKeys(si int) []RKey {
	var keys []RKey
	for _, e := range s.Ev {
		if int(e.Stack) == si && e.Kind == evPrepare && !e.Probe && !containsKey(keys, e.Key) {
			keys = append(keys, e.Key)
		}
	}
	return keys
}

// rebooted tells if a node-reboot of the VM of stack si happened in this
// window. The stack was empty at the boot and nothing was prepared on it.
func (s *State) rebooted(si int) bool { return s.Drv[stackVM(si)].Rebooted && s.Unsettled > 0 }

// inc8 increments a counter up to 255.
func inc8(x uint8) uint8 {
	if x < 255 {
		return x + 1
	}
	return x
}
