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
	"fmt"
	"slices"
	"strings"

	"github.com/askervin/gofmbt/gofmbt"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// The core model is a gofmbt model of the engine and the store over the fake
// kernel. Its actors are kubelet's Prepare and Unprepare of claims in a fixed
// set of slots, the kernel's one-shot faults, the process stopping in a
// request or in the recovery of its start, restarts and reboots, and the pool
// appliance and other tools that change the CXL topology. The predictions
// come from the release policy and the recovery in design.md and from the
// transition tables in states.md, never from the engine's code. Where the
// documents leave a choice open, the prediction is a list of alternatives
// and the observation picks one.

// serialS is the local memdev that the core model configures shared.
const serialS = 0x51

// coreFront tells whether kubelet's requests go through the driver's DRA
// front-ends (RunCoreModel). Only then does the model include the companion
// slots, a new Prepare of a prepared claim, the node mounts lost at a start
// (PREPARED_UNRESTORED) and the cuts at the front-end's commits.
var coreFront bool

// coreMemdev is a memdev of the core model's node.
type coreMemdev struct {
	id     string
	serial uint64
	source state.Source
	// kind is the row of the release policy (with source).
	kind state.GrantKind
	// hb is the index of its host bridge in coreHostBridges.
	hb   int
	spec fake.MemdevSpec
}

// The memdevs of the core model, by index.
const (
	mdA = iota
	mdB
	mdL
	mdS
	mdC
	mdQ
	mdP
)

// coreHostBridges are the uids of the node's host bridges.
var coreHostBridges = []int{12, 24}

// coreMemdevs are the memdevs of the node. Host bridge 12 has the pool
// devices A and B, the local L and the local shared S. Host bridge 24 has
// the shared pool device C, the persistent pool device Q and the local
// persistent P. Each memdev has one region at most, so a port's decoder
// stack never exceeds the 4 decoders of the fake.
var coreMemdevs = []coreMemdev{
	{"A", serialA, state.SourcePool, state.KindPool, 0, fake.MemdevSpec{Serial: serialA}},
	{"B", serialB, state.SourcePool, state.KindPool, 0, fake.MemdevSpec{Serial: serialB}},
	{"L", serialL, state.SourceLocal, state.KindLocal, 0, fake.MemdevSpec{Serial: serialL, Ram: gib}},
	{"S", serialS, state.SourceLocal, state.KindLocalShared, 0, fake.MemdevSpec{Serial: serialS, Ram: gib}},
	{"C", serialC, state.SourcePool, state.KindPoolShared, 1, fake.MemdevSpec{Serial: serialC, HostBridge: 24}},
	{"Q", serialQ, state.SourcePool, state.KindPoolPersistent, 1, fake.MemdevSpec{Serial: serialQ, Pmem: gib, HostBridge: 24}},
	{"P", serialP, state.SourceLocal, state.KindLocalPersistent, 1, fake.MemdevSpec{Serial: serialP, Pmem: gib, HostBridge: 24}},
}

// coreSlot is a slot for claims of one kind. It holds one claim at a time.
// The claim's uid is the slot's name and generation.
type coreSlot struct {
	id       string
	md       int
	mode     state.Mode
	readOnly bool
	// kind names the kind of the claims in the coverage.
	kind string
	// lease: the claims are companions of a lease (front-ends only).
	lease bool
}

// coreSlots are the slots of the core model.
var coreSlots = []coreSlot{
	{"pnuma", mdA, state.ModeNUMA, false, "pool-numa", false},
	{"pdax", mdB, state.ModeDax, false, "pool-dax", false},
	{"psh0", mdC, state.ModeDax, false, "pool-shared", false},
	{"psh1", mdC, state.ModeDax, false, "pool-shared", false},
	{"pfsw", mdQ, state.ModeFS, false, "pool-fs-rw", false},
	{"pfsr", mdQ, state.ModeFS, true, "pool-fs-ro", false},
	{"lnuma", mdL, state.ModeNUMA, false, "local-numa", false},
	{"ldax", mdL, state.ModeDax, false, "local-dax", false},
	{"lsh0", mdS, state.ModeDax, false, "local-shared", false},
	{"lsh1", mdS, state.ModeDax, false, "local-shared", false},
	{"lfsw", mdP, state.ModeFS, false, "local-fs-rw", false},
	{"lfsr", mdP, state.ModeFS, true, "local-fs-ro", false},
	{"lblk", mdP, state.ModeBlock, false, "local-block-rw", false},
	{"cnuma", mdL, state.ModeNUMA, false, "local-numa-companion", true},
	{"cfsr", mdP, state.ModeFS, true, "local-fs-ro-companion", true},
}

// driver returns the driver of the slot's claims.
func (sl *coreSlot) driver() string {
	return driverOf(coreMemdevs[sl.md].source)
}

// uid returns the uid of the slot's claim in the generation gen.
func (sl *coreSlot) uid(gen int) string {
	return fmt.Sprintf("%s-%d", sl.id, gen)
}

// These are the states of a kernel region in the model: none, enabled,
// disabled, hollow.
const (
	kregNone   = ""
	kregOn     = "on"
	kregOff    = "off"
	kregHollow = "hollow"
)

// coreSlotState is what the store has of a slot's claim: its preparation and
// the state of its grant. "" means none.
type coreSlotState struct {
	prep  state.PreparationState
	grant state.GrantState
	// user tells that a dax device or a node mount of a region of ours
	// lists the grant as a user (its Users). For mode block, user tells that
	// the grant's Got names its region. The RELEASING grant of an
	// UNPREPARING claim is not a user and holds no region, because the
	// engine released its objects and its region is gone.
	user bool
	// online tells that the memory of the grant (mode numa) is online. The
	// oracle does not compare it, because it compares the memdev's value.
	// The front-end runs adopt the observation's value.
	online bool
	// named tells that the grant names a region (Got or Intent). The oracle
	// does not compare it and adopts the observation's value.
	named bool
}

// coreMemdevState is what the store and the kernel have of a memdev:
//   - rec: the state of the memdev record, "" for none
//   - reg: the state of the record of our region, "" for none
//   - kreg: the kernel region on the memdev (kregNone, ...)
//   - online: memory of the region is online
//   - mount: the node mount, "" for none, "ro" or "rw" (the superblock and
//     the read-only flag of the block device agree)
//   - plugged: the memdev is present
//   - foreign: the kernel region is another tool's (not observed: the
//     model knows it)
//   - est: the region is established (not observed)
type coreMemdevState struct {
	rec     state.MemdevState
	reg     state.RegionState
	kreg    string
	online  bool
	mount   string
	plugged bool
	foreign bool
	// est tells that the region of ours is established: set up or KEPT by
	// an earlier release (the matrix of the release policy). The oracle does
	// not observe it.
	est bool
}

// coreState is a state of the core model. It is immutable once made. Every
// change is a copy (clone).
type coreState struct {
	slots []coreSlotState
	// gens are the generations of the slots' claims.
	gens []int
	mds  []coreMemdevState
	// stacks are the decoder stacks of the host bridge ports. Each stack
	// lists, from the bottom, the ids of the regions' memdevs, and "_" for a
	// hole.
	stacks [2][]string
	// arm is the fault or cut armed for the next request or start. It is an
	// index of coreArms plus one, and 0 means none.
	arm int
	// err is the error class of the last request: "", "hole", "refused",
	// "failed", or "cut" when the process stopped in the request.
	err string
	// str and obs cache the results of String and observable.
	str, obs string
}

// newCoreState returns the state of a node where every memdev is plugged and
// nothing is prepared.
func newCoreState() *coreState {
	s := &coreState{
		slots: make([]coreSlotState, len(coreSlots)),
		gens:  make([]int, len(coreSlots)),
		mds:   make([]coreMemdevState, len(coreMemdevs)),
	}
	for i := range s.mds {
		s.mds[i].plugged = true
	}
	return s
}

// clone returns a copy of the state that the caller may change.
func (s *coreState) clone() *coreState {
	c := &coreState{
		slots: slices.Clone(s.slots),
		gens:  slices.Clone(s.gens),
		mds:   slices.Clone(s.mds),
		arm:   s.arm,
		err:   s.err,
	}
	for i := range s.stacks {
		c.stacks[i] = slices.Clone(s.stacks[i])
	}
	return c
}

// components returns the observable parts of the state. Each part is a
// string that names the part. The oracle compares these strings with an
// observation.
func (s *coreState) components() []string {
	out := make([]string, 0, len(s.slots)+len(s.mds)+3)
	for i, ss := range s.slots {
		user := ""
		if ss.user {
			user = "/user"
		}
		out = append(out, fmt.Sprintf("%s=%s/%s%s", coreSlots[i].id, ss.prep, ss.grant, user))
	}
	for i, m := range s.mds {
		out = append(out, fmt.Sprintf("%s=%s/%s/%s/online=%v/mount=%s/plugged=%v", coreMemdevs[i].id, m.rec, m.reg, m.kreg,
			m.online, m.mount, m.plugged))
	}
	for i, st := range s.stacks {
		out = append(out, fmt.Sprintf("hb%d=[%s]", coreHostBridges[i], strings.Join(st, ",")))
	}
	return append(out, "err="+s.err)
}

// observable returns the observable parts of the state in one string.
func (s *coreState) observable() string {
	if s.obs == "" {
		s.obs = strings.Join(s.components(), " ")
	}
	return s.obs
}

// String returns the state for the coverage. It has the observable parts,
// the foreign regions and the armed fault.
func (s *coreState) String() string {
	if s.str != "" {
		return s.str
	}
	var b strings.Builder
	b.WriteString(s.observable())
	for i, m := range s.mds {
		if m.foreign {
			b.WriteString(" foreign=" + coreMemdevs[i].id)
		}
	}
	if s.arm > 0 {
		b.WriteString(" armed=" + coreArms[s.arm-1].name)
	}
	s.str = b.String()
	return s.str
}

// coreArm is a fault or a process stop that an action arms. The next
// request or start that reaches it triggers it.
type coreArm struct {
	name string
	// verb is the name of the arm in the action coverage.
	verb string
	// fail is the kernel action that fails once (EBUSY for a memory block
	// write): "create-region", "destroy-region", "disable-region",
	// "online" or "offline". It is "" for a cut.
	fail string
	// cut is the process stop. "commit" stops after the k-th engine commit
	// in the request. "before" or "after" stops around the command cmd.
	// "start" stops after the j-th commit of the next start's recovery. ""
	// means a fault.
	cut string
	cmd string
	// k is the number of the request's commit. j is the number of the
	// commit in the recovery of the next start. 0 means none.
	k, j int
}

// coreArms are the faults and cuts that the core model arms.
var coreArms = []coreArm{
	{name: "fail create-region", verb: "fail create-region", fail: "create-region"},
	{name: "fail destroy-region", verb: "fail destroy-region", fail: "destroy-region"},
	{name: "fail disable-region", verb: "fail disable-region", fail: "disable-region"},
	{name: "fail online", verb: "fail online", fail: "online"},
	{name: "fail offline", verb: "fail offline", fail: "offline"},
	{name: "cut commit 1", verb: "cut commit", cut: "commit", k: 1},
	{name: "cut commit 2", verb: "cut commit", cut: "commit", k: 2},
	{name: "cut commit 3", verb: "cut commit", cut: "commit", k: 3},
	{name: "cut commit 5", verb: "cut commit", cut: "commit", k: 5},
	{name: "cut commit 8", verb: "cut commit", cut: "commit", k: 8},
	{name: "cut before create-region", verb: "cut before create-region", cut: "before", cmd: "create-region"},
	{name: "cut after create-region", verb: "cut after create-region", cut: "after", cmd: "create-region"},
	{name: "cut before destroy-region", verb: "cut before destroy-region", cut: "before", cmd: "destroy-region"},
	{name: "cut after destroy-region", verb: "cut after destroy-region", cut: "after", cmd: "destroy-region"},
	{name: "cut commit 2 start 1", verb: "cut commit and start", cut: "commit", k: 2, j: 1},
	{name: "cut commit 4 start 2", verb: "cut commit and start", cut: "commit", k: 4, j: 2},
	{name: "cut start 1", verb: "cut start", cut: "start", j: 1},
	{name: "cut start 2", verb: "cut start", cut: "start", j: 2},
	{name: "cut start 4", verb: "cut start", cut: "start", j: 4},
}

// coreAction is an action of the core model.
type coreAction struct {
	// verb is "prepare", "unprepare", "arm", "restart", "reboot",
	// "foreign", "unforeign", "plug", "unplug", "lose".
	verb string
	slot int
	md   int
	arm  int
	a    *gofmbt.Action
}

// isRequest tells whether the action is a kubelet request.
func (ca *coreAction) isRequest() bool {
	return ca.verb == "prepare" || ca.verb == "unprepare"
}

// coreActions returns the actions of the core model. It makes each action
// once.
func coreActions() []*coreAction {
	var out []*coreAction
	for i := range coreSlots {
		out = append(out,
			&coreAction{verb: "prepare", slot: i, a: gofmbt.NewAction("prepare %s", coreSlots[i].id)},
			&coreAction{verb: "unprepare", slot: i, a: gofmbt.NewAction("unprepare %s", coreSlots[i].id)})
	}
	for i := range coreArms {
		out = append(out, &coreAction{verb: "arm", arm: i + 1, a: gofmbt.NewAction("%s", coreArms[i].name)})
	}
	out = append(out,
		&coreAction{verb: "restart", a: gofmbt.NewAction("restart")},
		&coreAction{verb: "reboot", a: gofmbt.NewAction("reboot")})
	for _, md := range []int{mdA, mdB, mdC} {
		out = append(out,
			&coreAction{verb: "foreign", md: md, a: gofmbt.NewAction("foreign %s", coreMemdevs[md].id)},
			&coreAction{verb: "unforeign", md: md, a: gofmbt.NewAction("unforeign %s", coreMemdevs[md].id)})
	}
	for _, md := range []int{mdA, mdB, mdC, mdQ} {
		out = append(out,
			&coreAction{verb: "unplug", md: md, a: gofmbt.NewAction("unplug %s", coreMemdevs[md].id)},
			&coreAction{verb: "plug", md: md, a: gofmbt.NewAction("plug %s", coreMemdevs[md].id)})
	}
	for _, md := range []int{mdQ, mdP} {
		out = append(out, &coreAction{verb: "lose", md: md, a: gofmbt.NewAction("lose mount %s", coreMemdevs[md].id)})
	}
	return out
}

// newCoreModel returns the gofmbt model of the actions. A transition of an
// enabled action goes to the first alternative of its prediction.
func newCoreModel(actions []*coreAction) *gofmbt.Model {
	m := gofmbt.NewModel()
	m.From(func(cur gofmbt.State) []*gofmbt.Transition {
		s := cur.(*coreState)
		var out []*gofmbt.Transition
		for _, ca := range actions {
			if !s.enabled(ca) {
				continue
			}
			out = append(out, gofmbt.NewTransition(ca.a, func(gofmbt.State) gofmbt.State {
				return s.next(ca)
			}))
		}
		return out
	})
	return m
}

// enabled tells whether the model may take the action in the state. While a
// fault or a cut is armed, only the requests or starts that reach it are
// enabled.
func (s *coreState) enabled(ca *coreAction) bool {
	if s.arm > 0 {
		arm := &coreArms[s.arm-1]
		switch {
		case arm.cut == "start":
			return ca.verb == "restart" || ca.verb == "reboot"
		case ca.isRequest():
			return s.requestEnabled(ca) && s.reaches(arm, ca)
		}
		return false
	}
	switch ca.verb {
	case "prepare", "unprepare":
		return s.requestEnabled(ca)
	case "arm":
		return s.armEnabled(ca.arm) && !s.avoided(ca)
	case "restart", "reboot":
		return !s.avoided(ca)
	case "foreign":
		m := &s.mds[ca.md]
		hb := coreMemdevs[ca.md].hb
		return m.plugged && m.rec == "" && m.kreg == kregNone && !s.hasHole(hb) && len(s.stacks[hb]) < 4 &&
			len(s.usersOf(ca.md)) == 0
	case "unforeign":
		return s.mds[ca.md].foreign
	case "unplug":
		m := &s.mds[ca.md]
		return m.plugged && m.rec == "" && m.kreg == kregNone
	case "plug":
		return !s.mds[ca.md].plugged
	case "lose":
		return coreFront && s.loseEnabled(ca.md)
	}
	return false
}

// isPrepared tells whether a preparation is prepared. A new Prepare from
// kubelet then returns the preparation's result (the Preparation table in
// states.md).
func isPrepared(prep state.PreparationState) bool {
	return prep == state.PreparationPrepared || prep == state.PreparationUnrestored || prep == state.PreparationUnpreparing
}

// unpreparedState returns the state of a preparation after the front-end's
// UNPREPARING commit of an Unprepare (Preparation PREPARED or
// PREPARED_UNRESTORED -> UNPREPARING).
func unpreparedState(prep state.PreparationState) state.PreparationState {
	if prep == state.PreparationPrepared || prep == state.PreparationUnrestored {
		return state.PreparationUnpreparing
	}
	return prep
}

// mountsAgain tells whether the request is a new Prepare of mode fs, not a
// companion, on a memdev with REALISED_UNRESTORED grants. Such a Prepare
// mounts their node mount again.
func (s *coreState) mountsAgain(ca *coreAction) bool {
	sl := &coreSlots[ca.slot]
	return ca.verb == "prepare" && s.slots[ca.slot].prep == "" && sl.mode == state.ModeFS && !sl.lease && s.unrestored(sl.md)
}

// unrestored tells whether the memdev has a claim of this boot that is
// PREPARED_UNRESTORED or has a REALISED_UNRESTORED grant, which happens when
// a cut stopped an Unprepare of the claim before its release.
func (s *coreState) unrestored(md int) bool {
	for i, ss := range s.slots {
		if coreSlots[i].md == md && ss.prep != state.PreparationStale &&
			(ss.prep == state.PreparationUnrestored || ss.grant == state.GrantUnrestored) {
			return true
		}
	}
	return false
}

// loseEnabled tells whether the model may lose the persistent memdev's node
// mount at a start. The node mount must be mounted, and every claim of the
// memdev must be a prepared mode fs claim that is not a companion. The
// documents say nothing about a lost node mount next to the other uses.
func (s *coreState) loseEnabled(md int) bool {
	if s.mds[md].mount == "" || !s.mds[md].plugged {
		return false
	}
	n := 0
	for i, ss := range s.slots {
		sl := &coreSlots[i]
		if sl.md != md || ss.prep == "" {
			continue
		}
		if sl.lease || sl.mode != state.ModeFS || ss.prep != state.PreparationPrepared || ss.grant != state.GrantRealised {
			return false
		}
		n++
	}
	return n > 0
}

// requestEnabled tells whether kubelet may send the action's request. It
// may send a Prepare for a slot without a claim, for a claim whose Prepare
// did not finish (KEPT, PREPARING) and for a claim of another boot
// (PREPARED_STALE). It may send an Unprepare for a slot with a claim.
func (s *coreState) requestEnabled(ca *coreAction) bool {
	sl := &coreSlots[ca.slot]
	prep := s.slots[ca.slot].prep
	if sl.lease && !coreFront {
		return false
	}
	if s.unrestored(sl.md) && prep != state.PreparationUnrestored && s.slots[ca.slot].grant != state.GrantUnrestored &&
		(ca.verb != "prepare" || prep != state.PreparationPrepared) && !s.mountsAgain(ca) {
		// Not modelled: any request other than a Prepare that mounts the
		// node mount, on a memdev whose node mount a start did not mount
		// again. The documents do not say what the other uses of the
		// device do then.
		return false
	}
	if ca.verb == "prepare" {
		if coreFront && isPrepared(prep) {
			// A new Prepare from kubelet for a prepared claim.
			return !s.avoided(ca)
		}
		// Not modelled: a Prepare of a claim whose memdev is GONE. The
		// Preparation and Memdev tables do not say what it does.
		return (prep == "" || prep == state.PreparationKept || prep == state.PreparationPreparing ||
			prep == state.PreparationStale) && s.mds[sl.md].rec != state.MemdevGone && !s.avoided(ca)
	}
	return prep != "" && !s.avoided(ca)
}

// coreFindings are the findings of the core model that are not fixed. Each
// finding has a name and tells whether a request, with the fault or cut
// armed in s, runs into it. The model does not generate the requests that
// run into a finding, unless -core.known leaves the finding out.
var coreFindings = map[string]func(s *coreState, ca *coreAction) bool{}

// coreAvoid are the findings whose requests the model does not generate.
var coreAvoid = map[string]bool{}

// avoided tells whether the request runs into a finding that the model
// avoids.
func (s *coreState) avoided(ca *coreAction) bool {
	for name, hits := range coreFindings {
		if coreAvoid[name] && hits(s, ca) {
			return true
		}
	}
	return false
}

// armEnabled tells whether the model may arm the fault or cut n, an index
// of coreArms plus one. It may, when some request or start that is enabled
// with n armed reaches n.
func (s *coreState) armEnabled(n int) bool {
	arm := &coreArms[n-1]
	if arm.cut == "start" {
		return true
	}
	w := s.clone()
	w.arm = n
	for i := range coreSlots {
		for _, verb := range []string{"prepare", "unprepare"} {
			ca := &coreAction{verb: verb, slot: i}
			if w.requestEnabled(ca) && w.reaches(arm, ca) {
				return true
			}
		}
	}
	return false
}

// reaches tells whether the request reaches the armed fault or cut. It
// follows the steps of a Prepare (journal, the memdev, the region, the
// set-up, per mode) and of a release (unmount, offline, the dax device, the
// region as the release policy says).
func (s *coreState) reaches(arm *coreArm, ca *coreAction) bool {
	sl := &coreSlots[ca.slot]
	if ca.verb == "prepare" && isPrepared(s.slots[ca.slot].prep) || s.mountsAgain(ca) {
		// A new Prepare of a prepared claim, or one that mounts an
		// unrestored node mount again, gets no fault.
		return false
	}
	if arm.cut == "commit" {
		// A Prepare journals its grant first. An Unprepare commits only
		// when there is a grant.
		return ca.verb == "prepare" || s.slots[ca.slot].grant != ""
	}
	what := arm.fail
	if what == "" {
		what = arm.cmd
	}
	if ca.verb == "prepare" {
		made, class := s.leftoverReleased(ca.slot).prepareRegion(ca.slot)
		switch what {
		case "create-region":
			return made == madeCreated
		case "online":
			// The Prepare reuses the part of a kept companion that went online.
			return sl.mode == state.ModeNUMA && class == "" && !s.slots[ca.slot].online
		}
		return false
	}
	ss := s.slots[ca.slot]
	if ss.grant == "" || ss.prep == state.PreparationStale {
		return false
	}
	m := &s.mds[sl.md]
	switch what {
	case "offline":
		return sl.mode == state.ModeNUMA && ss.online && ss.grant == state.GrantRealised
	case "destroy-region", "disable-region":
		if len(s.regionUsers(sl.md, ca.slot)) > 0 || m.kreg == kregNone || m.foreign {
			return false
		}
		if what == "disable-region" && m.kreg != kregOn {
			return false
		}
		return unprepareDestroys(s, sl.md) == policyDestroy
	}
	return false
}

// usersOf returns the slots whose claims of this boot have a grant on the
// memdev, except the slots in except.
func (s *coreState) usersOf(md int, except ...int) []int {
	var out []int
	for i, ss := range s.slots {
		if coreSlots[i].md != md || ss.grant == "" || ss.prep == state.PreparationStale || slices.Contains(except, i) {
			continue
		}
		out = append(out, i)
	}
	return out
}

// nextToBlock tells whether the slot is of mode fs and a mode block writer
// of this boot uses the slot's memdev (blockUses). The block writer needs
// the device alone.
func (s *coreState) nextToBlock(i int) bool {
	if coreSlots[i].mode != state.ModeFS {
		return false
	}
	for o, ss := range s.slots {
		sl := &coreSlots[o]
		if sl.md == coreSlots[i].md && sl.mode == state.ModeBlock && !sl.readOnly && ss.prep != state.PreparationStale &&
			(ss.grant == state.GrantRealised && (ss.prep == state.PreparationPrepared || ss.prep == state.PreparationUnpreparing) ||
				ss.prep == state.PreparationUnpreparing && ss.grant == state.GrantReleasing) {
			return true
		}
	}
	return false
}

// regionUsers returns the slots of usersOf whose grants hold the memdev's
// region. It leaves out the slots of unfinished Unprepares that no dax
// device or node mount lists as a user (its Users), and the slots of
// unfinished Prepares that name no region, such as a numa companion that a
// start kept.
func (s *coreState) regionUsers(md int, except ...int) []int {
	var out []int
	for _, i := range s.usersOf(md, except...) {
		ss := s.slots[i]
		if ss.prep == state.PreparationUnpreparing && ss.grant == state.GrantReleasing && !ss.user ||
			!ss.named && (ss.prep == state.PreparationPreparing || ss.prep == state.PreparationKept) {
			continue
		}
		out = append(out, i)
	}
	return out
}

// hasHole tells whether a port of the host bridge has a hole in its decoder
// stack.
func (s *coreState) hasHole(hb int) bool {
	return slices.Contains(s.stacks[hb], "_")
}

// regionsAbove tells whether a region of another memdev lies above the
// memdev's region in its decoder stack. The release policy in order uses it.
func (s *coreState) regionsAbove(md int) bool {
	st := s.stacks[coreMemdevs[md].hb]
	i := slices.Index(st, coreMemdevs[md].id)
	if i < 0 {
		return false
	}
	for _, e := range st[i+1:] {
		if e != "_" {
			return true
		}
	}
	return false
}

// push puts a new region of the memdev on top of its decoder stack.
func (s *coreState) push(md int) {
	hb := coreMemdevs[md].hb
	s.stacks[hb] = append(s.stacks[hb], coreMemdevs[md].id)
}

// destroy removes the memdev's region from the kernel. A region on top of
// its stack is popped with the holes below it. Otherwise the removal leaves
// a hole. No grant is a user of the region then, and the memdev record
// stays only for the grants of unfinished releases.
func (s *coreState) destroy(md int) {
	hb := coreMemdevs[md].hb
	st := s.stacks[hb]
	if i := slices.Index(st, coreMemdevs[md].id); i >= 0 {
		if i == len(st)-1 {
			st = st[:i]
			for len(st) > 0 && st[len(st)-1] == "_" {
				st = st[:len(st)-1]
			}
		} else {
			st[i] = "_"
		}
	}
	s.stacks[hb] = st
	m := &s.mds[md]
	m.kreg, m.reg, m.online, m.foreign, m.est = kregNone, "", false, false, false
	for i := range s.slots {
		if coreSlots[i].md == md {
			s.slots[i].online = false
		}
	}
	m.rec = ""
	s.detach(md)
}

// detach removes every grant of the memdev from the users of a region. It
// keeps the memdev record for the grants left on the memdev, which belong to
// unfinished releases and to unfinished Prepares that hold no region.
func (s *coreState) detach(md int) {
	for i := range s.slots {
		if coreSlots[i].md != md {
			continue
		}
		s.slots[i].user = false
		if s.slots[i].grant != "" && s.slots[i].prep != state.PreparationStale {
			s.mds[md].rec = state.MemdevActive
		}
	}
}

// fsUsers tells whether the memdev has realised mode fs grants of this boot,
// or grants of unfinished Unprepares that its node mount lists (its Users).
// It also tells whether one of them writes.
func (s *coreState) fsUsers(md int) (users, writer bool) {
	for i, ss := range s.slots {
		sl := &coreSlots[i]
		if sl.md != md || sl.mode != state.ModeFS || ss.prep == state.PreparationStale {
			continue
		}
		if ss.grant == state.GrantRealised || ss.grant == state.GrantReleasing && ss.user {
			users, writer = true, writer || !sl.readOnly
		}
	}
	return users, writer
}

// mountAfter returns the memdev's node mount after a mode fs grant left it.
// The mount is unmounted when no grant uses it. It is remounted read-only
// when no listed writer remains. Otherwise it stays as it is.
func (s *coreState) mountAfter(md int) string {
	users, writer := s.fsUsers(md)
	switch mount := s.mds[md].mount; {
	case !users:
		return ""
	case !writer:
		return "ro"
	case mount == "":
		return "rw"
	default:
		return mount
	}
}

// blockUses tells whether a grant of the persistent memdev, other than the
// slot's, is a use that a block writer must not share the device with. Such
// a grant is a realised grant of a prepared claim of this boot, or of a
// claim whose Unprepare a cut stopped before its release. It is also a
// grant of an unfinished Unprepare that a node mount lists, or that has mode
// block.
func (s *coreState) blockUses(md, except int) bool {
	for i, ss := range s.slots {
		sl := &coreSlots[i]
		if i == except || sl.md != md || ss.prep == state.PreparationStale {
			continue
		}
		if ss.grant == state.GrantRealised && (ss.prep == state.PreparationPrepared || ss.prep == state.PreparationUnpreparing) ||
			ss.prep == state.PreparationUnpreparing && ss.grant == state.GrantReleasing && (ss.user || sl.mode == state.ModeBlock) {
			return true
		}
	}
	return false
}

// This is the release policy of design.md for the last grant of a memdev.
const (
	policyDestroy = "destroy"
	policyKeep    = "keep"
	// policyInOrder destroys a region on top of its stack, else keeps it
	// disabled.
	policyInOrder = "in order"
)

// unprepareDestroys returns the policy for the Unprepare of the memdev's
// last grant (the release policy, column Unprepare). Pool devices and local
// memdevs always destroy the region, and a hole is acceptable. A local
// shared memdev keeps its region while the memdev is configured shared. A
// local persistent memdev keeps its region idle while regions lie above it.
func unprepareDestroys(s *coreState, md int) string {
	d := &coreMemdevs[md]
	switch {
	case d.source == state.SourcePool, d.kind == state.KindLocal:
		return policyDestroy
	case d.kind.Shared():
		return policyKeep
	case s.regionsAbove(md):
		return policyKeep
	}
	return policyDestroy
}

// rollbackPolicy returns the policy for the rollback of a failed Prepare
// (the release policy, column rollback). Pool devices always destroy the
// region. Local memdevs destroy it in order.
func rollbackPolicy(md int) string {
	if coreMemdevs[md].source == state.SourcePool {
		return policyDestroy
	}
	return policyInOrder
}

// This is what a Prepare does with its memdev's region.
const (
	madeNone    = iota // the Prepare fails before the region
	madeCreated        // a new region
	madeEnabled        // a kept region enabled again
	madeUsed           // the region of other grants, or an idle kept one
)

// prepareRegion returns what the slot's Prepare does with its memdev's
// region (design.md, How a claim becomes memory). It also returns the error
// class of a Prepare that fails before that. A pool grant waits for its
// absent memdev, then fails. A FOREIGN region refuses the memdev. A decoder
// hole is a typed error.
func (s *coreState) prepareRegion(i int) (int, string) {
	md := coreSlots[i].md
	m := &s.mds[md]
	switch {
	case !m.plugged:
		return madeNone, "failed"
	case m.foreign:
		return madeNone, "refused"
	}
	switch m.kreg {
	case kregNone:
		if s.hasHole(coreMemdevs[md].hb) {
			return madeNone, "hole"
		}
		return madeCreated, ""
	case kregOff:
		return madeEnabled, ""
	}
	if m.reg == state.RegionKept {
		// A kept region left enabled: KEPT -> OWNED, set up again.
		return madeEnabled, ""
	}
	return madeUsed, ""
}

// prepareOutcome returns the state after the slot's claim is prepared
// without a fault (the Preparation, Grant and Region tables; design.md). It
// also returns what the Prepare did with the region. The model rolls back a
// failure (rollback).
func (s *coreState) prepareOutcome(i int) (*coreState, int) {
	w := s.leftoverReleased(i)
	w.err = ""
	sl := &coreSlots[i]
	md := sl.md
	m := &w.mds[md]
	made, class := w.prepareRegion(i)
	w.preparing(i)
	switch made {
	case madeNone:
		w.rollback(i, madeNone, class)
		return w, madeNone
	case madeCreated:
		w.push(md)
		m.kreg, m.reg = kregOn, state.RegionOwned
	case madeEnabled:
		// KEPT -> OWNED: the kept region is enabled and set up again.
		m.kreg, m.reg = kregOn, state.RegionOwned
	}
	m.rec = state.MemdevActive
	if sl.mode == state.ModeBlock && !sl.readOnly && w.blockUses(md, i) || w.nextToBlock(i) {
		// Mode block read-write needs the device alone on this node.
		w.rollback(i, made, "failed")
		return w, made
	}
	w.slots[i] = coreSlotState{prep: state.PreparationPrepared, grant: state.GrantRealised, user: true, named: true}
	m.est = true
	if sl.mode == state.ModeNUMA {
		m.online, w.slots[i].online = true, true
	}
	if sl.mode == state.ModeFS {
		// The grant joins the node mount as it is. A writer makes the mount
		// read-write. A new mount is also read-write while a writer of an
		// unfinished Unprepare uses it.
		_, writer := w.fsUsers(md)
		switch {
		case !sl.readOnly, m.mount == "" && writer:
			m.mount = "rw"
		case m.mount == "":
			m.mount = "ro"
		}
		if coreFront && w.unrestored(md) {
			// The Prepare mounts the node mount again for the unrestored
			// grants too (DA3).
			w.remountAll(md)
		}
	}
	return w, made
}

// leftoverReleased returns the state before the slot's Prepare journals. The
// Prepare first releases a RELEASING grant of the claim, left by a failed or
// cut release of a KEPT claim. It releases the grant as a rollback, as the
// rollback column of the release policy says.
func (s *coreState) leftoverReleased(i int) *coreState {
	w := s.clone()
	if w.slots[i].grant != state.GrantReleasing || w.slots[i].prep == state.PreparationStale {
		// The PREPARING commit drops a grant of another boot (the
		// Preparation table).
		return w
	}
	prep := w.slots[i].prep
	w.rollback(i, madeUsed, "")
	if w.slots[i].prep == "" {
		w.slots[i].prep = prep
	}
	return w
}

// preparing commits the slot's preparation as PREPARING, with its grant
// JOURNALED and its memdev ACTIVE. It drops the grant of another boot
// (Preparation PREPARED_STALE -> PREPARING).
func (w *coreState) preparing(i int) {
	md := coreSlots[i].md
	if w.slots[i].prep == "" {
		w.gens[i]++
	}
	w.slots[i] = coreSlotState{prep: state.PreparationPreparing, grant: state.GrantJournaled}
	w.mds[md].rec = state.MemdevActive
}

// rollback releases the grant of the slot's failed Prepare (Grant
// REALISING -> RELEASING -> NONE, or -> JOURNALED with the region KEPT) as
// the rollback column of the release policy says, when the grant was the
// region's last user. Then it ends the Prepare with the error class
// (Preparation PREPARING -> NONE or KEPT).
func (w *coreState) rollback(i, made int, class string) {
	md := coreSlots[i].md
	m := &w.mds[md]
	w.err = class
	w.slots[i] = coreSlotState{}
	if coreSlots[i].mode == state.ModeNUMA {
		w.offline(i)
	}
	if coreSlots[i].mode == state.ModeFS {
		m.mount = w.mountAfter(md)
	}
	if len(w.regionUsers(md)) > 0 {
		return
	}
	if made == madeNone || m.foreign || m.kreg == kregNone {
		w.dropIdle(md)
		return
	}
	if rollbackPolicy(md) == policyDestroy || !w.regionsAbove(md) {
		w.destroy(md)
		return
	}
	// The in-order release refused. The region stays disabled for the
	// claim.
	w.slots[i] = coreSlotState{prep: state.PreparationKept, grant: state.GrantJournaled, named: true}
	m.kreg, m.reg, m.rec, m.est = kregOff, state.RegionKept, state.MemdevActive, true
}

// numaCompanionSlot tells whether the slot's claims are mode numa
// companions.
func numaCompanionSlot(i int) bool {
	return coreSlots[i].lease && coreSlots[i].mode == state.ModeNUMA
}

// keptCompanion returns the states of a numa companion of a cut Prepare that
// a start keeps for kubelet (design.md, How a restart recovers; "stay KEPT":
// its preparation is PREPARING or KEPT). Its grant stays as the cut left it:
// journaled, realising, realised or releasing. A releasing grant comes from
// a cut rollback or release of the claim, which the recovery calls a cut
// Prepare. The grant is a user of its dax device or not yet, and its memory
// is online or not.
func (s *coreState) keptCompanion(i int) []*coreState {
	md := coreSlots[i].md
	regions := [][2]string{{s.mds[md].kreg, string(s.mds[md].reg)}}
	if s.mds[md].kreg == kregOff {
		// The Prepare enables again a region that a failed release left
		// disabled (KEPT -> OWNED) before its set-up (design.md, How a claim
		// becomes memory).
		regions = append(regions, [2]string{kregOn, string(state.RegionOwned)}, [2]string{kregOn, string(state.RegionKept)},
			[2]string{kregOff, string(state.RegionKept)})
	}
	var out []*coreState
	for _, prep := range []state.PreparationState{state.PreparationPreparing, state.PreparationKept} {
		for _, g := range []state.GrantState{state.GrantJournaled, state.GrantRealising, state.GrantRealised, state.GrantReleasing} {
			for _, user := range []bool{true, false} {
				for _, online := range []bool{true, false} {
					for _, reg := range regions {
						k := s.clone()
						k.slots[i] = coreSlotState{prep: prep, grant: g, user: user && s.mds[md].kreg != kregNone, online: online}
						k.offline(i)
						k.slots[i].online = online
						m := &k.mds[md]
						m.online = m.online || online
						m.kreg, m.reg = reg[0], state.RegionState(reg[1])
						out = append(out, k)
					}
				}
			}
		}
	}
	return out
}

// othersOnline tells whether a grant of the slot's memdev, other than the
// slot's own grant, has its memory online.
func (s *coreState) othersOnline(i int) bool {
	for j := range s.slots {
		if j != i && coreSlots[j].md == coreSlots[i].md && s.slots[j].online {
			return true
		}
	}
	return false
}

// offline takes the memory of the slot's grant offline. The memdev's memory
// stays online while another grant of the memdev has its memory online.
func (w *coreState) offline(i int) {
	md := coreSlots[i].md
	w.slots[i].online = false
	w.mds[md].online = false
	for j := range w.slots {
		if coreSlots[j].md == md && w.slots[j].online {
			w.mds[md].online = true
		}
	}
}

// dropIdle removes the record of a memdev without grants. When the memdev
// has no region of ours either, nothing is left. Otherwise the memdev is
// IDLE_KEPT.
func (w *coreState) dropIdle(md int) {
	m := &w.mds[md]
	switch {
	case len(w.usersOf(md)) > 0:
	case m.kreg == kregNone || m.foreign:
		m.rec = ""
	default:
		m.rec = state.MemdevIdleKept
	}
}

// next returns a state after the action for the planner. It is the first
// alternative of the prediction, and for a cut it is the uncut request.
func (s *coreState) next(ca *coreAction) *coreState {
	if s.arm > 0 && ca.isRequest() && coreArms[s.arm-1].cut != "" {
		var w *coreState
		if ca.verb == "prepare" {
			w, _ = s.prepareOutcome(ca.slot)
		} else {
			w = s.unprepareOutcome(ca.slot)
		}
		w.arm = 0
		return w
	}
	return s.alternatives(ca)[0]
}

// predict returns the alternative states after the action, each once, the
// most likely first.
func (s *coreState) predict(ca *coreAction) []*coreState {
	return dedup(s.alternatives(ca))
}

// alternatives returns the alternative states after the action, the most
// likely first.
func (s *coreState) alternatives(ca *coreAction) []*coreState {
	var out []*coreState
	switch ca.verb {
	case "prepare":
		out = s.predictPrepare(ca.slot)
	case "unprepare":
		out = s.predictUnprepare(ca.slot)
	case "arm":
		w := s.clone()
		w.arm = ca.arm
		out = []*coreState{w}
	case "restart":
		w := s.clone()
		w.arm = 0
		out = w.restarted()
	case "reboot":
		w := s.clone()
		w.arm = 0
		w.rebooted()
		out = w.restarted()
	case "foreign":
		w := s.clone()
		w.push(ca.md)
		w.mds[ca.md].kreg, w.mds[ca.md].foreign = kregOn, true
		out = []*coreState{w}
	case "unforeign":
		w := s.clone()
		w.destroy(ca.md)
		out = []*coreState{w}
	case "plug", "unplug":
		w := s.clone()
		w.mds[ca.md].plugged = ca.verb == "plug"
		out = []*coreState{w}
	case "lose":
		out = s.lost(ca.md)
	}
	return out
}

// dedup returns the states without the ones whose observable parts equal
// those of an earlier state.
func dedup(states []*coreState) []*coreState {
	seen := map[string]bool{}
	out := states[:0:0]
	for _, w := range states {
		if k := w.observable(); !seen[k] {
			seen[k] = true
			out = append(out, w)
		}
	}
	return out
}

// predictPrepare returns the states after the slot's Prepare, with the
// armed fault or cut.
func (s *coreState) predictPrepare(i int) []*coreState {
	if isPrepared(s.slots[i].prep) {
		return s.preparedAgain(i)
	}
	var arm *coreArm
	if s.arm > 0 {
		arm = &coreArms[s.arm-1]
	}
	w, made := s.prepareOutcome(i)
	w.arm = 0
	switch {
	case arm == nil:
		md := coreSlots[i].md
		if m := &s.mds[md]; m.rec == state.MemdevIdleKept && coreMemdevs[md].kind.Persistent() &&
			!s.regionsAbove(md) {
			// The keep reason of an idle persistent region is gone, so the
			// next Prepare destroys the region first (the idle row of the
			// release policy, Memdev IDLE_KEPT -> NONE).
			d := s.clone()
			d.destroy(md)
			anew, _ := d.prepareOutcome(i)
			anew.arm = 0
			return []*coreState{anew}
		}
		return []*coreState{w}
	case arm.fail == "create-region":
		f := s.leftoverReleased(i)
		f.arm, f.err = 0, ""
		f.preparing(i)
		f.rollback(i, madeNone, "failed")
		return []*coreState{f}
	case arm.fail == "online":
		f := s.clone()
		f.arm = 0
		f, _ = f.prepareOutcome(i)
		f.rollback(i, made, "failed")
		if f.slots[i].prep != state.PreparationKept {
			return []*coreState{f}
		}
		// Kept in order: the region is disabled (the release policy), or
		// stays as it was when the regions above were there before.
		on := f.clone()
		on.mds[coreSlots[i].md].kreg = kregOn
		return []*coreState{f, on}
	}
	// A cut: the process stopped at a commit or a command of the Prepare,
	// or of its rollback, and started again at once.
	cuts := s.cutPrepare(i, arm, w, made)
	if arm.cut == "commit" {
		cuts = append(cuts, w)
		cuts = append(cuts, w.cutLast()...)
	}
	return cuts
}

// preparedAgain returns the states after a new Prepare from kubelet for the
// slot's prepared claim (Preparation). PREPARED and UNPREPARING stay, and the
// Prepare returns the result, or it fails if the Unprepare has begun to
// release the grant. PREPARED_UNRESTORED -> PREPARED, and the Prepare mounts
// its node mount again for every grant that lists it (remountAll).
func (s *coreState) preparedAgain(i int) []*coreState {
	w := s.clone()
	w.arm, w.err = 0, ""
	if s.slots[i].prep == state.PreparationUnpreparing && s.slots[i].grant != state.GrantRealised {
		w.err = "failed"
		return []*coreState{w}
	}
	if s.slots[i].prep == state.PreparationUnrestored {
		w.remountAll(coreSlots[i].md)
	}
	return []*coreState{w}
}

// remountAll mounts the memdev's node mount again for its unrestored grants
// (one node mount, one state, DA3). Every REALISED_UNRESTORED grant of this
// boot becomes REALISED, and a PREPARED_UNRESTORED preparation becomes
// PREPARED. An UNPREPARING preparation stays UNPREPARING.
func (w *coreState) remountAll(md int) {
	for i := range w.slots {
		if ss := &w.slots[i]; coreSlots[i].md == md && ss.prep != state.PreparationStale && ss.grant == state.GrantUnrestored {
			ss.grant = state.GrantRealised
			if ss.prep == state.PreparationUnrestored {
				ss.prep = state.PreparationPrepared
			}
		}
	}
	w.remount(md)
}

// remount mounts the memdev's node mount for its realised mode fs grants.
// The mount is read-write when a writer is among the grants, else read-only.
func (w *coreState) remount(md int) {
	switch users, writer := w.fsUsers(md); {
	case writer:
		w.mds[md].mount = "rw"
	case users:
		w.mds[md].mount = "ro"
	}
}

// lost returns the states after a start at which the persistent memdev's
// node mount was gone and could not be mounted again. Its claims, all
// prepared and of mode fs, become PREPARED_UNRESTORED. Their grants become
// REALISED_UNRESTORED, without CDI devices (the Preparation and Grant
// tables; the restore of a start).
func (s *coreState) lost(md int) []*coreState {
	w := s.clone()
	w.arm = 0
	alts := w.restarted()
	for _, a := range alts {
		for i := range a.slots {
			if coreSlots[i].md == md && a.slots[i].prep == state.PreparationPrepared {
				a.slots[i].prep, a.slots[i].grant = state.PreparationUnrestored, state.GrantUnrestored
			}
		}
		a.mds[md].mount = ""
	}
	return alts
}

// cutPrepare returns the states after a cut of the slot's Prepare and the
// start after it. The cut came before the region (the grant journaled) or
// after the engine made the region (the grant realising or realised, the
// region set up or not yet). A cut right after cxl create-region ends like a
// cut before the region, because the start destroys the new region
// (design.md). A numa companion is the exception: the start keeps its grant
// and its region. w is the state of the uncut Prepare, and made is what the
// Prepare did with the region.
func (s *coreState) cutPrepare(i int, arm *coreArm, w *coreState, made int) []*coreState {
	var mids []*coreState
	if coreFront && arm.cut == "commit" {
		// The cut came after the front-end's PREPARING commit and before
		// the engine journals. That commit drops a grant of another boot
		// (design.md).
		mid := s.clone()
		mid.arm, mid.err = 0, "cut"
		ss := &mid.slots[i]
		if ss.prep == "" {
			mid.gens[i]++
		}
		if ss.prep == state.PreparationStale {
			ss.grant, ss.user = "", false
		}
		ss.prep = state.PreparationPreparing
		mids = append(mids, mid)
	}
	if s.slots[i].grant == state.GrantReleasing && s.slots[i].prep != state.PreparationStale {
		// The cut came after the release of the claim's leftover and
		// before the journal.
		l := s.leftoverReleased(i)
		l.arm, l.err = 0, "cut"
		l.slots[i] = coreSlotState{prep: state.PreparationPreparing}
		mids = append(mids, l)
	}
	// The cut came before the region, or right after cxl create-region.
	mid := s.leftoverReleased(i)
	mid.arm, mid.err = 0, "cut"
	mid.preparing(i)
	mids = append(mids, mid)
	if !s.mds[coreSlots[i].md].plugged {
		// The cut came in the rollback after the wait for the memdev.
		r := mid.clone()
		r.slots[i].grant = state.GrantReleasing
		mids = append(mids, r)
	}
	if m := &s.mds[coreSlots[i].md]; m.reg == state.RegionOwned && m.kreg == kregOff {
		// The Prepare records a region that a failed release left
		// disabled as KEPT before it enables the region again (the
		// Region table).
		k := mid.clone()
		k.mds[coreSlots[i].md].reg = state.RegionKept
		k.mds[coreSlots[i].md].est = true
		mids = append(mids, k)
	}
	if w.err != "" {
		// The cut came at the last commit of the rollback.
		r := w.clone()
		r.err = "cut"
		r.slots[i] = coreSlotState{prep: state.PreparationPreparing}
		mids = append(mids, r)
	}
	if (arm.cut == "commit" || arm.cut == "after" && numaCompanionSlot(i)) && w.err == "" {
		mid := w.clone()
		mid.err = "cut"
		mid.slots[i] = coreSlotState{prep: state.PreparationPreparing, grant: state.GrantRealised, user: true,
			online: w.slots[i].online}
		mids = append(mids, mid)
		// The cut came before the set-up of a region that the Prepare made
		// or enabled again. The region is not established. A shared region
		// in use is set up again with its zeroing.
		md := coreSlots[i].md
		if made != madeUsed || coreMemdevs[md].kind.Shared() && coreMemdevs[md].source == state.SourceLocal {
			n := mid.clone()
			n.mds[md].est = false
			mids = append(mids, n)
		}
	}
	var out []*coreState
	for _, mid := range mids {
		out = append(out, mid.restarted()...)
	}
	return out
}

// predictUnprepare returns the states after the slot's Unprepare, with the
// armed fault or cut.
func (s *coreState) predictUnprepare(i int) []*coreState {
	var arm *coreArm
	if s.arm > 0 {
		arm = &coreArms[s.arm-1]
	}
	ws := []*coreState{s.unprepareOutcome(i)}
	for _, x := range ws {
		x.arm = 0
	}
	switch {
	case arm == nil:
		return ws
	case arm.fail != "":
		return []*coreState{s.failedRelease(i, arm.fail)}
	}
	cuts := s.cutUnprepare(i, arm, ws)
	if arm.cut == "commit" {
		cuts = append(cuts, ws...)
		for _, w := range ws {
			cuts = append(cuts, w.cutLast()...)
		}
	}
	return cuts
}

// unprepareOutcome returns the state after the slot's claim is unprepared
// without a fault (Preparation -> NONE; Grant -> NONE; design.md: a release,
// with the region as the Unprepare column of the release policy says).
func (s *coreState) unprepareOutcome(i int) *coreState {
	w := s.clone()
	w.err = ""
	sl := &coreSlots[i]
	md := sl.md
	m := &w.mds[md]
	ss := w.slots[i]
	w.slots[i] = coreSlotState{}
	if ss.grant == "" || ss.prep == state.PreparationStale {
		// A stale grant has nothing of this boot (a serial-level release).
		return w
	}
	if sl.mode == state.ModeNUMA {
		w.offline(i)
	}
	if sl.mode == state.ModeFS {
		m.mount = w.mountAfter(md)
	}
	if len(w.regionUsers(md)) > 0 || m.foreign {
		return w
	}
	if m.kreg == kregNone {
		w.dropIdle(md)
		return w
	}
	if unprepareDestroys(s, md) == policyDestroy {
		w.destroy(md)
		return w
	}
	m.rec = state.MemdevIdleKept
	if len(w.usersOf(md)) > 0 {
		m.rec = state.MemdevActive
	}
	if m.kreg == kregOff {
		// Region OWNED -> KEPT: the region stays disabled.
		m.reg = state.RegionKept
	}
	return w
}

// failedRelease returns the state after an Unprepare of the slot whose
// release failed at the kernel action fail (Grant RELEASING -> RELEASING,
// Preparation UNPREPARING -> UNPREPARING). The records stay in their last
// committed state, and kubelet gets an error. The failure comes before the
// region, so the mounts are unmounted and the memory is offline (design.md,
// How memory is released).
func (s *coreState) failedRelease(i int, fail string) *coreState {
	w := s.clone()
	w.arm, w.err = 0, "failed"
	sl := &coreSlots[i]
	m := &w.mds[sl.md]
	ss := &w.slots[i]
	ss.prep = unpreparedState(ss.prep)
	ss.grant = state.GrantReleasing
	if fail == "offline" {
		return w
	}
	// The engine deletes a part's own dax device and unmounts a node
	// mount. The Whole device of a region lists every grant of the memdev
	// until the region goes (design.md, The objects).
	d := &coreMemdevs[sl.md]
	if sl.mode == state.ModeFS || d.kind == state.KindLocal {
		ss.user = false
	}
	if sl.mode == state.ModeNUMA {
		w.offline(i)
	}
	if sl.mode == state.ModeFS {
		m.mount = w.mountAfter(sl.md)
	}
	if fail == "destroy-region" {
		m.kreg = kregOff
	}
	return w
}

// cutUnprepare returns the states after a cut of the slot's Unprepare and
// the start after it. ws are the states of the uncut Unprepare. The
// preparation stays (UNPREPARING for a prepared one). Its grant is RELEASING
// or released. The kernel objects are in any state between the state before
// the release and the state after it. The start finishes nothing of an
// UNPREPARING preparation (design.md, How a restart recovers).
func (s *coreState) cutUnprepare(i int, arm *coreArm, ws []*coreState) []*coreState {
	sl := &coreSlots[i]
	md := sl.md
	w := ws[0]
	before, after := s.mds[md], w.mds[md]
	prep := unpreparedState(s.slots[i].prep)
	// The engine removes the grant after it releases the region (Grant
	// RELEASING -> NONE). A cut after that leaves the kernel as the release
	// does.
	var out []*coreState
	if coreFront && arm.cut == "commit" && isPrepared(s.slots[i].prep) {
		// The cut came after the front-end's UNPREPARING commit, which an
		// UNPREPARING claim does not have, and before the release.
		mid := s.clone()
		mid.arm, mid.err = 0, "cut"
		mid.slots[i].prep = prep
		out = append(out, mid.restarted()...)
	}
	for _, x := range ws {
		if arm.cmd == "destroy-region" {
			break
		}
		done := x.clone()
		done.arm, done.err = 0, "cut"
		done.slots[i] = coreSlotState{prep: prep}
		out = append(out, done.restarted()...)
	}
	if s.slots[i].grant == "" {
		return out
	}
	kregs := uniq(before.kreg, after.kreg)
	if before.kreg == kregOn && after.kreg == kregNone {
		// The region is first disabled, then destroyed.
		kregs = append(kregs, kregOff)
	}
	stacks := [][2][]string{s.stacks, w.stacks}
	switch {
	case arm.cmd == "destroy-region" && arm.cut == "before":
		kregs, stacks = []string{kregOff}, stacks[:1]
	case arm.cmd == "destroy-region":
		kregs, stacks = []string{kregNone}, stacks[1:]
	}
	for _, kreg := range kregs {
		for _, st := range stacks {
			for _, online := range uniq(before.online, after.online) {
				for _, mount := range uniq(before.mount, after.mount) {
					users := uniq(s.slots[i].user, false)
					if sl.mode == state.ModeBlock {
						users = []bool{s.slots[i].user}
					}
					for _, user := range users {
						mid := s.clone()
						mid.arm, mid.err = 0, "cut"
						mid.slots[i] = coreSlotState{prep: prep, grant: state.GrantReleasing, user: user && kreg != kregNone}
						if sl.mode == state.ModeNUMA {
							// The grant's memory stays as the cut left it. The
							// state does not tell it while another grant's memory
							// is online.
							mid.slots[i].online = online
							if s.othersOnline(i) {
								mid.slots[i].online = s.slots[i].online
							}
						}
						for h := range st {
							mid.stacks[h] = slices.Clone(st[h])
						}
						mm := &mid.mds[md]
						mm.kreg, mm.online, mm.mount = kreg, online, mount
						for _, reg := range uniq(before.reg, after.reg) {
							if reg == "" && kreg != kregNone {
								continue
							}
							r := mid.clone()
							r.mds[md].reg = reg
							out = append(out, r.restarted()...)
						}
					}
				}
			}
		}
	}
	return out
}

// cutLast returns the states after a cut at the last commit of a request
// whose outcome is the state, and the start after it. The front-end's last
// commit (PREPARED, KEPT or the record removed) is a store commit. The
// function returns none for the tests' own front-end, because the cuts do
// not stop its commits.
func (s *coreState) cutLast() []*coreState {
	if !coreFront {
		return nil
	}
	c := s.clone()
	c.err = "cut"
	return c.restarted()
}

// uniq returns the values without duplicates.
func uniq[T comparable](vals ...T) []T {
	var out []T
	for _, v := range vals {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// rebooted changes the state as a reboot does (design.md, How a restart
// recovers). The kernel has no region, memory or mount of the old boot. The
// preparations of the old boot become PREPARED_STALE, and their grants stay
// with Got cleared. The memdev and region records of the old boot are
// dropped.
func (w *coreState) rebooted() {
	for i := range w.slots {
		if w.slots[i].prep != "" {
			w.slots[i].prep = state.PreparationStale
		}
		w.slots[i].online = false
	}
	for i := range w.mds {
		w.mds[i] = coreMemdevState{plugged: w.mds[i].plugged}
	}
	w.stacks = [2][]string{}
}

// restarted returns the states after a start of the process (design.md, How
// a restart recovers, in its order; the tables of states.md on recover).
// Memdevs absent at load are GONE (the Memdev table). The start forgets a
// region of ours that is recorded but gone. It releases the grants of cut
// Prepares (PREPARING) and the kept grants of KEPT claims as the recovery
// column of the release policy says (releaseKept, releaseCut). It sweeps the
// node mounts that no realised grant of a prepared claim and no grant of an
// unfinished release lists. An idle persistent region with nothing above it
// goes (Memdev IDLE_KEPT -> NONE).
func (w *coreState) restarted() []*coreState {
	w.arm = 0
	for i := range w.slots {
		if w.slots[i].prep == state.PreparationKept && w.slots[i].grant == "" {
			// An Unprepare cut after it released the kept grant: nothing
			// is kept for the claim (Preparation KEPT -> NONE on recover).
			w.slots[i] = coreSlotState{}
		}
	}
	for md := range w.mds {
		m := &w.mds[md]
		if m.kreg == kregNone {
			// A region of ours is recorded but gone. The start clears the
			// record and keeps the grants for kubelet.
			m.reg, m.est = "", false
			rec := m.rec
			w.detach(md)
			m.rec = rec
		}
		// Memdev any -> GONE: the memdev is ABSENT at load, and its grants
		// stay for kubelet's Unprepare. GONE -> ACTIVE: the memdev is
		// present again.
		switch {
		case !m.plugged && m.rec != "":
			m.rec = state.MemdevGone
		case m.plugged && m.rec == state.MemdevGone:
			m.rec = state.MemdevActive
		}
	}
	if coreFront {
		// The start mounts again the node mounts of unrestored claims
		// (Preparation PREPARED_UNRESTORED -> PREPARED on recover).
		for md := range w.mds {
			for i := range w.slots {
				if coreSlots[i].md == md && w.slots[i].prep == state.PreparationUnrestored {
					w.remountAll(md)
				}
			}
		}
	}
	alts := w.releaseKept()
	for i, ss := range w.slots {
		if ss.prep != state.PreparationPreparing || ss.grant == "" || !w.mds[coreSlots[i].md].plugged {
			continue
		}
		var next []*coreState
		for _, a := range alts {
			if numaCompanionSlot(i) {
				next = append(next, a.keptCompanion(i)...)
				continue
			}
			next = append(next, a.releaseCut(i)...)
		}
		alts = next
	}
	out := alts
	for _, a := range out {
		for md := range a.mds {
			m := &a.mds[md]
			if coreMemdevs[md].kind.Persistent() {
				if users, _ := a.fsUsers(md); !users {
					m.mount = ""
				}
			}
			if m.rec == state.MemdevIdleKept && coreMemdevs[md].kind.Persistent() && !a.regionsAbove(md) &&
				len(a.usersOf(md)) == 0 {
				a.destroy(md)
			}
		}
	}
	return out
}

// releaseKept returns the states after the start released the KEPT claims
// as it releases the grants of cut Prepares (design.md, How a restart
// recovers; KEPT -> NONE on recover). A KEPT claim is released when another
// grant holds its region or a cut Prepare's grant is on its memdev, because
// the claim is then not the region's last holder. The KEPT claims that hold
// the region alone follow the recovery column of the release policy. In
// order (pool, local), the region stays for these claims while newer regions
// lie above it, and the engine destroys it when it is on top. On a local
// shared or persistent memdev, the engine releases the claims and keeps the
// region idle (a persistent region while regions lie above it) or destroys
// it.
func (w *coreState) releaseKept() []*coreState {
	alts := []*coreState{w}
	for md := range w.mds {
		var kept []int
		for i, ss := range w.slots {
			if coreSlots[i].md == md && ss.prep == state.PreparationKept && ss.grant == state.GrantJournaled && w.mds[md].plugged &&
				!numaCompanionSlot(i) {
				// (The start keeps numa companions for kubelet.)
				kept = append(kept, i)
			}
		}
		if len(kept) == 0 {
			continue
		}
		var next []*coreState
		for _, a := range alts {
			next = append(next, a.releaseKeptOf(md, kept)...)
		}
		alts = next
	}
	return alts
}

// releaseKeptOf returns the states after the start released the memdev's
// KEPT claims (releaseKept). When no other claim holds the region, the
// policy decides for all of them together. Next to a cut Prepare's grant the
// start releases them, or releases them with it as cut grants by the
// recovery column of the policy (releaseCut).
func (w *coreState) releaseKeptOf(md int, kept []int) []*coreState {
	others := false
	for _, i := range w.regionUsers(md) {
		if !slices.Contains(kept, i) && w.slots[i].prep != state.PreparationPreparing {
			others = true
		}
	}
	if others || w.hasCut(md) {
		r := w.clone()
		for _, i := range kept {
			r.slots[i] = coreSlotState{}
		}
		if d := &coreMemdevs[md]; !others && (d.source == state.SourcePool || d.kind == state.KindLocal) {
			return []*coreState{r, w.clone()}
		}
		return []*coreState{r}
	}
	r := w.clone()
	m, d := &r.mds[md], &coreMemdevs[md]
	idle := d.source == state.SourceLocal && d.kind != state.KindLocal
	if !idle && r.regionsAbove(md) {
		// The region stays KEPT for all of its claims, to be set up again,
		// also when another claim has set it up meanwhile.
		if m.reg == state.RegionOwned {
			m.reg = state.RegionKept
		}
		return []*coreState{r}
	}
	for _, i := range kept {
		r.slots[i] = coreSlotState{}
	}
	if idle && (d.kind.Shared() || r.regionsAbove(md)) {
		m.rec = state.MemdevIdleKept
	} else {
		r.destroy(md)
	}
	return []*coreState{r}
}

// hasCut tells whether a cut Prepare (PREPARING) has a grant on the memdev.
func (w *coreState) hasCut(md int) bool {
	for i, ss := range w.slots {
		if coreSlots[i].md == md && ss.prep == state.PreparationPreparing && ss.grant != "" {
			return true
		}
	}
	return false
}

// releaseCut returns the states after the recovery released the grant of the
// slot's cut Prepare (design.md, How a restart recovers) as the recovery
// column of the release policy says (its matrix). Pool devices and local
// memdevs release in order. An established local shared region is kept idle.
// An established local persistent region is released in order and idle. A new
// local region, not established, is released in order. A region kept in order
// is KEPT for the claim, the preparation is KEPT, and the region is disabled
// or stays as it was. A region kept idle stays as it is for the memdev, and
// the claim stays PREPARING.
func (w *coreState) releaseCut(i int) []*coreState {
	md := coreSlots[i].md
	r := w.clone()
	m := &r.mds[md]
	r.slots[i] = coreSlotState{prep: state.PreparationPreparing}
	if coreSlots[i].mode == state.ModeNUMA {
		r.offline(i)
	}
	if coreSlots[i].mode == state.ModeFS {
		m.mount = r.mountAfter(md)
	}
	// The KEPT claims of the memdev that the start did not release go
	// with the cut grant as cut grants (releaseKeptOf).
	var keptToo []int
	for o, ss := range r.slots {
		if coreSlots[o].md == md && ss.prep == state.PreparationKept && ss.grant == state.GrantJournaled &&
			!numaCompanionSlot(o) {
			keptToo = append(keptToo, o)
		}
	}
	if len(r.regionUsers(md, keptToo...)) > 0 {
		return []*coreState{r}
	}
	if m.kreg == kregNone || m.foreign {
		r.dropIdle(md)
		return []*coreState{r}
	}
	d := &coreMemdevs[md]
	idle := d.source == state.SourceLocal && d.kind != state.KindLocal && m.est
	if !r.regionsAbove(md) {
		for _, o := range keptToo {
			r.slots[o] = coreSlotState{}
		}
	}
	switch {
	case idle && d.kind.Persistent() && !r.regionsAbove(md):
		r.destroy(md)
		return []*coreState{r}
	case idle:
		m.rec = state.MemdevIdleKept
		if len(r.usersOf(md)) > 0 {
			m.rec = state.MemdevActive
		}
		if m.kreg == kregOff {
			m.reg = state.RegionKept
		}
		return []*coreState{r}
	case !r.regionsAbove(md):
		r.destroy(md)
		return []*coreState{r}
	}
	var out []*coreState
	for _, kreg := range uniq(kregOff, m.kreg) {
		k := r.clone()
		k.slots[i] = coreSlotState{prep: state.PreparationKept, grant: state.GrantJournaled, named: true}
		km := &k.mds[md]
		km.kreg, km.reg, km.rec, km.est = kreg, state.RegionKept, state.MemdevActive, true
		out = append(out, k)
	}
	return out
}
