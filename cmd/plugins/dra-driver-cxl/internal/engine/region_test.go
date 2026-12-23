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
	"strings"
	"testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestCreateRegionNeedsNextName checks that createRegion refuses to create a region when the name of the next region
// is unreadable. The driver cannot note the region before cxl create-region
// then, and a stop after the command would leave a region that no record
// names. The Prepare fails with no command and no record, and it succeeds
// when the root decoder offers the name again.
func TestCreateRegionNeedsNextName(t *testing.T) {
	v := newEnv(t, fake.MemdevSpec{Serial: serialL, Ram: gib})
	req := localReq("l1", 0, serialL, state.ModeDax, state.KindLocal, 128*mib)
	attr := "devices/platform/ACPI0017:00/root0/decoder0.0/create_ram_region"
	next := v.f.Read(attr)
	v.f.Remove(attr)

	before := v.f.Commands()
	err := v.prepare(localDriver, "l1", req)
	if err == nil || !strings.Contains(err.Error(), "create_ram_region") {
		t.Fatalf("error %v, want the unreadable name of the next region", err)
	}
	if cmds := v.f.CommandsSince(before); strings.Contains(cmds, "create-region") {
		t.Fatalf("a region created without a note:\n%s", cmds)
	}
	wantPreparation(t, v, localDriver, "l1", "")
	v.clean("next name unreadable")

	v.f.Write(attr, next)
	v.mustPrepare(localDriver, "l1", req)
	v.mustUnprepare(localDriver, "l1")
	v.clean("next name readable again")
}
