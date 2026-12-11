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

package fsm

import (
	"flag"
	"sync"
	"sync/atomic"
)

// Rows holds the table rows that Apply applied while CountRows was
// counting. A test can use it to see which rows its tests exercised.
type Rows struct {
	mu      sync.Mutex
	applied map[string]map[int]bool
}

// counting is the Rows that Apply adds its rows to. It is nil if nothing
// counts.
var counting atomic.Pointer[Rows]

// CountRows returns a new Rows and makes every Apply in the process add
// its row to it. The new Rows does not have the rows that Apply applied
// before the call.
func CountRows() *Rows {
	r := &Rows{applied: map[string]map[int]bool{}}
	counting.Store(r)
	return r
}

// WholeTestRun returns true if the test binary runs all of its tests. Only
// then does a row that no test applied show a gap in the tests. The result
// is false if any of the flags -test.run, -test.skip and -test.list is
// set.
func WholeTestRun() bool {
	for _, name := range []string{"test.run", "test.skip", "test.list"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return false
		}
	}
	return true
}

// add records that row of the table of field of object was applied.
func (r *Rows) add(object, field string, row int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name := object + "." + field
	if r.applied[name] == nil {
		r.applied[name] = map[int]bool{}
	}
	r.applied[name][row] = true
}

// Applied returns true if Apply applied the row of the table of field of
// object.
func (r *Rows) Applied(object, field string, row int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied[object+"."+field][row]
}

// Unapplied returns the indexes of the table rows that Apply did not
// apply.
func (r *Rows) Unapplied(t TableText) []int {
	var out []int
	for i := range t.Rows {
		if !r.Applied(t.Object, t.Field, i) {
			out = append(out, i)
		}
	}
	return out
}
