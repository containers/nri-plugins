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

// Package containers is the NRI plugin of the CXL driver. It keeps a record
// of every container on the node (Container) and manages the memory of each
// container in one of three ways: steered by the steering package, fenced,
// or left alone. The plugin also tracks the fenced NUMA nodes and lends NUMA
// nodes of CXL memory to running containers.
//
// The plugin is the only writer of the cpuset.mems of the containers that it
// does not steer. It computes the value in one place (wantMems) and writes
// it in one place (applyMems), under the update token. The Plugin type
// implements the NRI events, the fence for the device engine (Fence) and the
// lender for the lease broker and the companion claims (LendNUMANode,
// RevokeNUMANode).
//
// The container table is in memory. The store has the Steered records and
// the leases that seed the lends. The transition tables of
// Container.Lifecycle and Container.Management are in container.go and are
// rendered into docs/memory/cxl/states.md.
package containers
