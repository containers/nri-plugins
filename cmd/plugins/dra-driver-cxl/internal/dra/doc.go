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

// Package dra implements the kubelet plugins of the driver. One Plugin type
// has two instances: cxl.nri.io and the pool driver. They differ only in
// their SourceRules. cxl.nri.io serves the local memdevs, regions, DRAM and
// the lease device of the node, and it publishes the node's ResourceSlices.
//
// A Prepare of a claim stores one Preparation record per driver
// (internal/state). The record has a result for each allocation result: a
// grant on a memdev that the device engine realises, a region, the DRAM or
// the lease claim. The package also has the companion gate of lease claims,
// the CDI spec that it builds from the records, and the publisher of the
// node's ResourceSlices. The transition table of Preparation.State is in
// docs/memory/cxl/states.md.
package dra
