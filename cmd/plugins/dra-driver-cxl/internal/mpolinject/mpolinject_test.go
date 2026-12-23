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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNodeMask(t *testing.T) {
	mask, err := nodeMask([]int{0})
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, mask)

	mask, err = nodeMask([]int{1, 3, 64, 130})
	require.NoError(t, err)
	require.Equal(t, []uint64{0b1010, 1, 1 << 2}, mask)

	_, err = nodeMask(nil)
	require.Error(t, err)
	_, err = nodeMask([]int{-1})
	require.Error(t, err)
	_, err = nodeMask([]int{maxNodes})
	require.Error(t, err)
}

// TestNodeMaskBits passes one more bit than the mask has, because the
// kernel (get_nodes) reads maxnode-1 bits: with node 63 as the highest
// node, maxnode 64 would hide it.
func TestNodeMaskBits(t *testing.T) {
	for _, node := range []int{0, 63, 64, 127} {
		mask, err := nodeMask([]int{node})
		require.NoError(t, err)
		// the kernel reads maxnode-1 bits, node is bit number node
		require.Greater(t, nodeMaskBits(mask)-1, uint64(node), "node %d", node)
	}
}

// TestExitWaitBound calls Exit while an injection holds the lock, as one
// into a thread of a frozen cgroup does. Exit must end the process after
// exitWait.
func TestExitWaitBound(t *testing.T) {
	const wait = 10 * time.Millisecond
	exited := make(chan int, 1)
	mu := new(sync.RWMutex)
	origExit, origExitWait, origExitMu := exit, exitWait, exitMu
	exit, exitWait, exitMu = func(code int) { exited <- code }, wait, mu
	defer func() { exit, exitWait, exitMu = origExit, origExitWait, origExitMu }()

	mu.RLock()
	start := time.Now()
	Exit(4)
	require.GreaterOrEqual(t, time.Since(start), wait)
	require.Equal(t, 4, <-exited)
	mu.RUnlock()
}
