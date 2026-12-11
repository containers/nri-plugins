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
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// publishing restarts the env's drivers with a publisher on a fake API
// server and starts publishing. It returns the API server after the server
// has the node's slice. The publisher stops at the end of the test.
func (e *driverEnv) publishing() *k8sfake.Clientset {
	e.t.Helper()
	client := resourceSliceTestClient(envNode, nil)
	e.client = client
	e.restart()
	ctx, cancel := context.WithCancel(context.Background())
	pub := e.pub
	pub.Start(ctx)
	e.t.Cleanup(func() {
		pub.Stop()
		cancel()
	})
	waitNodeResourceSlice(e.t, client, envNode, 5*time.Second, pubNames(pub.Devices())...)
	return client
}

// takeTrigger returns whether anyone asked for a rescan since the last call,
// and whether one of the requests was not periodic. It clears both flags.
func takeTrigger(p *Publisher) (asked, urgent bool) {
	p.triggerMu.Lock()
	defer p.triggerMu.Unlock()
	asked, urgent = p.pending, p.pendingUrgent
	p.pending, p.pendingUrgent = false, false
	select {
	case <-p.trigger:
	default:
	}
	return asked, urgent
}

// resourceSliceWrites returns the number of ResourceSlice creates, updates,
// patches and deletes that the API server received.
func resourceSliceWrites(client *k8sfake.Clientset) int {
	n := 0
	for _, a := range client.Actions() {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete", "delete-collection":
			if a.GetResource().Resource == "resourceslices" {
				n++
			}
		}
	}
	return n
}

// waitScans waits until scans counts at least want. It fails the test after
// 5 seconds.
func waitScans(t *testing.T, scans *atomic.Int32, want int32) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); scans.Load() < want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d scans, expected %d", scans.Load(), want)
		}
	}
}

// TestRequestsAskForRescan checks that a Prepare or Unprepare of either
// driver that commits a change to the records asks the publisher for a
// non-periodic rescan when it ends. The Prepare or Unprepare does not scan
// or publish itself. A refused Prepare, a Prepare of a prepared claim and
// an Unprepare of a claim without records commit nothing and ask for no
// rescan.
func TestRequestsAskForRescan(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec(), pmemSpec()}, poolSpec(serialPoolX))
	takeTrigger(e.pub)
	var scans atomic.Int32
	e.setOnScan(func() { scans.Add(1) })
	scanned := e.pub.LastScan()
	noAllocation := &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "u8", Name: "claim-u8", Namespace: envNS}}
	for _, step := range []struct {
		what string
		do   func()
		want bool
	}{
		{"a local Prepare", func() { e.mustPrepare(e.local, localClaim("u1", localDev, envBlockSize)) }, true},
		{"a Prepare of a prepared claim", func() { e.mustPrepare(e.local, localClaim("u1", localDev, envBlockSize)) }, false},
		{"a refused Prepare", func() { wantErrText(t, e.prepare(e.local, noAllocation).Err, "no allocation") }, false},
		{"a persistent Prepare", func() { e.mustPrepare(e.local, localClaim("u2", pmemDev, -device.SharesUnlimited, cfgBlock)) }, true},
		{"a DRAM Prepare", func() { e.mustPrepare(e.local, localClaim("u3", device.DRAMDeviceName, 64*mib)) }, true},
		{"a pool Prepare", func() { e.mustPrepare(e.pool, poolClaim("p1", "pooled0", poolExclusiveData)) }, true},
		{"a local Unprepare", func() { e.mustUnprepare(e.local, "u1") }, true},
		{"an Unprepare without records", func() { e.mustUnprepare(e.local, "u9") }, false},
		{"a pool Unprepare", func() { e.mustUnprepare(e.pool, "p1") }, true},
		{"a persistent Unprepare", func() { e.mustUnprepare(e.local, "u2") }, true},
		{"a DRAM Unprepare", func() { e.mustUnprepare(e.local, "u3") }, true},
	} {
		step.do()
		if asked, urgent := takeTrigger(e.pub); asked != step.want || urgent != step.want {
			t.Errorf("%s: rescan asked %v (not periodic %v), expected %v", step.what, asked, urgent, step.want)
		}
	}
	if n := scans.Load(); n != 0 || !e.pub.LastScan().Equal(scanned) {
		t.Fatalf("the requests scanned: %d scans, last scan %v (was %v)", n, e.pub.LastScan(), scanned)
	}
}

// TestUnchangedRescanWritesNoSlice checks the property that makes the
// rescan after every Prepare and Unprepare safe for scheduling on the node.
// A rescan whose devices did not change writes nothing to the API server. A
// write of the node's slice, even an equal one, would requeue the pods that
// kube-scheduler holds back on a device that a deleted claim still has in
// flight. Both drivers rescan after each Prepare and Unprepare. The driver
// writes the slice once, when it creates the slice. A later change of the
// devices updates the slice once.
func TestUnchangedRescanWritesNoSlice(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()}, poolSpec(serialPoolX))
	client := e.publishing()
	if n := resourceSliceWrites(client); n != 1 {
		t.Fatalf("%d writes of the slice at the start, expected its create", n)
	}
	var scans atomic.Int32
	e.setOnScan(func() { scans.Add(1) })
	e.mustPrepare(e.local, localClaim("u1", localDev, envBlockSize))
	waitScans(t, &scans, 1)
	e.mustPrepare(e.pool, poolClaim("p1", "pooled0", poolExclusiveData))
	waitScans(t, &scans, 2)
	e.mustUnprepare(e.local, "u1")
	waitScans(t, &scans, 3)
	e.mustUnprepare(e.pool, "p1")
	waitScans(t, &scans, 4)
	ctx := context.Background()
	e.pub.Rescan(ctx, false)
	e.pub.Rescan(ctx, true)
	// The controller syncs an update of the devices at once, so a write
	// would arrive within milliseconds.
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if n := resourceSliceWrites(client); n != 1 {
			t.Fatalf("%d writes of the slice after %d rescans of unchanged devices, expected none but its create", n, scans.Load())
		}
	}
	// The driver writes a change of the devices once.
	e.plugLocal(pmemSpec())
	e.pub.Trigger(ctx, false)
	waitNodeResourceSlice(t, client, envNode, 5*time.Second, device.DRAMDeviceName, device.LeaseDeviceName, localDev, pmemDev)
	if n := resourceSliceWrites(client); n != 2 {
		t.Fatalf("%d writes of the slice after a change of the devices, expected its create and one update", n)
	}
}

// TestUnprepareRepublishesWithoutRescan checks the last Unprepare of a
// memdev that claims use as shared but that the configuration does not list
// as shared any more, because the driver restarted with another
// configuration. The rescan that Unprepare asks for publishes the memdev
// again as an unshared one. No kernel event that the publisher sees and no
// other rescan is needed.
func TestUnprepareRepublishesWithoutRescan(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{sharedSpec()})
	e.setShared(serialShared)
	shared := MemdevDeviceName(serialShared)
	e.mustPrepare(e.local, localClaim("u1", shared, -1, cfgDax))
	// The configuration lists the memdev as unshared after publishing
	// restarts. The publisher hides it while claims use it as shared.
	e.mu.Lock()
	delete(e.shared, serialShared)
	e.mu.Unlock()
	client := e.publishing()
	e.pub.Rescan(context.Background(), false)
	waitNodeResourceSlice(t, client, envNode, 5*time.Second, device.DRAMDeviceName, device.LeaseDeviceName)
	e.mustUnprepare(e.local, "u1")
	waitNodeResourceSlice(t, client, envNode, 2*time.Second, device.DRAMDeviceName, device.LeaseDeviceName, shared)
	if d := e.pub.Published()[shared]; d == nil || d.Dev.(*Memdev).Shared {
		t.Fatalf("published %+v, expected the memdev unshared", d)
	}
}

// TestPoolPrepareRepublishesLocalSlice checks a Prepare by the pool driver
// of a memdev that the cxl.nri.io slice publishes as a local memdev,
// because no pool controller listed it. The rescan that the Prepare asks
// for republishes the slice without the memdev.
func TestPoolPrepareRepublishesLocalSlice(t *testing.T) {
	// The scans of cxl.nri.io find the pool device as a local memdev.
	e := newDriverEnv(t, []fake.MemdevSpec{poolSpec(serialPoolX)})
	client := e.publishing()
	pooled := MemdevDeviceName(serialPoolX)
	if got := nodeResourceSliceDevices(t, client, envNode); !slices.Contains(got, pooled) {
		t.Fatalf("slice %v without %s", got, pooled)
	}
	e.mustPrepare(e.pool, poolClaim("p1", "pooled0", poolExclusiveData))
	waitNodeResourceSlice(t, client, envNode, 2*time.Second, device.DRAMDeviceName, device.LeaseDeviceName)
	e.mustUnprepare(e.pool, "p1")
}

// TestPrepareBurstCoalescesRescans checks that a burst of Prepare calls
// causes a bounded number of rescans. One rescan runs when the burst
// starts, and one more covers every Prepare that ended while the first
// rescan ran.
func TestPrepareBurstCoalescesRescans(t *testing.T) {
	const burst = 8
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()})
	e.publishing()
	var scans atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseScan := func() { releaseOnce.Do(func() { close(release) }) }
	// A failed test frees the scan here, because this cleanup runs before
	// the Stop of publishing().
	t.Cleanup(releaseScan)
	e.setOnScan(func() {
		if scans.Add(1) == 1 {
			close(started)
			<-release
		}
	})
	e.mustPrepare(e.local, localClaim("u0", device.DRAMDeviceName, 64*mib))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no rescan after the Prepare")
	}
	for i := 1; i < burst; i++ {
		e.mustPrepare(e.local, localClaim(fmt.Sprintf("u%d", i), device.DRAMDeviceName, 64*mib))
	}
	releaseScan()
	waitScans(t, &scans, 2)
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if n := scans.Load(); n != 2 {
			t.Fatalf("%d rescans for a burst of %d Prepares, expected 2", n, burst)
		}
	}
	for i := 0; i < burst; i++ {
		e.mustUnprepare(e.local, fmt.Sprintf("u%d", i))
	}
}
