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
	"slices"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// This file realises the grants of local memdevs. An unshared local memdev
// gives each grant a slice of its region. A slice is a dax device on whole
// memory blocks. In mode numa it is kmem with its memory online movable. In
// mode dax it is device_dax, zeroed. A shared memdev gives every grant the
// Whole device of its region, which is device_dax. The engine zeroes it once,
// when the region is new or when it is set up again after it was kept for
// a claim. For both kinds, a new region has the usable size of the memdev
// and the engine probes it for aliasing (probe.go).

// realiseLocalShared realises a grant of a local memdev configured shared.
// The grant gets the Whole device of the memdev's region. The function
// zeroes the device if nothing zeroed it since the region was made or set
// up again.
func (e *Engine) realiseLocalShared(ctx context.Context, req *GrantRequest, memdev string) error {
	bs, err := e.k.BlockSize()
	if err != nil {
		// The block size only checks the alignment of the region.
		bs = kernel.RegionAlign
	}
	region, dax, err := e.localRegion(ctx, req, memdev, bs)
	if err != nil {
		return err
	}
	// The region is SetUp, so wholeDevice did not look at the device.
	if err := e.holdDriver(ctx, req, region, dax, kernel.DriverDeviceDax); err != nil {
		return fmt.Errorf("memdev %s (%s): %w", req.Serial.String(), memdev, err)
	}
	reg := e.records().Region(state.RegionRef(region))
	if reg != nil && !reg.Zeroed {
		start := time.Now()
		size, err := e.k.DaxDeviceSize(dax)
		if err == nil {
			err = e.k.Zero(ctx, dax)
		}
		if ze := (*kernel.ZeroError)(nil); errors.As(err, &ze) {
			// The message names the zeroing once.
			err = ze.Err
		}
		if err != nil {
			return fmt.Errorf("memdev %s (%s): zeroing new shared %s: %w", req.Serial.String(), memdev, dax, err)
		}
		klog.Infof("engine: local memdev %s (%s): zeroed new shared %s size %d in %s", req.Serial.String(), memdev, dax, size, since(start))
		if err := e.commit(ctx, func(r *state.Records) error {
			r.Region(state.RegionRef(region)).Zeroed = true
			return nil
		}); err != nil {
			return err
		}
	}
	major, minor, err := e.k.DaxDevNumbers(dax)
	var size uint64
	if err == nil {
		size, err = e.k.DaxDeviceSize(dax)
	}
	if err != nil {
		return fmt.Errorf("memdev %s (%s): %s: %w", req.Serial.String(), memdev, dax, err)
	}
	return e.realised(ctx, req, state.Got{Region: state.RegionRef(region), Dax: dax, Size: size},
		state.DevNumbers{Major: major, Minor: minor})
}

// realiseLocal realises a grant of a slice of a local memdev. The grant
// gets the memdev's region, with its Whole device bound to device_dax. It
// also gets a dax device of the asked size, rounded up to whole memory
// blocks and placed on whole blocks. In mode numa the device is bound to
// kmem and its memory goes online movable, after the NUMA node is fenced.
// In mode dax the device is bound to device_dax and zeroed.
func (e *Engine) realiseLocal(ctx context.Context, req *GrantRequest, memdev string) error {
	bs, err := e.k.BlockSize()
	if err != nil {
		return err
	}
	if got, ok := e.sliceMade(req); ok {
		// A Prepare cut the grant after its numa slice went online.
		return e.realised(ctx, req, got, state.DevNumbers{})
	}
	if err := e.deleteLeftSlice(ctx, req); err != nil {
		return err
	}
	region, _, err := e.localRegion(ctx, req, memdev, bs)
	if err != nil {
		return err
	}
	got, err := e.realiseSlice(ctx, req, memdev, region, bs)
	if err != nil {
		return fmt.Errorf("memdev %s (%s): %w", req.Serial.String(), memdev, err)
	}
	return e.realised(ctx, req, got, state.DevNumbers{})
}

// sliceMade returns what a grant of an unfinished Prepare got of its mode
// numa slice, and true, when the slice is online (KMEM_ONLINE). Otherwise
// it returns false. The next Prepare reuses an online slice, for example a
// numa companion that a start kept. The kernel must still have the slice as
// recorded (sliceHolds), because another tool may have changed it since.
func (e *Engine) sliceMade(req *GrantRequest) (state.Got, bool) {
	r := e.records()
	g := r.Grant(req.Ref)
	if g == nil || g.Got.Dax == "" || req.Asked.Mode != state.ModeNUMA {
		return state.Got{}, false
	}
	reg := r.Region(g.Got.Region)
	if reg == nil {
		return state.Got{}, false
	}
	d := reg.DaxDevice(g.Got.Dax)
	if d == nil || d.State != state.DaxKmemOnline || !slices.Equal(d.Users, []state.GrantRef{req.Ref}) || reg.NUMANode == nil {
		return state.Got{}, false
	}
	if err := e.sliceHolds(req.Serial, g.Got.Region, d); err != nil {
		klog.Warningf("engine: claim %s: not reusing slice %s: %v", req.Ref.Claim, d.Name, err)
		return state.Got{}, false
	}
	return state.Got{Region: g.Got.Region, Dax: d.Name, Size: d.Size, NUMANode: state.NUMANodePtr(*reg.NUMANode)}, true
}

// sliceHolds checks that the kernel has the online numa slice d of the region
// as recorded: the region lies on the memdev, the dax device has its device
// numbers and its size, kmem has it, and every memory block of it is online.
// It returns an error that tells what differs.
func (e *Engine) sliceHolds(serial state.Serial, region state.RegionRef, d *state.DaxDevice) error {
	if err := e.regionOn(region, serial); err != nil {
		return err
	}
	info, err := e.k.DaxDevice(d.Name)
	switch {
	case err != nil:
		return err
	case info.Region != string(region) || (!d.Dev.IsZero() && (info.Major != d.Dev.Major || info.Minor != d.Dev.Minor)):
		return fmt.Errorf("%s is not the device as prepared", d.Name)
	case info.Driver != kernel.DriverKmem || info.Size != d.Size:
		return fmt.Errorf("%s is bound to %q, size %d", d.Name, info.Driver, info.Size)
	case len(info.Blocks) == 0 || len(info.Blocks) != info.WholeBlocks:
		return fmt.Errorf("%s has %d of %d memory blocks", d.Name, len(info.Blocks), info.WholeBlocks)
	}
	for _, b := range info.Blocks {
		if e.k.MemoryBlock(b).State != kernel.BlockOnline {
			return fmt.Errorf("memory block %d of %s is not online", b, d.Name)
		}
	}
	return nil
}

// deleteLeftSlice deletes the slice that a grant of an unfinished Prepare
// left, by offlining and deleting its dax device. The grant then gets a new
// slice.
func (e *Engine) deleteLeftSlice(ctx context.Context, req *GrantRequest) error {
	g := e.records().Grant(req.Ref)
	if g == nil || g.Got.Dax == "" {
		return nil
	}
	cur := g.Clone()
	return e.deleteSlice(ctx, &cur, state.TriggerPrepare)
}

// realiseSlice makes the slice of an unshared local memdev's grant in the
// memdev's region (addSlice), binds the slice for its mode, and returns what
// the grant got.
func (e *Engine) realiseSlice(ctx context.Context, req *GrantRequest, memdev, region string, bs uint64) (state.Got, error) {
	dax, size, err := e.addSlice(ctx, req, memdev, region, bs)
	if err != nil {
		return state.Got{}, err
	}
	got := state.Got{Region: state.RegionRef(region), Dax: dax, Size: size}
	if req.Asked.Mode == state.ModeNUMA {
		node, err := e.onlineSlice(ctx, req, memdev, region, dax, size, bs)
		got.NUMANode = state.NUMANodePtr(node)
		return got, err
	}
	return got, e.bindSlice(ctx, req, memdev, region, dax, size)
}

// localRegion returns the ram region of ours on the memdev of a local grant,
// and the region's Whole device bound to device_dax. It returns an
// established region as it is, makes a new region with the usable size of
// the memdev, and sets a kept region up again. It probes a new or set up
// region for aliasing. It also probes a set up region that is not Probed
// because a process stop cut the probe. If the memory of a region aliases,
// it releases the region and makes it again, once, with the distinct bytes
// only. If a region of another memdev lies above it, the region stays, not
// set up, and the grant fails until nothing lies above it.
func (e *Engine) localRegion(ctx context.Context, req *GrantRequest, memdev string, bs uint64) (string, string, error) {
	for try := 0; ; try++ {
		region, whole, fresh, err := e.setUpLocal(ctx, req, memdev, bs)
		if err != nil || !fresh {
			return region, whole, err
		}
		aliased, err := e.probeRegion(ctx, req, memdev, region, whole)
		if err == nil && aliased == 0 && e.probeAsked(req) {
			err = e.commitProbed(ctx, region)
		}
		if err != nil || aliased == 0 {
			return region, whole, err
		}
		if err := e.remakeAliased(ctx, req, memdev, region, aliased, try); err != nil {
			return "", "", err
		}
	}
}

// setUpLocal returns the ram region of ours on the memdev of a local grant
// and the region's Whole device bound to device_dax. It makes the region
// with the usable size of the memdev, or sets it up again. It also tells
// whether the region needs a probe, which is the case when the region is
// new, was set up again, or has an unfinished probe. If the probe is off, it
// records a region with an unfinished probe as Probed.
func (e *Engine) setUpLocal(ctx context.Context, req *GrantRequest, memdev string, bs uint64) (string, string, bool, error) {
	s := req.Serial.String()
	reg := ownRegion(e.records(), req.Serial, state.RegionRAM)
	created, again := reg == nil, reg != nil && !reg.SetUp
	usable, err := e.usableSize(req)
	if err != nil {
		return "", "", false, fmt.Errorf("memdev %s (%s): %w", s, memdev, err)
	}
	if ram, err := e.k.RamSize(memdev); err == nil && usable >= ram {
		usable = 0
	}
	if created && usable > 0 {
		klog.Infof("engine: local memdev %s (%s): creating a region of its first %d bytes only (usable size)", s, memdev, usable)
	}
	start := time.Now()
	region, err := e.ensureRegion(ctx, req, memdev, state.RegionRAM, usable)
	if err != nil && !errors.Is(err, errForeignRegion) {
		err = fmt.Errorf("memdev %s (%s): %w", s, memdev, err)
	}
	if err != nil {
		return "", "", false, err
	}
	whole, err := e.wholeDevice(ctx, req, region, kernel.DriverDeviceDax)
	switch {
	case err != nil && again:
		return "", "", false, fmt.Errorf("memdev %s (%s): setting up kept %s: %w", s, memdev, region, err)
	case err != nil:
		return "", "", false, err
	case created:
		e.logCreated(memdev, req.Serial, region, whole, bs, start)
	case again:
		klog.Infof("engine: local memdev %s (%s): set up kept %s (devdax, dax %s, NUMA node %d) in %s", s, memdev, region, whole,
			e.k.TargetNode(whole), since(start))
	}
	unprobed := false
	if reg = ownRegion(e.records(), req.Serial, state.RegionRAM); reg != nil && !reg.Probed {
		// The probe writes to the memory, so it must run before a claim
		// uses the region. A Prepare without the probe takes the region
		// into use, and no later Prepare may probe it.
		if unprobed = e.probeAsked(req); !unprobed {
			err = e.commitProbed(ctx, region)
		}
	}
	return region, whole, created || again || unprobed, err
}

// remakeAliased releases the region of a local memdev whose memory aliases
// (aliased distinct bytes), so that the caller can make a region of the
// usable size. It fails if the engine made the region again already (try)
// or a region of another memdev lies above it.
func (e *Engine) remakeAliased(ctx context.Context, req *GrantRequest, memdev, region string, aliased uint64, try int) error {
	s := req.Serial.String()
	if try > 0 {
		return fmt.Errorf("memdev %s (%s): %s of %d bytes still aliases", s, memdev, region, aliased)
	}
	above, err := e.destroyAliased(ctx, req, memdev, region)
	if err != nil {
		return fmt.Errorf("memdev %s (%s): destroying aliased %s: %w", s, memdev, region, err)
	}
	if len(above) > 0 {
		return &aliasedBelowError{memdev: memdev, serial: req.Serial, region: region, usable: aliased}
	}
	klog.Infof("engine: local memdev %s (%s): destroyed aliased %s, creating a region of %d bytes", s, memdev, region, aliased)
	return nil
}

// logCreated logs the new region of a local memdev. It warns when the region
// does not start at a boundary of the memory blocks of bs bytes.
func (e *Engine) logCreated(memdev string, serial state.Serial, region, whole string, bs uint64, start time.Time) {
	s := serial.String()
	klog.Infof("engine: local memdev %s (%s): created %s (devdax, dax %s, NUMA node %d) in %s", s, memdev, region, whole,
		e.k.TargetNode(whole), since(start))
	if r, err := e.k.RegionRange(region); err == nil && bs > 0 && r.Start%bs != 0 {
		usable, end := uint64(0), (r.End+1)/bs*bs
		if start := roundUp(r.Start, bs); end > start {
			usable = end - start
		}
		klog.Warningf("engine: local memdev %s (%s): %s at %v does not start at a memory block boundary (block size %d): slices use only its %d bytes of whole blocks",
			s, memdev, region, r, bs, usable)
	}
}

// destroyAliased releases in order the region of a local memdev whose
// memory aliases, so that the caller can make a smaller region. It returns
// the regions of other memdevs above it that refused the release. Then it
// keeps the region for the claim (KEPT, not set up).
func (e *Engine) destroyAliased(ctx context.Context, req *GrantRequest, memdev, region string) ([]string, error) {
	var above []string
	if err := e.locked(func() error {
		var err error
		above, err = e.k.DestroyRegionInOrder(ctx, memdev, region)
		return err
	}); err != nil {
		return nil, err
	}
	if len(above) > 0 {
		return above, e.keepMemdev(ctx, req.Serial, state.TriggerPrepare, true)
	}
	return nil, e.commit(ctx, func(r *state.Records) error { return dropRegion(r, state.RegionRef(region), state.TriggerPrepare) })
}

// localKindError is the error of a local grant on a memdev that other
// claims' grants use in another way.
type localKindError struct {
	memdev       string
	serial       state.Serial
	claims       []string
	how, refusal string
}

// Error returns the refusal as text.
func (e *localKindError) Error() string {
	return fmt.Sprintf("memdev %s (%s): used %s by claims %v; %s", e.serial.String(), e.memdev, e.how, e.claims, e.refusal)
}

// checkLocalKind returns an error when grants of other claims use the
// request's local memdev in another way than the request asks (local,
// local-shared, local-persistent, where a persistent memdev may be shared or
// not). A memdev that no grant uses, but whose region fits another way, is
// first released as an idle memdev. A persistent memdev is released only
// when nothing holds its block device.
func (e *Engine) checkLocalKind(ctx context.Context, req *GrantRequest) error {
	if req.Asked.Source != state.SourceLocal {
		return nil
	}
	r := e.records()
	m := r.Memdev(req.Serial)
	if m == nil || m.Source != state.SourceLocal {
		return nil
	}
	persistent, shared := req.Asked.Kind.Persistent(), req.Facts.Shared
	if req.Asked.Kind.Shared() {
		shared = true
	}
	if m.Facts.Persistent == persistent && m.Facts.Shared == shared {
		return nil
	}
	memdev := e.memdevName(req.Serial)
	if claims := otherClaims(m, req.Ref.Claim); len(claims) > 0 {
		how, refusal := kindConflict(m.Facts, persistent, shared)
		return &localKindError{memdev: memdev, serial: req.Serial, claims: claims, how: how, refusal: refusal}
	}
	if len(m.Grants) > 0 || len(m.Regions) == 0 || m.Facts.Persistent == persistent && persistent {
		// The claim's own grants hold the memdev, or the memdev is persistent
		// and the request changes only whether it is shared. The region
		// stays.
		return nil
	}
	// The request tells whether the memdev is configured shared now.
	return e.releaseIdle(ctx, m, e.idleKind(m, shared), time.Now(), state.TriggerPrepare)
}

// kindConflict returns how the grants of a local memdev with the facts f
// use it, and why a request (persistent, shared) cannot use it in that way.
// Both are words for the refusal message, based on the kinds of the
// DeviceClasses.
func kindConflict(f state.MemdevFacts, persistent, shared bool) (string, string) {
	used := state.KindOf(state.SourceLocal, f.Shared, f.Persistent)
	if f.Persistent && persistent {
		return fmt.Sprintf("as a %s %s device", sharedWord(f.Shared), used), fmt.Sprintf("it is %s now (sharedMemdevs)", sharedWord(shared))
	}
	return fmt.Sprintf("as a %s device", used), fmt.Sprintf("a %s request cannot use it", state.KindOf(state.SourceLocal, shared, persistent))
}

// sharedWord returns "shared" or "not shared".
func sharedWord(shared bool) string {
	if shared {
		return "shared"
	}
	return "not shared"
}

// otherClaims returns the claims of the memdev's grants, except the claim
// uid, in ascending order.
func otherClaims(m *state.Memdev, uid string) []string {
	var out []string
	for _, ref := range m.Grants {
		if ref.Claim != uid && !slices.Contains(out, ref.Claim) {
			out = append(out, ref.Claim)
		}
	}
	slices.Sort(out)
	return out
}

// roundUp returns v rounded up to a multiple of step (v if step is 0).
func roundUp(v, step uint64) uint64 {
	if step == 0 || v%step == 0 {
		return v
	}
	return (v/step + 1) * step
}

// addSlice makes the dax device of a memdev slice for a grant and returns
// the device name and size. The device is the unused Whole device daxN.0 or
// the seed, resized. Otherwise it is a new device that the kernel places
// first-fit. If first-fit crossed a block boundary, the device goes on the
// first whole free blocks instead. The function records the device UNBOUND
// with the grant as its user. It returns an error if it cannot read the new
// device, and the rollback deletes the device.
func (e *Engine) addSlice(ctx context.Context, req *GrantRequest, memdev, region string, bs uint64) (string, uint64, error) {
	first, size, err := e.sliceRoom(req, memdev, region, bs)
	if err != nil {
		return "", 0, err
	}
	start := time.Now()
	dax := first
	if first != "" {
		err = e.locked(func() error { return e.k.ResizeDaxDevice(ctx, first, size) })
	} else {
		err = e.locked(func() error {
			var err error
			dax, err = e.k.CreateDaxDevice(ctx, region, size)
			return err
		})
	}
	if err != nil {
		return "", 0, err
	}
	if err := e.commit(ctx, func(r *state.Records) error { return sliceRecord(r, req.Ref, region, dax, first != "") }); err != nil {
		return "", 0, e.deleteUnrecorded(ctx, region, dax, err)
	}
	aligned, err := e.alignSlice(ctx, req, memdev, region, dax, size, bs)
	if err != nil {
		return "", 0, err
	}
	info, err := e.k.DaxDevice(aligned)
	if err != nil {
		return "", 0, err
	}
	dev := state.DevNumbers{Major: info.Major, Minor: info.Minor}
	if err := e.commit(ctx, func(r *state.Records) error { return sizedSlice(r, req.Ref, region, aligned, size, dev) }); err != nil {
		return "", 0, err
	}
	klog.Infof("engine: local memdev %s (%s): claim %s: created slice %s mode %s size %d at %v in %s",
		req.Serial.String(), memdev, req.Ref.Claim, aligned, req.Asked.Mode, size, info.Ranges, since(start))
	return aligned, size, nil
}

// sliceRoom returns the device that a memdev slice for a grant reuses and
// the size of the slice. The device is the unused daxN.0 that kmem does not
// have, or "" for a new device. The size is the asked size rounded up to the
// memory block size bs and the align of the dax region. It returns an error
// when the region has no room, or when it cannot read the size of daxN.0.
func (e *Engine) sliceRoom(req *GrantRequest, memdev, region string, bs uint64) (string, uint64, error) {
	dr, err := e.k.DaxRegion(region)
	if err != nil {
		return "", 0, err
	}
	size := req.Asked.Size
	if s := roundUp(roundUp(size, bs), dr.Align); s != size {
		klog.Warningf("engine: local memdev %s (%s): claim %s: slice of %d bytes rounded up to %d (memory block size %d, align %d)",
			req.Serial.String(), memdev, req.Ref.Claim, size, s, bs, dr.Align)
		size = s
	}
	reg := e.records().Region(state.RegionRef(region))
	first := ""
	avail := dr.Available
	for _, dax := range dr.Devices {
		d := reg.DaxDevice(dax)
		if strings.HasSuffix(dax, ".0") && d != nil && len(d.Users) == 0 && e.k.DaxDriver(dax) != kernel.DriverKmem {
			first = dax
			cur, err := e.k.DaxDeviceSize(dax)
			if err != nil {
				return "", 0, fmt.Errorf("%s: size: %w", dax, err)
			}
			avail += cur
		}
	}
	if avail < size {
		klog.Errorf("engine: local memdev %s (%s): %d bytes free in %s, a slice needs %d: claims allocated more than the capacity?",
			req.Serial.String(), memdev, avail, region, size)
		return "", 0, fmt.Errorf("%w for the slice: %d bytes free in %s, the slice needs %d", kernel.ErrNoRoom, avail, region, size)
	}
	return first, size, nil
}

// sizedSlice records the dax device of a placed slice as UNBOUND, with its
// size and device numbers and the grant as its user.
func sizedSlice(r *state.Records, ref state.GrantRef, region, dax string, size uint64, dev state.DevNumbers) error {
	d := r.Region(state.RegionRef(region)).DaxDevice(dax)
	if d.State == state.DaxCreating {
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxUnbound, state.TriggerPrepare); err != nil {
			return err
		}
	}
	d.Size, d.Users, d.Dev = size, []state.GrantRef{ref}, dev
	return nil
}

// sliceRecord records the dax device of a new slice. The device is the Whole
// device daxN.0 resized (DEVICE_DAX -> UNBOUND, which stops it being the
// Whole device), the seed sized again, or a new device (NONE -> CREATING).
func sliceRecord(r *state.Records, ref state.GrantRef, region, dax string, reused bool) error {
	reg := r.Region(state.RegionRef(region))
	d := reg.DaxDevice(dax)
	if d == nil {
		reg.DaxDevices = append(reg.DaxDevices, state.DaxDevice{Name: dax, State: state.DaxNone})
		d = &reg.DaxDevices[len(reg.DaxDevices)-1]
	}
	switch {
	case reused && (d.State == state.DaxDeviceDax || d.State == state.DaxSeed):
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxUnbound, state.TriggerPrepare); err != nil {
			return err
		}
		d.Whole, d.Driver = false, ""
	case d.State == state.DaxNone:
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxCreating, state.TriggerPrepare); err != nil {
			return err
		}
	}
	d.Users = []state.GrantRef{ref}
	if g := r.Grant(ref); g != nil {
		g.Got.Region, g.Got.Dax = state.RegionRef(region), dax
	}
	return nil
}

// alignSlice returns the dax device of a slice of size bytes whose memory
// is on whole memory blocks of bs bytes. The device is dax, or a new device
// that replaces dax and takes the first whole free blocks of the region in
// address order.
func (e *Engine) alignSlice(ctx context.Context, req *GrantRequest, memdev, region, dax string, size, bs uint64) (string, error) {
	ranges, err := e.k.DaxDeviceRanges(dax)
	if err != nil {
		return dax, err
	}
	aligned := len(ranges) > 0
	for _, r := range ranges {
		aligned = aligned && r.Aligned(bs)
	}
	if aligned {
		return dax, nil
	}
	klog.Warningf("engine: local memdev %s (%s): claim %s: slice %s at %v is not aligned to the memory block size %d, placing it explicitly",
		req.Serial.String(), memdev, req.Ref.Claim, dax, ranges, bs)
	if err := e.locked(func() error { return e.k.DeleteDaxDevice(ctx, region, dax) }); err != nil {
		return dax, err
	}
	if err := e.commit(ctx, func(r *state.Records) error { return deletedSlice(r, req.Ref, region, dax) }); err != nil {
		return "", err
	}
	gaps, err := e.k.RegionFreeGaps(region)
	if err != nil {
		return "", err
	}
	whole := blockRanges(gaps, size, bs)
	if whole == nil {
		return "", fmt.Errorf("%w for the slice: no %d bytes of whole free memory blocks in %s (free %v, memory block size %d)", kernel.ErrNoRoom, size, region, gaps, bs)
	}
	var placed string
	if err := e.locked(func() error {
		var err error
		placed, err = e.k.CreateDaxDeviceRanges(ctx, region, whole)
		return err
	}); err != nil {
		return "", err
	}
	if err := e.commit(ctx, func(r *state.Records) error { return sliceRecord(r, req.Ref, region, placed, false) }); err != nil {
		return "", e.deleteUnrecorded(ctx, region, placed, err)
	}
	return placed, nil
}

// deleteUnrecorded deletes the dax device of a slice whose record did not
// commit, and returns err. For daxN.0, which the kernel never deletes, it
// sets the size to 0. Otherwise the device would keep the memory of the
// slice while the region stays. The function logs a failed deletion. Then
// the next start deletes the device (deleteUnowned).
func (e *Engine) deleteUnrecorded(ctx context.Context, region, dax string, err error) error {
	if derr := e.locked(func() error { return e.k.DeleteDaxDevice(ctx, region, dax) }); derr != nil {
		klog.Errorf("engine: %s: deleting %s, whose record did not commit: %v", region, dax, derr)
	}
	return err
}

// deletedSlice records the dax device of a slice whose placement failed as
// deleted. The record becomes the seed for daxN.0, else it is dropped.
func deletedSlice(r *state.Records, ref state.GrantRef, region, dax string) error {
	reg := r.Region(state.RegionRef(region))
	d := reg.DaxDevice(dax)
	if d == nil {
		return nil
	}
	d.Users = nil
	if g := r.Grant(ref); g != nil && g.Got.Dax == dax {
		g.Got.Dax = ""
	}
	if strings.HasSuffix(dax, ".0") {
		d.Size = 0
		return fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxSeed, state.TriggerPrepare)
	}
	if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxNone, state.TriggerPrepare); err != nil {
		return err
	}
	removeRecord(&reg.DaxDevices, func(x *state.DaxDevice) bool { return x.Name == dax })
	return nil
}

// blockRanges returns the parts of the ranges that are whole memory blocks
// of bs bytes, in address order, up to size bytes. It returns nil if the
// ranges have fewer bytes.
func blockRanges(ranges []kernel.Range, size, bs uint64) []kernel.Range {
	var out []kernel.Range
	for _, r := range ranges {
		start, end := roundUp(r.Start, bs), (r.End+1)/bs*bs
		if start >= end || size == 0 {
			continue
		}
		n := min(end-start, size)
		out = append(out, kernel.Range{Start: start, End: start + n - 1})
		size -= n
	}
	if size > 0 {
		return nil
	}
	return out
}

// onlineSlice binds the dax device of a mode numa slice to kmem, onlines
// its memory blocks movable and returns the memory's NUMA node. If the dax
// device tells the node, the function fences the node before the memory
// goes online. Otherwise it fences the node right after.
func (e *Engine) onlineSlice(ctx context.Context, req *GrantRequest, memdev, region, dax string, size, bs uint64) (int, error) {
	start := time.Now()
	fenced := e.k.TargetNode(dax)
	e.fence(ctx, fenced)
	if err := e.locked(func() error { return e.k.BindDax(ctx, dax, kernel.DriverKmem) }); err != nil {
		return -1, err
	}
	if err := e.commit(ctx, func(r *state.Records) error {
		return bindRecord(r.Region(state.RegionRef(region)).DaxDevice(dax), kernel.DriverKmem)
	}); err != nil {
		return -1, err
	}
	// The request may have no deadline, and the wait holds the queue of the
	// memdev, so bound it as wholeDevice bounds its wait.
	wctx, cancel := context.WithTimeout(ctx, e.settle(req.Asked.Source))
	defer cancel()
	if err := e.k.WaitDaxBlocks(wctx, dax); err != nil {
		return -1, err
	}
	blocks, err := e.k.DaxDeviceBlocks(dax, bs)
	if err != nil {
		return -1, err
	}
	node, err := e.onlineMemory(ctx, region, dax, blocks, fenced, func(node int) {
		klog.V(3).Infof("engine: local memdev %s (%s): claim %s: NUMA node %d of %s known only after onlining, fencing it late",
			req.Serial.String(), memdev, req.Ref.Claim, node, dax)
	})
	switch {
	case err != nil:
		return -1, err
	case node < 0:
		return -1, fmt.Errorf("cannot find the NUMA node of %s", dax)
	}
	klog.Infof("engine: local memdev %s (%s): claim %s: onlined slice %s mode %s size %d blocks %v NUMA node %d in %s",
		req.Serial.String(), memdev, req.Ref.Claim, dax, req.Asked.Mode, size, blocks, node, since(start))
	return node, nil
}

// bindSlice binds the dax device of a mode dax slice to device_dax and
// zeroes it.
func (e *Engine) bindSlice(ctx context.Context, req *GrantRequest, memdev, region, dax string, size uint64) error {
	if err := e.locked(func() error { return e.k.BindDax(ctx, dax, kernel.DriverDeviceDax) }); err != nil {
		return err
	}
	major, minor, err := e.k.DaxDevNumbers(dax)
	if err != nil {
		return err
	}
	dev := state.DevNumbers{Major: major, Minor: minor}
	if err := e.commit(ctx, func(r *state.Records) error {
		d := r.Region(state.RegionRef(region)).DaxDevice(dax)
		d.Dev = dev
		return bindRecord(d, kernel.DriverDeviceDax)
	}); err != nil {
		return err
	}
	start := time.Now()
	if err := e.k.Zero(ctx, dax); err != nil {
		// The error already says "zeroing daxN.M: ...".
		return err
	}
	klog.Infof("engine: local memdev %s (%s): claim %s: zeroed slice %s mode %s size %d in %s",
		req.Serial.String(), memdev, req.Ref.Claim, dax, req.Asked.Mode, size, since(start))
	return nil
}

// logReleased logs the release of a grant of a local memdev with the claims
// that are left. For a shared memdev it logs at every release except the
// recovery, because the start logs what the recovery keeps. For a persistent
// memdev it logs when claims are left. At the recovery it logs that the
// claim is not prepared.
func (e *Engine) logReleased(g *state.Grant, release Release) {
	m := e.records().Memdev(g.Serial)
	if g.Asked.Source != state.SourceLocal || m == nil {
		return
	}
	memdev, s, claim := e.memdevName(g.Serial), g.Serial.String(), g.Ref.Claim
	left := otherClaims(m, claim)
	if left == nil {
		left = []string{}
	}
	switch {
	case release == ReleaseRecovery && g.Asked.Kind.Shared():
		klog.Infof("engine: local memdev %s (%s): claim %s of the shared device is not prepared, dropping it", s, memdev, claim)
	case release == ReleaseRecovery && g.Asked.Kind.Persistent():
		klog.Infof("engine: local memdev %s (%s): claim %s of the persistent device is not prepared, dropping it", s, memdev, claim)
	case release == ReleaseRecovery:
		klog.Infof("engine: local memdev %s (%s): claim %s is not prepared, releasing it", s, memdev, claim)
	case g.Asked.Kind.Shared():
		dax := ""
		if reg := ownRegion(e.records(), g.Serial, state.RegionRAM); reg != nil {
			dax = reg.FirstDax()
		}
		klog.Infof("engine: local memdev %s (%s): claim %s: released shared %s, claims left %v", s, memdev, claim, dax, left)
	case g.Asked.Kind.Persistent() && len(left) > 0:
		dev := ""
		if g.Got.BlockDevice != nil {
			dev = g.Got.BlockDevice.Name
		}
		klog.Infof("engine: local memdev %s (%s): claim %s: released persistent %s, claims left %v", s, memdev, claim, dev, left)
	}
}

// keptIdle logs the region of a local shared memdev that the release keeps
// for the idle memdev. It does not log at the recovery, because the start
// logs what it keeps.
func (e *Engine) keptIdle(g *state.Grant, memdev string, decision Decision, release Release) {
	if decision != KeepIdle || g.Asked.Source != state.SourceLocal || release == ReleaseRecovery {
		return
	}
	if reg := ownRegion(e.records(), g.Serial, state.RegionRAM); reg != nil {
		klog.Infof("engine: local memdev %s (%s): keeping %s and %s of the idle shared device", g.Serial.String(), memdev, reg.Ref(), reg.FirstDax())
	}
}

// deleteSlice deletes the dax device of a grant. If the grant has its own
// device, a slice of an unshared memdev, the function offlines and deletes
// the device. Otherwise it removes the grant from the users of the shared
// device. If the region of the grant lies on another memdev now
// (regionOfOther), it drops the record of the region and does not touch the
// device. If it cannot read the memdev of the region, it returns an error
// and does not touch the device either.
func (e *Engine) deleteSlice(ctx context.Context, g *state.Grant, trigger state.Trigger) error {
	if g.Got.Region == "" || g.Got.Dax == "" {
		return nil
	}
	reg := e.records().Region(g.Got.Region)
	if reg == nil {
		return nil
	}
	d := reg.DaxDevice(g.Got.Dax)
	if d == nil {
		return nil
	}
	if own := !d.Whole && len(d.Users) == 1 && d.Users[0] == g.Ref; !own {
		// A shared device: the grant leaves its users when it is released.
		return nil
	}
	region, dax := string(g.Got.Region), g.Got.Dax
	memdev := e.memdevName(g.Serial)
	if ri, err := e.k.Region(region); err == nil {
		other, err := e.regionOfOther(g.Got.Region, ri)
		if err != nil {
			return fmt.Errorf("memdev %s (%s): deleting slice %s: %w", g.Serial.String(), memdev, dax, err)
		}
		if other {
			// Another tool removed our region and the kernel gave its
			// name to a region of another memdev. Its dax devices are
			// not ours.
			klog.Warningf("engine: %s lies on another memdev now, so slice %s is not ours: dropping its record and leaving the region alone", region, dax)
			return e.commit(ctx, func(r *state.Records) error { return dropRegion(r, g.Got.Region, trigger) })
		}
	}
	logStep := func(step string, start time.Time, details string) {
		klog.Infof("engine: local memdev %s (%s): claim %s: %s slice %s mode %s size %d%s in %s",
			g.Serial.String(), memdev, g.Ref.Claim, step, dax, g.Asked.Mode, d.Size, details, since(start))
	}
	start := time.Now()
	blocks, err := e.offlineDax(ctx, dax)
	if err != nil {
		return fmt.Errorf("memdev %s (%s): deleting slice %s: %w", g.Serial.String(), memdev, dax, err)
	}
	if len(blocks) > 0 {
		logStep("offlined", start, fmt.Sprintf(" blocks %v", blocks))
	}
	start = time.Now()
	if err := e.locked(func() error { return e.k.DeleteDaxDevice(ctx, region, dax) }); err != nil {
		return fmt.Errorf("memdev %s (%s): deleting slice %s: %w", g.Serial.String(), memdev, dax, err)
	}
	logStep("deleted", start, "")
	return e.commit(ctx, func(r *state.Records) error { return deletedOwnSlice(r, g.Ref, g.Got.Region, dax, trigger) })
}

// offlineDax offlines the memory blocks of the dax device dax, under the
// engine lock, when kmem or no driver has the device. It returns the
// offlined blocks. The kernel cannot remove online memory, so an unbind of
// kmem leaves such memory online on the unbound device.
func (e *Engine) offlineDax(ctx context.Context, dax string) ([]int, error) {
	driver := e.k.DaxDriver(dax)
	if driver != kernel.DriverKmem && driver != "" {
		return nil, nil
	}
	bs, err := e.k.BlockSize()
	var blocks []int
	if err == nil {
		blocks, err = e.k.DaxDeviceBlocks(dax, bs)
	}
	if driver == "" && errors.Is(err, os.ErrNotExist) {
		return nil, nil // no such device
	}
	if err == nil {
		err = e.locked(func() error { return e.k.OfflineBlocks(blocks) })
	}
	if err != nil {
		return nil, fmt.Errorf("cannot offline its memory (in use?): %w", err)
	}
	return blocks, nil
}

// deletedOwnSlice records the deletion of a grant's own dax device. A device
// that a cut Prepare made is dropped (CREATING -> NONE). Another device
// becomes the seed (daxN.0) or is dropped.
func deletedOwnSlice(r *state.Records, ref state.GrantRef, region state.RegionRef, dax string, trigger state.Trigger) error {
	reg := r.Region(region)
	d := reg.DaxDevice(dax)
	if rg := r.Grant(ref); rg != nil {
		rg.Got.Dax = ""
	}
	if d.State == state.DaxCreating {
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxNone, trigger); err != nil {
			return err
		}
		removeRecord(&reg.DaxDevices, func(x *state.DaxDevice) bool { return x.Name == dax })
		return nil
	}
	d.Users = nil
	if strings.HasSuffix(dax, ".0") {
		d.Driver, d.Size, d.Dev = "", 0, state.DevNumbers{}
		return fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxSeed, trigger)
	}
	if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxNone, trigger); err != nil {
		return err
	}
	removeRecord(&reg.DaxDevices, func(x *state.DaxDevice) bool { return x.Name == dax })
	return nil
}
