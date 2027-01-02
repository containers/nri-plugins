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
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/engine"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/lend"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// Plugin is one DRA driver of the process and a kubelet plugin. It is
// either cxl.nri.io or the pool driver. cxl.nri.io serves the local
// memdevs, the regions, the DRAM and the lease device of the node, and it
// publishes the node's ResourceSlices. The pool driver serves the devices
// that pool controllers attach to the node. The two differ only in their
// SourceRules.
//
// Identity: the DRA driver name.
//
// States: the Preparation of each claim of the driver (state.Preparation,
// one per claim UID and driver, in the table state.PreparationTable).
//
// Transitions: Prepare moves a claim from NONE, STALE or KEPT to PREPARING
// and then to PREPARED. It checks every result before PREPARING, and it
// commits the intent before the engine touches a device. PREPARED means
// that the grants are realised and that the lend of a companion is done or
// the CDI spec is written. After a failure, the rollback leads to KEPT or
// NONE. A Prepare of a prepared claim returns its result. It announces a
// companion again and mounts unrestored node mounts again. Unprepare first
// closes the lease claims (cxl.nri.io), tells the companion and revokes its
// lend. Then it moves the claim from PREPARED to UNPREPARING, releases the
// grants and moves the claim to NONE. The state table is in internal/state.
//
// Invariants: the grants of a PREPARED claim are REALISED. The driver's CDI
// spec has the devices of its PREPARED and UNPREPARING claims that are not
// companions, and with the lease broker, a device for each lease claim. A
// companion claim has no CDI device.
//
// Persistence: the preparations are records in the store. The driver
// commits them durably before kubelet gets a response. It derives the CDI
// spec from them and from the lease claims. A Prepare or an Unprepare that
// committed a change of the records asks the publisher for a rescan when it
// ends.
//
// Locks and waits: the kubelet helper serializes the driver's Prepares and
// Unprepares, and with them the writes of its CDI spec. mu guards the
// in-flight serials, the unrestored claims and the late settings. A Prepare
// waits up to 30 s for the first NRI Synchronize. The driver asks for the
// rescan with no plugin or engine lock held, and it does not wait for the
// rescan.
type Plugin struct {
	rules    SourceRules
	st       *store.Store
	engine   *engine.Engine
	nodeName string
	roots    roots
	lender   *lender
	local    LocalConfig
	onShared func(serial uint64)
	// shutdown receives a fatal error of the kubelet plugin helper. It is nil
	// for none.
	shutdown func(err error)
	// publisher publishes the node's ResourceSlices. It is nil for none.
	publisher *Publisher
	helper    *kubeletplugin.Helper
	cdi       *cdiapi.Cache

	// mu guards the fields below. It is a leaf lock.
	mu      sync.Mutex
	leases  lend.LeaseClaims
	waitNRI func(ctx context.Context) error
	// onRegistered runs each time the kubelet has registered the plugin.
	onRegistered func()
	// inflight counts the Prepares in progress, by serial.
	inflight map[uint64]int
	// unrestored holds why the claims (by uid) have had no CDI devices since
	// the start: their node mounts did not mount again.
	unrestored map[string]error
}

// Options are the settings of a Plugin.
type Options struct {
	// Rules are the driver's SourceRules.
	Rules SourceRules
	// Store keeps the records, and Engine realises the grants.
	Store  *store.Store
	Engine *engine.Engine
	// NodeName is the driver's node. SysRoot and DevRoot are the sysfs mount
	// point and the directory of the device nodes in the result paths. They
	// default to "/sys" and "/dev".
	NodeName, SysRoot, DevRoot string
	// CDI is the CDI cache that the driver writes its spec with. It is nil for
	// none.
	CDI *cdiapi.Cache
	// Local configures the local memdevs (cxl.nri.io). New needs both of its
	// callbacks when Managed is set.
	Local LocalConfig
	// OnShared receives the serial of a local memdev that a claim uses as
	// shared. It is nil for none.
	OnShared func(serial uint64)
	// Shutdown receives a fatal error of the kubelet plugin helper, for
	// example a failed gRPC server, after which kubelet cannot reach the
	// driver. The callback stops the driver. It is nil for none.
	Shutdown func(err error)
	// Publisher publishes the node's ResourceSlices. The plugin asks it to
	// rescan after a request that changed the records. The rules that publish
	// look up the devices of their claims in its last publication.
	Publisher *Publisher
}

// New returns the plugin for the rules over the store and the engine. Its
// lender cannot lend until it is set up (Plugin.Lender).
func New(opts Options) (*Plugin, error) {
	if opts.Store == nil || opts.Engine == nil {
		return nil, fmt.Errorf("%s: the plugin needs the state store and the device engine", opts.Rules.Name)
	}
	if opts.Rules.Source != state.SourceLocal && opts.Rules.Source != state.SourcePool {
		return nil, fmt.Errorf("%s: rules of source %q: not those of localRules or poolRules", opts.Rules.Name, opts.Rules.Source)
	}
	if opts.Rules.publishes() && opts.Publisher == nil {
		return nil, fmt.Errorf("%s: the plugin publishes and needs the publisher", opts.Rules.Name)
	}
	if opts.Local.Managed && (opts.Local.UsableSize == nil || opts.Local.Coherent == nil) {
		return nil, fmt.Errorf("%s: managed local memdevs need the UsableSize and Coherent callbacks", opts.Rules.Name)
	}
	return &Plugin{
		rules:      opts.Rules,
		st:         opts.Store,
		engine:     opts.Engine,
		nodeName:   opts.NodeName,
		roots:      newRoots(opts.SysRoot, opts.DevRoot),
		cdi:        opts.CDI,
		local:      opts.Local,
		onShared:   opts.OnShared,
		shutdown:   opts.Shutdown,
		publisher:  opts.Publisher,
		lender:     newLender(opts.Rules.Name),
		inflight:   map[uint64]int{},
		unrestored: map[string]error{},
	}, nil
}

// Name returns the DRA driver name of the plugin, "" for nil.
func (p *Plugin) Name() string {
	if p == nil {
		return ""
	}
	return p.rules.Name
}

// Engine returns the device engine of the plugin.
func (p *Plugin) Engine() *engine.Engine {
	return p.engine
}

// Rules returns the rules of the plugin.
func (p *Plugin) Rules() SourceRules {
	return p.rules
}

// Lender returns the driver's lender of companion claims, or nil for a nil
// plugin.
func (p *Plugin) Lender() *lender {
	if p == nil {
		return nil
	}
	return p.lender
}

// SetLeases sets the lease broker of the claims on the lease device. A nil
// broker means that lending is disabled.
func (p *Plugin) SetLeases(leases lend.LeaseClaims) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.leases = leases
}

// SetWaitNRI sets the function that waits for the first NRI Synchronize
// before a Prepare goes on. A nil function means no wait.
func (p *Plugin) SetWaitNRI(wait func(ctx context.Context) error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.waitNRI = wait
}

// leaseClaims returns the lease broker of the claims on the lease device.
func (p *Plugin) leaseClaims() lend.LeaseClaims {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.leases
}

// OnRegistered sets the function that runs each time the kubelet has
// registered the plugin: after the start of the plugin and after every
// restart of the kubelet. Only from then on the kubelet calls the plugin.
// The function must not block. Set it before Start.
func (p *Plugin) OnRegistered(fn func()) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onRegistered = fn
}

// registration is a gRPC interceptor of the plugin's servers. It runs the
// OnRegistered function after the kubelet has told the plugin that it
// registered the plugin (NotifyRegistrationStatus). The kubelet makes that
// call after it took the plugin into use, so a Prepare works from then on.
func (p *Plugin) registration(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	resp, err := handler(ctx, req)
	if info.FullMethod != registerapi.Registration_NotifyRegistrationStatus_FullMethodName {
		return resp, err
	}
	if err != nil {
		// the helper returns an error for a failed registration
		klog.Warningf("%s: the kubelet did not register the plugin: %v", p.rules.Name, err)
		return resp, err
	}
	klog.Infof("%s: the kubelet registered the plugin", p.rules.Name)
	p.mu.Lock()
	fn := p.onRegistered
	p.mu.Unlock()
	if fn != nil {
		fn()
	}
	return resp, err
}

// Start starts the kubelet plugin with the options. The kubelet registers
// the plugin later (OnRegistered).
func (p *Plugin) Start(ctx context.Context, opts ...kubeletplugin.Option) error {
	opts = append(opts, kubeletplugin.GRPCInterceptor(p.registration))
	helper, err := kubeletplugin.Start(ctx, p, opts...)
	if err != nil {
		return fmt.Errorf("%s: starting the kubelet plugin: %w", p.rules.Name, err)
	}
	klog.Infof("%s: kubelet plugin started, waiting for the kubelet to register it", p.rules.Name)
	p.helper = helper
	return nil
}

// Stop stops the kubelet plugin. It does nothing for a nil plugin.
func (p *Plugin) Stop() {
	if p != nil && p.helper != nil {
		p.helper.Stop()
	}
}

// records returns the store's records. The caller must not change them.
func (p *Plugin) records() *state.Records {
	return &p.st.Snapshot().Records
}

// Records returns the plugin store's records. The caller must not change
// them.
func (p *Plugin) Records() *state.Records {
	return p.records()
}

// preparation returns the preparation of the claim uid of the driver, nil
// if there is none.
func (p *Plugin) preparation(uid string) *state.Preparation {
	return p.records().Preparation(p.rules.Name, uid)
}

// commit applies fn in one durable commit.
func (p *Plugin) commit(ctx context.Context, fn func(doc *store.Document) error) error {
	return commit(ctx, p.st, fn)
}

// allocatable returns the devices in the last publication of the node's
// ResourceSlice, which the scheduler allocated from. It returns nil for a
// driver that does not publish.
func (p *Plugin) allocatable() devicesInfo {
	if p.publisher == nil || !p.rules.publishes() {
		return nil
	}
	return p.publisher.Published()
}

// PrepareResourceClaims prepares the claims that kubelet sends, one by one.
// It first waits for the first NRI Synchronize, within a time bound. If the
// wait fails, every claim fails and kubelet retries. It logs a claim's error
// and returns it with the driver and the claim name.
func (p *Plugin) PrepareResourceClaims(ctx context.Context, claims []*resourcev1.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	klog.V(5).Infof("NodePrepareResource is called: request: %+v", claims)
	response := map[types.UID]kubeletplugin.PrepareResult{}
	p.mu.Lock()
	wait := p.waitNRI
	p.mu.Unlock()
	if wait != nil {
		if err := wait(ctx); err != nil {
			klog.Warningf("%s: preparing %d claims: %v", p.rules.Name, len(claims), err)
			for _, claim := range claims {
				response[claim.UID] = kubeletplugin.PrepareResult{Err: err}
			}
			return response, nil
		}
	}
	for _, claim := range claims {
		res := p.prepareClaim(ctx, claim)
		if res.Err != nil {
			res.Err = p.claimError(claim.Namespace, claim.Name, res.Err)
		}
		response[claim.UID] = res
	}
	return response, nil
}

// claimError logs and returns the error of the Prepare or Unprepare of the
// claim namespace/name, in the form "<driver>: claim <namespace>/<name>:
// <err>".
func (p *Plugin) claimError(namespace, name string, err error) error {
	err = fmt.Errorf("%s: claim %s/%s: %w", p.rules.Name, namespace, name, err)
	klog.Error(err)
	return err
}

// prepareClaim prepares a claim in one engine request. If the Prepare
// changed the records, it asks the publisher for a rescan.
func (p *Plugin) prepareClaim(ctx context.Context, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	// This defer comes first, so it runs after the request ends.
	defer p.republish(ctx, p.generation())
	ctx, end := p.engine.Request(ctx)
	defer end()
	return p.prepare(ctx, claim)
}

// prepare prepares a claim. It commits the preparation as PREPARING with
// its results and has the engine realise the grants of the claim's devices.
// Then it opens the lease socket of a result on the lease device, does the
// lend of a companion claim, writes the CDI devices and commits PREPARED. It
// does not prepare a claim again that is prepared already.
func (p *Plugin) prepare(ctx context.Context, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	uid := string(claim.UID)
	claimName := claim.Namespace + "/" + claim.Name
	if prep := p.preparation(uid); prep != nil && prep.Prepared() {
		return p.preparedAgain(ctx, claim, prep)
	}
	pr, err := p.validate(claim)
	if err != nil {
		return p.refuse(uid, claimName, err)
	}
	// The publisher must know the serials before the commit, which takes a
	// moment: a scan does not take the memdev of a pool claim as a local one.
	p.addInflight(pr.reqs, 1)
	defer p.addInflight(pr.reqs, -1)
	if err := p.commitPreparing(ctx, pr); err != nil {
		return failed(err)
	}
	if err := p.realise(ctx, pr); err != nil {
		return failed(err)
	}
	if err := p.openLeaseClaim(claim, pr); err != nil {
		p.rollback(ctx, uid, claimName, nil)
		return failed(err)
	}
	p.logPrepared(pr)
	if err := p.lendCompanion(ctx, pr); err != nil {
		return failed(err)
	}
	return p.finish(ctx, pr)
}

// logPrepared logs what each grant of a Prepare got.
func (p *Plugin) logPrepared(pr *prepare) {
	r := p.records()
	for i := range pr.reqs {
		req := &pr.reqs[i]
		g := r.Grant(req.Ref)
		if g == nil {
			continue
		}
		memdev := ""
		if m := r.Memdev(g.Serial); m != nil {
			memdev = m.Name
		}
		what := fmt.Sprintf("%s: claim %s: prepared %s (memdev 0x%x, share %v, mode %s, read-only %v) as %s %s",
			p.rules.Name, pr.claimName, pr.device(req.Ref), uint64(g.Serial), sharedGrant(g), g.Asked.Mode, g.Asked.ReadOnly,
			memdev, g.Got.Region)
		if g.Asked.Mode == state.ModeBlock || g.Asked.Mode == state.ModeFS {
			block, nodeMount, loop, fsType := "", "", "", ""
			if bd := g.Got.BlockDevice; bd != nil {
				block = bd.Name
			}
			if m := r.MountOf(g); m != nil {
				nodeMount, loop, fsType = m.Path, m.Loop, m.FSType
			}
			klog.Infof("%s namespace %s block %s access %q fs %q mount %q loop %q",
				what, g.Got.Namespace, block, g.Got.Mount, fsType, nodeMount, loop)
			continue
		}
		// The shares that the claim uses of a shared local memdev.
		uses := strings.TrimRight(" "+pr.uses[req.Ref], " ")
		klog.Infof("%s dax %s size %d NUMA node %d%s", what, g.Got.Dax, g.Got.Size, state.NUMANodeOf(g.Got.NUMANode), uses)
	}
}

// commitPreparing commits the Prepare's preparation as PREPARING with its
// results.
func (p *Plugin) commitPreparing(ctx context.Context, pr *prepare) error {
	lease := ""
	if pr.lend != nil {
		lease = pr.lend.Lease
	}
	return p.commit(ctx, func(doc *store.Document) error {
		return preparing(doc, p.rules.Name, pr.uid, pr.claimName, lease, pr.results)
	})
}

// realise has the engine realise the grants of a Prepare. If it fails, the
// engine rolls back, and realise commits the preparation as KEPT or removes
// it. It tells the broker about a failed lease bind.
func (p *Plugin) realise(ctx context.Context, pr *prepare) error {
	for _, req := range pr.reqs {
		if req.Asked.Kind == state.KindLocalShared && p.onShared != nil {
			p.onShared(uint64(req.Serial))
		}
	}
	if len(pr.reqs) == 0 {
		return nil
	}
	_, err := p.engine.PrepareGrants(ctx, pr.reqs)
	if err == nil {
		return nil
	}
	err = p.deviceError(pr, err)
	var be *engine.BindError
	if errors.As(err, &be) && pr.lend != nil {
		p.lender.Failed(pr.lend.Lease, err)
	}
	p.failedPrepare(ctx, pr.uid)
	return err
}

// finish writes the CDI spec with the devices of a Prepare whose grants are
// realised (a companion claim has none), commits the preparation as
// PREPARED and tells the broker about a companion claim. If the broker's
// hooks are a lend.PreparedStepper, the broker learns it in the same commit
// (the lease READY with its preparation PREPARED). Otherwise it learns it
// after the commit (lender.preparedStep). A failure rolls the Prepare back
// and tells the broker that the lend failed.
func (p *Plugin) finish(ctx context.Context, pr *prepare) kubeletplugin.PrepareResult {
	result := prepareResult(p.preparation(pr.uid), p.rules.CDIKind())
	var rec *lend.Companion
	// step changes the records in the PREPARED commit, and after runs once the
	// commit is done. Both do nothing for a claim that is not a companion.
	step, after := func(*state.Records) {}, func() {}
	var err error
	if pr.lend != nil {
		var devs []state.DeviceInfo
		rec, devs = p.lendAndDevices(p.preparation(pr.uid))
		step, after = p.lender.preparedStep(pr.lend.Lease, p.rules.Source, devs)
	} else {
		err = p.writeCDI(pr.uid)
	}
	if err == nil {
		err = p.commit(ctx, func(doc *store.Document) error {
			err := prepared(doc, p.rules.Name, pr.uid)
			if err == nil {
				step(&doc.Records)
			}
			return err
		})
	}
	if err != nil {
		p.rollback(ctx, pr.uid, pr.claimName, func() {
			if pr.lend != nil {
				p.lender.Failed(pr.lend.Lease, err)
			}
		})
		if pr.lend == nil {
			if cerr := p.writeCDI(""); cerr != nil {
				p.rollbackError(pr.claimName, cerr)
			}
		}
		return failed(err)
	}
	if rec != nil {
		klog.Infof("%s: claim %s: companion of lease %s of %s/%s/%s prepared (NUMA nodes %v, binds %v)",
			p.rules.Name, pr.claimName, rec.Lease, rec.Pod.Namespace, rec.Pod.Name, rec.Container, rec.NUMANodes, rec.Mounts)
	}
	after()
	return result
}

// failed returns the PrepareResult of a failed Prepare.
func failed(err error) kubeletplugin.PrepareResult {
	return kubeletplugin.PrepareResult{Err: err}
}

// refuse returns the result of a Prepare that is refused before it touches
// any device. It rolls nothing back. What an earlier Prepare of the claim
// made stays with the preparation for the next Prepare or the Unprepare,
// because a KEPT, PREPARING or STALE record keeps its state.
func (p *Plugin) refuse(uid, claimName string, err error) kubeletplugin.PrepareResult {
	if prep := p.preparation(uid); prep != nil {
		if serr := stays(prep, state.TriggerPrepare); serr != nil {
			klog.Errorf("%s: claim %s: %v", p.rules.Name, claimName, serr)
		}
	}
	return failed(err)
}

// rollbackTimeout bounds the cleanup after a failure.
const rollbackTimeout = time.Minute

// rollbackContext returns a context for the cleanup after a failure.
// Cancelling ctx does not cancel it.
func rollbackContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
}

// deviceError returns the error of a grant of a Prepare with the result's
// device and its serial added. A lease bind error already names the lease,
// so deviceError returns it as it is.
func (p *Plugin) deviceError(pr *prepare, err error) error {
	var ge *engine.GrantError
	var be *engine.BindError
	if !errors.As(err, &ge) || errors.As(err, &be) {
		return err
	}
	for i := range pr.reqs {
		if req := &pr.reqs[i]; req.Ref == ge.Ref {
			return fmt.Errorf("device %s (memdev 0x%x): %w", pr.device(req.Ref), uint64(req.Serial), ge.Err)
		}
	}
	return err
}

// openLeaseClaim opens the lease socket of a claim that has a result on the
// lease device.
func (p *Plugin) openLeaseClaim(claim *resourcev1.ResourceClaim, pr *prepare) error {
	if !pr.lease {
		return nil
	}
	leases := p.leaseClaims()
	if leases == nil {
		return errors.New("lending to running containers is disabled (--leases=false)")
	}
	if err := leases.OpenClaim(claim); err != nil {
		return fmt.Errorf("lease socket: %w", err)
	}
	return nil
}

// lendCompanion lends the NUMA nodes of the mode numa devices of a
// companion claim to the container named in its lend. It records each lend
// before it lends the node (the engine has bound the claim's mode fs
// device). On error it rolls the claim back.
func (p *Plugin) lendCompanion(ctx context.Context, pr *prepare) error {
	if pr.lend == nil {
		return nil
	}
	var err error
	for _, d := range claimInfo(p.st.Snapshot(), p.preparation(pr.uid), p.roots).Devices {
		if node := deviceNUMANode(&d); node >= 0 {
			if err = p.engine.RecordLend(ctx, state.GrantRef{Claim: pr.uid, Result: d.Result}, node); err != nil {
				break
			}
		}
	}
	lend := *pr.lend
	if err == nil {
		_, devs := p.lendAndDevices(p.preparation(pr.uid))
		err = p.lender.Lend(ctx, &lend, devs)
	}
	if err != nil {
		p.rollback(ctx, pr.uid, pr.claimName, func() { p.lender.Failed(lend.Lease, err) })
	}
	return err
}

// lendAndDevices returns the lend of a companion claim's preparation and
// its memdevs.
func (p *Plugin) lendAndDevices(prep *state.Preparation) (*lend.Companion, []state.DeviceInfo) {
	if prep == nil {
		return nil, nil
	}
	info := claimInfo(p.st.Snapshot(), prep, p.roots)
	devs := []state.DeviceInfo{}
	for _, d := range info.Devices {
		if d.DeviceType == device.DeviceTypeMemdev {
			devs = append(devs, d)
		}
	}
	return info.Lend, devs
}

// failedPrepare commits the preparation of a Prepare that failed, after
// its rollback. The preparation becomes KEPT with the results of the
// grants that are left, or the function removes it.
func (p *Plugin) failedPrepare(ctx context.Context, uid string) {
	kept, claimName := false, uid
	if prep := p.preparation(uid); prep != nil {
		claimName = prep.ClaimName
	}
	err := p.commit(ctx, func(doc *store.Document) error {
		var err error
		kept, err = failedCommit(doc, p.rules.Name, uid)
		return err
	})
	if err != nil {
		p.rollbackError(claimName, err)
	}
	if kept {
		klog.Warningf("%s: claim %s (%s): rollback: not everything was released: keeping its record for its Unprepare or its next Prepare",
			p.rules.Name, claimName, uid)
	}
}

// rollbackError logs an error of the rollback of a failed Prepare of the
// claim claimName.
func (p *Plugin) rollbackError(claimName string, err error) {
	klog.Errorf("%s: claim %s: rollback: %v", p.rules.Name, claimName, err)
}

// rollback releases the devices of a claim whose Prepare failed after the
// engine realised them. It first revokes the NUMA nodes that a companion
// claim lends, then calls failed, and then releases the grants. It does not
// release them when the revoke fails. It commits the preparation as KEPT or
// removes it. It leaves an open lease claim to the kubelet's next Prepare or
// its Unprepare, which closes it also without a preparation. It logs errors.
func (p *Plugin) rollback(ctx context.Context, uid, claimName string, failed func()) {
	rctx, cancel := rollbackContext(ctx)
	defer cancel()
	prep := p.preparation(uid)
	if prep == nil || prep.State == state.PreparationStale {
		// A stale preparation comes from another boot and has nothing to release.
		// The claim's next Prepare or its Unprepare goes on with it.
		return
	}
	revoked := true
	if prep.Lease != "" {
		if err := p.lender.Revoke(rctx, lendOf(p.st.Snapshot(), prep), claimName); err != nil {
			// The container may still use the memory, so keep it for the
			// claim's Unprepare, which revokes again.
			p.rollbackError(claimName, err)
			revoked = false
		}
	}
	if failed != nil {
		failed()
	}
	if refs := grantRefs(p.records(), prep); revoked && len(refs) > 0 {
		if err := p.engine.ReleaseGrants(rctx, refs, engine.ReleaseRollback); err != nil {
			p.rollbackError(claimName, err)
		}
	}
	p.failedPrepare(rctx, uid)
}

// preparedAgain returns the result of a claim that is prepared or
// UNPREPARING (kubelet's Unprepare retry has not removed it). It fails if
// the Unprepare has released a part of the claim already, because a
// container would start without that part. It mounts again the node mounts
// that the start did not mount. Then the claims of those mounts have their
// CDI devices and lease binds again. For a claim that is not a companion,
// it writes the CDI spec again, so that a failed write of an earlier
// Prepare does not stay. It announces a companion claim to the broker
// again, and it fails if the lease of the claim is ending.
func (p *Plugin) preparedAgain(ctx context.Context, claim *resourcev1.ResourceClaim, prep *state.Preparation) kubeletplugin.PrepareResult {
	klog.V(3).Infof("%s: claim %s (%s) was already prepared", p.rules.Name, prep.ClaimName, prep.UID)
	if partReleased(p.records(), prep) {
		return failed(errors.New("its Unprepare did not finish, and a part of its devices is released: unprepare the claim (delete its pods) to prepare it anew"))
	}
	if prep.State == state.PreparationPrepared || prep.State == state.PreparationUnpreparing {
		if err := stays(prep, state.TriggerPrepare); err != nil {
			klog.Errorf("%s: claim %s: %v", p.rules.Name, prep.ClaimName, err)
		}
	}
	if prep.State == state.PreparationUnrestored {
		if err := p.restoreMounts(ctx, prep); err != nil {
			if serr := stays(prep, state.TriggerPrepare); serr != nil {
				klog.Errorf("%s: claim %s: %v", p.rules.Name, prep.ClaimName, serr)
			}
			return failed(fmt.Errorf("%w; unprepare the claim (delete its pods) to prepare it anew", err))
		}
		prep = p.preparation(prep.UID)
	} else if prep.Lease == "" {
		// A Prepare that made this claim PREPARED may have failed to write the
		// spec, and a Prepare of another claim may have restored this claim.
		// Kubelet's retry writes the spec again, as an Unprepare retry does.
		// The claim is the pending one, so the Prepare fails if its fs device
		// has no node mount.
		if err := p.writeCDI(prep.UID); err != nil {
			return failed(err)
		}
	}
	if prep.Lease != "" {
		lend, devs := p.lendAndDevices(prep)
		if err := p.lender.PreparedAgain(lend, claim, p.rules.Source, devs); err != nil {
			return failed(err)
		}
	}
	return prepareResult(prep, p.rules.CDIKind())
}

// restoreMounts mounts again the node mounts of a prepared claim that the
// start could not mount. When every grant is REALISED again, it commits the
// claim as PREPARED. It also rewrites the CDI spec.
func (p *Plugin) restoreMounts(ctx context.Context, prep *state.Preparation) error {
	r := p.records()
	var reqs []engine.GrantRequest
	var mounts []string
	for _, res := range prep.Results {
		g := grantOf(r, &res)
		if g == nil || g.State != state.GrantUnrestored {
			continue
		}
		reqs = append(reqs, engine.GrantRequest{Ref: g.Ref, Serial: g.Serial, Asked: g.Asked})
		if mnt := unrestoredMount(r, g); mnt != "" && !slices.Contains(mounts, mnt) {
			mounts = append(mounts, mnt)
		}
	}
	var err error
	if len(reqs) > 0 {
		_, err = p.engine.PrepareGrants(ctx, reqs)
	}
	if err == nil {
		err = p.commit(ctx, func(doc *store.Document) error { return restored(doc, p.rules.Name, prep.UID) })
	}
	if err == nil {
		p.mu.Lock()
		why := p.unrestored[prep.UID]
		delete(p.unrestored, prep.UID)
		p.mu.Unlock()
		if why == nil {
			why = errNotMounted
		}
		has := "its CDI devices"
		if prep.Lease != "" {
			has = "its lease binds"
		}
		klog.Infof("%s: claim %s (%s) has %s again (it had none: %v); restored: %v",
			p.rules.Name, prep.ClaimName, prep.UID, has, why, mounts)
	}
	return errors.Join(err, p.writeCDI(""))
}

// partReleased tells whether an Unprepare that did not finish has closed the
// lease claim of the preparation, or has begun to release one of its grants.
func partReleased(r *state.Records, prep *state.Preparation) bool {
	if prep.State == state.PreparationUnpreparing && !r.AllRealised(prep) {
		return true
	}
	return slices.ContainsFunc(prep.Results, func(res state.Result) bool {
		return res.LeaseClaim != nil && r.LeaseClaim(res.LeaseClaim.UID) == nil
	})
}

// UnprepareResourceClaims unprepares the claims that kubelet sends, one by
// one. It logs a claim's error and returns it with the driver and the
// claim name.
func (p *Plugin) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	klog.V(5).Infof("NodeUnprepareResource is called: number of claims: %d", len(claims))
	response := map[types.UID]error{}
	for _, claim := range claims {
		err := p.unprepareClaim(ctx, string(claim.UID))
		if err != nil {
			err = p.claimError(claim.Namespace, claim.Name, err)
		}
		response[claim.UID] = err
	}
	return response, nil
}

// unprepareClaim unprepares a claim. It first closes the claim's lease
// claim (a claim on the lease device of cxl.nri.io). Then it releases the
// devices in one engine request. If the Unprepare changed the records, it
// asks the publisher for a rescan. With a LOST store it fails with the loss
// error and does nothing else, because the claim's records are unknown, not
// absent. Kubelet retries it, and it succeeds as for any claim without a
// record after the driver has started with a new state.
func (p *Plugin) unprepareClaim(ctx context.Context, uid string) error {
	if err := p.st.Lost(); err != nil {
		return err
	}
	// This defer comes first, so it runs after the request ends.
	defer p.republish(ctx, p.generation())
	if leases := p.leaseClaims(); leases != nil {
		// Release the leases of a lease claim first. The release is
		// time-bounded, and an error makes kubelet retry.
		if err := leases.CloseClaim(ctx, uid); err != nil {
			return err
		}
	}
	ctx, end := p.engine.Request(ctx)
	defer end()
	claimName, err := p.unprepare(ctx, uid)
	if err == nil && claimName != "" {
		klog.Infof("%s: unprepared claim %s (%s)", p.rules.Name, claimName, uid)
	}
	return err
}

// unprepare releases the devices of a claim and removes its preparation.
// It returns the claim's name, or "" if the claim has no record. A prepared
// claim goes to UNPREPARING first. The NUMA nodes that a companion claim
// lends are revoked before its memory goes offline, except for a claim from
// another boot, because nothing of it exists. A claim without a record had
// nothing prepared, which is not an error. unprepare writes the CDI spec
// after the release, also for a claim without a record, so that kubelet's
// retry after a failure writes it again. A CDI write error is the
// Unprepare's error after the release of a prepared claim. Otherwise
// unprepare only logs it.
func (p *Plugin) unprepare(ctx context.Context, uid string) (string, error) {
	prep := p.preparation(uid)
	if prep == nil {
		klog.V(3).Infof("%s: claim %s is not prepared, nothing to release", p.rules.Name, uid)
		return "", p.writeCDI("")
	}
	isPrepared := prep.Prepared()
	if !isPrepared {
		what := "whose Prepare did not finish"
		if prep.State == state.PreparationStale {
			what = "not prepared any more (prepared in another boot)"
		}
		klog.Infof("%s: unpreparing claim %s (%s), %s: releasing devices %s",
			p.rules.Name, prep.ClaimName, prep.UID, what, strings.Join(serialsOf(p.records(), prep), ", "))
	}
	companion := prep.Lease != ""
	if companion {
		p.lender.Releasing(prep.Lease)
	}
	if isPrepared {
		if err := p.commit(ctx, func(doc *store.Document) error { return unpreparing(doc, p.rules.Name, uid) }); err != nil {
			return prep.ClaimName, err
		}
	}
	err := p.release(ctx, prep, companion)
	cerr := p.writeCDI("")
	if cerr != nil && (err != nil || !isPrepared) {
		klog.Errorf("%s: %v", p.rules.Name, cerr)
		cerr = nil
	}
	if err != nil {
		return prep.ClaimName, err
	}
	return prep.ClaimName, cerr
}

// release revokes the lend of a companion claim (companion), has the engine
// release the preparation's grants and removes the preparation. After a
// failure, an UNPREPARING preparation stays for kubelet's retry.
func (p *Plugin) release(ctx context.Context, prep *state.Preparation, companion bool) error {
	uid := prep.UID
	err := p.revokeLends(ctx, prep, companion)
	if err == nil {
		err = p.engine.ReleaseGrants(ctx, grantRefs(p.records(), prep), engine.ReleaseUnprepare)
	}
	if err == nil {
		err = p.commit(ctx, func(doc *store.Document) error { return remove(doc, p.rules.Name, uid, state.TriggerUnprepare) })
	}
	if err == nil {
		p.mu.Lock()
		delete(p.unrestored, uid)
		p.mu.Unlock()
		return nil
	}
	if cur := p.preparation(uid); cur != nil && cur.State == state.PreparationUnpreparing {
		if serr := stays(cur, state.TriggerUnprepare); serr != nil {
			klog.Errorf("%s: claim %s: %v", p.rules.Name, prep.ClaimName, serr)
		}
	}
	return err
}

// revokeLends revokes the NUMA nodes that the grants of a companion claim
// lend (companion). It skips a claim from another boot.
func (p *Plugin) revokeLends(ctx context.Context, prep *state.Preparation, companion bool) error {
	if !companion || prep.State == state.PreparationStale {
		return nil
	}
	return p.lender.Revoke(ctx, lendOf(p.st.Snapshot(), prep), prep.ClaimName)
}

// generation returns the generation of the store's document. It grows with
// every commit that changes the records.
func (p *Plugin) generation() uint64 {
	return p.st.Snapshot().Generation
}

// republish asks the publisher for a rescan (Trigger, not periodic) if the
// records changed since the generation gen. It does nothing without a
// publisher.
func (p *Plugin) republish(ctx context.Context, gen uint64) {
	if p.publisher != nil && p.generation() != gen {
		p.publisher.Trigger(ctx, false)
	}
}

// addInflight adds n to the counts of the serials of reqs.
func (p *Plugin) addInflight(reqs []engine.GrantRequest, n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, req := range reqs {
		serial := uint64(req.Serial)
		if p.inflight[serial] += n; p.inflight[serial] <= 0 {
			delete(p.inflight, serial)
		}
	}
}

// Serials returns the serials of the memdevs in the grants of the driver's
// source and in the Prepares in progress. It returns nil for a nil plugin.
func (p *Plugin) Serials() map[uint64]bool {
	if p == nil {
		return nil
	}
	out := map[uint64]bool{}
	// Read the in-flight set first. A Prepare adds its serials to the
	// set before it commits a grant, and it removes them after its last
	// commit. So a Prepare that ends between the two reads is in the
	// set, and a Prepare that ended before them has its grants in the
	// records.
	p.mu.Lock()
	for serial := range p.inflight {
		out[serial] = true
	}
	p.mu.Unlock()
	r := p.records()
	for i := range r.Grants {
		if g := &r.Grants[i]; g.Asked.Source == p.rules.Source {
			out[uint64(g.Serial)] = true
		}
	}
	return out
}

// Result returns the PrepareResult of a prepared claim, and false if the
// claim is not prepared.
func (p *Plugin) Result(uid string) (kubeletplugin.PrepareResult, bool) {
	prep := p.preparation(uid)
	if prep == nil || !prep.Prepared() {
		return kubeletplugin.PrepareResult{}, false
	}
	return prepareResult(prep, p.rules.CDIKind()), true
}

// ClaimInfo returns a prepared claim with its devices, nil if the claim is
// not prepared.
func (p *Plugin) ClaimInfo(uid string) *ClaimInfo {
	if p == nil {
		return nil
	}
	prep := p.preparation(uid)
	if prep == nil || !prep.Prepared() {
		return nil
	}
	return claimInfo(p.st.Snapshot(), prep, p.roots)
}

// PreparedResult returns the claim name and the prepared device of the
// allocation result n of a prepared claim, and false if there is none
// (also for a nil plugin).
func (p *Plugin) PreparedResult(uid string, n int) (string, state.DeviceInfo, bool) {
	info := p.ClaimInfo(uid)
	if info == nil {
		return "", state.DeviceInfo{}, false
	}
	for _, d := range info.Devices {
		if d.Result == n {
			return info.ClaimName, d, true
		}
	}
	return "", state.DeviceInfo{}, false
}

// errNotMounted is why a prepared claim has no CDI devices, if the
// recovery gives no other reason.
var errNotMounted = errors.New("its node mount is not mounted")

// Recovered logs what the engine's recovery (rec, nil for a LOST store)
// left of the driver's claims at a start. It logs the number of prepared
// claims, their memdevs that are gone, and the claims without CDI devices
// because a node mount did not mount again.
func (p *Plugin) Recovered(rec *engine.Recovered) {
	if p == nil || rec == nil {
		return
	}
	r := p.records()
	logLoaded(r, p.rules.Name)
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range r.Preparations {
		prep := &r.Preparations[i]
		if prep.Driver != p.rules.Name || prep.State != state.PreparationUnrestored {
			continue
		}
		mount, why := unrestoredOf(r, prep, rec)
		if why == nil {
			why = errNotMounted
		}
		p.unrestored[prep.UID] = why
		if prep.Lease == "" {
			klog.Errorf("%s: claim %s (%s) has no CDI device: node mount %q: %v; a new container of it fails on its CDI device, its Prepare again tries to mount it again, its Unprepare releases the device",
				p.rules.Name, prep.ClaimName, prep.UID, mount, why)
		}
	}
}

// unrestoredOf returns the node mount of the first REALISED_UNRESTORED grant
// of a preparation, and why the recovery rec did not mount it again (nil if
// rec does not say).
func unrestoredOf(r *state.Records, prep *state.Preparation, rec *engine.Recovered) (string, error) {
	var why error
	mount, found := "", false
	for _, res := range prep.Results {
		g := grantOf(r, &res)
		if g == nil || g.State != state.GrantUnrestored {
			continue
		}
		if !found {
			mount, found = unrestoredMount(r, g), true
		}
		if why == nil {
			why = rec.Why[g.Ref]
		}
	}
	return mount, why
}

// logLoaded logs the prepared claims of the driver name in the records r at
// a start. It also logs the devices whose memdev is gone (GONE after the
// recovery).
func logLoaded(r *state.Records, name string) {
	n := 0
	for i := range r.Preparations {
		prep := &r.Preparations[i]
		if prep.Driver != name || !prep.Prepared() {
			continue
		}
		n++
		for _, res := range prep.Results {
			g := grantOf(r, &res)
			if g == nil {
				continue
			}
			if m := r.Memdev(g.Serial); m == nil || m.State == state.MemdevGone {
				klog.Warningf("%s: claim %s (%s): memdev with serial 0x%x of %s is gone, keeping it until Unprepare",
					name, prep.ClaimName, prep.UID, uint64(g.Serial), res.Device)
			}
		}
	}
	klog.Infof("%s: loaded %d prepared claims", name, n)
}

// writeCDI writes the driver's CDI spec for the prepared claims, for the
// claim pending whose Prepare is finishing or repeated ("" for none) and
// for the lease claims of the lease broker. It removes the spec if there
// are none. It does nothing without a CDI cache, and nothing on a lost
// store, because the prepared claims are unknown then.
func (p *Plugin) writeCDI(pending string) error {
	if p.cdi == nil || p.st.Lost() != nil {
		return nil
	}
	spec, err := buildCDISpec(p.st.Snapshot(), p.rules.Name, p.rules.CDIKind(), p.roots, pending, p.leaseClaims())
	if err != nil {
		return err
	}
	return writeCDISpec(p.cdi, spec, p.rules.Name, p.rules.CDISpecName())
}

// WriteCDI writes the CDI spec of the prepared claims of the driver, or
// removes it when there are none.
func (p *Plugin) WriteCDI() error {
	return p.writeCDI("")
}

// HandleError logs an asynchronous error of the kubelet plugin helper on
// one line. For a fatal error, one not marked kubeletplugin.ErrRecoverable,
// it also calls Options.Shutdown.
func (p *Plugin) HandleError(ctx context.Context, err error, msg string) {
	fatal := !errors.Is(err, kubeletplugin.ErrRecoverable)
	klog.FromContext(ctx).Error(err, msg, "driver", p.rules.Name, "fatal", fatal)
	if fatal && p.shutdown != nil {
		p.shutdown(fmt.Errorf("%s: %s: %w", p.rules.Name, msg, err))
	}
}

// WatchHealthStatus declines kubelet's health stream: the driver does not
// report per-device health.
func (p *Plugin) WatchHealthStatus(ctx context.Context, reports chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

// Unrestored returns the claims of the driver that have had no CDI devices
// since the start, with the reason. It lists only the claims that are still
// PREPARED_UNRESTORED, because a later Prepare of another claim on the same
// node mount may have restored the others.
func (p *Plugin) Unrestored() map[string]error {
	r := p.records()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]error{}
	for uid, why := range p.unrestored {
		if prep := r.Preparation(p.rules.Name, uid); prep != nil && prep.State == state.PreparationUnrestored {
			out[uid] = why
		}
	}
	return out
}
