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

package provenance

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// TestPoolSlicesSerials checks ListPoolSerials. Only the slices of the pool
// driver count. The serial attribute may be unqualified or qualified, and
// the watcher skips invalid serials. The pool driver name can be set to
// another name. A failed list keeps the serials of the last list, reports
// them as known and reports the watcher as failing. A nil watcher knows
// that there are no serials.
func TestPoolSlicesSerials(t *testing.T) {
	client := fake.NewClientset(
		slice("pool", device.PoolDriverName, serialAttr("serial", "0xC1EE0001"), serialAttr("serial", "bogus"), nil),
		slice("other", "other.example.com", serialAttr("other.example.com/serial", "3238060770")),
		slice("node1", device.DriverName, serialAttr("serial", "0xc100e2e1")),
	)
	w := New(Options{Client: client, NodeName: testNode})
	ctx := context.Background()
	serials, known := w.ListPoolSerials(ctx)
	if !known || w.Failing() || !maps.Equal(serials, map[uint64]bool{0xc1ee0001: true}) {
		t.Fatalf("serials %v known %v failing %v", serials, known, w.Failing())
	}
	// Use another pool driver name.
	other := New(Options{Client: client, Driver: "other.example.com", NodeName: testNode})
	if serials, _ := other.ListPoolSerials(ctx); !maps.Equal(serials, map[uint64]bool{3238060770: true}) {
		t.Fatalf("serials of other.example.com %v", serials)
	}

	// An API failure keeps the serials of the last list.
	logs := klogtest.Capture(t, 4)
	client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	serials, known = w.ListPoolSerials(ctx)
	if !known || !w.Failing() || !serials[0xc1ee0001] {
		t.Fatalf("after a failed list: serials %v known %v failing %v", serials, known, w.Failing())
	}
	wantLogLine(t, logs(), "listing the ResourceSlices of pool controllers: apiserver unavailable; using the serials of the last list")

	var none *Watcher
	if serials, known := none.ListPoolSerials(ctx); serials != nil || !known || none.Failing() || none.Holding() {
		t.Fatalf("nil watcher: serials %v known %v", serials, known)
	}
	none.NotePrepared(map[uint64]bool{1: true})
	if pool, held := none.Gate(ctx, &kernel.Snapshot{}, map[uint64]bool{1: true}, nil); !pool[1] || held != nil {
		t.Fatalf("nil watcher: pool %v held %v", pool, held)
	}
}

// TestPoolSlicesFirstListFails checks the watcher before the first
// successful list. The serials are not known and the watcher is failing. It
// has only the remembered serials of pool devices. It holds a new memdev
// without expiry. After a successful list, the serials are known.
func TestPoolSlicesFirstListFails(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee0001")
	fail := true
	e.client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	serials, known := e.w.ListPoolSerials(t.Context())
	if known || !e.w.Failing() || len(serials) != 0 {
		t.Fatalf("serials %v known %v failing %v before the first successful list", serials, known, e.w.Failing())
	}
	wantLogLine(t, logs(), "listing the ResourceSlices of pool controllers: apiserver unavailable; no local memdev is published "+
		"until a list succeeds")
	e.plug(localSerial)
	e.wantHeld("never listed", localSerial)
	wantLogLine(t, logs(), holdingBack+" 0xc100e2e1 (mem0): it may be a pool device: the ResourceSlices "+
		"of pool controllers were never listed")
	e.advance(2 * MaxHold)
	e.wantHeld("never listed, later", localSerial)
	fail = false
	serials, known = e.w.ListPoolSerials(t.Context())
	if !known || e.w.Failing() || !maps.Equal(serials, map[uint64]bool{0xc1ee0001: true}) {
		t.Fatalf("serials %v known %v failing %v after the first successful list", serials, known, e.w.Failing())
	}
}

// TestHeldUntilPoolBack checks a new memdev that the watcher holds while a
// remembered pool has no slices. The memdev goes from UNKNOWN to HELD. At
// the next scan it is HELD again with its hold time kept. When the pool
// comes back without the memdev, the memdev becomes LOCAL.
func TestHeldUntilPoolBack(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(otherLocalSerial)
	e.wantHeld("pool-c missing", otherLocalSerial)
	wantLogLine(t, logs(), holdingBack+" 0xa1 (mem0): it may be a pool device: pools without "+
		"ResourceSlices: "+poolC)
	since := e.held(otherLocalSerial)
	e.advance(time.Minute)
	e.wantHeld("a minute later", otherLocalSerial)
	if got := e.held(otherLocalSerial); !got.Equal(since) {
		t.Fatalf("held since %v, expected %v", got, since)
	}
	if n := countLogLines(logs(), holdingBack+" 0xa1 (mem0)"); n != 1 {
		t.Fatalf("%d lines of the hold, expected 1", n)
	}
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c back")
	e.wantState(otherLocalSerial, state.ProvenanceLocal)
	wantLogLine(t, logs(), "provenance: publishing memdev 0xa1 (mem0) as a local memdev: no pool is missing now")
	wantLogLine(t, logs(), "provenance: memdev 0xa1 (mem0) is a local memdev")
	if r := e.record(otherLocalSerial); r == nil || r.State != state.ProvenanceLocal || r.Pool != "" || !r.LastSeen.Equal(e.now()) {
		t.Fatalf("record %+v", r)
	}
}

// held returns the time when the watcher first held the memdev with the
// serial. It fails the test if the memdev is not held.
func (e *watchEnv) held(serial uint64) time.Time {
	e.t.Helper()
	p := e.watched(serial)
	if p == nil || p.State != state.ProvenanceHeld || p.HeldSince.IsZero() {
		e.t.Fatalf("serial %#x is not held: %+v", serial, p)
	}
	return p.HeldSince
}

// TestHeldGone checks a held memdev that is detached before its hold ends.
// The watcher forgets the hold and commits nothing for it.
func TestHeldGone(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(otherLocalSerial)
	e.wantHeld("held", otherLocalSerial)
	e.unplug(otherLocalSerial)
	e.wantHeld("detached")
	e.wantState(otherLocalSerial, state.ProvenanceUnknown)
	if e.w.Holding() || e.record(otherLocalSerial) != nil {
		t.Fatal("the hold of a detached memdev is kept")
	}
}

// TestHeldBecomesPool checks a held memdev that the returning pool lists.
// The memdev becomes POOL with its pool, the watcher commits that durably,
// and the memdev is not held any more.
func TestHeldBecomesPool(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(sharedPoolSerial)
	e.wantHeld("held", sharedPoolSerial)
	e.publish("0xc1ee2001", "0xc1ae2001")
	_, _ = e.w.ListPoolSerials(t.Context())
	if r := e.st.Snapshot().ProvenanceOf(sharedPoolSerial); r == nil || r.State != state.ProvenancePool || r.Pool != poolC {
		t.Fatalf("record %+v", r)
	}
	e.wantHeld("listed")
	if rec := *e.watched(sharedPoolSerial); rec.State != state.ProvenancePool || !rec.HeldSince.IsZero() || rec.HeldReason != "" {
		t.Fatalf("entry %+v", rec)
	}
}

// TestLocalBecomesPool checks a LOCAL memdev that a pool slice lists later,
// and a serial that the pool driver prepares. Both become POOL, and the
// watcher logs a line for each. A POOL serial stays POOL when the watcher
// sees it again.
func TestLocalBecomesPool(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.plug(localSerial)
	e.plug(otherLocalSerial)
	e.wantHeld("local")
	e.wantState(localSerial, state.ProvenanceLocal)
	e.publish("0xc100e2e1")
	e.wantHeld("listed by pool-c")
	e.wantState(localSerial, state.ProvenancePool)
	wantLogLine(t, logs(), "provenance: memdev serial 0xc100e2e1 is a pool device now (in a ResourceSlice of "+poolC+")")
	if r := e.record(localSerial); r == nil || r.State != state.ProvenancePool || r.Pool != poolC {
		t.Fatalf("record %+v", r)
	}
	e.w.NotePrepared(map[uint64]bool{otherLocalSerial: true, 0xa2: true})
	wantLogLine(t, logs(), "provenance: memdev serial 0xa1 is a pool device now (prepared by the pool driver)")
	e.wantState(otherLocalSerial, state.ProvenancePool)
	e.wantState(0xa2, state.ProvenancePool)
	if r := e.st.Snapshot().ProvenanceOf(0xa2); r == nil || r.State != state.ProvenancePool || r.Pool != "" {
		t.Fatalf("record of a prepared serial %+v", r)
	}
	// The watcher sees the serial again. It refreshes LastSeen only after
	// refresh has passed since the change.
	changed := e.now()
	e.advance(time.Minute)
	e.wantHeld("seen again")
	e.wantState(localSerial, state.ProvenancePool)
	if seen := e.watched(localSerial).LastSeen; !seen.Equal(changed) {
		t.Fatalf("last seen %v, expected %v", seen, changed)
	}
	e.advance(refresh)
	e.wantHeld("seen a refresh later")
	if seen := e.watched(localSerial).LastSeen; !seen.Equal(e.now()) {
		t.Fatalf("last seen %v, expected %v", seen, e.now())
	}
	e.w.NotePrepared(nil)
	if e.w.prepared != nil {
		t.Fatalf("prepared %v", e.w.prepared)
	}
}

// TestAbsenceExpires checks the observed absence. The watcher forgets POOL
// and LOCAL serials, and also a pool, after Retention of observations that
// are at most observationGap apart. A longer gap starts the absence again.
func TestAbsenceExpires(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("first scan")
	e.publish()
	e.unplug(localSerial)
	// A day passes without observations, and then one observation runs.
	// The absence starts at that observation.
	e.advance(Retention + time.Hour)
	e.wantHeld("a day later")
	e.wantState(0xc1ee2001, state.ProvenancePool)
	e.wantState(localSerial, state.ProvenanceLocal)
	// The absence is observed, but with a gap.
	e.advance(observationGap + time.Second)
	e.wantHeld("after a gap")
	e.idle(Retention - time.Minute)
	e.wantState(0xc1ee2001, state.ProvenancePool)
	e.wantState(localSerial, state.ProvenanceLocal)
	e.idle(2 * time.Minute)
	e.wantState(0xc1ee2001, state.ProvenanceUnknown)
	e.wantState(localSerial, state.ProvenanceUnknown)
	out := logs()
	wantLogLine(t, out, "provenance: forgetting serial 0xc1ee2001 (pool true, observed absent since ")
	wantLogLine(t, out, "provenance: forgetting serial 0xc100e2e1 (pool false, observed absent since ")
	wantLogLine(t, out, "provenance: forgetting pool "+poolC+" (observed without ResourceSlices since ")
	recs, pools := e.records()
	if len(recs) != 0 || len(pools) != 0 {
		t.Fatalf("records %+v, pools %+v", recs, pools)
	}
}

// TestClaimEvidence checks how the watcher uses the node's pool claims. The
// serial of an attached claim is POOL with its pool. A claim that is
// attaching holds new memdevs without expiry. Failed attaches and claims of
// other nodes do not count. If the watcher cannot list the claims, it holds
// new memdevs for MaxHold.
func TestClaimEvidence(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.claim("attached", testNode, "c-shared0", "0xc1ae2001")
	e.claim("failed", testNode, "c-pooled1", "failed")
	e.claim("elsewhere", "node2", "c-pooled2", "")
	e.plug(localSerial)
	e.plug(sharedPoolSerial)
	e.wantHeld("first start")
	e.wantState(localSerial, state.ProvenanceLocal)
	if r := e.record(sharedPoolSerial); r == nil || r.State != state.ProvenancePool || r.Pool != poolC {
		t.Fatalf("record %+v", r)
	}
	e.claim("attaching", testNode, "c-pooled0", "")
	e.plug(otherLocalSerial)
	e.wantHeld("attach in flight", otherLocalSerial)
	wantLogLine(t, logs(), holdingBack+" 0xa1 (mem2): it may be a pool device: pool claims of the "+
		"node are not attached yet: "+testNS+"/attaching")
	e.advance(2 * MaxHold)
	e.wantHeld("attach in flight, later", otherLocalSerial)
	e.claim("attaching", testNode, "c-pooled0", "0xc1ee2001")
	e.wantHeld("attached")
	e.wantState(otherLocalSerial, state.ProvenanceLocal)

	// The watcher cannot list the claims.
	e.client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	e.plug(0xa2)
	e.wantHeld("claims not listable", 0xa2)
	out := logs()
	wantLogLine(t, out, "provenance: listing the pool claims of the node: apiserver unavailable")
	wantLogLine(t, out, holdingBack+" 0xa2 (mem3): it may be a pool device: the pool claims of the "+
		"node cannot be listed")
	e.advance(MaxHold)
	e.wantHeld("claims not listable, held for long enough")
	e.wantState(0xa2, state.ProvenanceLocal)
	// There is no new memdev, so the watcher does not list the claims.
	e.wantHeld("nothing new")
}

// TestLocalAfterClaimsNotListable checks that a memdev that became LOCAL
// after MaxHold while the pool claims could not be listed gets the evidence of
// the claims once they can be listed. The pool is missing, so no slice lists
// the memdev, and the claim that attached it is the only evidence.
func TestLocalAfterClaimsNotListable(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	var mu sync.Mutex
	failing := true
	e.client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	e.plug(0xa2)
	e.wantHeld("pool-c missing, claims not listable", 0xa2)
	e.advance(MaxHold)
	e.wantHeld("held for long enough")
	e.wantState(0xa2, state.ProvenanceLocal)
	e.claim("attached", testNode, "c-pooled1", "0xa2")
	mu.Lock()
	failing = false
	mu.Unlock()
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again to check the local memdev with the claims")
	}
	e.wantHeld("claims listable")
	e.wantState(0xa2, state.ProvenancePool)
	if e.w.retrying() {
		t.Fatal("the watch scans again after the claims were checked")
	}
}

// TestUnverifiedKeptUntilCommit checks that a memdev that became LOCAL while
// the pool claims could not be listed stays unverified when the claims are
// listed but the observation does not commit. The record stays LOCAL, and the
// next scan that commits makes it POOL.
func TestUnverifiedKeptUntilCommit(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	var mu sync.Mutex
	failing := true
	e.client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	e.plug(0xa2)
	e.wantHeld("pool-c missing, claims not listable", 0xa2)
	e.advance(MaxHold)
	e.wantHeld("held for long enough")
	e.wantState(0xa2, state.ProvenanceLocal)
	e.claim("attached", testNode, "c-pooled1", "0xa2")
	mu.Lock()
	failing = false
	mu.Unlock()
	restore := e.refuseCommits()
	e.scan()
	restore()
	e.wantState(0xa2, state.ProvenanceLocal)
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again after the commit failed")
	}
	e.wantHeld("commit works again")
	e.wantState(0xa2, state.ProvenancePool)
	if e.w.retrying() {
		t.Fatal("the watch scans again after the claims were checked")
	}
}

// TestLocalRecordsCheckedAtStart checks that the first scan after a restart
// checks the LOCAL records with the pool claims, also when the claims could
// not be listed before the restart, and stops when they were checked.
func TestLocalRecordsCheckedAtStart(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	failing := true
	var mu sync.Mutex
	e.client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	e.plug(0xa2)
	e.wantHeld("pool-c missing, claims not listable", 0xa2)
	e.advance(MaxHold)
	e.wantHeld("held for long enough")
	e.wantState(0xa2, state.ProvenanceLocal)
	e.restart()
	e.claim("attached", testNode, "c-pooled1", "0xa2")
	if !e.w.retrying() {
		t.Fatal("the watch does not check the LOCAL record after the restart")
	}
	e.wantHeld("claims not listable")
	e.wantState(0xa2, state.ProvenanceLocal)
	if !e.w.retrying() {
		t.Fatal("the watch stops before the claims were listed")
	}
	mu.Lock()
	failing = false
	mu.Unlock()
	e.wantHeld("claims listable")
	e.wantState(0xa2, state.ProvenancePool)
	if e.w.retrying() {
		t.Fatal("the watch scans again after the claims were checked")
	}
}

// TestLocalRecordOfGoneMemdevAtStart checks that a LOCAL record of a memdev
// that is not on the node does not keep the watch scanning.
func TestLocalRecordOfGoneMemdevAtStart(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local memdev")
	e.wantState(localSerial, state.ProvenanceLocal)
	e.unplug(localSerial)
	e.restart()
	e.wantHeld("memdev is gone")
	if e.w.retrying() {
		t.Fatal("the watch scans again for a memdev that is gone")
	}
}

// TestUnverifiedKeptWhileAttaching checks that a memdev that became LOCAL while
// the pool claims could not be listed stays unverified while a claim of the
// node is attaching without a serial. The claim may be the one that attaches
// it. The scan that sees the serial in the claim makes the memdev POOL.
func TestUnverifiedKeptWhileAttaching(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	var mu sync.Mutex
	failing := true
	e.client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	e.plug(0xa2)
	e.wantHeld("pool-c missing, claims not listable", 0xa2)
	e.advance(MaxHold)
	e.wantHeld("held for long enough")
	e.wantState(0xa2, state.ProvenanceLocal)
	e.claim("attaching", testNode, "c-pooled1", "")
	mu.Lock()
	failing = false
	mu.Unlock()
	e.scan()
	e.wantState(0xa2, state.ProvenanceLocal)
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again while a claim is attaching")
	}
	e.claim("attaching", testNode, "c-pooled1", "0xa2")
	e.wantHeld("claim attached")
	e.wantState(0xa2, state.ProvenancePool)
	if e.w.retrying() {
		t.Fatal("the watch scans again after the claims were checked")
	}
}

// TestPoolDeviceUsedByLocalClaims checks that the watcher logs the error
// once for a pool device that local claims use. The gate treats the device
// as a pool serial.
func TestPoolDeviceUsedByLocalClaims(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc100e2e1")
	e.plug(localSerial)
	serials, _ := e.w.ListPoolSerials(t.Context())
	local := map[uint64][]string{localSerial: {"u1"}}
	for range 2 {
		pool, held := e.w.Gate(t.Context(), e.devices(), serials, local)
		if !pool[localSerial] || len(held) != 0 {
			t.Fatalf("pool %v held %v", pool, held)
		}
	}
	const text = "provenance: memdev 0xc100e2e1 (mem0) is a pool device, but local claims use it: it is no longer " +
		"published, and no local claim is prepared on it; release the local claims ([u1]) and check its memory"
	if n := countLogLines(logs(), text); n != 1 {
		t.Fatalf("%d lines %q:\n%s", n, text, logs())
	}
	// A memdev that local claims use is local, also while a pool is missing.
	e.publish()
	e.plug(otherLocalSerial)
	_, held := e.w.Gate(t.Context(), e.devices(), nil, map[uint64][]string{otherLocalSerial: {"u2"}})
	if len(held) != 0 {
		t.Fatalf("held %v", held)
	}
	e.wantState(otherLocalSerial, state.ProvenanceLocal)
}

// TestCheckLocalRefusals checks CheckLocal, which makes a fresh list for
// the engine's guard. CheckLocal refuses a serial that a pool slice lists
// now, and it names the pool. The POOL record of the serial is in the
// snapshot when CheckLocal returns. CheckLocal lets three kinds of serial
// pass: a serial that the slices no longer list, a prepared serial and a
// held memdev. The engine reads their POOL and HELD records itself and
// refuses them. CheckLocal accepts a local memdev, and it accepts any
// serial on a nil watcher.
func TestCheckLocalRefusals(t *testing.T) {
	e := newWatchEnv(t)
	ctx := t.Context()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local")
	noErr(t, e.w.CheckLocal(ctx, localSerial))
	// Now pool-c lists the serial, before any scan.
	e.publish("0xc1ee2001", "0xc100e2e1")
	wantErr(t, e.w.CheckLocal(ctx, localSerial),
		"memdev 0xc100e2e1 is a pool device of "+poolC+": it is not used as a local memdev")
	snapshotState := func(serial uint64) state.ProvenanceState {
		if r := e.st.Snapshot().ProvenanceOf(state.Serial(serial)); r != nil {
			return r.State
		}
		return state.ProvenanceUnknown
	}
	if st := snapshotState(localSerial); st != state.ProvenancePool {
		t.Fatalf("a listed serial is %s in the snapshot", st)
	}
	e.publish()
	noErr(t, e.w.CheckLocal(ctx, localSerial))
	if st := snapshotState(localSerial); st != state.ProvenancePool {
		t.Fatalf("a remembered pool serial is %s in the snapshot", st)
	}
	// The pool driver prepares the serial.
	e.w.NotePrepared(map[uint64]bool{0xa2: true})
	noErr(t, e.w.CheckLocal(ctx, 0xa2))
	if st := snapshotState(0xa2); st != state.ProvenancePool {
		t.Fatalf("a prepared serial is %s in the snapshot", st)
	}
	e.plug(otherLocalSerial)
	e.wantHeld("held", otherLocalSerial)
	noErr(t, e.w.CheckLocal(ctx, otherLocalSerial))
	if st := snapshotState(otherLocalSerial); st != state.ProvenanceHeld {
		t.Fatalf("a held memdev is %s in the snapshot", st)
	}
	if err := (*Watcher)(nil).CheckLocal(ctx, localSerial); err != nil {
		t.Fatal(err)
	}
	// A watcher without the records does not find the serial in a list.
	fresh := New(Options{Client: e.client, NodeName: testNode})
	noErr(t, fresh.CheckLocal(ctx, localSerial))
}

// TestWatch checks the ticks of Watch. Watch asks for a non-periodic
// rescan at every ListRetry while the list fails, while a memdev is held,
// or while the last commit of a step failed. It asks for no rescan while
// none of these holds and a scan has covered the node. It asks for a
// periodic rescan after Poll passes without a scan. It ends when ctx ends.
func TestWatch(t *testing.T) {
	oldRetry, oldPoll := ListRetry, Poll
	t.Cleanup(func() { ListRetry, Poll = oldRetry, oldPoll })
	ListRetry = 5 * time.Millisecond

	var failing atomic.Bool
	listErr := errors.New("apiserver unavailable")
	var holding atomic.Bool
	client := fake.NewClientset()
	client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failing.Load() {
			return true, nil, listErr
		}
		return false, nil, nil
	})
	client.PrependReactor("list", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		if holding.Load() {
			return true, &resourcev1.ResourceClaimList{Items: []resourcev1.ResourceClaim{*poolClaim("attaching", testNode, "c-pooled0", "")}}, nil
		}
		return false, nil, nil
	})
	w := New(Options{Client: client, NodeName: testNode})
	ctx := t.Context()
	var mu sync.Mutex
	var calls []bool
	last := time.Now()
	scan := func() {
		serials, _ := w.ListPoolSerials(ctx)
		w.Gate(ctx, &kernel.Snapshot{Memdevs: []kernel.MemdevInfo{{Name: "mem0", Serial: otherLocalSerial}}}, serials, nil)
	}
	rescan := func(_ context.Context, periodic bool) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, periodic)
	}
	lastScan := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(calls)
	}
	// watch runs Watch until it has asked for two rescans. The want
	// argument says whether they are periodic. If Watch must not rescan,
	// there is no want, and watch runs Watch for 20 ticks.
	watch := func(what string, want ...bool) {
		t.Helper()
		mu.Lock()
		calls = nil
		mu.Unlock()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); w.Watch(ctx, rescan, lastScan) }()
		if len(want) == 0 {
			time.Sleep(20 * ListRetry)
		}
		for end := time.Now().Add(time.Minute); len(want) > 0 && count() < 2 && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		cancel()
		<-done
		mu.Lock()
		defer mu.Unlock()
		if len(want) == 0 && len(calls) != 0 {
			t.Fatalf("%s: rescans %v, expected none", what, calls)
		}
		if len(want) > 0 && len(calls) < 2 {
			t.Fatalf("%s: rescans %v, expected one at every tick", what, calls)
		}
		for _, periodic := range calls {
			if periodic != want[0] {
				t.Fatalf("%s: rescans %v, expected periodic %v", what, calls, want[0])
			}
		}
	}

	// The list fails.
	Poll = time.Hour
	failing.Store(true)
	scan()
	watch("list failing", false)
	// A memdev is held.
	failing.Store(false)
	holding.Store(true)
	scan()
	if !w.Holding() {
		t.Fatal("not holding")
	}
	watch("held", false)
	// Neither holds, and a scan has covered the node.
	holding.Store(false)
	scan()
	if w.Holding() || w.Failing() {
		t.Fatal("holding or failing")
	}
	watch("idle")
	// The last commit of an observation failed.
	w.mu.Lock()
	w.uncommitted["observation"] = true
	w.mu.Unlock()
	watch("commit failed", false)
	w.mu.Lock()
	delete(w.uncommitted, "observation")
	w.mu.Unlock()
	// No scan has run for Poll.
	Poll = 20 * time.Millisecond
	mu.Lock()
	last = time.Now().Add(-time.Second)
	mu.Unlock()
	watch("not scanned for Poll", true)
}

// TestCheckLocalListFails checks that a failed list of the pool
// ResourceSlices makes CheckLocal refuse a new local grant, so it fails
// closed. It refuses until a list succeeds again.
func TestCheckLocalListFails(t *testing.T) {
	e := newWatchEnv(t)
	ctx := t.Context()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local")
	var fail atomic.Bool
	e.client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail.Load() {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	fail.Store(true)
	wantErr(t, e.w.CheckLocal(ctx, localSerial), "the ResourceSlices of pool controllers cannot be listed (apiserver unavailable): "+
		"memdev 0xc100e2e1 is not used as a local memdev until a list succeeds")
	fail.Store(false)
	noErr(t, e.w.CheckLocal(ctx, localSerial))
}

// TestCheckLocalOwnList checks that CheckLocal decides on its own list. A
// list that started before CheckLocal and ends after it does not overwrite
// the record of CheckLocal's list. A slow list in a scan that missed the
// pool slice, or that succeeded while CheckLocal's list failed, lets no
// local use pass.
func TestCheckLocalOwnList(t *testing.T) {
	for _, tc := range []string{"listed", "failing"} {
		t.Run(tc, func(t *testing.T) {
			e := newWatchEnv(t)
			ctx := t.Context()
			e.publish("0xc100e2e1") // the serial of localSerial
			var calls atomic.Int32
			started, release, scanned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			list := e.w.listSlices
			e.w.listSlices = func(ctx context.Context) ([]resourcev1.ResourceSlice, error) {
				switch {
				case calls.Add(1) == 1: // the scan's list, without the pool slice
					close(started)
					<-release
					return nil, nil
				case tc == "failing":
					return nil, errors.New("apiserver unavailable")
				}
				return list(ctx)
			}
			go func() {
				defer close(scanned)
				e.w.ListPoolSerials(ctx)
			}()
			<-started
			// End the scan's list after the store records CheckLocal's list and
			// before CheckLocal decides.
			var once sync.Once
			endScan := func() {
				once.Do(func() {
					close(release)
					<-scanned
				})
			}
			commit := e.w.storeCommit
			e.w.storeCommit = func(ctx context.Context, d store.Durability, fn store.Func) error {
				endScan()
				return commit(ctx, d, fn)
			}
			err := e.w.CheckLocal(ctx, localSerial)
			endScan()
			if tc == "listed" {
				wantErr(t, err, "memdev 0xc100e2e1 is a pool device of "+device.PoolDriverName+"/pool-c: "+
					"it is not used as a local memdev")
			} else {
				wantErr(t, err, "the ResourceSlices of pool controllers cannot be listed (apiserver unavailable): "+
					"memdev 0xc100e2e1 is not used as a local memdev until a list succeeds")
			}
			e.w.mu.Lock()
			_, listed := e.w.serials[localSerial]
			failing := e.w.failing
			e.w.mu.Unlock()
			if listed != (tc == "listed") || failing != (tc == "failing") {
				t.Fatalf("recorded: listed %v, failing %v", listed, failing)
			}
		})
	}
}

// TestGateStaleLocalClassification checks that a Gate does not return the
// LOCAL classification of a serial that CheckLocal makes POOL after the
// gate read the records. The scan changes no record, so the gate has
// nothing to commit, and still it must return the serial as a pool device:
// the publisher would offer the pool memdev as a local one.
func TestGateStaleLocalClassification(t *testing.T) {
	e := newWatchEnv(t)
	ctx := t.Context()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local")
	e.wantState(localSerial, state.ProvenanceLocal)
	serials, _ := e.w.ListPoolSerials(ctx)
	// The gate reads the records, and then a local Prepare finds the serial
	// in a fresh list of slices. The gate reads the clock after the records.
	now := e.w.opts.Now
	e.w.opts.Now = func() time.Time {
		e.w.opts.Now = now
		e.publish("0xc1ee2001", "0xc100e2e1")
		wantErr(t, e.w.CheckLocal(ctx, localSerial),
			"memdev 0xc100e2e1 is a pool device of "+poolC+": it is not used as a local memdev")
		return now()
	}
	pool, _ := e.w.Gate(ctx, e.devices(), serials, nil)
	e.wantState(localSerial, state.ProvenancePool)
	if !pool[localSerial] {
		t.Fatalf("the gate returns pool devices %v, without the serial that became POOL meanwhile", pool)
	}
}

// TestGateStaleLocalFailedCommit checks that a Gate whose commit fails
// answers from the current records, not from the records that it read
// before CheckLocal made serials POOL. A LOCAL and a HELD memdev that
// became POOL meanwhile are both pool devices, and neither is held.
// Otherwise the publisher would offer the LOCAL one as a local memdev.
func TestGateStaleLocalFailedCommit(t *testing.T) {
	e := newWatchEnv(t)
	ctx := t.Context()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local")
	e.publish()
	e.plug(otherLocalSerial)
	e.wantHeld("pool-c missing", otherLocalSerial)
	e.wantState(localSerial, state.ProvenanceLocal)
	serials, _ := e.w.ListPoolSerials(ctx)
	// The gate reads the records, and then a local Prepare finds both serials
	// in a fresh list of slices. Then the store refuses the gate's commit.
	var restore func()
	now := e.w.opts.Now
	e.w.opts.Now = func() time.Time {
		e.w.opts.Now = now
		e.publish("0xc1ee2001", "0xc100e2e1", "0xa1")
		wantErr(t, e.w.CheckLocal(ctx, localSerial),
			"memdev 0xc100e2e1 is a pool device of "+poolC+": it is not used as a local memdev")
		restore = e.refuseCommits()
		return now()
	}
	pool, held := e.w.Gate(ctx, e.devices(), serials, nil)
	restore()
	e.wantState(localSerial, state.ProvenancePool)
	e.wantState(otherLocalSerial, state.ProvenancePool)
	if !pool[localSerial] || !pool[otherLocalSerial] || len(held) != 0 {
		t.Fatalf("the gate returns pool devices %v and held memdevs %v, but both serials became POOL after it read the records", pool, held)
	}
}

// TestOlderListNewerSerials checks a list that ends after a list that
// started later, whose commit failed. The older list misses a pool serial
// that only the newer one has seen. The Gate of the older list's scan and an
// older CheckLocal must still take the serial as a pool serial.
func TestOlderListNewerSerials(t *testing.T) {
	for _, older := range []string{"scan", "CheckLocal"} {
		t.Run(older, func(t *testing.T) {
			e := newWatchEnv(t)
			ctx := t.Context()
			e.plug(localSerial)
			var calls atomic.Int32
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			list := e.w.listSlices
			e.w.listSlices = func(ctx context.Context) ([]resourcev1.ResourceSlice, error) {
				if calls.Add(1) == 1 { // the older list, without the pool slice
					close(started)
					<-release
					return nil, nil
				}
				return list(ctx)
			}
			var serials map[uint64]bool
			var checkErr error
			go func() {
				defer close(done)
				if older == "scan" {
					serials, _ = e.w.ListPoolSerials(ctx)
				} else {
					checkErr = e.w.CheckLocal(ctx, localSerial)
				}
			}()
			<-started
			e.publish("0xc100e2e1") // the serial of localSerial
			restore := e.refuseCommits()
			_, known := e.w.ListPoolSerials(ctx)
			restore()
			close(release)
			<-done
			if !known {
				t.Fatal("the newer list failed")
			}
			if older == "CheckLocal" {
				wantErr(t, checkErr, "memdev 0xc100e2e1 is a pool device of "+poolC+": it is not used as a local memdev")
				return
			}
			pool, _ := e.w.Gate(ctx, e.devices(), serials, nil)
			if !pool[localSerial] {
				t.Fatalf("the gate returns pool devices %v, without the serial of the newer list", pool)
			}
			e.wantState(localSerial, state.ProvenancePool)
		})
	}
}
