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

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/config"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// The persistent chain of a grant of mode block or fs has these links: the
// memdev's pmem region -> its nd region -> the fsdax namespace (map mem) ->
// its pfn -> the block device /dev/pmemK -> its read-only flag -> the
// superblock of its filesystem -> one node mount per memdev and access,
// which the node's grants share (<mounts dir of the source>/<serial
// hex>-<access>). The engine derives the state of a superblock (read-write
// while a grant of the memdev writes) and the read-only flags of the block
// devices from the memdev's grants. It never stores them apart from the
// grants.

const (
	// fsMountFlags are the mount(2) flags of the node mounts of read-only
	// filesystem types.
	fsMountFlags = syscall.MS_RDONLY | syscall.MS_NOSUID | syscall.MS_NODEV
	// daxAlways is the superblock option of a DAX mount.
	daxAlways = "dax=always"
	// maxUnbinds is the maximum number of unmounts of one lease bind, which
	// can have stacked mounts.
	maxUnbinds = 8
)

// pmemGrant is the engine's view of a grant of mode block or fs on a
// persistent memdev, as the rules of one node see it. The view also covers
// a grant in preparation, whose records have no node mount yet.
type pmemGrant struct {
	ref    state.GrantRef
	source state.Source
	serial state.Serial
	mode   state.Mode
	// readOnly is the effective read-only setting. A grant with readOnly
	// false writes the device.
	readOnly bool
	// access and fsType belong to the node mount of mode fs.
	access string
	fsType string
	// blockDevice is the block device as prepared, and devNum its
	// major:minor ("" if unknown). nodeMount is the node mount of mode fs,
	// and loop is the loop device of a cached mount.
	blockDevice string
	devNum      string
	nodeMount   string
	loop        string
	// foreign tells that the node mount's record is FOREIGN: something else
	// is mounted there, and the driver never uses, changes or unmounts it.
	foreign bool
}

// writer tells whether the grant writes the device.
func (u *pmemGrant) writer() bool {
	return !u.readOnly
}

// pmemGrantOf returns the pmemGrant view of a grant.
func pmemGrantOf(r *state.Records, g *state.Grant) pmemGrant {
	u := pmemGrant{ref: g.Ref, source: g.Asked.Source, serial: g.Serial, mode: g.Asked.Mode, readOnly: g.Asked.ReadOnly}
	if m := r.MountOf(g); m != nil {
		u.access, u.fsType, u.nodeMount, u.loop = string(m.Access), m.FSType, m.Path, m.Loop
		u.foreign = m.State == state.MountForeign
	}
	if g.Got.BlockDevice != nil {
		u.blockDevice, u.devNum = g.Got.BlockDevice.Name, devNumOf(g.Got.BlockDevice.Dev)
	}
	return u
}

// devNumOf returns the major:minor of the device numbers, "" if they are
// not set.
func devNumOf(d state.DevNumbers) string {
	if d == (state.DevNumbers{}) {
		return ""
	}
	return fmt.Sprintf("%d:%d", d.Major, d.Minor)
}

// mountPathOf returns the path of the node mount that a grant uses, or ""
// if it uses none.
func mountPathOf(r *state.Records, g *state.Grant) string {
	if m := r.MountOf(g); m != nil {
		return m.Path
	}
	return ""
}

// prepared tells whether a grant counts on the node. A grant counts when it
// is realised, or when it was realised before a start that did not verify
// it.
func prepared(g *state.Grant) bool {
	return g.State == state.GrantRealised || g.State == state.GrantUnrestored
}

// pmemGrants returns the prepared grants of the memdev with the serial,
// except the grants in except. It also returns the grants whose release in
// an Unprepare failed (RELEASING, of an UNPREPARING claim). Such a grant
// keeps what it still has until the kubelet retries the Unprepare. A grant
// of mode fs counts only while its node mount lists it. The function skips
// the grants of claims of another boot (PREPARED_STALE), because they have
// nothing of this boot.
func pmemGrants(r *state.Records, serial state.Serial, except ...state.GrantRef) []pmemGrant {
	var out []pmemGrant
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Serial != serial || (!prepared(g) && !unpreparing(r, g)) || slices.Contains(except, g.Ref) ||
			(g.Asked.Mode != state.ModeBlock && g.Asked.Mode != state.ModeFS) || stale(r, g) ||
			unpreparing(r, g) && g.Asked.Mode == state.ModeFS && !mounted(r, g) {
			continue
		}
		out = append(out, pmemGrantOf(r, g))
	}
	return out
}

// mounted tells whether the grant's node mount lists it as a user.
func mounted(r *state.Records, g *state.Grant) bool {
	m := r.MountOf(g)
	return m != nil && slices.Contains(m.Users, g.Ref)
}

// stale tells whether a grant belongs to a claim of another boot
// (PREPARED_STALE).
func stale(r *state.Records, g *state.Grant) bool {
	p := r.PreparationOf(g.Ref)
	return p != nil && p.State == state.PreparationStale
}

// unpreparing tells whether the release of a grant in an Unprepare failed.
// Such a grant is RELEASING and has an UNPREPARING preparation.
func unpreparing(r *state.Records, g *state.Grant) bool {
	if g.State != state.GrantReleasing {
		return false
	}
	p := r.PreparationOf(g.Ref)
	return p != nil && p.State == state.PreparationUnpreparing
}

// firstWriter returns the first grant that writes, or nil if none does.
func firstWriter(grants []pmemGrant) *pmemGrant {
	for i := range grants {
		if grants[i].writer() {
			return &grants[i]
		}
	}
	return nil
}

// fsAccesses returns the sorted accesses of the grants of mode fs.
func fsAccesses(grants []pmemGrant) []string {
	var out []string
	for _, u := range grants {
		if u.mode == state.ModeFS && !slices.Contains(out, u.access) {
			out = append(out, u.access)
		}
	}
	slices.Sort(out)
	return out
}

// nodeMounts returns the sorted node mounts of the grants.
func nodeMounts(grants []pmemGrant) []string {
	var out []string
	for _, u := range grants {
		if u.nodeMount != "" && !slices.Contains(out, u.nodeMount) {
			out = append(out, u.nodeMount)
		}
	}
	slices.Sort(out)
	return out
}

// ownNodeMounts returns the sorted node mounts of the grants except the
// foreign ones, which the driver never changes.
func ownNodeMounts(grants []pmemGrant) []string {
	return nodeMounts(slices.DeleteFunc(slices.Clone(grants), func(u pmemGrant) bool { return u.foreign }))
}

// firstBlockDevice returns the first block device of the grants, or "" if
// there is none.
func firstBlockDevice(grants []pmemGrant) string {
	for _, u := range grants {
		if u.blockDevice != "" {
			return u.blockDevice
		}
	}
	return ""
}

// devRoot returns the directory of the device nodes.
func (e *Engine) devRoot() string {
	if e.k.DevRoot != "" {
		return e.k.DevRoot
	}
	return "/dev"
}

// loopOf returns the loop device that backs the mount, or "" if it is not a
// loop mount.
func (e *Engine) loopOf(mi *kernel.MountInfo) string {
	if strings.HasPrefix(mi.Source, e.devRoot()+"/loop") {
		return mi.Source
	}
	return ""
}

// nodeMountPath returns the node mount path of the memdev with the serial
// and the access for a source: <mounts dir>/<serial hex>-<access>.
func (e *Engine) nodeMountPath(source state.Source, serial state.Serial, access string) string {
	return filepath.Join(e.opts.MountsDirs[source], fmt.Sprintf("%x-%s", uint64(serial), access))
}

// parseNodeMountPath returns the serial and the access in a node mount path
// (nodeMountPath), or false if the path is not one.
func parseNodeMountPath(path string) (state.Serial, string, bool) {
	hex, access, _ := strings.Cut(filepath.Base(path), "-")
	serial, err := strconv.ParseUint(hex, 16, 64)
	if err != nil || access != api.AccessDirect && access != api.AccessCached {
		return 0, "", false
	}
	return state.Serial(serial), access, true
}

// realisePersistent realises a grant of mode block or fs. It makes the
// memdev's pmem region with its nd region and the fsdax namespace, which
// only a writable block grant creates. Then it prepares the grant on the
// device next to the other grants on the node, and binds the lease of a
// companion grant.
func (e *Engine) realisePersistent(ctx context.Context, req *GrantRequest, memdev string) error {
	region, ns, err := e.pmemChain(ctx, req, memdev)
	if err != nil {
		return err
	}
	others := pmemGrants(e.records(), req.Serial, req.Ref)
	u, err := e.preparePmemGrant(ctx, req, ns, others)
	if err != nil {
		return err
	}
	got := state.Got{Region: state.RegionRef(region), Namespace: ns.Name, BlockDevice: blockDevice(ns), Size: ns.Size,
		Mount: state.Access(u.access)}
	if err := e.recordNodeMount(ctx, req, region, u, u.writer() || e.hasWriter(others)); err != nil {
		return err
	}
	if err := e.bindCompanion(ctx, req, u, &got); err != nil {
		return err
	}
	return e.realised(ctx, req, got, state.DevNumbers{})
}

// pmemChain returns the pmem region of the grant's memdev and its fsdax
// namespace. It makes or reuses the region, waits for the nd region and its
// namespaces, and makes the namespace for a writable block grant. It
// records the region's Pmem and the grant's namespace and block device.
func (e *Engine) pmemChain(ctx context.Context, req *GrantRequest, memdev string) (string, *kernel.Namespace, error) {
	ok, err := e.k.Persistent(memdev)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return "", nil, fmt.Errorf("memdev %s: %s has no persistent memory", req.Serial.String(), memdev)
	}
	wctx, cancel := context.WithTimeout(ctx, e.settle(req.Asked.Source))
	defer cancel()
	if reg := ownRegion(e.records(), req.Serial, state.RegionRAM); reg != nil {
		return "", nil, fmt.Errorf("%s: %s is not a region of persistent memory", memdev, reg.Ref())
	}
	reg := ownRegion(e.records(), req.Serial, state.RegionPmem)
	created, again := reg == nil, reg != nil && !reg.SetUp
	start := time.Now()
	region, err := e.ensureRegion(wctx, req, memdev, state.RegionPmem, 0)
	if err != nil {
		return "", nil, err
	}
	nd, err := e.k.WaitNdRegion(wctx, region)
	if err != nil {
		return "", nil, err
	}
	nss, err := e.k.Namespaces(wctx, nd)
	if err != nil {
		return "", nil, err
	}
	if req.Asked.Source == state.SourceLocal {
		switch {
		case created:
			klog.Infof("engine: local memdev %s (%s): created %s (pmem, nvdimm %s) in %s", req.Serial.String(), memdev, region, nd, since(start))
		case again:
			klog.Infof("engine: local memdev %s (%s): set up kept %s (pmem, nvdimm %s)", req.Serial.String(), memdev, region, nd)
		}
	}
	ns, err := e.pmemNamespace(wctx, req, nd, nss)
	if err != nil {
		return "", nil, err
	}
	dev := blockDevice(ns)
	return region, ns, e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(state.RegionRef(region))
		reg.Pmem = &state.Pmem{NdRegion: nd, Namespace: ns.Name, BlockDevice: dev}
		g := r.Grant(req.Ref)
		g.Got.Region, g.Got.Namespace, g.Got.BlockDevice = state.RegionRef(region), ns.Name, dev
		if !reg.SetUp {
			return fsm.Apply(&state.RegionSetUpTable, &reg.SetUp, true, state.TriggerPrepare)
		}
		return nil
	})
}

// blockDevice returns the namespace's block device in the form of the
// records.
func blockDevice(ns *kernel.Namespace) *state.BlockDevice {
	return &state.BlockDevice{Name: ns.BlockDevice, Dev: state.DevNumbers{Major: ns.Major, Minor: ns.Minor}}
}

// bindCompanion binds the lease of a companion grant of mode fs at its
// target. It sets the bind and the lend in got.
func (e *Engine) bindCompanion(ctx context.Context, req *GrantRequest, u pmemGrant, got *state.Got) error {
	if req.BindTarget == "" || req.Asked.Mode != state.ModeFS {
		return nil
	}
	if err := e.bindGrant(ctx, req, u); err != nil {
		return &BindError{Err: err}
	}
	got.Bind = &state.Bind{Target: req.BindTarget, State: state.BindAbsent}
	if err := fsm.Apply(&state.BindTable, &got.Bind.State, state.BindBound, state.TriggerPrepare); err != nil {
		return err
	}
	if req.Lend != nil {
		lend := *req.Lend
		got.Lend = &lend
	}
	return nil
}

// pmemNamespace returns the fsdax namespace (map mem) of the nd region for
// a grant. It returns the existing namespace if there is one. A writable
// block grant makes a new namespace: it records the nd region in the
// grant's intent first, runs ndctl under the engine lock, and waits for the
// block device outside the lock. Every other grant needs a namespace that a
// writer made.
func (e *Engine) pmemNamespace(ctx context.Context, req *GrantRequest, nd string, nss []kernel.Namespace) (*kernel.Namespace, error) {
	if ns := kernel.FsdaxNamespace(nss); ns != nil {
		return ns, nil
	}
	if req.Asked.Mode == state.ModeFS || req.Asked.ReadOnly {
		return nil, fmt.Errorf("memdev %s: no fsdax namespace in %s: has a writer written the device?", req.Serial.String(), nd)
	}
	existing := ""
	if len(nss) > 0 {
		existing = nss[0].Name
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		r.Grant(req.Ref).Intent.NdRegion = nd
		return nil
	}); err != nil {
		return nil, err
	}
	var name string
	if err := e.locked(func() error {
		var err error
		name, err = e.k.StartFsdaxNamespace(ctx, nd, existing)
		return err
	}); err != nil {
		return nil, err
	}
	return e.k.WaitFsdaxNamespace(ctx, nd, name)
}

// preparePmemGrant prepares a grant on the block device dev next to others,
// the other grants of the device on the node, and returns it. A grant of
// mode block gets the block device's read-only flag. A grant of mode fs
// gets the node mount of its type and access, which the function mounts,
// reuses or makes read-write. On an error the device stays unchanged,
// except for changes that cannot be undone. The function logs those.
func (e *Engine) preparePmemGrant(ctx context.Context, req *GrantRequest, ns *kernel.Namespace, others []pmemGrant) (pmemGrant, error) {
	dev := ns.BlockDevice
	u := pmemGrant{ref: req.Ref, source: req.Asked.Source, serial: req.Serial, mode: req.Asked.Mode, readOnly: req.Asked.ReadOnly,
		blockDevice: dev, devNum: devNumOf(state.DevNumbers{Major: ns.Major, Minor: ns.Minor})}
	s := req.Serial.String()
	blockWriter := slices.ContainsFunc(others, func(o pmemGrant) bool { return o.mode == state.ModeBlock && o.writer() })
	if blockWriter || (req.Asked.Mode == state.ModeBlock && !req.Asked.ReadOnly && len(others) > 0) {
		return u, fmt.Errorf("memdev %s: mode block read-write needs the device alone on this node", s)
	}
	if req.Asked.Mode != state.ModeFS {
		if u.writer() {
			// others is empty, so every superblock of the device is foreign.
			if err := e.checkUnexplained(req.Serial, dev, nil); err != nil {
				return u, err
			}
		}
		writer := u.writer() || e.hasWriter(others)
		return u, e.setReadOnly(req.Asked.Source, req.Serial, dev, !writer)
	}
	return e.prepareFs(ctx, req, u, others)
}

// prepareFs prepares the grant u of mode fs for preparePmemGrant. It finds
// the filesystem type, checks the rules of the type and of one node, and
// then mounts, reuses, or remounts the node mount of the access. It refuses
// a node mount whose record is FOREIGN, also when the foreign mount is gone,
// because the driver never uses such a mount.
func (e *Engine) prepareFs(ctx context.Context, req *GrantRequest, u pmemGrant, others []pmemGrant) (pmemGrant, error) {
	source, serial, dev := req.Asked.Source, req.Serial, u.blockDevice
	sig := &signature{e: e, serial: serial.String(), dev: dev}
	typ, err := e.fsTypeOf(req, dev, u.devNum, sig)
	if err != nil {
		return u, err
	}
	access, err := e.checkFSType(req, typ, sig)
	if err != nil {
		return u, err
	}
	if err := checkNodeRules(req, access, others); err != nil {
		return u, err
	}
	writer := u.writer() || e.hasWriter(others)
	mnt := e.nodeMountPath(source, serial, access)
	if foreignMountAt(e.records(), req.Ref, access) {
		return u, fmt.Errorf("memdev %s: %w: %s is recorded as foreign until its grants are released", sig.serial, errForeignMount, mnt)
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		r.Grant(req.Ref).Intent.MountPath = mnt
		return nil
	}); err != nil {
		return u, err
	}
	loop, err := e.nodeMount(req, &u, typ, access, mnt, writer, others, sig)
	if err != nil {
		return u, err
	}
	u.access, u.fsType, u.nodeMount, u.loop = access, typ, mnt, loop
	return u, nil
}

// foreignMountAt tells whether the record of the node mount of the access in
// the region of the grant ref is FOREIGN.
func foreignMountAt(r *state.Records, ref state.GrantRef, access string) bool {
	var reg *state.Region
	if g := r.Grant(ref); g != nil {
		reg = r.Region(g.Got.Region)
	}
	if reg == nil {
		return false
	}
	m := reg.Mount(state.Access(access))
	return m != nil && m.State == state.MountForeign
}

// signature reads the signature of a block device once, when a rule needs
// it.
type signature struct {
	e           *Engine
	serial, dev string
	sig         *kernel.FSSignature
}

// get returns the signature of the block device.
func (s *signature) get() (*kernel.FSSignature, error) {
	if s.sig == nil {
		sg, err := s.e.k.ReadFSSignature(s.dev)
		if err != nil {
			return nil, fmt.Errorf("memdev %s: reading %s: %w", s.serial, s.dev, err)
		}
		s.sig = &sg
	}
	return s.sig, nil
}

// fsTypeOf returns the filesystem type of the grant's block device dev with
// the device numbers devNum. It takes the type from a node mount of the
// device, or from the device's signature if there is no mount.
func (e *Engine) fsTypeOf(req *GrantRequest, dev, devNum string, sig *signature) (string, error) {
	var mounted *kernel.MountInfo
	for _, a := range []string{api.AccessDirect, api.AccessCached} {
		mi, err := e.k.Mounted(e.nodeMountPath(req.Asked.Source, req.Serial, a))
		if err != nil {
			return "", err
		}
		if mi == nil || mounted != nil {
			continue
		}
		if ok, err := e.isDeviceMount(mi, dev, devNum, a); err != nil {
			return "", err
		} else if ok {
			mounted = mi
		}
	}
	if mounted != nil {
		if req.Asked.FSType != "" && req.Asked.FSType != mounted.FSType {
			return "", fmt.Errorf("memdev %s: %s has a filesystem of type %s, not %s", sig.serial, dev, mounted.FSType, req.Asked.FSType)
		}
		return mounted.FSType, nil
	}
	sg, err := sig.get()
	if err != nil {
		return "", err
	}
	return fsType(*sg, sig.serial, dev, req.Asked.FSType)
}

// checkFSType returns the access of a grant with the filesystem type. It is
// the asked access, or direct for a DAX type and cached for the others. It
// returns an error if the node does not allow the type, the type does not
// mount a block device, the grant asks read-write for a read-only type, the
// grant asks direct access for a type without DAX, or a writer on several
// hosts has no cluster filesystem on coherent memory.
func (e *Engine) checkFSType(req *GrantRequest, typ string, sig *signature) (string, error) {
	fail := func(format string, args ...any) (string, error) {
		return "", fmt.Errorf("memdev "+sig.serial+": "+format, args...)
	}
	allowed := strings.Join(e.opts.FSTypes, ", ")
	if allowed == "" {
		allowed = "none"
	}
	switch {
	case !slices.Contains(e.opts.FSTypes, typ):
		return fail("filesystem type %s is not allowed on this node (fsTypes: %s)", typ, allowed)
	case e.nodevType(typ):
		return fail("filesystem type %s does not mount a block device", typ)
	case !req.Asked.ReadOnly && config.FSTypeReadOnly(typ):
		return fail("%s is a read-only filesystem: set readOnly: true", typ)
	case req.Asked.Access == state.AccessDirect && !config.FSTypeDax(typ):
		return fail("%s has no DAX: use access cached", typ)
	}
	access := string(req.Asked.Access)
	if access == "" {
		access = api.AccessCached
		if config.FSTypeDax(typ) {
			access = api.AccessDirect
		}
	}
	if !req.Asked.ReadOnly && !req.SingleHost {
		if err := checkCluster(req, typ, sig); err != nil {
			return "", err
		}
	}
	return access, nil
}

// checkCluster returns an error unless a writer of the type on several
// hosts has a cluster filesystem on coherent memory.
func checkCluster(req *GrantRequest, typ string, sig *signature) error {
	sg, err := sig.get()
	if err != nil {
		return err
	}
	ok, why := cluster(*sg, typ)
	if ok && !req.Facts.Coherent {
		ok, why = false, "the device is not coherent between hosts"
	}
	if !ok {
		return fmt.Errorf("memdev %s: read-write on several hosts needs a cluster filesystem on coherent memory: %s", sig.serial, why)
	}
	return nil
}

// checkNodeRules returns an error if a grant of the access breaks the rules
// of one node next to the other grants of the device. With a writer, the
// node can use only one access. A writer can join only if the node uses one
// access.
func checkNodeRules(req *GrantRequest, access string, others []pmemGrant) error {
	s := req.Serial.String()
	other := firstWriter(others)
	accesses := fsAccesses(others)
	switch {
	case other != nil && other.access != access:
		return fmt.Errorf("memdev %s: it is mounted read-write with access %s on this node: access %s would mount it a second time",
			s, other.access, access)
	case !req.Asked.ReadOnly && len(accesses) == 2:
		return fmt.Errorf("memdev %s: it is mounted with access %s and %s on this node: a read-write claim needs one access only",
			s, api.AccessDirect, api.AccessCached)
	case !req.Asked.ReadOnly && len(accesses) == 1 && accesses[0] != access:
		return fmt.Errorf("memdev %s: it is mounted with access %s only on this node: a read-write claim with access %s would mount it a second time",
			s, accesses[0], access)
	}
	return nil
}

// nodeMount mounts the node mount mnt of a grant, or checks and reuses the
// mount that is there. It returns the loop device of the mount. It makes
// the mount read-write for a grant that writes. It makes the mount
// read-only when no grant writes, which happens with a read-write
// superblock that a failed release left.
func (e *Engine) nodeMount(req *GrantRequest, u *pmemGrant, typ, access, mnt string, writer bool, others []pmemGrant, sig *signature) (string, error) {
	source, serial, dev := req.Asked.Source, req.Serial, u.blockDevice
	mi, err := e.k.Mounted(mnt)
	if err != nil {
		return "", err
	}
	if mi == nil {
		return e.mountFresh(source, serial, dev, access, typ, mnt, writer, nodeMounts(others), sig)
	}
	loop, err := e.checkNodeMount(serial, dev, u.devNum, access, typ, mi)
	if err != nil {
		return "", err
	}
	switch {
	case u.writer() && mi.SuperReadOnly() && !config.FSTypeRemountable(typ):
		return "", fmt.Errorf("memdev %s: %s is mounted read-only on this node and cannot be remounted read-write: a read-write claim waits until the read-only claims of the node are gone",
			sig.serial, typ)
	case u.writer() && mi.SuperReadOnly():
		if err := e.remountReadWrite(source, serial, dev, loop, mnt, append(nodeMounts(others), mnt)); err != nil {
			return "", err
		}
	case !writer && !mi.SuperReadOnly():
		// The superblock is read-write but no grant writes. A failed
		// release left it so.
		if err := e.remountReadOnly(source, serial, dev, loop, mnt); err != nil {
			klog.Errorf("engine: %v", err)
		}
	}
	return loop, nil
}

// mountFresh mounts the unmounted node mount mnt with mountNode. It refuses
// an ext4 filesystem that needs recovery when no grant writes.
func (e *Engine) mountFresh(source state.Source, serial state.Serial, dev, access, typ, mnt string, writer bool, explained []string, sig *signature) (string, error) {
	if !writer && typ == api.FSTypeExt4 {
		sg, err := sig.get()
		if err != nil {
			return "", err
		}
		if sg.Ext4NeedsRecovery {
			return "", errNeedsRecovery(sig.serial, typ, dev)
		}
	}
	return e.mountNode(source, serial, dev, access, typ, mnt, writer, explained)
}

// errNeedsRecovery returns the error for a filesystem that a read-only
// mount cannot recover.
func errNeedsRecovery(serial, fsType, dev string) error {
	return fmt.Errorf("memdev %s: %s on %s needs recovery (it was not unmounted cleanly): a read-only mount cannot recover it, a read-write claim on one node does",
		serial, fsType, dev)
}

// nodevType tells whether the kernel lists the filesystem type as a type
// without a block device.
func (e *Engine) nodevType(fsType string) bool {
	nodev, err := e.k.NodevFSType(fsType)
	if err != nil {
		klog.V(3).Infof("engine: %v", err)
	}
	return nodev
}

// recordNodeMount records the node mount of a grant of mode fs in the
// grant's region. It adds a new mount (NONE -> MOUNTED_RO or MOUNTED_RW),
// or adds the grant as a user of an existing mount. The mount is read-write
// if and only if writer is true, that is, if a grant of the device
// writes.
func (e *Engine) recordNodeMount(ctx context.Context, req *GrantRequest, region string, u pmemGrant, writer bool) error {
	if u.nodeMount == "" {
		return nil
	}
	stale := e.keepUnrestored(u.serial, u.nodeMount, req.Ref)
	return e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(state.RegionRef(region))
		m := reg.Mount(state.Access(u.access))
		if m == nil {
			reg.Mounts = append(reg.Mounts, state.Mount{Access: state.Access(u.access), Path: u.nodeMount, State: state.MountNone})
			m = &reg.Mounts[len(reg.Mounts)-1]
		}
		want := state.MountedRO
		if writer {
			want = state.MountedRW
		}
		if err := fsm.Apply(&state.MountTable, &m.State, want, state.TriggerPrepare); err != nil {
			return err
		}
		m.Path, m.Loop, m.FSType = u.nodeMount, u.loop, u.fsType
		m.Users = addRef(m.Users, req.Ref)
		g := r.Grant(req.Ref)
		g.Got.Mount = state.Access(u.access)
		return remountedUsers(r, m, req.Ref, stale)
	})
}

// remountedUsers makes the other REALISED_UNRESTORED grants that use the
// node mount m REALISED, because the grant ref mounted m again, but not the
// grants in stale (keepUnrestored). It makes their preparations PREPARED
// when all their grants are REALISED.
func remountedUsers(r *state.Records, m *state.Mount, ref state.GrantRef, stale map[state.GrantRef]bool) error {
	for _, user := range m.Users {
		g := r.Grant(user)
		if user == ref || g == nil || g.State != state.GrantUnrestored || stale[user] {
			continue
		}
		if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantRealised, state.TriggerPrepare); err != nil {
			return err
		}
		p := r.PreparationOf(user)
		if p != nil && p.State == state.PreparationUnrestored && r.AllRealised(p) {
			if err := fsm.Apply(&state.PreparationTable, &p.State, state.PreparationPrepared, state.TriggerPrepare); err != nil {
				return err
			}
		}
	}
	return nil
}

// unverifiedUsers returns the REALISED_UNRESTORED grants of the memdev with
// the serial, but ref, whose recorded block device is not the block device
// of the memdev's region now. The path of a node mount names the memdev and
// not a device, so another claim may have mounted a replacement device
// there, and these grants must stay unrestored. It logs why.
func (e *Engine) unverifiedUsers(serial state.Serial, ref state.GrantRef) map[state.GrantRef]bool {
	stale := map[state.GrantRef]bool{}
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Ref == ref || g.Serial != serial || g.State != state.GrantUnrestored || g.Got.BlockDevice == nil {
			continue
		}
		if err := e.checkBlockDevice(g); err != nil {
			klog.Infof("engine: claim %s stays unrestored: %v", e.claimNameOf(g.Ref), err)
			stale[g.Ref] = true
		}
	}
	return stale
}

// keepUnrestored returns the unrestored grants of the memdev with the serial
// that the remount of the node mount at path leaves unrestored: those of
// unverifiedUsers, those whose node mount does not verify (checkRemounted),
// and the lease companions of the mount whose lease bind cannot be made
// again, because a companion has no filesystem without it. It binds the lease
// binds of the other unrestored companions of the mount again. The node mount
// must be mounted.
func (e *Engine) keepUnrestored(serial state.Serial, path string, ref state.GrantRef) map[state.GrantRef]bool {
	stale := e.unverifiedUsers(serial, ref)
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Ref == ref || g.Serial != serial || stale[g.Ref] || g.State != state.GrantUnrestored || mountPathOf(r, g) != path {
			continue
		}
		u, gref := pmemGrantOf(r, g), g.Ref
		if err := e.checkRemounted(r, g); err != nil {
			klog.Errorf("engine: claim %s stays unrestored: %v", e.claimNameOf(gref), err)
			stale[gref] = true
			continue
		}
		if g.Got.Bind == nil {
			continue
		}
		if !e.owns(g.Asked.Source) {
			stale[gref] = true
			continue
		}
		if _, err := e.bindLease(&u, g.Got.Bind.Target, func(t string) bool { return e.bindUsed(t, gref) }); err != nil {
			klog.Errorf("engine: claim %s: %s: stays unrestored, its lease bind %s is not bound again: %v",
				e.claimNameOf(gref), bindWhat(g), g.Got.Bind.Target, err)
			stale[gref] = true
		}
	}
	return stale
}

// mountNode mounts the filesystem of the type on the block device dev at
// the node mount mnt for the access. It returns the loop device of a cached
// mount. A writer gets a read-write mount. Other grants get a read-only
// mount on a read-only block device. Access direct mounts the block device
// itself. Access cached mounts a direct-I/O loop device over it. The
// function mounts read-only types with mount(2) on a read-only loop device.
// It does not mount a writable type while the device has a superblock that
// the node mounts in explained do not have.
func (e *Engine) mountNode(source state.Source, serial state.Serial, dev, access, fsType, mnt string, writer bool, explained []string) (string, error) {
	readOnlyType := config.FSTypeReadOnly(fsType)
	if !readOnlyType {
		if err := e.checkUnexplained(serial, dev, explained); err != nil {
			return "", err
		}
	}
	ro := !writer || readOnlyType
	data := config.FSMountData(fsType, access, ro)
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		return "", err
	}
	if err := e.setReadOnly(source, serial, dev, ro); err != nil {
		e.removeMountDir(mnt)
		return "", err
	}
	src := dev
	var loop kernel.Loop
	if access == api.AccessCached {
		l, err := e.configureCachedLoop(source, serial, dev, mnt, readOnlyType, ro)
		if err != nil {
			return "", err
		}
		loop, src = l, l.Path()
	}
	if err := e.mountFs(source, serial, dev, src, fsType, mnt, ro, data, loop); err != nil {
		return "", err
	}
	if access == api.AccessDirect && config.FSTypeDax(fsType) {
		if err := e.verifyNodeDax(source, serial, dev, fsType, mnt); err != nil {
			return "", err
		}
	}
	what := fsType + ", " + roWord(ro)
	if len(data) > 0 {
		what += ", " + strings.Join(data, ",")
	}
	klog.Infof("engine: %s memdev %s: mounted %s at %s (%s)", source, serial.String(), src, mnt, what)
	if loop != nil {
		return loop.Path(), nil
	}
	return "", nil
}

// mountFs mounts the filesystem of the type on src at mnt. The source src
// is the block device dev, or the loop device loop over it. It uses
// mount(2) for a read-only type and the new mount API for the other types,
// read-only if ro is true. On an error it detaches the loop device and
// removes the directory. After a successful mount, the mount keeps the
// autoclear loop device.
func (e *Engine) mountFs(source state.Source, serial state.Serial, dev, src, fsType, mnt string, ro bool, data []string, loop kernel.Loop) error {
	s := serial.String()
	err := e.locked(func() error {
		if config.FSTypeReadOnly(fsType) {
			return e.k.Mount(src, mnt, fsType, fsMountFlags, strings.Join(data, ","))
		}
		return e.k.FSMount(src, mnt, fsType, !ro, data)
	})
	if err != nil {
		if loop != nil {
			e.clearLoop(source, serial, loop)
		}
		e.removeMountDir(mnt)
		if ro && errors.Is(err, syscall.EROFS) {
			return errNeedsRecovery(s, fsType, dev)
		}
		return fmt.Errorf("memdev %s: %s has no %s filesystem: %w", s, dev, fsType, err)
	}
	if loop != nil {
		if err := loop.Close(); err != nil {
			klog.Warningf("engine: %s memdev %s: closing %s: %v", source, s, loop.Path(), err)
		}
	}
	return nil
}

// configureCachedLoop returns a new direct-I/O loop device over the block
// device dev for a cached node mount at mnt. The device is read-only for a
// read-only type, and otherwise has the read-only flag ro. On an error it
// leaves nothing behind.
func (e *Engine) configureCachedLoop(source state.Source, serial state.Serial, dev, mnt string, readOnlyType, ro bool) (kernel.Loop, error) {
	var l kernel.Loop
	err := e.locked(func() error {
		var err error
		l, err = e.k.ConfigureLoop(dev, !readOnlyType)
		return err
	})
	if err != nil {
		e.removeMountDir(mnt)
		return nil, fmt.Errorf("memdev %s: a loop device over %s: %w", serial.String(), dev, err)
	}
	if !readOnlyType {
		if err := e.setReadOnly(source, serial, l.Path(), ro); err != nil {
			e.clearLoop(source, serial, l)
			e.removeMountDir(mnt)
			return nil, err
		}
	}
	return l, nil
}

// verifyNodeDax returns an error when the mount of a DAX type has no
// dax=always. It unmounts the node mount mnt first. Another mount of the
// block device on the node can own the superblock, and then its options
// win.
func (e *Engine) verifyNodeDax(source state.Source, serial state.Serial, dev, fsType, mnt string) error {
	s := serial.String()
	mi, err := e.k.Mounted(mnt)
	if err == nil && (mi == nil || !mi.HasSuperOpt(daxAlways)) {
		err = fmt.Errorf("memdev %s: %s on %s was mounted without DAX", s, fsType, dev)
	}
	if err == nil {
		return nil
	}
	if uerr := e.locked(func() error { return e.k.Unmount(mnt) }); uerr != nil {
		klog.Errorf("engine: %s memdev %s: unmounting %s: %v", source, s, mnt, uerr)
	} else {
		e.removeMountDir(mnt)
	}
	return err
}

// clearLoop detaches a loop device that no mount uses.
func (e *Engine) clearLoop(source state.Source, serial state.Serial, loop kernel.Loop) {
	if err := e.locked(func() error { return loop.Clear() }); err != nil {
		klog.Errorf("engine: %s memdev %s: detaching %s: %v", source, serial.String(), loop.Path(), err)
	}
}

// remountReadWrite makes the read-only superblock of the node mount mnt
// read-write. It changes the block device first, then the loop device of a
// cached mount, and the superblock last. On an error it makes the devices
// read-only again. It refuses while the device has a superblock that the
// node mounts in explained do not have.
func (e *Engine) remountReadWrite(source state.Source, serial state.Serial, dev, loop, mnt string, explained []string) error {
	s := serial.String()
	if err := e.checkUnexplained(serial, dev, explained); err != nil {
		return err
	}
	fail := func(err error) error {
		if loop != "" {
			if rerr := e.setReadOnly(source, serial, loop, true); rerr != nil {
				klog.Errorf("engine: %v", rerr)
			}
		}
		if rerr := e.setReadOnly(source, serial, dev, true); rerr != nil {
			klog.Errorf("engine: %v", rerr)
		}
		return fmt.Errorf("memdev %s: remounting %s read-write: %w", s, mnt, err)
	}
	if err := e.setReadOnly(source, serial, dev, false); err != nil {
		return fail(err)
	}
	if loop != "" {
		if err := e.setReadOnly(source, serial, loop, false); err != nil {
			return fail(err)
		}
	}
	if err := e.locked(func() error { return e.k.Remount(mnt, true) }); err != nil {
		return fail(err)
	}
	klog.Infof("engine: %s memdev %s: remounted %s read-write", source, s, mnt)
	return nil
}

// remountReadOnly makes the read-write superblock of the node mount mnt
// read-only. It syncs the data first, then changes the superblock, the loop
// device of a cached mount, and the block device last.
func (e *Engine) remountReadOnly(source state.Source, serial state.Serial, dev, loop, mnt string) error {
	s := serial.String()
	if err := e.locked(func() error { return e.k.Syncfs(mnt) }); err != nil {
		return fmt.Errorf("memdev %s: remounting %s read-only: %w", s, mnt, err)
	}
	if err := e.locked(func() error { return e.k.Remount(mnt, false) }); err != nil {
		return fmt.Errorf("memdev %s: remounting %s read-only: %w", s, mnt, err)
	}
	klog.Infof("engine: %s memdev %s: remounted %s read-only", source, s, mnt)
	if loop != "" {
		if err := e.setReadOnly(source, serial, loop, true); err != nil {
			return err
		}
	}
	return e.setReadOnly(source, serial, dev, true)
}

// setReadOnly sets the read-only flag of the block device dev of the
// memdev with the serial when the flag differs, and logs the change. A
// block device that is gone is not an error. The caller must not make a
// block device read-only while a read-write superblock is on it or on a
// loop device over it.
func (e *Engine) setReadOnly(source state.Source, serial state.Serial, dev string, readOnly bool) error {
	if dev == "" {
		return nil
	}
	s := serial.String()
	changed := false
	if err := e.locked(func() error {
		var err error
		changed, err = e.k.SetBlockDeviceReadOnly(dev, readOnly)
		return err
	}); err != nil {
		return fmt.Errorf("memdev %s: %w", s, err)
	}
	if changed {
		klog.Infof("engine: %s memdev %s: %s %s", source, s, dev, kernel.RoWord(readOnly))
	}
	return nil
}

// checkUnexplained returns an error if the block device dev of the memdev
// with the serial, or a loop device over it, has a superblock anywhere on
// the node that none of the node mounts in explained has. The explained
// mounts are those of the device's grants. It also returns an error if it
// cannot read the superblocks.
func (e *Engine) checkUnexplained(serial state.Serial, dev string, explained []string) error {
	s := serial.String()
	sbs, err := e.k.Superblocks(dev)
	if err != nil {
		return fmt.Errorf("memdev %s: the superblocks of %s: %w", s, dev, err)
	}
	known := map[string]bool{}
	for _, mnt := range explained {
		mi, err := e.k.Mounted(mnt)
		if err != nil {
			return err
		}
		if mi != nil {
			known[mi.Source] = true
		}
	}
	for _, sb := range sbs {
		if !known[sb.Device] {
			return fmt.Errorf("memdev %s: %s has a superblock that no claim of this node explains (%s mounted %s in %s): it is not used until that mount is gone",
				s, dev, sb.Source, roWord(sb.ReadOnly), sb.Where)
		}
	}
	return nil
}

// isDeviceMount tells whether the mount is a mount of the block device dev
// with the device numbers devNum ("major:minor", "" if unknown) for the
// access. A direct mount is of dev itself. A cached mount is of a loop
// device over dev.
//
// The source of a mount is the name that the mount call had. A mount of a
// removed device keeps it, and a new device can get the same name. So a
// direct mount must also have the device numbers as its superblock device.
// A filesystem with an anonymous device number (0:N, btrfs) has no numbers
// to compare, so only its source tells. The backing of a cached mount's
// loop device must have the device numbers too, because a loop device over
// a new device of the same name has the same backing name.
func (e *Engine) isDeviceMount(mi *kernel.MountInfo, dev, devNum, access string) (bool, error) {
	if access != api.AccessCached {
		return mi.Source == dev && (devNum == "" || strings.HasPrefix(mi.DevNum, "0:") || mi.DevNum == devNum), nil
	}
	if e.loopOf(mi) == "" {
		return false, nil
	}
	backing, err := e.k.LoopBackingFile(mi.Source)
	switch {
	case err != nil:
		return false, err
	case !kernel.SameDevice(backing, dev):
		return false, nil
	case devNum == "":
		return true, nil
	}
	major, minor, _, err := e.k.BlockDeviceInfo(filepath.Base(backing))
	if err != nil {
		return false, fmt.Errorf("the device numbers of %s, the backing of %s: %w", backing, mi.Source, err)
	}
	return devNumOf(state.DevNumbers{Major: major, Minor: minor}) == devNum, nil
}

// checkNodeMount returns the loop device of an existing cached node mount.
// It returns an error if the mount is not a mount of the block device's
// filesystem with the type fsType ("" means any type) for the access. A
// direct mount must be on the block device itself, with dax=always for the
// DAX types. A cached mount must be on a loop device over the block
// device. The mount must be of the whole filesystem (wholeFS).
func (e *Engine) checkNodeMount(serial state.Serial, dev, devNum, access, fsType string, mi *kernel.MountInfo) (string, error) {
	s := serial.String()
	ok, err := e.isDeviceMount(mi, dev, devNum, access)
	if err != nil {
		return "", err
	}
	if !ok {
		want := dev
		if access == api.AccessCached {
			want = "a loop device over " + dev
			if devNum != "" {
				want += " with the device number " + devNum
			}
		}
		if mi.Source == dev {
			return "", fmt.Errorf("memdev %s: %s is a %s mount of %s with the device number %s, not %s",
				s, mi.Target, mi.FSType, mi.Source, mi.DevNum, devNum)
		}
		return "", fmt.Errorf("memdev %s: %s is a %s mount of %s, not of %s", s, mi.Target, mi.FSType, mi.Source, want)
	}
	if fsType != "" && mi.FSType != fsType {
		return "", fmt.Errorf("memdev %s: %s is a %s mount of %s, not %s", s, mi.Target, mi.FSType, mi.Source, fsType)
	}
	if !wholeFS(mi) {
		return "", fmt.Errorf("memdev %s: %w", s, errNotWholeFS(mi))
	}
	if access == api.AccessCached {
		return mi.Source, nil
	}
	if config.FSTypeDax(mi.FSType) && !mi.HasSuperOpt(daxAlways) {
		return "", fmt.Errorf("memdev %s: %s on %s was mounted without DAX", s, mi.FSType, dev)
	}
	return "", nil
}

// wholeFS tells whether the mount is of the root of its filesystem. The
// driver mounts whole filesystems only, and a bind of a subdirectory has the
// same source and device numbers. btrfs is the exception, because the root
// of a mount of its default subvolume is the subvolume's path.
func wholeFS(mi *kernel.MountInfo) bool {
	return mi.Root == "/" || mi.FSType == "btrfs"
}

// errNotWholeFS returns the error for a mount that is not wholeFS.
func errNotWholeFS(mi *kernel.MountInfo) error {
	return fmt.Errorf("%s is a mount of %s in the %s filesystem, not of the whole filesystem", mi.Target, mi.Root, mi.FSType)
}

// removeMountDir removes the directory of a mount that is not mounted.
// It logs a warning if the removal fails.
func (e *Engine) removeMountDir(mnt string) {
	if err := os.Remove(mnt); err != nil && !errors.Is(err, os.ErrNotExist) {
		klog.Warningf("engine: removing %s: %v", mnt, err)
	}
}

// notOurMount returns the error for a mount at a node mount path that is
// not a mount of the whole filesystem of the grants' device. The release
// leaves such a mount as it is. It cannot reach its own mount below it, so
// it fails and kubelet retries.
func notOurMount(serial state.Serial, mi *kernel.MountInfo) error {
	if !wholeFS(mi) {
		return fmt.Errorf("memdev %s: %w: leaving it as it is", serial.String(), errNotWholeFS(mi))
	}
	return fmt.Errorf("memdev %s: %s is a %s mount of %s, not a mount of the memdev's block device: leaving it as it is",
		serial.String(), mi.Target, mi.FSType, mi.Source)
}

// isOwnMount tells whether the mount mi is a mount that the driver made for
// the grant u: a mount of the block device that u recorded, or of the block
// device of the memdev now (by name and numbers, because a replacement
// can reuse the recorded name), because the path of a node mount names
// the memdev, and a grant of a replaced namespace can list the mount that
// a later writer made. The mount must be of the whole filesystem, and its
// file system type must be the grant's.
func (e *Engine) isOwnMount(serial state.Serial, mi *kernel.MountInfo, u pmemGrant) (bool, error) {
	if !wholeFS(mi) || u.fsType != "" && mi.FSType != u.fsType {
		return false, nil
	}
	ok, err := e.isDeviceMount(mi, u.blockDevice, u.devNum, u.access)
	if ok || err != nil {
		return ok, err
	}
	dev, err := e.currentBlockDevice(serial)
	if dev == "" || err != nil {
		return false, err
	}
	return e.isDeviceMount(mi, dev, e.devNumbersOf(dev), u.access)
}

// unmountNode unmounts the node mount of the grant u if it is mounted and
// removes its directory. It never detaches the mount lazily, so a busy
// mount is an error. It leaves a mount that is not one that the driver made
// for u (isOwnMount), and returns an error, because the node mount below it
// stays.
func (e *Engine) unmountNode(source state.Source, serial state.Serial, u pmemGrant) error {
	mnt := u.nodeMount
	mi, err := e.k.Mounted(mnt)
	if err != nil {
		return err
	}
	if mi != nil {
		if u.blockDevice != "" {
			ok, err := e.isOwnMount(serial, mi, u)
			if err != nil {
				return err
			}
			if !ok {
				return notOurMount(serial, mi)
			}
		}
		if err := e.locked(func() error { return e.k.Unmount(mnt) }); err != nil {
			return fmt.Errorf("memdev %s: unmounting %s: %w", serial.String(), mnt, err)
		}
		klog.Infof("engine: %s memdev %s: unmounted %s", source, serial.String(), mnt)
	}
	e.removeMountDir(mnt)
	return nil
}

// releasePmemGrants releases the grants in gone of the memdev with the
// serial while the grants in remaining stay. It unmounts the node mounts
// that no remaining grant uses. The flag writer tells whether a remaining
// grant writes the region's block device now (hasWriter). Without one, the
// function makes read-only the superblocks of their node mounts and the block
// devices. It leaves a foreign node mount and its loop device as they are.
// It changes the remaining grants' block device only if it is the
// region's block device now. A busy unmount or a failed remount read-only
// stops the function with an error.
func (e *Engine) releasePmemGrants(source state.Source, serial state.Serial, gone, remaining []pmemGrant, writer bool) error {
	used := nodeMounts(remaining)
	for _, u := range gone {
		if u.nodeMount == "" || slices.Contains(used, u.nodeMount) {
			continue
		}
		if err := e.unmountNode(source, serial, u); err != nil {
			return err
		}
	}
	if len(remaining) == 0 || writer {
		return nil
	}
	// A grant of a block device that was replaced does not decide the flags.
	// The released grants name the device too, so that the last valid
	// writer's release still finds it next to grants that are all stale.
	current := e.currentGrants(source, serial, remaining)
	device := current
	if len(current) == 0 {
		device = e.currentGrants(source, serial, gone)
	}
	dev := firstBlockDevice(device)
	var loops []string
	for _, mnt := range ownNodeMounts(remaining) {
		mi, err := e.k.Mounted(mnt)
		if err != nil || mi == nil {
			continue
		}
		if !e.mountOfDevice(mi, device, remaining) {
			if slices.Contains(nodeMounts(current), mnt) {
				return notOurMount(serial, mi)
			}
			continue
		}
		loop := e.loopOf(mi)
		if loop != "" {
			loops = append(loops, loop)
		}
		if !mi.SuperReadOnly() {
			if err := e.remountReadOnly(source, serial, dev, loop, mnt); err != nil {
				return err
			}
		}
	}
	for _, loop := range loops {
		if err := e.setReadOnly(source, serial, loop, true); err != nil {
			return err
		}
	}
	return e.setReadOnly(source, serial, dev, true)
}

// currentGrants returns the grants whose own recorded block device is the
// block device of the memdev's fsdax namespace now, in their order. It logs
// a warning for each grant that it leaves out, because the grants of one
// memdev can record different devices after a namespace was replaced.
func (e *Engine) currentGrants(source state.Source, serial state.Serial, grants []pmemGrant) []pmemGrant {
	var out []pmemGrant
	for _, u := range grants {
		if err := e.currentError(u); err != nil {
			klog.Warningf("engine: %s memdev %s: not changing the read-only flag of %s: %v", source, serial.String(), u.blockDevice, err)
		} else {
			out = append(out, u)
		}
	}
	return out
}

// mountOfDevice tells whether the node mount mi, which only grants that are
// not current use, is a mount of the block device of the current grants. A
// grant of a replaced namespace can list the node mount that a current
// writer mounted, because the path names a memdev and not a device.
func (e *Engine) mountOfDevice(mi *kernel.MountInfo, current, remaining []pmemGrant) bool {
	i := slices.IndexFunc(current, func(u pmemGrant) bool { return u.blockDevice != "" })
	j := slices.IndexFunc(remaining, func(u pmemGrant) bool { return u.nodeMount == mi.Target })
	if i < 0 || j < 0 {
		return false
	}
	ok, err := e.isDeviceMount(mi, current[i].blockDevice, current[i].devNum, remaining[j].access)
	return err == nil && ok
}

// currentError returns why the grant's recorded block device is not the
// block device of the memdev's fsdax namespace now, or nil if it is or the
// grant has none.
func (e *Engine) currentError(u pmemGrant) error {
	if u.blockDevice == "" {
		return nil
	}
	return e.checkGrantBlockDevice(u.ref)
}

// hasWriter tells whether a grant of grants writes the block device of the
// memdev's fsdax namespace now. A writer whose recorded block device was
// replaced does not: the permissions of a device, of its loop devices and of
// its node mounts come from such grants only. A writer whose block device
// cannot be read now counts (errBlockUnknown), because its pod may write the
// filesystem. So a failed read makes nothing read-only. The grants of the
// memdev, all of them, still decide what is released and unmounted. The
// function reads the kernel, so a commit function must not call it.
func (e *Engine) hasWriter(grants []pmemGrant) bool {
	return slices.ContainsFunc(grants, func(u pmemGrant) bool {
		if !u.writer() {
			return false
		}
		err := e.currentError(u)
		return err == nil || errors.Is(err, errBlockUnknown)
	})
}

// holdWritable makes the block device of the grant g read-write again if g
// is a writer of mode block. Another tool can set the device read-only
// (blockdev --setro) after the Prepare set it read-write, and every write
// fails then. The block device of g must verify. The function does nothing
// for any other grant.
func (e *Engine) holdWritable(g *state.Grant) error {
	if g.Asked.Mode != state.ModeBlock || g.Asked.ReadOnly || g.Got.BlockDevice == nil {
		return nil
	}
	return e.setReadOnly(g.Asked.Source, g.Serial, g.Got.BlockDevice.Name, false)
}

// waitNoHolder waits until the deadline until nothing holds the block
// device of a persistent memdev: no mount, no loop device and no exclusive
// open. It runs outside the engine lock.
//
// This check keeps the engine from releasing a region with a live
// superblock. The kernel does not prevent that: an umount succeeds while a
// bind of the same superblock exists elsewhere. An rmdir of a directory
// that is a mount point in another mount namespace also succeeds and
// detaches those mounts lazily. A lease bind can therefore be gone from the
// driver's view and still hold the device.
func (e *Engine) waitNoHolder(ctx context.Context, source state.Source, serial state.Serial, dev string, deadline time.Time) error {
	s := serial.String()
	for {
		holder, err := e.k.Holder(dev)
		if err != nil {
			return err
		}
		if holder == "" {
			return nil
		}
		if !time.Now().Before(deadline) {
			klog.Warningf("engine: %s memdev %s: %s is held: %s", source, s, dev, holder)
			return fmt.Errorf("memdev %s: %s is still in use", s, dev)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("memdev %s: %s is still in use: %w", s, dev, ctx.Err())
		case <-time.After(holderPoll):
		}
	}
}

// checkGrantBlockDevice returns an error if the block device that the grant
// ref recorded is not the block device of the fsdax namespace of the memdev's
// region now.
func (e *Engine) checkGrantBlockDevice(ref state.GrantRef) error {
	g := e.records().Grant(ref)
	if g == nil {
		return fmt.Errorf("grant %s is gone", ref)
	}
	return e.checkBlockDevice(g)
}

// errBlockUnknown is the error for a region whose memdev or namespaces
// cannot be read now. The block device of a grant may still be the region's
// then.
var errBlockUnknown = errors.New("cannot read the block device of its region now")

// checkBlockDevice returns an error if the grant's block device is not the
// block device of the fsdax namespace of the memdev's region now. The
// name, the numbers and the namespace must match what the Prepare
// recorded. The error wraps errBlockUnknown if the function cannot read the
// memdev of the region or the namespaces, as currentBlockDevice tells them
// apart.
func (e *Engine) checkBlockDevice(g *state.Grant) error {
	s := g.Serial.String()
	nss, nd, err := e.regionNamespaces(g.Serial)
	switch {
	case errors.Is(err, kernel.ErrNotFound), errors.Is(err, errNoRegion):
		return fmt.Errorf("memdev %s: %w", s, err)
	case err != nil:
		return fmt.Errorf("memdev %s: %w: %w", s, errBlockUnknown, err)
	}
	cur := kernel.FsdaxNamespace(nss)
	bd := g.Got.BlockDevice
	switch {
	case cur == nil:
		return fmt.Errorf("memdev %s: no fsdax namespace in %s", s, nd)
	case bd == nil || cur.BlockDevice != bd.Name || cur.Name != g.Got.Namespace || cur.Major != bd.Dev.Major || cur.Minor != bd.Dev.Minor:
		var name string
		var major, minor int
		if bd != nil {
			name, major, minor = bd.Name, bd.Dev.Major, bd.Dev.Minor
		}
		return fmt.Errorf("memdev %s: its fsdax namespace is %s with %s (%d:%d), not %s with %s (%d:%d) as prepared",
			s, cur.Name, cur.BlockDevice, cur.Major, cur.Minor, g.Got.Namespace, name, major, minor)
	}
	return nil
}

// errNoRegion is the error for a memdev without a region of ours.
var errNoRegion = errors.New("has no region of the driver")

// pmemRegionOf returns the name of our pmem region that the kernel has on the
// memdev with the serial. It returns an error that wraps errNoRegion if there
// is none. A region that the driver did not create does not count, because
// the driver never uses or releases it. If the memdev of our region cannot
// be read, the error does not wrap errNoRegion, because the region and its
// block device may exist then.
func (e *Engine) pmemRegionOf(serial state.Serial) (string, error) {
	memdev, err := e.k.FindMemdev(uint64(serial))
	if err != nil {
		return "", err
	}
	if reg := ownRegion(e.records(), serial, state.RegionPmem); reg != nil {
		name := string(reg.Ref())
		ri, err := e.k.Region(name)
		switch {
		case err == nil && slices.Contains(ri.Memdevs, memdev):
			return name, nil
		case err == nil && memdevUnknown(ri):
			return "", memdevUnknownError(name)
		}
	}
	return "", fmt.Errorf("%s %w", memdev, errNoRegion)
}

// regionNamespaces returns the namespaces of the nd region of our pmem region
// of the memdev (pmemRegionOf), and the nd region itself. It waits at most
// Timeouts.Restore for the namespaces to settle.
func (e *Engine) regionNamespaces(serial state.Serial) ([]kernel.Namespace, string, error) {
	region, err := e.pmemRegionOf(serial)
	if err != nil {
		return nil, "", err
	}
	nd, err := e.k.NdRegionOf(region)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), e.opts.Timeouts.Restore)
	defer cancel()
	nss, err := e.k.Namespaces(ctx, nd)
	return nss, nd, err
}

// currentBlockDevice returns the block device of the fsdax namespace of our
// region of the memdev. If there is no fsdax namespace, it returns the block
// device of another namespace of the region. It returns "" if the memdev or
// the nd region is gone, if the memdev has no region of ours, or if no
// namespace has a block device. It returns an error if it cannot read the
// memdev of the region or the namespaces, also when they do not settle in
// time, because a block device may exist then.
func (e *Engine) currentBlockDevice(serial state.Serial) (string, error) {
	nss, _, err := e.regionNamespaces(serial)
	switch {
	case errors.Is(err, kernel.ErrNotFound), errors.Is(err, errNoRegion):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("memdev %s: %w", serial.String(), err)
	}
	if ns := kernel.FsdaxNamespace(nss); ns != nil {
		return ns.BlockDevice, nil
	}
	for _, ns := range nss {
		if ns.BlockDevice != "" {
			return ns.BlockDevice, nil
		}
	}
	return "", nil
}

// leaveNodeMount releases the block device or node mount of the
// persistent grants of the release call on the memdev of the grant g, next
// to the memdev's other grants. It releases them once per call and returns
// the same result for each grant of the call. It removes the grants from the
// users of their node mount in one commit. For a grant
// that a cut Prepare left, the node mount is the one in its intent if a
// mount of its device is there.
func (e *Engine) leaveNodeMount(ctx context.Context, g *state.Grant, call *releaseCall) error {
	if !g.Asked.Kind.Persistent() {
		return nil
	}
	if err, done := call.released[g.Serial]; done {
		return err
	}
	r := e.records()
	var remaining []pmemGrant
	for _, u := range pmemGrants(r, g.Serial, g.Ref) {
		if !call.refs[u.ref] {
			remaining = append(remaining, u)
		}
	}
	var refs []state.GrantRef
	for _, o := range callGrants(r, g, call) {
		refs = append(refs, o.Ref)
	}
	writer := e.hasWriter(remaining)
	err := e.releasePmemGrants(g.Asked.Source, g.Serial, e.gonePmemGrants(r, g, call), remaining, writer)
	if err != nil {
		err = fmt.Errorf("releasing %s (memdev %s): %w", e.deviceNameOf(g.Ref), g.Serial.String(), err)
	} else {
		// The commit covers all grants of the call, so a failed commit
		// fails each of them: none may go on with a mount user left.
		err = e.commit(ctx, func(r *state.Records) error { return leaveMount(r, refs, writer, call.trigger) })
	}
	call.released[g.Serial] = err
	return err
}

// gonePmemGrants returns the grants of a release call on the memdev of g
// that give up a block device or node mount, with g first. It skips a node
// mount that is not ours (UNRESTORED, FOREIGN).
func (e *Engine) gonePmemGrants(r *state.Records, g *state.Grant, call *releaseCall) []pmemGrant {
	var gone []pmemGrant
	for _, o := range callGrants(r, g, call) {
		u := pmemGrantOf(r, o)
		if u.nodeMount == "" {
			u = e.withCutMount(o, u)
		}
		if o.Got.BlockDevice == nil && u.nodeMount == "" {
			continue
		}
		if reg := r.Region(o.Got.Region); reg != nil && o.Got.Mount != "" {
			if m := reg.Mount(o.Got.Mount); m != nil && (m.State == state.MountUnrestored || m.State == state.MountForeign) {
				// Nothing of ours is mounted, so there is nothing to release.
				continue
			}
		}
		gone = append(gone, u)
	}
	return gone
}

// callGrants returns g and the other persistent grants of the release call
// on g's memdev.
func callGrants(r *state.Records, g *state.Grant, call *releaseCall) []*state.Grant {
	grants := []*state.Grant{g}
	if m := r.Memdev(g.Serial); m != nil {
		for _, ref := range m.Grants {
			if o := r.Grant(ref); o != nil && ref != g.Ref && call.refs[ref] && o.Asked.Kind.Persistent() {
				grants = append(grants, o)
			}
		}
	}
	return grants
}

// withCutMount returns u, the pmemGrant of a grant g of a cut Prepare, with
// the node mount of g's intent if a mount of the whole filesystem of the
// block device of g's region is there, with the access (and loop device) and
// the device numbers that matched, so that the release judges a cached mount
// as one. The mount can exist before the grant records it.
func (e *Engine) withCutMount(g *state.Grant, u pmemGrant) pmemGrant {
	if g.Intent.MountPath == "" {
		return u
	}
	dev, err := e.currentBlockDevice(g.Serial)
	if err != nil {
		klog.Warningf("engine: %v", err)
	}
	if dev == "" {
		return u
	}
	mi, err := e.k.Mounted(g.Intent.MountPath)
	if err != nil || mi == nil || !wholeFS(mi) {
		return u
	}
	devNum := e.devNumbersOf(dev)
	for _, a := range []string{string(state.AccessDirect), string(state.AccessCached)} {
		if ok, _ := e.isDeviceMount(mi, dev, devNum, a); ok {
			u.nodeMount, u.blockDevice, u.devNum, u.access = g.Intent.MountPath, dev, devNum, a
			if a == string(state.AccessCached) {
				u.loop = mi.Source
			}
			break
		}
	}
	return u
}

// devNumbersOf returns the major:minor of the block device dev, "" if they
// are not known.
func (e *Engine) devNumbersOf(dev string) string {
	if major, minor, _, err := e.k.BlockDeviceInfo(filepath.Base(dev)); err == nil {
		return devNumOf(state.DevNumbers{Major: major, Minor: minor})
	}
	return ""
}

// leaveMount removes the grants refs from the users of the node mounts that
// list them. A mount without users is gone (NONE). A mount without a writer
// becomes read-only.
func leaveMount(r *state.Records, refs []state.GrantRef, writer bool, trigger state.Trigger) error {
	for _, ref := range refs {
		if rg := r.Grant(ref); rg != nil {
			rg.Got.Mount = ""
		}
	}
	for i := range r.Regions {
		reg := &r.Regions[i]
		for j := 0; j < len(reg.Mounts); j++ {
			m := &reg.Mounts[j]
			if !slices.ContainsFunc(m.Users, func(u state.GrantRef) bool { return slices.Contains(refs, u) }) {
				continue
			}
			for _, ref := range refs {
				m.Users = removeRef(m.Users, ref)
			}
			gone, err := leftMount(m, writer, trigger)
			if err != nil {
				return err
			}
			if gone {
				reg.Mounts = slices.Delete(reg.Mounts, j, j+1)
				j--
			}
		}
	}
	return nil
}

// leftMount applies the transition of a node mount that users left. A mount
// without users becomes NONE, which means it is gone. A mount without a
// writer becomes read-only. It returns true when the mount is gone. A
// FOREIGN mount stays, because it goes with its region.
func leftMount(m *state.Mount, writer bool, trigger state.Trigger) (bool, error) {
	switch {
	case m.State == state.MountForeign:
	case len(m.Users) == 0:
		return true, fsm.Apply(&state.MountTable, &m.State, state.MountNone, trigger)
	case m.State == state.MountedRW && !writer:
		return false, fsm.Apply(&state.MountTable, &m.State, state.MountedRO, trigger)
	case m.State == state.MountedRO || m.State == state.MountedRW:
		return false, fsm.Apply(&state.MountTable, &m.State, m.State, trigger)
	}
	return false, nil
}

// firstBlockDevice returns the block device whose holders the release of
// the memdev's last grant waits for. Normally this is the recorded block
// device. The recorded one may belong to another device now. This happens
// when a start did not mount the node mount again, or when the recorded
// device is not the region's one (checkBlockDevice: the region is gone, or
// its namespace has other numbers). Then the release waits for the
// region's current block device, and for none if the memdev has no region of
// ours, because the release touches no other region. If the function finds
// no block device of the region now, the recorded one stays, because
// returning none would release the region without the holder check. A grant
// without a recorded block device, such as one of a cut Prepare, waits for
// the current device in the same way. The function returns an error if it
// cannot read the region's namespaces, because a block device of the region
// may exist then.
func (e *Engine) firstBlockDevice(g *state.Grant, call *releaseCall) (string, error) {
	if !g.Asked.Kind.Persistent() {
		return "", nil
	}
	if g.Got.BlockDevice == nil {
		return e.currentBlockDevice(g.Serial)
	}
	recorded := g.Got.BlockDevice.Name
	var err error
	if path := call.unrestored[g.Ref]; path != "" {
		err = fmt.Errorf("its node mount %s was not restored at start", path)
	} else {
		err = e.checkBlockDevice(g)
	}
	if err == nil {
		return recorded, nil
	}
	m, claim := memdevText(g.Asked.Source, g.Serial), e.claimNameOf(g.Ref)
	cur, cerr := e.currentBlockDevice(g.Serial)
	switch {
	case cerr != nil:
		return "", cerr
	case cur == "" && e.hasPmemRegion(g.Serial) && e.otherBlockDevice(g.Got.BlockDevice):
		klog.Infof("engine: claim %s: %v; %s is another block device now: the release of %s waits for no holder of it",
			claim, err, recorded, m)
		return "", nil
	case cur == "" && e.hasPmemRegion(g.Serial):
		klog.Warningf("engine: claim %s: %v; the block device of the region of %s is not known now: its release waits for the holders of %s as prepared",
			claim, err, m, recorded)
		return recorded, nil
	case cur == "":
		klog.Infof("engine: claim %s: %v; %s has no region of the driver now: its release waits for no holder of %s", claim, err, m, recorded)
	default:
		klog.Infof("engine: claim %s: %v; the release of %s waits for the holders of %s, the block device of its region now, not of %s",
			claim, err, m, cur, recorded)
	}
	return cur, nil
}

// otherBlockDevice tells whether the recorded block device bd now names a
// block device with other numbers.
func (e *Engine) otherBlockDevice(bd *state.BlockDevice) bool {
	major, minor, _, err := e.k.BlockDeviceInfo(filepath.Base(bd.Name))
	return err == nil && (major != bd.Dev.Major || minor != bd.Dev.Minor)
}

// fsType returns the filesystem type of the block device dev of the device
// with the serial, from the signatures s and the declared type ("" means
// none declared). If the device has no signature of a known type, the
// function accepts a declared type that the driver does not know.
func fsType(s kernel.FSSignature, serial, dev, declared string) (string, error) {
	prefix := "memdev " + serial + ": "
	switch {
	case len(s.Types) == 1 && (declared == "" || declared == s.Types[0]):
		return s.Types[0], nil
	case len(s.Types) == 1:
		return "", fmt.Errorf("%s%s has a filesystem of type %s, not %s", prefix, dev, s.Types[0], declared)
	case len(s.Types) > 1 && slices.Contains(s.Types, declared):
		return declared, nil
	case len(s.Types) > 1:
		return "", fmt.Errorf("%s%s has signatures of several filesystems (%s): set device.fsType", prefix, dev, strings.Join(s.Types, ", "))
	case declared == "":
		return "", fmt.Errorf("%s%s has no filesystem of a type that the driver knows (%s): set device.fsType", prefix, dev, listOr(api.KnownFSTypes))
	case api.KnownFSType(declared):
		return "", fmt.Errorf("%s%s has no filesystem of type %s (no signature of a type that the driver knows)", prefix, dev, declared)
	}
	return declared, nil
}

// cluster tells whether a filesystem of the type with the signatures s is a
// cluster filesystem (gfs2 with lock_dlm). If it is not, cluster also
// returns the reason why it is a single-host filesystem.
func cluster(s kernel.FSSignature, fsType string) (bool, string) {
	switch {
	case !config.FSTypeCluster(fsType):
		return false, fsType + " is a single-host filesystem"
	case s.Gfs2LockProto == kernel.Gfs2LockProtoDLM:
		return true, ""
	case s.Gfs2LockProto == "":
		return false, fsType + " without a lock protocol is a single-host filesystem"
	}
	return false, fsType + " with " + s.Gfs2LockProto + " is a single-host filesystem"
}

// listOr returns the values as "a, b or c".
func listOr(values []string) string {
	if len(values) < 2 {
		return strings.Join(values, "")
	}
	return strings.Join(values[:len(values)-1], ", ") + " or " + values[len(values)-1]
}
