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

// Package provenance tells which memdevs of the node are devices of a memory
// pool. It keeps a Provenance record for each serial (UNKNOWN, HELD, POOL or
// LOCAL). The Watcher fills the records from the pool driver's
// ResourceSlices and the pool claims of the node.
//
// The publisher of the node's ResourceSlices uses the records, so it never
// publishes a pool device or a held memdev as a local one. The device engine
// calls CheckLocal with a fresh list before it makes a local grant. The
// transition table of Provenance.State is in internal/state and
// docs/memory/cxl/states.md.
package provenance
