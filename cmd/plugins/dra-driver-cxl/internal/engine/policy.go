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
	"slices"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
)

// Release is the event that releases the region of a memdev when its last
// grant goes. It is a column of the release policy.
type Release string

const (
	// ReleaseUnprepare is the Unprepare of the memdev's last grant.
	ReleaseUnprepare Release = "unprepare"
	// ReleaseRollback is the rollback of a failed Prepare.
	ReleaseRollback Release = "rollback"
	// ReleaseRecovery is the release, at the start, of a Prepare that a
	// process stop cut.
	ReleaseRecovery Release = "recovery"
	// ReleaseIdle is the release of a driver region that no grant and no
	// cut Prepare holds. It happens at the start, at the next Prepare of
	// the memdev, or when the stale lease binds that held the region are
	// gone.
	ReleaseIdle Release = "idle"
)

// Kind is the way that the grants of a memdev use it. It is a row of the
// release policy.
type Kind string

const (
	// KindLocal is a local memdev whose grants have slices of it. It is
	// also a memdev that the grants use shared but that is no longer
	// configured shared, when its region is new.
	KindLocal Kind = "local"
	// KindLocalShared is a local memdev that is configured shared and has
	// an established region: set up and zeroed, or kept by an earlier
	// release.
	KindLocalShared Kind = "local shared"
	// KindLocalSharedNew is a local memdev that is configured shared and
	// has a region that a Prepare made but did not set up or zero, because
	// the Prepare failed or was cut.
	KindLocalSharedNew Kind = "local shared, new region"
	// KindLocalSharedUnlisted is a local memdev that the grants use shared
	// but that is no longer configured shared (not in sharedMemdevs). Its
	// region is established.
	KindLocalSharedUnlisted Kind = "local shared, not in sharedMemdevs"
	// KindLocalPersistent is a local memdev of persistent memory with an
	// established region: set up, or kept by an earlier release.
	KindLocalPersistent Kind = "local persistent"
	// KindLocalPersistentNew is a local memdev of persistent memory with a
	// region that a Prepare made but did not set up, because the Prepare
	// failed or was cut.
	KindLocalPersistentNew Kind = "local persistent, new region"
	// KindPool is a pool device with one grant.
	KindPool Kind = "pool"
	// KindPoolShared is a pool device that several grants share.
	KindPoolShared Kind = "pool shared"
	// KindPoolPersistent is a pool device of persistent memory.
	KindPoolPersistent Kind = "pool persistent"
)

// Decision tells what the release does with the region of a memdev, and
// for whom a region that stays is kept.
type Decision string

const (
	// Destroy releases the region, even below a newer region of another
	// memdev. This leaves a hole in the decoders of a port.
	Destroy Decision = "destroy"
	// InOrder releases the region unless a newer region of another memdev
	// lies above it in the decoders of a port, before or after the
	// disable. Then the region stays, and it is disabled if the newer
	// region came during the release. A region that stays is kept for the
	// claim at a rollback or a recovery (KEPT), and for the idle memdev at
	// an Unprepare or an idle release.
	InOrder Decision = "in order"
	// InOrderIdle releases the region in order. A region that stays is
	// kept for the idle memdev, also at a rollback or a recovery.
	InOrderIdle Decision = "in order, kept idle"
	// Keep leaves the region as it is. The region is kept for the claim at
	// a rollback or a recovery (KEPT), and for the idle memdev at an
	// Unprepare or an idle release.
	Keep Decision = "keep"
	// KeepIdle leaves the region as it is for the idle memdev, also at a
	// rollback or a recovery.
	KeepIdle Decision = "keep idle"
)

// forClaim tells whether a region that the decision keeps at the release is
// kept for the released grant's claim (KEPT) and not for the idle memdev.
func (d Decision) forClaim(release Release) bool {
	return (d == InOrder || d == Keep) && (release == ReleaseRollback || release == ReleaseRecovery)
}

// inOrder tells whether the decision releases the region in order.
func (d Decision) inOrder() bool {
	return d == InOrder || d == InOrderIdle
}

// keeps tells whether the decision leaves the region as it is.
func (d Decision) keeps() bool {
	return d == Keep || d == KeepIdle
}

// PolicyRow is a row of the release policy. It has the decision for each
// release of the last grant of a memdev of a kind.
type PolicyRow struct {
	Kind                Kind
	Unprepare, Rollback Decision
	Recovery            Decision
	RecoveryAbove       Decision // with regions of other memdevs above the region
	Idle                Decision
}

// PolicyRows are the release policy, in the order of the documentation.
// The policy releases an unshared local memdev in the order that the user
// chose, and it allows a hole. It keeps a shared memdev while it is
// configured shared, and zeroes it once. It keeps a persistent memdev idle
// while regions of other memdevs lie above it. It destroys a pool region
// unless a recovery finds regions above it.
var PolicyRows = []PolicyRow{
	// kind, unprepare, rollback, recovery, recovery above, idle
	{KindLocal, Destroy, InOrder, InOrder, InOrder, Destroy},
	{KindLocalShared, KeepIdle, KeepIdle, KeepIdle, KeepIdle, KeepIdle},
	{KindLocalSharedNew, KeepIdle, InOrder, InOrder, InOrder, KeepIdle},
	{KindLocalSharedUnlisted, Destroy, InOrder, Destroy, Destroy, Destroy},
	{KindLocalPersistent, InOrderIdle, InOrder, InOrderIdle, InOrderIdle, InOrderIdle},
	{KindLocalPersistentNew, InOrderIdle, InOrder, InOrder, InOrder, InOrderIdle},
	// A kept pool region would block the hot-remove of the device. A
	// recovery keeps a pool region below regions of other memdevs for its
	// claim.
	{KindPool, Destroy, Destroy, Destroy, Keep, Destroy},
	{KindPoolShared, Destroy, Destroy, Destroy, Keep, Destroy},
	{KindPoolPersistent, Destroy, Destroy, Destroy, Keep, Destroy},
}

// PolicyReleases are the columns of the release policy, in the order of the
// documentation.
var PolicyReleases = []Release{ReleaseUnprepare, ReleaseRollback, ReleaseRecovery, ReleaseIdle}

// Decision returns the row's decision for the release. The flag above
// tells whether regions of other memdevs lie above the region.
func (p PolicyRow) Decision(release Release, above bool) Decision {
	switch release {
	case ReleaseUnprepare:
		return p.Unprepare
	case ReleaseRollback:
		return p.Rollback
	case ReleaseRecovery:
		if above {
			return p.RecoveryAbove
		}
		return p.Recovery
	case ReleaseIdle:
		return p.Idle
	}
	return Keep
}

// Policy returns what happens to the region of a memdev of a kind when its
// last grant goes by release. The list regionsAbove has the regions of
// other memdevs that lie above the region now. Policy returns Keep for a
// kind that it does not know.
func Policy(release Release, kind Kind, regionsAbove []string) Decision {
	i := slices.IndexFunc(PolicyRows, func(p PolicyRow) bool { return p.Kind == kind })
	if i < 0 {
		return Keep
	}
	return PolicyRows[i].Decision(release, len(regionsAbove) > 0)
}

// kindOf returns the release policy row of a memdev of the source whose
// grants ask as asked. The flag shared tells whether a local memdev is
// configured shared now. The flag established tells whether its region is
// set up (and zeroed, for a shared memdev) or kept by an earlier release.
func kindOf(asked state.Asked, shared, established bool) Kind {
	switch k := asked.Kind; {
	case k == state.KindPoolPersistent:
		return KindPoolPersistent
	case k == state.KindPoolShared:
		return KindPoolShared
	case k == state.KindPool:
		return KindPool
	case k == state.KindLocalPersistent && established:
		return KindLocalPersistent
	case k == state.KindLocalPersistent:
		return KindLocalPersistentNew
	case k == state.KindLocalShared && shared && established:
		return KindLocalShared
	case k == state.KindLocalShared && shared:
		return KindLocalSharedNew
	case k == state.KindLocalShared && established:
		return KindLocalSharedUnlisted
	}
	return KindLocal
}

// kindOf returns the release policy row of the memdev of the grant g. It
// takes the shared flag from the configuration (Options.Shared) and tells
// whether the region is established or new.
func (e *Engine) kindOf(g *state.Grant) Kind {
	return kindOf(g.Asked, e.configuredShared(g.Serial), established(e.records(), g.Serial, g.Asked.Kind.Persistent()))
}

// idleKind returns the release policy row of the memdev m that has no
// grants. The row follows the memdev's source and facts, the flag shared
// and whether the region is established or new.
func (e *Engine) idleKind(m *state.Memdev, shared bool) Kind {
	asked := state.Asked{Source: m.Source, Kind: state.KindOf(m.Source, m.Facts.Shared, m.Facts.Persistent)}
	return kindOf(asked, shared, established(e.records(), m.Serial, m.Facts.Persistent))
}

// configuredShared tells whether the local memdev with the serial is
// configured shared (Options.Shared).
func (e *Engine) configuredShared(serial state.Serial) bool {
	return e.opts.Shared != nil && e.opts.Shared(serial)
}

// established tells whether our region of the memdev with the serial is set
// up or kept by an earlier release. For a persistent memdev it checks the
// pmem region. A ram region must also be zeroed. A region that a Prepare
// made but did not finish setting up is not established.
func established(r *state.Records, serial state.Serial, persistent bool) bool {
	if persistent {
		reg := ownRegion(r, serial, state.RegionPmem)
		return reg != nil && (reg.State == state.RegionKept || reg.SetUp)
	}
	reg := ownRegion(r, serial, state.RegionRAM)
	return reg != nil && (reg.State == state.RegionKept || (reg.SetUp && reg.Zeroed))
}

// decision returns what the release does with the region of the memdev of
// the last grant g (Policy). For a recovery it also returns the regions of
// other memdevs above our regions. Decoders that it cannot read count as a
// region above.
func (e *Engine) decision(g *state.Grant, memdev string, release Release) (Decision, []string) {
	var above []string
	if r := e.records(); release == ReleaseRecovery && hasOwnRegion(r, r.Memdev(g.Serial)) {
		var err error
		if above, err = e.k.RegionsAbove(memdev); err != nil {
			above = []string{"(" + err.Error() + ")"}
		}
	}
	return Policy(release, e.kindOf(g), above), above
}
