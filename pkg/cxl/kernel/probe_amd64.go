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

//go:build amd64

package kernel

import (
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

const cacheFlushSupported = true

// probeFile maps the first size bytes of the file f shared and probes
// them (ProbeMemory).
func probeFile(f *os.File, size uint64) (*Aliasing, error) {
	if size > math.MaxInt {
		return nil, fmt.Errorf("%d bytes do not fit in the address space", size)
	}
	mem, err := unix.Mmap(int(f.Fd()), 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Munmap(mem) }()
	return ProbeMemory(mem), nil
}

// flushLine writes back and invalidates the cache line of addr (CLFLUSH).
//
//go:noescape
func flushLine(addr uintptr)

// memoryFence orders all loads and stores before it (MFENCE).
func memoryFence()
