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
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestRetryUnownedBindLeavesNamedTarget checks that the retry of an unowned
// stale lease bind leaves a target that a Prepare in progress has journaled
// in its intent. The Prepare finds the bind there and adopts it, so an
// unmount would leave the grant REALISED with nothing mounted. After the
// grant is gone, the next retry unmounts the bind.
func TestRetryUnownedBindLeavesNamedTarget(t *testing.T) {
	v := pmemEnv(t, "ext4")
	k := v.f.Kernel()
	target := unownedBind(t, v)
	// A Prepare has journaled the target of its bind.
	ref := state.GrantRef{Claim: "c"}
	journal := func(s state.GrantState, bindTarget string) {
		t.Helper()
		err := v.e.commit(context.Background(), func(r *state.Records) error {
			if g := r.Grant(ref); g != nil {
				g.State, g.Intent.BindTarget = s, bindTarget
				return nil
			}
			r.Grants = append(r.Grants, state.Grant{Ref: ref, Serial: serialP, State: s, Intent: state.Intent{BindTarget: bindTarget}})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	journal(state.GrantJournaled, target)
	v.e.addUnownedBind(target)
	v.e.retryUnownedBinds()
	if mi, _ := k.Mounted(target); mi == nil {
		t.Fatal("the retry unmounted the bind that a grant in progress names")
	}
	if len(v.e.unownedBinds) != 1 {
		t.Fatalf("the retry forgot the bind: %v", v.e.unownedBinds)
	}
	journal(state.GrantReleasing, target)
	v.e.retryUnownedBinds()
	if mi, _ := k.Mounted(target); mi != nil {
		t.Fatalf("the unowned bind is still mounted: %+v", mi)
	}
}

// TestUnbindStaleLeavesPreparedBind checks that the unmount of a stale lease
// bind leaves a target that a prepared grant lists. The retry checks the
// grants before it takes the engine lock, so a Prepare can make its grant
// REALISED with the bind in between.
func TestUnbindStaleLeavesPreparedBind(t *testing.T) {
	v := pmemEnv(t, "ext4")
	target := unownedBind(t, v)
	err := v.e.commit(context.Background(), func(r *state.Records) error {
		r.Grants = append(r.Grants, state.Grant{Ref: state.GrantRef{Claim: "c"}, Serial: serialP, State: state.GrantRealised,
			Intent: state.Intent{BindTarget: target}, Got: state.Got{Bind: &state.Bind{Target: target, State: state.BindBound}}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.e.unbindStale(target, v.e.staleMatcher(nil)); err == nil {
		t.Fatal("no error for the lease bind of a prepared grant")
	}
	if mi, _ := v.f.Kernel().Mounted(target); mi == nil {
		t.Fatal("the retry unmounted the lease bind of a prepared grant")
	}
}

// unownedBind mounts a lease bind whose node mount is gone, and returns its
// target.
func unownedBind(t *testing.T, v *env) string {
	t.Helper()
	v.f.Plug(fake.MemdevSpec{Serial: serialA})
	k := v.f.Kernel()
	gone := filepath.Join(v.dir, "gone")
	target := filepath.Join(v.dir, localDriver, "lease-fs", "lc3", "x")
	for _, dir := range []string{gone, target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.FSMount(filepath.Join(v.e.devRoot(), "pmem6"), gone, "ext4", true, nil); err != nil {
		t.Fatal(err)
	}
	if err := k.Mount(gone, target, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	if err := k.Unmount(gone); err != nil {
		t.Fatal(err)
	}
	return target
}
