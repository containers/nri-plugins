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
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/provenance"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// pubSharedPoolSerial is the serial of the shared pool device c-shared0 of
// pool-c. The serial of c-pooled0 is 0xc1ee2001. pubOtherLocalSerial is the
// serial of a local memdev other than pubLocalSerial.
const (
	pubSharedPoolSerial = 0xc1ae2001
	pubOtherLocalSerial = 0xa1
)

// pubSerialsEnv is a node with memdevs, a fake API server with
// ResourceSlices and ResourceClaims, a state store, the provenance Watcher
// and the Publisher over them. The publisher scans as the driver does when
// it runs without a pool driver.
type pubSerialsEnv struct {
	t      *testing.T
	client *fake.Clientset
	dir    string
	st     *store.Store
	w      *provenance.Watcher
	p      *Publisher

	mu      sync.Mutex
	clock   time.Time
	devs    map[uint64]kernel.MemdevInfo // the memdevs on the node
	regions map[uint64]bool              // memdevs with a region
	plugged int
}

func newPubSerialsEnv(t *testing.T) *pubSerialsEnv {
	e := &pubSerialsEnv{
		t:       t,
		client:  fake.NewClientset(),
		dir:     t.TempDir(),
		clock:   time.Date(2026, 10, 26, 9, 35, 0, 0, time.UTC),
		devs:    map[uint64]kernel.MemdevInfo{},
		regions: map[uint64]bool{},
	}
	t.Cleanup(e.closeStore)
	e.restart()
	return e
}

// closeStore closes the store, writing its pending commits.
func (e *pubSerialsEnv) closeStore() {
	if e.st != nil {
		pubNoErr(e.t, e.st.Close())
		e.st = nil
	}
}

// restart starts the driver again. It reopens the store and creates a new
// Watcher and Publisher.
func (e *pubSerialsEnv) restart() {
	e.t.Helper()
	e.closeStore()
	st, err := store.Open(context.Background(), store.Options{Dir: e.dir, BootID: "boot-1"})
	pubNoErr(e.t, err)
	e.st = st
	e.w = provenance.New(provenance.Options{Store: e.st, Client: e.client, NodeName: pubNode,
		Name: filepath.Join(e.dir, store.FileName), Now: e.now})
	e.p = e.publisher(func(context.Context) (*kernel.Snapshot, error) { return e.devices(), nil })
}

// publisher returns a publisher of the env whose scans detect the devices
// that the scan function returns. The publisher is not started, so it does
// not publish.
func (e *pubSerialsEnv) publisher(scan func(context.Context) (*kernel.Snapshot, error)) *Publisher {
	return pubPublisher(e.t, publishOptions{
		Config:    PublishConfig{IgnoreDRAM: true, local: LocalConfig{Managed: true}},
		NodeName:  pubNode,
		Scan:      scan,
		Watcher:   e.w,
		Store:     e.st,
		BlockSize: func() (uint64, error) { return pubBlockSize, nil },
	})
}

// lose writes the content to state.json and removes state.json.prev, so
// that the store opens LOST at the restart.
func (e *pubSerialsEnv) lose(content string) {
	e.t.Helper()
	e.closeStore()
	pubNoErr(e.t, os.WriteFile(filepath.Join(e.dir, store.FileName), []byte(content), 0o600))
	if err := os.Remove(filepath.Join(e.dir, store.PrevName)); err != nil && !os.IsNotExist(err) {
		e.t.Fatal(err)
	}
	e.restart()
	if e.st.Lost() == nil {
		e.t.Fatal("the store is not LOST")
	}
}

func (e *pubSerialsEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.clock
}

// advance moves the clock forward without a scan.
func (e *pubSerialsEnv) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clock = e.clock.Add(d)
}

// idle lets the duration d pass with a scan at every provenance.Poll, as the
// watch does on a node without udev events.
func (e *pubSerialsEnv) idle(d time.Duration) {
	e.t.Helper()
	for end := e.now().Add(d); e.now().Before(end); {
		e.advance(min(provenance.Poll, end.Sub(e.now())))
		e.scan()
	}
}

// publish makes pool-c publish devices with the serials. Without serials
// it deletes the ResourceSlice, as pool-c does when it stops gracefully.
func (e *pubSerialsEnv) publish(serials ...string) {
	e.t.Helper()
	ctx := context.Background()
	_ = e.client.ResourceV1().ResourceSlices().Delete(ctx, "pool-c", metav1.DeleteOptions{})
	if len(serials) == 0 {
		return
	}
	var attrs []map[resourcev1.QualifiedName]resourcev1.DeviceAttribute
	for _, s := range serials {
		attrs = append(attrs, pubSerialAttr("serial", s))
	}
	_, err := e.client.ResourceV1().ResourceSlices().Create(ctx, pubResourceSlice("pool-c", device.PoolDriverName, attrs...), metav1.CreateOptions{})
	pubNoErr(e.t, err)
}

// plug attaches a memdev with the serial to the node. unplug detaches it.
func (e *pubSerialsEnv) plug(serial uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := pubMemdev()
	m.Serial = serial
	m.Name = fmt.Sprintf("mem%d", e.plugged)
	e.plugged++
	e.devs[serial] = m
}

func (e *pubSerialsEnv) unplug(serial uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.devs, serial)
}

// withRegion gives the memdev with the serial a region.
func (e *pubSerialsEnv) withRegion(serial uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.regions[serial] = true
}

// devices returns the snapshot of the node. It has the memdevs, and a
// region<N> on node 2+N for each memdev that has a region.
func (e *pubSerialsEnv) devices() *kernel.Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	devs := &kernel.Snapshot{}
	for _, s := range slices.Sorted(maps.Keys(e.devs)) {
		devs.Memdevs = append(devs.Memdevs, e.devs[s])
		if e.regions[s] {
			n := len(devs.Regions)
			pubRegion(devs, fmt.Sprintf("region%d", n), 2+n, 1<<30, s)
		}
	}
	return devs
}

// scan runs a scan of the publisher and returns the names of the devices
// that it sets.
func (e *pubSerialsEnv) scan() []string {
	e.t.Helper()
	pubNoErr(e.t, e.p.Scan(context.Background()))
	return pubNames(e.p.Devices())
}

func (e *pubSerialsEnv) wantScan(what string, want ...string) {
	e.t.Helper()
	if got := e.scan(); !slices.Equal(got, want) {
		e.t.Fatalf("%s: published %v, expected %v", what, got, want)
	}
}

// record returns the store's record for the serial after the earlier
// commits are written, or nil if there is none.
func (e *pubSerialsEnv) record(serial uint64) *state.Provenance {
	e.t.Helper()
	e.flush()
	return e.st.Snapshot().ProvenanceOf(state.Serial(serial))
}

// flush waits until the earlier lazy commits are written.
func (e *pubSerialsEnv) flush() {
	e.t.Helper()
	pubNoErr(e.t, e.st.Commit(context.Background(), store.Durable, func(*store.Document) error { return nil }))
}

// claim creates a pool claim that has pool-c's device dev allocated to the
// node. The serial goes into the claim's status. An empty serial leaves
// the status empty, and "failed" sets a failed attach.
func (e *pubSerialsEnv) claim(name, node, dev, serial string) {
	e.t.Helper()
	r := resourcev1.DeviceRequestAllocationResult{Request: "mem", Driver: device.PoolDriverName, Pool: "pool-c", Device: dev}
	c := &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pubNS},
		Status: resourcev1.ResourceClaimStatus{
			Allocation: &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{r}},
				NodeSelector: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}},
				}}},
			},
		},
	}
	st := resourcev1.AllocatedDeviceStatus{Driver: r.Driver, Pool: r.Pool, Device: r.Device}
	switch serial {
	case "":
	case "failed":
		st.Conditions = []metav1.Condition{{Type: device.PoolDriverName + "/AttachFailed", Status: metav1.ConditionTrue, Reason: "NoHost"}}
		c.Status.Devices = append(c.Status.Devices, st)
	default:
		st.Conditions = []metav1.Condition{{Type: device.PoolDriverName + "/Attached", Status: metav1.ConditionTrue, Reason: "Attached"}}
		st.Data = &runtime.RawExtension{Raw: []byte(`{"serial":"` + serial + `","shared":true,"size":268435456}`)}
		c.Status.Devices = append(c.Status.Devices, st)
	}
	ctx := context.Background()
	claims := e.client.ResourceV1().ResourceClaims(pubNS)
	_ = claims.Delete(ctx, name, metav1.DeleteOptions{})
	_, err := claims.Create(ctx, c, metav1.CreateOptions{})
	pubNoErr(e.t, err)
}

// pubResourceSlice returns a ResourceSlice of the driver with one device
// for each attribute map.
func pubResourceSlice(name, driver string, attrs ...map[resourcev1.QualifiedName]resourcev1.DeviceAttribute) *resourcev1.ResourceSlice {
	rs := &resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       resourcev1.ResourceSliceSpec{Driver: driver, Pool: resourcev1.ResourcePool{Name: name, ResourceSliceCount: 1}},
	}
	for i, a := range attrs {
		rs.Spec.Devices = append(rs.Spec.Devices, resourcev1.Device{Name: name + "-" + string(rune('a'+i)), Attributes: a})
	}
	return rs
}

// pubSerialAttr returns the attributes of a device that has the serial
// under the key.
func pubSerialAttr(key, serial string) map[resourcev1.QualifiedName]resourcev1.DeviceAttribute {
	return map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{resourcev1.QualifiedName(key): {StringValue: ptr(serial)}}
}

// TestProvenanceSliceDeleted checks a shared pool device in pool-c's slice
// that is attached to the node for a claim that is not prepared. The pool-c
// controller stops gracefully and deletes its slice. A rescan, and a driver
// restart while the slice is absent, do not publish the device. The store
// has the serials of the pool devices, the local memdev and pool-c.
func TestProvenanceSliceDeleted(t *testing.T) {
	logs := klogtest.Capture(t, 3)
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("local device", pubLocalDeviceName)
	e.plug(pubSharedPoolSerial)
	e.wantScan("pool device attached", pubLocalDeviceName)
	e.publish()
	e.wantScan("slice deleted", pubLocalDeviceName)
	e.restart()
	e.wantScan("driver restarted without the slice", pubLocalDeviceName)
	if e.w.Holding() {
		t.Fatal("a remembered pool device is held as a new memdev")
	}
	if n := logMatches(logs(), "discovered local memdev memdev-c1ae2001"); n != 0 {
		t.Fatalf("the pool device was published as a local one:\n%s", logs())
	}
	if n := logMatches(logs(), "discovered local memdev memdev-c100e2e1"); n == 0 {
		t.Fatalf("no line of the local memdev:\n%s", logs())
	}
	// The store has the serials of the pool devices and the local memdev.
	e.flush()
	doc := e.st.Snapshot()
	got := map[string]bool{}
	for _, r := range doc.Provenance {
		got[r.Serial.String()] = r.State == state.ProvenanceLocal
	}
	if !maps.Equal(got, map[string]bool{"0xc100e2e1": true, "0xc1ae2001": false, "0xc1ee2001": false}) || len(doc.ListedPools) != 1 ||
		doc.ListedPools[0].Pool != device.PoolDriverName+"/pool-c" || doc.ListedPools[0].Listed.IsZero() {
		t.Fatalf("records %+v, listed pools %+v", doc.Provenance, doc.ListedPools)
	}
	// The controller is back.
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("slice back", pubLocalDeviceName)
}

// TestProvenanceHotAddWhileSliceDeleted checks that the driver never
// publishes a pool device in this sequence. The device is detached while
// the slice lists it. The slice is deleted. The device is attached again
// before the controller publishes the slice again.
func TestProvenanceHotAddWhileSliceDeleted(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.plug(pubSharedPoolSerial)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("pool device attached", pubLocalDeviceName)
	e.unplug(pubSharedPoolSerial)
	e.wantScan("pool device detached", pubLocalDeviceName)
	e.publish()
	e.advance(13 * time.Second)
	e.plug(pubSharedPoolSerial)
	e.wantScan("pool device attached without the slice", pubLocalDeviceName)
	e.advance(3 * time.Minute)
	e.wantScan("3 minutes later", pubLocalDeviceName)
	e.restart()
	e.wantScan("driver restarted", pubLocalDeviceName)
}

// TestProvenanceNewMemdevHeld checks a pool device whose serial the driver
// never saw in a slice. The device is attached while pool-c has no slice.
// The driver holds it back, and treats it as a pool device after pool-c
// lists it.
func TestProvenanceNewMemdevHeld(t *testing.T) {
	logs := klogtest.Capture(t, 0)
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001")
	e.wantScan("local device", pubLocalDeviceName)
	e.publish()
	e.plug(pubSharedPoolSerial)
	e.wantScan("new memdev while pool-c is missing", pubLocalDeviceName)
	if !e.w.Holding() {
		t.Fatal("the new memdev is not held")
	}
	out := logs()
	if logMatches(out, "provenance: holding new memdev") != 1 {
		t.Fatalf("no line of the hold:\n%s", out)
	}
	e.advance(provenance.MaxHold / 2)
	e.wantScan("half the hold time later", pubLocalDeviceName)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("pool-c lists it", pubLocalDeviceName)
	if e.w.Holding() {
		t.Fatal("a pool device is held")
	}
	e.publish()
	e.advance(2 * provenance.MaxHold)
	e.wantScan("pool-c missing again", pubLocalDeviceName)
}

// TestProvenanceHoldEnds checks how long the driver holds a new memdev
// while a pool is missing. The driver publishes the memdev as a local one
// after MaxHold, and at once when the pool comes back without it. A pool
// that the driver observed missing for longer than MissingWindow holds
// nothing back. The driver must have observed the absence for this.
func TestProvenanceHoldEnds(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.wantScan("no memdevs")
	e.publish()
	e.plug(pubLocalSerial)
	e.wantScan("held")
	e.advance(provenance.MaxHold)
	e.wantScan("after the hold time", pubLocalDeviceName)
	if e.w.Holding() {
		t.Fatal("still holding")
	}
	// Attach another new memdev. Then pool-c comes back without it.
	e.plug(pubOtherLocalSerial)
	e.wantScan("second new memdev held", pubLocalDeviceName)
	e.publish("0xc1ee2001")
	e.wantScan("pool-c back", "memdev-a1", pubLocalDeviceName)
	// A pool that the driver observed missing for longer than MissingWindow
	// holds nothing back.
	e.publish()
	e.unplug(pubOtherLocalSerial)
	e.wantScan("detached", pubLocalDeviceName)
	e.idle(provenance.MissingWindow + time.Minute)
	e.plug(0xa2)
	e.wantScan("pool-c gone for long", "memdev-a2", pubLocalDeviceName)
	// This works only if the driver observed the absence. After a driver
	// restart, the observation starts again.
	e.restart()
	e.plug(0xa3)
	e.wantScan("pool-c gone for long, restarted", "memdev-a2", pubLocalDeviceName)
	if !e.w.Holding() {
		t.Fatal("not holding after the restart")
	}
}

// TestProvenanceLocalDevice checks a local memdev that is hot-added while
// every pool has its slices, and that no pool slice lists. The driver
// publishes it at once, also after a restart while the pool slices are
// absent.
func TestProvenanceLocalDevice(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.wantScan("no memdevs, no pools")
	e.plug(pubLocalSerial)
	e.wantScan("first run, no pools", pubLocalDeviceName)
	e.publish("0xc1ee2001")
	e.unplug(pubLocalSerial)
	e.wantScan("detached")
	e.plug(pubLocalSerial)
	e.wantScan("attached again", pubLocalDeviceName)
	e.publish()
	e.restart()
	e.wantScan("restart without the pool slices", pubLocalDeviceName)
	e.unplug(pubLocalSerial)
	e.wantScan("detached without the pool slices")
	e.plug(pubLocalSerial)
	e.wantScan("attached again without the pool slices", pubLocalDeviceName)
}

// TestProvenancePoolDeviceRemoved checks a pool device that is detached,
// and a local memdev with another serial that is attached later. The
// driver forgets the pool serial after Retention of observed absence, but
// not after a gap without scans.
func TestProvenancePoolDeviceRemoved(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.plug(pubSharedPoolSerial)
	e.wantScan("pool device attached")
	e.unplug(pubSharedPoolSerial)
	e.wantScan("pool device detached")
	e.plug(pubOtherLocalSerial)
	e.wantScan("local device attached", "memdev-a1")
	// The controller stops. The pool device stays a pool device.
	e.publish()
	e.plug(pubSharedPoolSerial)
	e.wantScan("pool device attached without the slice", "memdev-a1")
	e.unplug(pubSharedPoolSerial)
	// A day passes without a scan, and then one scan runs. The driver did
	// not observe the absence.
	e.advance(provenance.Retention + time.Hour)
	e.wantScan("a day later", "memdev-a1")
	if e.record(pubSharedPoolSerial) == nil {
		t.Fatal("pool serial forgotten without observing its absence")
	}
	// A day passes with scans.
	e.idle(provenance.Retention + time.Hour)
	e.wantScan("a day of observed absence later", "memdev-a1")
	if e.record(pubSharedPoolSerial) != nil {
		t.Fatal("pool serial not forgotten")
	}
	if e.record(pubOtherLocalSerial) == nil {
		t.Fatal("present local memdev forgotten")
	}
}

// TestProvenanceLocalAllocatorUses checks that a memdev with a record in
// the device engine counts as local, also when it is new while a pool is
// missing.
func TestProvenanceLocalAllocatorUses(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.wantScan("no memdevs")
	e.publish()
	e.plug(pubLocalSerial)
	pubNoErr(t, e.st.Commit(context.Background(), store.Durable, func(doc *store.Document) error {
		doc.Memdevs = append(doc.Memdevs, state.Memdev{Serial: pubLocalSerial, Name: "mem0", Source: state.SourceLocal, State: state.MemdevIdleKept})
		return nil
	}))
	e.wantScan("used by the local allocator", pubLocalDeviceName)
}

// TestProvenancePreparedDuringScan checks a pool Prepare that runs during the
// kernel scan of a memdev that the records show as LOCAL. The pool driver
// prepares the memdev after the publisher collected the prepared serials, so
// the first scan does not know the serial. The publisher must not publish
// the memdev as local. It collects the prepared serials again after the
// scan, records them and scans again.
func TestProvenancePreparedDuringScan(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.plug(pubLocalSerial)
	e.wantScan("local", pubLocalDeviceName)
	var mu sync.Mutex
	prepared := map[uint64]bool{}
	scans := 0
	e.p = pubPublisher(t, publishOptions{
		Config:   PublishConfig{IgnoreDRAM: true, local: LocalConfig{Managed: true}},
		NodeName: pubNode,
		Scan: func(context.Context) (*kernel.Snapshot, error) {
			mu.Lock()
			defer mu.Unlock()
			scans++
			if scans == 1 {
				// The pool Prepare runs during the scan.
				prepared[pubLocalSerial] = true
			}
			return e.devices(), nil
		},
		Watcher: e.w,
		PoolSerials: func() map[uint64]bool {
			mu.Lock()
			defer mu.Unlock()
			return maps.Clone(prepared)
		},
		Store:     e.st,
		BlockSize: func() (uint64, error) { return pubBlockSize, nil },
	})
	e.wantScan("prepared during the scan")
	if scans != 2 {
		t.Fatalf("%d scans, expected 2", scans)
	}
	if r := e.record(pubLocalSerial); r == nil || r.State != state.ProvenancePool {
		t.Fatalf("record %+v", r)
	}
}

// TestProvenancePrepared checks that the driver remembers the memdevs that
// the pool driver prepares as serials of pool devices, also after a
// restart.
func TestProvenancePrepared(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.plug(pubLocalSerial)
	e.wantScan("local", pubLocalDeviceName)
	// After the pool driver prepares it, the memdev's serial belongs to a
	// pool device.
	e.w.NotePrepared(map[uint64]bool{pubLocalSerial: true})
	e.wantScan("prepared")
	e.restart()
	e.wantScan("restarted")
	// Give the scan the pool driver's serials.
	e.plug(pubOtherLocalSerial)
	e.p = pubPublisher(t, publishOptions{
		Config:      PublishConfig{IgnoreDRAM: true, local: LocalConfig{Managed: true}},
		NodeName:    pubNode,
		Scan:        func(context.Context) (*kernel.Snapshot, error) { return e.devices(), nil },
		Watcher:     e.w,
		PoolSerials: func() map[uint64]bool { return map[uint64]bool{pubOtherLocalSerial: true} },
		Store:       e.st,
		BlockSize:   func() (uint64, error) { return pubBlockSize, nil },
	})
	e.wantScan("prepared by the pool driver")
	if r := e.record(pubOtherLocalSerial); r == nil || r.State != state.ProvenancePool {
		t.Fatalf("record %+v", r)
	}
}

// TestProvenanceBadFile checks a store whose state.json does not decode
// (LOST). The remembered serials are lost. The driver holds a new memdev as
// if a pool were missing, for MaxHold within MissingWindow. The driver does
// not write the LOST store.
func TestProvenanceBadFile(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.lose("{bogus")
	e.plug(pubLocalSerial)
	e.wantScan("bad file")
	e.advance(provenance.MaxHold)
	e.wantScan("bad file, held for long enough", pubLocalDeviceName)
	e.idle(provenance.MissingWindow)
	e.plug(pubOtherLocalSerial)
	e.wantScan("an hour later", "memdev-a1", pubLocalDeviceName)
	data, err := os.ReadFile(filepath.Join(e.dir, store.FileName))
	pubNoErr(t, err)
	if string(data) != "{bogus" {
		t.Fatalf("the LOST state.json was written: %s", data)
	}
}

// TestProvenanceTruncatedFile checks a truncated state.json without a
// previous one (LOST) while pool-c's slices are gone. The driver does not
// publish the pool device at once. It does not publish the local memdev
// either, because that memdev is new again.
func TestProvenanceTruncatedFile(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("local", pubLocalDeviceName)
	e.publish()
	e.lose("")
	e.plug(pubSharedPoolSerial)
	e.wantScan("truncated file, controller down")
	if !e.w.Holding() {
		t.Fatal("not holding")
	}
}

// TestProvenanceQuietNodeWindow checks a quiet node. The last scan listed
// pool-c 2 hours ago, and no udev event has come since. A pool device that
// the node never saw in a slice is attached while pool-c's slices are gone.
// The driver observes the absence from that scan on, so it holds the new
// memdev. After MissingWindow of observed absence, it holds nothing.
func TestProvenanceQuietNodeWindow(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001")
	e.wantScan("local", pubLocalDeviceName)
	e.advance(2 * time.Hour)
	e.publish()
	e.plug(pubSharedPoolSerial)
	e.wantScan("never-listed pool device on a quiet node", pubLocalDeviceName)
	if !e.w.Holding() {
		t.Fatal("not holding")
	}
	// With the pool watch, an hour of observed absence holds nothing back.
	e.unplug(pubSharedPoolSerial)
	e.idle(provenance.MissingWindow + time.Minute)
	e.plug(pubOtherLocalSerial)
	e.wantScan("after an hour of observed absence", "memdev-a1", pubLocalDeviceName)
}

// TestProvenanceQuietNodeForget checks a pool serial that a scan listed 25
// hours ago, with no scan since. The controller stops gracefully, an
// unrelated rescan runs, and then the device is attached. The serial is
// still a pool serial.
func TestProvenanceQuietNodeForget(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001", "0xc1ae2001")
	e.wantScan("local", pubLocalDeviceName)
	e.advance(25 * time.Hour)
	e.publish()
	e.wantScan("unrelated udev scan", pubLocalDeviceName)
	e.advance(time.Second)
	e.plug(pubSharedPoolSerial)
	e.wantScan("pool device attached", pubLocalDeviceName)
	if e.w.Holding() {
		t.Fatal("a remembered pool serial is held")
	}
}

// TestProvenanceLocalBecomesPool checks an established local memdev that a
// pool slice lists later. The memdev is a pool device from then on, also
// after the slice is gone and after a restart.
func TestProvenanceLocalBecomesPool(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.wantScan("local", pubLocalDeviceName)
	e.publish("0xc100e2e1")
	e.wantScan("listed by pool-c")
	e.publish()
	e.wantScan("slice gone")
	e.restart()
	e.wantScan("restarted")
}

// TestProvenanceClaimEvidence checks a first start without records while
// the pool-c controller is down. The status of the node's pool claims
// identifies pool devices. A pool claim of the node that is not attached
// yet holds back new memdevs until it is attached.
func TestProvenanceClaimEvidence(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.claim("attached", pubNode, "c-shared0", "0xc1ae2001")
	e.claim("failed", pubNode, "c-pooled1", "failed")
	e.claim("elsewhere", "node2", "c-pooled2", "")
	e.plug(pubLocalSerial)
	e.plug(pubSharedPoolSerial)
	e.wantScan("first start", pubLocalDeviceName)
	if r := e.record(pubSharedPoolSerial); r == nil || r.State != state.ProvenancePool || r.Pool != device.PoolDriverName+"/pool-c" {
		t.Fatalf("record %+v", r)
	}
	// A claim of the node is being attached. A new memdev waits for it.
	e.claim("attaching", pubNode, "c-pooled0", "")
	e.plug(pubOtherLocalSerial)
	e.wantScan("attach in flight", pubLocalDeviceName)
	e.advance(2 * provenance.MaxHold)
	e.wantScan("attach in flight, later", pubLocalDeviceName)
	// The claim's status gives another serial.
	e.claim("attaching", pubNode, "c-pooled0", "0xc1ee2001")
	e.wantScan("attached", "memdev-a1", pubLocalDeviceName)
	// Or the claim's status gives this serial.
	e.claim("attaching2", pubNode, "c-pooled3", "")
	e.plug(0xc1ee2003)
	e.wantScan("second attach in flight", "memdev-a1", pubLocalDeviceName)
	e.claim("attaching2", pubNode, "c-pooled3", "0xc1ee2003")
	e.wantScan("second attached", "memdev-a1", pubLocalDeviceName)
	if r := e.record(0xc1ee2003); e.w.Holding() || r == nil || r.State != state.ProvenancePool {
		t.Fatalf("holding %v record %+v", e.w.Holding(), r)
	}
}

// TestProvenanceHoldWhileNotListed checks a new memdev while no list of the
// pool slices has succeeded. The driver holds the memdev, and the hold time
// does not run. It starts to count at the first successful list.
func TestProvenanceHoldWhileNotListed(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.wantScan("pool-c listed")
	e.publish()
	var fail atomic.Bool
	fail.Store(true)
	e.client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail.Load() {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	e.restart()
	e.plug(pubLocalSerial)
	e.wantScan("not listed")
	e.advance(2 * provenance.MaxHold)
	e.wantScan("not listed, later")
	if !e.w.Holding() {
		t.Fatal("not holding")
	}
	fail.Store(false)
	e.wantScan("listed, pool-c missing")
	e.advance(provenance.MaxHold)
	e.wantScan("held for long enough", pubLocalDeviceName)
}

// TestProvenanceHeldRegion checks the regions of a memdev that the driver
// holds back. The driver does not publish them either, and it does not
// give "pool device" as the reason.
func TestProvenanceHeldRegion(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.publish("0xc1ee2001")
	e.wantScan("no memdevs")
	e.publish()
	e.plug(pubOtherLocalSerial)
	e.withRegion(pubOtherLocalSerial)
	e.wantScan("held")
	devs := e.devices()
	if r := poolIgnoreReason(regionMemdevs(devs, &devs.Regions[0]), nil, map[uint64]bool{pubOtherLocalSerial: true}); !strings.Contains(r, "is held: ") {
		t.Fatalf("reason %q", r)
	}
	e.advance(provenance.MaxHold)
	e.wantScan("published", "region0-numa2")
}

// TestProvenanceCheckLocal checks CheckLocal, which makes a fresh list for
// the engine's guard. It refuses a serial that a current pool slice lists.
// It lets a remembered pool serial and a held memdev pass, because the
// engine reads their POOL and HELD records itself and refuses them.
func TestProvenanceCheckLocal(t *testing.T) {
	e := newPubSerialsEnv(t)
	ctx := context.Background()
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001")
	e.wantScan("local", pubLocalDeviceName)
	pubNoErr(t, e.w.CheckLocal(ctx, pubLocalSerial))
	// Now pool-c lists the serial, before any rescan.
	e.publish("0xc1ee2001", "0xc100e2e1")
	if err := e.w.CheckLocal(ctx, pubLocalSerial); err == nil ||
		!strings.Contains(err.Error(), "memdev 0xc100e2e1 is a pool device of "+device.PoolDriverName+"/pool-c") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	e.publish()
	pubNoErr(t, e.w.CheckLocal(ctx, pubLocalSerial))
	if r := e.st.Snapshot().ProvenanceOf(pubLocalSerial); r == nil || r.State != state.ProvenancePool {
		t.Fatalf("a remembered pool serial: record %+v", r)
	}
	e.plug(pubOtherLocalSerial)
	e.wantScan("held")
	pubNoErr(t, e.w.CheckLocal(ctx, pubOtherLocalSerial))
	if r := e.st.Snapshot().ProvenanceOf(pubOtherLocalSerial); r == nil || r.State != state.ProvenanceHeld {
		t.Fatalf("a held memdev: record %+v", r)
	}
	if err := (*provenance.Watcher)(nil).CheckLocal(ctx, pubLocalSerial); err != nil {
		t.Fatal(err)
	}
}

// TestRescanSerialized checks that two rescans, one from a udev event and
// one from a tick of the watch, never run at the same time. The later
// rescan sets the devices last.
func TestRescanSerialized(t *testing.T) {
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	devs := e.devices()
	entered := make(chan int32, 2)
	release := make(chan struct{})
	var n atomic.Int32
	p := e.publisher(func(context.Context) (*kernel.Snapshot, error) {
		i := n.Add(1)
		entered <- i
		if i == 1 {
			<-release
		}
		return devs, nil
	})
	ctx := context.Background()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.Rescan(ctx, false) }()
	<-entered
	go func() { defer wg.Done(); p.Rescan(ctx, true) }()
	select {
	case i := <-entered:
		t.Errorf("rescan %d ran while rescan 1 was running", i)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if got := pubNames(p.Devices()); n.Load() != 2 || !slices.Equal(got, []string{pubLocalDeviceName}) {
		t.Fatalf("%d rescans, devices %v", n.Load(), got)
	}
}

// TestPoolWatch checks the publisher's watch. It rescans while the driver
// holds a memdev. It also rescans at every Poll without udev events, so
// that it withdraws a local memdev that a returning pool slice lists.
func TestPoolWatch(t *testing.T) {
	oldRetry, oldPoll := provenance.ListRetry, provenance.Poll
	t.Cleanup(func() { provenance.ListRetry, provenance.Poll = oldRetry, oldPoll })
	e := newPubSerialsEnv(t)
	e.plug(pubLocalSerial)
	e.publish("0xc1ee2001")
	e.wantScan("local", pubLocalDeviceName)
	e.publish()
	e.plug(pubOtherLocalSerial)
	devs := e.devices()
	p := e.publisher(func(context.Context) (*kernel.Snapshot, error) { return devs, nil })
	ctx := context.Background()
	p.Rescan(ctx, false)
	if got := pubNames(p.Devices()); !slices.Equal(got, []string{pubLocalDeviceName}) {
		t.Fatalf("devices %v", got)
	}
	watch := func(want ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); e.w.Watch(ctx, p.Rescan, p.LastScan) }()
		defer func() { cancel(); <-done }()
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if slices.Equal(pubNames(p.Devices()), want) {
				return
			}
		}
		t.Fatalf("devices %v, expected %v", pubNames(p.Devices()), want)
	}
	// The memdev is held. The ticks rescan, and the driver publishes the
	// memdev after the hold time.
	provenance.ListRetry, provenance.Poll = 5*time.Millisecond, time.Hour
	e.advance(provenance.MaxHold)
	watch("memdev-a1", pubLocalDeviceName)
	// Pool-c is back and lists the local memdev. A periodic rescan
	// withdraws the memdev.
	provenance.Poll = 20 * time.Millisecond
	e.publish("0xc1ee2001", "0xc100e2e1")
	watch("memdev-a1")
}

// poolTestDevices returns a snapshot with two memdevs. One has the serial of
// a pool device (0xc1ee0001) and the other has the serial of a free local
// device.
func poolTestDevices() *kernel.Snapshot {
	pooled := pubMemdev()
	pooled.Name, pooled.Serial = "mem1", 0xc1ee0001
	return &kernel.Snapshot{Memdevs: []kernel.MemdevInfo{pubMemdev(), pooled}}
}

// scanNames returns the names of the devices that a scan of poolTestDevices
// publishes with the watcher w. It also returns the publisher's
// configuration after the scan.
func scanNames(t *testing.T, ctx context.Context, st *store.Store, w *provenance.Watcher) ([]string, PublishConfig) {
	t.Helper()
	p := pubPublisher(t, publishOptions{
		Config:    PublishConfig{IgnoreDRAM: true, local: LocalConfig{Managed: true}},
		NodeName:  pubNode,
		Scan:      func(context.Context) (*kernel.Snapshot, error) { return poolTestDevices(), nil },
		Watcher:   w,
		Store:     st,
		BlockSize: func() (uint64, error) { return pubBlockSize, nil },
	})
	pubNoErr(t, p.Scan(ctx))
	return pubNames(p.Devices()), p.opts.Config
}

// TestPoolSlicesSerials checks how the scan uses the pool slices. A pool
// device is not a local memdev, and the other memdevs are local. This also
// holds after a failed list, because the driver keeps the serials of the
// last successful list.
func TestPoolSlicesSerials(t *testing.T) {
	client := fake.NewClientset(
		pubResourceSlice("pool", device.PoolDriverName, pubSerialAttr("serial", "0xC1EE0001"), pubSerialAttr("serial", "bogus"), nil),
		pubResourceSlice("other", "other.example.com", pubSerialAttr("other.example.com/serial", "3238060770")),
		pubResourceSlice("node1", device.DriverName, pubSerialAttr("serial", "0xc100e2e1")),
	)
	w := provenance.New(provenance.Options{Client: client, NodeName: pubNode})
	st := pubStore(t)
	ctx := context.Background()
	if got, _ := scanNames(t, ctx, st, w); !slices.Equal(got, []string{pubLocalDeviceName}) {
		t.Fatalf("published %v", got)
	}
	// An API failure keeps the serials of the last list.
	client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	if got, _ := scanNames(t, ctx, st, w); !slices.Equal(got, []string{pubLocalDeviceName}) || !w.Failing() {
		t.Fatalf("published %v after a failed list (failing %v)", got, w.Failing())
	}
}

// TestPoolSlicesFirstListFails checks the scan before the first successful
// list of the pool slices. The scan finds no local memdev, logs a warning
// and leaves the configuration unchanged. After a successful list, the
// scan finds the local memdevs. Without a watcher, which means no pool
// controllers, it finds every memdev.
func TestPoolSlicesFirstListFails(t *testing.T) {
	logs := klogtest.Capture(t, 0)
	client := fake.NewClientset(pubResourceSlice("pool", device.PoolDriverName, pubSerialAttr("serial", "0xc1ee0001")))
	var fail atomic.Bool
	fail.Store(true)
	client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail.Load() {
			return true, nil, errors.New("apiserver unavailable")
		}
		return false, nil, nil
	})
	w := provenance.New(provenance.Options{Client: client, NodeName: pubNode})
	st := pubStore(t)
	ctx := context.Background()
	// Nothing is known. There is no local memdev, and the regions stay as
	// they are.
	got, cfg := scanNames(t, ctx, st, w)
	if len(got) != 0 || !w.Failing() {
		t.Fatalf("published %v before the first successful list (failing %v)", got, w.Failing())
	}
	if !cfg.local.Managed {
		t.Fatal("the configuration was changed")
	}
	wantLogLineText(t, logs(), "not publishing local memdevs: the devices of the pool controllers are not known")
	fail.Store(false)
	if got, _ := scanNames(t, ctx, st, w); !slices.Equal(got, []string{pubLocalDeviceName}) || w.Failing() {
		t.Fatalf("published %v after the first successful list (failing %v)", got, w.Failing())
	}
	// Without pool controllers there is no watcher, and everything is known.
	if got, _ := scanNames(t, ctx, st, nil); !slices.Equal(got, []string{pubLocalDeviceName, "memdev-c1ee0001"}) {
		t.Fatalf("published %v without a watcher", got)
	}
}
