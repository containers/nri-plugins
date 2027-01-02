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

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/client"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/qemu"
)

const llm0Config = `  - name: llm0
    size: 512Mi
    shared: true
    persistent: true
    serial: 0xc1ae0001
`

// rawDevice returns the JSON object of a device as the server sends it.
func (e *testEnv) rawDevice(name string) map[string]any {
	e.t.Helper()
	resp, err := http.Get(e.hs.URL + "/api/v1/devices/" + name)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		e.t.Fatalf("device %s: %v: %s", name, err, b)
	}
	return m
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

func TestPersistentConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte("dir: /p\ndevices:\n" + llm0Config +
		"  - name: vol0\n    size: 256Mi\n    serial: 0xc1ee0001\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Devices[0].Persistent || cfg.Devices[1].Persistent {
		t.Fatalf("unexpected persistent flags %+v", cfg.Devices)
	}
	bad := "devices: [{name: a, size: 256Mi, persistent: yes-please, serial: 1}]"
	if _, err := ParseConfig([]byte(bad)); err == nil || !strings.Contains(err.Error(), "invalid config") {
		t.Errorf("%s: expected an invalid config, got %v", bad, err)
	}
}

func TestPersistentAttachDetach(t *testing.T) {
	e := newTestEnv(t, llm0Config)
	data := filepath.Join(e.dir, "pool", "llm0.raw")
	lsa := filepath.Join(e.dir, "pool", "llm0.lsa")
	if fileSize(t, data) != 512<<20 || fileSize(t, lsa) != 262144 {
		t.Fatalf("backing files: data %d lsa %d", fileSize(t, data), fileSize(t, lsa))
	}
	d, err := e.c.Device(ctx, "llm0")
	if err != nil || !d.Persistent || d.LSAPath != lsa || d.Path != data {
		t.Fatalf("unexpected device %+v %v", d, err)
	}
	raw := e.rawDevice("llm0")
	if raw["persistent"] != true || raw["lsaPath"] != lsa {
		t.Fatalf("unexpected JSON %v", raw)
	}
	raw = e.rawDevice("pooled0")
	if v, ok := raw["persistent"]; !ok || v != false {
		t.Fatalf("volatile device JSON without persistent false: %v", raw)
	}
	if _, ok := raw["lsaPath"]; ok {
		t.Fatalf("volatile device JSON with lsaPath: %v", raw)
	}
	for _, h := range []string{"vm1", "vm2"} {
		a, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: h})
		if err != nil || a.QemuDeviceID != "fcp_llm0.hp1" || a.QemuObjectID != "fcp_llm0.hp1" ||
			a.QemuLSAObjectID != "fcp_llm0.hp1-lsa" || a.Serial != "0xc1ae0001" {
			t.Fatalf("attach to %s: %+v %v", h, a, err)
		}
		// Every qemu maps the same two files.
		want := []string{
			"object_add memory-backend-file,id=fcp_llm0.hp1,size=536870912,share=on,mem-path=" + data + ",align=2097152",
			"object_add memory-backend-file,id=fcp_llm0.hp1-lsa,size=262144,share=on,mem-path=" + lsa,
			"device_add cxl-type3,bus=" + a.Slot.Bus + ",persistent-memdev=fcp_llm0.hp1,lsa=fcp_llm0.hp1-lsa,id=fcp_llm0.hp1,sn=0xc1ae0001",
		}
		if got := e.fake(h).Commands(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: qemu commands:\n%s\nwant:\n%s", h, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	if _, _, err := e.c.Detach(ctx, "llm0", "vm1", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	f1 := e.fake("vm1")
	if got := f1.Commands()[3:]; !reflect.DeepEqual(got, []string{"device_del fcp_llm0.hp1", "object_del fcp_llm0.hp1", "object_del fcp_llm0.hp1-lsa"}) {
		t.Fatalf("detach commands %v", got)
	}
	if f1.HasDevice("fcp_llm0.hp1") || f1.HasObject("fcp_llm0.hp1") || f1.HasObject("fcp_llm0.hp1-lsa") {
		t.Fatalf("left in qemu: %s", f1)
	}
	// A static device keeps its files.
	if fileSize(t, data) != 512<<20 || fileSize(t, lsa) != 262144 {
		t.Fatal("backing files changed")
	}
	// A re-attach uses new ids for both backends.
	a, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: "vm1"})
	if err != nil || a.QemuDeviceID != "fcp_llm0.hp2" || !f1.HasObject("fcp_llm0.hp2-lsa") {
		t.Fatalf("re-attach: %+v %v", a, err)
	}
}

func TestPersistentCreateDelete(t *testing.T) {
	e := newTestEnv(t, "")
	poolDir := filepath.Join(e.dir, "pool")
	d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "p0", Size: 256 << 20, Shared: true, Persistent: true})
	if err != nil || !d.Persistent || d.LSAPath != filepath.Join(poolDir, "p0.lsa") || d.Path != filepath.Join(poolDir, "p0.raw") {
		t.Fatalf("create: %+v %v", d, err)
	}
	if fileSize(t, d.Path) != 256<<20 || fileSize(t, d.LSAPath) != 262144 {
		t.Fatal("backing files not created")
	}
	v, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "v0", Size: 256 << 20})
	if err != nil || v.Persistent || v.LSAPath != "" {
		t.Fatalf("volatile create: %+v %v", v, err)
	}
	if _, err := os.Stat(filepath.Join(poolDir, "v0.lsa")); !os.IsNotExist(err) {
		t.Fatalf("volatile device has an LSA file: %v", err)
	}
	// The server restarts. The device stays persistent, and the server
	// creates a missing LSA file again.
	e.stop()
	if err := os.Remove(d.LSAPath); err != nil {
		t.Fatal(err)
	}
	e.start()
	r, err := e.c.Device(ctx, "p0")
	if err != nil || !r.Persistent || r.LSAPath != d.LSAPath || fileSize(t, d.LSAPath) != 262144 {
		t.Fatalf("after restart: %+v %v", r, err)
	}
	if err := e.c.DeleteDevice(ctx, "p0", false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{d.Path, d.LSAPath} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s not removed: %v", f, err)
		}
	}
}

// A create that fails removes the files that it created and keeps the files
// and the symbolic links that existed before.
func TestPersistentCreateFailureKeepsFiles(t *testing.T) {
	e := newTestEnv(t, "")
	poolDir := filepath.Join(e.dir, "pool")
	// p0.raw exists with data, and a directory is in the place of p0.lsa
	data := filepath.Join(poolDir, "p0.raw")
	if err := os.WriteFile(data, []byte("data of an earlier p0"), 0o644); err != nil {
		t.Fatal(err)
	}
	// p2.raw is a link to a file that does not exist
	link := filepath.Join(poolDir, "p2.raw")
	if err := os.Symlink(filepath.Join(e.dir, "p2.img"), link); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"p0", "p1", "p2"} {
		if err := os.Mkdir(filepath.Join(poolDir, n+".lsa"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: n, Size: 256 << 20, Persistent: true})
		mustCode(t, err, api.CodeInternal)
		if _, err := os.Stat(filepath.Join(poolDir, n+".lsa")); err != nil {
			t.Fatalf("%s.lsa removed: %v", n, err)
		}
	}
	if b, err := os.ReadFile(data); err != nil || !strings.HasPrefix(string(b), "data of an earlier p0") {
		t.Fatalf("p0.raw lost: %v", err)
	}
	if _, err := os.Stat(filepath.Join(poolDir, "p1.raw")); !os.IsNotExist(err) {
		t.Fatalf("p1.raw of the failed create not removed: %v", err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("link p2.raw removed: %v", err)
	}
}

// The server does not create a missing backing file again while a running VM
// has the device attached, because the VM still maps the removed file. No
// other VM can attach the device then, also after a server restart with or
// without the state file. After the detach, or after the VM stopped, the
// server creates the file again.
func TestMissingFileOfAttachedDevice(t *testing.T) {
	for _, ext := range []string{".raw", ".lsa"} {
		t.Run(ext, func(t *testing.T) {
			e := newTestEnv(t, llm0Config)
			file := filepath.Join(e.dir, "pool", "llm0"+ext)
			attach := func(host string) error {
				_, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: host})
				return err
			}
			checkRefused := func(when string) {
				t.Helper()
				mustCode(t, attach("vm2"), api.CodeConflict)
				if missing := missingFiles(os.Stat, file); len(missing) != 1 {
					t.Fatalf("%s: %s exists again", when, file)
				}
				if _, err := e.attachment("llm0", "vm1"); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
			}
			if err := attach("vm1"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			checkRefused("running server")
			e.stop()
			e.start()
			checkRefused("restarted server")
			e.stop()
			if err := os.Remove(e.cfg.StateFile); err != nil {
				t.Fatal(err)
			}
			e.start()
			checkRefused("restarted server without its state file")
			if _, _, err := e.c.Detach(ctx, "llm0", "vm1", client.DetachOptions{}); err != nil {
				t.Fatal(err)
			}
			for _, host := range []string{"vm2", "vm1"} {
				if err := attach(host); err != nil {
					t.Fatalf("attach to %s after the detach: %v", host, err)
				}
			}
			if missing := missingFiles(os.Stat, file); len(missing) != 0 {
				t.Fatalf("%v missing after the attach", missing)
			}
			if _, _, err := e.c.Detach(ctx, "llm0", "vm2", client.DetachOptions{}); err != nil {
				t.Fatal(err)
			}
			e.stop()
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			e.stopVM1()
			e.start()
			if missing := missingFiles(os.Stat, file); len(missing) != 0 {
				t.Fatalf("%v missing after vm1 stopped and the server started", missing)
			}
		})
	}
}

// A backing file may be a symbolic link. If the target of the link disappears
// while a running VM has the device attached, the server does not create the
// target again before the detach.
func TestMissingTargetOfLinkedFile(t *testing.T) {
	for _, ext := range []string{".raw", ".lsa"} {
		t.Run(ext, func(t *testing.T) {
			e := newTestEnv(t, llm0Config)
			e.stop()
			file, target := filepath.Join(e.dir, "pool", "llm0"+ext), filepath.Join(e.dir, "target")
			if err := errors.Join(os.Rename(file, target), os.Symlink(target, file)); err != nil {
				t.Fatal(err)
			}
			e.start()
			attach := func(host string) error {
				_, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: host})
				return err
			}
			if err := attach("vm1"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(target); err != nil {
				t.Fatal(err)
			}
			mustCode(t, attach("vm2"), api.CodeConflict)
			if missing := missingFiles(os.Stat, target); len(missing) != 1 {
				t.Fatalf("%s exists again", target)
			}
			if _, _, err := e.c.Detach(ctx, "llm0", "vm1", client.DetachOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := attach("vm2"); err != nil {
				t.Fatalf("attach after the detach: %v", err)
			}
			if missing := missingFiles(os.Stat, target); len(missing) != 0 {
				t.Fatalf("%v missing after the attach", missing)
			}
		})
	}
}

// A server without its state file does not know the attachments of a VM whose
// monitor does not answer, or that discovery.names excludes. It still does
// not create the missing file of a device that such a VM has, because the
// qemu maps the removed file.
func TestMissingFileMappedByUnknownVM(t *testing.T) {
	for _, tc := range []struct {
		name string
		hide func(e *testEnv)
	}{
		{"unreachable", func(e *testEnv) { e.fake("vm1").SetUnreachable(true) }},
		{"excluded", func(e *testEnv) { e.cfg.Discovery.Names = []string{"vm2"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, llm0Config)
			file := filepath.Join(e.dir, "pool", "llm0.raw")
			if _, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: "vm1"}); err != nil {
				t.Fatal(err)
			}
			e.stop()
			for _, f := range []string{file, e.cfg.StateFile} {
				if err := os.Remove(f); err != nil {
					t.Fatal(err)
				}
			}
			e.removed[101] = file
			tc.hide(e)
			e.start()
			_, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: "vm2"})
			mustCode(t, err, api.CodeConflict)
			if !strings.Contains(err.Error(), `the qemu of "vm1" still maps it`) || len(missingFiles(os.Stat, file)) != 1 {
				t.Fatalf("attach: %v, missing files %v", err, missingFiles(os.Stat, file))
			}
			e.stopVM1()
			if _, _, err := e.c.Attach(ctx, "llm0", api.AttachRequest{Host: "vm2"}); err != nil {
				t.Fatalf("attach after vm1 stopped: %v", err)
			}
		})
	}
}

// A device that is created again after the server lost its state does not
// get a new file while a VM has the device that lost its file.
func TestCreateDeviceMissingFileInVM(t *testing.T) {
	e := newTestEnv(t, "")
	create := func() error {
		_, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn", Size: 256 << 20, Shared: true})
		return err
	}
	if err := create(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Attach(ctx, "dyn", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	e.stop()
	file := filepath.Join(e.dir, "pool", "dyn.raw")
	for _, f := range []string{file, e.cfg.StateFile} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	e.start()
	mustCode(t, create(), api.CodeConflict)
	if missing := missingFiles(os.Stat, file); len(missing) != 1 {
		t.Fatalf("%s exists again", file)
	}
	e.stopVM1()
	if err := create(); err != nil {
		t.Fatalf("create after vm1 stopped: %v", err)
	}
}

// A server that lost its state gives the serial of an earlier device to a new
// device. It does not attach the new device to the VM that still has the
// earlier one, because the guest finds a device by its serial.
func TestAttachSerialOfEarlierDevice(t *testing.T) {
	e := newTestEnv(t, "")
	create := func(name string) string {
		t.Helper()
		d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: name, Size: 256 << 20})
		if err != nil {
			t.Fatal(err)
		}
		return d.Serial
	}
	earlier := create("dyn0")
	if _, _, err := e.c.Attach(ctx, "dyn0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	e.stop()
	if err := os.Remove(e.cfg.StateFile); err != nil {
		t.Fatal(err)
	}
	e.start()
	if serial := create("dyn1"); serial != earlier {
		t.Fatalf("dyn1 has the serial %s, not %s of dyn0", serial, earlier)
	}
	_, _, err := e.c.Attach(ctx, "dyn1", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "fcp_dyn0.hp1") {
		t.Fatalf("attach to vm1: %v", err)
	}
	if _, _, err := e.c.Attach(ctx, "dyn1", api.AttachRequest{Host: "vm2"}); err != nil {
		t.Fatalf("attach to vm2: %v", err)
	}
}

// A VM can have a device of the same name with another serial. After the
// server lost its state, this can be an earlier device of the server, with the
// same file. Then a create fails while the file is missing. If the device has
// another file, it belongs to another pool server, and a create succeeds. A
// create also succeeds after a forced detach and a delete, although a stock
// qemu keeps the device and still maps the removed file.
func TestCreateDeviceMissingFileOtherSerial(t *testing.T) {
	e := newTestEnv(t, "")
	create := func(name, serial string) error {
		_, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: name, Size: 256 << 20, Shared: true, Serial: serial})
		return err
	}
	if err := create("dyn1", "0xa1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Attach(ctx, "dyn1", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	e.stop()
	file := filepath.Join(e.dir, "pool", "dyn1.raw")
	if err := errors.Join(os.Remove(file), os.Remove(e.cfg.StateFile)); err != nil {
		t.Fatal(err)
	}
	e.start()
	mustCode(t, create("dyn1", "0xa2"), api.CodeConflict)
	if missing := missingFiles(os.Stat, file); len(missing) != 1 {
		t.Fatalf("%s exists again", file)
	}

	f := e.fake("vm1")
	f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_dyn3.hp7", Size: 256 << 20, MemPath: "/other-pool/dyn3.raw"})
	if err := f.PlugDevice(qemu.CXLType3{ID: "fcp_dyn3.hp7", Bus: "ds1_hb0", VolatileMemdev: "fcp_dyn3.hp7", Serial: 7}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	if err := create("dyn3", "0xa3"); err != nil {
		t.Fatalf("create with a device of another pool server in vm1: %v", err)
	}

	f.SetStock(true)
	if err := create("dyn2", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Attach(ctx, "dyn2", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	_, _, err := e.c.Detach(ctx, "dyn2", "vm1", client.DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	if _, _, err := e.c.Detach(ctx, "dyn2", "vm1", client.DetachOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.c.DeleteDevice(ctx, "dyn2", false); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.removed[101] = filepath.Join(e.dir, "pool", "dyn2.raw")
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if err := create("dyn2", ""); err != nil {
		t.Fatalf("create with a detached device in vm1: %v", err)
	}
}

// A server without its state file does not attach an unshared device to a
// second VM. The first VM has the device with the same serial or with another
// one, or the server cannot read its device tree.
func TestUnsharedDeviceOfUnknownAttachment(t *testing.T) {
	for _, tc := range []struct {
		name, dev   string
		unreachable bool
	}{{"same serial", "dyn0", false}, {"other serial", "dyn1", false}, {"unreachable", "dyn0", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, "")
			create := func(name string) {
				t.Helper()
				if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: name, Size: 256 << 20}); err != nil {
					t.Fatal(err)
				}
			}
			create("dyn0")
			create("dyn1")
			if _, _, err := e.c.Attach(ctx, tc.dev, api.AttachRequest{Host: "vm1"}); err != nil {
				t.Fatal(err)
			}
			e.stop()
			if err := os.Remove(e.cfg.StateFile); err != nil {
				t.Fatal(err)
			}
			e.removed[101] = filepath.Join(e.dir, "pool", tc.dev+".raw")
			e.fake("vm1").SetUnreachable(tc.unreachable)
			e.start()
			create(tc.dev)
			_, _, err := e.c.Attach(ctx, tc.dev, api.AttachRequest{Host: "vm2"})
			mustCode(t, err, api.CodeConflict)
			e.stopVM1()
			if _, _, err := e.c.Attach(ctx, tc.dev, api.AttachRequest{Host: "vm2"}); err != nil {
				t.Fatalf("attach after vm1 stopped: %v", err)
			}
		})
	}
}

// Somebody plugged CXL devices into vm1 without the server. If one of them
// has the backing file of an unshared device, the server does not attach that
// device to vm2. Here the file is the volatile memory of a device that also
// has persistent memory. If the devices have other files, the server does
// attach, also if the qemu of vm1 still maps the file of the unshared device.
func TestUnsharedDevicePluggedByHand(t *testing.T) {
	e := newTestEnv(t, "")
	f, file := e.fake("vm1"), filepath.Join(e.dir, "pool", "pooled0.raw")
	backend := func(id, path string) string {
		f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: id, Size: 512 << 20, MemPath: path})
		return id
	}
	for _, d := range []qemu.CXLType3{
		{ID: "manual0", Bus: "ds0_hb0", VolatileMemdev: backend("vol0", file),
			PersistentMemdev: backend("pmem0", "/manual0.raw"), LSA: backend("lsa0", "/manual0.lsa"), Serial: 7},
		{ID: "manual1", Bus: "ds1_hb0", VolatileMemdev: backend("vol1", "/manual1.raw"), Serial: 8},
	} {
		if err := f.PlugDevice(d); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.Refresh(ctx)
	_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "vm1") {
		t.Fatalf("attach of a device of vm1: %v", err)
	}
	if err := f.DeviceDel(ctx, "manual0"); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.removed[101] = file
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"}); err != nil {
		t.Fatal(err)
	}
}

// A server without its state file adopts the shared device in one VM, but it
// cannot read the device tree of another VM that has the device, too. It does
// not make the adopted attachment single-host while the other VM runs.
func TestSingleHostWithUnknownAttachment(t *testing.T) {
	e := newTestEnv(t, "")
	for _, vm := range []string{"vm1", "vm2"} {
		if _, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: vm}); err != nil {
			t.Fatal(err)
		}
	}
	e.stop()
	if err := os.Remove(e.cfg.StateFile); err != nil {
		t.Fatal(err)
	}
	e.removed[101] = filepath.Join(e.dir, "pool", "shared0.raw")
	e.fake("vm1").SetUnreachable(true)
	e.start()
	single := api.AttachRequest{Host: "vm2", SingleHost: true}
	_, _, err := e.c.Attach(ctx, "shared0", single)
	mustCode(t, err, api.CodeConflict)
	e.stopVM1()
	if a, _, err := e.c.Attach(ctx, "shared0", single); err != nil || !a.SingleHost {
		t.Fatalf("single-host attach after vm1 stopped: %+v, %v", a, err)
	}
}

// The server does not start if it cannot create the file of a device of the
// configuration.
func TestStartWithoutBackingFile(t *testing.T) {
	e := newTestEnv(t, "")
	e.stop()
	file := filepath.Join(e.dir, "pool", "pooled0.raw")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o755); err != nil {
		t.Fatal(err)
	}
	srv, err := New(e.cfg, e.options())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	if err := srv.Start(); err == nil || !strings.Contains(err.Error(), `device "pooled0"`) {
		t.Fatalf("Start: %v", err)
	}
}

func TestPersistentAdopt(t *testing.T) {
	e := newTestEnv(t, llm0Config)
	f1 := e.fake("vm1")
	data := filepath.Join(e.dir, "pool", "llm0.raw")
	lsa := filepath.Join(e.dir, "pool", "llm0.lsa")
	// An earlier server run, whose state is lost, attached llm0, or a
	// manual hotplug did, and its LSA backend does not follow the -lsa
	// naming.
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_llm0.hp7", Size: 512 << 20, MemPath: data, Share: true})
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_llm0.labels", Size: lsaSize, MemPath: lsa, Share: true})
	if err := f1.PlugDevice(qemu.CXLType3{ID: "fcp_llm0.hp7", Bus: "ds0_hb0", PersistentMemdev: "fcp_llm0.hp7", LSA: "fcp_llm0.labels", Serial: 0xc1ae0001}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	a, err := e.attachment("llm0", "vm1")
	if err != nil || !a.Adopted || a.QemuDeviceID != "fcp_llm0.hp7" || a.QemuObjectID != "fcp_llm0.hp7" || a.Serial != "0xc1ae0001" {
		t.Fatalf("not adopted: %+v %v", a, err)
	}
	if a.QemuLSAObjectID != "fcp_llm0.labels" {
		t.Fatalf("LSA backend not recorded: %+v", a)
	}
	if _, _, err := e.c.Detach(ctx, "llm0", "vm1", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	cmds := f1.Commands()
	if got := cmds[len(cmds)-3:]; !reflect.DeepEqual(got, []string{"device_del fcp_llm0.hp7", "object_del fcp_llm0.hp7", "object_del fcp_llm0.labels"}) {
		t.Fatalf("detach commands %v", got)
	}
	if f1.HasObject("fcp_llm0.labels") {
		t.Fatalf("LSA backend left in qemu: %s", f1)
	}
	// The id counter is above the adopted ids.
	a, _, err = e.c.Attach(ctx, "llm0", api.AttachRequest{Host: "vm1"})
	if err != nil || a.QemuDeviceID != "fcp_llm0.hp8" {
		t.Fatalf("attach: %+v %v", a, err)
	}
}

// The server does not adopt a persistent device with another label storage
// area file, because the VM would read the labels of its namespaces from
// that file.
func TestPersistentAdoptOtherLSA(t *testing.T) {
	e := newTestEnv(t, llm0Config)
	f1 := e.fake("vm1")
	data := filepath.Join(e.dir, "pool", "llm0.raw")
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_llm0.hp7", Size: 512 << 20, MemPath: data, Share: true})
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "other-lsa", Size: lsaSize, MemPath: "/other.lsa", Share: true})
	if err := f1.PlugDevice(qemu.CXLType3{ID: "fcp_llm0.hp7", Bus: "ds0_hb0", PersistentMemdev: "fcp_llm0.hp7", LSA: "other-lsa", Serial: 0xc1ae0001}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	if a, err := e.attachment("llm0", "vm1"); err == nil {
		t.Fatalf("adopted: %+v", a)
	}
	lsa := filepath.Join(e.dir, "pool", "llm0.lsa")
	if logs := e.logbuf.String(); !strings.Contains(logs, "not "+lsa+": not adopted") {
		t.Fatalf("no warning about %s:\n%s", lsa, logs)
	}
}
