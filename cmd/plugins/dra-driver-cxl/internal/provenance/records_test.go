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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
)

// TestRecordsCommitted checks what the store keeps. POOL and LOCAL serials
// have only Serial, State, Pool and LastSeen. HELD serials also have
// HeldSince and HeldReason. The store also keeps the listed pools. The
// watcher commits a new POOL serial durably.
func TestRecordsCommitted(t *testing.T) {
	e := newWatchEnv(t)
	t0 := e.now()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local memdev")
	// Pool-c is missing, so the watcher holds a new memdev.
	e.publish()
	e.advance(time.Minute)
	e.plug(otherLocalSerial)
	e.wantHeld("pool-c missing", otherLocalSerial)
	// The second scan held a memdev and changed LastSeen. The watcher
	// commits the hold with the LastSeen of that scan.
	recs, pools := e.records()
	want := []state.Provenance{
		{Serial: otherLocalSerial, State: state.ProvenanceHeld, HeldSince: t0.Add(time.Minute), HeldReason: state.HeldPoolMissing},
		{Serial: localSerial, State: state.ProvenanceLocal, LastSeen: t0.Add(time.Minute)},
		{Serial: 0xc1ee2001, State: state.ProvenancePool, Pool: poolC, LastSeen: t0},
	}
	if !reflect.DeepEqual(recs, want) {
		t.Fatalf("records %+v, expected %+v", recs, want)
	}
	if !reflect.DeepEqual(pools, []state.ListedPool{{Pool: poolC, Listed: t0}}) {
		t.Fatalf("listed pools %+v", pools)
	}
	if e.stateOf(otherLocalSerial) != state.ProvenanceHeld || !e.w.Holding() {
		t.Fatal("the new memdev is not held")
	}
	data, err := os.ReadFile(filepath.Join(e.dir, store.FileName))
	noErr(t, err)
	var doc map[string]any
	noErr(t, json.Unmarshal(data, &doc))
	for _, r := range doc["provenance"].([]any) {
		for k := range r.(map[string]any) {
			if !slices.Contains([]string{"serial", "state", "pool", "lastSeen", "heldSince", "heldReason"}, k) {
				t.Errorf("record field %s committed: %s", k, data)
			}
		}
	}

	// The watcher commits a new pool serial durably, so the snapshot has it
	// when the list returns.
	e.publish("0xc1ee2001", "0xc1ee2002")
	_, _ = e.w.ListPoolSerials(t.Context())
	if r := e.st.Snapshot().ProvenanceOf(0xc1ee2002); r == nil || r.State != state.ProvenancePool {
		t.Fatalf("the new pool serial is not committed durably: %+v", r)
	}
}

// TestRecordsRefresh checks when the watcher commits the last-seen times of
// the records. It does not commit them until refresh has passed since the
// last commit. After that it commits them at the next list or observation
// that sees the records. A change of the records is committed at once,
// with the times of the records that its step saw.
func TestRecordsRefresh(t *testing.T) {
	e := newWatchEnv(t)
	t0 := e.now()
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("first scan")
	e.flush()
	gen := e.st.Snapshot().Generation
	// The watcher sees the records again. LastSeen changes in memory only.
	e.advance(refresh - time.Minute)
	e.wantHeld("seen again")
	e.flush()
	if g := e.st.Snapshot().Generation; g != gen {
		t.Fatalf("generation %d after a change of LastSeen only, expected %d", g, gen)
	}
	if r := e.record(0xc1ee2001); r == nil || !r.LastSeen.Equal(t0) {
		t.Fatalf("record %+v, expected LastSeen %v", r, t0)
	}
	if r := e.record(localSerial); r == nil || !r.LastSeen.Equal(t0) {
		t.Fatalf("record %+v, expected LastSeen %v", r, t0)
	}
	// A refresh has passed since the last commit. Now the list and the
	// observation of the memdevs commit the times when they saw the records.
	e.advance(time.Minute)
	e.wantHeld("a refresh later")
	if r := e.record(0xc1ee2001); r == nil || !r.LastSeen.Equal(t0.Add(refresh)) {
		t.Fatalf("record %+v, expected LastSeen %v", r, t0.Add(refresh))
	}
	if r := e.record(localSerial); r == nil || !r.LastSeen.Equal(t0.Add(refresh)) {
		t.Fatalf("record %+v, expected LastSeen %v", r, t0.Add(refresh))
	}
	if _, pools := e.records(); len(pools) != 1 || !pools[0].Listed.Equal(t0.Add(refresh)) {
		t.Fatalf("listed pools %+v, expected Listed %v", pools, t0.Add(refresh))
	}
	gen = e.st.Snapshot().Generation
	// The watcher commits a change at once.
	e.advance(time.Minute)
	e.plug(otherLocalSerial)
	e.wantHeld("a new local memdev")
	if r := e.record(otherLocalSerial); r == nil || r.State != state.ProvenanceLocal || e.st.Snapshot().Generation != gen+1 {
		t.Fatalf("record %+v, generation %d (%d before)", r, e.st.Snapshot().Generation, gen)
	}
}

// TestRecordsLoaded checks how New loads the records. It logs a line with
// the counts and the name. Serials in state POOL stay pool devices without
// their slices. LOCAL serials are local at once. The test also checks the
// listed pools.
func TestRecordsLoaded(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	wantLogLine(t, logs(), fmt.Sprintf("provenance: loaded 0 serials (0 of pool devices) and 0 pools from %s", e.name()))
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.plug(localSerial)
	e.wantHeld("first start")
	e.publish()
	e.restart()
	wantLogLine(t, logs(), fmt.Sprintf("provenance: loaded 3 serials (2 of pool devices) and 1 pools from %s", e.name()))
	e.wantState(0xc1ee2001, state.ProvenancePool)
	e.wantState(sharedPoolSerial, state.ProvenancePool)
	e.wantState(localSerial, state.ProvenanceLocal)
	if pools := e.w.records().ListedPools; !reflect.DeepEqual(pools, []state.ListedPool{{Pool: poolC, Listed: e.now()}}) {
		t.Fatalf("pools %v", pools)
	}
	// Attach the pool device while its slices are gone.
	e.plug(sharedPoolSerial)
	e.wantHeld("restarted without the slice")
	pool, _ := e.w.Gate(t.Context(), e.devices(), nil, nil)
	if !pool[sharedPoolSerial] || pool[localSerial] {
		t.Fatalf("serials of pool devices %v", pool)
	}
}

// TestLoadHeldRecord checks that New loads a HELD record. The hold
// continues from its HeldSince, so the driver publishes a memdev that it
// held before a restart MaxHold after the first hold, not after the
// restart.
func TestLoadHeldRecord(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ee2001")
	e.plug(localSerial)
	e.wantHeld("local memdev")
	e.publish()
	e.advance(time.Minute)
	e.plug(otherLocalSerial)
	e.wantHeld("pool-c missing", otherLocalSerial)
	e.advance(MaxHold - time.Minute)
	e.restart()
	wantLogLine(t, logs(), "provenance: 1 memdevs held before the restart stay held")
	e.wantState(otherLocalSerial, state.ProvenanceHeld)
	e.wantHeld("held before the restart", otherLocalSerial)
	e.advance(2 * time.Minute)
	e.wantHeld("hold expired")
	e.wantState(otherLocalSerial, state.ProvenanceLocal)
}

// TestLostStore checks the records of a LOST store. New logs the error with
// the reason for the loss. The watcher holds a new memdev for MaxHold
// within MissingWindow and then publishes it as local. After MissingWindow
// a new memdev is local at once. The watcher tries no commit on the store.
func TestLostStore(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.lose("{bogus")
	lost := e.st.Lost().Error()
	out := logs()
	wantLogLine(t, out, fmt.Sprintf("provenance: %s: %s: the remembered provenance is lost; new memdevs are held for up "+
		"to 5m0s each in the next 1h0m0s", e.name(), lost))
	if e.w.lost != lost {
		t.Fatalf("lost %q, expected %q", e.w.lost, lost)
	}
	e.plug(localSerial)
	e.wantHeld("lost records", localSerial)
	wantLogLine(t, logs(), fmt.Sprintf(holdingBack+" 0xc100e2e1 (mem0): it may be a pool device: "+
		"the remembered provenance is lost (%s)", lost))
	if reason := e.watched(localSerial).HeldReason; reason != state.HeldLost {
		t.Fatalf("held reason %q", reason)
	}
	e.advance(MaxHold - time.Second)
	e.wantHeld("lost records, before the hold time", localSerial)
	e.advance(time.Second)
	e.wantHeld("lost records, held for long enough")
	e.wantState(localSerial, state.ProvenanceLocal)
	wantLogLine(t, logs(), "provenance: publishing memdev 0xc100e2e1 (mem0) as a local memdev after holding it for 5m0s "+
		"(the remembered provenance is lost (")
	// The store refuses the commits. The watcher does not try them and
	// logs nothing.
	if n := countLogLines(logs(), "provenance: writing "); n != 0 {
		t.Fatalf("%d failed commits logged:\n%s", n, logs())
	}
	// Attach another new memdev within MissingWindow of the first scan.
	e.advance(MissingWindow - MaxHold - time.Second)
	e.plug(otherLocalSerial)
	e.wantHeld("lost records, in the window", otherLocalSerial)
	e.advance(time.Second)
	e.wantHeld("lost records, after the window")
	e.plug(0xa2)
	e.wantHeld("a new memdev after the window")
	e.wantState(0xa2, state.ProvenanceLocal)
	e.wantState(otherLocalSerial, state.ProvenanceLocal)
}

// TestForget checks New with Forget. New removes the POOL and LOCAL records
// of the serials durably and logs a line for each. A serial without a
// record gets a warning. A memdev with a removed serial is new again.
func TestForget(t *testing.T) {
	logs := klogtest.Capture(t, 4)
	e := newWatchEnv(t)
	e.publish("0xc1ae2001")
	e.plug(localSerial)
	e.wantHeld("first start")
	e.publish()
	e.forget = []uint64{sharedPoolSerial, localSerial, 0xbeef}
	e.restart()
	out := logs()
	wantLogLine(t, out, "provenance: forgetting serial 0xc1ae2001 (POOL, --forget-provenance)")
	wantLogLine(t, out, "provenance: forgetting serial 0xc100e2e1 (LOCAL, --forget-provenance)")
	wantLogLine(t, out, "provenance: --forget-provenance 0xbeef: no record of the serial")
	if recs := e.st.Snapshot().Provenance; len(recs) != 0 {
		t.Fatalf("records %+v after forgetting them", recs)
	}
	// The removal is on disk when New returns.
	data, err := os.ReadFile(filepath.Join(e.dir, store.FileName))
	noErr(t, err)
	var doc store.Document
	noErr(t, json.Unmarshal(data, &doc))
	if len(doc.Provenance) != 0 || len(doc.ListedPools) != 1 {
		t.Fatalf("state.json %s", data)
	}
	e.wantState(sharedPoolSerial, state.ProvenanceUnknown)
	e.wantState(localSerial, state.ProvenanceUnknown)
	// Pool-c is remembered and missing, so both memdevs are new.
	e.plug(sharedPoolSerial)
	e.wantHeld("forgotten serials", localSerial, sharedPoolSerial)
	// A second restart without --forget-provenance keeps the result.
	e.forget = nil
	e.restart()
	wantLogLine(t, logs(), fmt.Sprintf("provenance: loaded 0 serials (0 of pool devices) and 1 pools from %s", e.name()))
}
