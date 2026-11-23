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

package server

// Tests of the configuration for several pool servers on one host:
// discovery.control, slot patterns and the serial check of adoption.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/qemu"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/qemu/fake"
)

func TestDiscoveryControl(t *testing.T) {
	if _, err := ParseConfig([]byte("discovery: {control: qemu}")); err == nil || err.Error() != "discovery.control must be qmp or hmp" {
		t.Fatalf("bad discovery.control: %v", err)
	}
	// With both sockets, the server prefers qmp.
	e := newTestEnv(t, "")
	e.stop()
	e.mu.Lock()
	e.hmpSockets = true
	e.fakes["/e2e/vm1/monitor.sock"] = e.fake("vm1")
	e.mu.Unlock()
	e.start()
	if h, err := e.c.Host(ctx, "vm1"); err != nil || h.Control != "qmp" || h.State != api.HostRunning {
		t.Fatalf("default control: %+v %v", h, err)
	}

	// With control "hmp", every host uses hmp.
	e = newTestEnv(t, "discovery: {control: hmp}\n")
	h, err := e.c.Host(ctx, "vm1")
	if err != nil || h.Control != "" || h.Error != "no monitor socket" || h.State == api.HostRunning {
		t.Fatalf("hmp without an HMP socket: %+v %v", h, err)
	}
	e.stop()
	e.mu.Lock()
	e.hmpSockets = true
	e.fakes["/e2e/vm1/monitor.sock"] = e.fake("vm1")
	e.mu.Unlock()
	e.start()
	h, err = e.c.Host(ctx, "vm1")
	if err != nil || h.Control != "hmp" || h.HMP != "/e2e/vm1/monitor.sock" || h.State != api.HostRunning || h.Error != "" {
		t.Fatalf("discovery control hmp: %+v %v", h, err)
	}
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatalf("attach over hmp: %v", err)
	}
}

func slotBuses(h *api.Host) string {
	if h == nil {
		return ""
	}
	var bs []string
	for _, sl := range h.Slots {
		bs = append(bs, sl.Bus)
	}
	return strings.Join(bs, " ")
}

// TestConfigRejectsBadNamesAndDir checks that a malformed or empty name
// pattern and a relative dir are configuration errors. A malformed pattern
// would make discovery exclude every VM. An empty one would match only a VM
// without a name, and not the host name that the server gives it. A
// relative dir gives qemu a mem-path that it cannot resolve after it
// daemonizes.
func TestConfigRejectsBadNamesAndDir(t *testing.T) {
	for cfg, want := range map[string]string{
		`discovery: {names: ["["]}`: `discovery.names: invalid pattern "["`,
		`discovery: {names: [""]}`:  `discovery.names: invalid pattern ""`,
		`discovery: {slots: [""]}`:  `discovery.slots: invalid pattern ""`,
		`dir: ./pool`:               `dir must be an absolute path`,
		`dir: pool`:                 `dir must be an absolute path`,
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("config %q: error %v, expected %q", cfg, err, want)
		}
	}
}

func TestSlotPatterns(t *testing.T) {
	if _, err := ParseConfig([]byte(`discovery: {slots: ["["]}`)); err == nil || !strings.Contains(err.Error(), `invalid pattern "`) {
		t.Errorf("bad slot pattern: %v", err)
	}
	e := newTestEnv(t, `discovery: {slots: ["*_hb0"]}`+"\n")
	h1, err := e.c.Host(ctx, "vm1")
	if err != nil || slotBuses(h1) != "ds0_hb0 ds1_hb0" {
		t.Fatalf("vm1 slots %q %v", slotBuses(h1), err)
	}
	// A slot outside the patterns does not exist for this server.
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Slot: "ds0_hb1"})
	mustCode(t, err, api.CodeInvalidArgument)
	if !strings.Contains(err.Error(), `host "vm1" has no CXL slot "ds0_hb1"`) {
		t.Fatalf("unexpected error %v", err)
	}
	// The slot of the local device (ds1_hb1) does not exist either.
	_, _, err = e.c.Attach(ctx, "vm1.memdev0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeInvalidArgument)
	if !strings.Contains(err.Error(), `host "vm1" has no CXL slot "ds1_hb1" for its local device`) {
		t.Fatalf("unexpected error %v", err)
	}
	// The automatic choice takes only matching slots, even if the NUMA
	// preference points to another slot.
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", NUMANode: new(1)})
	if err != nil || a.Slot.HostBridge != "cxlhb0" {
		t.Fatalf("pooled0: %+v %v", a, err)
	}
	if a, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1"}); err != nil || a.Slot.HostBridge != "cxlhb0" {
		t.Fatalf("shared0: %+v %v", a, err)
	}
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "d3", Size: 256 << 20}); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.c.Attach(ctx, "d3", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
}

// The server adopts no device in a slot outside the slot patterns, because
// an attach would return the adopted attachment.
func TestAdoptionRespectsSlotPatterns(t *testing.T) {
	e := newTestEnv(t, `discovery: {slots: ["*_hb0"]}`+"\n")
	f1 := e.fake("vm1")
	plug := func(dev, id, bus string, size, serial uint64) {
		t.Helper()
		f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: id, Size: size, MemPath: filepath.Join(e.dir, "pool", dev+".raw"), Share: true})
		if err := f1.PlugDevice(qemu.CXLType3{ID: id, Bus: bus, VolatileMemdev: id, Serial: serial}); err != nil {
			t.Fatal(err)
		}
	}
	plug("pooled0", "fcp_pooled0.hp7", "ds0_hb1", 512<<20, 0xc1ee0001)
	// the local device in its own slot, ds1_hb1
	if err := f1.PlugDevice(qemu.CXLType3{ID: "cxl_memdev0", Bus: "ds1_hb1", VolatileMemdev: localObj, Serial: 0xc100e2e0}); err != nil {
		t.Fatal(err)
	}
	// a device in a slot that matches
	plug("shared0", "fcp_shared0.hp8", "ds0_hb0", 256<<20, 0xc1ae0000)
	e.srv.Refresh(ctx)
	as, err := e.c.Attachments(ctx, "vm1", "")
	if err != nil || len(as) != 1 || as[0].Device != "shared0" || !as[0].Adopted {
		t.Fatalf("attachments of vm1: %+v %v", as, err)
	}
}

func TestAdoptionChecksSerial(t *testing.T) {
	e := newTestEnv(t, "")
	plug := func(f *fake.Qemu, id string, serial uint64) {
		t.Helper()
		dev, _, _ := strings.Cut(strings.TrimPrefix(id, "fcp_"), ".")
		d, err := e.c.Device(ctx, dev)
		if err != nil {
			t.Fatal(err)
		}
		f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: id, Size: uint64(d.Size), MemPath: filepath.Join(e.dir, "pool", dev+".raw"), Share: true})
		t3 := qemu.CXLType3{ID: id, Bus: "ds0_hb0", VolatileMemdev: id, Serial: serial}
		if serial == 0 {
			err = f.PlugDeviceWithoutSerial(t3)
		} else {
			err = f.PlugDevice(t3)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// another pool server's device of the same name in vm1
	plug(e.fake("vm1"), "fcp_pooled0.hp7", 0xc1ee1001)
	e.srv.Refresh(ctx)
	e.srv.Refresh(ctx)
	_, err := e.attachment("pooled0", "vm1")
	mustCode(t, err, api.CodeNotFound)
	warning := "WARNING: host vm1 has qemu device fcp_pooled0.hp7 with serial 0xc1ee1001, not the serial 0xc1ee0001 " +
		"of device pooled0: not adopted (another pool server's device?)"
	if n := strings.Count(e.logbuf.String(), warning); n != 1 {
		t.Fatalf("warning logged %d times, expected once: %q", n, warning)
	}
	// The server forgets the warning when the qemu device is gone.
	if err := e.fake("vm1").DeviceDel(ctx, "fcp_pooled0.hp7"); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	e.srv.mu.RLock()
	warned := e.srv.adoptWarned["vm1/fcp_pooled0.hp7"]
	e.srv.mu.RUnlock()
	if warned {
		t.Fatal("warning of a removed qemu device kept")
	}
	// The server adopts a qemu device that has the device's own serial.
	plug(e.fake("vm2"), "fcp_pooled0.hp8", 0xc1ee0001)
	e.srv.Refresh(ctx)
	a, err := e.attachment("pooled0", "vm2")
	if err != nil || !a.Adopted || a.QemuDeviceID != "fcp_pooled0.hp8" || a.Serial != "0xc1ee0001" {
		t.Fatalf("not adopted: %+v %v", a, err)
	}
	// The server does not adopt a qemu device that the device tree shows
	// without a serial, because the guest finds a device by its serial.
	plug(e.fake("vm1"), "fcp_shared0.hp9", 0)
	e.srv.Refresh(ctx)
	_, err = e.attachment("shared0", "vm1")
	mustCode(t, err, api.CodeNotFound)
	warning = "WARNING: host vm1 has qemu device fcp_shared0.hp9 of device shared0, but the device tree shows no serial: not adopted"
	if !strings.Contains(e.logbuf.String(), warning) {
		t.Fatalf("no warning %q", warning)
	}
	// The server does not adopt a local backend that someone plugged with
	// another serial either, because the guest commands find the device by
	// its serial.
	if err := e.fake("vm1").PlugDevice(qemu.CXLType3{ID: "cxl_memdev0.hp1", Bus: "ds1_hb1", VolatileMemdev: localObj, Serial: 0xc100e2e1}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	_, err = e.attachment("vm1.memdev0", "vm1")
	mustCode(t, err, api.CodeNotFound)
	warning = "WARNING: host vm1 has qemu device cxl_memdev0.hp1 with serial 0xc100e2e1, not the serial 0xc100e2e0 of device vm1.memdev0: not adopted\n"
	if !strings.Contains(e.logbuf.String(), warning) {
		t.Fatalf("no warning %q", warning)
	}
}

// A server without its state file adopts a device only with the memory that
// the configuration gives it. Otherwise an attachment would promise memory that
// the VM does not have. The VM keeps the device, so the server does not attach
// another one with the same serial to it.
func TestAdoptionChecksMemory(t *testing.T) {
	const id = "fcp_shared0.hp7"
	for _, tc := range []struct {
		name, file string
		size       uint64
		persistent bool
		diff       string // in the warning, "" if the server adopts the device
	}{
		{"same", "shared0.raw", 256 << 20, false, ""},
		{"file", "earlier/shared0.raw", 256 << 20, false, "earlier/shared0.raw"},
		{"size", "shared0.raw", 128 << 20, false, "the size 128Mi, not 256Mi"},
		{"persistent", "shared0.raw", 256 << 20, true, "persistent memory, not volatile memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, "")
			f := e.fake("vm1")
			f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: id, Size: tc.size, MemPath: filepath.Join(e.dir, "pool", tc.file), Share: true})
			f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: id + "-lsa", Size: 256 << 10, MemPath: "/shared0.lsa", Share: true})
			d := qemu.CXLType3{ID: id, Bus: "ds0_hb0", VolatileMemdev: id, Serial: 0xc1ae0000}
			if tc.persistent {
				d.VolatileMemdev, d.PersistentMemdev, d.LSA = "", id, id+"-lsa"
			}
			if err := f.PlugDevice(d); err != nil {
				t.Fatal(err)
			}
			e.srv.Refresh(ctx)
			e.srv.Refresh(ctx)
			a, err := e.attachment("shared0", "vm1")
			if tc.diff == "" {
				if err != nil || !a.Adopted {
					t.Fatalf("not adopted: %+v %v", a, err)
				}
				return
			}
			mustCode(t, err, api.CodeNotFound)
			if log := e.logbuf.String(); strings.Count(log, "WARNING: host vm1 has qemu device "+id) != 1 || !strings.Contains(log, tc.diff) {
				t.Fatalf("no single warning with %q", tc.diff)
			}
			_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1"})
			mustCode(t, err, api.CodeConflict)
			if _, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm2"}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
