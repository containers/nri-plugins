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

package fake

import (
	"os"
	"testing"
)

// TestRemoveNdRegionLinks checks that removing an nd region removes the nd bus
// links into that region, and keeps the links into a region whose name starts
// with the same text (region1 and region10).
func TestRemoveNdRegionLinks(t *testing.T) {
	f := New(t)
	for _, id := range []string{"1", "10"} {
		ns := ndRel("region"+id) + "/namespace" + id + ".0"
		f.mkdir(ns)
		f.LinkTo("bus/nd/devices/region"+id, ndRel("region"+id))
		f.LinkTo("bus/nd/devices/namespace"+id+".0", ns)
	}
	f.removeNdRegion("region1")
	for link, want := range map[string]bool{
		"region1": false, "namespace1.0": false, "region10": true, "namespace10.0": true,
	} {
		if _, err := os.Lstat(f.P("bus/nd/devices/" + link)); (err == nil) != want {
			t.Errorf("link %s: %v, expected it there: %v", link, err, want)
		}
	}
}
