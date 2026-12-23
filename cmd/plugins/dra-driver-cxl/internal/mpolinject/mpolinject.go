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

// Package mpolinject sets the NUMA memory policy of running processes
// by injecting a set_mempolicy system call into every thread of the
// process with ptrace. The processes must be ptraceable by the
// caller. Injection is implemented for linux/amd64 only.
//
// The injection is unsafe for threaded programs. It writes a syscall
// and an int3 instruction at the instruction pointer of each stopped
// thread, runs them and writes the code back. A task that shares the
// memory of the process and runs meanwhile can execute the written
// code and die of SIGTRAP: a thread that the injector could not stop,
// a thread that appeared after its last listing, or a child made with
// vfork, as posix_spawn and Go's os/exec make. If the target ignores
// SIGTRAP, or the thread blocks it, the int3 resets the action of SIGTRAP
// to the default and unblocks SIGTRAP in the thread. A handler of a thread
// that does not block SIGTRAP stays. A signal that arrives while a thread
// is stopped can be lost. A 32-bit process gets SIGILL or another system
// call. The nodemask is written below the stack pointer of each thread
// and stays there; on a stack that a runtime allocates, such as a
// goroutine stack, that can be other memory of the process. The wait for
// a thread to stop has no time limit: a thread in an uninterruptible
// sleep stalls the injection.
package mpolinject

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// ErrUnsupported is returned by SetMemoryPolicy on platforms without
// an injection implementation.
var ErrUnsupported = errors.New("memory policy injection is not supported on this platform")

// exitMu is held for reading while an injection has replaced the code of a
// thread, and Exit takes it for writing (a variable for tests).
var exitMu = new(sync.RWMutex)

// exitWait bounds the wait of Exit, because a thread can take long to run
// the injected call. A thread of a frozen cgroup, for example, runs it only
// after the cgroup is thawed (a variable for tests).
var exitWait = 5 * time.Second

// exit ends the process (a variable for tests).
var exit = os.Exit

// Exit ends the process with the status code. It waits for at most 5
// seconds until the injections that have replaced the code of a thread
// have restored it. The other injections wait until the process ends. The
// wait is needed because the kernel resumes the tracees of a tracer that
// exits as they are. A thread whose code is replaced then runs that code
// untraced and kills its process with SIGTRAP.
func Exit(code int) {
	mu, locked := exitMu, make(chan struct{})
	go func() {
		mu.Lock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(exitWait):
	}
	exit(code)
}

// maxNodes is the limit of the node IDs in a nodemask.
const maxNodes = 1024

// nodeMask returns the set_mempolicy nodemask of the nodes as 64-bit
// words.
func nodeMask(nodes []int) ([]uint64, error) {
	if len(nodes) == 0 {
		return nil, errors.New("no nodes")
	}
	maxNode := 0
	for _, node := range nodes {
		if node < 0 || node >= maxNodes {
			return nil, fmt.Errorf("invalid NUMA node %d", node)
		}
		maxNode = max(maxNode, node)
	}
	mask := make([]uint64, maxNode/64+1)
	for _, node := range nodes {
		mask[node/64] |= 1 << (node % 64)
	}
	return mask, nil
}

// nodeMaskBits returns the maxnode argument of set_mempolicy for the
// mask. The kernel reads one bit fewer than maxnode, so the argument is
// one more than the number of bits in the mask.
func nodeMaskBits(mask []uint64) uint64 {
	return uint64(len(mask)*64 + 1)
}
