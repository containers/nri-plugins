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

import "testing"

// TestPlanBudgetCoversRetry checks that the paths budget covers the whole
// plan. A plan that starts a new coverage round after a saturated search
// does not search again with the whole budget. The budget does not limit
// the search of one step, so the plan may evaluate a little more.
func TestPlanBudgetCoversRetry(t *testing.T) {
	cfg := testConfig(t, "tiny", true)
	const depth, maxPaths = 2, 300
	pl := newPlanner(newMbtModel(cfg), Coverage{W: [4]int{1, 0, 0, 0}}, depth, 1, 0)
	st := newState(cfg)
	resets := 0
	for i := 0; i < 400 && resets == 0; i++ {
		a, info := pl.plan(st, planBudget{MaxPaths: maxPaths})
		if info.Reset {
			resets++
			// the search of one step is not limited by the budget
			if limit := maxPaths + len(pl.mm.enabledActs(st)); info.Paths > limit {
				t.Fatalf("a plan with a new round evaluated %d paths, the budget is %d (+ one step %d)", info.Paths, maxPaths, limit-maxPaths)
			}
		}
		if !st.enabled(a) {
			break
		}
		next := st.apply(a)
		pl.mark(st, a, next)
		st = next
	}
	if resets == 0 {
		t.Skip("no plan started a new coverage round")
	}
}
