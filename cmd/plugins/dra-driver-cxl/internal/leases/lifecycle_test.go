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
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// A companion that cannot be created fails the lease and releases it. The
// client gets Failed with the error, and the release deletes a claim that
// the broker created before the pod failed.
func TestCompanionCreateFails(t *testing.T) {
	e := brokerEnv(t)
	var podFails atomic.Bool
	e.client.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if podFails.Load() {
			return true, nil, errors.New("quota exceeded")
		}
		return false, nil, nil
	})
	e.openClaim()
	e.start()
	// a companion claim of another node and a user pod have the name
	claim := companionClaim("000000a1")
	claim.Labels[device.NodeLabel] = "node2"
	_, err := e.client.ResourceV1().ResourceClaims(envNS).Create(context.Background(), claim, metav1.CreateOptions{})
	mustOK(t, err)
	_, err = e.client.CoreV1().Pods(envNS).Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: claim.Name, Namespace: envNS}}, metav1.CreateOptions{})
	mustOK(t, err)
	r, _ := e.call(api.Request{Op: api.OpRequest, Size: "64Mi"})
	if r.State != api.StateFailed || !strings.HasPrefix(r.Error, "creating companion claim demo/cxl-lease-000000a1: ") {
		t.Fatalf("response %+v", r)
	}
	e.waitState(r.Lease, state.LeaseNone)
	_, err = e.client.ResourceV1().ResourceClaims(envNS).Get(context.Background(), claim.Name, metav1.GetOptions{})
	mustOK(t, err)
	_, err = e.client.CoreV1().Pods(envNS).Get(context.Background(), claim.Name, metav1.GetOptions{})
	mustOK(t, err)

	podFails.Store(true)
	r, _ = e.call(api.Request{Op: api.OpRequest, Size: "64Mi"})
	if r.State != api.StateFailed || r.Error != "creating companion pod demo/cxl-lease-000000a2: quota exceeded" || r.Lease != "000000a2" {
		t.Fatalf("response %+v", r)
	}
	e.waitState(r.Lease, state.LeaseNone)
	e.wantGone(CompanionName("000000a2"))
}

// waitStored waits until the stored lease satisfies cond.
func (e *leaseEnv) waitStored(id string, cond func(l *state.Lease) bool) {
	e.t.Helper()
	for i := 0; i < 1000; i++ {
		if l := e.stored(id); l != nil && cond(l) {
			return
		}
		e.sleep()
	}
	e.t.Fatalf("lease %s: %+v", id, e.stored(id))
}

// A client that sends requests and never reads the responses does not
// hold the broker. A write that the full socket buffer blocks ends at its
// deadline, and so does Stop.
func TestStopWithAClientThatDoesNotRead(t *testing.T) {
	saved := writeTimeout
	writeTimeout = 200 * time.Millisecond
	// after the cleanup of the env, which stops the broker
	t.Cleanup(func() { writeTimeout = saved })
	e := brokerEnv(t)
	e.openClaim()
	e.start()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: e.sock(), Net: "unix"})
	mustOK(t, err)
	defer func() { _ = c.Close() }()
	// more responses than the socket buffer holds
	reqs := []byte(strings.Repeat(`{"op":"list"}`+"\n", 1<<15))
	go func() { _, _ = c.Write(reqs) }()
	time.Sleep(500 * time.Millisecond)
	stopped := make(chan struct{})
	go func() {
		e.b.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop waits for a client that does not read")
	}
}

// TestListenAgainOfAClosedClaim closes a lease claim while the reconcile
// listens again. The claim must get no socket from the snapshot that it
// had before its close, because nothing would stop that listener.
func TestListenAgainOfAClosedClaim(t *testing.T) {
	e := brokerEnv(t)
	e.openClaim()
	e.b.Stop()
	_ = e.st.Close()
	dir := filepath.Dir(e.sock())
	mustOK(t, os.RemoveAll(dir))
	mustOK(t, os.WriteFile(dir, []byte("x"), 0o600))
	e.boot()
	mustOK(t, os.Remove(dir))
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpenNoListener {
		t.Fatalf("lease claim %+v", c)
	}
	// listenAgain waits for b.mu while the close of the claim is committed
	e.b.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.b.listenAgain()
	}()
	time.Sleep(100 * time.Millisecond)
	// this does not use b.commit, because that takes b.mu
	mustOK(t, e.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.LeaseClaims = slices.DeleteFunc(doc.LeaseClaims, func(c state.LeaseClaim) bool { return c.UID == envLeaseClaim })
		return nil
	}))
	e.b.mu.Unlock()
	<-done
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	if e.b.listeners[envLeaseClaim] != nil {
		t.Fatal("a listener of a lease claim that is not recorded")
	}
}

// A lease claim whose socket does not start at a start is
// OPEN_NO_LISTENER. Its next Prepare or the reconcile starts the socket.
func TestRelistenFails(t *testing.T) {
	e := brokerEnv(t)
	e.openClaim()
	e.b.Stop()
	_ = e.st.Close()
	dir := filepath.Dir(e.sock())
	mustOK(t, os.RemoveAll(dir))
	mustOK(t, os.WriteFile(dir, []byte("x"), 0o600))
	e.boot()
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpenNoListener {
		t.Fatalf("lease claim %+v", c)
	}
	e.start()
	mustOK(t, os.Remove(dir))
	e.openClaim()
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpen {
		t.Fatalf("lease claim %+v", c)
	}
	if resp, _ := e.call(api.Request{Op: api.OpList}); resp.Error != "" {
		t.Fatalf("list %+v", resp)
	}
	// a start whose listen fails again
	e.b.Stop()
	_ = e.st.Close()
	mustOK(t, os.RemoveAll(dir))
	mustOK(t, os.WriteFile(dir, []byte("x"), 0o600))
	e.boot()
	e.b.Stop()
	_ = e.st.Close()
	e.boot()
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpenNoListener {
		t.Fatalf("lease claim %+v", c)
	}
	// the reconcile listens again once it can
	e.b.reconcile()
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpenNoListener {
		t.Fatalf("lease claim after a failed listen of the reconcile %+v", c)
	}
	mustOK(t, os.Remove(dir))
	e.b.reconcile()
	if c := e.st.Snapshot().LeaseClaim(envLeaseClaim); c == nil || c.State != state.LeaseClaimOpen {
		t.Fatalf("lease claim after the reconcile %+v", c)
	}
	e.start()
	if resp, _ := e.call(api.Request{Op: api.OpList}); resp.Error != "" {
		t.Fatalf("list %+v", resp)
	}
}

// A lease that is released while its creation runs gets no companion. The
// creation is held after the companion claim and before the pod, and
// release --all removes the lease meanwhile. The broker deletes what the
// creation still creates, so no claim and pod stay for the next reconcile.
func TestReleasedWhileCreating(t *testing.T) {
	e := brokerEnv(t)
	held, resume := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	var once sync.Once
	e.afterCommit = func() {
		if !armed.Load() {
			return
		}
		// the commit of the claim's spec hash
		if l := e.st.Snapshot().Lease("000000a1"); l != nil && l.SpecHash != "" && l.State == state.LeaseCreating {
			once.Do(func() {
				close(held)
				<-resume
			})
		}
	}
	e.restart()
	e.openClaim()
	e.start()
	armed.Store(true)
	done := e.async(api.Request{Op: api.OpRequest, Size: "64Mi"})
	<-held
	if got := e.callAt(envLeaseClaim, api.Request{Op: api.OpRelease, All: true, Wait: "0s"}); got.Error != "" {
		t.Fatalf("release --all %+v", got)
	}
	e.waitState("000000a1", state.LeaseNone)
	close(resume)
	r := <-done
	if r.State != api.StateReleased {
		t.Fatalf("response %+v", r)
	}
	e.wantGone(CompanionName("000000a1"))
}
