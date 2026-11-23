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
	"slices"
	"testing"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
)

// These tests cover the steps of the records when the commit fails. A
// change of a step whose commit fails did not happen. The records that the
// watcher reads stay as they were, and the scan answers from them, so it
// does not publish a memdev without a POOL or LOCAL record. The watcher
// does not log the line about the change, and the next scan takes the step
// again.

// TestFailedCommitPool checks notePool when its commit fails. The test uses
// a LOCAL serial that a pool slice lists and a serial that the pool driver
// prepares, while the writes fail. The list and the scan treat the listed
// serial as a pool serial, but its record stays LOCAL, and no POOL record
// of either serial is read. The watcher logs the error instead of the
// change. After the slice is gone, the serial is local again. The watch
// scans at every tick until the next list commits the change.
func TestFailedCommitPool(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	ctx := t.Context()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local")
	e.wantState(localSerial, state.ProvenanceLocal)
	gen := e.generation()
	restore := e.loseWrites()
	e.publish("0xc1ee2001", "0xc100e2e1")
	serials, _ := e.w.ListPoolSerials(ctx)
	pool, held := e.w.Gate(ctx, e.devices(), serials, nil)
	if !serials[localSerial] || !pool[localSerial] || len(held) != 0 {
		t.Fatalf("listed serials %v, pool %v, held %v", serials, pool, held)
	}
	e.w.NotePrepared(map[uint64]bool{0xa2: true})
	e.wantState(localSerial, state.ProvenanceLocal)
	e.wantState(0xa2, state.ProvenanceUnknown)
	if ps := e.w.RecordedPoolSerials(); ps[localSerial] || ps[0xa2] {
		t.Fatalf("serials of pool devices %v without their commit", ps)
	}
	if g := e.generation(); g != gen {
		t.Fatalf("generation %d, expected %d", g, gen)
	}
	out := logs()
	wantLogLine(t, out, "provenance: writing "+e.name()+": "+errDisk.Error())
	if n := countLogLines(out, "is a pool device now"); n != 0 {
		t.Fatalf("%d lines of a change not committed:\n%s", n, out)
	}
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again")
	}
	e.publish("0xc1ee2001")
	serials, _ = e.w.ListPoolSerials(ctx)
	if pool, held := e.w.Gate(ctx, e.devices(), serials, nil); pool[localSerial] || held[localSerial] {
		t.Fatalf("the slice gone: pool %v, held %v", pool, held)
	}
	// Run the next scan of the publisher. It notes the prepared serials,
	// lists the slices and observes the memdevs.
	restore()
	e.publish("0xc1ee2001", "0xc100e2e1")
	e.w.NotePrepared(map[uint64]bool{0xa2: true})
	e.wantHeld("written")
	e.wantState(localSerial, state.ProvenancePool)
	e.wantState(0xa2, state.ProvenancePool)
	e.publish("0xc1ee2001")
	serials, _ = e.w.ListPoolSerials(ctx)
	if pool, _ := e.w.Gate(ctx, e.devices(), serials, nil); !pool[localSerial] {
		t.Fatalf("the slice gone after the commit: pool %v", pool)
	}
	wantLogLine(t, logs(), "provenance: memdev serial 0xc100e2e1 is a pool device now (in a ResourceSlice of "+poolC+")")
	if e.w.retrying() {
		t.Fatal("the watch scans again after the commit")
	}
}

// TestFailedCommitHold checks hold when its commit fails. A new memdev
// while a pool is missing is not published. It has no HELD record, the
// watch does not count it as held, and its hold time does not run.
// CheckLocal refuses it as long as it has no record. The hold starts at the
// scan that commits it.
func TestFailedCommitHold(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(otherLocalSerial)
	restore := e.loseWrites()
	e.wantHeld("held, not committed", otherLocalSerial)
	e.wantState(otherLocalSerial, state.ProvenanceUnknown)
	if e.w.Holding() {
		t.Fatal("a hold without its commit")
	}
	out := logs()
	if n := countLogLines(out, holdingBack); n != 0 {
		t.Fatalf("%d lines of a hold not committed:\n%s", n, out)
	}
	wantLogLine(t, out, "provenance: writing "+e.name()+": "+errDisk.Error())
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again")
	}
	// No HELD record tells the engine's guard of the hold, so CheckLocal
	// refuses the memdev.
	wantErr(t, e.w.CheckLocal(t.Context(), otherLocalSerial),
		"memdev 0xa1 is new, and its source could not be recorded: it is not used as a local memdev until a scan records it")
	noErr(t, e.w.CheckLocal(t.Context(), localSerial))
	e.advance(MaxHold)
	e.wantHeld("held, not committed, a MaxHold later", otherLocalSerial)
	restore()
	e.wantHeld("held", otherLocalSerial)
	noErr(t, e.w.CheckLocal(t.Context(), otherLocalSerial))
	if since := e.held(otherLocalSerial); !since.Equal(e.now()) {
		t.Fatalf("held since %v, expected %v", since, e.now())
	}
	wantLogLine(t, logs(), holdingBack+" 0xa1 (mem0)")
	if !e.w.Holding() || e.w.retrying() {
		t.Fatalf("holding %v, retrying %v", e.w.Holding(), e.w.retrying())
	}
}

// TestFailedCommitLocal checks noteLocal when its commit fails. A new
// memdev without doubt is not published while the store refuses its
// commit. A lost lazy write publishes the memdev without a LOCAL record,
// so a later doubt holds it as a new memdev.
func TestFailedCommitLocal(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	restore := e.refuseCommits()
	e.plug(localSerial)
	e.wantHeld("not committed", localSerial)
	e.wantState(localSerial, state.ProvenanceUnknown)
	if e.w.Holding() || !e.w.retrying() {
		t.Fatalf("holding %v, retrying %v", e.w.Holding(), e.w.retrying())
	}
	out := logs()
	if n := countLogLines(out, "is a local memdev"); n != 0 {
		t.Fatalf("%d lines of a change not committed:\n%s", n, out)
	}
	wantLogLine(t, out, "provenance: writing "+e.name()+": "+errDisk.Error())
	restore()
	restore = e.loseWrites()
	e.wantHeld("published, write lost")
	e.wantState(localSerial, state.ProvenanceUnknown)
	restore()
	e.publish()
	e.wantHeld("pool-c missing", localSerial)
}

// TestFailedCommitExpire checks the expiries when their commits fail. A
// hold that expired stays HELD and is not published until a commit makes it
// LOCAL. A pool serial and a pool that the watcher observed absent for
// Retention keep their records until a commit removes them.
func TestFailedCommitExpire(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	t0 := e.now()
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(otherLocalSerial)
	e.wantHeld("held", otherLocalSerial)
	e.advance(MaxHold)
	restore := e.refuseCommits()
	e.wantHeld("hold expired, not committed", otherLocalSerial)
	e.wantState(otherLocalSerial, state.ProvenanceHeld)
	if !e.w.Holding() {
		t.Fatal("an expiry without its commit")
	}
	published := "as a local memdev after holding it for"
	if n := countLogLines(logs(), published); n != 0 {
		t.Fatalf("%d lines of a change not committed:\n%s", n, logs())
	}
	restore()
	e.wantHeld("hold expired")
	e.wantState(otherLocalSerial, state.ProvenanceLocal)
	wantLogLine(t, logs(), published)

	// The pool has been absent since t0. After Retention, the watcher
	// forgets it at the next scan.
	e.idle(Retention - MaxHold)
	e.wantState(0xc1ee2001, state.ProvenancePool)
	restore = e.refuseCommits()
	e.advance(Poll)
	e.wantHeld("absent for Retention, not committed")
	e.wantState(0xc1ee2001, state.ProvenancePool)
	if pools := e.w.records().ListedPools; len(pools) != 1 {
		t.Fatalf("listed pools %+v", pools)
	}
	if !e.w.RecordedPoolSerials()[0xc1ee2001] {
		t.Fatal("a pool serial forgotten without its commit")
	}
	if n := countLogLines(logs(), "provenance: forgetting "); n != 0 {
		t.Fatalf("%d lines of a change not committed:\n%s", n, logs())
	}
	restore()
	e.advance(time.Minute)
	e.wantHeld("absent for Retention")
	e.wantState(0xc1ee2001, state.ProvenanceUnknown)
	if _, pools := e.records(); len(pools) != 0 {
		t.Fatalf("listed pools %+v", pools)
	}
	out := logs()
	wantLogLine(t, out, "provenance: forgetting serial 0xc1ee2001 (pool true, observed absent since "+t0.Format(time.RFC3339)+")")
	wantLogLine(t, out, "provenance: forgetting pool "+poolC+" (observed without ResourceSlices since "+t0.Format(time.RFC3339)+")")
}

// TestFailedCommitForget checks forget when its commit fails. The records
// that the operator asked to remove stay when the store refuses the commit.
// The watcher logs the error and not the line about the removal. A memdev
// with the serial is a pool device. The next start with the same request
// removes the records.
func TestFailedCommitForget(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ae2001")
	e.plug(localSerial)
	e.wantHeld("first start")
	e.flush()
	noErr(t, e.st.Close())
	w := New(Options{Store: e.st, Client: e.client, NodeName: testNode, Name: e.name(), Forget: []uint64{sharedPoolSerial},
		Now: e.now})
	out := logs()
	wantLogLine(t, out, "provenance: writing "+e.name()+": "+store.ErrClosed.Error())
	if n := countLogLines(out, "provenance: forgetting serial"); n != 0 {
		t.Fatalf("%d lines of a change not committed:\n%s", n, out)
	}
	if p := w.records().ProvenanceOf(sharedPoolSerial); p == nil || p.State != state.ProvenancePool {
		t.Fatalf("record %+v", p)
	}
	e.plug(sharedPoolSerial)
	if pool, held := w.Gate(t.Context(), e.devices(), nil, nil); !pool[sharedPoolSerial] || len(held) != 0 {
		t.Fatalf("pool %v, held %v", pool, held)
	}
	e.forget = []uint64{sharedPoolSerial}
	e.restart()
	wantLogLine(t, logs(), "provenance: forgetting serial 0xc1ae2001 (POOL, --forget-provenance)")
	e.wantState(sharedPoolSerial, state.ProvenanceUnknown)
}

// TestStepDurableAtApply checks a step whose lazy commit finds a change
// that must be durable, because another commit changed the records after
// the step's dry run. The watcher applies the step again in a durable
// commit.
func TestStepDurableAtApply(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.plug(localSerial)
	// Add a LOCAL record whose LastSeen the scan refreshes lazily.
	noErr(t, e.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Provenance = append(doc.Provenance, state.Provenance{Serial: localSerial, State: state.ProvenanceLocal,
			LastSeen: e.now().Add(-2 * refresh)})
		return nil
	}))
	var ds []store.Durability
	commit := e.w.storeCommit
	e.w.storeCommit = func(ctx context.Context, d store.Durability, fn store.Func) error {
		ds = append(ds, d)
		if len(ds) == 1 {
			// Remove the record before the step applies. The memdev is new
			// again.
			noErr(t, e.st.Commit(ctx, store.Durable, func(doc *store.Document) error {
				doc.Provenance = slices.DeleteFunc(doc.Provenance, func(p state.Provenance) bool { return p.Serial == localSerial })
				return nil
			}))
		}
		return commit(ctx, d, fn)
	}
	e.wantHeld("held after the record went", localSerial)
	if !slices.Equal(ds, []store.Durability{store.Lazy, store.Durable}) {
		t.Fatalf("durabilities %v", ds)
	}
	if p := e.st.Snapshot().ProvenanceOf(localSerial); p == nil || p.State != state.ProvenanceHeld {
		t.Fatalf("record %+v", p)
	}
}

// TestFailedPreparedCommitNoneLeft checks that a scan that finds no
// prepared serial clears the retry flag of a failed prepared step. The last
// pool claim was unprepared before the scan, so nothing is left to commit,
// and the watch must not scan every ListRetry for it.
func TestFailedPreparedCommitNoneLeft(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	restore := e.loseWrites()
	e.w.NotePrepared(map[uint64]bool{0xa2: true})
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again after the failed commit")
	}
	restore()
	e.w.NotePrepared(nil)
	if e.w.retrying() {
		t.Fatal("the watch scans again with no prepared serial to commit")
	}
}

// TestExpireWriteLost checks an expiry whose write fails. The removal of a
// serial and of a pool is durable, so the failed write is an error, and the
// watcher keeps the start of the absence. The next scan removes the records
// again, without another Retention.
func TestExpireWriteLost(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool-c listed")
	e.publish()
	e.idle(Retention - time.Hour)
	e.wantState(0xc1ee2001, state.ProvenancePool)
	restore := e.loseWrites()
	e.idle(2 * time.Hour)
	restore()
	e.wantState(0xc1ee2001, state.ProvenancePool)
	if !e.w.retrying() {
		t.Fatal("the watch does not scan again after the failed removal")
	}
	e.advance(Poll)
	e.wantHeld("absent for Retention")
	e.wantState(0xc1ee2001, state.ProvenanceUnknown)
	if _, pools := e.records(); len(pools) != 0 {
		t.Fatalf("listed pools %+v", pools)
	}
}

// holdCommit makes the first commit of the watcher run fn before it goes to
// the store, as a commit of another caller does between the snapshot of a
// step and its commit.
func (e *watchEnv) holdCommit(fn func()) {
	commit := e.w.storeCommit
	e.w.storeCommit = func(ctx context.Context, d store.Durability, f store.Func) error {
		e.w.storeCommit = commit
		fn()
		return commit(ctx, d, f)
	}
}

// TestExpiryVsFreshSerial checks a step that captured an expired serial,
// and the serial is POOL again before the step commits. The expiry decision
// holds for the records that it saw. The commit must keep the record that
// the fresh evidence refreshed.
func TestExpiryVsFreshSerial(t *testing.T) {
	for name, fresh := range map[string]func(e *watchEnv){
		"prepared": func(e *watchEnv) { e.w.NotePrepared(map[uint64]bool{0xc1ee2001: true}) },
		"list": func(e *watchEnv) {
			e.publish("0xc1ee2001")
			_, _, err := e.w.listSerials(context.Background())
			noErr(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWatchEnv(t)
			e.publish("0xc1ee2001")
			e.wantHeld("pool listed")
			e.publish()
			e.idle(Retention - time.Minute)
			e.wantState(0xc1ee2001, state.ProvenancePool)
			e.advance(4 * time.Minute)
			ctx := context.Background()
			serials, _ := e.w.ListPoolSerials(ctx)
			e.holdCommit(func() { e.advance(time.Second); fresh(e) })
			e.w.Gate(ctx, e.devices(), serials, nil)
			e.wantState(0xc1ee2001, state.ProvenancePool)
		})
	}
}

// TestPoolExpiryVsNewList checks a list that captured an expired pool, and
// a newer list lists the pool again before the first commits. The commit
// must keep the pool that the newer list refreshed.
func TestPoolExpiryVsNewList(t *testing.T) {
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.wantHeld("pool listed")
	e.publish()
	e.idle(Retention - time.Minute)
	e.advance(4 * time.Minute)
	e.holdCommit(func() {
		e.advance(time.Second)
		e.publish("0xc1ee2001")
		_, _, err := e.w.listSerials(context.Background())
		noErr(t, err)
	})
	_, _, err := e.w.listSerials(context.Background())
	noErr(t, err)
	if _, pools := e.records(); len(pools) != 1 {
		t.Fatalf("listed pools %+v, expected the pool that the newer list refreshed", pools)
	}
}
