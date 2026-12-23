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

package policy

import (
	"errors"
	"reflect"
	"testing"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	specs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/pkg/resmgr/cache"
	system "github.com/containers/nri-plugins/pkg/sysfs"
)

// draBackend is a backend which only implements the DRA methods. Embedding the
// interface leaves the rest nil, which is fine as long as nothing calls them.
type draBackend struct {
	Backend

	edits []specs.ContainerEdits
	err   error

	claim     *resourceapi.ResourceClaim
	results   []resourceapi.DeviceRequestAllocationResult
	releaseID types.UID
	undo      bool
	claims    []types.UID
}

func (b *draBackend) AllocateClaim(
	claim *resourceapi.ResourceClaim,
	results []resourceapi.DeviceRequestAllocationResult,
) ([]specs.ContainerEdits, error) {
	b.claim, b.results = claim, results
	return b.edits, b.err
}

func (b *draBackend) ReleaseClaim(uid types.UID, undo bool) error {
	b.releaseID, b.undo = uid, undo
	return b.err
}

func (b *draBackend) Claims() ([]types.UID, error) {
	return b.claims, b.err
}

func TestAllocateClaim(t *testing.T) {
	claim := &resourceapi.ResourceClaim{}
	results := []resourceapi.DeviceRequestAllocationResult{{Device: "cpu-0"}}
	edits := []specs.ContainerEdits{{Env: []string{"CPUS=0"}}}
	backend := &draBackend{edits: edits}
	p := &policy{active: backend}

	got, err := p.AllocateClaim(claim, results)
	if err != nil {
		t.Fatalf("AllocateClaim() failed: %v", err)
	}
	if backend.claim != claim {
		t.Errorf("AllocateClaim() passed claim %v, expected %v", backend.claim, claim)
	}
	if len(backend.results) != 1 || backend.results[0].Device != results[0].Device {
		t.Errorf("AllocateClaim() passed results %v, expected %v", backend.results, results)
	}
	if len(got) != 1 || len(got[0].Env) != 1 || got[0].Env[0] != edits[0].Env[0] {
		t.Errorf("AllocateClaim() returned edits %v, expected %v", got, edits)
	}

	backend.err = errors.New("out of CPUs")
	if _, err := p.AllocateClaim(claim, results); !errors.Is(err, backend.err) {
		t.Errorf("AllocateClaim() returned error %v, expected %v", err, backend.err)
	}
}

func TestReleaseClaim(t *testing.T) {
	backend := &draBackend{}
	p := &policy{active: backend}

	if err := p.ReleaseClaim(types.UID("claim-uid"), true); err != nil {
		t.Fatalf("ReleaseClaim() failed: %v", err)
	}
	if backend.releaseID != types.UID("claim-uid") || !backend.undo {
		t.Errorf("ReleaseClaim() passed UID %q and undo %v, expected %q and true",
			backend.releaseID, backend.undo, "claim-uid")
	}

	backend.err = errors.New("no such claim")
	if err := p.ReleaseClaim(types.UID("claim-uid"), false); !errors.Is(err, backend.err) {
		t.Errorf("ReleaseClaim() returned error %v, expected %v", err, backend.err)
	}
}

func TestClaims(t *testing.T) {
	backend := &draBackend{claims: []types.UID{"a", "b"}}
	p := &policy{active: backend}

	got, err := p.Claims()
	if err != nil {
		t.Fatalf("Claims() failed: %v", err)
	}
	if !reflect.DeepEqual(got, backend.claims) {
		t.Errorf("Claims() returned %v, expected %v", got, backend.claims)
	}

	backend.err = ErrNoDRAClaims
	if _, err := p.Claims(); !errors.Is(err, ErrNoDRAClaims) {
		t.Errorf("Claims() returned error %v, expected %v", err, ErrNoDRAClaims)
	}
}

// updateBackend counts the resource updates it is asked for, and refuses them
// with err. It accepts everything else.
type updateBackend struct {
	Backend

	updates int
	err     error
}

func (b *updateBackend) UpdateResources(cache.Container) error {
	b.updates++
	return b.err
}

func (b *updateBackend) Name() string                                    { return "test" }
func (b *updateBackend) Reconfigure(any) error                           { return nil }
func (b *updateBackend) Sync([]cache.Container, []cache.Container) error { return nil }
func (b *updateBackend) AllocateResources(cache.Container) error         { return nil }
func (b *updateBackend) ReleaseResources(cache.Container) error          { return nil }
func (b *updateBackend) AllocateClaim(*resourceapi.ResourceClaim, []resourceapi.DeviceRequestAllocationResult) ([]specs.ContainerEdits, error) {
	return nil, nil
}
func (b *updateBackend) ReleaseClaim(types.UID, bool) error { return nil }

// noSystem and noContainers are enough for a policy to reconfigure.
type noSystem struct{ system.System }

func (noSystem) NodeIDs() []int { return nil }
func (noSystem) CPUIDs() []int  { return nil }

type noContainers struct{ cache.Cache }

func (noContainers) GetContainers() []cache.Container { return nil }

// pendingUpdate is a container with a pending resource update of cpu CPUs.
type pendingUpdate struct {
	cache.Container

	id  string
	cpu string
}

func (c *pendingUpdate) GetID() string { return c.id }
func (c *pendingUpdate) GetResourceUpdates() (v1.ResourceRequirements, bool) {
	return v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse(c.cpu)}}, true
}

// refusingPolicy returns a policy with a backend that refuses updates, and a
// function that asks the policy to update the container with the CPU request.
// The function returns how many updates have reached the backend.
func refusingPolicy(t *testing.T) (p Policy, backend *updateBackend, update func(id, cpu string) int) {
	t.Helper()
	backend = &updateBackend{err: errors.New("no room")}
	p = &policy{
		active:  backend,
		cache:   noContainers{},
		system:  noSystem{},
		refused: map[string]refusedUpdate{},
	}
	update = func(id, cpu string) int {
		err := p.UpdateResources(&pendingUpdate{id: id, cpu: cpu})
		if err != backend.err {
			t.Fatalf("UpdateResources(%s, %s) returned %v, want the error of the backend", id, cpu, err)
		}
		return backend.updates
	}
	return p, backend, update
}

func TestRefusedUpdateIsRemembered(t *testing.T) {
	_, _, update := refusingPolicy(t)

	if got := update("c0", "2"); got != 1 {
		t.Fatalf("the backend got %d updates, want 1", got)
	}
	// The same requirements in other units are the same update.
	if got := update("c0", "2000m"); got != 1 {
		t.Errorf("a repeated update reached the backend")
	}
	if got := update("c0", "3"); got != 2 {
		t.Errorf("another update of the container did not reach the backend")
	}
	// Refusing another container does not make the policy forget c0.
	if got := update("c1", "3"); got != 3 {
		t.Errorf("the update of another container did not reach the backend")
	}
	if got := update("c0", "3"); got != 3 {
		t.Errorf("a repeated update reached the backend after a refusal of another container")
	}
}

func TestRefusedUpdateIsForgotten(t *testing.T) {
	c := &pendingUpdate{id: "c1", cpu: "1"}
	for name, change := range map[string]func(p Policy, backend *updateBackend){
		"an accepted update": func(p Policy, backend *updateBackend) {
			backend.err = nil
			_ = p.UpdateResources(c)
		},
		"reconfiguration":     func(p Policy, _ *updateBackend) { _ = p.Reconfigure(nil) },
		"synchronization":     func(p Policy, _ *updateBackend) { _ = p.Sync(nil, nil) },
		"allocation":          func(p Policy, _ *updateBackend) { _ = p.AllocateResources(c) },
		"release":             func(p Policy, _ *updateBackend) { _ = p.ReleaseResources(c) },
		"claim allocation":    func(p Policy, _ *updateBackend) { _, _ = p.AllocateClaim(nil, nil) },
		"claim release":       func(p Policy, _ *updateBackend) { _ = p.ReleaseClaim("uid", false) },
		"a call of the owner": func(p Policy, _ *updateBackend) { p.ForgetRefusedUpdates() },
	} {
		t.Run(name, func(t *testing.T) {
			p, backend, update := refusingPolicy(t)
			err := backend.err
			update("c0", "2")
			if got := update("c0", "2"); got != 1 {
				t.Fatalf("a repeated update reached the backend")
			}
			change(p, backend)
			backend.err = err
			before := backend.updates
			if got := update("c0", "2"); got != before+1 {
				t.Errorf("the update did not reach the backend after %s", name)
			}
		})
	}
}
