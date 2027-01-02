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

// Package engine creates and removes the CXL kernel objects that the
// driver makes on the node, for local and pool memdevs alike: regions, dax
// devices and their drivers, memory block states, namespaces, block device
// flags, node mounts, loop devices and lease binds. It is the only code in
// the driver that changes these objects. It changes them through
// pkg/cxl/kernel and keeps what it made in the store, as the records of
// package state (Memdev, Region with its DaxDevices and Mounts, Grant with
// its Bind).
//
// The engine realises a grant in the order journal, kernel work, verify,
// record. It commits the intent of the grant durably before the first
// kernel command. It commits each object it made before the next command
// that depends on the object. So a process stop at any point leaves
// records that the recovery can finish (PrepareGrants, ReleaseGrants,
// Recover). Policy tells how a region is released.
//
// The engine serializes its kernel work with a queue per memdev, which lets
// one request of a memdev run at a time, and with an engine lock around each
// short kernel call. Waits and zeroing run outside the lock.
//
// The record transitions are the tables of package state, rendered into
// docs/memory/cxl/states.md. The invariants of the records and the kernel
// together are in invariants.go.
package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// Engine owns the CXL kernel objects that the driver makes on the node.
//
// Identity: one per process.
//
// States: the records in the store (Memdev, Region, Grant) and, in memory,
// the last kernel observation.
//
// Transitions: the tables of package state, applied in store commits.
//
// Invariants: invariants.go, over the records and a kernel snapshot.
//
// Persistence: the records only. A commit is durable before the next
// kernel command that depends on it.
//
// Locks and waits: a queue per memdev lets one request of a memdev run at
// a time. The engine lock covers each short kernel call and the durable
// commit of the note that must precede the call. It never covers a wait.
// Waits (a pool memdev to appear, an nd region to settle, a holder to go,
// memory blocks to stay offline) and zeroing run outside the lock. The lock
// order is queue, engine lock, store commit.
type Engine struct {
	k     *kernel.Kernel
	store *store.Store
	opts  Options

	// mu is the engine lock.
	mu sync.Mutex

	// qmu guards queues, last, lastSeq, observations, unknown, unownedBinds,
	// running, started, observed, hollowLogged and probes: a leaf lock.
	qmu    sync.Mutex
	queues map[state.Serial]chan struct{}
	last   *kernel.Snapshot
	// observations counts the observations that began, and lastSeq is the
	// number of the one in last.
	observations, lastSeq int
	// unknown are the latest changes of kernel objects that have no row in
	// their tables, as Observe logged them, until UnknownSeen.
	unknown []string
	// unownedBinds are the lease binds that belong to no memdev because
	// their node mount is gone. A start could not unmount them, so every
	// release tries again.
	unownedBinds []string
	// running is the number of requests in progress (Request). started is
	// the number of requests that started. observed is the value of started
	// when the latest observation (last) began.
	running, started, observed int
	hollowLogged               map[string]bool
	// probes are the results of the address line probes on the local
	// memdevs (Options.ProbesFile).
	probes map[state.Serial]state.Probe
	// probesFile serializes saveProbe. Each save writes every result, and
	// no write may overtake a later one. Take it before qmu.
	probesFile sync.Mutex

	// afterCommit is called after every engine commit that the store
	// applied. It is nil outside the tests that stop the process at an
	// engine commit. The store's AfterCommit sees the commits of the
	// kubelet plugins too.
	afterCommit func()
}

// Options configure an Engine.
type Options struct {
	// Kernel observes and changes the kernel objects.
	Kernel *kernel.Kernel
	// Store keeps the records.
	Store *store.Store
	// MountsDirs are the directories of the mode fs node mounts of each
	// source, <plugin data dir of the driver>/mounts.
	MountsDirs map[state.Source]string
	// LeaseFsRoot is the directory that holds the lease-fs directories of
	// the lease claims. "" means that the engine makes and sweeps no lease
	// binds.
	LeaseFsRoot string
	// FSTypes are the filesystem types that mode fs may mount, none when
	// empty.
	FSTypes []string
	// Fence fences a NUMA node before its memory goes online. nil means no
	// fencing. It returns when the node is fenced, when it can only record
	// the node for a later fence, or when its context (Timeouts.Fence) ends.
	Fence func(ctx context.Context, numaNode int)
	// LocalGuard returns an error if the engine must not make a local grant
	// on the serial, because a pool ResourceSlice lists the serial now. It
	// lists the slices afresh, and a failed list is an error. nil means no
	// such check.
	LocalGuard func(ctx context.Context, serial state.Serial) error
	// Shared tells whether a local memdev is shared: configured shared, or
	// used shared by a claim since the configuration was last read. nil
	// means that no memdev is shared.
	Shared func(serial state.Serial) bool
	// ProbeAddressing runs the address line probe on the new regions of
	// local memdevs. ProbesFile keeps the probes that found aliasing. ""
	// means no file.
	ProbeAddressing bool
	ProbesFile      string
	// Revoke revokes the NUMA node that the grant ref of a companion claim
	// lends (lend.NUMANodes). The engine does not release a grant whose
	// Revoke fails. nil means no lends.
	Revoke func(ctx context.Context, ref state.GrantRef, lend state.GrantLend) error
	// Sources are the sources whose records the engine owns. nil means all.
	Sources []state.Source
	// Timeouts bound the waits. A zero value means the default.
	Timeouts Timeouts
}

// Timeouts bound the waits of the engine.
type Timeouts struct {
	// Memdev is how long a pool grant waits for its memdev to appear.
	Memdev time.Duration
	// ProbeGrace is how long a pool grant waits for the driver of a memdev
	// that is present.
	ProbeGrace time.Duration
	// RegionRetry is the pause before the one retry of a region creation
	// when the memdev had no endpoint port yet.
	RegionRetry time.Duration
	// Settle is how long a pool grant waits for the kernel to set up its
	// region. For a ram region the kernel sets up the dax region and the
	// memory blocks. For a pmem region it sets up the nd region and the
	// namespaces. LocalSettle is the same wait for a local grant.
	Settle, LocalSettle time.Duration
	// Restore is how long the verification of a block device waits for its
	// region's namespaces.
	Restore time.Duration
	// Holder is how long one release waits until the block devices of its
	// persistent grants have no holder.
	Holder time.Duration
	// Rollback bounds a rollback and the release of leftovers. They do not
	// end with the context of the request.
	Rollback time.Duration
	// OfflineSettle is how long memory blocks must stay offline before
	// their dax device changes driver. Offline is how long the engine
	// tries to offline them again when they come online.
	OfflineSettle, Offline time.Duration
	// Fence bounds the fence of a NUMA node. When it ends first, the
	// memory goes online anyway, with a warning.
	Fence time.Duration
}

// These constants are the defaults of Timeouts.
const (
	defaultMemdevTimeout = 30 * time.Second
	defaultProbeGrace    = 2 * time.Second
	defaultRegionRetry   = 3 * time.Second
	defaultSettle        = 30 * time.Second
	defaultRestore       = 5 * time.Second
	defaultHolderWait    = 10 * time.Second
	defaultRollback      = time.Minute
	defaultOfflineSettle = 500 * time.Millisecond
	defaultOffline       = 30 * time.Second
	defaultFence         = 10 * time.Second
	// holderPoll is the interval between the checks in the holder wait.
	holderPoll = 100 * time.Millisecond
)

// withDefaults returns the timeouts with the defaults for zero values.
func (t Timeouts) withDefaults() Timeouts {
	set := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	set(&t.Memdev, defaultMemdevTimeout)
	set(&t.ProbeGrace, defaultProbeGrace)
	set(&t.RegionRetry, defaultRegionRetry)
	set(&t.Settle, defaultSettle)
	set(&t.LocalSettle, defaultSettle)
	set(&t.Restore, defaultRestore)
	set(&t.Holder, defaultHolderWait)
	set(&t.Rollback, defaultRollback)
	set(&t.OfflineSettle, defaultOfflineSettle)
	set(&t.Offline, defaultOffline)
	set(&t.Fence, defaultFence)
	return t
}

// New returns an engine over the kernel and the store of opts.
func New(opts Options) (*Engine, error) {
	if opts.Kernel == nil || opts.Store == nil {
		return nil, errors.New("engine: a kernel and a store are required")
	}
	opts.Timeouts = opts.Timeouts.withDefaults()
	probes, err := loadProbes(opts.ProbesFile)
	if err != nil {
		return nil, err
	}
	return &Engine{
		k:            opts.Kernel,
		store:        opts.Store,
		opts:         opts,
		queues:       map[state.Serial]chan struct{}{},
		hollowLogged: map[string]bool{},
		probes:       probes,
	}, nil
}

// settle returns how long a grant of the source waits for the kernel to
// set up its region.
func (e *Engine) settle(source state.Source) time.Duration {
	if source == state.SourceLocal {
		return e.opts.Timeouts.LocalSettle
	}
	return e.opts.Timeouts.Settle
}

// GrantRequest is a grant that a kubelet plugin asks the engine to realise:
// the result of a claim on a memdev, with what the claim asks and the
// memdev facts.
type GrantRequest struct {
	Ref    state.GrantRef
	Serial state.Serial
	Asked  state.Asked
	// Facts are the memdev facts that the source knows (the pool
	// controller's status data, the local configuration).
	Facts state.MemdevFacts
	// SingleHost tells that no other host has the device while the claim
	// is allocated. For a pool device it is true when the status data says
	// singleHost or exclusive, or when the device is not shared.
	SingleHost bool
	// BindTarget is the lease bind of a companion claim's mode fs grant,
	// <lease claim FSDir>/<name>. "" means none.
	BindTarget string
	// Lend is the lend of a companion claim's grant. It is nil for other
	// grants. In mode fs the engine binds the lease. In mode numa the
	// kubelet plugin lends the NUMA node after PrepareGrants returns, and
	// records the lend before that (RecordLend). The kubelet plugin revokes
	// the lend before ReleaseGrants. The engine revokes it (Options.Revoke)
	// before the rollback of a later Prepare releases the grant, and it keeps
	// the grant when that fails.
	Lend *state.GrantLend
}

// queue returns the queue of the memdev with the serial.
func (e *Engine) queue(serial state.Serial) chan struct{} {
	e.qmu.Lock()
	defer e.qmu.Unlock()
	q := e.queues[serial]
	if q == nil {
		q = make(chan struct{}, 1)
		e.queues[serial] = q
	}
	return q
}

// acquire waits for the queue of the memdev with the serial and returns
// the function that leaves the queue. A request whose ctx ended does not
// start.
func (e *Engine) acquire(ctx context.Context, serial state.Serial) (func(), error) {
	q := e.queue(serial)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("waiting for the requests of memdev %s: %w", serial, err)
	}
	select {
	case q <- struct{}{}:
		return func() { <-q }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the requests of memdev %s: %w", serial, ctx.Err())
	}
}

// tryAcquire takes the queue of the memdev with the serial when it is
// free and returns the function that leaves the queue. It returns nil when
// another request of the memdev is in progress.
func (e *Engine) tryAcquire(serial state.Serial) func() {
	q := e.queue(serial)
	select {
	case q <- struct{}{}:
		return func() { <-q }
	default:
		return nil
	}
}

// locked runs fn, a short kernel call, holding the engine lock.
func (e *Engine) locked(fn func() error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return fn()
}

// records returns the records of the last written document. The caller must
// not change them.
func (e *Engine) records() *state.Records {
	return &e.store.Snapshot().Records
}

// commit applies fn to the records in one durable commit. The rollback
// timeout, not ctx, bounds the wait in the store queue.
func (e *Engine) commit(ctx context.Context, fn func(r *state.Records) error) error {
	return e.commitAs(ctx, store.Durable, fn)
}

// commitAs is commit with the durability d.
func (e *Engine) commitAs(ctx context.Context, d store.Durability, fn func(r *state.Records) error) error {
	cctx, cancel := e.rollbackContext(ctx)
	defer cancel()
	err := e.store.Commit(cctx, d, func(doc *store.Document) error { return fn(&doc.Records) })
	if err == nil && e.afterCommit != nil {
		e.afterCommit()
	}
	return err
}

// rollbackContext returns the context for a rollback or a release of
// leftovers. ctx does not end it, and the rollback timeout bounds it.
func (e *Engine) rollbackContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), e.opts.Timeouts.Rollback)
}

// owns tells whether the engine owns the source's records
// (Options.Sources).
func (e *Engine) owns(source state.Source) bool {
	return e.opts.Sources == nil || slices.Contains(e.opts.Sources, source)
}

// ownsAll tells whether the engine owns the records of every source.
func (e *Engine) ownsAll() bool {
	return e.owns(state.SourcePool) && e.owns(state.SourceLocal)
}

// memdevText names the memdev of a source and serial in log lines, for
// example "pool memdev 0xc1ae0001".
func memdevText(source state.Source, serial state.Serial) string {
	return string(source) + " memdev " + serial.String()
}

// roWord returns the mount option for a read-only or a read-write mount.
func roWord(readOnly bool) string {
	if readOnly {
		return "ro"
	}
	return "rw"
}

// removeRecord removes the records of a section that drop selects.
func removeRecord[T any](records *[]T, drop func(*T) bool) {
	*records = slices.DeleteFunc(*records, func(r T) bool { return drop(&r) })
}

// removeRef returns a copy of refs without ref.
func removeRef[T comparable](refs []T, ref T) []T {
	return slices.DeleteFunc(slices.Clone(refs), func(r T) bool { return r == ref })
}

// addRef returns refs with ref, once.
func addRef[T comparable](refs []T, ref T) []T {
	if slices.Contains(refs, ref) {
		return refs
	}
	return append(refs, ref)
}

// memdevName returns the name of the memdev with the serial. It takes the
// name from the memdev record, else from the kernel, else it uses the
// serial.
func (e *Engine) memdevName(serial state.Serial) string {
	if m := e.records().Memdev(serial); m != nil && m.Name != "" {
		return m.Name
	}
	if name, err := e.k.FindMemdev(uint64(serial)); err == nil {
		return name
	}
	return serial.String()
}

// since returns the time since start in milliseconds for logs, for example
// "12.345ms".
func since(start time.Time) string {
	return fmt.Sprintf("%.3fms", float64(time.Since(start))/float64(time.Millisecond))
}

// claimNameOf returns the claim name of the grant ref from its
// preparation, else the claim uid.
func (e *Engine) claimNameOf(ref state.GrantRef) string {
	if p := e.records().PreparationOf(ref); p != nil && p.ClaimName != "" {
		return p.ClaimName
	}
	return ref.Claim
}

// deviceNameOf returns the DRA device of the grant ref from its
// preparation's result, else the ref.
func (e *Engine) deviceNameOf(ref state.GrantRef) string {
	if p := e.records().PreparationOf(ref); p != nil {
		if res := p.Result(ref.Result); res != nil && res.Device != "" {
			return res.Device
		}
	}
	return ref.String()
}
