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

// Package kernel observes and changes the CXL kernel objects of a node:
// memdevs, the decoder stacks of their ports, regions, dax regions and dax
// devices, memory blocks and NUMA nodes, the persistent memory chain (nd
// region, namespaces, block devices), and the superblocks, mounts, binds and
// loop devices on those block devices.
//
// Observe returns a Snapshot of all of them with a typed state per object.
// The package has one definition of each derived fact:
//
//   - A region is hollow if it is not committed and has no target decoder
//     set (RegionHollow).
//   - A region is enabled if the cxl_region driver is bound to it
//     (RegionEnabled), and disabled otherwise. If the driver link cannot
//     be read, the region counts as enabled.
//   - A memory block is online if its state is not "offline" (BlockOnline).
//     A region or a dax device has online memory if one of the blocks wholly
//     in its memory is online.
//   - The NUMA node of a region is the target_node of a dax device of the
//     region that has memory. If there is none, it is the node of a memory
//     block of the region (RegionInfo.NUMANode).
//
// The operations of Kernel (EnableMemdev, CreateRegion, DestroyRegionInOrder,
// BindDax, OnlineBlocks, CreateFsdaxNamespace, Mount, ...) return typed
// errors (errors.go). The package never runs daxctl and never writes the
// new_id of kmem. It binds dax devices through the sysfs attributes of the
// dax bus, and it removes the id of a device from its driver after every
// bind.
//
// Waits poll with a deadline. Kernel events (Events) wake them early.
//
// A Kernel holds configuration only, and every call reads sysfs afresh. The
// package has one lock, daxBus (dax.go). It orders the dax bus operations
// that the kernel could deadlock on. The caller must serialize the other
// kernel operations of a process.
//
// Names: the observation of an object that the driver also keeps a record
// of has the suffix Info (MemdevInfo, RegionInfo, DaxDeviceInfo,
// MountInfo). The other objects keep the kernel's words (Port, DaxRegion,
// MemoryBlock, NUMANode, NdRegion, Namespace, BlockDevice, Superblock,
// LoopDevice).
//
// Each object file starts with a comment about the object: its purpose,
// identity, states, the transitions between the states (a Table next to the
// type), its invariants, and its waits. Package kernel/fake is the fake of
// the kernel's side of these objects, for tests.
package kernel
