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

package engine

import (
	"context"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// CoreFront is a front-end of the core model's node. It runs kubelet's
// requests for the slots' claims, as the DRA drivers do, over the store and
// the engine of each process start.
type CoreFront interface {
	// NewEngine returns the engine of a start with the options o. The
	// start's front-end works over this engine.
	NewEngine(o Options) (*Engine, error)
	// Recover recovers the records at a start and starts the front-end,
	// as the process does.
	Recover(ctx context.Context) error
	// Prepare and Unprepare run kubelet's request for the claim uid of a
	// slot and return its error.
	Prepare(sl CoreSlot, uid string) error
	Unprepare(sl CoreSlot, uid string) error
	// Check returns the violations of the front-end's invariants.
	Check() []string
}

// CoreSlot is a slot for claims in the core model. It has the memdev, how
// its claims use the memdev, and whether the claims are companions of a
// lease.
type CoreSlot struct {
	ID       string
	Serial   uint64
	Source   state.Source
	Kind     state.GrantKind
	Mode     state.Mode
	ReadOnly bool
	Lease    bool
}

// CoreMemdev is a memdev of the core model's node, with the row of the
// release policy that applies to its claims.
type CoreMemdev struct {
	Spec   fake.MemdevSpec
	Source state.Source
	Kind   state.GrantKind
}

// CoreMemdevs returns the memdevs of the core model's node.
func CoreMemdevs() []CoreMemdev {
	out := make([]CoreMemdev, 0, len(coreMemdevs))
	for _, d := range coreMemdevs {
		out = append(out, CoreMemdev{Spec: d.spec, Source: d.source, Kind: d.kind})
	}
	return out
}

// coreSlotOf returns the slot i as a front-end sees it.
func coreSlotOf(i int) CoreSlot {
	sl := &coreSlots[i]
	d := &coreMemdevs[sl.md]
	return CoreSlot{ID: sl.id, Serial: d.serial, Source: d.source, Kind: d.kind, Mode: sl.mode, ReadOnly: sl.readOnly, Lease: sl.lease}
}

// RunCoreModel runs the core model with the flags of TestCoreModel. The
// requests go through the front-end that newFront returns for the fake
// kernel and the node directory. The cuts count every store commit, and the
// front-end's checks run at every step.
func RunCoreModel(t *testing.T, newFront func(f *fake.Fake, dir string) CoreFront) {
	coreFront = true
	t.Cleanup(func() { coreFront = false })
	r := newCoreRun(t, newFront)
	if *coreReplay != "" {
		r.replay()
	} else {
		r.generate()
	}
	r.summary()
}
