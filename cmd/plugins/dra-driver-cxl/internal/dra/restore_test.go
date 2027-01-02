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
	"os"
	"path/filepath"
	"syscall"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// unrestore unmounts the node mount mnt of a prepared claim in mode fs and
// makes mounts of the block device dev fail. Then it restarts the drivers,
// so the claim becomes PREPARED_UNRESTORED. It returns the reason that the
// recovery gives for the unrestored grant (result 0).
func (e *driverEnv) unrestore(p *Plugin, uid, mnt, dev string) error {
	e.t.Helper()
	mustOK(e.t, e.k.Kernel().Unmount(mnt))
	e.k.SetMountError(dev, syscall.EIO, "")
	rec := e.restart()
	p = e.pluginOf(p.Name() == device.DriverName)
	e.wantState(p, uid, state.PreparationUnrestored)
	why := rec.Why[state.GrantRef{Claim: uid}]
	if why == nil {
		e.t.Fatalf("no reason of the unrestored grant of %s: %+v", uid, rec)
	}
	if e.cdiDevice(p, "claim-"+uid+"-0") != nil {
		e.t.Fatal("a CDI device of an unrestored claim")
	}
	if got := p.Unrestored()[uid]; got == nil || got.Error() != why.Error() {
		e.t.Fatalf("unrestored %v, expected %v", got, why)
	}
	return why
}

// TestRestoreLocal checks a cxl.nri.io claim whose node mount the start
// could not mount again. The claim has no CDI device, and the driver logs
// that at the start. A repeated Prepare that fails keeps the claim
// unrestored. A repeated Prepare that mounts the node mount again gives the
// claim its CDI device back.
func TestRestoreLocal(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{pmemSpec()})
	dev := e.formatPmem(serialPmem, "ext4")
	claim := localClaim("r1", pmemDev, -1, cfgFsRO)
	e.mustPrepare(e.local, claim)
	mnt := filepath.Join(e.dir, "mounts", "c100f5e1-direct")
	logs := klogCapture(t)
	why := e.unrestore(e.local, "r1", mnt, dev)
	wantLogText(t, logs(), "cxl.nri.io: claim demo/claim-r1 (r1) has no CDI device: node mount \""+mnt+"\": "+why.Error()+
		"; a new container of it fails on its CDI device, its Prepare again tries to mount it again, its Unprepare releases the device")
	res := e.prepare(e.local, claim)
	if want := "cxl.nri.io: claim demo/claim-r1: memdev 0xc100f5e1: its node mount " + mnt + " is not mounted and cannot be restored: " +
		why.Error() + "; unprepare the claim (delete its pods) to prepare it anew"; res.Err == nil || res.Err.Error() != want {
		t.Fatalf("error %v, expected %q", res.Err, want)
	}
	e.wantState(e.local, "r1", state.PreparationUnrestored)
	e.k.SetMountError(dev, nil, "")
	e.mustPrepare(e.local, claim)
	e.wantState(e.local, "r1", state.PreparationPrepared)
	log := logs()
	wantLogText(t, log, "cxl.nri.io: claim demo/claim-r1 (r1) has its CDI devices again (it had none: "+why.Error()+"); restored: ["+mnt+"]")
	if e.cdiDevice(e.local, "claim-r1-0") == nil || e.local.Unrestored()["r1"] != nil {
		t.Fatalf("not restored: %v", e.local.Unrestored())
	}
	e.mustUnprepare(e.local, "r1")
	e.wantClean()
}

// TestRestorePool checks a pool driver claim whose node mount the start
// could not mount again. Unprepare of the unrestored claim releases it.
func TestRestorePool(t *testing.T) {
	e := newDriverEnv(t, nil, poolPmemSpec(serialPoolP))
	dev := e.formatPmem(serialPoolP, "erofs")
	claim := poolClaim("r1", "llm0", poolPmemData, cfgFsRO)
	e.mustPrepare(e.pool, claim)
	mnt := filepath.Join(e.poolDir, "mounts", "c1af0001-direct")
	logs := klogCapture(t)
	why := e.unrestore(e.pool, "r1", mnt, dev)
	log := logs()
	wantLogText(t, log, "cxl-pool.nri.io: claim demo/claim-r1 (r1) has no CDI device: node mount \""+mnt+"\": "+why.Error()+
		"; a new container of it fails on its CDI device, its Prepare again tries to mount it again, its Unprepare releases the device")
	wantLogText(t, log, "cxl-pool.nri.io: loaded 1 prepared claims")
	wantErrText(t, e.prepare(e.pool, claim).Err, "cxl-pool.nri.io: claim demo/claim-r1: ")
	e.wantState(e.pool, "r1", state.PreparationUnrestored)
	e.k.SetMountError(dev, nil, "")
	e.mustPrepare(e.pool, claim)
	e.wantState(e.pool, "r1", state.PreparationPrepared)
	wantLogText(t, logs(), "cxl-pool.nri.io: claim demo/claim-r1 (r1) has its CDI devices again (it had none: "+why.Error()+"); restored: ["+mnt+"]")
	if e.cdiDevice(e.pool, "claim-r1-0") == nil {
		t.Fatal("no CDI device after the remount")
	}
	// Make the claim unrestored again. Then Unprepare releases it.
	_ = e.unrestore(e.pool, "r1", mnt, dev)
	e.mustUnprepare(e.pool, "r1")
	e.k.SetMountError(dev, nil, "")
	e.wantClean()
}

// TestRemountCompanion checks a companion claim in mode fs that lost its
// node mount and its lease bind. A repeated Prepare fails without telling
// the broker while the device cannot be mounted. After the device mounts,
// the Prepare binds the lease again before the broker hears of the
// companion again.
func TestRemountCompanion(t *testing.T) {
	e := newDriverEnv(t, nil, poolPmemSpec(serialPoolP))
	dev := e.formatPmem(serialPoolP, "erofs")
	_, hooks := e.lending()
	hooks.fsDir, hooks.name = filepath.Join(e.leaseFsRoot(), "l1"), "models"
	target := filepath.Join(hooks.fsDir, hooks.name)
	claim := companion(poolClaim("c1", "llm0", poolPmemData, cfgFsRO), "l1")
	e.mustPrepare(e.pool, claim)
	mnt := filepath.Join(e.poolDir, "mounts", "c1af0001-direct")
	mustOK(t, e.k.Kernel().Unmount(target))
	e.takeEvents()
	logs := klogCapture(t)
	why := e.unrestore(e.pool, "c1", mnt, dev)
	wantErrText(t, e.prepare(e.pool, claim).Err, "cxl-pool.nri.io: claim demo/cxl-lease-l1: memdev 0xc1af0001: its node mount "+mnt+
		" is not mounted and cannot be restored: "+why.Error()+"; unprepare the claim (delete its pods) to prepare it anew")
	e.wantState(e.pool, "c1", state.PreparationUnrestored)
	e.wantEvents("unrestored")
	e.k.SetMountError(dev, nil, "")
	e.mustPrepare(e.pool, claim)
	e.wantState(e.pool, "c1", state.PreparationPrepared)
	e.wantEvents("remounted", "lending l1 cxl-lease-l1", "prepared l1")
	wantLogText(t, logs(), "cxl-pool.nri.io: claim demo/cxl-lease-l1 (c1) has its lease binds again (it had none: "+why.Error()+"); restored: ["+mnt+"]")
	if mi, err := e.k.Kernel().Mounted(target); err != nil || mi == nil {
		t.Fatalf("lease bind %s not mounted again: %v", target, err)
	}
	e.mustUnprepare(e.pool, "c1")
	e.wantClean()
}

// TestRestoreTwoClaims checks two claims that share one node mount that the
// start could not mount again. A repeated Prepare of one claim mounts the
// node mount again for both, and both claims get their CDI devices back.
func TestRestoreTwoClaims(t *testing.T) {
	for _, local := range []bool{true, false} {
		e := newDriverEnv(t, []fake.MemdevSpec{pmemSpec()}, poolPmemSpec(serialPoolP))
		p := e.pluginOf(local)
		t.Run(p.Name(), func(t *testing.T) {
			e.t = t
			serial, typ, mnt := uint64(serialPoolP), "erofs", filepath.Join(e.poolDir, "mounts", "c1af0001-direct")
			claim := func(uid string) *resourcev1.ResourceClaim { return poolClaim(uid, "llm0", poolPmemData, cfgFsRO) }
			if local {
				serial, typ, mnt = serialPmem, "ext4", filepath.Join(e.dir, "mounts", "c100f5e1-direct")
				claim = func(uid string) *resourcev1.ResourceClaim { return localClaim(uid, pmemDev, -1, cfgFsRO) }
			}
			dev := e.formatPmem(serial, typ)
			e.mustPrepare(p, claim("r1"))
			e.mustPrepare(p, claim("r2"))
			_ = e.unrestore(p, "r1", mnt, dev)
			p = e.pluginOf(local)
			e.wantState(p, "r2", state.PreparationUnrestored)
			e.k.SetMountError(dev, nil, "")
			e.mustPrepare(p, claim("r1"))
			e.wantState(p, "r1", state.PreparationPrepared)
			// The Prepare of r1 mounts the node mount again for both claims.
			e.wantState(p, "r2", state.PreparationPrepared)
			if e.cdiDevice(p, "claim-r2-0") == nil || p.Unrestored()["r2"] != nil {
				t.Fatalf("r2 is not restored: %v", p.Unrestored())
			}
			e.mustPrepare(p, claim("r2"))
			e.wantState(p, "r2", state.PreparationPrepared)
			if e.cdiDevice(p, "claim-r2-0") == nil || p.Unrestored()["r2"] != nil {
				t.Fatalf("r2 is not restored: %v", p.Unrestored())
			}
			e.mustUnprepare(p, "r1")
			e.mustUnprepare(p, "r2")
			e.wantClean()
		})
	}
}

// TestRestoreCDIFails checks two claims that share one node mount that the
// start could not mount again. The Prepare of r1 mounts the node mount for
// both claims, commits both as PREPARED, and then fails to write the CDI
// spec. The next Prepare of each claim writes the spec again, so the claim
// gets its CDI device.
func TestRestoreCDIFails(t *testing.T) {
	for _, local := range []bool{true, false} {
		e := newDriverEnv(t, []fake.MemdevSpec{pmemSpec()}, poolPmemSpec(serialPoolP))
		p := e.pluginOf(local)
		t.Run(p.Name(), func(t *testing.T) {
			e.t = t
			serial, typ, mnt := uint64(serialPoolP), "erofs", filepath.Join(e.poolDir, "mounts", "c1af0001-direct")
			claim := func(uid string) *resourcev1.ResourceClaim { return poolClaim(uid, "llm0", poolPmemData, cfgFsRO) }
			if local {
				serial, typ, mnt = serialPmem, "ext4", filepath.Join(e.dir, "mounts", "c100f5e1-direct")
				claim = func(uid string) *resourcev1.ResourceClaim { return localClaim(uid, pmemDev, -1, cfgFsRO) }
			}
			dev := e.formatPmem(serial, typ)
			e.mustPrepare(p, claim("r1"))
			e.mustPrepare(p, claim("r2"))
			_ = e.unrestore(p, "r1", mnt, dev)
			p = e.pluginOf(local)
			e.k.SetMountError(dev, nil, "")
			// Make the spec file a directory with an entry, so its write fails.
			spec := filepath.Join(e.cdiDir, p.Rules().CDISpecName())
			mustOK(t, os.RemoveAll(spec))
			mustOK(t, os.MkdirAll(filepath.Join(spec, "entry"), 0o755))
			wantErrText(t, e.prepare(p, claim("r1")).Err, p.Name()+": claim demo/claim-r1: write CDI spec "+p.Rules().CDISpecName()+": ")
			e.wantState(p, "r1", state.PreparationPrepared)
			e.wantState(p, "r2", state.PreparationPrepared)
			// Prepare again of a prepared claim fails while the spec cannot be written.
			wantErrText(t, e.prepare(p, claim("r2")).Err, p.Name()+": claim demo/claim-r2: write CDI spec "+p.Rules().CDISpecName()+": ")
			mustOK(t, os.RemoveAll(spec))
			e.mustPrepare(p, claim("r1"))
			for _, uid := range []string{"r1", "r2"} {
				if e.cdiDevice(p, "claim-"+uid+"-0") == nil {
					t.Fatalf("no CDI device of %s after its Prepare again", uid)
				}
			}
			e.mustUnprepare(p, "r1")
			e.mustUnprepare(p, "r2")
			e.wantClean()
		})
	}
}
