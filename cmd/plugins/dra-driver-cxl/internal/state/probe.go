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

package state

import "time"

// Probe is the result of the address line probe of a local memdev whose
// memory aliases: offsets X and X+P reach the same memory, so only the first
// UsableSize bytes are distinct. From then on the driver makes the regions of
// the memdev with that size, and the publisher publishes it.
//
// Identity: the serial of the memdev. The key of the file is the serial in
// hex without 0x.
//
// States: none. A probe is a fact about the hardware, and the driver records
// it when a probe finds aliasing.
//
// Transitions: none. The driver never removes a probe. An operator removes
// the file to probe every memdev again.
//
// Invariants: UsableSize is a positive multiple of 256 MiB.
//
// Persistence: <plugin data dir>/localProbes.json, not the document. The file
// survives a reboot and a new document, so no start probes a memdev again.
//
// Locks and waits: the engine writes it in the queue of the memdev.
type Probe struct {
	// UsableSize is the number of distinct bytes the probe found.
	UsableSize uint64 `json:"usableSize"`
	// Result describes the aliasing.
	Result string `json:"result"`
	// Region is the region that was probed.
	Region string `json:"region"`
	// Time is when the probe ran.
	Time time.Time `json:"time"`
}
