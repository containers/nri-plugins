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

// Package steering steers the memory allocations of a cgroup v2
// across NUMA nodes along a Plan.
//
// A Plan is a sequence of waypoints, each giving a target memory
// usage per node. Plan.NextStep tells on which nodes the next
// allocations should land and how many bytes may be allocated before
// the route is re-evaluated. NewPlan builds a Plan that consumes DRAM
// and CXL quotas in the order of a Policy.
//
// A Manager applies the steps to a cgroup with two mechanisms. The
// nodes of every step are added to cpuset.mems of the cgroup, which
// confines all allocations of the cgroup to the nodes used so far.
// After the first write nodes are only added, so memory is not
// migrated. When none of the allowed nodes has normal (non-movable)
// memory, for instance a CXL node whose memory is onlined movable, the
// nearest node with normal memory is allowed too: unmovable user
// allocations (pipe buffers, for instance) obey cpuset.mems but cannot
// use movable memory, and fail with ENOMEM without such a node. The
// nodes of the step are set as the memory policy of the processes of
// the cgroup and of the cgroups below it with mpolinject. The step size
// is enforced with memory.high through a notifier: the kernel throttles
// the cgroup when the step has been allocated, the manager computes the
// next step, updates the policy and raises memory.high again. The manager
// also wakes periodically. Then it sets the memory policy of the step on
// the processes that have appeared since, such as exec processes. Past the
// last waypoint memory.high is max, and the manager also reads the usage at
// every wake until it is below the last waypoint again.
package steering

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
	"k8s.io/utils/cpuset"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/mpolinject"
)

// waitTimeout is the interval at which the lower memory bound and the new
// processes are checked when no memory.high event arrives, and the plan
// when no bound is set (a variable for tests).
var waitTimeout = time.Second

// errRefused is the error of a step whose memory policy a process
// refuses: the steering ends.
var errRefused = errors.New("memory policy refused")

// maxPolicyAttempts is the number of attempts to set the memory policy
// of a process, after which the manager gives up on the process until
// the nodes of the policy change.
const maxPolicyAttempts = 3

// ErrNotReleased is wrapped by the error of Start when memory.high could not
// be set to max after the start failed. The cgroup may stay throttled.
var ErrNotReleased = errors.New("memory.high not released")

// numaUsageCategories are the memory.numa_stat categories that count
// as usage steered by the plan.
var numaUsageCategories = []string{"anon", "shmem"}

// setMemoryPolicy sets the memory policy of the threads of processes (a
// variable for tests).
var setMemoryPolicy = mpolinject.SetMemoryPolicy

// Manager steers the memory allocations of one cgroup along a plan.
type Manager struct {
	cgroupPath string
	sysRoot    string
	name       string
	plan       *Plan
	notifier   *notifier
	// permitted are the nodes that cpuset.mems may have.
	permitted cpuset.CPUSet
	// allowed are the nodes written to cpuset.mems so far.
	allowed map[int]bool
	// written: cpuset.mems has been written.
	written bool
	// mems is the cpuset.mems of the cgroup before Start.
	mems string
	// unbounded: the last step set no memory.high bound (past the last
	// waypoint, or nothing to steer).
	unbounded bool
	// nodes are the nodes of the memory policy of the last step, which
	// the processes seen have.
	nodes []int
	seen  map[int]bool
	// starts are the start times of the processes of the last step. A
	// process whose start time changed is a new one with an old ID.
	starts map[int]uint64
	// attempts counts the failed attempts to set the memory policy of a
	// process that does not have it yet.
	attempts map[int]int
	// onEnd is called when the steering ends on a refused memory policy.
	onEnd func(error)
	// stop is closed by Stop, done is closed when the steering
	// goroutine has exited.
	stop     chan struct{}
	done     chan struct{}
	started  bool
	stopOnce sync.Once
	// releaseErr is the error of the release of memory.high at the end of
	// the steering, nil when memory.high is max or the cgroup is gone. It is
	// written before done is closed.
	releaseErr error
}

// Option configures a Manager.
type Option func(*Manager)

// WithName sets the name of the manager in log messages. The default
// is the base name of the cgroup path.
func WithName(name string) Option {
	return func(m *Manager) {
		m.name = name
	}
}

// WithOnEnd sets the function that is called once when the steering ends
// on a memory policy that a process refuses (EPERM, for instance by its
// seccomp profile), with the reason. memory.high is max by then,
// cpuset.mems is as the steering wrote it (see RestoreMems), and Stop
// returns at once.
func WithOnEnd(fn func(error)) Option {
	return func(m *Manager) {
		m.onEnd = fn
	}
}

// WithSysRoot sets the root of the sysfs where the NUMA nodes are
// found. The default is /sys.
func WithSysRoot(root string) Option {
	return func(m *Manager) {
		m.sysRoot = root
	}
}

// New returns a Manager for the cgroup and the plan. Nothing is
// written to the cgroup before Start. The plan must not be modified
// after this call. It returns an error when memory policies cannot be
// set on this platform.
//   - permitted: the nodes that cpuset.mems may have, the nodes of the
//     plan among them
func New(cgroupPath string, plan *Plan, permitted cpuset.CPUSet, opts ...Option) (*Manager, error) {
	if !mpolinject.Supported {
		return nil, mpolinject.ErrUnsupported
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("invalid plan: %w", err)
	}
	if nodes := plan.Nodes(); !nodes.IsSubsetOf(permitted) {
		return nil, fmt.Errorf("plan nodes %s are not in the permitted nodes %s", nodes, permitted)
	}
	info, err := os.Stat(cgroupPath)
	if err != nil {
		return nil, fmt.Errorf("cgroup: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("cgroup %s is not a directory", cgroupPath)
	}
	m := &Manager{
		cgroupPath: cgroupPath,
		sysRoot:    "/sys",
		name:       filepath.Base(cgroupPath),
		plan:       plan,
		permitted:  permitted,
		allowed:    make(map[int]bool),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m, nil
}

// Start applies the first step of the plan to the cgroup and starts
// the goroutine that applies the following steps. It returns an error,
// with memory.high and cpuset.mems of the cgroup as they were, when
// memory.high of the cgroup is not max or the memory policy of its
// processes cannot be set. The memory policies that the first step has
// set stay, as in Stop: they prefer or interleave nodes without binding,
// cpuset.mems limits them, and the container is not steered after the
// error.
func (m *Manager) Start() error {
	if m.started {
		return errors.New("manager already started")
	}
	high, err := readTrim(filepath.Join(m.cgroupPath, "memory.high"))
	if err != nil {
		return err
	}
	if high != "max" {
		return fmt.Errorf("memory.high is %s, not max", high)
	}
	if m.mems, err = readTrim(filepath.Join(m.cgroupPath, "cpuset.mems")); err != nil {
		return err
	}
	// Permitted nodes that hold anon or file memory stay allowed: writing
	// cpuset.mems migrates the pages that the processes map off the other
	// nodes.
	held, err := numaUsage(m.cgroupPath, "anon", "file")
	if err != nil {
		return err
	}
	for node, bytes := range held {
		if bytes > 0 && m.permitted.Contains(node) {
			m.allowed[node] = true
		}
	}
	usage, err := numaUsage(m.cgroupPath, numaUsageCategories...)
	if err != nil {
		return err
	}

	m.notifier, err = newNotifier(m.cgroupPath)
	if err != nil {
		return err
	}
	klog.Infof("%s: start steering %s: %s", m.name, m.cgroupPath, m.plan)
	if err := m.step(usage, true); err != nil {
		if rerr := m.notifier.SetBounds(bounds{}); rerr != nil && !gone(rerr) {
			err = errors.Join(err, fmt.Errorf("%w: %w", ErrNotReleased, rerr))
		}
		_ = m.notifier.Close()
		m.notifier = nil
		if m.written {
			m.restoreMems()
		}
		return err
	}
	m.started = true
	go m.loop()
	return nil
}

// Stop stops steering, removes memory.high from the cgroup and waits
// for the steering goroutine to exit. cpuset.mems and the memory
// policies of the threads are left as they are. It returns the error of the
// removal of memory.high, which is nil when the cgroup is gone, so that the
// caller can keep its record of the steering. Every call returns the same
// error.
func (m *Manager) Stop() error {
	m.stopOnce.Do(func() {
		close(m.stop)
		if !m.started {
			return
		}
		if err := m.notifier.Interrupt(); err != nil {
			klog.Errorf("%s: interrupt failed: %v", m.name, err)
		}
		<-m.done
		m.closeNotifier()
	})
	return m.releaseErr
}

// gone tells whether an error of a cgroup file says that the cgroup is
// removed.
func gone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENODEV)
}

// loop applies a step whenever the memory usage of the cgroup
// crosses a bound, until Stop is called or the cgroup is removed. At the
// other wakes it gives the new processes the memory policy of the step.
func (m *Manager) loop() {
	var refused error
	defer func() {
		m.releaseErr = m.release()
		close(m.done)
		if refused != nil && m.onEnd != nil {
			m.onEnd(refused)
		}
	}()
	for {
		ev, err := m.notifier.Wait(waitTimeout)
		select {
		case <-m.stop:
			return
		default:
		}
		if errors.Is(err, errInterrupted) {
			continue
		}
		if gone(err) {
			klog.Infof("%s: cgroup %s is gone, stop steering", m.name, m.cgroupPath)
			return
		}
		if err != nil {
			klog.Errorf("%s: wait failed: %v", m.name, err)
			select {
			case <-m.stop:
				return
			case <-time.After(waitTimeout):
			}
			continue
		}
		if ev.crossing != noCrossing {
			klog.V(4).Infof("%s: %s bound crossed, memory.current=%d", m.name, ev.crossing, ev.memoryCurrent)
		}
		if ev.crossing == noCrossing && !m.unbounded {
			// The step goes on with its bounds. A process that has
			// appeared since, such as an exec process, gets its policy.
			var targets []int
			if targets, _, err = m.applyNodes(m.nodes, false); len(targets) > 0 {
				klog.V(4).Infof("%s: step goes on: nodes=%v set on processes %v", m.name, m.nodes, targets)
			}
		} else {
			var usage NodeMem
			usage, err = numaUsage(m.cgroupPath, numaUsageCategories...)
			if err == nil {
				err = m.step(usage, false)
			}
		}
		switch {
		case gone(err):
			klog.Infof("%s: cgroup %s is gone, stop steering", m.name, m.cgroupPath)
			return
		case errors.Is(err, errRefused):
			klog.Warningf("%s: %v: steering ends", m.name, err)
			refused = err
			return
		case err != nil:
			klog.Errorf("%s: step failed: %v", m.name, err)
		}
	}
}

// closeNotifier closes the notifier of the manager.
func (m *Manager) closeNotifier() {
	if err := m.notifier.Close(); err != nil {
		klog.Errorf("%s: closing notifier failed: %v", m.name, err)
	}
}

// release removes memory.high from the cgroup. It returns an error unless
// that worked or the cgroup is gone.
func (m *Manager) release() error {
	err := m.notifier.SetBounds(bounds{})
	switch {
	case gone(err):
		klog.V(4).Infof("%s: cgroup is gone, memory.high not removed", m.name)
		err = nil
	case err != nil:
		klog.Errorf("%s: removing memory.high failed: %v", m.name, err)
	}
	klog.Infof("%s: stopped steering %s", m.name, m.cgroupPath)
	return err
}

// Release removes memory.high from a cgroup that no manager steers any
// more, as Stop does: memory.high is set to max, cpuset.mems and the memory
// policies of the threads are left as they are. A manager whose process was
// killed leaves the cgroup throttled at the memory.high of its last step.
// Returns the memory.high that was replaced, "" when it was max already
// (nothing is written then). An error wrapping os.ErrNotExist tells that
// the cgroup has no memory.high (it is gone); the file is never created.
func Release(cgroupPath string) (string, error) {
	path := filepath.Join(cgroupPath, "memory.high")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	high := strings.TrimSpace(string(data))
	if high == "max" {
		return "", nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString("max\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("write memory.high: %w", err)
	}
	return high, nil
}

// step applies the next step of the plan for the usage: allows the
// step nodes in cpuset.mems, sets the memory policy of the threads
// in the cgroup and sets the memory bounds for the next step.
//   - first: the step of Start, which fails when a memory policy is
//     not set
func (m *Manager) step(usage NodeMem, first bool) error {
	step, err := m.plan.NextStep(usage)
	if err != nil {
		return err
	}
	if len(step.Nodes) == 0 {
		if m.unbounded && len(m.nodes) == 0 {
			return nil
		}
		klog.V(4).Infof("%s: step: usage=%s nothing to steer, memory.high max", m.name, usage)
		if err := m.notifier.SetBounds(bounds{}); err != nil {
			return err
		}
		m.unbounded, m.nodes, m.seen, m.attempts = true, nil, nil, nil
		return nil
	}

	targets, pids, err := m.applyNodes(step.Nodes, first)
	if err != nil {
		return err
	}

	if step.Past {
		// A step past the last waypoint that finds nothing to set only
		// reads the processes: memory.high is max already.
		if m.unbounded && len(targets) == 0 {
			return nil
		}
		if err := m.notifier.SetBounds(bounds{}); err != nil {
			return err
		}
		m.unbounded = true
		klog.Infof("%s: past the last waypoint: usage=%s nodes=%v procs=%d/%d cpuset.mems=%s, memory.high max",
			m.name, usage, step.Nodes, len(targets), len(pids), m.allowedNodes())
		return nil
	}
	// m.unbounded changes only after the bounds are set. Otherwise a failed
	// step after the last waypoint would leave memory.high at max, with no
	// crossing that starts the next step.
	current, err := memoryCurrent(m.cgroupPath)
	if err != nil {
		return fmt.Errorf("reading memory.current: %w", err)
	}
	b := bounds{Upper: current + step.Bytes}
	if current > step.Bytes {
		b.Lower = current - step.Bytes
	}
	if err := m.notifier.SetBounds(b); err != nil {
		return err
	}
	if m.unbounded {
		klog.Infof("%s: steering resumes: usage=%s", m.name, usage)
	}
	m.unbounded = false
	klog.V(4).Infof("%s: step: usage=%s nodes=%v bytes=%d procs=%d/%d cpuset.mems=%s lower=%d upper=%d",
		m.name, usage, step.Nodes, step.Bytes, len(targets), len(pids), m.allowedNodes(), b.Lower, b.Upper)
	return nil
}

// applyNodes allows the nodes in cpuset.mems of the cgroup and sets them as
// the memory policy of the processes that do not have it yet. It returns
// these processes (targets) and all processes of the cgroup.
//   - first: the step of Start, which fails when a memory policy is not
//     set
func (m *Manager) applyNodes(nodes []int, first bool) ([]int, []int, error) {
	if err := m.allowNodes(nodes); err != nil {
		return nil, nil, err
	}

	pids, err := procs(m.cgroupPath)
	if err != nil {
		return nil, nil, fmt.Errorf("reading processes: %w", err)
	}
	// The processes that have the policy of the step already are left
	// alone: setting a policy stops every thread of a process. A process
	// is seen only when its policy is set, or when setting it has failed
	// maxPolicyAttempts times.
	if !slices.Equal(nodes, m.nodes) || m.seen == nil {
		m.nodes, m.seen, m.attempts = nodes, make(map[int]bool), make(map[int]int)
	}
	m.forgetProcesses(pids)
	targets := slices.DeleteFunc(slices.Clone(pids), func(pid int) bool { return m.seen[pid] })
	if len(targets) > 0 {
		mode := unix.MPOL_PREFERRED
		if len(nodes) > 1 {
			mode = unix.MPOL_INTERLEAVE
		}
		err := setMemoryPolicy(targets, mode, nodes)
		m.recordPolicy(targets, err)
		switch {
		case err != nil && first:
			return nil, nil, fmt.Errorf("setting memory policy: %w", err)
		case errors.Is(err, unix.EPERM):
			return nil, nil, fmt.Errorf("%w: %w", errRefused, err)
		case err != nil:
			// The step sets its bounds even if some threads could not be
			// updated, otherwise the cgroup would stay throttled.
			klog.Warningf("%s: setting memory policy failed: %v", m.name, err)
		}
	}
	return targets, pids, nil
}

// recordPolicy marks the targets whose memory policy has been set as
// seen. A failed target is retried at the next wake, until
// maxPolicyAttempts attempts have failed.
func (m *Manager) recordPolicy(targets []int, err error) {
	failed := failedPIDs(targets, err)
	for _, pid := range targets {
		switch {
		case !failed[pid]:
			m.seen[pid] = true
			delete(m.attempts, pid)
		case m.attempts[pid]+1 >= maxPolicyAttempts:
			klog.Warningf("%s: giving up setting the memory policy of process %d after %d attempts", m.name, pid, maxPolicyAttempts)
			m.seen[pid] = true
			delete(m.attempts, pid)
		default:
			m.attempts[pid]++
		}
	}
}

// forgetProcesses drops the processes that are not in pids any more, and
// the processes whose start time changed since the last step, from the
// processes seen and from the failed attempts. A new process that has the
// ID of an old one has no policy yet.
func (m *Manager) forgetProcesses(pids []int) {
	starts := make(map[int]uint64, len(pids))
	for _, pid := range pids {
		starts[pid] = processStart(pid)
	}
	changed := func(pid int) bool {
		start, ok := starts[pid]
		return !ok || start != m.starts[pid]
	}
	for pid := range m.seen {
		if changed(pid) {
			delete(m.seen, pid)
		}
	}
	for pid := range m.attempts {
		if changed(pid) {
			delete(m.attempts, pid)
		}
	}
	m.starts = starts
}

// failedPIDs returns the targets that err, an error of setMemoryPolicy,
// names as failed ("pid N: ..." in a possibly joined error). All targets
// failed when err names none of them or something else.
func failedPIDs(targets []int, err error) map[int]bool {
	if err == nil {
		return nil
	}
	failed := make(map[int]bool)
	unknown := false
	var walk func(error)
	walk = func(e error) {
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, inner := range joined.Unwrap() {
				walk(inner)
			}
			return
		}
		var pid int
		if n, _ := fmt.Sscanf(e.Error(), "pid %d:", &pid); n == 1 && slices.Contains(targets, pid) {
			failed[pid] = true
		} else {
			unknown = true
		}
	}
	walk(err)
	if unknown || len(failed) == 0 {
		for _, pid := range targets {
			failed[pid] = true
		}
	}
	return failed
}

// allowNodes adds the nodes to cpuset.mems of the cgroup if they are
// not allowed yet. The first call writes cpuset.mems also when it adds no
// node. A later call writes it also when the cgroup has other nodes than
// the manager wrote. A resource update of the runtime changes the nodes,
// because it writes the cpuset.mems of the container spec to the cgroup.
// The kernel then remaps the interleave policies of the processes to the
// new nodes, so the step sets the memory policy of every process again.
//
// A failed write leaves cpuset.mems as it was (update_nodemask in the
// kernel changes nothing on an error), and allowed as it was, so that
// the next call writes the nodes again.
func (m *Manager) allowNodes(nodes []int) error {
	changed := m.written && m.memsChanged()
	before := maps.Clone(m.allowed)
	added := false
	for _, node := range nodes {
		if !m.allowed[node] {
			m.allowed[node] = true
			added = true
		}
	}
	// until the first write the cgroup inherits every node
	if !added && m.written && !changed {
		return nil
	}
	if node, ok := normalMemoryFallback(m.sysRoot, m.allowed, m.permitted, nodes[0]); ok {
		m.allowed[node] = true
		klog.Infof("%s: NUMA nodes %s have no normal (non-movable) memory, allowing NUMA node %d for unmovable allocations",
			m.name, m.allowedNodes().Difference(cpuset.New(node)), node)
	}
	mems := m.allowedNodes().String()
	if err := writeCpusetMems(filepath.Join(m.cgroupPath, "cpuset.mems"), []byte(mems+"\n")); err != nil {
		m.allowed = before
		return fmt.Errorf("write cpuset.mems %q: %w", mems, err)
	}
	m.written = true
	if changed {
		// The kernel remapped the interleave policies when the nodes
		// changed, so the step sets every policy again.
		m.seen = nil
	}
	klog.V(4).Infof("%s: cpuset.mems=%s", m.name, mems)
	return nil
}

// memsChanged tells whether the cpuset.mems of the cgroup may have other
// nodes than the manager wrote: it has other nodes, or it cannot be read.
func (m *Manager) memsChanged() bool {
	mems, err := readTrim(filepath.Join(m.cgroupPath, "cpuset.mems"))
	if err != nil {
		return true
	}
	if set, err := cpuset.Parse(mems); err == nil && set.Equals(m.allowedNodes()) {
		return false
	}
	klog.Infof("%s: cpuset.mems is %q, not %s as written: writing it again", m.name, mems, m.allowedNodes())
	return true
}

// RestoreMems writes back the cpuset.mems that the cgroup had before Start,
// after Stop.
func (m *Manager) RestoreMems() {
	m.restoreMems()
}

// restoreMems writes back the cpuset.mems that the cgroup had before
// Start. If that value is empty and the kernel refuses it, restoreMems
// writes every possible node instead.
func (m *Manager) restoreMems() {
	path := filepath.Join(m.cgroupPath, "cpuset.mems")
	err := writeCpusetMems(path, []byte(m.mems+"\n"))
	if m.mems == "" && errors.Is(err, unix.ENOSPC) {
		// Kernels before Linux 7.0 refuse to empty the cpuset.mems of a
		// cgroup that has processes, also on cgroup v2 (validate_change
		// returns ENOSPC). With every possible node, the cgroup has the same
		// effective nodes as with an empty cpuset.mems: the nodes of its
		// parent, also after a memory hotplug.
		possible, perr := readTrim(filepath.Join(m.sysRoot, "devices", "system", "node", "possible"))
		if perr == nil {
			perr = writeCpusetMems(path, []byte(possible+"\n"))
		}
		if perr == nil {
			klog.Infof("%s: cpuset.mems set to every possible NUMA node %s, because the kernel refuses an empty one", m.name, possible)
			return
		}
		err = fmt.Errorf("%w, and every possible NUMA node: %w", err, perr)
	}
	if err != nil {
		klog.Errorf("%s: restoring cpuset.mems %q failed: %v", m.name, m.mems, err)
	}
}

// writeCpusetMems writes the content of a cpuset.mems file. Tests replace it
// to let the kernel refuse a value.
var writeCpusetMems = writeCgroupFile

// allowedNodes returns the nodes allowed in cpuset.mems so far.
func (m *Manager) allowedNodes() cpuset.CPUSet {
	nodes := make([]int, 0, len(m.allowed))
	for node := range m.allowed {
		nodes = append(nodes, node)
	}
	sort.Ints(nodes)
	return cpuset.New(nodes...)
}

// normalMemoryFallback returns the permitted node with normal
// (non-movable) memory that is nearest to node near, if none of the
// allowed nodes has normal memory. ok is false if one has, or if no
// permitted node is known to have normal memory.
func normalMemoryFallback(sysRoot string, allowed map[int]bool, permitted cpuset.CPUSet, near int) (node int, ok bool) {
	nodeDir := filepath.Join(sysRoot, "devices", "system", "node")
	b, err := os.ReadFile(filepath.Join(nodeDir, "has_normal_memory"))
	if err != nil {
		return 0, false
	}
	normal, err := cpuset.Parse(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	normal = normal.Intersection(permitted)
	if normal.IsEmpty() {
		return 0, false
	}
	for n := range allowed {
		if allowed[n] && normal.Contains(n) {
			return 0, false
		}
	}
	// the distances of near to the online nodes, in the order of the
	// online nodes; unknown distances leave the lowest normal node
	distance := map[int]int{}
	b, err = os.ReadFile(filepath.Join(nodeDir, "node"+strconv.Itoa(near), "distance"))
	if err == nil {
		online, err := readTrim(filepath.Join(nodeDir, "online"))
		nodes, perr := cpuset.Parse(online)
		fields := strings.Fields(string(b))
		if err == nil && perr == nil && nodes.Size() == len(fields) {
			for i, n := range nodes.List() {
				if d, err := strconv.Atoi(fields[i]); err == nil {
					distance[n] = d
				}
			}
		}
	}
	best, bestDist := -1, 0
	for _, n := range normal.List() {
		d := distance[n]
		if best < 0 || d < bestDist {
			best, bestDist = n, d
		}
	}
	return best, true
}
