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
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// errForeignRegion is the error for a grant on a memdev with a region that
// no record of the driver names. The driver never uses or touches such a
// region.
var errForeignRegion = errors.New("a region that the driver did not create")

// foreignRegionError is the error for a grant on a memdev with a region that
// no record names.
type foreignRegionError struct {
	memdev, region string
}

// Error returns the refusal message.
func (e *foreignRegionError) Error() string {
	return fmt.Sprintf("memdev %s has region %s that the driver did not create", e.memdev, e.region)
}

// Is tells whether target is errForeignRegion.
func (e *foreignRegionError) Is(target error) bool {
	return target == errForeignRegion
}

// ownRegion returns our region of the memdev with the serial that a grant
// of the region mode uses. The mode is pmem for persistent grants and ram
// for the others. It returns nil if there is no such region.
func ownRegion(r *state.Records, serial state.Serial, mode state.RegionMode) *state.Region {
	m := r.Memdev(serial)
	if m == nil {
		return nil
	}
	for _, ref := range m.Regions {
		if reg := r.Region(ref); reg != nil && reg.Mode == mode {
			return reg
		}
	}
	return nil
}

// ensureRegion returns our region of the grant's memdev for the region
// mode, ready for set-up. It uses an OWNED region as it is, enables a KEPT
// region again, and otherwise creates a new region. It notes the new
// region before it runs cxl create-region. If the memdev has no endpoint
// port yet, it retries once after Timeouts.RegionRetry. If the memdev has a
// region that no record names, ensureRegion refuses the memdev and records
// the region as FOREIGN. It makes no region either if it cannot read the
// regions of the memdev. The grant's intent and the memdev record name the
// region.
func (e *Engine) ensureRegion(ctx context.Context, req *GrantRequest, memdev string, mode state.RegionMode, size uint64) (string, error) {
	if err := e.locked(func() error { return e.k.EnableMemdev(ctx, memdev) }); err != nil {
		return "", err
	}
	if reg := ownRegion(e.records(), req.Serial, mode); reg != nil {
		gone, err := e.forgetGoneRegion(ctx, req, memdev, reg)
		if err != nil {
			return "", err
		}
		if !gone {
			return e.useRegion(ctx, req, memdev, reg)
		}
	}
	names, err := e.k.MemdevRegions(memdev)
	if err != nil {
		return "", fmt.Errorf("memdev %s: cannot tell whether it has a region that the driver did not create: %w", memdev, err)
	}
	if err := e.syncForeignRegions(ctx, names, e.kernelRegion, state.TriggerPrepare); err != nil {
		return "", err
	}
	if len(names) > 0 {
		return "", &foreignRegionError{memdev: memdev, region: names[0]}
	}
	name, err := e.createRegion(ctx, req, memdev, mode, size)
	if errors.Is(err, kernel.ErrEndpointNotReady) {
		klog.Warningf("engine: claim %s: device %s: %v; retrying once in %v", e.claimNameOf(req.Ref), e.deviceNameOf(req.Ref), err,
			e.opts.Timeouts.RegionRetry)
		select {
		case <-ctx.Done():
		case <-time.After(e.opts.Timeouts.RegionRetry):
			name, err = e.createRegion(ctx, req, memdev, mode, size)
		}
	}
	return name, err
}

// forgetGoneRegion forgets our recorded region reg of a local shared or
// persistent memdev when the region is gone, because another tool released
// it while the driver ran. It also forgets what the region's grants got of
// it. A region that the kernel has hollow, because the memdev was removed
// under it and is back, counts as gone, and the function deletes it. It
// returns true if it forgot the region, and the caller then makes a new
// one. It returns an error and forgets nothing while a node mount that
// grants of the region use is still mounted, or when it cannot read the
// memdev of the region.
func (e *Engine) forgetGoneRegion(ctx context.Context, req *GrantRequest, memdev string, reg *state.Region) (bool, error) {
	if req.Asked.Kind != state.KindLocalShared && req.Asked.Kind != state.KindLocalPersistent {
		return false, nil
	}
	name := string(reg.Ref())
	ri, err := e.k.Region(name)
	if err == nil && slices.Contains(ri.Memdevs, memdev) {
		return false, nil
	}
	if err == nil && memdevUnknown(ri) {
		return false, fmt.Errorf("memdev %s (%s): %w", req.Serial.String(), memdev, memdevUnknownError(name))
	}
	hollow := err == nil && ri.State == kernel.RegionHollow && reg.State != state.RegionNoted
	// The grants that use a node mount need its record to unmount it at
	// their release, and nothing else can be mounted at its path before. So
	// the region stays recorded while such a node mount is mounted.
	for i := range reg.Mounts {
		m := &reg.Mounts[i]
		if len(m.Users) == 0 {
			continue
		}
		mi, err := e.k.Mounted(m.Path)
		if err != nil {
			return false, err
		}
		if mi == nil {
			continue
		}
		var claims []string
		for _, ref := range m.Users {
			if c := e.claimNameOf(ref); !slices.Contains(claims, c) {
				claims = append(claims, c)
			}
		}
		return false, fmt.Errorf("memdev %s (%s): %s is gone, but its node mount %s is still mounted for the claims %v: unprepare them (delete their pods) to prepare the device anew",
			req.Serial.String(), memdev, name, m.Path, claims)
	}
	what := "shared"
	if req.Asked.Kind.Persistent() {
		what = "persistent"
	}
	claims := []string{}
	if m := e.records().Memdev(req.Serial); m != nil {
		claims = append(claims, otherClaims(m, req.Ref.Claim)...)
	}
	klog.Warningf("engine: local memdev %s (%s): %s of the %s device is gone, forgetting it and its claims %v", req.Serial.String(), memdev, name, what, claims)
	if hollow {
		// A hollow region keeps its address range in the root decoder
		// until it is deleted, and a record is needed to delete it.
		return true, e.deleteHollowRegion(ctx, state.SourceLocal, req.Serial, reg.Ref(), state.TriggerPrepare, "its memdev was removed under it")
	}
	return true, e.commit(ctx, func(r *state.Records) error { return dropRegion(r, reg.Ref(), state.TriggerPrepare) })
}

// useRegion returns the name of our recorded region reg for a grant. It
// enables a KEPT region again, which becomes OWNED and not set up. It uses
// an OWNED region as it is. It treats an OWNED region that the kernel has
// disabled as KEPT, which happens when a release failed after cxl
// disable-region. It returns an error if other prepared claims use such a
// region, because the set-up may zero their memory. The region must exist and
// target the memdev. The error tells a region whose memdev cannot be read
// from a region that is gone.
func (e *Engine) useRegion(ctx context.Context, req *GrantRequest, memdev string, reg *state.Region) (string, error) {
	name := string(reg.Ref())
	ri, err := e.k.Region(name)
	switch {
	case err != nil:
		return "", fmt.Errorf("memdev %s: its %s is gone: %w", memdev, name, err)
	case slices.Contains(ri.Memdevs, memdev):
	case memdevUnknown(ri):
		return "", fmt.Errorf("memdev %s: %w", memdev, memdevUnknownError(name))
	default:
		return "", fmt.Errorf("memdev %s: its %s is gone: a region of that name lies on another memdev", memdev, name)
	}
	// A region has one target memdev, so its kernel state is the state to
	// check. An interleaved region would need the state of every target.
	if reg.State == state.RegionOwned && ri.State == kernel.RegionDisabled {
		if claims := e.preparedClaims(req.Serial, req.Ref.Claim); len(claims) > 0 {
			return "", fmt.Errorf("memdev %s: %s is disabled, but the claims %v use it: unprepare them (delete their pods) to prepare the device anew",
				memdev, name, claims)
		}
		klog.Infof("engine: %s memdev %s (%s): %s is disabled: keeping it to enable and set it up again", req.Asked.Source, req.Serial.String(),
			memdev, name)
		if err := e.commit(ctx, func(r *state.Records) error {
			return keepRegion(r.Region(reg.Ref()), state.TriggerPrepare)
		}); err != nil {
			return "", err
		}
		reg = e.records().Region(reg.Ref())
	}
	switch reg.State {
	case state.RegionOwned:
		if req.Asked.Source == state.SourcePool {
			e.k.Logf("%s: reusing %s", memdev, name)
		}
	case state.RegionKept:
		if err := e.locked(func() error { return e.k.EnableRegion(ctx, name) }); err != nil {
			return "", err
		}
		if req.Asked.Source == state.SourcePool {
			e.k.Logf("%s: reusing %s", memdev, name)
		}
		klog.Infof("engine: %s memdev %s (%s): enabled kept %s", req.Asked.Source, req.Serial.String(), memdev, name)
		if err := e.commit(ctx, func(r *state.Records) error {
			rec := r.Region(state.RegionRef(name))
			if err := fsm.Apply(&state.RegionTable, &rec.State, state.RegionOwned, state.TriggerPrepare); err != nil {
				return err
			}
			return setIntentRegion(r, req.Ref, rec.Ref())
		}); err != nil {
			return "", err
		}
		return name, nil
	default:
		return "", fmt.Errorf("memdev %s: %s is %s", memdev, name, reg.State)
	}
	return name, e.commit(ctx, func(r *state.Records) error { return setIntentRegion(r, req.Ref, state.RegionRef(name)) })
}

// preparedClaims returns the names of the claims with a prepared grant of the
// memdev with the serial, except the claim uid and the claims of another
// boot, which have nothing of this boot.
func (e *Engine) preparedClaims(serial state.Serial, uid string) []string {
	var names []string
	r := e.records()
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Serial != serial || g.Ref.Claim == uid || !prepared(g) || stale(r, g) {
			continue
		}
		if name := e.claimNameOf(g.Ref); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// setIntentRegion sets the region in the intent of a grant.
func setIntentRegion(r *state.Records, ref state.GrantRef, region state.RegionRef) error {
	g := r.Grant(ref)
	if g == nil {
		return fmt.Errorf("grant %s has no record", ref)
	}
	if g.Intent.Region != "" && g.Intent.Region != region {
		g.Intent.Noted = addRef(g.Intent.Noted, g.Intent.Region)
	}
	g.Intent.Region = region
	return nil
}

// createRegion creates a region of the mode on the grant's memdev under the
// engine lock. It commits the name that the region will get (NONE ->
// NOTED) before cxl create-region runs, and the created region (OWNED)
// after it. If the root decoder does not offer the name, it creates
// nothing.
func (e *Engine) createRegion(ctx context.Context, req *GrantRequest, memdev string, mode state.RegionMode, size uint64) (string, error) {
	typ := kernel.RegionRAM
	if mode == state.RegionPmem {
		typ = kernel.RegionPmem
	}
	decoder, err := e.k.RootDecoder(memdev, typ)
	if err != nil {
		return "", err
	}
	noted, created := "", ""
	err = e.locked(func() error {
		var err error
		created, err = e.k.CreateRegion(ctx, kernel.CreateRegionRequest{Memdev: memdev, Decoder: decoder, Type: typ, Size: size,
			Note: func(next string) error {
				if next == "" {
					// Without the note, a stop after cxl create-region
					// leaves a region that no record names.
					if _, err := e.k.NextRegionName(decoder, typ); err != nil {
						return fmt.Errorf("the name of the next region of %s is unreadable: %w", decoder, err)
					}
					return fmt.Errorf("the name of the next region of %s is unreadable", decoder)
				}
				if err := e.commit(ctx, func(r *state.Records) error { return noteRegion(r, req, next, mode) }); err != nil {
					return fmt.Errorf("recording region %s: %w", next, err)
				}
				noted = next
				return nil
			}})
		return err
	})
	if err != nil {
		if noted != "" {
			e.clearNote(ctx, req, noted)
		}
		return "", err
	}
	ri, _ := e.k.Region(created)
	if err := e.commit(ctx, func(r *state.Records) error { return createdRegion(r, req, noted, created, mode, ri) }); err != nil {
		return "", err
	}
	return created, nil
}

// noteRegion records the region that a creation will make (NONE -> NOTED).
// The memdev and the grant's intent name the region.
func noteRegion(r *state.Records, req *GrantRequest, name string, mode state.RegionMode) error {
	ref := state.RegionRef(name)
	if err := forgetForeign(r, ref, state.TriggerPrepare); err != nil {
		return err
	}
	if r.Region(ref) != nil {
		return fmt.Errorf("region %s has a record already", name)
	}
	reg := state.Region{NotedName: name, Mode: mode, Targets: []state.Serial{req.Serial}, Owner: state.OwnerOurs,
		State: state.RegionNone}
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionNoted, state.TriggerPrepare); err != nil {
		return err
	}
	r.Regions = append(r.Regions, reg)
	if m := r.Memdev(req.Serial); m != nil {
		m.Regions = addRef(m.Regions, ref)
	}
	return setIntentRegion(r, req.Ref, ref)
}

// createdRegion records the region that a creation made (NOTED -> OWNED)
// under its own name, which replaces the noted name.
func createdRegion(r *state.Records, req *GrantRequest, noted, created string, mode state.RegionMode, ri kernel.RegionInfo) error {
	reg := r.Region(state.RegionRef(noted))
	if reg == nil {
		return fmt.Errorf("region %s has no record", noted)
	}
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionOwned, state.TriggerPrepare); err != nil {
		return err
	}
	reg.Name, reg.NotedName = created, ""
	reg.NUMANode = state.NUMANodePtr(ri.NUMANode)
	reg.Size = ri.Range.Size()
	if m := r.Memdev(req.Serial); m != nil {
		m.Regions = addRef(removeRef(m.Regions, state.RegionRef(noted)), state.RegionRef(created))
	}
	return setIntentRegion(r, req.Ref, state.RegionRef(created))
}

// clearNote clears the note of a region that a failed creation did not make
// (NOTED -> NONE). If a region of the noted name exists, clearNote leaves
// the note, and the rollback or the recovery releases the region.
func (e *Engine) clearNote(ctx context.Context, req *GrantRequest, noted string) {
	if _, err := e.k.Region(noted); err == nil {
		klog.Errorf("engine: %s: a failed cxl create-region left %s: the rollback releases it",
			memdevText(req.Asked.Source, req.Serial), noted)
		return
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		ref := state.RegionRef(noted)
		reg := r.Region(ref)
		if reg == nil {
			return nil
		}
		if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionNone, state.TriggerPrepare); err != nil {
			return err
		}
		removeRecord(&r.Regions, func(x *state.Region) bool { return x.Ref() == ref })
		if m := r.Memdev(req.Serial); m != nil {
			m.Regions = removeRef(m.Regions, ref)
		}
		if g := r.Grant(req.Ref); g != nil && g.Intent.Region == ref {
			g.Intent.Region = ""
		}
		return nil
	}); err != nil {
		klog.Errorf("engine: %s: clearing the note of %s: %v", memdevText(req.Asked.Source, req.Serial), noted, err)
	}
}

// wholeDevice returns the first dax device of a ram region, set up for the
// driver. It waits for the dax region and for the memory blocks that kmem
// adds, and records daxN.0 as the region's Whole device. It binds the
// device to driver: to kmem with its memory offline, or to device_dax
// after the memory was offline for the settle time. Afterwards the region
// is SetUp.
func (e *Engine) wholeDevice(ctx context.Context, req *GrantRequest, region, driver string) (string, error) {
	reg := e.records().Region(state.RegionRef(region))
	if reg != nil && reg.SetUp {
		if d := reg.WholeDevice(); d != nil {
			return d.Name, nil
		}
		return "", nil
	}
	// The region was set up before, so it is a kept region. Its first
	// device may be unbound or smaller after a cut resize or driver
	// switch, or it may be the seed that a slice left.
	again := reg != nil && len(reg.DaxDevices) > 0
	ctx, cancel := context.WithTimeout(ctx, e.settle(req.Asked.Source))
	defer cancel()
	dax, err := e.waitWhole(ctx, req, region, again)
	if err != nil {
		return "", err
	}
	if err := e.recordWhole(ctx, req, region, dax); err != nil {
		return "", err
	}
	if e.k.DaxDriver(dax) != driver {
		if err := e.switchWhole(ctx, req, region, dax, driver); err != nil {
			return "", err
		}
	}
	return dax, e.commitWhole(ctx, req, region, dax, driver)
}

// holdDriver makes sure that the first dax device of a set-up region has
// all the memory of the region and the driver that the grant needs.
// wholeDevice returns the recorded device of a set-up region without a look
// at the kernel, so every path that reuses such a device calls holdDriver.
// Another tool may have unbound the device since. Then the function binds
// driver, and with kmem it waits for the memory blocks. A device that another
// tool resized or bound to another driver is refused, never resized or
// rebound: the engine does not take what another tool uses.
func (e *Engine) holdDriver(ctx context.Context, req *GrantRequest, region, dax, driver string) error {
	r, err := e.k.RegionRange(region)
	if err != nil {
		return err
	}
	size, err := e.k.DaxDeviceSize(dax)
	if err != nil {
		return err
	}
	if size != r.Size() {
		return fmt.Errorf("%s has %d of the %d bytes of %s: another tool resized it", dax, size, r.Size(), region)
	}
	switch d := e.k.DaxDriver(dax); d {
	case driver:
		return nil
	case "":
		ctx, cancel := context.WithTimeout(ctx, e.settle(req.Asked.Source))
		defer cancel()
		if err := e.locked(func() error { return e.k.BindDax(ctx, dax, driver) }); err != nil {
			return err
		}
		if driver == kernel.DriverKmem {
			return e.k.WaitRegionBlocks(ctx, region)
		}
		return nil
	default:
		return fmt.Errorf("%s is bound to %q, not %s", dax, d, driver)
	}
}

// waitWhole returns the first dax device of a region and waits for it
// outside the engine lock. For a new region it waits until a driver binds
// the device and, with kmem, until kmem added the memory blocks. For a
// region that is set up again (again) it waits until the device exists.
func (e *Engine) waitWhole(ctx context.Context, req *GrantRequest, region string, again bool) (string, error) {
	var dax string
	var err error
	if again {
		dax, err = e.k.WaitFirstDax(ctx, region)
	} else {
		dax, err = e.k.WaitDaxRegion(ctx, region)
	}
	if err != nil || e.k.DaxDriver(dax) != kernel.DriverKmem {
		return dax, err
	}
	return dax, e.k.WaitRegionBlocks(ctx, region)
}

// switchWhole binds the first dax device of a region to driver. If kmem has
// the device, the function first offlines its memory and waits for the
// settle time. If the device is unbound, it first gives the device all the
// memory of the region. After a bind to kmem it waits for the memory
// blocks.
func (e *Engine) switchWhole(ctx context.Context, req *GrantRequest, region, dax, driver string) error {
	switch e.k.DaxDriver(dax) {
	case kernel.DriverKmem:
		blocks, err := e.k.RegionBlocks(region)
		if err != nil {
			return err
		}
		if err := e.offlineSettled(ctx, req, blocks); err != nil {
			return err
		}
	case "":
		if err := e.spanRegion(ctx, region, dax); err != nil {
			return err
		}
	}
	if err := e.locked(func() error { return e.k.BindDax(ctx, dax, driver) }); err != nil {
		return err
	}
	if driver != kernel.DriverKmem {
		return nil
	}
	return e.k.WaitRegionBlocks(ctx, region)
}

// spanRegion gives the unbound first dax device of a region all the memory
// of the region that no other device has.
func (e *Engine) spanRegion(ctx context.Context, region, dax string) error {
	dr, err := e.k.DaxRegion(region)
	if err != nil {
		return err
	}
	cur, err := e.k.DaxDeviceSize(dax)
	if err != nil || dr.Available == 0 {
		return err
	}
	return e.locked(func() error { return e.k.ResizeDaxDevice(ctx, dax, cur+dr.Available) })
}

// recordWhole records the first dax device of a new region as the driver
// finds it: bound to kmem with its memory offline, or bound to device_dax
// by an id that another tool left. A region that was set up before keeps
// its record.
func (e *Engine) recordWhole(ctx context.Context, req *GrantRequest, region, dax string) error {
	driver := e.k.DaxDriver(dax)
	return e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(state.RegionRef(region))
		if reg == nil {
			return fmt.Errorf("region %s has no record", region)
		}
		if reg.DaxDevice(dax) != nil {
			return nil
		}
		d := state.DaxDevice{Name: dax, State: state.DaxNone, Whole: true}
		to := state.DaxKmemOffline
		if driver == kernel.DriverDeviceDax {
			to = state.DaxDeviceDax
		}
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, to, state.TriggerPrepare); err != nil {
			return err
		}
		d.Driver = state.DaxDriver(driver)
		reg.DaxDevices = append(reg.DaxDevices, d)
		return nil
	})
}

// commitWhole records the whole device of a region, bound to driver, and
// records the region as SetUp. It records the region as Probed unless its
// address line probe is still to run. It returns an error and records
// nothing if it cannot read the size or the device numbers of the device,
// because a grant never verifies against a size that the device does not
// have.
func (e *Engine) commitWhole(ctx context.Context, req *GrantRequest, region, dax, driver string) error {
	size, err := e.k.DaxDeviceSize(dax)
	if err != nil {
		return fmt.Errorf("%s: size: %w", dax, err)
	}
	major, minor, err := e.k.DaxDevNumbers(dax)
	if err != nil {
		return fmt.Errorf("%s: dev: %w", dax, err)
	}
	return e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(state.RegionRef(region))
		d := reg.DaxDevice(dax)
		if d == nil {
			return fmt.Errorf("%s has no record of %s", region, dax)
		}
		if err := bindRecord(d, driver); err != nil {
			return err
		}
		d.Whole = true
		d.Size, d.Dev = size, state.DevNumbers{Major: major, Minor: minor}
		if !reg.SetUp {
			reg.Probed = !e.probeAsked(req)
			return fsm.Apply(&state.RegionSetUpTable, &reg.SetUp, true, state.TriggerPrepare)
		}
		return nil
	})
}

// bindRecord applies the state transitions of a dax device that is bound to
// driver. From the other driver (kmem offline or device_dax) or from the
// seed, the device goes through unbound first.
func bindRecord(d *state.DaxDevice, driver string) error {
	want := state.DaxDeviceDax
	if driver == kernel.DriverKmem {
		want = state.DaxKmemOffline
	}
	if d.State == want || (want == state.DaxKmemOffline && d.State == state.DaxKmemOnline) {
		d.Driver = state.DaxDriver(driver)
		return nil
	}
	switch d.State {
	case state.DaxKmemOffline, state.DaxSeed, state.DaxDeviceDax:
		// The device unbinds from the other driver first.
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxUnbound, state.TriggerPrepare); err != nil {
			return err
		}
	}
	if err := fsm.Apply(&state.DaxDeviceTable, &d.State, want, state.TriggerPrepare); err != nil {
		return err
	}
	d.Driver = state.DaxDriver(driver)
	return nil
}

// keptOnlineError is the error for memory blocks that keep coming online
// after the driver offlined them.
type keptOnlineError struct {
	blocks []int
}

// Error returns the error in words.
func (e *keptOnlineError) Error() string {
	return fmt.Sprintf("memory blocks %v keep coming online after offlining them: is a udev rule onlining hot-added memory?", e.blocks)
}

// Is tells whether target is kernel.ErrBusyOnline.
func (e *keptOnlineError) Is(target error) bool {
	return target == kernel.ErrBusyOnline
}

// offlineSettled offlines memory blocks under the engine lock. Outside the
// lock it waits until the blocks stayed offline for Timeouts.OfflineSettle,
// because a udev rule may online hot-added blocks after they were offlined.
// It offlines blocks that come online again, until Timeouts.Offline
// ends.
func (e *Engine) offlineSettled(ctx context.Context, req *GrantRequest, blocks []int) error {
	deadline := time.Now().Add(e.opts.Timeouts.Offline)
	for {
		if err := e.locked(func() error { return e.k.OfflineBlocks(blocks) }); err != nil {
			return err
		}
		onlined, err := e.k.StayedOffline(ctx, blocks, e.opts.Timeouts.OfflineSettle)
		if err != nil || onlined < 0 {
			return err
		}
		e.k.Logf("memory%d: online again after offlining it (auto-onlined by udev?)", onlined)
		if time.Now().After(deadline) {
			return &keptOnlineError{blocks: blocks}
		}
	}
}

// fence fences a NUMA node before memory of the node goes online. It waits
// at most Timeouts.Fence, and the memory goes online anyway after that.
func (e *Engine) fence(ctx context.Context, node int) {
	if e.opts.Fence == nil || node < 0 {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, e.opts.Timeouts.Fence)
	defer cancel()
	e.opts.Fence(fctx, node)
	if errors.Is(fctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		klog.Warningf("engine: fencing NUMA node %d did not finish in %v: its memory goes online anyway", node, e.opts.Timeouts.Fence)
	}
}

// onlineMemory onlines the memory blocks of the dax device dax of a region
// as movable. These are kmem's blocks. If the NUMA node is known only after
// the onlining, it fences the node again. The argument fenced is the node
// fenced before, which the dax device tells. The function late logs the late
// fence. onlineMemory records the device as KMEM_ONLINE and records the
// region's node. It returns the node, or a negative number if it cannot
// find the node.
func (e *Engine) onlineMemory(ctx context.Context, region, dax string, blocks []int, fenced int, late func(node int)) (int, error) {
	if err := e.locked(func() error { return e.k.OnlineBlocks(blocks, true) }); err != nil {
		return -1, err
	}
	node := e.k.TargetNode(dax)
	if node < 0 {
		node = e.k.BlocksNUMANode(blocks)
	}
	if node < 0 {
		return -1, nil
	}
	if e.opts.Fence != nil && node != fenced {
		late(node)
		e.fence(ctx, node)
	}
	return node, e.commit(ctx, func(r *state.Records) error {
		reg := r.Region(state.RegionRef(region))
		d := reg.DaxDevice(dax)
		reg.NUMANode = state.NUMANodePtr(node)
		if d.State == state.DaxKmemOffline {
			return fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxKmemOnline, state.TriggerPrepare)
		}
		return nil
	})
}

// destroyRegions releases our regions of the memdev with the serial
// according to decision (Destroy, or in order). It returns true if it kept
// a region for the claim forClaim. It keeps a region that lies below newer
// regions of another memdev. The region becomes KEPT for forClaim, or the
// memdev becomes IDLE_KEPT with it if forClaim is empty. It drops the record
// of a region that is gone, or that has our region's name on another memdev,
// and does not touch that region. It deletes a region that the kernel has
// hollow, because the memdev was removed under it and is back. It returns an
// error and keeps the record when it cannot read the memdev of a region.
func (e *Engine) destroyRegions(ctx context.Context, serial state.Serial, memdev string, decision Decision, forClaim string, trigger state.Trigger) (bool, error) {
	m := e.records().Memdev(serial)
	if m == nil {
		return false, nil
	}
	source, persistent, regions := m.Source, m.Facts.Persistent, slices.Clone(m.Regions)
	start := time.Now()
	for _, ref := range regions {
		name := string(ref)
		ri, err := e.k.Region(name)
		other := false
		if err == nil {
			if other, err = e.regionOfOther(ref, ri); err != nil {
				return false, err
			}
		}
		if other {
			klog.Warningf("engine: %s lies on another memdev now, so it is not ours: dropping its record and leaving the region alone", name)
		}
		if err != nil || other {
			if cerr := e.commit(ctx, func(r *state.Records) error { return dropRegion(r, ref, trigger) }); cerr != nil {
				return false, cerr
			}
			continue
		}
		if reg := e.records().Region(ref); ri.State == kernel.RegionHollow && reg != nil && reg.State != state.RegionNoted {
			// cxl destroy-region refuses a hollow region. The kernel reset
			// the region's decoders when it removed the memdev, so the
			// deletion leaves no hole in the decoders of a port.
			if err := e.deleteHollowRegion(ctx, source, serial, ref, trigger, "its memdev was removed under it"); err != nil {
				return false, err
			}
			continue
		}
		var rs []string
		err = e.locked(func() error {
			if decision.inOrder() {
				var err error
				rs, err = e.k.DestroyRegionInOrder(ctx, memdev, name)
				return err
			}
			return e.k.DestroyRegion(ctx, name)
		})
		if err != nil {
			return false, err
		}
		if len(rs) > 0 {
			idle := "the idle device"
			if persistent {
				idle = "the idle persistent device"
			}
			if forClaim != "" {
				klog.Warningf("engine: %s memdev %s (%s): keeping %s for claims %v, whose Prepare did not finish: %s lie above it, its release would leave a hole in the decoders of their ports; their Unprepare releases it, their Prepare again reuses it",
					source, serial.String(), memdev, name, []string{forClaim}, strings.Join(rs, ", "))
			} else {
				klog.Warningf("engine: %s memdev %s (%s): keeping %s of %s: %s lie above it, its release would leave a hole in the decoders of their ports",
					source, serial.String(), memdev, name, idle, strings.Join(rs, ", "))
			}
			return forClaim != "", e.keepMemdev(ctx, serial, trigger, forClaim != "")
		}
		if err := e.commit(ctx, func(r *state.Records) error { return dropRegion(r, ref, trigger) }); err != nil {
			return false, err
		}
		if source != state.SourcePool {
			// The pool logs the disable of its memdev.
			klog.Infof("engine: local memdev %s (%s): destroyed %s in %s", serial.String(), memdev, name, since(start))
		}
	}
	return false, nil
}

// regionOfOther tells whether the region ri, which has the name of our
// region ref, lies on other memdevs than the first target of our record.
// Another tool removed our region, and the kernel gave its name to a new one.
// A hollow region has no target to tell, as in recoverRegions. The function
// returns an error if it cannot read the memdev of the region, because the
// region may be ours then.
func (e *Engine) regionOfOther(ref state.RegionRef, ri kernel.RegionInfo) (bool, error) {
	reg := e.records().Region(ref)
	if reg == nil || len(reg.Targets) == 0 || ri.State == kernel.RegionHollow || slices.Contains(ri.Serials, uint64(reg.Targets[0])) {
		return false, nil
	}
	if memdevUnknown(ri) {
		return false, memdevUnknownError(string(ref))
	}
	return true, nil
}

// memdevUnknown tells whether the region ri exists and is not hollow, but
// the memdev of one of its targets could not be read. A removal or a disable
// of the memdev causes this for a short time. A removal takes away the serial
// number of the memdev first. In both cases the kernel removes the link from
// the endpoint port to the memdev before it clears the target of the region,
// which makes the region hollow.
func memdevUnknown(ri kernel.RegionInfo) bool {
	if ri.State == kernel.RegionAbsent || ri.State == kernel.RegionHollow {
		return false
	}
	return len(ri.Targets) == 0 || len(ri.Serials) < len(ri.Targets)
}

// regionOn returns an error if the region is not on the memdev with the
// serial, or if it cannot tell.
func (e *Engine) regionOn(region state.RegionRef, serial state.Serial) error {
	ri, err := e.k.Region(string(region))
	switch {
	case err == nil && slices.Contains(ri.Serials, uint64(serial)):
		return nil
	case err == nil && memdevUnknown(ri):
		return memdevUnknownError(string(region))
	}
	return fmt.Errorf("%s is gone", region)
}

// memdevUnknownError returns the error for a region whose memdev could not
// be read (memdevUnknown).
func memdevUnknownError(region string) error {
	return fmt.Errorf("cannot read the memdev of %s now, and the region may still be the one of the driver", region)
}

// disableMemdev disables a pool memdev so that the pool can detach it. It
// does not disable a memdev that has a region that no record of the driver
// names. It never touches such a region and logs a warning. It returns an
// error if it cannot tell whether the memdev has a region.
func (e *Engine) disableMemdev(ctx context.Context, source state.Source, serial state.Serial, memdev string) error {
	rs, err := e.k.MemdevRegions(memdev)
	if err != nil {
		return fmt.Errorf("%s (%s): not disabling it: %w", memdevText(source, serial), memdev, err)
	}
	if len(rs) > 0 {
		klog.Warningf("engine: %s memdev %s (%s): not disabling it: it has regions %v that no record of the driver names",
			source, serial.String(), memdev, rs)
		return nil
	}
	if err := e.locked(func() error { return e.k.DisableMemdev(ctx, memdev) }); err != nil {
		return err
	}
	klog.Infof("engine: %s (%s): disabled", memdevText(source, serial), memdev)
	return nil
}

// hasPmemRegion tells whether the kernel has our pmem region on the memdev
// with the serial.
func (e *Engine) hasPmemRegion(serial state.Serial) bool {
	_, err := e.pmemRegionOf(serial)
	return err == nil
}

// dropRegion removes our region, which is destroyed or gone, from the
// records (the region -> NONE, with its dax devices) and from its memdevs.
// No grant names the region any more, in its Got or in its intent, because
// the kernel can give the name to the next region.
func dropRegion(r *state.Records, ref state.RegionRef, trigger state.Trigger) error {
	reg := r.Region(ref)
	if reg == nil {
		return nil
	}
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionNone, trigger); err != nil {
		return err
	}
	removeRecord(&r.Regions, func(x *state.Region) bool { return x.Ref() == ref })
	for i := range r.Memdevs {
		r.Memdevs[i].Regions = removeRef(r.Memdevs[i].Regions, ref)
		r.Memdevs[i].Hollow = removeRef(r.Memdevs[i].Hollow, ref)
	}
	for i := range r.Grants {
		g := &r.Grants[i]
		if g.Got.Region == ref {
			g.Got.Region, g.Got.Dax, g.Got.Mount = "", "", ""
		}
		if g.Intent.Region == ref {
			g.Intent.Region = ""
		}
	}
	return nil
}

// keepMemdev records the regions of the memdev with the serial as kept and
// leaves the kernel objects untouched. The regions become KEPT, to be set
// up again, when forClaims is true. Otherwise they stay as they are, except
// the regions that the kernel has disabled, which become KEPT too. A
// release that failed after cxl disable-region leaves such a region.
func (e *Engine) keepMemdev(ctx context.Context, serial state.Serial, trigger state.Trigger, forClaims bool) error {
	disabled := map[state.RegionRef]bool{}
	if m := e.records().Memdev(serial); m != nil && !forClaims {
		for _, ref := range m.Regions {
			if ri, err := e.k.Region(string(ref)); err == nil && ri.State == kernel.RegionDisabled {
				disabled[ref] = true
			}
		}
	}
	if !forClaims && len(disabled) == 0 {
		return nil
	}
	return e.commit(ctx, func(r *state.Records) error {
		m := r.Memdev(serial)
		if m == nil {
			return nil
		}
		for _, ref := range m.Regions {
			reg := r.Region(ref)
			if reg == nil || reg.State != state.RegionOwned || !forClaims && !disabled[ref] {
				continue
			}
			if err := keepRegion(reg, trigger); err != nil {
				return err
			}
		}
		return nil
	})
}

// keepRegion records an OWNED region as KEPT: disabled, to be set up
// again.
func keepRegion(reg *state.Region, trigger state.Trigger) error {
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionKept, trigger); err != nil {
		return err
	}
	// The driver sets up a kept region again, so it zeroes the region
	// again.
	reg.Zeroed = false
	if reg.SetUp {
		return fsm.Apply(&state.RegionSetUpTable, &reg.SetUp, false, trigger)
	}
	return nil
}

// deleteHollow deletes our regions of the memdev with the serial that the
// kernel left hollow, because the memdev was removed under them, and whose
// memory blocks are offline. A region that it cannot delete stays in the
// memdev's Hollow, and the function logs the command that deletes it.
func (e *Engine) deleteHollow(ctx context.Context, serial state.Serial, trigger state.Trigger, why string) error {
	m := e.records().Memdev(serial)
	if m == nil {
		return nil
	}
	for _, ref := range append(slices.Clone(m.Regions), m.Hollow...) {
		name := string(ref)
		if _, err := e.k.Region(name); err != nil {
			if err := e.commit(ctx, func(r *state.Records) error { return dropRegion(r, ref, trigger) }); err != nil {
				return err
			}
			continue
		}
		if !e.k.HollowRegion(name) {
			continue
		}
		if err := e.deleteHollowRegion(ctx, m.Source, serial, ref, trigger, why); err != nil {
			return err
		}
	}
	return nil
}

// deleteHollowRegion deletes our region ref of the memdev with the serial,
// which the kernel has hollow, and drops its record. It records the region
// as HOLLOW_OWNED first. A region that it cannot delete stays in the
// memdev's Hollow, and the function logs the command that deletes it. It
// returns only the errors of the commits.
func (e *Engine) deleteHollowRegion(ctx context.Context, source state.Source, serial state.Serial, ref state.RegionRef, trigger state.Trigger, why string) error {
	name := string(ref)
	klog.Warningf("engine: %s: %s has no target decoder (%s): deleting it", memdevText(source, serial), name, why)
	if err := e.commit(ctx, func(r *state.Records) error { return hollowRegion(r, ref) }); err != nil {
		return err
	}
	if err := e.locked(func() error { return e.k.DeleteHollowRegion(name) }); err != nil {
		decoder, derr := e.k.RegionRootDecoder(name)
		if derr != nil {
			decoder = "<its root decoder>"
		}
		klog.Errorf("engine: %s: %v; it holds its address range until it is deleted, when none of its memory blocks is online: echo %s > /sys/bus/cxl/devices/%s/delete_region",
			memdevText(source, serial), err, name, decoder)
		return nil
	}
	klog.Infof("engine: %s: deleted hollow %s", memdevText(source, serial), name)
	return e.commit(ctx, func(r *state.Records) error { return dropRegion(r, ref, trigger) })
}

// hollowRegion records our region as HOLLOW_OWNED, in the memdev's Hollow,
// because its memdev went away under it.
func hollowRegion(r *state.Records, ref state.RegionRef) error {
	reg := r.Region(ref)
	if reg == nil || reg.State == state.RegionHollowOwned {
		return nil
	}
	if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionHollowOwned, state.TriggerObserve); err != nil {
		return err
	}
	for _, serial := range reg.Targets {
		if m := r.Memdev(serial); m != nil {
			m.Regions = removeRef(m.Regions, ref)
			m.Hollow = addRef(m.Hollow, ref)
		}
	}
	return nil
}
