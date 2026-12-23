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

package containers

import (
	"fmt"
	"maps"

	"github.com/containerd/nri/pkg/api"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"
)

// The cpuset.mems of the containers that the plugin does not steer. The
// plugin computes it in one place (wantMems) and writes it in one place
// (applyMems), under the update token.
//
// A fenced container (FENCED) has cpuset.mems = wantMems: its own nodes
// without the fenced nodes, the CXL numa nodes of its allocation results and
// the nodes lent to it. CreateContainer gives a new container wantMems as an
// adjustment when that differs from its spec. A fence pass and a lend update
// the container when wantMems differs from its cgroup (from its spec before
// its task exists).
//
// A container that is neither fenced nor steered (UNFENCED, fencing none)
// keeps the cpuset.mems that the runtime gave it. If that is empty, which is
// the usual case, the container has the memory nodes of its parent: every
// node with memory, including nodes whose memory goes online later. A lend
// or a revoke then only records the leases of the node. An update with an
// empty cpuset.mems changes nothing, so the container would not inherit any
// more, and a revoke would take a node off that still has memory.
//
// A container with a cpuset.mems of its own gets its base plus the lent
// nodes, and never fewer than the claimed nodes that it had before any lend.
// The runtime sets such a cpuset.mems, for example for the kubelet memory
// manager. A plugin with fencing allowed-mems sets it before a switch to
// none, and the container keeps it until it is created again. The plugin
// does not send an update that the cgroup and the spec have already, because
// a later update of the container resources writes the cpuset.mems of the
// spec to the cgroup.
//
// Updates before the start: containerd applies an NRI update to the cgroup
// only for a container that it has marked started. It does that after the
// task start, right before PostStartContainer. For a container that it has
// created but not marked started, it changes only the spec. The spec reaches
// the cgroup only if the task is created after the update, and the task is
// created before the StartContainer event. For a container that is not in
// its store yet (during CreateContainer), it skips the update. It reports
// both cases as applied. So the OnContainerStarted callbacks and the repair
// pass of a started container run from PostStartContainer. Lends and passes
// compare with the cpuset.mems of the cgroup of a container whose task
// exists (curMems) and update again when it differs.
//
// One case is not covered. A revoke for a container that is not fenced,
// between its StartContainer and its PostStartContainer, reaches only its
// spec, and its cgroup keeps the node. With fencing none the plugin keeps no
// container off a node, and offlining migrates the pages of the node
// whatever cpuset.mems says.

// wantMems returns the cpuset.mems that the plugin gives a container, its
// base nodes, and false when the plugin gives it no cpuset.mems. It returns
// an error when the own nodes of a fenced container are unknown.
//
// For a fenced container the base is its own nodes without the fenced nodes
// and the changed node, and the cpuset.mems is the base plus the claimed and
// the lent nodes. The own nodes are the cpuset.mems of the spec, or the
// nodes with memory (mem) when the spec has none. With fencing none and a
// cpuset.mems of its own, the base is the own nodes without the changed node
// plus the claimed nodes that the container had before any lend, and the
// cpuset.mems is the base plus the lent nodes. With fencing none and an
// empty cpuset.mems, the container inherits the nodes of its parent and an
// update would pin it, so the plugin gives it none. A steered container gets
// none either.
//   - fenced: the fenced nodes
//   - changed: the node of a lend change, -1 for none
//   - lent: the nodes lent to it
func wantMems(c *Container, fenced cpuset.CPUSet, changed int, lent cpuset.CPUSet, mem *memNodes) (cpuset.CPUSet, cpuset.CPUSet, bool, error) {
	without := cpuset.New()
	if changed >= 0 {
		without = cpuset.New(changed)
	}
	switch {
	case c.Management == ManagementFenced:
		own, err := ownMems(c, mem)
		if err != nil {
			return cpuset.New(), cpuset.New(), false, err
		}
		base := own.Difference(fenced).Difference(without)
		return base.Union(c.Claimed, lent), base, true, nil
	case c.Management == ManagementUnfenced && curMems(c) != "":
		base := c.Base.Difference(without).Union(c.OwnClaimed)
		return base.Union(lent), base, true, nil
	case c.Management == ManagementUnfenced:
		return cpuset.New(), c.Base.Difference(without), false, nil
	}
	return cpuset.New(), c.Base, false, nil
}

// ownMems returns the memory nodes a container has of its own: the
// cpuset.mems of its spec, or the nodes with memory (mem) when the spec
// has none.
func ownMems(c *Container, mem *memNodes) (cpuset.CPUSet, error) {
	if c.SpecMems == "" {
		return mem.get()
	}
	own, err := cpuset.Parse(c.SpecMems)
	if err != nil {
		return cpuset.New(), fmt.Errorf("invalid cpuset.mems %q: %w", c.SpecMems, err)
	}
	return own, nil
}

// passMems returns wantMems of a fenced container for a fence pass and its
// creation, and an error if its own nodes are unknown or nothing is left.
func passMems(c *Container, fenced cpuset.CPUSet, mem *memNodes) (cpuset.CPUSet, error) {
	want, _, _, err := wantMems(c, fenced, -1, c.Lends.nodes(), mem)
	if err == nil && want.IsEmpty() {
		own, _ := ownMems(c, mem)
		err = fmt.Errorf("no memory nodes left of %s without the fenced NUMA nodes %s", own, fenced)
	}
	return want, err
}

// fenceCreated returns the cpuset.mems that a new container gets, "" if its
// spec's value stays, and the fenced nodes. It records the value as the
// cpuset.mems of the spec. Called with mu held.
func (p *Plugin) fenceCreated(c *Container) (string, cpuset.CPUSet) {
	fenced := p.fenced
	if c.Management != ManagementFenced || fenced.IsEmpty() {
		return "", fenced
	}
	want, err := passMems(c, fenced, p.memNodes())
	if err != nil {
		klog.Warningf("NRI CreateContainer: ctr=%s: cpuset.mems left as it is: %v", c.name(), err)
		return "", fenced
	}
	if sameMems(want, c.SpecMems) {
		return "", fenced
	}
	c.SpecMems = want.String()
	return c.SpecMems, fenced
}

// memsDiffer returns the cpuset.mems of a container (curMems) and whether
// that value or the cpuset.mems of its spec differs from want. The spec
// counts too, because a later update of the container resources writes the
// value of the spec to the cgroup. It logs the case where the cgroup lacks
// an update that the plugin has recorded.
func memsDiffer(c *Container, want cpuset.CPUSet, prefix string) (string, bool) {
	cur := curMems(c)
	if sameMems(want, cur) {
		return cur, !sameMems(want, c.SpecMems)
	}
	if sameMems(want, c.SpecMems) {
		klog.Infof("%s: ctr=%s id=%s: the cpuset.mems of its cgroup is %q, not %s as updated, updating again",
			prefix, c.name(), c.ID, cur, c.SpecMems)
	}
	return cur, true
}

// applyMems sets the cpuset.mems of containers with one NRI
// UpdateContainers and returns the error of each container whose update
// failed. If the call fails, applyMems sends each update again alone to
// find out which updates failed. Called with the update token held and mu
// not held.
func applyMems(s Stub, mems map[string]string, order []string) map[string]error {
	updates := make([]*api.ContainerUpdate, 0, len(order))
	for _, id := range order {
		u := &api.ContainerUpdate{ContainerId: id}
		u.SetLinuxCPUSetMems(mems[id])
		updates = append(updates, u)
	}
	failed := map[string]error{}
	notUpdated, err := s.UpdateContainers(updates)
	if err != nil && len(order) > 1 {
		// The runtime applies the other updates when one fails, and it
		// returns the failed ones with an error. ttrpc drops a response
		// that comes with an error, so the plugin gets only the error.
		for _, id := range order {
			maps.Copy(failed, applyMems(s, mems, []string{id}))
		}
		return failed
	}
	for _, id := range order {
		if err != nil {
			failed[id] = fmt.Errorf("NRI UpdateContainers(cpuset.mems=%s): %w", mems[id], err)
		}
	}
	for _, u := range notUpdated {
		if id := u.GetContainerId(); err == nil && mems[id] != "" {
			failed[id] = fmt.Errorf("NRI UpdateContainers(cpuset.mems=%s): update failed in the runtime", mems[id])
		}
	}
	return failed
}

// memsContain tells whether the cpuset.mems mems has the nodes.
func memsContain(mems string, nodes cpuset.CPUSet) bool {
	set, err := cpuset.Parse(mems)
	return err == nil && nodes.IsSubsetOf(set)
}

// sameMems tells whether cpuset.mems has the nodes of want.
func sameMems(want cpuset.CPUSet, mems string) bool {
	set, err := cpuset.Parse(mems)
	return err == nil && sameSet(want, set)
}

// sameSet compares sets by content (CPUSet.Equals tells a zero set from an
// empty one).
func sameSet(a, b cpuset.CPUSet) bool {
	return a.IsSubsetOf(b) && b.IsSubsetOf(a)
}
