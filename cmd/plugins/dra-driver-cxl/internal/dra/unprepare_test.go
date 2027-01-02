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
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel/fake"
)

// TestUnprepareUnknownDoesNotWait checks that Unprepare of an unknown claim
// returns without waiting for the Prepare of another claim. That Prepare
// can hold the memdev for a long time when it zeroes a whole shared device.
func TestUnprepareUnknownDoesNotWait(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec()})
	entered, release := make(chan struct{}), make(chan struct{})
	e.k.Before("cxl create-region", func() {
		close(entered)
		<-release
	})
	prepared := make(chan error, 1)
	go func() {
		res, err := e.local.PrepareResourceClaims(t.Context(), []*resourcev1.ResourceClaim{localClaim("u1", localDev, envBlockSize)})
		if err == nil {
			err = res["u1"].Err
		}
		prepared <- err
	}()
	select {
	case <-entered:
	case err := <-prepared:
		t.Fatalf("the Prepare ended before create-region: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		res, err := e.local.UnprepareResourceClaims(t.Context(), []kubeletplugin.NamespacedObject{{UID: "u2"}})
		if err == nil {
			err = res["u2"]
		}
		done <- err
	}()
	select {
	case err := <-done:
		close(release)
		mustOK(t, err)
	case <-time.After(time.Minute):
		close(release)
		t.Fatal("the Unprepare of an unknown claim waits for the Prepare of another claim")
	}
	mustOK(t, <-prepared)
	e.mustUnprepare(e.local, "u1")
	e.wantClean()
}

// TestUnprepareOrder checks the order of the steps in Unprepare of a
// cxl.nri.io companion claim. The driver closes the lease claim first and
// tells the broker. It commits UNPREPARING before the revoke, releases the
// memory after the revoke, and then removes the record.
func TestUnprepareOrder(t *testing.T) {
	e := lendEnv(t)
	nodes, _ := e.lending()
	e.setLeases()
	e.mustPrepare(e.local, e.companionOf(e.local))
	var atRevoke []string
	nodes.onRevoke = func(int) {
		atRevoke = append(atRevoke, string(e.stateOf(e.local, "c1")))
		if e.records().Grant(state.GrantRef{Claim: "c1"}) == nil || e.onlineBlocks() == 0 {
			atRevoke = append(atRevoke, "released")
		}
	}
	e.takeEvents()
	e.mustUnprepare(e.local, "c1")
	e.wantEvents("unprepared", "close c1 (PREPARED)", "releasing l1", "revoke pod-uid-1/app 2 l1")
	if len(atRevoke) != 1 || atRevoke[0] != string(state.PreparationUnpreparing) {
		t.Fatalf("at the revoke: %v", atRevoke)
	}
	e.wantClean()
}

// TestUnprepareRevokeFails checks that a failed revoke, or a revoke before
// the lender is set up, fails Unprepare of a companion claim of either
// driver. The claim stays UNPREPARING with its memory, and kubelet's retry
// finishes the Unprepare.
func TestUnprepareRevokeFails(t *testing.T) {
	for _, local := range []bool{true, false} {
		e := lendEnv(t)
		p := e.pluginOf(local)
		t.Run(p.Name(), func(t *testing.T) {
			e.t = t
			nodes, _ := e.lending()
			e.mustPrepare(p, e.companionOf(p))
			nodes.setErrors(nil, errFake)
			err := e.unprepare(p, "c1")
			revokeErr := "lease l1: revoking NUMA node 2 from demo/requester/app: " + errFake.Error()
			wantErrText(t, err, p.Name()+": claim demo/cxl-lease-l1: "+revokeErr)
			e.wantState(p, "c1", state.PreparationUnpreparing)
			if e.onlineBlocks() == 0 {
				t.Fatal("the memory went offline after a failed revoke")
			}
			// Nothing is released yet, so a repeated Prepare returns the result.
			e.mustPrepare(p, e.companionOf(p))
			e.wantState(p, "c1", state.PreparationUnpreparing)
			// Simulate a start, when the lender is not set up yet.
			e.lent = false
			e.restart()
			p = e.pluginOf(local)
			wantErrText(t, e.unprepare(p, "c1"), "lending is not set up yet (the driver is starting)")
			e.wantState(p, "c1", state.PreparationUnpreparing)
			nodes.setErrors(nil, nil)
			e.lend(nodes, e.hooks)
			e.mustUnprepare(p, "c1")
			e.wantClean()
		})
	}
}

// TestUnprepareReleaseFails checks that a failed release leaves the claim
// UNPREPARING with its CDI devices. A Prepare before the retry fails. The
// retry releases the claim.
func TestUnprepareReleaseFails(t *testing.T) {
	t.Run("cxl.nri.io", func(t *testing.T) {
		e := newDriverEnv(t, []fake.MemdevSpec{localSpec()})
		e.mustPrepare(e.local, localClaim("u1", localDev, envBlockSize, cfgDax))
		dax := e.records().Grant(state.GrantRef{Claim: "u1"}).Got.Dax
		e.k.FailWrite("bus/dax/devices/"+dax+"/size", syscall.EBUSY)
		wantErrText(t, e.unprepare(e.local, "u1"), "cxl.nri.io: claim demo/claim-u1: ")
		e.wantState(e.local, "u1", state.PreparationUnpreparing)
		if e.cdiDevice(e.local, "claim-u1-0") == nil {
			t.Fatal("no CDI device of an UNPREPARING claim")
		}
		if info := e.local.ClaimInfo("u1"); info == nil {
			t.Fatal("no claim info of an UNPREPARING claim")
		}
		// The dax device has no driver any more, so a repeated Prepare fails.
		if d := e.k.DaxDriver(dax); d != "" {
			t.Fatalf("driver %q", d)
		}
		res := e.prepare(e.local, localClaim("u1", localDev, envBlockSize, cfgDax))
		wantErrText(t, res.Err, "a part of its devices is released: unprepare the claim")
		e.wantState(e.local, "u1", state.PreparationUnpreparing)
		e.restart()
		e.wantState(e.local, "u1", state.PreparationUnpreparing)
		if e.cdiDevice(e.local, "claim-u1-0") == nil {
			t.Fatal("no CDI device of an UNPREPARING claim after a start")
		}
		e.mustUnprepare(e.local, "u1")
		e.wantClean()
	})
	t.Run("cxl-pool.nri.io", func(t *testing.T) {
		e := newDriverEnv(t, nil, poolPmemSpec(serialPoolP))
		e.formatPmem(serialPoolP, "erofs")
		e.mustPrepare(e.pool, poolClaim("u1", "llm0", poolPmemData, cfgFsRO))
		mnt := filepath.Join(e.poolDir, "mounts", "c1af0001-direct")
		e.k.SetBusy(mnt, true)
		err := e.unprepare(e.pool, "u1")
		wantErrText(t, err, "cxl-pool.nri.io: claim demo/claim-u1: ")
		wantErrText(t, err, "memdev 0xc1af0001: unmounting "+mnt+": device or resource busy")
		e.wantState(e.pool, "u1", state.PreparationUnpreparing)
		if e.cdiDevice(e.pool, "claim-u1-0") == nil {
			t.Fatal("no CDI device of an UNPREPARING claim")
		}
		// The release has begun, so a repeated Prepare fails.
		res := e.prepare(e.pool, poolClaim("u1", "llm0", poolPmemData, cfgFsRO))
		wantErrText(t, res.Err, "a part of its devices is released: unprepare the claim")
		e.wantState(e.pool, "u1", state.PreparationUnpreparing)
		// Retry the Unprepare of the UNPREPARING claim.
		wantErrText(t, e.unprepare(e.pool, "u1"), "busy")
		e.k.SetBusy(mnt, false)
		e.mustUnprepare(e.pool, "u1")
		e.wantClean()
	})
}

// TestUnprepareCDIFails checks that a CDI spec write failure after the
// release of a prepared claim fails Unprepare. The claim is gone, so
// kubelet's retry finds nothing to release and writes the spec.
func TestUnprepareCDIFails(t *testing.T) {
	for _, local := range []bool{true, false} {
		e := newDriverEnv(t, []fake.MemdevSpec{localSpec()}, poolSpec(serialPoolX), fake.MemdevSpec{Serial: serialPoolS, HostBridge: 24})
		p := e.pluginOf(local)
		t.Run(p.Name(), func(t *testing.T) {
			e.t = t
			claims := []*resourcev1.ResourceClaim{localClaim("u1", localDev, envBlockSize), localClaim("u2", device.DRAMDeviceName, 64*mib)}
			if !local {
				claims = []*resourcev1.ResourceClaim{poolClaim("u1", "pooled0", poolExclusiveData), poolClaim("u2", "shared0", poolSharedData)}
			}
			for _, c := range claims {
				e.mustPrepare(p, c)
			}
			if names := e.cdiNames(p); len(names) != 2 {
				t.Fatalf("CDI devices %v", names)
			}
			// Make the spec file a directory with an entry. Then the rename of
			// the written spec fails. The driver does not write a spec without
			// devices.
			spec := filepath.Join(e.cdiDir, p.Rules().CDISpecName())
			mustOK(t, os.Remove(spec))
			mustOK(t, os.MkdirAll(filepath.Join(spec, "entry"), 0o755))
			logs := klogCapture(t)
			wantErrText(t, e.unprepare(p, "u1"), p.Name()+": claim demo/claim-u1: write CDI spec "+p.Rules().CDISpecName()+": ")
			if strings.Contains(logs(), "unprepared claim") {
				t.Fatal("a failed Unprepare logged as unprepared")
			}
			if e.preparation(p, "u1") != nil {
				t.Fatal("the record of u1 is left")
			}
			mustOK(t, os.RemoveAll(spec))
			e.mustUnprepare(p, "u1")
			if names := e.cdiNames(p); !slices.Equal(names, []string{"claim-u2-0"}) {
				t.Fatalf("CDI devices after kubelet's retry %v", names)
			}
			e.mustUnprepare(p, "u2")
			e.wantClean()
		})
	}
}

// TestUnprepareFailedAfterUnmount checks Unprepare of a cxl.nri.io claim in
// mode fs that failed after the driver unmounted the node mount. The claim
// stays UNPREPARING, and its CDI device has no mount, because the mount is
// gone. The CDI spec still writes, so the next Prepare and a start
// succeed. Kubelet's retry finishes the release.
func TestUnprepareFailedAfterUnmount(t *testing.T) {
	e := newDriverEnv(t, []fake.MemdevSpec{localSpec(), pmemSpec()})
	e.formatPmem(serialPmem, "ext4")
	e.mustPrepare(e.local, localClaim("w1", pmemDev, -device.SharesUnlimited, cfgFsRW))
	mnt := e.local.ClaimInfo("w1").Devices[0].NodeMount
	e.k.FailCommand("cxl disable-region", syscall.EIO)
	wantErrText(t, e.unprepare(e.local, "w1"), "cxl.nri.io: claim demo/claim-w1: ")
	e.wantState(e.local, "w1", state.PreparationUnpreparing)
	if mi, err := e.k.Kernel().Mounted(mnt); err != nil || mi != nil {
		t.Fatalf("node mount %s: %+v %v", mnt, mi, err)
	}
	e.mustPrepare(e.local, localClaim("u2", localDev, envBlockSize))
	cd := e.cdiDevice(e.local, "claim-w1-0")
	hasEnv(t, cd, "CXL_CLAIM_w1_0=1")
	if len(cd.ContainerEdits.Mounts) != 0 {
		t.Fatalf("the CDI device of the claim mounts %+v", cd.ContainerEdits.Mounts)
	}
	e.restart()
	e.wantState(e.local, "w1", state.PreparationUnpreparing)
	if e.cdiDevice(e.local, "claim-w1-0") == nil || e.cdiDevice(e.local, "claim-u2-0") == nil {
		t.Fatalf("CDI devices after a start %v", e.cdiNames(e.local))
	}
	e.mustUnprepare(e.local, "w1")
	e.mustUnprepare(e.local, "u2")
	e.wantClean()
}
