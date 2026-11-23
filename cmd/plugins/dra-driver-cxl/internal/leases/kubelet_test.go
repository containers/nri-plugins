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

package leases

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// synced returns the value of the sync annotation of the companion pod of
// the lease, "" for none.
func (e *leaseEnv) synced(id string) string {
	e.t.Helper()
	pod, err := e.client.CoreV1().Pods(envNS).Get(context.Background(), CompanionName(id), metav1.GetOptions{})
	mustOK(e.t, err)
	return pod.Annotations[syncAnnotation]
}

// waitSynced waits until the sync annotation of the companion pod of the
// lease differs from old and returns it.
func (e *leaseEnv) waitSynced(id, old string) string {
	e.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		if v := e.synced(id); v != old {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("the companion pod of lease %s was not synced", id)
	return ""
}

// When the kubelet registers a driver, the broker makes it sync the
// companion pods of the leases that wait for a Prepare of that driver, also
// those of an earlier process of the driver. The kubelet could not prepare
// them while the driver was down, and without the sync it would try again
// only after a minute or more.
func TestRegistrationSyncsCompanions(t *testing.T) {
	e := brokerEnv(t)
	e.openClaim()
	e.start()
	ready := e.readyNUMA()
	resp, _ := e.call(api.Request{Op: api.OpRequest, Size: "256Mi", Source: api.SourceLocal, Wait: "0s"})
	if resp.Error != "" || resp.State != api.StatePending {
		t.Fatalf("response %+v", resp)
	}
	pending := resp.Lease

	// the driver restarts
	e.restart()
	e.start()
	e.sleep()
	if v := e.synced(pending); v != "" {
		t.Fatalf("synced before the registration: %q", v)
	}
	e.b.KubeletRegistered(device.DriverName)
	first := e.waitSynced(pending, "")

	// the kubelet restarts while the lease is lending
	e.edit(func(r *state.Records) { r.Lease(pending).State = state.LeaseLending })
	e.b.KubeletRegistered(device.DriverName)
	second := e.waitSynced(pending, first)

	// The lease is local, so it does not wait for the pool driver. A ready
	// lease waits for nothing.
	e.b.syncCompanions(device.PoolDriverName)
	if v := e.synced(pending); v != second {
		t.Fatalf("a local lease is synced for the pool driver: %q, was %q", v, second)
	}
	if v := e.synced(ready); v != "" {
		t.Fatalf("the companion of a ready lease is synced: %q", v)
	}
}
