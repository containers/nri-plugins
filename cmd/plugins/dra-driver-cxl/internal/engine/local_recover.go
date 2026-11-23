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
	"maps"
	"path/filepath"
	"slices"
	"time"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/fsm"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// This file recovers the local memdevs at a start, after the release of the
// cut Prepares. It forgets the slices of prepared claims whose dax device is
// gone, and leaves those claims unrestored. Then it keeps or releases every
// local memdev as its use and the configuration say. It keeps a shared
// memdev while the memdev is configured shared and while claims use it. It
// releases a persistent memdev without claims in order, when nothing holds
// its block device. It releases an unshared memdev without claims.

// forgetGoneSlices forgets the dax devices of the realised grants of
// prepared claims on local memdevs when the device is gone or is not the
// recorded one. The device can differ in size, region or device numbers
// because of a reboot that the boot ids do not show, or because of another
// tool. The grant keeps its region and becomes REALISED_UNRESTORED, and its
// preparation PREPARED_UNRESTORED, so the claim has no CDI device. A grant
// whose dax device cannot be read stays as it is. The function adds the
// reasons to why, also for the grants whose slice an earlier start forgot. A
// dax device of another kind at that name then belongs to no grant. The
// function returns the error of the commit.
func (e *Engine) forgetGoneSlices(ctx context.Context, why map[state.GrantRef]error) error {
	r := e.records()
	gone := map[state.GrantRef]error{}
	for i := range r.Grants {
		g := &r.Grants[i]
		if e.sliceForgotten(r, g) {
			why[g.Ref] = fmt.Errorf("memdev %s: the slice of the grant is gone", g.Serial.String())
			continue
		}
		d := e.ownSlice(r, g)
		if d == nil {
			continue
		}
		info, err := e.k.DaxDevice(g.Got.Dax)
		if err != nil && !errors.Is(err, kernel.ErrNotFound) {
			// The device may still be the recorded one, with a pod on it.
			klog.Warningf("engine: local memdev %s (%s): claim %s: cannot read slice %s, keeping it: %v", g.Serial.String(),
				e.memdevName(g.Serial), g.Ref.Claim, g.Got.Dax, err)
			continue
		}
		if err == nil && daxIsRecorded(g, d, &info) {
			continue
		}
		klog.Warningf("engine: local memdev %s (%s): claim %s: slice %s of %d bytes is gone, dropping it", g.Serial.String(),
			e.memdevName(g.Serial), g.Ref.Claim, g.Got.Dax, d.Size)
		if g.Asked.Mode == state.ModeDax {
			klog.Warningf("engine: claim %s: no device node for the dax slice %s: the slice is gone", g.Ref.Claim, filepath.Join(e.devRoot(), g.Got.Dax))
		}
		gone[g.Ref] = fmt.Errorf("memdev %s: slice %s of %d bytes is gone", g.Serial.String(), g.Got.Dax, d.Size)
	}
	if len(gone) == 0 {
		return nil
	}
	present := map[string]bool{}
	for ref := range gone {
		g := r.Grant(ref)
		_, err := e.k.DaxDevice(g.Got.Dax)
		present[g.Got.Dax] = !errors.Is(err, kernel.ErrNotFound)
	}
	if err := e.commit(ctx, func(r *state.Records) error { return forgotSlices(r, gone, present) }); err != nil {
		return err
	}
	maps.Copy(why, gone)
	return nil
}

// daxIsRecorded returns true if the dax device info, which the kernel has
// under the name of the dax device d of the grant g, is that device. The
// device must be in the grant's region, have the recorded size and, when
// recorded, the recorded device numbers. A recreated device can have the same
// name and size but other numbers. Then a container's device node would
// point to another device.
func daxIsRecorded(g *state.Grant, d *state.DaxDevice, info *kernel.DaxDeviceInfo) bool {
	return info.Region == string(g.Got.Region) && info.Size == d.Size &&
		(d.Dev.IsZero() || (info.Major == d.Dev.Major && info.Minor == d.Dev.Minor))
}

// ownSlice returns the own dax device of a realised grant of a prepared
// claim on an unshared local memdev. It returns nil for any other grant.
func (e *Engine) ownSlice(r *state.Records, g *state.Grant) *state.DaxDevice {
	p := r.PreparationOf(g.Ref)
	if g.Asked.Source != state.SourceLocal || !e.owns(g.Asked.Source) || g.Asked.Kind != state.KindLocal || g.Got.Dax == "" ||
		!prepared(g) || p == nil || !p.Prepared() {
		return nil
	}
	reg := r.Region(g.Got.Region)
	if reg == nil {
		return nil
	}
	if d := reg.DaxDevice(g.Got.Dax); d != nil && !d.Whole {
		return d
	}
	return nil
}

// sliceForgotten tells whether an earlier start forgot the slice of the
// grant. Such a grant is an unrestored grant of a prepared claim on an
// unshared local memdev, and it has no dax device.
func (e *Engine) sliceForgotten(r *state.Records, g *state.Grant) bool {
	p := r.PreparationOf(g.Ref)
	return g.Asked.Kind == state.KindLocal && e.owns(g.Asked.Source) && g.State == state.GrantUnrestored && g.Got.Dax == "" &&
		p != nil && p.Prepared()
}

// forgotSlices records that the grants in gone have no dax device, and
// records them as REALISED_UNRESTORED and their preparations as
// PREPARED_UNRESTORED. It keeps the device record when the kernel has the
// device (present), but drops the user. It drops the device record when the
// device has no users left and the kernel does not have it.
func forgotSlices(r *state.Records, gone map[state.GrantRef]error, present map[string]bool) error {
	for ref, why := range gone {
		if err := grantUnrestored(r, ref, why); err != nil {
			return err
		}
		g := r.Grant(ref)
		reg := r.Region(g.Got.Region)
		dax := g.Got.Dax
		g.Got.Dax = ""
		d := reg.DaxDevice(dax)
		if d == nil {
			continue
		}
		d.Users = removeRef(d.Users, ref)
		if len(d.Users) > 0 || present[dax] {
			continue
		}
		if err := fsm.Apply(&state.DaxDeviceTable, &d.State, state.DaxNone, state.TriggerRecover); err != nil {
			return err
		}
		removeRecord(&reg.DaxDevices, func(x *state.DaxDevice) bool { return x.Name == dax })
	}
	return nil
}

// recoverLocal keeps or releases every local memdev, as the comment at the
// top of the file says. It logs errors.
func (e *Engine) recoverLocal(ctx context.Context) {
	if !e.owns(state.SourceLocal) {
		return
	}
	for _, m := range slices.Clone(e.records().Memdevs) {
		if m.Source != state.SourceLocal || m.State == state.MemdevGone {
			continue
		}
		var err error
		switch {
		case m.Facts.Persistent:
			err = e.recoverPersistent(ctx, &m)
		case m.Facts.Shared:
			err = e.recoverShared(ctx, &m)
		case len(m.Grants) == 0:
			err = e.releaseIdleLocal(ctx, &m)
		}
		if err != nil {
			klog.Errorf("engine: %v", err)
		}
	}
}

// localRegionNames returns the name of a local memdev's region of ours and
// of its first dax device. A missing name is "".
func (e *Engine) localRegionNames(m *state.Memdev) (string, string) {
	r := e.records()
	for _, ref := range m.Regions {
		if reg := r.Region(ref); reg != nil && reg.Ours() {
			return string(reg.Ref()), reg.FirstDax()
		}
	}
	return "", ""
}

// recoverShared keeps the region of a shared local memdev while claims use
// it. Without claims it does what the release policy says for an idle
// memdev, which keeps the region while the memdev is configured shared.
func (e *Engine) recoverShared(ctx context.Context, m *state.Memdev) error {
	region, dax := e.localRegionNames(m)
	if region == "" {
		return nil
	}
	memdev, s := e.memdevName(m.Serial), m.Serial.String()
	claims := otherClaims(m, "")
	shared := e.configuredShared(m.Serial)
	switch {
	case len(claims) == 0 && !Policy(ReleaseIdle, e.idleKind(m, shared), nil).keeps():
		klog.Infof("engine: local memdev %s (%s): not in sharedMemdevs any more, destroying its region", s, memdev)
		return e.releaseIdleLocal(ctx, m)
	case shared:
		klog.Infof("engine: local memdev %s (%s): keeping shared %s and %s, claims %v", s, memdev, region, dax, claims)
	default:
		klog.Warningf("engine: local memdev %s (%s): not in sharedMemdevs any more: keeping %s for claims %v, not publishing the memdev until they are gone",
			s, memdev, region, claims)
	}
	return nil
}

// recoverPersistent keeps the region of a persistent local memdev that
// claims use. It releases a memdev without claims as an idle memdev, in
// order. So it keeps the region while regions of other memdevs lie above
// it.
func (e *Engine) recoverPersistent(ctx context.Context, m *state.Memdev) error {
	if len(m.Grants) > 0 {
		region, _ := e.localRegionNames(m)
		klog.Infof("engine: local memdev %s (%s): keeping persistent %s, claims %v", m.Serial.String(), e.memdevName(m.Serial), region, otherClaims(m, ""))
		return nil
	}
	return e.releaseIdleLocal(ctx, m)
}

// releaseIdleLocal takes the memdev's queue and then calls
// releaseIdleQueued with the recovery trigger.
func (e *Engine) releaseIdleLocal(ctx context.Context, m *state.Memdev) error {
	leave, err := e.acquire(ctx, m.Serial)
	if err != nil {
		return err
	}
	defer leave()
	return e.releaseIdleQueued(ctx, m, state.TriggerRecover)
}

// releaseIdleQueued releases a local memdev without grants (releaseIdle).
// The caller holds the memdev's queue. The function releases the memdev
// only when nothing holds its block device. A held memdev keeps its region,
// with a warning.
func (e *Engine) releaseIdleQueued(ctx context.Context, m *state.Memdev, trigger state.Trigger) error {
	err := e.releaseIdle(ctx, m, e.idleKind(m, e.configuredShared(m.Serial)), time.Now(), trigger)
	var re *releaseError
	if errors.As(err, &re) && re.held {
		region, _ := e.localRegionNames(m)
		klog.Warningf("engine: local memdev %s (%s): keeping %s of the idle persistent device: %v", m.Serial.String(), e.memdevName(m.Serial), region, re.err)
		return nil
	}
	return err
}

// ForgetLocal forgets the records of the local memdevs with the serials
// whose region was being made. It does not touch their regions, because
// these memdevs are pool devices now. A region is being made while it is
// NOTED and no grant of the memdev got anything from it, such as a slice or
// a block device. All these grants belong to Prepares that a process stop
// cut. They go with the records.
func (e *Engine) ForgetLocal(ctx context.Context, serials []state.Serial) error {
	r := e.records()
	var forget []state.Serial
	for _, serial := range serials {
		if m := r.Memdev(serial); m == nil || m.Source != state.SourceLocal || !regionInMaking(r, m) {
			continue
		}
		memdev, _ := e.k.FindMemdev(uint64(serial))
		klog.Warningf("engine: local memdev %s (%s): its region was being created, and it is a pool device now: forgetting it without touching its regions %v",
			serial.String(), memdev, e.k.Regions(memdev))
		forget = append(forget, serial)
	}
	if len(forget) == 0 {
		return nil
	}
	return e.commit(ctx, func(r *state.Records) error {
		for _, serial := range forget {
			if err := forgetMemdev(r, serial); err != nil {
				return err
			}
		}
		return nil
	})
}

// regionInMaking tells whether the memdev has a region that is being made
// (state.Records.RegionInMaking).
func regionInMaking(r *state.Records, m *state.Memdev) bool {
	return slices.ContainsFunc(m.Regions, func(ref state.RegionRef) bool {
		reg := r.Region(ref)
		return reg != nil && r.RegionInMaking(m, reg)
	})
}

// forgetMemdev removes the record of the memdev with the serial, with its
// grants and region records.
func forgetMemdev(r *state.Records, serial state.Serial) error {
	m := r.Memdev(serial)
	for _, ref := range m.Grants {
		if g := r.Grant(ref); g != nil {
			if err := fsm.Apply(&state.GrantTable, &g.State, state.GrantNone, state.TriggerRecover); err != nil {
				return err
			}
			removeRecord(&r.Grants, func(x *state.Grant) bool { return x.Ref == ref })
		}
	}
	for _, ref := range append(slices.Clone(m.Regions), m.Hollow...) {
		reg := r.Region(ref)
		if reg == nil {
			continue
		}
		if err := fsm.Apply(&state.RegionTable, &reg.State, state.RegionNone, state.TriggerRecover); err != nil {
			return err
		}
		removeRecord(&r.Regions, func(x *state.Region) bool { return x.Ref() == ref })
	}
	m.Grants, m.Regions, m.Hollow = nil, nil, nil
	return dropMemdev(r, serial, state.TriggerRecover)
}
