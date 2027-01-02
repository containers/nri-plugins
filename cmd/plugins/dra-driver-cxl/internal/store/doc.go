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

// Package store keeps the one persistent document of the CXL DRA driver,
// state.json in the plugin data directory of cxl.nri.io. The document has the
// records of package state (Preparation, Grant, Memdev, Region, Provenance,
// ListedPool, Lease, LeaseClaim, Steered). docs/memory/cxl/states.md
// documents their states.
//
// A commit is a pure function that the store applies to a copy of the
// document. One writer goroutine applies the pending commits in groups. It
// writes each group once before readers see it: a synced temporary file, a
// link from the current file to state.json.prev, a rename and a synced
// directory. Durable commits wait for that write. Lazy commits wait only for
// their application. A commit whose context ends before the writer takes it
// is withdrawn. A taken commit waits for its outcome, so a failed commit
// means that the change did not happen. A failed write discards the group, so
// the snapshot is never ahead of the disk. A failed sync of the directory is
// the one case where the disk may be ahead. The discarded group may be
// visible in state.json, but state.json.prev still holds the last
// acknowledged document. The next write replaces state.json only and keeps
// state.json.prev, so a recovery from a damaged state.json gets the last
// acknowledged document. An unacknowledged document in state.json is
// harmless because the store commits a record before the kernel objects that
// it names are made.
// At every start, the store syncs the data directory and its parent, because
// the last process may have stopped before it synced them.
//
// The store decodes the document strictly. An unknown field, another schema,
// data after the document, a missing generation or boot id, a state that a
// stored record may not have or an unknown value (state.CheckStates) make
// the document undecodable. So a record field that a later build adds makes
// an older build start LOST. Drain the node's claims before a rollback. When
// neither state.json nor state.json.prev decodes, the store is LOST and
// refuses every commit. At a load in another boot, the store changes the
// records as a reboot requires.
package store
