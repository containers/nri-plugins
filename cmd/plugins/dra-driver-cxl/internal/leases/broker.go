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
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/lend"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
)

// The lease broker serves the lease sockets of lease claims. A request
// from a container makes the broker create a ResourceClaim and a companion
// pause pod "cxl-lease-<id>" in the container's namespace. The pod is
// pinned to this node. The scheduler allocates a local memdev (cxl.nri.io)
// or a pool device to the claim. For a pool device, the pool controller
// attaches the device. Then kubelet prepares the claim through the device's
// driver, and the driver lends the memory to the requesting container
// with the hooks of lend.LeaseHooks. Deleting the companion releases the
// lease. See docs/memory/cxl/leases.md.

const (
	// DefaultWait is the wait time of a request that gives none
	// (--lease-wait).
	DefaultWait = 120 * time.Second
	// DefaultCompanionImage is the default image of the companion pods
	// (--lease-companion-image).
	DefaultCompanionImage = "registry.k8s.io/pause:3.10"
	// DefaultCLI is the host path of the cxl-request CLI (--lease-cli).
	DefaultCLI = "/usr/local/bin/cxl-request"

	// maxRequestLine bounds a request line.
	maxRequestLine = 64 * 1024
)

// apiTimeout bounds one Kubernetes API call.
var apiTimeout = 15 * time.Second

var (
	errLendingUnavailable = lend.ErrLendingUnavailable
	errNotOurPod          = errors.New("not a container of the claim's pod")
	errPoolDisabled       = errors.New("pool driver disabled (--pool=false)")
	errTooManyRequests    = errors.New("too many requests (--lease-requests-per-minute)")
)

// Timeouts are the waits and periods of the broker. A zero field means
// the default.
type Timeouts struct {
	// Close bounds how long the Unprepare of a lease claim waits until its
	// leases are revoked and the deletion of their companions is requested.
	// It does not wait until the companions are gone, because cxl.nri.io
	// unprepares the companion of a local lease and the kubelet plugin
	// helper serializes its calls. The default is 5 s.
	Close time.Duration
	// Poll is the period of the waits for lease changes. The default is
	// 500 ms.
	Poll time.Duration
	// Reconcile is the period of the reconcile. The default is 60 s.
	Reconcile time.Duration
	// CreatingGrace is how long a lease may stay CREATING before the
	// reconcile takes it as left over by a crash. The default is 2 min.
	CreatingGrace time.Duration
	// SyncWait bounds how long the first reconcile waits for the container
	// plugin to synchronize. The default is 30 s.
	SyncWait time.Duration
	// Persist bounds how long a commit of the records waits. The default
	// is 1 min.
	Persist time.Duration
}

// withDefaults returns the timeouts with the default in each zero field.
func (t Timeouts) withDefaults() Timeouts {
	t.Close = cmp.Or(t.Close, 5*time.Second)
	t.Poll = cmp.Or(t.Poll, 500*time.Millisecond)
	t.Reconcile = cmp.Or(t.Reconcile, 60*time.Second)
	t.CreatingGrace = cmp.Or(t.CreatingGrace, 2*time.Minute)
	t.SyncWait = cmp.Or(t.SyncWait, 30*time.Second)
	t.Persist = cmp.Or(t.Persist, time.Minute)
	return t
}

// Options are the settings of a Broker.
type Options struct {
	// Store keeps the lease and lease claim records.
	Store *store.Store
	// Client is the Kubernetes client.
	Client coreclientset.Interface
	// NodeName is the node of the driver.
	NodeName string
	// DataDir is the plugin data directory of cxl.nri.io.
	DataDir string
	// CLI is the host path of cxl-request. Image is the image of the
	// companion pods, and "" means DefaultCompanionImage. WaitDefault is
	// the wait time of a request that gives none, and 0 means DefaultWait.
	CLI         string
	Image       string
	WaitDefault time.Duration
	// PoolDriver is the name of the pool driver, or "" if it is disabled.
	PoolDriver string
	// MountPoints returns the mount points of the driver's mount
	// namespace.
	MountPoints func() ([]string, error)
	// OpenDevice opens the device of a dax or block lease, read-only or
	// read-write, for passing it to a container.
	OpenDevice func(ctx context.Context, path string, readOnly bool) (*os.File, error)
	// PublishedDevice returns the driver and the device of a serial in the
	// ResourceSlices. It returns this node's local memdev if there is one,
	// otherwise a device of the pool driver. The device is nil if there is
	// none.
	PublishedDevice func(serial uint64) (driver string, dev *resourcev1.Device)
	// identity finds the containers of the processes that connect to the
	// sockets. It is used only if Start gets a NRI plugin, because without
	// one the broker refuses every request. If it is nil, the broker uses
	// the container table of that plugin.
	identity Identity
	// Timeouts are the waits and periods.
	Timeouts Timeouts
	// NewID returns a new lease id. If it is nil, the id is 8 random hex
	// digits.
	NewID func() string
	// Limits are the limits of the sockets and of the leases of a pod.
	Limits Limits
}

// Limits bound what the containers of a pod can make the broker hold. A
// zero field means the default.
type Limits struct {
	// MaxConnections is the number of open connections of a lease claim's
	// socket.
	MaxConnections int
	// IdleTimeout is how long a connection may stay without a request.
	IdleTimeout time.Duration
	// MaxPerPod is the number of leases of a pod.
	MaxPerPod int
	// LeasesPerNode is the number of leases of the node.
	LeasesPerNode int
	// RequestsPerMinute is the rate of a lease claim's lease requests. It
	// is also their burst size.
	RequestsPerMinute int
}

const (
	// DefaultMaxConnections is the default limit of open connections on
	// a lease claim's socket.
	DefaultMaxConnections = 64
	// DefaultIdle is the default limit of the time that a connection may
	// stay without a request.
	DefaultIdle = 10 * time.Minute
	// DefaultMaxLeasesPerPod is the default limit of a pod's leases.
	DefaultMaxLeasesPerPod = 16
	// DefaultMaxLeasesPerNode is the default limit of the node's leases.
	// Each lease has a companion pod on the node.
	DefaultMaxLeasesPerNode = 32
	// DefaultRequestsPerMinute is the default rate of a lease claim's
	// lease requests.
	DefaultRequestsPerMinute = 32
)

// withDefaults returns the limits with the default in each zero field.
func (l Limits) withDefaults() Limits {
	l.MaxConnections = cmp.Or(l.MaxConnections, DefaultMaxConnections)
	l.IdleTimeout = cmp.Or(l.IdleTimeout, DefaultIdle)
	l.MaxPerPod = cmp.Or(l.MaxPerPod, DefaultMaxLeasesPerPod)
	l.LeasesPerNode = cmp.Or(l.LeasesPerNode, DefaultMaxLeasesPerNode)
	l.RequestsPerMinute = cmp.Or(l.RequestsPerMinute, DefaultRequestsPerMinute)
	return l
}

// Broker is the lease broker of the node. It manages the pods' lease
// claims and their sockets, the leases that containers ask for on the
// sockets, and the leases' companions.
//
// Identity: the driver has one broker per process, and --leases enables it.
//
// States: the lease and lease claim records (state.Lease and
// state.LeaseClaim, in lease.go and leaseclaim.go) live only in the store.
// The broker keeps the following in process memory, not in records: the
// NRI plugin and the identity of the connecting processes, the sockets
// and their connections, the running releases, the claims whose
// directories are being removed (CLOSED and REMOVING), the leases that
// failed at the start, and the lends of released leases that a revoke
// failed to take back.
//
// Transitions: state.LeaseTable and state.LeaseClaimTable define them.
// The functions apply and applyClaim run them, with their checks, inside
// the commits of the records.
//
// Invariants: a lease is in releasing from before the commit that starts
// its release until its release worker ends, so the broker releases it
// once. A running release always belongs to a lease with ReleaseRequested.
// The next reconcile releases again a RELEASING or RELEASING_BUSY lease
// that has no running release.
//
// Persistence: the broker commits every change durably before the act that
// depends on it. A failed commit means that the change did not happen. The
// request then gets an error or the unchanged answer, and the release
// worker and the reconcile try again. A read of records is the store's
// snapshot. The broker takes it without mu, so it can be stale. A change
// that the broker decides on it is checked again inside its commit, on
// the records that it changes. A snapshot read before a commit only avoids
// the commit when there is nothing to change.
//
// Locks and waits: mu guards the process memory. It is a leaf lock among
// the driver's locks. The broker holds it across a socket's file
// operations, and never across a commit, an API call or a call of the NRI
// plugin. A commit function changes only the records. It takes no lock
// and waits for nothing, because it runs inside the store's commit (the
// DRA driver also runs the step of PreparedStep inside its own commit). A
// commit waits at most Timeouts.Persist. Waiters poll changed and also
// every Timeouts.Poll.
type Broker struct {
	opts Options
	st   *store.Store
	t    Timeouts

	// mu guards the fields below: a leaf lock.
	mu sync.Mutex
	// started tells that Start ran. containers is the NRI plugin, and nil
	// means that NRI is not connected. identity finds the containers of
	// the connecting processes, and nil means that the broker refuses
	// requests.
	started    bool
	containers Containers
	identity   Identity
	// listeners are the sockets of the lease claims by uid, and conns are
	// their open connections.
	listeners map[string]*net.UnixListener
	conns     map[string]map[*net.UnixConn]bool
	// requests are the lease claims' token buckets by uid. They limit the
	// requests that make API calls.
	requests map[string]flowcontrol.PassiveRateLimiter
	// warnings count the sockets' warnings by lease claim (uid) and
	// reason.
	warnings map[string]map[string]*warningCount
	// releasing are the leases whose release is running or being
	// committed.
	releasing map[string]bool
	// removing are the lease claims (uid) whose directories are being
	// removed (removeClaimDirs, without mu). The broker closes the claim's
	// channel when the removal ends, and it does not start the claim's
	// socket before that.
	removing map[string]chan struct{}
	// unrestored are the leases that failed at the start because the
	// device of their companion was not restored. Start releases them.
	unrestored []string
	// relends are the lends that relendContainer made for leases that are
	// no longer READY and could not revoke. The reconcile revokes them
	// again. A restart forgets them, and that is safe: the restarted NRI
	// plugin knows only the lends of READY leases, so it fences a container
	// from the node of such a lend.
	relends map[relend]bool
	// changed is closed and replaced on every change.
	changed chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New returns a broker with the lease claims and leases that it loads from
// the store. It fails the READY leases whose companion's device the start
// did not restore, and it starts the sockets of the lease claims. The
// broker answers requests with "lending unavailable" until Start.
func New(opts Options) (*Broker, error) {
	switch {
	case opts.Store == nil:
		return nil, errors.New("lease broker: the broker needs the state store")
	case opts.Client == nil:
		return nil, errors.New("lease broker: the broker needs a Kubernetes client")
	case opts.MountPoints == nil || opts.OpenDevice == nil || opts.PublishedDevice == nil:
		return nil, errors.New("lease broker: the broker needs the mount points and the devices of the node")
	}
	if opts.WaitDefault <= 0 {
		opts.WaitDefault = DefaultWait
	}
	opts.Image = cmp.Or(opts.Image, DefaultCompanionImage)
	opts.Limits = opts.Limits.withDefaults()
	if opts.NewID == nil {
		opts.NewID = randomLeaseID
	}
	if err := os.MkdirAll(filepath.Join(opts.DataDir, leaseDirName), 0755); err != nil {
		return nil, fmt.Errorf("lease broker: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Broker{
		opts:      opts,
		st:        opts.Store,
		t:         opts.Timeouts.withDefaults(),
		listeners: map[string]*net.UnixListener{},
		conns:     map[string]map[*net.UnixConn]bool{},
		requests:  map[string]flowcontrol.PassiveRateLimiter{},
		warnings:  map[string]map[string]*warningCount{},
		releasing: map[string]bool{},
		removing:  map[string]chan struct{}{},
		relends:   map[relend]bool{},
		changed:   make(chan struct{}),
		ctx:       ctx,
		cancel:    cancel,
	}
	if err := b.st.Lost(); err != nil {
		klog.Errorf("lease broker: %v; starting with an empty lease table", err)
	}
	b.unrestored = b.failUnrestored()
	b.recoverClaims()
	b.sweepFsDirs(state.TriggerRecover)
	r := b.records()
	klog.Infof("lease broker: loaded %d lease claims and %d leases from %s", len(r.LeaseClaims), len(r.Leases),
		filepath.Join(opts.DataDir, store.FileName))
	return b, nil
}

// randomLeaseID returns 4 random bytes as 8 hex digits.
func randomLeaseID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

// Start sets the NRI plugin and registers the broker's callbacks with it.
// A nil plugin means that NRI is not connected, and then requests fail.
// Start also releases the leases that failed at the start and starts the
// reconcile loop.
func (b *Broker) Start(containers Containers) {
	b.mu.Lock()
	b.started = true
	b.containers = containers
	if containers != nil {
		b.identity = b.opts.identity
		if b.identity == nil {
			b.identity = tableIdentity{containers: containers}
		}
	}
	unrestored := b.unrestored
	b.unrestored = nil
	b.notify()
	b.mu.Unlock()
	if containers != nil {
		containers.OnContainerGone(b.containerGone)
		containers.OnContainerStarted(b.containerStarted)
	}
	for _, id := range unrestored {
		b.startRelease(id, "companion not restored", state.TriggerRecover)
	}
	b.wg.Add(1)
	go b.reconcileLoop(containers)
}

// Stop closes the sockets, ends their connections and waits until the
// background work stops. A request in progress gets its answer. Stop keeps
// the leases, so a restarted plugin continues with them.
func (b *Broker) Stop() {
	if b == nil {
		return
	}
	b.cancel()
	b.mu.Lock()
	for uid, l := range b.listeners {
		_ = l.Close()
		delete(b.listeners, uid)
	}
	// only the read side: a request in progress can still write its answer
	for _, conns := range b.conns {
		for c := range conns {
			_ = c.CloseRead()
		}
	}
	b.mu.Unlock()
	b.wg.Wait()
}

// notify wakes up the waiters of lease changes. The caller must hold b.mu.
func (b *Broker) notify() {
	close(b.changed)
	b.changed = make(chan struct{})
}

// waitFor polls cond on every lease change and every poll interval until
// it is true or ctx is done.
func (b *Broker) waitFor(ctx context.Context, cond func() bool) error {
	for {
		b.mu.Lock()
		ch := b.changed
		b.mu.Unlock()
		if cond() {
			return nil
		}
		t := time.NewTimer(b.t.Poll)
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			if cond() {
				return nil
			}
			return ctx.Err()
		}
		t.Stop()
	}
}

// records returns the records of the store's snapshot. The caller must not
// change them.
func (b *Broker) records() *state.Records {
	return &b.st.Snapshot().Records
}

// refusal is the error that a commit function returns to refuse the
// change.
type refusal struct{ error }

// commit commits fn, a change of the records, durably and wakes up the
// waiters. It returns the error of fn as it is, or the error of the commit.
// With an error, the change did not happen. A result that fn leaves in a
// variable of the caller is valid only if commit returns no error.
func (b *Broker) commit(fn func(r *state.Records) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), b.t.Persist)
	defer cancel()
	err := b.st.Commit(ctx, store.Durable, func(doc *store.Document) error {
		if err := fn(&doc.Records); err != nil {
			return refusal{err}
		}
		return nil
	})
	b.mu.Lock()
	b.notify()
	b.mu.Unlock()
	if r := (refusal{}); errors.As(err, &r) {
		return r.error
	}
	if err != nil {
		return fmt.Errorf("lease broker: %w", err)
	}
	return nil
}

// change commits fn, a change of the records that is never refused, and
// reports whether the commit succeeded. It logs a failed commit.
func (b *Broker) change(fn func(r *state.Records)) bool {
	if err := b.commit(func(r *state.Records) error { fn(r); return nil }); err != nil {
		klog.Errorf("%v", err)
		return false
	}
	return true
}

// apply takes the lease to the state to on trigger if the lease table has
// the transition, and reports whether it did. It logs a refused
// transition.
func apply(l *state.Lease, to state.LeaseState, trigger state.Trigger) bool {
	if err := fsm.Apply(&state.LeaseTable, &l.State, to, trigger); err != nil {
		klog.Errorf("lease broker: lease %s: %v", l.ID, err)
		return false
	}
	return true
}

// applyClaim takes the lease claim to the state to on trigger if the lease
// claim table has the transition, and reports whether it did. It logs a
// refused transition.
func applyClaim(c *state.LeaseClaim, to state.LeaseClaimState, trigger state.Trigger) bool {
	if err := fsm.Apply(&state.LeaseClaimTable, &c.State, to, trigger); err != nil {
		klog.Errorf("lease broker: lease claim %s: %v", c.UID, err)
		return false
	}
	return true
}

// leasesOf returns the leases of the records r that belong to the lease
// claim.
func leasesOf(r *state.Records, claimUID string) []*state.Lease {
	var out []*state.Lease
	for i := range r.Leases {
		if l := &r.Leases[i]; l.Claim == claimUID {
			out = append(out, l)
		}
	}
	return out
}

// apiContext returns the context of one API call, with the API timeout.
func (b *Broker) apiContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(b.ctx, apiTimeout)
}

var (
	_ lend.LeaseHooks      = (*Broker)(nil)
	_ lend.LeaseClaims     = (*Broker)(nil)
	_ lend.PreparedStepper = (*Broker)(nil)
)
