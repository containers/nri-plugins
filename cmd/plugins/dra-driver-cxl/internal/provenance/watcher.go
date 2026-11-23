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
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// Watcher lists the ResourceSlices of the pool driver and the pool claims
// that are allocated to the node. It keeps the provenance of the serials of
// the memdevs that it observes (the scans of the publisher).
//
// Identity: one per process, for the pool driver (Options.Driver) and the
// node.
//
// States: the Provenance record of each serial (provenance.go), and the
// state of the lists: never listed, listed or failing.
//
// Transitions: see the table of Provenance.State in internal/state.
//
// Invariants: a serial that a pool ResourceSlice lists is POOL. A POOL
// serial never turns LOCAL. A HELD memdev is not published.
//
// Persistence: the Provenance records and the listed pools are records in
// the store, changed by committed steps (provenance.go). Without a store,
// or with a LOST one, they live in memory. The process memory holds the
// last list, the serials prepared at the last scan, the absence timers, the
// conflicts that the watcher logged, and the kinds of the steps whose last
// commit failed.
//
// Locks and waits: mu guards the process memory and the records in memory.
// It is a leaf lock. While the watcher holds mu, it makes no API server
// list (bounded by apiTimeout), no commit (bounded by commitTimeout) and no
// store read.
type Watcher struct {
	opts Options
	// st is the store of the records. It is nil without a store or with a LOST
	// one. storeCommit is its Commit.
	st          *store.Store
	storeCommit func(ctx context.Context, d store.Durability, fn store.Func) error
	// listSlices lists the ResourceSlices of the pool driver through
	// opts.Client.
	listSlices func(ctx context.Context) ([]resourcev1.ResourceSlice, error)

	// mu guards the fields below. It is a leaf lock.
	mu sync.Mutex
	// mem holds the records if there is no st. Each commit replaces it.
	mem *state.Records
	// serials holds the serials of the last successful list, with their pools
	// and devices. listed holds the pools that have serials in it.
	serials  map[uint64]poolDevice
	listed   map[string]bool
	known    bool      // a list succeeded
	failing  bool      // the last list failed
	listErr  error     // the error of the last list that failed
	lastList time.Time // time of the last successful list
	// lists counts the lists started. recorded is the number of the list whose
	// result serials to lastList hold. A list that started before it does not
	// change them.
	lists, recorded uint64
	// prepared holds the serials that the pool driver prepared at the last
	// scan (NotePrepared).
	prepared map[uint64]bool
	// absent and poolAbsent hold when the watcher first observed the serials
	// and pools absent that it did not see at the last observation. The
	// observations are no more than observationGap apart. lastObs is the time
	// of the last observation of the memdevs (Gate).
	absent     map[uint64]time.Time
	poolAbsent map[string]time.Time
	lastObs    time.Time
	// lost is why the records could not be loaded ("" if they could). lostAt
	// is when the first scan saw that.
	lost   string
	lostAt time.Time
	// uncommitted holds the kinds of the steps whose last commit failed.
	uncommitted map[string]bool
	// conflicts holds the serials of pool devices whose use by local claims the
	// watcher logged.
	conflicts map[uint64]bool
	// unverified holds the serials of memdevs that became LOCAL after MaxHold
	// while the pool claims could not be listed, and the serials of the LOCAL
	// records at the start. The scans that list the claims and commit check them,
	// until no pool claim of the node is attaching or a claim names the serial.
	unverified map[uint64]bool
	// withheld holds the serials that the last scan held although it could not
	// commit. The records do not have them as HELD.
	withheld map[uint64]bool
}

// poolDevice is a device of a pool ResourceSlice and its pool.
type poolDevice struct {
	pool   string
	device resourcev1.Device
}

// Options are the settings of a Watcher.
type Options struct {
	// Store keeps the records.
	Store *store.Store
	// Client lists the ResourceSlices of the pool driver and the
	// ResourceClaims.
	Client coreclientset.Interface
	// Driver is the name of the pool driver, or "" for device.PoolDriverName.
	// NodeName is the driver's node.
	Driver, NodeName string
	// Name names the records in log lines (the path of the Store's document).
	Name string
	// Forget lists the serials whose records the operator removes at the start
	// (--forget-provenance).
	Forget []uint64
	// Now is the clock. If it is nil, the watcher uses time.Now.
	Now func() time.Time
}

var (
	// apiTimeout bounds a list of the API server.
	apiTimeout = 15 * time.Second
	// ListRetry is how often the watch ticks. It scans while the last list
	// failed, a new memdev is held or the last commit failed.
	ListRetry = 30 * time.Second
	// Poll is the longest time that the watch lets the node go without a scan.
	// Without udev events, the watch scans that often (at the next tick). So it
	// observes the pool slices and the memdevs, and it notices returning pool
	// slices.
	Poll = 2 * time.Minute
)

// New returns the watcher of the pool driver's devices with the store's
// records, after it removes the records in Options.Forget.
func New(opts Options) *Watcher {
	if opts.Driver == "" {
		opts.Driver = device.PoolDriverName
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	w := &Watcher{
		opts:        opts,
		mem:         &state.Records{},
		absent:      map[uint64]time.Time{},
		poolAbsent:  map[string]time.Time{},
		conflicts:   map[uint64]bool{},
		uncommitted: map[string]bool{},
		unverified:  map[uint64]bool{},
	}
	w.listSlices = func(ctx context.Context) ([]resourcev1.ResourceSlice, error) {
		sel := fields.OneTermEqualSelector(resourcev1.ResourceSliceSelectorDriver, opts.Driver).String()
		l, err := opts.Client.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{FieldSelector: sel})
		if err != nil {
			return nil, err
		}
		return l.Items, nil
	}
	w.open()
	w.forget(opts.Forget)
	return w
}

// ListPoolSerials lists the ResourceSlices and returns the serials of the
// pool driver's devices and the remembered pool device serials, and whether
// the ResourceSlices are known. It makes the listed serials POOL. After a
// failed list, it returns the serials of the last successful list and the
// remembered ones. The ResourceSlices are not known before the first list
// succeeds. A nil watcher knows that there are none.
func (w *Watcher) ListPoolSerials(ctx context.Context) (map[uint64]bool, bool) {
	if w == nil {
		return nil, true
	}
	serials, r0, err := w.listSerials(ctx)
	out := poolSerialsOf(r0)
	if err != nil {
		w.mu.Lock()
		known := w.known
		for s := range w.serials {
			out[s] = true
		}
		w.mu.Unlock()
		if known {
			klog.Warningf("listing the ResourceSlices of pool controllers: %v; using the serials of the last list", err)
		} else {
			klog.Warningf("listing the ResourceSlices of pool controllers: %v; no local memdev is published until a list succeeds", err)
		}
		return out, known
	}
	for s := range serials {
		out[s] = true
	}
	return out, true
}

// listSerials lists the ResourceSlices of the pool driver. It returns the
// serials of their devices with their pools and devices, the records before
// the list, and the list's error. It records the list's result unless a
// list that started later is recorded, and it makes the serials POOL.
func (w *Watcher) listSerials(ctx context.Context) (map[uint64]poolDevice, *state.Records, error) {
	w.mu.Lock()
	w.lists++
	n := w.lists
	w.mu.Unlock()
	serials, listed, err := w.list(ctx)
	r0 := w.records()
	now := w.opts.Now()
	var gone []poolGone
	w.mu.Lock()
	latest := n > w.recorded
	switch {
	case !latest:
	case err != nil:
		w.recorded, w.failing, w.listErr = n, true, err
	default:
		gone = w.observePoolsLocked(r0, listed, now)
		for s := range serials {
			delete(w.absent, s)
		}
		w.recorded, w.serials, w.listed, w.known, w.failing = n, serials, listed, true, false
	}
	w.mu.Unlock()
	if err != nil {
		return nil, r0, err
	}
	w.commitStep("list", now, r0, func(s *step, r *state.Records) {
		for _, serial := range slices.Sorted(maps.Keys(serials)) {
			s.notePool(r, serial, serials[serial].pool, triggerList)
		}
		s.notePools(r, listed, gone)
	})
	return serials, r0, nil
}

// list lists the ResourceSlices of the pool driver. It returns the serials
// of their devices with their pools and devices, and the pools that have
// serials.
func (w *Watcher) list(ctx context.Context) (map[uint64]poolDevice, map[string]bool, error) {
	lctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	items, err := w.listSlices(lctx)
	if err != nil {
		return nil, nil, err
	}
	serials, listed := map[uint64]poolDevice{}, map[string]bool{}
	for i := range items {
		rs := &items[i]
		if rs.Spec.Driver != w.opts.Driver { // A fake client ignores the field selector.
			continue
		}
		pool := rs.Spec.Driver + "/" + rs.Spec.Pool.Name
		for j := range rs.Spec.Devices {
			if s, ok := deviceSerial(&rs.Spec.Devices[j], rs.Spec.Driver); ok {
				serials[s], listed[pool] = poolDevice{pool: pool, device: rs.Spec.Devices[j]}, true
			}
		}
	}
	return serials, listed, nil
}

// deviceSerial returns the serial attribute of a device in a ResourceSlice
// of driver, unqualified or qualified with the driver name, and whether the
// device has a valid one.
func deviceSerial(d *resourcev1.Device, driver string) (uint64, bool) {
	for _, k := range []resourcev1.QualifiedName{device.AttrSerial, resourcev1.QualifiedName(driver + "/" + string(device.AttrSerial))} {
		a, ok := d.Attributes[k]
		if !ok {
			continue
		}
		if a.StringValue != nil {
			if v, err := api.ParseSerial(*a.StringValue); err == nil {
				return v, true
			}
		}
		return 0, false
	}
	return 0, false
}

// PoolDevice returns the device with the serial in the last successful
// list of the pool ResourceSlices, or false if the list has none.
func (w *Watcher) PoolDevice(serial uint64) (resourcev1.Device, bool) {
	if w == nil {
		return resourcev1.Device{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	d, ok := w.serials[serial]
	return d.device, ok
}

// RecordedPoolSerials returns the serials of the POOL records, without a
// list. It returns nil for a nil watcher.
func (w *Watcher) RecordedPoolSerials() map[uint64]bool {
	if w == nil {
		return nil
	}
	return poolSerialsOf(w.records())
}

// Failing tells whether the last list failed.
func (w *Watcher) Failing() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failing
}

// Holding tells whether a new memdev is held.
func (w *Watcher) Holding() bool {
	if w == nil {
		return false
	}
	return slices.ContainsFunc(w.records().Provenance, func(p state.Provenance) bool { return p.State == state.ProvenanceHeld })
}

// retrying tells whether the last commit of a list step, a prepared-serials
// step or an observation step failed, or whether LOCAL memdevs wait for the
// evidence of the pool claims.
func (w *Watcher) retrying() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.uncommitted["list"] || w.uncommitted["prepared"] || w.uncommitted["observation"] || len(w.unverified) > 0
}

// NotePrepared remembers the serials that the pool driver prepares as pool
// serials.
func (w *Watcher) NotePrepared(serials map[uint64]bool) {
	if w == nil {
		return
	}
	now := w.opts.Now()
	w.mu.Lock()
	w.prepared = maps.Clone(serials)
	for s := range serials {
		delete(w.absent, s)
	}
	w.mu.Unlock()
	// With no serial, the step changes nothing and writes nothing. It still
	// clears the flag of an earlier failed commit.
	w.commitStep("prepared", now, w.records(), func(s *step, r *state.Records) {
		for _, serial := range slices.Sorted(maps.Keys(serials)) {
			s.notePool(r, serial, "", triggerPrepare)
		}
	})
}

// CheckLocal returns an error if the memdev with the serial must not be
// used as a local memdev. That is the case if a fresh list of the pool
// ResourceSlices or the last recorded list has it, or if the fresh list
// fails. It is also the case if the last scan held the memdev and could not
// record that. A list that ends meanwhile does not clear a serial of the
// fresh list. CheckLocal makes the listed serials POOL.
func (w *Watcher) CheckLocal(ctx context.Context, serial uint64) error {
	if w == nil {
		return nil
	}
	serials, _, err := w.listSerials(ctx)
	d, listed := serials[serial]
	w.mu.Lock()
	if !listed {
		// A list that started later may have ended first, and its commit may
		// not be in the records.
		d, listed = w.serials[serial]
	}
	withheld := w.withheld[serial]
	w.mu.Unlock()
	if listed {
		return fmt.Errorf("memdev 0x%x is a pool device of %s: it is not used as a local memdev", serial, d.pool)
	}
	if err != nil {
		return fmt.Errorf("the ResourceSlices of pool controllers cannot be listed (%v): memdev 0x%x is not used as a local memdev until a list succeeds",
			err, serial)
	}
	if withheld {
		return fmt.Errorf("memdev 0x%x is new, and its source could not be recorded: it is not used as a local memdev until a scan records it", serial)
	}
	return nil
}

// Watch scans the node by calling rescan until ctx ends. It scans at every
// ListRetry tick while the last list failed, a new memdev is held or the
// last commit failed. It also scans (periodic) when the node was not
// scanned for Poll. The function last returns the time of the last scan.
func (w *Watcher) Watch(ctx context.Context, rescan func(ctx context.Context, periodic bool), last func() time.Time) {
	t := time.NewTicker(ListRetry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			switch {
			case w.Failing() || w.Holding() || w.retrying():
				rescan(ctx, false)
			case time.Since(last()) >= Poll:
				rescan(ctx, true)
			}
		}
	}
}

// claimEvidence is what the pool claims of the node tell about the pool
// devices on the node.
type claimEvidence struct {
	// serials holds the serials in the status of pool claims allocated to the
	// node, with <driver>/<pool> of their results.
	serials map[uint64]string
	// attaching holds the pool claims allocated to the node that have a result
	// whose status has neither a serial nor a failed attach. The result's
	// device may be on the node already.
	attaching []string
}

// claimEvidence lists the ResourceClaims and returns the evidence of the
// pool claims allocated to the node.
func (w *Watcher) claimEvidence(ctx context.Context) (*claimEvidence, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	claims, err := w.opts.Client.ResourceV1().ResourceClaims("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	ev := &claimEvidence{serials: map[uint64]string{}}
	for i := range claims.Items {
		c := &claims.Items[i]
		a := c.Status.Allocation
		if a == nil || device.AllocationNode(a) != w.opts.NodeName {
			continue
		}
		attaching := false
		for j := range a.Devices.Results {
			r := &a.Devices.Results[j]
			if r.Driver != w.opts.Driver {
				continue
			}
			if data, err := device.PoolStatus(c, r); err == nil {
				ev.serials[data.Serial] = r.Driver + "/" + r.Pool
			} else if !attachFailed(c, r) {
				attaching = true
			}
		}
		if attaching {
			ev.attaching = append(ev.attaching, c.Namespace+"/"+c.Name)
		}
	}
	slices.Sort(ev.attaching)
	return ev, nil
}

// attachFailed tells whether the status of a pool claim's result has the
// condition AttachFailed True, which means that nothing was attached for
// it.
func attachFailed(c *resourcev1.ResourceClaim, r *resourcev1.DeviceRequestAllocationResult) bool {
	st := device.StatusOf(c, r)
	return st != nil && meta.IsStatusConditionPresentAndEqual(st.Conditions, device.AttachFailedCondition(r.Driver), metav1.ConditionTrue)
}
