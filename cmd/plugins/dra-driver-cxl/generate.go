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

package main

// This renders the records and transition tables of internal/state, the
// invariants and the release policy of internal/engine, the records of
// internal/containers and the kernel object tables of pkg/cxl/kernel into
// the documentation. TestStatesFileIsCurrent fails when the file is stale.
//go:generate go run ./internal/statedoc -state internal/state -o ../../../docs/memory/cxl/states.md
