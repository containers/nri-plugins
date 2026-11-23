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

package steering

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"k8s.io/utils/cpuset"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/mpolinject"
)

// writeNodes makes a sysfs with the online nodes 0-3, the nodes of
// has_normal_memory and the distances of node 3 (a movable-only CXL node).
func writeNodes(t *testing.T, normal, distance3 string) string {
	return writeOnlineNodes(t, "0-3", normal, distance3)
}

// writeOnlineNodes is writeNodes with the online nodes.
func writeOnlineNodes(t *testing.T, online, normal, distance3 string) string {
	root := t.TempDir()
	dir := filepath.Join(root, "devices", "system", "node")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "node3"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "online"), []byte(online+"\n"), 0o644))
	if normal != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "has_normal_memory"), []byte(normal+"\n"), 0o644))
	}
	if distance3 != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "node3", "distance"), []byte(distance3+"\n"), 0o644))
	}
	return root
}

func TestNormalMemoryFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		online    string
		normal    string
		distance3 string
		allowed   []int
		permitted string
		node      int
		ok        bool
	}{
		{"only movable node allowed: nearest normal node", "0-3", "0-2", "17 14 15 10", []int{3}, "0-3", 1, true},
		{"equal distances: lowest normal node", "0-3", "0-2", "14 14 14 10", []int{3}, "0-3", 0, true},
		{"no distances: lowest normal node", "0-3", "1-2", "", []int{3}, "0-3", 1, true},
		{"a normal node allowed already", "0-3", "0-2", "17 14 15 10", []int{2, 3}, "0-3", 0, false},
		{"has_normal_memory unknown", "0-3", "", "17 14 15 10", []int{3}, "0-3", 0, false},
		{"nearest permitted normal node", "0-3", "0-2", "17 14 15 10", []int{3}, "0,2-3", 2, true},
		{"no permitted normal node", "0-3", "0-2", "17 14 15 10", []int{3}, "3", 0, false},
		// one distance per online node: node 1 is offline
		{"sparse online nodes", "0,2-3", "0,2", "17 15 10", []int{3}, "0-3", 2, true},
		{"distances not of the online nodes: lowest normal node", "0,2-3", "0,2", "17 14 15 10", []int{3}, "0-3", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeOnlineNodes(t, tc.online, tc.normal, tc.distance3)
			allowed := map[int]bool{}
			for _, n := range tc.allowed {
				allowed[n] = true
			}
			permitted, err := cpuset.Parse(tc.permitted)
			require.NoError(t, err)
			node, ok := normalMemoryFallback(root, allowed, permitted, 3)
			require.Equal(t, tc.ok, ok)
			if ok {
				require.Equal(t, tc.node, node)
			}
		})
	}
}

func TestAllowNodesFirstWrite(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	cg := t.TempDir()
	mems := filepath.Join(cg, "cpuset.mems")
	// a cgroup has its cpuset.mems file, empty while its parent's applies
	require.NoError(t, os.WriteFile(mems, []byte("\n"), 0o644))
	m := &Manager{
		cgroupPath: cg,
		sysRoot:    writeNodes(t, "0-1", ""),
		name:       "test",
		permitted:  cpuset.New(0, 1, 2),
		// the cgroup holds memory on its DRAM nodes already
		allowed: map[int]bool{0: true, 1: true},
	}
	// the first step adds no node and still confines the cgroup
	require.NoError(t, m.allowNodes([]int{0, 1}))
	data, err := os.ReadFile(mems)
	require.NoError(t, err)
	require.Equal(t, "0-1\n", string(data))
	// a later step that adds no node writes nothing while the cgroup has
	// the nodes, here in other words
	require.NoError(t, os.WriteFile(mems, []byte("0,1\n"), 0o644))
	require.NoError(t, m.allowNodes([]int{1}))
	data, err = os.ReadFile(mems)
	require.NoError(t, err)
	require.Equal(t, "0,1\n", string(data))
	// a later step takes back a node that a resource update added
	require.NoError(t, os.WriteFile(mems, []byte("0-3\n"), 0o644))
	require.NoError(t, m.allowNodes([]int{1}))
	data, err = os.ReadFile(mems)
	require.NoError(t, err)
	require.Equal(t, "0-1\n", string(data))
	// a step that adds a node writes all of them
	require.NoError(t, m.allowNodes([]int{2}))
	data, err = os.ReadFile(mems)
	require.NoError(t, err)
	require.Equal(t, "0-2\n", string(data))
}

// TestAllowNodesWriteFails writes the nodes again after a failed write of
// cpuset.mems: the kernel leaves cpuset.mems as it was, and so does the
// manager its record of it.
func TestAllowNodesWriteFails(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	cg := t.TempDir()
	mems := filepath.Join(cg, "cpuset.mems")
	// a cgroup has its cpuset.mems file, empty while its parent's applies
	require.NoError(t, os.WriteFile(mems, []byte("\n"), 0o644))
	m := &Manager{
		cgroupPath: cg,
		sysRoot:    writeNodes(t, "0-1", ""),
		name:       "test",
		permitted:  cpuset.New(0, 1, 2),
		allowed:    map[int]bool{0: true, 1: true},
	}
	require.NoError(t, m.allowNodes([]int{0, 1}))
	// a directory cannot be written
	require.NoError(t, os.Remove(mems))
	require.NoError(t, os.Mkdir(mems, 0o755))
	require.Error(t, m.allowNodes([]int{2}))
	require.Equal(t, "0-1", m.allowedNodes().String())
	require.NoError(t, os.Remove(mems))
	require.NoError(t, os.WriteFile(mems, []byte("0-1\n"), 0o644))
	// the same step writes the whole set
	require.NoError(t, m.allowNodes([]int{2}))
	require.Equal(t, "0-2", readFile(t, cg, "cpuset.mems"))

	// a first write that fails is repeated, too
	m = &Manager{cgroupPath: filepath.Join(cg, "gone"), sysRoot: m.sysRoot, name: "test", permitted: m.permitted,
		allowed: map[int]bool{0: true}}
	require.Error(t, m.allowNodes([]int{0}))
	require.False(t, m.written)
	require.Equal(t, "0", m.allowedNodes().String())
}

// TestMemsWrittenAgain writes cpuset.mems again at the next wake when the
// runtime has written other nodes there, as a resource update does with
// the cpuset.mems of the container spec. The process gets its interleave
// policy again, because the kernel has remapped it to the other nodes.
func TestMemsWrittenAgain(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls []string
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, mode int, nodes []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, fmt.Sprintf("%v mode %d nodes %v", pids, mode, nodes))
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	called := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	plan, err := NewPlan(PolicyStartInterleaved, MemoryTypes{DRAMNUMANodes: []int{0}, CXLNUMANodes: []int{1},
		DRAMQuota: 64 * MiB, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	interleave := fmt.Sprintf("[4242] mode %d nodes [0 1]", unix.MPOL_INTERLEAVE)
	require.Equal(t, []string{interleave}, called())
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))

	count := 0
	cross := func() {
		count++
		events := fmt.Sprintf("low 0\nhigh %d\nmax 0\noom 0\noom_kill 0\n", count)
		require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte(events), 0o644))
	}
	// the runtime writes the cpuset.mems of the spec
	replaceFile(t, filepath.Join(cg, "cpuset.mems"), "0\n")
	require.Eventually(t, func() bool {
		if len(called()) >= 2 {
			return true
		}
		// an event written while a step is being applied is lost
		cross()
		return false
	}, time.Minute, waitTimeout)
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))
	require.Equal(t, []string{interleave, interleave}, called())

	// the cgroup has the nodes again: the next steps set nothing
	for range 3 {
		cross()
		time.Sleep(5 * waitTimeout)
	}
	require.Len(t, called(), 2)
}

// fakeCgroup returns a cgroup directory with the files that a Manager
// reads: memory.high and cpuset.mems as given, usage on nodes 0 and 3,
// and one process.
func fakeCgroup(t *testing.T, high, mems string) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"memory.high":      high,
		"memory.current":   "8192",
		"memory.events":    "low 0\nhigh 0\nmax 0\noom 0\noom_kill 0",
		"memory.numa_stat": "anon N0=4096 N1=0 N3=4096\nshmem N0=0 N1=0 N3=0",
		"cgroup.procs":     "4242",
		"cpuset.mems":      mems,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data+"\n"), 0o644))
	}
	return dir
}

// replaceFile replaces the file at path with data in one rename, as the
// kernel shows a cgroup file that a manager reads when it steps: a
// running manager reads the old content or the new one, never a truncated
// file. memory.events, which the manager watches, is written in place.
func replaceFile(t *testing.T, path, data string) {
	t.Helper()
	tmp := path + ".new"
	require.NoError(t, os.WriteFile(tmp, []byte(data), 0o644))
	require.NoError(t, os.Rename(tmp, path))
}

// readFile returns the content of the file of the cgroup without white
// space around it. A running manager truncates the file before it writes
// it, so readFile waits for the newline at the end.
func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		if bytes.HasSuffix(data, []byte("\n")) {
			return strings.TrimSpace(string(data))
		}
		require.True(t, time.Now().Before(deadline), "%s is %q, without a newline", name, data)
	}
}

// TestStartFailsClosed leaves a cgroup as it was when Start fails: on a
// memory.high of others and on a memory policy that is not set. A started
// manager writes only permitted nodes to cpuset.mems.
func TestStartFailsClosed(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	permitted := cpuset.New(0, 1)
	sys := writeNodes(t, "0", "")
	injected := 0
	injectErr := fmt.Errorf("pid 4242: %w", unix.EPERM)
	old := setMemoryPolicy
	t.Cleanup(func() { setMemoryPolicy = old })
	setMemoryPolicy = func([]int, int, []int) error {
		injected++
		return injectErr
	}

	// a memory.high of others: nothing written
	cg := fakeCgroup(t, "536870912", "")
	m, err := New(cg, plan, permitted, WithSysRoot(sys))
	require.NoError(t, err)
	require.ErrorContains(t, m.Start(), "memory.high is 536870912, not max")
	require.Equal(t, "536870912", readFile(t, cg, "memory.high"))
	require.Equal(t, "", readFile(t, cg, "cpuset.mems"))
	require.Zero(t, injected)

	// no memory policy set: the cgroup as it was
	cg = fakeCgroup(t, "max", "")
	m, err = New(cg, plan, permitted, WithSysRoot(sys))
	require.NoError(t, err)
	require.ErrorIs(t, m.Start(), unix.EPERM)
	require.Equal(t, 1, injected)
	require.Equal(t, "max", readFile(t, cg, "memory.high"))
	require.Equal(t, "", readFile(t, cg, "cpuset.mems"))

	// started: the usage on node 3 is not permitted, so node 3 is left out
	injectErr = nil
	m, err = New(cg, plan, permitted, WithSysRoot(sys))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	require.Equal(t, 2, injected)
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))
	require.NotEqual(t, "max", readFile(t, cg, "memory.high"))
	_ = m.Stop()
	require.Equal(t, "max", readFile(t, cg, "memory.high"))

	// the nodes of the plan must be permitted
	_, err = New(cg, plan, cpuset.New(0), WithSysRoot(sys))
	require.ErrorContains(t, err, "not in the permitted nodes")
}

// TestRestoreMemsEmptyRefused restores an empty cpuset.mems with every
// possible node when the kernel refuses to empty the cpuset.mems of a cgroup
// that has processes, as kernels before Linux 7.0 do. Both the rollback of
// a failed Start and RestoreMems after Stop restore it.
func TestRestoreMemsEmptyRefused(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	permitted := cpuset.New(0, 1)
	sys := writeNodes(t, "0", "")
	require.NoError(t, os.WriteFile(filepath.Join(sys, "devices", "system", "node", "possible"), []byte("0-3\n"), 0o644))
	var injectErr error
	oldSet, oldWrite := setMemoryPolicy, writeCpusetMems
	t.Cleanup(func() { setMemoryPolicy, writeCpusetMems = oldSet, oldWrite })
	setMemoryPolicy = func([]int, int, []int) error { return injectErr }
	writeCpusetMems = func(path string, data []byte) error {
		cur, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) == "" && strings.TrimSpace(string(cur)) != "" {
			return &fs.PathError{Op: "write", Path: path, Err: unix.ENOSPC}
		}
		return oldWrite(path, data)
	}

	// the rollback of a failed Start
	injectErr = fmt.Errorf("pid 4242: %w", unix.EPERM)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, permitted, WithSysRoot(sys))
	require.NoError(t, err)
	require.ErrorIs(t, m.Start(), unix.EPERM)
	require.Equal(t, "0-3", readFile(t, cg, "cpuset.mems"))
	require.Equal(t, "max", readFile(t, cg, "memory.high"))

	// RestoreMems after Stop
	injectErr = nil
	cg = fakeCgroup(t, "max", "")
	m, err = New(cg, plan, permitted, WithSysRoot(sys))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))
	require.NoError(t, m.Stop())
	m.RestoreMems()
	require.Equal(t, "0-3", readFile(t, cg, "cpuset.mems"))
}

// TestResumeWriteFails checks that a step that resumes the steering after
// the last waypoint, and cannot write memory.high, is tried again at the
// next wake.
func TestResumeWriteFails(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	oldSet, oldWait, oldWrite := setMemoryPolicy, waitTimeout, writeMemoryHigh
	t.Cleanup(func() { setMemoryPolicy, waitTimeout, writeMemoryHigh = oldSet, oldWait, oldWrite })
	setMemoryPolicy = func([]int, int, []int) error { return nil }
	waitTimeout = 10 * time.Millisecond
	var fail atomic.Bool
	writeMemoryHigh = func(path string, data []byte) error {
		if fail.CompareAndSwap(true, false) {
			return &fs.PathError{Op: "write", Path: path, Err: unix.ENOMEM}
		}
		return oldWrite(path, data)
	}

	plan, err := NewPlan(PolicyFirstDRAM, MemoryTypes{DRAMNUMANodes: []int{0}, CXLNUMANodes: []int{1}, DRAMQuota: 8 * MiB, CXLQuota: 8 * MiB},
		nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	numaStat := func(n0, n1 int64) {
		data := fmt.Sprintf("anon N0=%d N1=%d\nshmem N0=0 N1=0\n", n0, n1)
		replaceFile(t, filepath.Join(cg, "memory.numa_stat"), data)
	}
	numaStat(8*MiB, 9*MiB)
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	require.Equal(t, "max", readFile(t, cg, "memory.high"))

	// below the last waypoint again: the first write of memory.high fails
	fail.Store(true)
	numaStat(8*MiB, 0)
	require.Eventually(t, func() bool { return readFile(t, cg, "memory.high") != "max" }, time.Minute, waitTimeout)
	require.False(t, fail.Load(), "the write did not fail")
}

// TestPastLastWaypoint checks that a manager keeps the policy of the last
// segment past the last waypoint without a memory.high bound, and steers
// again when the usage is below the last waypoint.
func TestPastLastWaypoint(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls []string
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, mode int, nodes []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, fmt.Sprintf("%v mode %d nodes %v", pids, mode, nodes))
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	called := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}

	plan, err := NewPlan(PolicyFirstDRAM, MemoryTypes{DRAMNUMANodes: []int{0}, CXLNUMANodes: []int{1}, DRAMQuota: 8 * MiB, CXLQuota: 8 * MiB},
		nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	numaStat := func(n0, n1 int64) {
		data := fmt.Sprintf("anon N0=%d N1=%d\nshmem N0=0 N1=0\n", n0, n1)
		replaceFile(t, filepath.Join(cg, "memory.numa_stat"), data)
	}
	numaStat(8*MiB, 9*MiB)
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	preferCXL := fmt.Sprintf("[4242] mode %d nodes [1]", unix.MPOL_PREFERRED)
	require.Equal(t, []string{preferCXL}, called(), "past the last waypoint: the nodes of the last segment")
	require.Equal(t, "max", readFile(t, cg, "memory.high"))

	// still past: nothing changes
	time.Sleep(5 * waitTimeout)
	require.Equal(t, []string{preferCXL}, called())
	require.Equal(t, "max", readFile(t, cg, "memory.high"))

	// below the last waypoint again: a bounded step towards it, with the
	// policy that the process has already
	numaStat(8*MiB, 0)
	require.Eventually(t, func() bool { return readFile(t, cg, "memory.high") != "max" }, time.Minute, waitTimeout)
	require.Equal(t, []string{preferCXL}, called())

	// a new process in a cgroup below gets the policy of the step, which
	// stays past the last waypoint
	child := filepath.Join(cg, "init.scope")
	require.NoError(t, os.Mkdir(child, 0o755))
	replaceFile(t, filepath.Join(child, "cgroup.procs"), "4343\n")
	numaStat(8*MiB, 9*MiB)
	require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte("low 0\nhigh 1\nmax 0\noom 0\noom_kill 0\n"), 0o644))
	require.Eventually(t, func() bool { return readFile(t, cg, "memory.high") == "max" }, time.Minute, waitTimeout)
	require.Equal(t, []string{preferCXL, fmt.Sprintf("[4343] mode %d nodes [1]", unix.MPOL_PREFERRED)}, called())
}

// TestBoundedStepNewProcess sets the memory policy of a bounded step on a
// process that appears during the step, such as an exec process, without a
// bound crossing. The bounds of the step stay.
func TestBoundedStepNewProcess(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls []string
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, mode int, nodes []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, fmt.Sprintf("%v mode %d nodes %v", pids, mode, nodes))
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	called := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{DRAMNUMANodes: []int{0}, CXLNUMANodes: []int{1},
		DRAMQuota: 64 * MiB, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	preferCXL := fmt.Sprintf("mode %d nodes [1]", unix.MPOL_PREFERRED)
	require.Equal(t, []string{"[4242] " + preferCXL}, called())
	high := readFile(t, cg, "memory.high")
	require.NotEqual(t, "max", high, "a bounded step")

	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	require.Eventually(t, func() bool { return len(called()) >= 2 }, time.Minute, waitTimeout)
	require.Equal(t, []string{"[4242] " + preferCXL, "[4343] " + preferCXL}, called())
	time.Sleep(5 * waitTimeout)
	require.Len(t, called(), 2, "the processes that have the policy are left alone")
	require.Equal(t, high, readFile(t, cg, "memory.high"))
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))
}

// TestPolicyRefused ends the steering when a process refuses the memory
// policy of a later step: memory.high max, cpuset.mems as the steering
// wrote it until RestoreMems, and onEnd with the reason.
func TestPolicyRefused(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		if slices.Contains(pids, 4343) {
			return fmt.Errorf("pid 4343: set_mempolicy: %w", unix.EPERM)
		}
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	ended := make(chan error, 1)
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")),
		WithOnEnd(func(err error) { ended <- err }))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))

	// a new process refuses the policy of the step
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte("low 0\nhigh 1\nmax 0\noom 0\noom_kill 0\n"), 0o644))
	select {
	case err := <-ended:
		require.ErrorIs(t, err, unix.EPERM)
	case <-time.After(time.Minute):
		t.Fatal("the steering goes on after a refused memory policy")
	}
	require.Equal(t, "max", readFile(t, cg, "memory.high"))
	require.Equal(t, "0-1", readFile(t, cg, "cpuset.mems"))
	_ = m.Stop()
	m.RestoreMems()
	require.Equal(t, "", readFile(t, cg, "cpuset.mems"))
}

// TestCgroupGone ends the steering of a cgroup that is removed, and Stop
// returns after it.
// TestWriteCgroupFileCreatesNothing writes a cgroup file only if it exists,
// as the kernel's cgroup files do. A write after the removal of the cgroup
// must not make a file: TestCgroupGone removes the cgroup while the manager
// still writes memory.high.
func TestWriteCgroupFileCreatesNothing(t *testing.T) {
	cg := fakeCgroup(t, "max", "")
	require.NoError(t, writeCgroupFile(filepath.Join(cg, "memory.high"), []byte("4194304\n")))
	require.Equal(t, "4194304", readFile(t, cg, "memory.high"))
	require.NoError(t, os.Remove(filepath.Join(cg, "memory.high")))
	require.ErrorIs(t, writeCgroupFile(filepath.Join(cg, "memory.high"), []byte("max\n")), fs.ErrNotExist)
	_, err := os.Stat(filepath.Join(cg, "memory.high"))
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestCgroupGone(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func([]int, int, []int) error { return nil }
	waitTimeout = 10 * time.Millisecond
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	require.NoError(t, os.RemoveAll(cg))
	select {
	case <-m.done:
	case <-time.After(time.Minute):
		t.Fatal("the steering of a removed cgroup goes on")
	}
	_ = m.Stop()
}

// TestResetMemoryHigh removes the memory.high that a killed manager left,
// leaves max as it is and creates no file.
func TestResetMemoryHigh(t *testing.T) {
	cg := t.TempDir()
	high := filepath.Join(cg, "memory.high")
	readHigh := func() string {
		data, err := os.ReadFile(high)
		require.NoError(t, err)
		return string(data)
	}

	require.NoError(t, os.WriteFile(high, []byte("140668928\n"), 0o644))
	was, err := Release(cg)
	require.NoError(t, err)
	require.Equal(t, "140668928", was)
	require.Equal(t, "max\n", readHigh())

	// max already (a manager stopped gracefully): nothing to write
	require.NoError(t, os.WriteFile(high, []byte("max\n"), 0o444))
	was, err = Release(cg)
	require.NoError(t, err)
	require.Equal(t, "", was)
	require.Equal(t, "max\n", readHigh())

	// a cgroup without memory.high, or gone
	require.NoError(t, os.Remove(high))
	_, err = Release(cg)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(high)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = Release(filepath.Join(cg, "gone"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestPolicyRetried retries the memory policy of a process that failed
// with an error other than EPERM at the next wake, until the policy is
// set. The processes that have the policy are not touched again.
func TestPolicyRetried(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls [][]int
	failures := maxPolicyAttempts - 1
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(pids))
		if failures > 0 && slices.Contains(pids, 4343) {
			failures--
			return errors.Join(fmt.Errorf("pid 4343: tid 4343: %w", unix.EIO))
		}
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	called := func() [][]int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	require.Equal(t, [][]int{{4242}}, called())

	// cross raises memory.high events until the policy has been set n
	// times: an event written while a step is being applied is lost.
	count := 0
	cross := func(n int) {
		require.Eventually(t, func() bool {
			if len(called()) >= n {
				return true
			}
			count++
			events := fmt.Sprintf("low 0\nhigh %d\nmax 0\noom 0\noom_kill 0\n", count)
			require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte(events), 0o644))
			return false
		}, time.Minute, waitTimeout)
	}
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	// the failed process is tried again until its last attempt succeeds,
	// and the other one is left alone
	cross(4)
	require.Equal(t, [][]int{{4242}, {4343}, {4343}, {4343}}, called())
	// it has the policy now: nothing is set at the next steps
	for range 3 {
		count++
		events := fmt.Sprintf("low 0\nhigh %d\nmax 0\noom 0\noom_kill 0\n", count)
		require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte(events), 0o644))
		time.Sleep(5 * waitTimeout)
	}
	require.Len(t, called(), 4)
}

// raiseHighEvents raises memory.high events in the cgroup until done, and
// then a few more. A manager can miss an event that comes while it takes a
// step.
func raiseHighEvents(t *testing.T, cg string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for count, more := 1, 3; more > 0; count++ {
		if done() {
			more--
		}
		require.True(t, time.Now().Before(deadline), "the manager did not take the steps")
		events := fmt.Sprintf("low 0\nhigh %d\nmax 0\noom 0\noom_kill 0\n", count)
		require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte(events), 0o644))
		time.Sleep(10 * waitTimeout)
	}
}

// TestPolicyGiveUp stops the attempts to set the memory policy of a
// process that fails every time, so that it is not stopped again and again.
func TestPolicyGiveUp(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	attempts := 0
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		if slices.Contains(pids, 4343) {
			mu.Lock()
			attempts++
			mu.Unlock()
			return fmt.Errorf("pid 4343: %w", unix.EIO)
		}
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	attempted := func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
	raiseHighEvents(t, cg, func() bool { return attempted() >= maxPolicyAttempts })
	require.Equal(t, maxPolicyAttempts, attempted())
}

// TestPolicyRetriedListedTwice gives a process that cgroup.procs lists
// twice all its attempts, so the process gets the policy at the last one.
func TestPolicyRetriedListedTwice(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	attempts := 0
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		if !slices.Contains(pids, 4343) {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts < maxPolicyAttempts {
			return fmt.Errorf("pid 4343: %w", unix.EIO)
		}
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n4343\n")
	attempted := func() int {
		mu.Lock()
		defer mu.Unlock()
		return attempts
	}
	raiseHighEvents(t, cg, func() bool { return attempted() >= maxPolicyAttempts })
	require.Equal(t, maxPolicyAttempts, attempted())
}

// TestPastLateProcess sets the policy of the last segment on a process
// that appears while the usage stays past the last waypoint, and retries
// a process that failed there, without a memory.high bound.
func TestPastLateProcess(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls [][]int
	failures := 1
	oldSet, oldWait := setMemoryPolicy, waitTimeout
	t.Cleanup(func() { setMemoryPolicy, waitTimeout = oldSet, oldWait })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(pids))
		if slices.Contains(pids, 4343) && failures > 0 {
			failures--
			return fmt.Errorf("pid 4343: %w", unix.EIO)
		}
		return nil
	}
	waitTimeout = 10 * time.Millisecond
	called := func() [][]int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	plan, err := NewPlan(PolicyFirstDRAM, MemoryTypes{DRAMNUMANodes: []int{0}, CXLNUMANodes: []int{1}, DRAMQuota: 8 * MiB, CXLQuota: 8 * MiB},
		nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	replaceFile(t, filepath.Join(cg, "memory.numa_stat"), "anon N0=8388608 N1=9437184\nshmem N0=0 N1=0\n")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	require.Equal(t, [][]int{{4242}}, called())

	// a process that is added later, such as an exec process
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	require.Eventually(t, func() bool { return len(called()) >= 3 }, time.Minute, waitTimeout)
	// it failed once, and has the policy after the retry
	require.Equal(t, [][]int{{4242}, {4343}, {4343}}, called())
	time.Sleep(10 * waitTimeout)
	require.Len(t, called(), 3)
	require.Equal(t, "max", readFile(t, cg, "memory.high"))
}

// TestStopReturnsReleaseError returns the error of the removal of
// memory.high from Stop, except when the cgroup is gone.
func TestStopReturnsReleaseError(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	for _, tc := range []struct {
		name    string
		undo    func(t *testing.T, cg string)
		wantErr bool
	}{
		{"released", func(*testing.T, string) {}, false},
		{"not writable", func(t *testing.T, cg string) {
			high := filepath.Join(cg, "memory.high")
			require.NoError(t, os.Remove(high))
			require.NoError(t, os.Mkdir(high, 0o755))
		}, true},
		{"gone", func(t *testing.T, cg string) {
			require.NoError(t, os.RemoveAll(cg))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := setMemoryPolicy
			t.Cleanup(func() { setMemoryPolicy = old })
			setMemoryPolicy = func([]int, int, []int) error { return nil }
			plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
			require.NoError(t, err)
			cg := fakeCgroup(t, "max", "")
			m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
			require.NoError(t, err)
			require.NoError(t, m.Start())
			tc.undo(t, cg)
			err = m.Stop()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, err, m.Stop())
		})
	}
}

// TestPolicyOfReusedID sets the memory policy again of a process that has
// the ID of one that exited between two steps, and leaves a process alone
// whose start time is the same.
func TestPolicyOfReusedID(t *testing.T) {
	if !mpolinject.Supported {
		t.Skip(mpolinject.ErrUnsupported)
	}
	var mu sync.Mutex
	var calls [][]int
	start := uint64(100)
	oldSet, oldWait, oldStart := setMemoryPolicy, waitTimeout, processStart
	t.Cleanup(func() { setMemoryPolicy, waitTimeout, processStart = oldSet, oldWait, oldStart })
	setMemoryPolicy = func(pids []int, _ int, _ []int) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, slices.Clone(pids))
		return nil
	}
	processStart = func(pid int) uint64 {
		mu.Lock()
		defer mu.Unlock()
		if pid == 4343 {
			return start
		}
		return 7
	}
	waitTimeout = 10 * time.Millisecond
	called := func() [][]int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	plan, err := NewPlan(PolicyFirstCXL, MemoryTypes{CXLNUMANodes: []int{1}, CXLQuota: 64 * MiB}, nil, 0, 0)
	require.NoError(t, err)
	cg := fakeCgroup(t, "max", "")
	m, err := New(cg, plan, cpuset.New(0, 1), WithSysRoot(writeNodes(t, "0", "")))
	require.NoError(t, err)
	require.NoError(t, m.Start())
	defer func() { _ = m.Stop() }()
	require.Equal(t, [][]int{{4242}}, called())

	count := 0
	cross := func(n int) {
		require.Eventually(t, func() bool {
			if len(called()) >= n {
				return true
			}
			count++
			events := fmt.Sprintf("low 0\nhigh %d\nmax 0\noom 0\noom_kill 0\n", count)
			require.NoError(t, os.WriteFile(filepath.Join(cg, "memory.events"), []byte(events), 0o644))
			return false
		}, time.Minute, waitTimeout)
	}
	replaceFile(t, filepath.Join(cg, "cgroup.procs"), "4242\n4343\n")
	cross(2)
	// 4343 exits and a new process gets its ID before the next step
	mu.Lock()
	start = 200
	mu.Unlock()
	cross(3)
	require.Equal(t, [][]int{{4242}, {4343}, {4343}}, called())
}

// TestParseStartTime reads the start time, field 22 of the stat file, also
// when the name of the process has spaces and parentheses.
func TestParseStartTime(t *testing.T) {
	const rest = " S 1 4242 4242 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 98765 1000000 200 18446744073709551615"
	for _, tc := range []struct {
		stat string
		want uint64
	}{
		{"4242 (sleep)" + rest, 98765},
		{"4242 (a b) (c)" + rest, 98765},
		{"4242 (sleep) S 1 2", 0},
		{"garbage", 0},
		{"", 0},
	} {
		require.Equal(t, tc.want, parseStartTime(tc.stat), tc.stat)
	}
}
