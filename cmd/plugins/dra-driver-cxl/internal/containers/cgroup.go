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
	"os"
	"path/filepath"
	"strings"

	"github.com/containerd/nri/pkg/api"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"
)

// Helpers for the cgroup v2 directories of containers and for the cgroup
// files that the plugin reads.

// procDir is the proc filesystem root (a variable for tests).
var procDir = "/proc"

// cgroupRoot is the cgroup v2 mount point (a variable for tests).
var cgroupRoot = "/sys/fs/cgroup"

// resolveContainerCgroupDir returns the cgroup v2 directory of a container.
// It reads the cgroup of the init process from /proc/<pid>/cgroup and takes
// the container's own cgroup from it (containerCgroupDir). This is more
// reliable than the CgroupsPath of NRI, which may use the systemd slice
// notation.
func resolveContainerCgroupDir(ctr *api.Container) (string, error) {
	pid := ctr.GetPid()
	if pid == 0 {
		return "", fmt.Errorf("container PID is 0, cannot resolve cgroup")
	}
	path := filepath.Join(procDir, fmt.Sprint(pid), "cgroup")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read %s: %w", path, err)
	}
	rel, ok := cgroupV2Path(data)
	if !ok {
		return "", fmt.Errorf("no cgroup v2 entry found in %s (content: %q)", path, string(data))
	}
	dir := containerCgroupDir(filepath.Join(cgroupRoot, rel), ctr.GetId())
	klog.V(5).Infof("container %s: cgroup %s (pid %d, /proc cgroup path %q)", ctr.GetId(), dir, pid, rel)
	return dir, nil
}

// pidCgroupDir returns the absolute cgroup v2 directory of a process.
func pidCgroupDir(pid int) (string, error) {
	path := filepath.Join(procDir, fmt.Sprint(pid), "cgroup")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	rel, ok := cgroupV2Path(data)
	if !ok {
		return "", fmt.Errorf("no cgroup v2 entry in %s", path)
	}
	return filepath.Join(cgroupRoot, rel), nil
}

// cgroupV2Path returns the path of the cgroup v2 line "0::<path>" of the
// content of /proc/<pid>/cgroup.
func cgroupV2Path(data []byte) (string, bool) {
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if rel, ok := strings.CutPrefix(line, "0::"); ok {
			return rel, true
		}
	}
	return "", false
}

// containerCgroupDir returns the cgroup directory of the container id, given
// the cgroup directory dir of its init process. It is the nearest of dir and
// its ancestors under the cgroup root whose name has the id, or dir if none
// has. The runtimes put the id in the name of a container cgroup
// (cri-containerd-<id>.scope, crio-<id>.scope, or <id> with the cgroupfs
// driver).
//
// The init process is in the container's cgroup at StartContainer (runc
// init). At a Synchronize it may be in a child cgroup, because systemd in
// the container moves itself to init.scope and nested runtimes delegate. The
// runtime updates the container's cgroup, and the cpuset.mems of the child
// stays empty.
func containerCgroupDir(dir, id string) string {
	if id == "" {
		return dir
	}
	root := filepath.Clean(cgroupRoot)
	for d := filepath.Clean(dir); strings.HasPrefix(d, root+"/"); d = filepath.Dir(d) {
		if strings.Contains(filepath.Base(d), id) {
			return d
		}
	}
	return dir
}

// inCgroup tells whether the cgroup directory dir of a process is in the
// cgroup of container c: the container's cgroup directory or one below it.
// While the container's cgroup is not resolved, a directory that has the
// container ID in its name counts too, because the runtimes name the scope
// after the ID.
func inCgroup(c *Container, dir string) bool {
	if c.CgroupDir != "" {
		return dir == c.CgroupDir || strings.HasPrefix(dir, c.CgroupDir+"/")
	}
	return c.ID != "" && strings.Contains(dir, c.ID)
}

// curMems returns the cpuset.mems of a container. Once its task exists, that
// is the value in its cgroup, because an update before the start may have
// reached only its spec. Before that, it is the value in its spec as the
// plugin knows it.
func curMems(c *Container) string {
	if c.started() && c.CgroupDir != "" {
		if data, err := os.ReadFile(filepath.Join(c.CgroupDir, "cpuset.mems")); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return c.SpecMems
}

// ownClaimed returns the claimed nodes that the cpuset.mems of a container
// (curMems) has before any lend reaches it. After a plugin restart, a
// claimed node that a lend of the previous plugin added counts as the
// container's own. Synchronize cannot tell the two apart, and keeping a
// claimed node is safer than taking it away.
func ownClaimed(c *Container) cpuset.CPUSet {
	if set, err := cpuset.Parse(curMems(c)); err == nil {
		return c.Claimed.Intersection(set)
	}
	return cpuset.New()
}

// baseMems returns the memory nodes that a container has of its own: its
// cpuset.mems.effective, or the cpuset.mems of its spec if that is
// unreadable. It leaves out the nodes that the plugin lent to any container.
// Otherwise an unconstrained container that starts while a lent CXL node is
// online would count that node as its own. Called with mu held.
func (p *Plugin) baseMems(c *Container, ctr *api.Container) cpuset.CPUSet {
	var mems string
	if c.CgroupDir != "" {
		if data, err := os.ReadFile(filepath.Join(c.CgroupDir, "cpuset.mems.effective")); err == nil {
			mems = strings.TrimSpace(string(data))
		} else {
			klog.V(3).Infof("NRI lend: ctr=%s: %v", c.name(), err)
		}
	}
	if mems == "" {
		mems = specMems(ctr)
	}
	set, err := cpuset.Parse(mems)
	if err != nil {
		klog.Warningf("NRI lend: ctr=%s: invalid memory nodes %q: %v", c.name(), mems, err)
		return cpuset.New()
	}
	all := cpuset.New()
	for _, o := range p.ctrs {
		all = all.Union(o.Lends.nodes())
	}
	return set.Difference(all)
}

// cgroupLacks returns the nodes that the cpuset.mems of the cgroup dir
// lacks. If its cpuset.mems is empty, it uses cpuset.mems.effective, which
// has the nodes of the parent. It returns none when the cgroup cannot be
// read.
func cgroupLacks(dir string, nodes cpuset.CPUSet) cpuset.CPUSet {
	if dir == "" || nodes.IsEmpty() {
		return cpuset.New()
	}
	for _, file := range []string{"cpuset.mems", "cpuset.mems.effective"} {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return cpuset.New()
		}
		if s := strings.TrimSpace(string(data)); s != "" {
			set, err := cpuset.Parse(s)
			if err != nil {
				return cpuset.New()
			}
			return nodes.Difference(set)
		}
	}
	return cpuset.New()
}

// cgroupMemsContain tells whether cpuset.mems of a cgroup contains node.
func cgroupMemsContain(dir string, node int) bool {
	if dir == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(dir, "cpuset.mems"))
	if err != nil {
		return false
	}
	set, err := cpuset.Parse(strings.TrimSpace(string(data)))
	return err == nil && set.Contains(node)
}

// memNodes reads the NUMA nodes with memory from a sysfs file, once.
type memNodes struct {
	path  string
	read  bool
	nodes cpuset.CPUSet
	err   error
}

// get returns the NUMA nodes with memory.
func (m *memNodes) get() (cpuset.CPUSet, error) {
	if !m.read {
		m.read = true
		data, err := os.ReadFile(m.path)
		if err == nil {
			m.nodes, err = cpuset.Parse(strings.TrimSpace(string(data)))
		}
		if err == nil && m.nodes.IsEmpty() {
			err = fmt.Errorf("no NUMA nodes with memory in %s", m.path)
		}
		if err != nil {
			m.err = fmt.Errorf("nodes with memory: %w", err)
		}
	}
	return m.nodes, m.err
}

// memNodes returns the reader of the NUMA nodes with memory.
func (p *Plugin) memNodes() *memNodes {
	return &memNodes{path: p.hasMemory}
}
