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

package containers

import (
	"context"
	"fmt"
	"testing"

	"github.com/containerd/nri/pkg/api"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
)

// created returns a container of the pod that the runtime lists created.
func created(pod *api.PodSandbox, id, name string) *api.Container {
	ctr := testCtr(pod, id, name, 0)
	ctr.State = api.ContainerState_CONTAINER_CREATED
	return ctr
}

// noRecord fails the test if the table has a record of the container id.
func (e *env) noRecord(id string) {
	e.t.Helper()
	if c, ok := e.p.Record(id); ok {
		e.t.Fatalf("record of %s is left: %s %s", id, ctrText(c), c.Lifecycle)
	}
}

// TestLendNextToLeftover checks the lends of a container that the runtime
// lists next to a leftover of the same name. A runtime that restarted while
// it created a container can leave it behind created, and the kubelet then
// creates another. The lends must go to the one that runs, in whatever order
// the runtime lists the two, and the leftover must have no record.
func TestLendNextToLeftover(t *testing.T) {
	ctx := context.Background()
	pod := testPod("u1")
	for _, runs := range []bool{true, false} {
		for _, leftoverLast := range []bool{true, false} {
			t.Run(fmt.Sprintf("runs=%v,leftoverLast=%v", runs, leftoverLast), func(t *testing.T) {
				e := newEnv(t)
				e.proc(102, "kubepods/u1/c2", "0-1", "0-1")
				leftover := created(pod, "c1", "app")
				c2 := created(pod, "c2", "app")
				c2.Pid = 102
				if runs {
					c2.State = api.ContainerState_CONTAINER_RUNNING
				}
				ctrs := []*api.Container{leftover, c2}
				if leftoverLast {
					ctrs = []*api.Container{c2, leftover}
				}
				_, err := e.p.Synchronize(ctx, []*api.PodSandbox{pod}, ctrs)
				noErr(t, err)
				if !runs {
					// two created containers: none is dropped before one starts
					e.record("c1")
					e.startCtr(pod, c2)
				}
				e.noRecord("c1")
				e.noCallback(e.gone)

				noErr(t, e.p.LendNUMANode(ctx, "u1", "app", 2, "l1"))
				e.expectUpdates("c2 mems=0-2")
				noErr(t, e.p.RevokeNUMANode(ctx, "u1", "app", 2, "l1"))
				e.expectUpdates("c2 mems=0-1")

				// the later events of the leftover find no record
				_, err = e.p.StopContainer(ctx, pod, leftover)
				noErr(t, err)
				noErr(t, e.p.RemoveContainer(ctx, pod, leftover))
				e.noCallback(e.gone)
				if !e.p.Running("u1", "app") {
					t.Fatal("the running container is not running")
				}
				// the container ends: the leftover does not keep it running
				_, err = e.p.StopContainer(ctx, pod, c2)
				noErr(t, err)
				e.wait(e.gone, "u1", "app")
				if e.p.Running("u1", "app") {
					t.Fatal("a stopped container is running")
				}
			})
		}
	}
}

// TestLeftoverReplaced checks a container that the kubelet replaces while
// the plugin runs: a kubelet that restarts between the creation and the
// start of a container creates another one. The first one is dropped when
// the second starts, and its seeded lend goes with it.
func TestLeftoverReplaced(t *testing.T) {
	ctx := context.Background()
	e := newEnvWith(t, envOptions{fencing: "none", leases: []state.Lease{readyLease("l1", "u1", "app", 2)}})
	pod, other := testPod("u1"), testPod("u2")

	c1 := testCtr(pod, "c1", "app", 0)
	_, _, err := e.p.CreateContainer(ctx, pod, c1)
	noErr(t, err)
	if got := e.record("c1").Lends.nodes().String(); got != "2" {
		t.Fatalf("seeded lends of c1 %q, expected 2", got)
	}
	// the kubelet restarts and creates the container again
	c2 := e.run(pod, "c2", "app", 102, "0-2")
	e.noRecord("c1")
	e.noCallback(e.gone)
	if ref, ok := e.newest("u1", "app"); !ok || ref.ID != "c2" || ref.Lends.nodes().String() != "2" {
		t.Fatalf("newest %s", ctrText(ref))
	}

	// The lease is released: no record keeps its node as lent, so a new
	// container has the node as its own.
	noErr(t, e.p.RevokeNUMANode(ctx, "u1", "app", 2, "l1"))
	e.setLeases("u1", "app", 2)
	e.stub.taken()
	e.run(other, "d1", "db", 201, "0-2")
	if got := e.baseOf("u2", "db"); got != "0-2" {
		t.Fatalf("base of a new container %s, expected 0-2", got)
	}

	// the kubelet removes the leftover: no callback, c2 goes on
	_, err = e.p.StopContainer(ctx, pod, c1)
	noErr(t, err)
	noErr(t, e.p.RemoveContainer(ctx, pod, c1))
	e.noCallback(e.gone)
	_, err = e.p.StopContainer(ctx, pod, c2)
	noErr(t, err)
	e.wait(e.gone, "u1", "app")
	if e.p.Running("u1", "app") {
		t.Fatal("a stopped container is running")
	}
}

// TestLeftoverStaleLend checks that a lend that was seeded to a leftover
// does not stay after the release of its lease. Synchronize seeds the lend
// to both containers of the name, and the revoke reaches only one record.
func TestLeftoverStaleLend(t *testing.T) {
	ctx := context.Background()
	pod, other := testPod("u1"), testPod("u2")
	for _, leftoverLast := range []bool{true, false} {
		t.Run(fmt.Sprintf("leftoverLast=%v", leftoverLast), func(t *testing.T) {
			e := newEnvWith(t, envOptions{fencing: "none", leases: []state.Lease{readyLease("l1", "u1", "app", 2)}})
			e.proc(102, "kubepods/u1/c2", "0-2", "0-2")
			leftover := created(pod, "c1", "app")
			c2 := testCtr(pod, "c2", "app", 102)
			c2.State = api.ContainerState_CONTAINER_RUNNING
			ctrs := []*api.Container{leftover, c2}
			if leftoverLast {
				ctrs = []*api.Container{c2, leftover}
			}
			_, err := e.p.Synchronize(ctx, []*api.PodSandbox{pod}, ctrs)
			noErr(t, err)
			e.noRecord("c1")

			noErr(t, e.p.RevokeNUMANode(ctx, "u1", "app", 2, "l1"))
			e.setLeases("u1", "app", 2)
			e.stub.taken()
			e.run(other, "d1", "db", 201, "0-2")
			if got := e.baseOf("u2", "db"); got != "0-2" {
				t.Fatalf("base of a new container %s, expected 0-2", got)
			}
		})
	}
}
