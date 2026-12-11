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

package dra

import (
	"reflect"
	"testing"
)

// TestEnvKeys checks that the first memory with a base key gets the base as
// its env key. The next memories with the same base get the suffixes _2,
// _3 and so on.
func TestEnvKeys(t *testing.T) {
	keys := envKeys{}
	var got []string
	for _, base := range []string{"C100E2E1", "REGION0", "C100E2E1", "DRAM", "C100E2E1"} {
		got = append(got, keys.next(base))
	}
	if want := []string{"C100E2E1", "REGION0", "C100E2E1_2", "DRAM", "C100E2E1_3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("keys %v", got)
	}
}
