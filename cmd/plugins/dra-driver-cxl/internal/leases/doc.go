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

// Package leases is the lease broker of the CXL memory driver. It manages
// the lease claims of pods (claims on the lease device of cxl.nri.io) and
// their sockets, and it serves the protocol of the cxl-request CLI on
// them. It creates the leases that running containers ask for, the
// companion claims and pods that hold the memory of the leases, and it
// releases what is left over.
//
// Lease (lease.go) and LeaseClaim (leaseclaim.go) are the objects. Their
// records and transition tables are state.Lease and state.LeaseClaim. The
// Broker (broker.go) owns them. The companion (companion.go) has the hooks
// that the drivers call while they prepare it. The identity code
// (identity.go) finds the container of a process that connects to a
// socket. docs/memory/cxl/states.md shows the states and their
// transitions.
package leases
