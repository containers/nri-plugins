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
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Supported tells whether SetMemoryPolicy is implemented on this
// platform.
const Supported = true

const (
	// maxWorkers is the number of processes handled in parallel.
	// Workers are mostly blocked in wait4, so this does not need to
	// follow the number of CPUs.
	maxWorkers = 8
	// stackOffset is the distance below the stack pointer where the
	// nodemask is written. The 128 bytes right below the stack
	// pointer are the red zone of the ABI and must not be touched.
	stackOffset = 256
	// maxStopRounds bounds the number of thread listings done while
	// stopping the threads of a process.
	maxStopRounds = 10
)

// SetMemoryPolicy sets the memory policy of every thread of the
// processes. Processes are handled in parallel and all threads of a
// process are stopped while its threads are updated. The workers that
// the kernel runs in a process, such as io_uring threads, keep their
// policy. Failures of individual processes and threads are collected
// into the returned error, the others are still updated.
//
// Parameters:
//   - pids: process IDs, for example from cgroup.procs. A process that is
//     listed twice is handled once.
//   - mode: set_mempolicy mode, unix.MPOL_PREFERRED or unix.MPOL_INTERLEAVE.
//   - nodes: NUMA node IDs, at least one.
func SetMemoryPolicy(pids []int, mode int, nodes []int) error {
	if len(pids) == 0 {
		return errors.New("no processes")
	}
	mask, err := nodeMask(nodes)
	if err != nil {
		return err
	}
	// cgroup.procs can list a process twice. Two workers on one process
	// fail to seize the threads that the other one traces (EPERM). They
	// also inject at the same code addresses, so one worker can restore
	// the code before a thread of the other runs the injected call, and
	// the other worker then waits forever.
	pids = slices.Compact(slices.Sorted(slices.Values(pids)))

	pidCh := make(chan int, len(pids))
	for _, pid := range pids {
		pidCh <- pid
	}
	close(pidCh)

	errCh := make(chan error, len(pids))
	var wg sync.WaitGroup
	for range min(len(pids), maxWorkers) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// All ptrace requests on a tracee must come from
			// the OS thread that seized it.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for pid := range pidCh {
				if err := setProcessPolicy(pid, mode, mask); err != nil {
					errCh <- fmt.Errorf("pid %d: %w", pid, err)
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// errThreadExited is returned when a thread exits during the injection.
// The thread needs no policy then, so it is not a failure.
var errThreadExited = errors.New("thread exited during injection")

// stoppedThread is a thread in ptrace-stop.
type stoppedThread struct {
	tid int
	// sig is a signal that was about to be delivered when the
	// thread stopped. It is delivered when the thread is detached.
	sig unix.Signal
}

// setProcessPolicy stops all threads of the process, injects the
// set_mempolicy call into each of them and resumes them.
func setProcessPolicy(pid int, mode int, mask []uint64) error {
	threads, errs := stopThreads(pid)
	defer resumeThreads(threads)
	for i := range threads {
		sig, err := injectSetMempolicy(threads[i].tid, mode, mask)
		if err != nil && !errors.Is(err, errThreadExited) {
			errs = append(errs, fmt.Errorf("tid %d: %w", threads[i].tid, err))
		}
		if sig != 0 {
			threads[i].sig = sig
		}
	}
	return errors.Join(errs...)
}

// stopThreads seizes and interrupts the threads of the process until
// no new threads appear. Returns the stopped threads and errors for
// threads that could not be stopped.
func stopThreads(pid int) ([]stoppedThread, []error) {
	var threads []stoppedThread
	var errs []error
	seen := make(map[int]bool)
	for range maxStopRounds {
		tids, err := threadIDs(pid)
		if errors.Is(err, os.ErrNotExist) {
			// The process exited.
			break
		}
		if err != nil {
			errs = append(errs, err)
			break
		}
		newThreads := false
		for _, tid := range tids {
			if seen[tid] {
				continue
			}
			seen[tid] = true
			newThreads = true
			if userWorker(pid, tid) {
				continue
			}
			thread, err := stopThread(tid)
			if errors.Is(err, unix.ESRCH) || (errors.Is(err, unix.EPERM) && threadExited(pid, tid)) {
				// The thread exited before it was stopped. The kernel
				// refuses to seize a zombie with EPERM.
				continue
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("tid %d: %w", tid, err))
				continue
			}
			threads = append(threads, thread)
		}
		if !newThreads {
			break
		}
	}
	return threads, errs
}

// threadExited tells whether the thread of the process has exited: it is a
// zombie that nobody has waited for yet, or it is gone.
func threadExited(pid, tid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/task/" + strconv.Itoa(tid) + "/stat")
	if err != nil {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH)
	}
	// The state is the field after the command name, which is in
	// parentheses and can have any character.
	i := bytes.LastIndexByte(stat, ')')
	return i >= 0 && i+2 < len(stat) && (stat[i+2] == 'Z' || stat[i+2] == 'X')
}

// pfUserWorker is the task flag PF_USER_WORKER of the kernel.
const pfUserWorker = 0x00004000

// userWorker tells whether the thread is a worker of the kernel in the
// thread group of the process, such as an io_uring thread or a vhost task.
// Such a thread never runs user code, so it has no code to inject into,
// and ptrace cannot read the code at its zero instruction pointer.
func userWorker(pid, tid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/task/" + strconv.Itoa(tid) + "/stat")
	if err != nil {
		return false
	}
	// The flags are field 9 of proc_pid_stat(5), the seventh field after
	// the command name.
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) < 7 {
		return false
	}
	flags, err := strconv.ParseUint(string(fields[6]), 10, 64)
	return err == nil && flags&pfUserWorker != 0
}

// afterSeize, if set, runs between the seize and the interrupt of a
// thread. Tests use it to make a signal arrive in that window.
var afterSeize func(tid int)

// afterCodeWrite, if set, runs after the injected code is written to a
// thread. Tests use it to exit in that window.
var afterCodeWrite func(tid int)

// stopThread seizes the thread and brings it into ptrace-stop.
func stopThread(tid int) (stoppedThread, error) {
	if err := unix.PtraceSeize(tid); err != nil {
		return stoppedThread{}, fmt.Errorf("seize: %w", err)
	}
	if afterSeize != nil {
		afterSeize(tid)
	}
	if err := unix.PtraceInterrupt(tid); err != nil {
		_ = ptraceDetach(tid, 0)
		return stoppedThread{}, fmt.Errorf("interrupt: %w", err)
	}
	var ws unix.WaitStatus
	if _, err := unix.Wait4(tid, &ws, unix.WALL, nil); err != nil {
		_ = ptraceDetach(tid, 0)
		return stoppedThread{}, fmt.Errorf("wait: %w", err)
	}
	if !ws.Stopped() {
		return stoppedThread{}, unix.ESRCH
	}
	thread := stoppedThread{tid: tid}
	if ws>>16 == 0 {
		// Signal-delivery-stop instead of the interrupt stop:
		// the signal must be delivered when the thread resumes.
		thread.sig = ws.StopSignal()
	}
	return thread, nil
}

// resumeThreads detaches the threads, delivering their pending signals.
func resumeThreads(threads []stoppedThread) {
	for _, thread := range threads {
		_ = ptraceDetach(thread.tid, thread.sig)
	}
}

// ptraceDetach detaches the thread and delivers sig to it if non-zero.
func ptraceDetach(tid int, sig unix.Signal) error {
	if _, _, errno := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_DETACH, uintptr(tid), 0, uintptr(sig), 0, 0); errno != 0 {
		return errno
	}
	return nil
}

// threadIDs returns the thread IDs of the process from /proc.
func threadIDs(pid int) ([]int, error) {
	entries, err := os.ReadDir("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		return nil, err
	}
	tids := make([]int, 0, len(entries))
	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		tids = append(tids, tid)
	}
	return tids, nil
}

// injectSetMempolicy executes set_mempolicy(mode, mask) in the thread,
// which must be in ptrace-stop, and restores its registers and code.
// Returns a signal that interrupted the injected call, if any.
func injectSetMempolicy(tid int, mode int, mask []uint64) (sig unix.Signal, err error) {
	var regs unix.PtraceRegs
	if err := unix.PtraceGetRegs(tid, &regs); err != nil {
		return 0, fmt.Errorf("get registers: %w", err)
	}
	origRegs := regs

	var origCode [8]byte
	if _, err := unix.PtracePeekData(tid, uintptr(regs.Rip), origCode[:]); err != nil {
		return 0, fmt.Errorf("read code: %w", err)
	}

	// Write the nodemask on the stack below the red zone.
	var maskAddr, maxnode uint64
	if len(mask) > 0 {
		maskAddr = (regs.Rsp - stackOffset) &^ 7
		maxnode = nodeMaskBits(mask)
		var word [8]byte
		for i, value := range mask {
			binary.LittleEndian.PutUint64(word[:], value)
			if _, err := unix.PtracePokeData(tid, uintptr(maskAddr)+uintptr(i*8), word[:]); err != nil {
				return 0, fmt.Errorf("write nodemask: %w", err)
			}
		}
	}

	// Replace the next instructions with "syscall; int3", keeping
	// the rest of the 8 bytes as they are. Exit waits until the code
	// and the registers are restored.
	code := origCode
	code[0], code[1], code[2] = 0x0f, 0x05, 0xcc
	mu := exitMu
	mu.RLock()
	if _, err := unix.PtracePokeData(tid, uintptr(regs.Rip), code[:]); err != nil {
		mu.RUnlock()
		return 0, fmt.Errorf("write code: %w", err)
	}
	if afterCodeWrite != nil {
		afterCodeWrite(tid)
	}
	defer func() {
		if _, e := unix.PtracePokeData(tid, uintptr(origRegs.Rip), origCode[:]); e != nil {
			err = errors.Join(err, fmt.Errorf("restore code: %w", e))
		}
		if e := unix.PtraceSetRegs(tid, &origRegs); e != nil {
			err = errors.Join(err, fmt.Errorf("restore registers: %w", e))
		}
		mu.RUnlock()
	}()

	regs.Rax = unix.SYS_SET_MEMPOLICY
	regs.Rdi = uint64(mode)
	regs.Rsi = maskAddr
	regs.Rdx = maxnode
	if err := unix.PtraceSetRegs(tid, &regs); err != nil {
		return 0, fmt.Errorf("set registers: %w", err)
	}
	if err := unix.PtraceCont(tid, 0); err != nil {
		return 0, fmt.Errorf("continue: %w", err)
	}
	var ws unix.WaitStatus
	for {
		if _, err := unix.Wait4(tid, &ws, unix.WALL, nil); err != nil {
			return 0, fmt.Errorf("wait: %w", err)
		}
		if !ws.Stopped() {
			return 0, errThreadExited
		}
		if ws>>16 != unix.PTRACE_EVENT_STOP || ws.StopSignal() != unix.SIGTRAP {
			break
		}
		// The interrupt of stopThread is still pending, because the
		// thread was in a signal-delivery-stop when it came. It is
		// no signal: run the injected call.
		if err := unix.PtraceCont(tid, 0); err != nil {
			return 0, fmt.Errorf("continue: %w", err)
		}
	}
	if ws>>16 != 0 || ws.StopSignal() != unix.SIGTRAP {
		return ws.StopSignal(), fmt.Errorf("injection interrupted by signal %d", ws.StopSignal())
	}

	var result unix.PtraceRegs
	if err := unix.PtraceGetRegs(tid, &result); err != nil {
		return 0, fmt.Errorf("get result: %w", err)
	}
	if result.Rax > 0xfffffffffffff000 {
		return 0, fmt.Errorf("set_mempolicy: %w", syscall.Errno(-result.Rax))
	}
	return 0, nil
}
