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

package mpolinject

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	helperEnv     = "MPOLINJECT_TEST_HELPER"
	helperThreads = 4
	// helperIOURingEnv makes the helper set up an io_uring with a
	// submission queue thread first.
	helperIOURingEnv = "MPOLINJECT_TEST_HELPER_IO_URING"
)

// TestMain runs the test helper process when requested, otherwise the
// tests.
func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		runHelper()
		return
	}
	os.Exit(m.Run())
}

// runHelper starts threads that report their memory policy on
// request. Each thread prints "ready <tid>", then waits for a line on
// stdin and prints "policy <tid> <mode> <nodes>" where nodes is a
// comma-separated list of the nodes in the policy nodemask.
func runHelper() {
	if os.Getenv(helperIOURingEnv) == "1" {
		setupIOURing()
	}
	usr1 := make(chan os.Signal, 16)
	signal.Notify(usr1, unix.SIGUSR1)
	go func() {
		for range usr1 {
			fmt.Println("usr1")
		}
	}()
	var ready, done sync.WaitGroup
	check := make(chan struct{})
	for range helperThreads {
		ready.Add(1)
		done.Add(1)
		go func() {
			defer done.Done()
			runtime.LockOSThread()
			fmt.Printf("ready %d\n", unix.Gettid())
			ready.Done()
			<-check
			var mode int
			mask := make([]uint64, maxNodes/64)
			_, _, errno := unix.Syscall6(unix.SYS_GET_MEMPOLICY,
				uintptr(unsafe.Pointer(&mode)), uintptr(unsafe.Pointer(&mask[0])), maxNodes, 0, 0, 0)
			if errno != 0 {
				fmt.Printf("policy %d error %v\n", unix.Gettid(), errno)
				return
			}
			var nodes []string
			for node := range maxNodes {
				if mask[node/64]&(1<<(node%64)) != 0 {
					nodes = append(nodes, strconv.Itoa(node))
				}
			}
			fmt.Printf("policy %d %d %s\n", unix.Gettid(), mode, strings.Join(nodes, ","))
		}()
	}
	ready.Wait()
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		os.Exit(1)
	}
	close(check)
	done.Wait()
}

// setupIOURing sets up an io_uring with a submission queue thread, which
// the kernel runs in the thread group of the process. It prints "io_uring
// ready" or "io_uring error <error>". The ring stays open until the
// process exits.
func setupIOURing() {
	// struct io_uring_params: flags at offset 8, sq_thread_idle (ms)
	// at offset 16.
	var params [120]byte
	binary.LittleEndian.PutUint32(params[8:], 1<<1) // IORING_SETUP_SQPOLL
	binary.LittleEndian.PutUint32(params[16:], 60000)
	_, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 4, uintptr(unsafe.Pointer(&params[0])), 0)
	if errno != 0 {
		fmt.Printf("io_uring error %v\n", errno)
		return
	}
	fmt.Println("io_uring ready")
}

// allowedMemoryNode returns the first node in Mems_allowed_list of the
// test process.
func allowedMemoryNode(t *testing.T) int {
	data, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Mems_allowed_list:") {
			continue
		}
		list := strings.TrimSpace(strings.TrimPrefix(line, "Mems_allowed_list:"))
		first, _, _ := strings.Cut(list, ",")
		first, _, _ = strings.Cut(first, "-")
		node, err := strconv.Atoi(first)
		require.NoError(t, err)
		return node
	}
	t.Fatal("Mems_allowed_list not found in /proc/self/status")
	return 0
}

func TestSetMemoryPolicyOnChild(t *testing.T) {
	node := allowedMemoryNode(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	readyThreads := 0
	for readyThreads < helperThreads {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "ready ") {
			readyThreads++
		}
	}

	err = SetMemoryPolicy([]int{cmd.Process.Pid}, unix.MPOL_INTERLEAVE, []int{node})
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted: %v", err)
	}
	require.NoError(t, err)

	_, err = io.WriteString(stdin, "check\n")
	require.NoError(t, err)

	policies := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if !strings.HasPrefix(line, "policy ") {
			continue
		}
		policies++
		fields := strings.Fields(line)
		require.Len(t, fields, 4, "unexpected helper output %q", line)
		require.Equal(t, strconv.Itoa(unix.MPOL_INTERLEAVE), fields[2], "tid %s", fields[1])
		require.Equal(t, strconv.Itoa(node), fields[3], "tid %s", fields[1])
	}
	require.Equal(t, helperThreads, policies)
	require.NoError(t, cmd.Wait())
}

// TestSetMemoryPolicyExitedProcess treats a process that has exited as
// done, because a pid from cgroup.procs can exit before it is handled.
func TestSetMemoryPolicyExitedProcess(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	err := SetMemoryPolicy([]int{cmd.Process.Pid}, unix.MPOL_PREFERRED, []int{allowedMemoryNode(t)})
	require.NoError(t, err)
}

// TestSetMemoryPolicyZombie treats a process that has exited as done also
// while nobody has waited for it yet. The kernel refuses to seize such a
// process with EPERM, and that is not a process that refuses the policy.
func TestSetMemoryPolicyZombie(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Wait() }()
	pid := cmd.Process.Pid
	// wait until the process is a zombie, and leave it one
	var info unix.Siginfo
	require.NoError(t, unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil))
	err := SetMemoryPolicy([]int{pid}, unix.MPOL_PREFERRED, []int{allowedMemoryNode(t)})
	require.NoError(t, err)
}

// TestSetMemoryPolicyListedTwice sets the policy of a process that the list
// has twice. cgroup.procs can list a process twice when the process moves
// between cgroups during the read.
func TestSetMemoryPolicyListedTwice(t *testing.T) {
	node := allowedMemoryNode(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	// the helper runs until its stdin has a line
	_, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	for readyThreads := 0; readyThreads < helperThreads; {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "ready ") {
			readyThreads++
		}
	}

	pid := cmd.Process.Pid
	err = SetMemoryPolicy([]int{pid}, unix.MPOL_INTERLEAVE, []int{node})
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted: %v", err)
	}
	require.NoError(t, err)

	// The first seized thread stays traced for a while, so a second worker
	// on the same process would find it traced.
	var held atomic.Bool
	afterSeize = func(int) {
		if held.CompareAndSwap(false, true) {
			time.Sleep(100 * time.Millisecond)
		}
	}
	defer func() { afterSeize = nil }()
	require.NoError(t, SetMemoryPolicy([]int{pid, pid}, unix.MPOL_INTERLEAVE, []int{node}))
}

// TestSetMemoryPolicySignalBeforeInterrupt makes a signal arrive at
// every thread between the seize and the interrupt. The thread reports
// a signal-delivery-stop first, and the interrupt's event stop is still
// pending: it must not be taken for a signal to deliver.
func TestSetMemoryPolicySignalBeforeInterrupt(t *testing.T) {
	node := allowedMemoryNode(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	for readyThreads := 0; readyThreads < helperThreads; {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "ready ") {
			readyThreads++
		}
	}

	pid := cmd.Process.Pid
	afterSeize = func(tid int) {
		if err := unix.Tgkill(pid, tid, unix.SIGUSR1); err != nil {
			return
		}
		// Wait until the thread is in the signal-delivery-stop.
		for range 5000 {
			data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/stat", pid, tid))
			if err != nil || strings.Contains(string(data), ") t ") {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	defer func() { afterSeize = nil }()

	err = SetMemoryPolicy([]int{pid}, unix.MPOL_INTERLEAVE, []int{node})
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted: %v", err)
	}
	require.NoError(t, err)

	_, err = io.WriteString(stdin, "check\n")
	require.NoError(t, err)

	policies, signals := 0, 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "usr1") {
			signals++
		}
		if !strings.HasPrefix(line, "policy ") {
			continue
		}
		policies++
		fields := strings.Fields(line)
		require.Len(t, fields, 4, "unexpected helper output %q", line)
		require.Equal(t, strconv.Itoa(unix.MPOL_INTERLEAVE), fields[2], "tid %s", fields[1])
		require.Equal(t, strconv.Itoa(node), fields[3], "tid %s", fields[1])
	}
	require.Equal(t, helperThreads, policies)
	require.NoError(t, cmd.Wait(), "the helper must survive the signals")
	require.Positive(t, signals, "the signals must be delivered")
}

// TestSetMemoryPolicyUserWorker sets the policy of a process that has an
// io_uring submission queue thread. The kernel runs that thread in the
// thread group of the process, and it has no user code to inject into.
// The other threads must get the policy without an error.
func TestSetMemoryPolicyUserWorker(t *testing.T) {
	node := allowedMemoryNode(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=1", helperIOURingEnv+"=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	ring := ""
	for readyThreads := 0; readyThreads < helperThreads; {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "io_uring ") {
			ring = strings.TrimSpace(line)
		}
		if strings.HasPrefix(line, "ready ") {
			readyThreads++
		}
	}
	if ring != "io_uring ready" {
		t.Skipf("no io_uring: %q", ring)
	}
	pid := cmd.Process.Pid
	// The submission queue thread names itself when it first runs, which may
	// be after the helper has its ring.
	require.Eventually(t, func() bool {
		tids, err := threadIDs(pid)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(tids, func(tid int) bool {
			comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/comm", pid, tid))
			return strings.HasPrefix(string(comm), "iou-sqp")
		})
	}, time.Minute, time.Millisecond, "the helper has no io_uring submission queue thread")

	err = SetMemoryPolicy([]int{pid}, unix.MPOL_INTERLEAVE, []int{node})
	if errors.Is(err, unix.EPERM) {
		t.Skipf("ptrace not permitted: %v", err)
	}
	require.NoError(t, err)

	_, err = io.WriteString(stdin, "check\n")
	require.NoError(t, err)
	policies := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if !strings.HasPrefix(line, "policy ") {
			continue
		}
		policies++
		fields := strings.Fields(line)
		require.Len(t, fields, 4, "unexpected helper output %q", line)
		require.Equal(t, strconv.Itoa(unix.MPOL_INTERLEAVE), fields[2], "tid %s", fields[1])
		require.Equal(t, strconv.Itoa(node), fields[3], "tid %s", fields[1])
	}
	require.Equal(t, helperThreads, policies)
	require.NoError(t, cmd.Wait())
}

// TestExitWaitsForRestore calls Exit while an injection has replaced the
// code of a thread. The kernel resumes the threads of a tracer that exits,
// so the thread would run the injected code untraced and die of SIGTRAP.
// Exit must wait until the code is restored.
func TestExitWaitsForRestore(t *testing.T) {
	node := allowedMemoryNode(t)

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	reader := bufio.NewReader(stdout)
	for readyThreads := 0; readyThreads < helperThreads; {
		line, err := reader.ReadString('\n')
		require.NoError(t, err)
		if strings.HasPrefix(line, "ready ") {
			readyThreads++
		}
	}

	exited := make(chan int, 1)
	written, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	mu := new(sync.RWMutex)
	origExit, origExitWait, origExitMu := exit, exitWait, exitMu
	exit, exitWait, exitMu = func(code int) { exited <- code }, time.Minute, mu
	afterCodeWrite = func(int) {
		if held.CompareAndSwap(false, true) {
			close(written)
			<-release
		}
	}
	defer func() {
		exit, exitWait, exitMu, afterCodeWrite = origExit, origExitWait, origExitMu, nil
	}()

	injected := make(chan error, 1)
	go func() {
		injected <- SetMemoryPolicy([]int{cmd.Process.Pid}, unix.MPOL_INTERLEAVE, []int{node})
	}()
	select {
	case <-written:
	case err := <-injected:
		if errors.Is(err, unix.EPERM) {
			t.Skipf("ptrace not permitted: %v", err)
		}
		t.Fatalf("SetMemoryPolicy returned before a code write: %v", err)
	}

	go Exit(3)
	select {
	case <-exited:
		// Exit holds the lock now, so the other injections would wait.
		mu.Unlock()
		close(release)
		t.Fatalf("Exit did not wait until the code was restored (injection: %v)", <-injected)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	require.Equal(t, 3, <-exited)
	// The injections of the other threads have waited for the exit.
	mu.Unlock()
	require.NoError(t, <-injected)

	_, err = io.WriteString(stdin, "check\n")
	require.NoError(t, err)
	policies := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "policy ") {
			policies++
		}
	}
	require.Equal(t, helperThreads, policies)
	require.NoError(t, cmd.Wait())
}
