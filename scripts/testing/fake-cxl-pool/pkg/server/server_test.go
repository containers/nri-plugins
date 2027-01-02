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
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cxlapi "github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/client"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/qemu"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/qemu/fake"
)

type testEnv struct {
	t      *testing.T
	dir    string
	cfg    *Config
	srv    *Server
	hs     *httptest.Server
	c      *client.Client
	mu     sync.Mutex
	fakes  map[string]*fake.Qemu // by monitor socket path
	procs  []*qemu.Process
	alive  map[int]bool
	logbuf *lockedBuf
	// hmpSockets: the monitor.sock of every VM exists, too
	hmpSockets bool
	// noSocketsOfVM1: the monitor sockets of vm1 are removed
	noSocketsOfVM1 bool
	// bySocket: a monitor reaches the fake that serves its socket path at
	// the time of each call (socketMonitor), not the one of its creation
	bySocket bool
	// removed: the removed file that a qemu process still maps, by pid
	removed map[int]string
	// restartAt makes the qemu of vm1 restart once (see restartIf). The
	// restart comes after the call of that name of a socketMonitor of vm1
	// ("object_add" or "device_add") or after a "liveness check" of it.
	// restarted is the new qemu.
	restartAt string
	restarted *fake.Qemu
}

// lockedBuf is a log buffer that tests read while the server writes.
type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func vmCmdline(name string, pid int, extra ...string) *qemu.Process {
	args := []string{"/usr/bin/qemu-system-x86_64",
		"-drive", "if=none,id=disk0,format=qcow2,file=/e2e/" + name + "/.vagrant/machines/" + name + "/qemu/vq_x/linked-box.img",
		"-qmp", "unix:qmp.sock,server,nowait",
		"-monitor", "unix:monitor.sock,server,nowait",
	}
	args = append(args, extra...)
	p := qemu.ParseCmdline(args)
	p.PID = pid
	p.StartTime = uint64(1000 + pid)
	p.Cwd = "/"
	for i, s := range p.QMPSockets {
		p.QMPSockets[i] = p.ResolvePath(s, nil)
	}
	for i, s := range p.HMPSockets {
		p.HMPSockets[i] = p.ResolvePath(s, nil)
	}
	return p
}

func newVMFake() *fake.Qemu {
	f := fake.NewQemu(map[string]int{"cxlhb0": 0, "cxlhb1": 1}, map[string]string{
		"ds0_hb0": "cxlhb0", "ds1_hb0": "cxlhb0",
		"ds0_hb1": "cxlhb1", "ds1_hb1": "cxlhb1",
	})
	f.SetFMW([]qemu.FMWWindow{{Targets: []string{"cxlhb0"}, Size: 4 << 30}, {Targets: []string{"cxlhb1"}, Size: 4 << 30}})
	return f
}

const localObj = "beram_cxl_memdev0__bus_ds1_hb1__sn_0xc100e2e0"

func newTestEnv(t *testing.T, extraConfig string) *testEnv {
	t.Helper()
	dir := t.TempDir()
	e := &testEnv{t: t, dir: dir, fakes: map[string]*fake.Qemu{}, alive: map[int]bool{}, removed: map[int]string{}, logbuf: &lockedBuf{}}
	vm1 := vmCmdline("vm1", 101, "-uuid", "6BA7B810-9DAD-11D1-80B4-00C04FD430C8",
		"-object", "memory-backend-ram,id="+localObj+",share=on,size=256M")
	vm2 := vmCmdline("vm2", 102)
	e.procs = []*qemu.Process{vm1, vm2}
	e.alive[101], e.alive[102] = true, true
	f1, f2 := newVMFake(), newVMFake()
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendRAM, ID: localObj, Size: 256 << 20, Share: true})
	e.fakes["/e2e/vm1/qmp.sock"] = f1
	e.fakes["/e2e/vm2/qmp.sock"] = f2
	cfgText := `
listen: 127.0.0.1:0
serialBase: 0xc1ee0000
dir: ` + filepath.Join(dir, "pool") + `
devices:
  - name: shared0
    size: 256M
    shared: true
    serial: 0xc1ae0000
  - name: pooled0
    size: 512M
    serial: 0xc1ee0001
` + extraConfig
	cfg, err := ParseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateFile = filepath.Join(dir, "state.json")
	e.cfg = cfg
	e.start()
	return e
}

// options returns the options of the server, whose qemus are the fakes.
func (e *testEnv) options() Options {
	return Options{
		Logger:  log.New(io.MultiWriter(e.t.Output(), e.logbuf), "", 0),
		Verbose: true,
		Discover: func() ([]*qemu.Process, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return append([]*qemu.Process(nil), e.procs...), nil
		},
		ProcessAlive: func(pid int, st uint64) bool {
			e.mu.Lock()
			alive := e.alive[pid]
			e.mu.Unlock()
			if pid == 101 {
				// Restart qemu right after the check that it runs.
				e.restartIf("liveness check")
			}
			return alive
		},
		MapsFile: func(pid int, path string) bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.removed[pid] == path
		},
		NewMonitor: func(proto, path string) qemu.Monitor {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.bySocket {
				return &socketMonitor{e: e, path: path}
			}
			if f, ok := e.fakes[path]; ok {
				return newClosingMonitor(f)
			}
			f := fake.NewQemu(nil, nil)
			f.SetUnreachable(true)
			return f
		},
		SocketExists: func(path string) bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.noSocketsOfVM1 && strings.HasPrefix(path, "/e2e/vm1/") {
				return false
			}
			return strings.HasSuffix(path, "qmp.sock") || (e.hmpSockets && strings.HasSuffix(path, "monitor.sock"))
		},
		BackgroundPoll: 20 * time.Millisecond,
	}
}

// closingMonitor is a monitor of a fake qemu. Its Close ends a wait for a
// device deletion, and it sends no device_del afterwards, as a real monitor
// does. The fake stays as it is, so the monitor of a restarted server can use
// it.
type closingMonitor struct {
	*fake.Qemu
	closed context.Context
	close  context.CancelFunc
}

func newClosingMonitor(f *fake.Qemu) *closingMonitor {
	m := &closingMonitor{Qemu: f}
	m.closed, m.close = context.WithCancel(context.Background())
	return m
}

func (m *closingMonitor) Close() { m.close() }

func (m *closingMonitor) DeviceDel(ctx context.Context, id string) error {
	if m.closed.Err() != nil {
		return &qemu.NotSentError{Err: qemu.ErrClosed}
	}
	return m.Qemu.DeviceDel(ctx, id)
}

func (m *closingMonitor) WaitDeviceDeleted(ctx context.Context, id string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.closed, cancel)()
	err := m.Qemu.WaitDeviceDeleted(ctx, id)
	if err != nil && m.closed.Err() != nil {
		return qemu.ErrClosed
	}
	return err
}

func (e *testEnv) start() {
	e.t.Helper()
	srv, err := New(e.cfg, e.options())
	if err != nil {
		e.t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.srv = srv
	e.hs = httptest.NewServer(srv.Handler())
	e.c = client.New(e.hs.URL)
	e.t.Cleanup(e.stop)
}

func (e *testEnv) stop() {
	if e.hs != nil {
		e.hs.Close()
		e.hs = nil
	}
	if e.srv != nil {
		e.srv.Stop()
		e.srv = nil
	}
}

func (e *testEnv) fake(host string) *fake.Qemu { return e.fakes["/e2e/"+host+"/qmp.sock"] }

// attachment returns the attachment of a device to a host.
func (e *testEnv) attachment(device, host string) (*api.Attachment, error) {
	return attachmentOf(e.srv, device, host)
}

// attachmentOf returns the attachment of a device to a host of a server,
// a NotFound error if there is none.
func attachmentOf(s *Server, device, host string) (*api.Attachment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a := s.atts[api.AttachmentID(device, host)]
	if a == nil {
		return nil, api.NotFound("device %q is not attached to %q", device, host)
	}
	att := a.Attachment
	return &att, nil
}

// waitDetached waits until the device is not attached to the host.
func (e *testEnv) waitDetached(device, host string) {
	e.t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := e.attachment(device, host); err != nil {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s is still attached to %s", device, host)
		}
	}
}

// waitDetaching waits until a detach of the device from the host has started.
func (e *testEnv) waitDetaching(device, host string) {
	e.t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		if a, err := e.attachment(device, host); err != nil {
			e.t.Fatal(err)
		} else if a.State == api.AttachmentDetaching {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("the detach of %s from %s did not start", device, host)
		}
	}
}

// cachedHost returns the view of a host of a server without monitor
// calls.
func cachedHost(s *Server, name string) api.Host {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hostViewLocked(s.hosts[name])
}

// newServerWith starts a server without a state file for the config
// whose hosts vm1 (and vm2) use the given monitors.
func newServerWith(t *testing.T, cfgText string, mons map[string]qemu.Monitor) *Server {
	t.Helper()
	cfg, err := ParseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateFile = "-"
	var procs []*qemu.Process
	for i, n := range []string{"vm1", "vm2"} {
		if mons[n] != nil {
			procs = append(procs, vmCmdline(n, 101+i, "-object", "memory-backend-ram,id="+localObj+",share=on,size=256M"))
		}
	}
	srv, err := New(cfg, Options{
		Logger:       log.New(t.Output(), "", 0),
		Verbose:      true,
		Discover:     func() ([]*qemu.Process, error) { return procs, nil },
		ProcessAlive: func(int, uint64) bool { return true },
		NewMonitor: func(proto, path string) qemu.Monitor {
			for n, m := range mons {
				if strings.Contains(path, "/"+n+"/") {
					return m
				}
			}
			f := fake.NewQemu(nil, nil)
			f.SetUnreachable(true)
			return f
		},
		SocketExists:   func(p string) bool { return strings.HasSuffix(p, "qmp.sock") },
		BackgroundPoll: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	return srv
}

func poolConfig(dir, extra string) string {
	return "dir: " + filepath.Join(dir, "pool") + "\n" + extra
}

const pooled0 = "devices:\n  - name: pooled0\n    size: 256M\n    serial: 0xc1ee0001\n"

var ctx = context.Background()

func mustCode(t *testing.T, err error, code string) {
	t.Helper()
	if !api.IsCode(err, code) {
		t.Fatalf("expected %s error, got %v", code, err)
	}
}

func TestHostsAndResolve(t *testing.T) {
	e := newTestEnv(t, "")
	hs, err := e.c.Hosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 2 || hs[0].Name != "vm1" || hs[1].Name != "vm2" {
		t.Fatalf("unexpected hosts %+v", hs)
	}
	h := hs[0]
	if h.State != api.HostRunning || h.Control != "qmp" || h.QMP != "/e2e/vm1/qmp.sock" || h.PID != 101 ||
		h.UUID != "6ba7b810-9dad-11d1-80b4-00c04fd430c8" {
		t.Fatalf("unexpected host %+v", h)
	}
	if len(h.Slots) != 4 || h.Slots[0].Bus != "ds0_hb0" || h.Slots[2].NUMANode != 1 {
		t.Fatalf("unexpected slots %+v", h.Slots)
	}
	if len(h.HostBridges) != 2 || h.HostBridges[1].FMWSize != 4<<30 || h.HostBridges[1].NUMANode != 1 {
		t.Fatalf("unexpected host bridges %+v", h.HostBridges)
	}
	if len(h.LocalDevices) != 1 || h.LocalDevices[0] != "vm1.memdev0" {
		t.Fatalf("unexpected local devices %+v", h.LocalDevices)
	}
	r, err := e.c.Resolve(ctx, "vm2.example.com", "")
	if err != nil || r.Name != "vm2" {
		t.Fatalf("resolve by first label: %+v %v", r, err)
	}
	r, err = e.c.Resolve(ctx, "wrong-hostname", "6BA7B810-9DAD-11D1-80B4-00C04FD430C8")
	if err != nil || r.Name != "vm1" {
		t.Fatalf("resolve by uuid: %+v %v", r, err)
	}
	_, err = e.c.Resolve(ctx, "nosuch", "")
	mustCode(t, err, api.CodeNotFound)
	h2, err := e.c.Host(ctx, "6ba7b810-9dad-11d1-80b4-00c04fd430c8")
	if err != nil || h2.Name != "vm1" {
		t.Fatalf("host by uuid: %+v %v", h2, err)
	}
	st, err := e.c.Status(ctx)
	if err != nil || st.Name != "fake-cxl-pool" || st.Hosts != 2 || st.Devices != 3 || st.Qemu.Versions["vm1"] != "11.1.1 fake" {
		t.Fatalf("unexpected status %+v %v", st, err)
	}
}

// GET /hosts/resolve without a hostname and a uuid looks up the host named
// "resolve", because a VM may have that name. A resolve needs a hostname or
// a uuid.
func TestHostNamedResolve(t *testing.T) {
	e := newTestEnv(t, "")
	_, err := e.c.Host(ctx, "resolve")
	mustCode(t, err, api.CodeNotFound)
	e.mu.Lock()
	e.procs = append(e.procs, vmCmdline("resolve", 103))
	e.alive[103] = true
	e.fakes["/e2e/resolve/qmp.sock"] = newVMFake()
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if h, err := e.c.Host(ctx, "resolve"); err != nil || h.Name != "resolve" {
		t.Fatalf("host resolve: %+v %v", h, err)
	}
	if r, err := e.c.Resolve(ctx, "vm2", ""); err != nil || r.Name != "vm2" {
		t.Fatalf("resolve vm2: %+v %v", r, err)
	}
	_, err = e.c.Resolve(ctx, "", "")
	mustCode(t, err, api.CodeInvalidArgument)
}

func TestCreateDevice(t *testing.T) {
	e := newTestEnv(t, "")
	_, err := e.c.CreateDevice(ctx, api.DeviceCreate{Size: 100 << 20})
	mustCode(t, err, api.CodeInvalidArgument)
	if !strings.Contains(err.Error(), "size 100Mi is not a multiple of 256Mi") {
		t.Fatalf("unexpected error text %q", err)
	}
	d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Size: 256 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "dev0" || d.Serial != "0xc1ee0002" || d.State != api.DeviceFree || d.Scope != api.ScopePool {
		// pooled0 has 0xc1ee0001
		t.Fatalf("unexpected device %+v", d)
	}
	if st, err := os.Stat(d.Path); err != nil || st.Size() != 256<<20 {
		t.Fatalf("backing file: %v %v", st, err)
	}
	_, err = e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dev0", Size: 256 << 20})
	mustCode(t, err, api.CodeConflict)
	_, err = e.c.CreateDevice(ctx, api.DeviceCreate{Name: "x", Size: 256 << 20, Serial: "0xc1ae0000"})
	mustCode(t, err, api.CodeConflict)
	d2, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "s1", Size: 256 << 20, Shared: true, Serial: "0xabc"})
	if err != nil || d2.Serial != "0xabc" || !d2.Shared {
		t.Fatalf("unexpected device %+v %v", d2, err)
	}
	// a shared device without a serial gets one from the shared base
	d3, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "s2", Size: 256 << 20, Shared: true})
	if err != nil || d3.Serial != "0xc1ae0001" || !d3.Shared {
		t.Fatalf("unexpected device %+v %v", d3, err)
	}
	if err := e.c.DeleteDevice(ctx, "s2", false); err != nil {
		t.Fatal(err)
	}
	if err := e.c.DeleteDevice(ctx, "dev0", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.Path); !os.IsNotExist(err) {
		t.Fatalf("backing file not removed: %v", err)
	}
	mustCode(t, e.c.DeleteDevice(ctx, "shared0", false), api.CodeConflict)
	mustCode(t, e.c.DeleteDevice(ctx, "vm1.memdev0", false), api.CodeConflict)
	mustCode(t, e.c.DeleteDevice(ctx, "nosuch", false), api.CodeNotFound)
}

// A device created over the API cannot have a serial that the guest reads
// as no serial, like a device of the configuration: 0, and all ones, which
// is "no serial" in qemu.
func TestCreateDeviceInvalidSerial(t *testing.T) {
	e := newTestEnv(t, "")
	for _, sn := range []string{"0", "0x0", "0xffffffffffffffff", "18446744073709551615"} {
		_, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "z", Size: 256 << 20, Serial: sn})
		mustCode(t, err, api.CodeInvalidArgument)
	}
	if _, err := e.c.Device(ctx, "z"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("device z with an invalid serial exists: %v", err)
	}
}

func TestAttachDetach(t *testing.T) {
	e := newTestEnv(t, "")
	a, status, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil || status != 201 {
		t.Fatalf("attach: %d %v", status, err)
	}
	// prefers a slot that is not reserved for the local device (ds1_hb1)
	if a.State != api.AttachmentAttached || a.Slot.Bus != "ds0_hb0" || a.QemuDeviceID != "fcp_pooled0.hp1" ||
		a.QemuObjectID != "fcp_pooled0.hp1" || a.Serial != "0xc1ee0001" || a.ID != "pooled0@vm1" {
		t.Fatalf("unexpected attachment %+v", a)
	}
	f1 := e.fake("vm1")
	cmds := strings.Join(f1.Commands(), "\n")
	if !strings.Contains(cmds, "object_add memory-backend-file,id=fcp_pooled0.hp1,size=536870912,share=on,mem-path="+filepath.Join(e.dir, "pool", "pooled0.raw")+",align=2097152") ||
		!strings.Contains(cmds, "device_add cxl-type3,bus=ds0_hb0,volatile-memdev=fcp_pooled0.hp1,id=fcp_pooled0.hp1,sn=0xc1ee0001") {
		t.Fatalf("unexpected qemu commands:\n%s", cmds)
	}
	// idempotent
	a2, status, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil || status != 200 || a2.QemuDeviceID != a.QemuDeviceID {
		t.Fatalf("second attach: %d %v %+v", status, err, a2)
	}
	// exclusive
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	d, _ := e.c.Device(ctx, "pooled0")
	if d.State != api.DeviceAttached || len(d.Attachments) != 1 {
		t.Fatalf("unexpected device %+v", d)
	}
	h, _ := e.c.Host(ctx, "vm1")
	if h.Slots[0].Attachment != "pooled0@vm1" || h.Slots[0].Device != "fcp_pooled0.hp1" || h.HostBridges[0].AttachedBytes != 512<<20 {
		t.Fatalf("unexpected host %+v", h)
	}
	mustCode(t, e.c.DeleteDevice(ctx, "pooled0", false), api.CodeConflict)
	// detach: the guest has nothing to release in the fake
	da, status, err := e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{})
	if err != nil || status != 200 || da.State != api.AttachmentDetached {
		t.Fatalf("detach: %d %v %+v", status, err, da)
	}
	if f1.HasDevice("fcp_pooled0.hp1") || f1.HasObject("fcp_pooled0.hp1") {
		t.Fatalf("device or object left in qemu: %s", f1)
	}
	_, _, err = e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{})
	mustCode(t, err, api.CodeNotFound)
	// attach again: a new qemu id
	a3, status, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2", NUMANode: new(1)})
	if err != nil || status != 201 || a3.QemuDeviceID != "fcp_pooled0.hp1" || a3.Slot.NUMANode != 1 || a3.Slot.Bus != "ds0_hb1" {
		t.Fatalf("attach to vm2: %d %v %+v", status, err, a3)
	}
	_, _, err = e.c.Detach(ctx, "pooled0", "vm2", client.DetachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a4, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	if err != nil || a4.QemuDeviceID != "fcp_pooled0.hp2" {
		t.Fatalf("hotplug counter not used: %+v %v", a4, err)
	}
}

// An attach refuses a timeout that is not positive, because the attach would
// have no time for its qemu commands.
func TestAttachTimeoutPositive(t *testing.T) {
	e := newTestEnv(t, "")
	for _, to := range []string{"0s", "0", "-1s"} {
		_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Timeout: to})
		mustCode(t, err, api.CodeInvalidArgument)
	}
	if _, err := e.attachment("pooled0", "vm1"); err == nil {
		t.Fatal("an attach with an invalid timeout left an attachment")
	}
	if cmds := e.fake("vm1").Commands(); slices.ContainsFunc(cmds, func(c string) bool { return strings.Contains(c, "fcp_pooled0") }) {
		t.Fatalf("qemu commands for an attach with an invalid timeout:\n%s", strings.Join(cmds, "\n"))
	}
}

// The error of an attach to a stopped host names the host state, which a
// refresh changes under the server lock. go test -race fails if the attach
// reads the state after it has released the lock.
func TestAttachStoppedHostState(t *testing.T) {
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": newVMFake()})
	srv.mu.Lock()
	h := srv.hosts["vm1"]
	srv.hostGoneLocked(h, "qemu process not found")
	srv.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			srv.mu.Lock()
			h.state = api.HostStopped
			srv.mu.Unlock()
		}
	}()
	for range 100 {
		_, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
		mustCode(t, err, api.CodeUnavailable)
	}
	<-done
}

func TestAttachShared(t *testing.T) {
	e := newTestEnv(t, "")
	a1, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	// host by uuid
	a2, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm2"})
	if err != nil {
		t.Fatal(err)
	}
	if a1.Serial != "0xc1ae0000" || a2.Serial != a1.Serial {
		t.Fatalf("serials differ: %s %s", a1.Serial, a2.Serial)
	}
	d, _ := e.c.Device(ctx, "shared0")
	if len(d.Attachments) != 2 || d.State != api.DeviceAttached {
		t.Fatalf("unexpected device %+v", d)
	}
	as, err := e.c.Attachments(ctx, "6ba7b810-9dad-11d1-80b4-00c04fd430c8", "")
	if err != nil || len(as) != 1 || as[0].Host != "vm1" {
		t.Fatalf("attachments by uuid: %+v %v", as, err)
	}
	// detach from vm1 by uuid
	if _, _, err := e.c.Detach(ctx, "shared0", "6ba7b810-9dad-11d1-80b4-00c04fd430c8", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	d, _ = e.c.Device(ctx, "shared0")
	if len(d.Attachments) != 1 || d.Attachments[0].Host != "vm2" {
		t.Fatalf("unexpected device %+v", d)
	}
	// Delete with force detaches first. Config devices cannot be deleted,
	// so test with a dynamic shared device
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "s1", Size: 256 << 20, Shared: true}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"vm1", "vm2"} {
		if _, _, err := e.c.Attach(ctx, "s1", api.AttachRequest{Host: h}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.c.DeleteDevice(ctx, "s1", true); err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Device(ctx, "s1")
	mustCode(t, err, api.CodeNotFound)
}

func TestAttachSingleHost(t *testing.T) {
	e := newTestEnv(t, "")
	// exclusive to vm1: vm2 cannot attach
	a1, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", SingleHost: true})
	if err != nil || !a1.SingleHost {
		t.Fatalf("exclusive attach: %+v %v", a1, err)
	}
	_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "has a single-host attachment to") {
		t.Fatalf("conflict %v", err)
	}
	// an attach of vm1 without the flag drops it: vm2 can attach then
	a1, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1"})
	if err != nil || a1.SingleHost {
		t.Fatalf("attach again without exclusive: %+v %v", a1, err)
	}
	if _, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm2"}); err != nil {
		t.Fatal(err)
	}
	// attached to two hosts: neither can become exclusive
	for _, h := range []string{"vm1", "vm2"} {
		_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: h, SingleHost: true})
		mustCode(t, err, api.CodeConflict)
		if !strings.Contains(err.Error(), "needs it attached nowhere else") {
			t.Fatalf("conflict %v", err)
		}
	}
	// After the detach from vm2, vm1 is the only holder and the flag persists.
	if _, _, err := e.c.Detach(ctx, "shared0", "vm2", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	if a1, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", SingleHost: true}); err != nil || !a1.SingleHost {
		t.Fatalf("exclusive after detach: %+v %v", a1, err)
	}
	as, err := e.c.Attachments(ctx, "", "shared0")
	if err != nil || len(as) != 1 || !as[0].SingleHost {
		t.Fatalf("attachments %+v %v", as, err)
	}
	// a detach ends the exclusive attachment: vm2 can attach
	if _, _, err := e.c.Detach(ctx, "shared0", "vm1", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm2"}); err != nil {
		t.Fatal(err)
	}
}

func TestDetachGuestHolds(t *testing.T) {
	e := newTestEnv(t, "")
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	f1 := e.fake("vm1")
	f1.Hold(a.QemuDeviceID)
	da, _, err := e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Timeout: 100 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	if da.State != api.AttachmentFailed || !strings.Contains(da.Error, "did not release") {
		t.Fatalf("unexpected attachment %+v", da)
	}
	d, _ := e.c.Device(ctx, "pooled0")
	if d.State != api.DeviceError {
		t.Fatalf("unexpected device state %s", d.State)
	}
	// attaching meanwhile is a conflict, here and elsewhere
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	// a repeated detach is a conflict and sends no second device_del
	_, _, err = e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	n := 0
	for _, c := range f1.Commands() {
		if strings.HasPrefix(c, "device_del") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected one device_del, got %d: %v", n, f1.Commands())
	}
	// the guest releases: the background waiter finalizes
	f1.Release(a.QemuDeviceID)
	e.waitDetached("pooled0", "vm1")
	if f1.HasObject(a.QemuObjectID) {
		t.Fatalf("object not deleted")
	}
}

// A server that stops while a detach waits for the guest leaves the
// attachment detaching, and the next server completes the detach.
func TestStopDuringDetach(t *testing.T) {
	e := newTestEnv(t, "")
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	f1, srv := e.fake("vm1"), e.srv
	f1.Hold(a.QemuDeviceID)
	done := make(chan error, 1)
	go func() {
		_, _, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: time.Minute})
		done <- err
	}()
	checkDetaching := func() {
		t.Helper()
		a, err := e.attachment("pooled0", "vm1")
		if err != nil || a.State != api.AttachmentDetaching || a.Error != "" {
			t.Fatalf("attachment %+v %v, want it detaching", a, err)
		}
	}
	e.waitDetaching("pooled0", "vm1")
	srv.Stop()
	mustCode(t, <-done, api.CodeUnavailable)
	checkDetaching()
	e.stop()
	e.start()
	checkDetaching()
	f1.Release(a.QemuDeviceID)
	e.waitDetached("pooled0", "vm1")
	if f1.HasObject(a.QemuObjectID) {
		t.Fatal("object not deleted")
	}
}

// A server that exits before a detach has sent device_del finds the device
// attached when it starts again, so the next detach sends device_del. The
// first detach waits for another operation of the host here.
func TestRestartBeforeDeviceDel(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed=%v", killed), func(t *testing.T) {
			e := newTestEnv(t, "")
			a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
			if err != nil {
				t.Fatal(err)
			}
			srv := e.srv
			h := srv.hosts["vm1"]
			h.opMu.Lock()
			done := make(chan error, 1)
			go func() {
				_, _, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 10 * time.Second})
				done <- err
			}()
			e.waitDetaching("pooled0", "vm1")
			// the state that a killed server leaves
			srv.mu.Lock()
			srv.saveStateLocked()
			saved, err := os.ReadFile(e.cfg.StateFile)
			srv.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			srv.Stop()
			h.opMu.Unlock()
			mustCode(t, <-done, api.CodeUnavailable)
			e.stop()
			if killed {
				if err := os.WriteFile(e.cfg.StateFile, saved, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e.start()
			if a, err := e.attachment("pooled0", "vm1"); err != nil || a.State != api.AttachmentAttached || a.Adopted {
				t.Fatalf("attachment after the restart: %+v %v", a, err)
			}
			if _, res, err := e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Timeout: 10 * time.Second}); err != nil || res != http.StatusOK {
				t.Fatalf("detach after the restart: %v %v", res, err)
			}
			if f := e.fake("vm1"); f.HasDevice(a.QemuDeviceID) || f.HasObject(a.QemuObjectID) {
				t.Fatal("the detach left the device or its backend in qemu")
			}
		})
	}
}

// A running VM whose monitor sockets are removed is unreachable, because the
// server cannot query its qemu any more. So the server does not trust the
// last device tree of the VM, and it looks for a pool file in the maps of the
// VM. The VM runs again when its socket is back.
func TestHostWithoutMonitorSocket(t *testing.T) {
	e := newTestEnv(t, "")
	setSockets := func(removed bool) api.Host {
		t.Helper()
		e.mu.Lock()
		e.noSocketsOfVM1 = removed
		e.mu.Unlock()
		e.srv.Refresh(ctx)
		h, err := e.c.Host(ctx, "vm1")
		if err != nil {
			t.Fatal(err)
		}
		return *h
	}
	if h := setSockets(true); h.State != api.HostUnreachable || h.Error != "no monitor socket" {
		t.Fatalf("host without a monitor socket: state %s, error %q", h.State, h.Error)
	}
	// Somebody plugs the file of pooled0 into vm1 without the server.
	e.mu.Lock()
	e.removed[101] = filepath.Join(e.cfg.Dir, "pooled0.raw")
	e.mu.Unlock()
	_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeUnavailable)
	if h := setSockets(false); h.State != api.HostRunning || h.Error != "" {
		t.Fatalf("host with its monitor socket: state %s, error %q", h.State, h.Error)
	}
}

// A query that fails makes a host unreachable. The server logs it, also for a
// host that never answered, and it publishes a host.updated event for a host
// that was running.
func TestHostUnreachableLogAndEvent(t *testing.T) {
	e := newTestEnv(t, "")
	e.mu.Lock()
	// The monitor of vm3 never answers, because the test has no fake for it.
	e.procs = append(e.procs, vmCmdline("vm3", 103))
	e.alive[103] = true
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if want := "host vm3: monitor qmp unreachable: "; strings.Count(e.logbuf.String(), want) != 1 {
		t.Fatalf("the log has not one line %q", want)
	}
	ch := e.srv.events.subscribe()
	defer e.srv.events.unsubscribe(ch)
	e.fake("vm1").SetUnreachable(true)
	e.srv.Refresh(ctx)
	for {
		select {
		case ev := <-ch:
			if h, ok := ev.Object.(api.Host); ok && ev.Type == api.EventHostUpdated && h.Name == "vm1" {
				if h.State != api.HostUnreachable || h.Error == "" {
					t.Fatalf("host.updated event shows state %s, error %q", h.State, h.Error)
				}
				return
			}
		default:
			t.Fatal("no host.updated event of vm1")
		}
	}
}

// The tree of a VM whose monitor does not answer may be too old to show a
// device that the VM has, so the maps of its qemu decide.
func TestAttachWhileOtherHostUnreachable(t *testing.T) {
	e := newTestEnv(t, "")
	e.mu.Lock()
	e.removed[102] = e.srv.filePath("pooled0") // the qemu of vm2 maps it
	e.mu.Unlock()
	e.fake("vm2").SetUnreachable(true)
	e.srv.Refresh(ctx)
	_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "vm2") {
		t.Fatalf("attach of a device of vm2: %v", err)
	}
	// A new tree does not have the device: the qemu maps the memory of a
	// device that it has released.
	e.fake("vm2").SetUnreachable(false)
	e.srv.Refresh(ctx)
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteDeviceInUse deletes a device that a VM has without an attachment.
// This happens when the server loses its state and the device is created
// again while the monitor of the VM does not answer.
func TestDeleteDeviceInUse(t *testing.T) {
	e := newTestEnv(t, "")
	d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn0", Size: 256 << 20})
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.removed[102] = d.Path // the qemu of vm2 maps it
	e.mu.Unlock()
	e.fake("vm2").SetUnreachable(true)
	e.srv.Refresh(ctx)
	err = e.c.DeleteDevice(ctx, d.Name, false)
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "vm2") {
		t.Fatalf("delete of a device of vm2: %v", err)
	}
	if _, err := os.Stat(d.Path); err != nil {
		t.Fatal(err)
	}
	if got, err := e.c.Device(ctx, d.Name); err != nil || got.Serial != d.Serial {
		t.Fatalf("device after the refused delete: %+v %v", got, err)
	}
	if err := e.c.DeleteDevice(ctx, d.Name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(d.Path); !os.IsNotExist(err) {
		t.Fatalf("file after the forced delete: %v", err)
	}
}

// A forced delete whose detach cannot finish yet says that the device is
// still attached, and it succeeds after the detach.
func TestDeleteDeviceWhileDetaching(t *testing.T) {
	e := newTestEnv(t, "")
	d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn0", Size: 256 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Attach(ctx, d.Name, api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	e.fake("vm1").SetFailBackendMapped(true)
	err = e.c.DeleteDevice(ctx, d.Name, true)
	mustCode(t, err, api.CodeConflict)
	if want := `still attached to "vm1" (detaching)`; !strings.Contains(err.Error(), want) {
		t.Fatalf("delete: %v, want %q", err, want)
	}
	e.fake("vm1").SetFailBackendMapped(false)
	e.waitDetached(d.Name, "vm1")
	if err := e.c.DeleteDevice(ctx, d.Name, false); err != nil {
		t.Fatal(err)
	}
}

func TestSlotSelection(t *testing.T) {
	// a slot reserved for a local device is used only when no other slot
	// is free, even if it is on the requested NUMA node
	e := newTestEnv(t, "")
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", NUMANode: new(1)})
	if err != nil || a.Slot.Bus != "ds0_hb1" {
		t.Fatalf("attach on node 1: %+v %v", a, err)
	}
	// only ds1_hb1 (reserved for vm1.memdev0) is left on node 1
	a, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", NUMANode: new(1)})
	if err != nil || a.Slot.NUMANode != 0 {
		t.Fatalf("attach took the reserved slot: %+v %v", a, err)
	}

	e = newTestEnv(t, "")
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Slot: "nosuch"})
	mustCode(t, err, api.CodeInvalidArgument)
	a, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Slot: "ds1_hb0"})
	if err != nil || a.Slot.Bus != "ds1_hb0" || a.Slot.HostBridge != "cxlhb0" || a.Slot.Kind != api.SlotDownstream {
		t.Fatalf("explicit slot: %+v %v", a, err)
	}
	_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", Slot: "ds1_hb0"})
	mustCode(t, err, api.CodeConflict)
	// a slot occupied by a device someone else plugged
	f1 := e.fake("vm1")
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendRAM, ID: "other", Size: 256 << 20})
	if err := f1.PlugDevice(qemu.CXLType3{ID: "foreign", Bus: "ds0_hb0", VolatileMemdev: "other", Serial: 7}); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", Slot: "ds0_hb0"})
	mustCode(t, err, api.CodeConflict)
	// NUMA node 0 is full, so the attach falls back to numa 1, avoiding the local device slot
	a, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", NUMANode: new(0)})
	if err != nil || a.Slot.Bus != "ds0_hb1" {
		t.Fatalf("fallback slot: %+v %v", a, err)
	}
	h, _ := e.c.Host(ctx, "vm1")
	if h.Slots[0].Device != "foreign" || h.Slots[0].Attachment != "" {
		t.Fatalf("unexpected foreign slot %+v", h.Slots[0])
	}
	// the last free slot is the local device's slot: a pool device takes it
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "d3", Size: 256 << 20}); err != nil {
		t.Fatal(err)
	}
	a, _, err = e.c.Attach(ctx, "d3", api.AttachRequest{Host: "vm1"})
	if err != nil || a.Slot.Bus != "ds1_hb1" {
		t.Fatalf("last slot: %+v %v", a, err)
	}
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "d4", Size: 256 << 20}); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.c.Attach(ctx, "d4", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
}

func TestLocalDevice(t *testing.T) {
	e := newTestEnv(t, "")
	d, err := e.c.Device(ctx, "vm1.memdev0")
	if err != nil || d.Scope != api.ScopeLocal || d.LocalHost != "vm1" || d.Serial != "0xc100e2e0" || d.Size != 256<<20 || d.Backend != api.BackendRAM {
		t.Fatalf("unexpected local device %+v %v", d, err)
	}
	_, _, err = e.c.Attach(ctx, "vm1.memdev0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeInvalidArgument)
	a, _, err := e.c.Attach(ctx, "vm1.memdev0", api.AttachRequest{Host: "vm1"})
	if err != nil || a.Slot.Bus != "ds1_hb1" || a.QemuObjectID != localObj || a.Serial != "0xc100e2e0" {
		t.Fatalf("unexpected attachment %+v %v", a, err)
	}
	f1 := e.fake("vm1")
	for _, c := range f1.Commands() {
		if strings.HasPrefix(c, "object_add") {
			t.Fatalf("object_add for a local device: %s", c)
		}
	}
	if _, _, err := e.c.Detach(ctx, "vm1.memdev0", "vm1", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range f1.Commands() {
		if strings.HasPrefix(c, "object_del") {
			t.Fatalf("object_del for a local device: %s", c)
		}
	}
	if !f1.HasObject(localObj) {
		t.Fatalf("local backend deleted")
	}
}

// A failed device_add deletes the backends that the attach added: the
// device is free, and the attach can be retried.
func TestDeviceAddFailure(t *testing.T) {
	e := newTestEnv(t, llm0Config)
	f1 := e.fake("vm1")
	for _, tc := range []struct {
		device     string
		persistent bool // the backends are the data and the label storage area
	}{
		{"pooled0", false},
		{"llm0", true},
	} {
		n := len(f1.Commands())
		f1.FailNextDeviceAdd(&qemu.Error{Command: "device_add", Desc: "something broke"})
		a, _, err := e.c.Attach(ctx, tc.device, api.AttachRequest{Host: "vm1"})
		mustCode(t, err, api.CodeUnavailable)
		if !strings.Contains(err.Error(), "something broke") || a.State != api.AttachmentFailed {
			t.Fatalf("%s: unexpected error %v %+v", tc.device, err, a)
		}
		ids := []string{a.QemuObjectID}
		if tc.persistent {
			ids = append(ids, a.QemuLSAObjectID)
		}
		// The failed attach sends an object_add for each backend, the
		// device_add and an object_del for each backend.
		var dels []string
		for _, id := range ids {
			if f1.HasObject(id) {
				t.Fatalf("%s: backend %s left after the failed device_add: %s", tc.device, id, f1)
			}
			dels = append(dels, "object_del "+id)
		}
		got := f1.Commands()[n:]
		if len(got) != 2*len(ids)+1 || !strings.HasPrefix(got[len(ids)], "device_add ") || !reflect.DeepEqual(got[len(ids)+1:], dels) {
			t.Fatalf("%s: qemu commands:\n%s", tc.device, strings.Join(got, "\n"))
		}
		d, _ := e.c.Device(ctx, tc.device)
		if d.State != api.DeviceFree || len(d.Attachments) != 0 {
			t.Fatalf("%s: unexpected device %+v", tc.device, d)
		}
		if _, _, err := e.c.Attach(ctx, tc.device, api.AttachRequest{Host: "vm1"}); err != nil {
			t.Fatalf("%s: retry: %v", tc.device, err)
		}
	}
}

// noAnswerMon is a fake qemu that gives no answer to device_add. If plug is
// set, the fake plugs the device before it fails to answer.
type noAnswerMon struct {
	*fake.Qemu
	plug bool
}

func (m noAnswerMon) DeviceAdd(ctx context.Context, d qemu.CXLType3) error {
	if m.plug {
		if err := m.Qemu.DeviceAdd(ctx, d); err != nil {
			return err
		}
	}
	return context.DeadlineExceeded
}

// An attach whose device_add has no answer keeps the device reserved until
// a device tree shows if qemu plugged the device. Until then the attachment
// stays attaching, so that nobody takes the device for attached.
func TestDeviceAddWithoutAnswer(t *testing.T) {
	for _, plug := range []bool{true, false} {
		f1 := newVMFake()
		srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": noAnswerMon{f1, plug}, "vm2": newVMFake()})
		a, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
		mustCode(t, err, api.CodeUnavailable)
		if a.State != api.AttachmentAttaching {
			t.Fatalf("plug %v: attachment %s after a device_add without an answer", plug, a.State)
		}
		_, _, err = srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
		mustCode(t, err, api.CodeConflict)
		// A tree query that fails does not confirm the attachment.
		f1.SetUnreachable(true)
		srv.refreshTrees(ctx)
		if _, res, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil || res != AttachAccepted {
			t.Fatalf("plug %v: attach while the host is unreachable: result %v, %v", plug, res, err)
		}
		f1.SetUnreachable(false)
		srv.refreshTrees(ctx)
		cur, err := attachmentOf(srv, "pooled0", "vm1")
		if plug {
			if err != nil || cur.State != api.AttachmentAttached || cur.Error != "" || !f1.HasDevice(a.QemuDeviceID) {
				t.Fatalf("plugged device: attachment %+v %v", cur, err)
			}
			continue
		}
		mustCode(t, err, api.CodeNotFound)
		if f1.HasObject(a.QemuObjectID) {
			t.Fatalf("backend %s left after the device tree showed no device: %s", a.QemuObjectID, f1)
		}
	}
}

// An attach without a result stays attaching over a server restart until a
// device tree shows the device.
func TestUnconfirmedAttachAfterRestart(t *testing.T) {
	e := newTestEnv(t, "")
	f1 := e.fake("vm1")
	f1.FailNextDeviceAdd(context.DeadlineExceeded)
	a, _, err := e.srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Owner: "k8s:vm1"})
	mustCode(t, err, api.CodeUnavailable)
	// qemu has plugged the device after all
	if err := f1.PlugDevice(qemu.CXLType3{ID: a.QemuDeviceID, Bus: a.Slot.Bus, VolatileMemdev: a.QemuObjectID, Serial: 0xc1ee0001}); err != nil {
		t.Fatal(err)
	}
	f1.SetUnreachable(true)
	e.stop()
	e.start()
	cur, err := e.attachment("pooled0", "vm1")
	if err != nil || cur.State != api.AttachmentAttaching {
		t.Fatalf("attachment after the restart without a device tree: %+v %v", cur, err)
	}
	f1.SetUnreachable(false)
	e.srv.Refresh(ctx)
	cur, err = e.attachment("pooled0", "vm1")
	if err != nil || cur.State != api.AttachmentAttached || cur.Adopted || cur.Owner != "k8s:vm1" || cur.QemuDeviceID != a.QemuDeviceID {
		t.Fatalf("attachment after the device tree: %+v %v", cur, err)
	}
}

func TestAdoptAndReconcile(t *testing.T) {
	e := newTestEnv(t, "")
	f1 := e.fake("vm1")
	// someone (vm-cxl-hotplug) plugs the local device
	if err := f1.PlugDevice(qemu.CXLType3{ID: "cxl_memdev0.hp1", Bus: "ds1_hb1", VolatileMemdev: localObj, Serial: 0xc100e2e0}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	a, err := e.attachment("vm1.memdev0", "vm1")
	if err != nil || !a.Adopted || a.QemuDeviceID != "cxl_memdev0.hp1" || a.State != api.AttachmentAttached {
		t.Fatalf("not adopted: %+v %v", a, err)
	}
	// someone removes it behind the server's back
	if err := f1.DeviceDel(ctx, "cxl_memdev0.hp1"); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	_, err = e.attachment("vm1.memdev0", "vm1")
	mustCode(t, err, api.CodeNotFound)
}

// Discovery skips a qemu process whose command line it cannot read. The host
// keeps its attachments while its recorded process runs, also over a server
// restart, so that no other VM gets the unshared device.
func TestUndiscoveredRunningQemuKept(t *testing.T) {
	e := newTestEnv(t, "")
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Owner: "k8s:a"}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	vm1 := e.procs[0]
	e.procs = e.procs[1:] // pid 101 still runs
	e.mu.Unlock()
	check := func(when string) {
		t.Helper()
		if _, err := e.attachment("pooled0", "vm1"); err != nil {
			t.Fatalf("%s: attachment dropped: %v", when, err)
		}
		_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
		mustCode(t, err, api.CodeConflict)
	}
	e.srv.Refresh(ctx)
	check("refresh")
	e.stop()
	e.start()
	check("server restart")
	// discovery lists the process again
	e.mu.Lock()
	e.procs = append([]*qemu.Process{vm1}, e.procs...)
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if a, err := e.attachment("pooled0", "vm1"); err != nil || a.State != api.AttachmentAttached || a.Owner != "k8s:a" || a.Adopted {
		t.Fatalf("attachment after discovery: %+v %v", a, err)
	}
	// the process exits
	e.mu.Lock()
	e.procs = e.procs[1:]
	delete(e.alive, 101)
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	if a, err := e.attachment("pooled0", "vm1"); err == nil {
		t.Fatalf("attachment of a gone qemu kept: %+v", a)
	}
}

func TestPersistenceAndRestart(t *testing.T) {
	e := newTestEnv(t, "")
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn", Size: 256 << 20, Shared: true}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"vm1", "vm2"} {
		if _, _, err := e.c.Attach(ctx, "dyn", api.AttachRequest{Host: h, Owner: "k8s:" + h}); err != nil {
			t.Fatal(err)
		}
	}
	e.stop()
	// server restart: same qemus
	e.start()
	d, err := e.c.Device(ctx, "dyn")
	if err != nil || len(d.Attachments) != 2 || d.Serial != "0xc1ae0001" {
		t.Fatalf("device not restored: %+v %v", d, err)
	}
	// attachment owners survive
	if d.Attachments[0].Owner != "k8s:"+d.Attachments[0].Host || d.Attachments[1].Owner != "k8s:"+d.Attachments[1].Host {
		t.Fatalf("attachment owners not restored: %+v", d.Attachments)
	}
	// hotplug counters survive
	if _, _, err := e.c.Detach(ctx, "dyn", "vm1", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	a, _, err := e.c.Attach(ctx, "dyn", api.AttachRequest{Host: "vm1"})
	if err != nil || a.QemuDeviceID != "fcp_dyn.hp2" {
		t.Fatalf("counter not restored: %+v %v", a, err)
	}
	// qemu of vm2 restarts: its attachments are dropped
	e.stop()
	e.mu.Lock()
	e.procs[1] = vmCmdline("vm2", 202)
	e.alive[202] = true
	delete(e.alive, 102)
	e.fakes["/e2e/vm2/qmp.sock"] = newVMFake()
	e.mu.Unlock()
	e.start()
	as, err := e.c.Attachments(ctx, "", "dyn")
	if err != nil || len(as) != 1 || as[0].Host != "vm1" {
		t.Fatalf("unexpected attachments after qemu restart: %+v %v", as, err)
	}
	h, _ := e.c.Host(ctx, "vm2")
	if h.PID != 202 || h.State != api.HostRunning {
		t.Fatalf("unexpected host %+v", h)
	}
	// vm1 stops
	e.mu.Lock()
	e.procs = e.procs[1:]
	delete(e.alive, 101)
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	h, _ = e.c.Host(ctx, "vm1")
	if h.State != api.HostStopped || len(h.Attachments) != 0 {
		t.Fatalf("unexpected stopped host %+v", h)
	}
	_, _, err = e.c.Attach(ctx, "dyn", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeUnavailable)
}

// subscribers returns the number of subscribers of the broker.
func (b *broker) subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

func TestEvents(t *testing.T) {
	e := newTestEnv(t, "")
	ectx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	got := make(chan client.Event, 100)
	go func() {
		_ = e.c.Events(ectx, func(ev client.Event) error {
			got <- ev
			return nil
		})
	}()
	// the stream subscribes before the attach
	for e.srv.events.subscribers() == 0 {
		if ectx.Err() != nil {
			t.Fatal("no event subscription")
		}
		time.Sleep(time.Millisecond)
	}
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-got:
			if ev.Type == api.EventAttachmentUpdated && strings.Contains(string(ev.Object), `"state":"attached"`) {
				return
			}
		case <-ectx.Done():
			t.Fatal("no attachment.updated event")
		}
	}
}

// An open event stream does not hold up the shutdown of the HTTP server.
func TestShutdownWithEventStream(t *testing.T) {
	e := newTestEnv(t, "")
	hs := httptest.NewUnstartedServer(e.srv.Handler())
	hs.Config.RegisterOnShutdown(e.srv.CloseEvents)
	hs.Start()
	defer hs.Close()
	resp, err := http.Get(hs.URL + api.PathEvents())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != ": fake-cxl-pool events\n" {
		t.Fatalf("event stream: %q %v", line, err)
	}
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := hs.Config.Shutdown(sctx); err != nil {
		t.Fatalf("shutdown with an open event stream: %v", err)
	}
}

// The background waiter of a detach and a reconcile that finds the
// device leaked do not race (run with -race).
func TestLeakedWhileWaiting(t *testing.T) {
	e := newTestEnv(t, "")
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	e.fake("vm1").Hold(a.QemuDeviceID)
	// the detach times out, the background waiter polls the device
	_, _, err = e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	e.srv.mu.RLock()
	att := e.srv.atts[a.ID]
	e.srv.mu.RUnlock()
	time.Sleep(100 * time.Millisecond)
	e.srv.markLeaked(att)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		e.srv.mu.RLock()
		waiting := att.bgWaiting
		e.srv.mu.RUnlock()
		if !waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the background waiter of a leaked attachment did not end")
		}
	}
}

func TestConfigErrors(t *testing.T) {
	for _, bad := range []string{
		"devices: [{name: x}]",
		"devices: [{name: x, size: 256Mi}]",
		"devices: [{name: x, size: 256Mi, serial: 1}, {name: x, size: 256Mi, serial: 2}]",
		"devices: [{name: x, size: 256Mi, serial: 0xffffffffffffffff}]",
		`devices: [{name: x, size: 256Mi, serial: "0xffffffffffffffff"}]`,
		"unknownKey: 1",
		"discovery: {interval: -1s}",
		"detachTimeout: -5s",
		"discovery: {control: x}",
		`discovery: {slots: ["["]}`,
	} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	for _, bad := range []string{"Pool-A", "-a", "a-", "a_b", "a.b", strings.Repeat("a", 64)} {
		_, err := ParseConfig([]byte("name: " + bad + "\n"))
		if err == nil || err.Error() != "name must be a DNS label (lower-case letters, digits, '-')" {
			t.Errorf("name %q: %v", bad, err)
		}
	}
	for _, good := range []string{"pool-a", strings.Repeat("a", 63)} {
		if cfg, err := ParseConfig([]byte("name: " + good + "\n")); err != nil || cfg.Name != good {
			t.Errorf("name %q: %+v %v", good, cfg, err)
		}
	}
	cfg := DefaultConfig()
	if cfg.Listen != "127.0.0.1:9909" || cfg.Dir != "/tmp/fake-cxl-pool" || cfg.StateFile != "/tmp/fake-cxl-pool.state.json" ||
		uint64(*cfg.SerialBase) != 0xc1ee0000 || uint64(*cfg.SharedSerialBase) != 0xc1ae0000 ||
		cfg.Name != "fake-cxl-pool" || cfg.Discovery.Control != "" || cfg.Discovery.Slots != nil {
		t.Fatalf("unexpected defaults %+v", cfg)
	}
}

// A server that cannot write its state file does not start. A server that
// can writes the state file at once.
func TestStateFileNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := t.TempDir()
	readOnly := filepath.Join(dir, "ro")
	if err := os.Mkdir(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig([]byte(poolConfig(dir, pooled0)))
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateFile = filepath.Join(readOnly, "state.json")
	opts := Options{Logger: log.New(t.Output(), "", 0)}
	if _, err := New(cfg, opts); err == nil || !strings.Contains(err.Error(), "state file "+cfg.StateFile) {
		t.Fatalf("New with a state file that it cannot write: %v", err)
	}
	cfg.StateFile = filepath.Join(dir, "state.json")
	if _, err := New(cfg, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cfg.StateFile); err != nil {
		t.Fatalf("state file not written: %v", err)
	}
}

func TestLeakedDetach(t *testing.T) {
	e := newTestEnv(t, "")
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	f1 := e.fake("vm1")
	f1.SetLeakOnRelease(true)
	f1.Hold(a.QemuDeviceID)
	_, _, err = e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	// the guest removes the device with its memory still online
	f1.Release(a.QemuDeviceID)
	deadline := time.Now().Add(time.Minute)
	var cur *api.Attachment
	for {
		cur, err = e.attachment("pooled0", "vm1")
		if err == nil && cur.State == api.AttachmentFailed && strings.Contains(cur.Error, "leaked") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not marked leaked: %+v %v", cur, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(cur.Error, "leaked") {
		t.Fatalf("unexpected error %q", cur.Error)
	}
	d, _ := e.c.Device(ctx, "pooled0")
	if d.State != api.DeviceError {
		t.Fatalf("unexpected device state %s", d.State)
	}
	// not handed to another host, the slot is free for others
	_, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
	a2, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", Slot: a.Slot.Bus})
	if err != nil || a2.Slot.Bus != a.Slot.Bus {
		t.Fatalf("slot of a leaked device not reusable: %+v %v", a2, err)
	}
	// forget with force
	_, _, err = e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{})
	mustCode(t, err, api.CodeConflict)
	if _, _, err := e.c.Detach(ctx, "pooled0", "vm1", client.DetachOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.c.Device(ctx, "pooled0"); d.State != api.DeviceFree {
		t.Fatalf("unexpected device state %s", d.State)
	}
	// A device_del that finds no device still checks whether the backend
	// leaked. This happens after a surprise removal behind the server, when
	// the guest keeps the memory online.
	a, _, err = e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	if err != nil {
		t.Fatal(err)
	}
	f2 := e.fake("vm2")
	f2.SetLeakOnRelease(true)
	f2.Hold(a.QemuDeviceID)
	if err := f2.DeviceDel(ctx, a.QemuDeviceID); err != nil {
		t.Fatal(err)
	}
	f2.Release(a.QemuDeviceID)
	da, _, err := e.c.Detach(ctx, "pooled0", "vm2", client.DetachOptions{Timeout: time.Second})
	mustCode(t, err, api.CodeConflict)
	if da.State != api.AttachmentFailed || !strings.Contains(da.Error, "leaked") {
		t.Fatalf("leak not detected: %+v", da)
	}
}

func TestUUIDWithoutDashesAndFilters(t *testing.T) {
	e := newTestEnv(t, "")
	r, err := e.c.Resolve(ctx, "", "6ba7b8109dad11d180b400c04fd430c8")
	if err != nil || r.Name != "vm1" {
		t.Fatalf("resolve by machine-id: %+v %v", r, err)
	}
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "6BA7B8109DAD11D180B400C04FD430C8"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.c.Detach(ctx, "pooled0", "6ba7b810-9dad-11d1-80b4-00c04fd430c8", client.DetachOptions{}); err != nil {
		t.Fatal(err)
	}
	e.stop()
	e.cfg.Discovery.Names = []string{"vm2*"}
	e.start()
	hs, err := e.c.Hosts(ctx)
	if err != nil || len(hs) != 1 || hs[0].Name != "vm2" {
		t.Fatalf("discovery filter: %+v %v", hs, err)
	}
}

// A VM without a name is the host qemu-<pid>, and discovery.names matches
// that name. So a server that restarts with such a pattern keeps the
// attachments of the VM, and one whose patterns do not match does not start.
func TestUnnamedVMMatchesDiscoveryNames(t *testing.T) {
	e := newTestEnv(t, "")
	e.stop()
	vm := qemu.ParseCmdline([]string{"qemu-system-x86_64", "-qmp", "unix:/e2e/unnamed/qmp.sock,server,nowait"})
	vm.PID, vm.StartTime = 103, 1103
	e.fakes["/e2e/unnamed/qmp.sock"] = newVMFake()
	e.procs = append(e.procs, vm)
	e.alive[103] = true
	e.start()
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "qemu-103", Owner: "k8s:a"}); err != nil {
		t.Fatal(err)
	}
	e.stop()
	vm.Name = "" // as the next discovery finds it
	e.cfg.Discovery.Names = []string{"vm*"}
	e.checkNoStart("device pooled0 is attached to qemu-103, but discovery.names does not match this VM any more")
	e.cfg.Discovery.Names = []string{"qemu-*", "vm2"}
	e.start()
	if hs, err := e.c.Hosts(ctx); err != nil || len(hs) != 2 || hs[0].Name != "qemu-103" || hs[0].State != api.HostRunning || hs[1].Name != "vm2" {
		t.Fatalf("hosts with discovery.names %v: %+v %v", e.cfg.Discovery.Names, hs, err)
	}
	if a, err := e.attachment("pooled0", "qemu-103"); err != nil || a.Owner != "k8s:a" {
		t.Fatalf("attachment after the restart: %+v %v", a, err)
	}
	_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm2"})
	mustCode(t, err, api.CodeConflict)
}

func TestReservedSocketSkipped(t *testing.T) {
	e := newTestEnv(t, "")
	e.stop()
	e.mu.Lock()
	p := vmCmdline("vm3", 103)
	// qmp-e2e.sock is first in the list, and the server must not use it.
	p.QMPSockets = append([]string{"/e2e/vm3/qmp-e2e.sock"}, p.QMPSockets...)
	e.procs = append(e.procs, p)
	e.alive[103] = true
	e.fakes["/e2e/vm3/qmp.sock"] = newVMFake()
	e.fakes["/e2e/vm3/qmp-e2e.sock"] = newVMFake()
	e.mu.Unlock()
	e.start()
	h, err := e.c.Host(ctx, "vm3")
	if err != nil || h.QMP != "/e2e/vm3/qmp.sock" || h.State != api.HostRunning {
		t.Fatalf("unexpected host %+v %v", h, err)
	}
}

func TestFMWCapacityAndHotRemove(t *testing.T) {
	e := newTestEnv(t, "")
	e.stop()
	f1 := e.fake("vm1")
	// 512M window on cxlhb0, 256M on cxlhb1 (as reported by qemu)
	f1.SetFMW([]qemu.FMWWindow{{Targets: []string{"cxlhb0"}, Size: 512 << 20}, {Targets: []string{"cxlhb1"}, Size: 256 << 20}})
	f2 := e.fake("vm2")
	f2.SetStock(true)
	// one 1G window interleaved over both host bridges
	f2.SetFMW([]qemu.FMWWindow{{Targets: []string{"cxlhb0", "cxlhb1"}, Size: 1 << 30}})
	e.start()
	h1, _ := e.c.Host(ctx, "vm1")
	h2, _ := e.c.Host(ctx, "vm2")
	if !h1.HotRemoveCapable || h2.HotRemoveCapable {
		t.Fatalf("unexpected hotRemoveCapable %v %v", h1.HotRemoveCapable, h2.HotRemoveCapable)
	}
	if h1.HostBridges[0].FMWSize != 512<<20 {
		t.Fatalf("fmw from qemu not used: %+v", h1.HostBridges)
	}
	// its targets share an interleaved window
	if h2.HostBridges[0].FMWSize != 512<<20 || h2.HostBridges[1].FMWSize != 512<<20 {
		t.Fatalf("interleaved fmw counted per target: %+v", h2.HostBridges)
	}
	// pooled0 (512M) fills cxlhb0
	a, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", NUMANode: new(0)})
	if err != nil || a.Slot.HostBridge != "cxlhb0" {
		t.Fatalf("attach: %+v %v", a, err)
	}
	// shared0 (256M) does not fit under cxlhb0
	_, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", Slot: "ds1_hb0"})
	mustCode(t, err, api.CodeConflict)
	a, _, err = e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", NUMANode: new(0)})
	if err != nil || a.Slot.HostBridge != "cxlhb1" {
		t.Fatalf("attach falls back to cxlhb1: %+v %v", a, err)
	}
	if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "d1", Size: 256 << 20}); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.c.Attach(ctx, "d1", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "room") {
		t.Fatalf("unexpected error %v", err)
	}
}

// A device that the server did not attach, of another pool server for
// instance, takes room in the fixed memory window of its host bridge, too.
// This also holds for a device without an id, which the server does not
// adopt. The server counts each of its own attachments once.
func TestFMWCountsOtherDevices(t *testing.T) {
	t.Run("with id", func(t *testing.T) { testFMWCountsOther(t, "other0", "other0", 0xc1ff0001) })
	t.Run("without id", func(t *testing.T) { testFMWCountsOther(t, "", localObj, 0xc100e2e0) })
}

func testFMWCountsOther(t *testing.T, id, backend string, serial uint64) {
	e := newTestEnv(t, "")
	e.stop()
	f1 := e.fake("vm1")
	f1.SetFMW([]qemu.FMWWindow{{Targets: []string{"cxlhb0"}, Size: 512 << 20}, {Targets: []string{"cxlhb1"}, Size: 4 << 30}})
	f1.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: backend, Size: 256 << 20, MemPath: "/other/o0.raw", Share: true})
	if err := f1.PlugDevice(qemu.CXLType3{ID: id, Bus: "ds0_hb0", VolatileMemdev: backend, Serial: serial}); err != nil {
		t.Fatal(err)
	}
	e.start()
	// pooled0 (512M) does not fit next to the 256M device
	_, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Slot: "ds1_hb0"})
	mustCode(t, err, api.CodeConflict)
	if !strings.Contains(err.Error(), "fixed memory window 512Mi, attached 0, other devices 256Mi") {
		t.Fatalf("unexpected error %v", err)
	}
	// shared0 (256M) fits
	if _, _, err := e.c.Attach(ctx, "shared0", api.AttachRequest{Host: "vm1", Slot: "ds1_hb0"}); err != nil {
		t.Fatal(err)
	}
	e.srv.Refresh(ctx)
	e.srv.mu.RLock()
	other := e.srv.otherBytesLocked(e.srv.hosts["vm1"])
	e.srv.mu.RUnlock()
	if len(other) != 1 || other["cxlhb0"] != 256<<20 {
		t.Fatalf("other devices %v, expected 256M under cxlhb0", other)
	}
	if as, _ := e.srv.Attachments(AttachmentFilter{Host: "vm1"}); len(as) != 1 || as[0].Device != "shared0" {
		t.Fatalf("attachments %+v, expected only shared0", as)
	}
}

// A device that a stock qemu does not delete keeps its failed attachment
// and its slot. After a forced detach it is not adopted.
func TestZombieNotAdopted(t *testing.T) {
	e := newTestEnv(t, "")
	f1 := e.fake("vm1")
	f1.SetStock(true)
	a, _, err := e.c.Attach(ctx, "vm1.memdev0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	da, _, err := e.c.Detach(ctx, "vm1.memdev0", "vm1", client.DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	if da.State != api.AttachmentFailed {
		t.Fatalf("unexpected attachment %+v", da)
	}
	// reconcile keeps it: the device is still in qemu
	e.srv.Refresh(ctx)
	if cur, err := e.attachment("vm1.memdev0", "vm1"); err != nil || cur.State != api.AttachmentFailed {
		t.Fatalf("unexpected attachment %+v %v", cur, err)
	}
	if _, _, err := e.c.Detach(ctx, "vm1.memdev0", "vm1", client.DetachOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	// The zombie is still in qemu. It must not come back as attached,
	// neither before nor after a server restart.
	for i := range 2 {
		e.srv.Refresh(ctx)
		if _, err := e.attachment("vm1.memdev0", "vm1"); !api.IsCode(err, api.CodeNotFound) {
			t.Fatalf("zombie %s adopted (round %d): %v", a.QemuDeviceID, i, err)
		}
		h, _ := e.c.Host(ctx, "vm1")
		if h.Slots[3].Device != a.QemuDeviceID {
			t.Fatalf("zombie slot looks free: %+v", h.Slots[3])
		}
		e.stop()
		e.start()
	}
}

// A client that gives up does not turn the detach into a timeout.
func TestDetachIgnoresClientCancel(t *testing.T) {
	f := newVMFake()
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": f})
	a, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	f.Hold(a.QemuDeviceID)
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.Release(a.QemuDeviceID)
	}()
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	da, res, err := srv.Detach(cctx, "pooled0", "vm1", DetachOptions{Timeout: 5 * time.Second})
	if err != nil || res != DetachDone || da.State != api.AttachmentDetached {
		t.Fatalf("detach after client cancel: %v %v %+v", res, err, da)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Fatalf("detach returned before the guest released the device")
	}
	if f.HasObject(a.QemuObjectID) {
		t.Fatalf("object-del skipped")
	}
}

// slowAddMon is a fake qemu whose device_add takes a while.
type slowAddMon struct{ *fake.Qemu }

func (s slowAddMon) DeviceAdd(ctx context.Context, d qemu.CXLType3) error {
	time.Sleep(30 * time.Millisecond)
	return s.Qemu.DeviceAdd(ctx, d)
}

// Concurrent attaches and detaches of an attaching device do not race
// (run with -race).
func TestConcurrentAttachDetachNoRace(t *testing.T) {
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": slowAddMon{newVMFake()}})
	var wg sync.WaitGroup
	attach := func() { _, _, _ = srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}) }
	wg.Go(attach)
	for range 20 {
		wg.Go(attach)
		_, _, _ = srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: time.Second})
		time.Sleep(3 * time.Millisecond)
	}
	wg.Wait()
}

// An attach that finds an attaching attachment after its tree query, the
// reservation of another attach request, waits for that attach instead of
// reporting the device as attached.
func TestAttachWaitsForAttachAfterTreeQuery(t *testing.T) {
	g := newGatedMon(newVMFake())
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": g})
	g.arm()
	type result struct {
		a   api.Attachment
		res AttachResult
		err error
	}
	done := make(chan result)
	go func() {
		a, res, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1", Timeout: "50ms"})
		done <- result{a, res, err}
	}()
	<-g.snap
	// Another attach request has reserved the device and its slot, and its
	// device_add has not ended yet.
	srv.mu.Lock()
	id := api.AttachmentID("pooled0", "vm1")
	srv.atts[id] = &attachment{Attachment: api.Attachment{ID: id, Device: "pooled0", Host: "vm1",
		Slot: api.Slot{Bus: "ds0_hb0"}, State: api.AttachmentAttaching}, done: make(chan struct{})}
	srv.mu.Unlock()
	close(g.gate)
	r := <-done
	if r.err != nil || r.res != AttachAccepted || r.a.State != api.AttachmentAttaching {
		t.Fatalf("attach during another attach: result %d, state %s, error %v (expected %d, %s)",
			r.res, r.a.State, r.err, AttachAccepted, api.AttachmentAttaching)
	}
}

// The hotplug counter is seeded from the device ids qemu already has.
func TestHotplugCounterSeededFromQemu(t *testing.T) {
	dir := t.TempDir()
	f := newVMFake()
	// Leftovers of an earlier server run without a state file: a device
	// that no configured device owns, an object whose object-del failed
	// and the LSA backend of a persistent device.
	obj := "fcp_gone.hp3"
	f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: obj, Size: 256 << 20, MemPath: filepath.Join(dir, "x.raw"), Share: true})
	if err := f.PlugDevice(qemu.CXLType3{ID: obj, Bus: "ds0_hb0", VolatileMemdev: obj, Serial: 1}); err != nil {
		t.Fatal(err)
	}
	f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_pooled0.hp5", Size: 256 << 20, MemPath: filepath.Join(dir, "y.raw")})
	f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendFile, ID: "fcp_pooled0.hp7-lsa", Size: lsaSize, MemPath: filepath.Join(dir, "y.lsa")})
	srv := newServerWith(t, poolConfig(dir, pooled0), map[string]qemu.Monitor{"vm1": f})
	a, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil || a.QemuDeviceID != "fcp_pooled0.hp8" {
		t.Fatalf("attach: %+v %v", a, err)
	}
}

// A pool device cannot have the serial of a local device of the host it is
// attached to.
func TestSerialCollisionWithLocalDevice(t *testing.T) {
	cfg := "devices:\n  - name: cfg0\n    size: 256M\n    serial: 0xc100e2e0\n"
	f1, f2 := newVMFake(), newVMFake()
	for _, f := range []*fake.Qemu{f1, f2} {
		f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendRAM, ID: localObj, Size: 256 << 20, Share: true})
	}
	srv := newServerWith(t, poolConfig(t.TempDir(), cfg), map[string]qemu.Monitor{"vm1": f1, "vm2": f2})
	_, err := srv.CreateDevice(api.DeviceCreate{Name: "d1", Size: api.Size(256 << 20), Serial: "0xc100e2e0"})
	mustCode(t, err, api.CodeConflict)
	// vm1 and vm2 both have the local device with serial 0xc100e2e0
	_, _, err = srv.Attach(ctx, "cfg0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	// local devices of different hosts may share a serial
	for _, h := range []string{"vm1", "vm2"} {
		if _, _, err := srv.Attach(ctx, h+".memdev0", api.AttachRequest{Host: h}); err != nil {
			t.Fatal(err)
		}
	}
}

// A device of the configuration with the serial of a device of the state
// stops the server at its start, before it changes the state.
func TestStateSerialConflict(t *testing.T) {
	e := newTestEnv(t, "")
	d, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn", Size: 256 << 20, Shared: true})
	if err != nil {
		t.Fatal(err)
	}
	e.stop()
	sn, err := cxlapi.ParseSerial(d.Serial)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(e.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.Devices = append(e.cfg.Devices, DeviceConfig{Name: "static", Size: 256 << 20, Shared: true, Serial: api.Serial(sn)})
	if _, err := New(e.cfg, Options{Logger: log.New(e.t.Output(), "", 0)}); err == nil || !strings.Contains(err.Error(), "device dyn") {
		t.Fatalf("a server with two devices of serial %s: %v", d.Serial, err)
	}
	if after, err := os.ReadFile(e.cfg.StateFile); err != nil || string(after) != string(before) {
		t.Fatalf("the state file changed: %v", err)
	}
}

// stopVM1 stops the qemu of vm1 (pid 101).
func (e *testEnv) stopVM1() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.procs = e.procs[1:]
	delete(e.alive, 101)
}

// checkNoStart checks that the server does not start, because of an error
// that contains want, and that the state file stays as it is.
func (e *testEnv) checkNoStart(want string) {
	e.t.Helper()
	before, err := os.ReadFile(e.cfg.StateFile)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := New(e.cfg, e.options()); err == nil || !strings.Contains(err.Error(), want) {
		e.t.Fatalf("started with a configuration that does not fit an attachment: %v, expected an error with %q", err, want)
	}
	if after, err := os.ReadFile(e.cfg.StateFile); err != nil || string(after) != string(before) {
		e.t.Fatalf("the state file changed: %v", err)
	}
}

// The server does not start if its configuration changes or removes a device
// that is attached to a running VM, or excludes the VM, because the VM keeps
// the device as it was plugged. It starts with that configuration after the
// VM stopped.
func TestStateAttachedDeviceChanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(c *Config, pooled0 *DeviceConfig)
		want   string
	}{
		{"serial", func(_ *Config, d *DeviceConfig) { d.Serial++ },
			"device pooled0 is attached to vm1 with serial 0xc1ee0001, the configuration gives it 0xc1ee0002"},
		{"shared", func(_ *Config, d *DeviceConfig) { d.Shared = true },
			"device pooled0 is attached to vm1 with size 512Mi, shared false"},
		{"size", func(_ *Config, d *DeviceConfig) { d.Size = 1 << 30 }, "the configuration gives it size 1Gi"},
		{"persistent", func(_ *Config, d *DeviceConfig) { d.Persistent = true }, "persistent true"},
		{"dir", func(c *Config, _ *DeviceConfig) { c.Dir += "-new" }, "pool-new/pooled0.raw"},
		{"removed", func(c *Config, _ *DeviceConfig) { c.Devices = c.Devices[:1] },
			"device pooled0 is attached to vm1, but the configuration does not have it any more"},
		{"vm excluded", func(c *Config, _ *DeviceConfig) { c.Discovery.Names = []string{"vm2*"} },
			"device pooled0 is attached to vm1, but discovery.names does not match this VM any more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, "")
			if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
				t.Fatal(err)
			}
			e.stop()
			i := slices.IndexFunc(e.cfg.Devices, func(d DeviceConfig) bool { return d.Name == "pooled0" })
			tc.change(e.cfg, &e.cfg.Devices[i])
			e.checkNoStart(tc.want)
			e.stopVM1()
			e.start()
			if as, err := e.c.Attachments(ctx, "", ""); err != nil || len(as) != 0 {
				t.Fatalf("attachments after the VM stopped: %+v %v", as, err)
			}
		})
	}
}

// A server that restarts with the same configuration starts and keeps every
// attachment, also with the state file of an older server, which has no
// static devices.
func TestStateAttachedSameConfig(t *testing.T) {
	for _, older := range []bool{false, true} {
		e := newTestEnv(t, llm0Config)
		if _, err := e.c.CreateDevice(ctx, api.DeviceCreate{Name: "dyn", Size: 256 << 20, Persistent: true}); err != nil {
			t.Fatal(err)
		}
		attached := []string{"dyn", "llm0", "pooled0", "vm1.memdev0"}
		for _, d := range attached {
			if _, _, err := e.c.Attach(ctx, d, api.AttachRequest{Host: "vm1", Owner: "k8s:" + d}); err != nil {
				t.Fatal(err)
			}
		}
		e.stop()
		if older {
			e.editState(func(st *persistedState) {
				st.Devices = slices.DeleteFunc(st.Devices, func(d persistedDevice) bool { return d.Static })
				if len(st.Devices) != 1 {
					t.Fatalf("devices created at run time in the state file: %+v", st.Devices)
				}
			})
		}
		e.start()
		as, err := e.c.Attachments(ctx, "vm1", "")
		if err != nil || len(as) != len(attached) {
			t.Fatalf("older state %v: attachments after the restart: %+v %v", older, as, err)
		}
		for i, a := range as {
			if a.Device != attached[i] || a.State != api.AttachmentAttached || a.Owner != "k8s:"+a.Device {
				t.Fatalf("older state %v: attachment after the restart: %+v", older, a)
			}
		}
	}
}

// editState changes the state file.
func (e *testEnv) editState(edit func(st *persistedState)) {
	e.t.Helper()
	b, err := os.ReadFile(e.cfg.StateFile)
	if err != nil {
		e.t.Fatal(err)
	}
	var st persistedState
	if err := json.Unmarshal(b, &st); err != nil {
		e.t.Fatal(err)
	}
	edit(&st)
	if b, err = json.Marshal(&st); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.cfg.StateFile, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// objectDelMon is a fake qemu whose object-del of a pooled backend waits
// until the test releases it.
type objectDelMon struct {
	*fake.Qemu
	entered chan struct{}
	release chan struct{}
	waited  chan struct{} // gets a value when a wait for a device deletion ends
}

func (m *objectDelMon) ObjectDel(ctx context.Context, id string) error {
	select {
	case m.entered <- struct{}{}:
		<-m.release
	default:
	}
	return m.Qemu.ObjectDel(ctx, id)
}

func (m *objectDelMon) WaitDeviceDeleted(ctx context.Context, id string) error {
	err := m.Qemu.WaitDeviceDeleted(ctx, id)
	select {
	case m.waited <- struct{}{}:
	default:
	}
	return err
}

// A detach that finds the attachment already finalized by another caller
// does not report "detached" before that caller has finished: the
// attachment is still in the server until then.
func TestDetachWaitsForFinalizer(t *testing.T) {
	m := &objectDelMon{Qemu: newVMFake(), entered: make(chan struct{}, 1), release: make(chan struct{}), waited: make(chan struct{}, 1)}
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": m})
	if _, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	first := func() {
		if _, res, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 5 * time.Second}); err != nil || res != DetachDone {
			t.Errorf("first detach: %v %v", res, err)
		}
	}
	wg.Go(first)
	<-m.entered // the first detach is in object-del
	<-m.waited
	type reply struct {
		res DetachResult
		err error
	}
	done := make(chan reply, 1)
	wg.Go(func() {
		_, res, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 5 * time.Second})
		done <- reply{res, err}
	})
	<-m.waited // the second detach saw the device gone
	var r reply
	early := false
	select {
	case r = <-done:
		early = true
		t.Errorf("second detach returned %v %v while the first is in object-del", r.res, r.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(m.release)
	wg.Wait()
	if !early {
		r = <-done
	}
	if r.err != nil || r.res != DetachDone {
		t.Fatalf("second detach: %v %v", r.res, r.err)
	}
	if _, err := attachmentOf(srv, "pooled0", "vm1"); err == nil {
		t.Fatalf("attachment still there after both detaches")
	}
}

// A local device takes the size and the serial of the backend that its VM
// has now, also when the VM restarts with another backend of the same
// name.
func TestLocalDeviceRefreshedOnRestart(t *testing.T) {
	e := newTestEnv(t, "")
	e.mu.Lock()
	delete(e.alive, 101)
	e.alive[201] = true
	e.procs[0] = vmCmdline("vm1", 201, "-uuid", "6BA7B810-9DAD-11D1-80B4-00C04FD430C8",
		"-object", "memory-backend-ram,id=beram_cxl_memdev0__bus_ds1_hb1__sn_0xc100e2e5,share=on,size=512M")
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	d, err := e.c.Device(ctx, "vm1.memdev0")
	if err != nil || d.Serial != "0xc100e2e5" || d.Size != 512<<20 {
		t.Fatalf("local device after the restart: %+v %v", d, err)
	}
}

// delFailMon is a fake qemu whose device_del waits until the test releases
// it, and then qemu refuses it.
type delFailMon struct {
	*fake.Qemu
	entered chan struct{}
	release chan struct{}
	waiting chan struct{} // gets a value when a wait for a device deletion starts
}

func (m *delFailMon) DeviceDel(ctx context.Context, id string) error {
	select {
	case m.entered <- struct{}{}:
		<-m.release
	default:
	}
	return &qemu.Error{Command: "device_del", Desc: "Hot-unplug failed: guest is busy (power indicator blinking)"}
}

func (m *delFailMon) WaitDeviceDeleted(ctx context.Context, id string) error {
	select {
	case m.waiting <- struct{}{}:
	default:
	}
	return m.Qemu.WaitDeviceDeleted(ctx, id)
}

// A detach that finds another detach sending device_del does not mark the
// attachment failed when qemu refuses that device_del: nothing was
// unplugged, and the attachment goes back to attached.
func TestDetachWaitsForFailedDeviceDel(t *testing.T) {
	m := &delFailMon{Qemu: newVMFake(), entered: make(chan struct{}, 1), release: make(chan struct{}), waiting: make(chan struct{}, 1)}
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": m})
	if _, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	type reply struct {
		res DetachResult
		err error
	}
	first := make(chan reply, 1)
	second := make(chan reply, 1)
	detach := func(c chan reply) {
		_, res, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 300 * time.Millisecond})
		c <- reply{res, err}
	}
	go detach(first)
	<-m.entered // the first detach is in device_del
	go detach(second)
	select {
	case <-m.waiting: // before the fix, the second detach waits for the device
	case <-time.After(100 * time.Millisecond):
	}
	close(m.release)
	if r := <-first; r.err == nil || r.res != 0 {
		t.Fatalf("first detach: %v %v", r.res, r.err)
	}
	if r := <-second; r.err == nil || r.res != 0 {
		t.Fatalf("second detach: %v %v", r.res, r.err)
	}
	a, err := attachmentOf(srv, "pooled0", "vm1")
	if err != nil {
		t.Fatal(err)
	}
	if a.State != api.AttachmentAttached {
		t.Fatalf("attachment is %q (%s), want attached", a.State, a.Error)
	}
}

// noAnswerDelMon is a fake qemu that runs device_del but gives no answer.
type noAnswerDelMon struct{ *fake.Qemu }

func (m noAnswerDelMon) DeviceDel(ctx context.Context, id string) error {
	if err := m.Qemu.DeviceDel(ctx, id); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

// A detach whose device_del has no answer waits for qemu to delete the
// device. Meanwhile the server does not report the device attached, and it
// never sends a second device_del.
func TestDeviceDelWithoutAnswer(t *testing.T) {
	f1 := newVMFake()
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": noAnswerDelMon{f1}})
	if _, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	// The guest releases the device at once.
	if _, res, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: time.Second}); err != nil || res != DetachDone {
		t.Fatalf("detach of a released device: %v %v", res, err)
	}
	// The guest holds the device until the test releases it.
	a, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	if err != nil {
		t.Fatal(err)
	}
	f1.Hold(a.QemuDeviceID)
	_, _, err = srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	_, _, err = srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"})
	mustCode(t, err, api.CodeConflict)
	_, _, err = srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeConflict)
	f1.Release(a.QemuDeviceID)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := attachmentOf(srv, "pooled0", "vm1"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the attachment stays after qemu deleted the device")
		}
	}
	if n := slices.Index(f1.Commands(), "device_del "+a.QemuDeviceID); n < 0 || slices.Contains(f1.Commands()[n+1:], "device_del "+a.QemuDeviceID) {
		t.Fatalf("qemu commands:\n%s", strings.Join(f1.Commands(), "\n"))
	}
}

// notSentDelMon is a fake qemu whose monitor cannot send device_del while
// fail is set.
type notSentDelMon struct {
	*fake.Qemu
	fail bool
}

func (m *notSentDelMon) DeviceDel(ctx context.Context, id string) error {
	if m.fail {
		return &qemu.NotSentError{Err: context.DeadlineExceeded}
	}
	return m.Qemu.DeviceDel(ctx, id)
}

// A detach whose device_del was not sent, because another client uses the
// monitor for instance, leaves the device attached, and the next detach sends
// device_del.
func TestDeviceDelNotSent(t *testing.T) {
	m := &notSentDelMon{Qemu: newVMFake(), fail: true}
	srv := newServerWith(t, poolConfig(t.TempDir(), pooled0), map[string]qemu.Monitor{"vm1": m})
	if _, _, err := srv.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	a, _, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 50 * time.Millisecond})
	mustCode(t, err, api.CodeUnavailable)
	if a.State != api.AttachmentAttached || a.Error == "" {
		t.Fatalf("attachment %+v, want it attached with an error", a)
	}
	// Nothing asked the guest to release the device, so it still counts as
	// a device that the server may find in the tree.
	if h := srv.hosts["vm1"]; h.unplugged[a.QemuDeviceID] {
		t.Fatalf("device %s is marked as unplugged", a.QemuDeviceID)
	}
	m.fail = false
	if _, res, err := srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 10 * time.Second}); err != nil || res != DetachDone {
		t.Fatalf("second detach: %v %v", res, err)
	}
}

// A qemu that exits before a detach has sent device_del has no device any
// more, so the detach is done.
func TestQemuExitBeforeDeviceDel(t *testing.T) {
	e := newTestEnv(t, "")
	if _, _, err := e.c.Attach(ctx, "pooled0", api.AttachRequest{Host: "vm1"}); err != nil {
		t.Fatal(err)
	}
	h := e.srv.hosts["vm1"]
	h.opMu.Lock()
	type reply struct {
		a   api.Attachment
		res DetachResult
		err error
	}
	done := make(chan reply, 1)
	go func() {
		a, res, err := e.srv.Detach(ctx, "pooled0", "vm1", DetachOptions{Timeout: 10 * time.Second})
		done <- reply{a, res, err}
	}()
	e.waitDetaching("pooled0", "vm1")
	e.stopVM1()
	e.srv.Refresh(ctx)
	h.opMu.Unlock()
	if r := <-done; r.err != nil || r.res != DetachDone || r.a.State != api.AttachmentDetached {
		t.Fatalf("detach from an exited qemu: %+v %v %v", r.a, r.res, r.err)
	}
	if a, err := e.attachment("pooled0", "vm1"); err == nil {
		t.Fatalf("attachment of the exited qemu: %+v", a)
	}
}

// The names of the local devices show the VM and the memdev. Names that lose
// characters stay different, so each VM keeps its own local device.
func TestLocalDeviceNames(t *testing.T) {
	if n := localDeviceName("vm-1", "cxl_memdev0"); n != "vm-1.memdev0" {
		t.Errorf("name %q", n)
	}
	seen := map[string]string{}
	for _, vm := range []string{"vm_a", "vm-a", "VM-a", "vm-a.b", "vm-a."} {
		for _, memdev := range []string{"cxl_m0", "m0", "cxl_M0", "cxl_b.m0"} {
			n := localDeviceName(vm, memdev)
			if other := seen[n]; other != "" {
				t.Errorf("%s/%s and %s have the name %q", vm, memdev, other, n)
			}
			seen[n] = vm + "/" + memdev
		}
	}

	e := newTestEnv(t, "")
	e.mu.Lock()
	for i, vm := range []string{"vm_a", "vm-a"} {
		f := newVMFake()
		f.AddObject(qemu.MemoryBackend{QomType: qemu.MemoryBackendRAM, ID: localObj, Size: 256 << 20, Share: true})
		e.fakes["/e2e/"+vm+"/qmp.sock"] = f
		e.procs = append(e.procs, vmCmdline(vm, 110+i, "-object", "memory-backend-ram,id="+localObj+",share=on,size=256M"))
		e.alive[110+i] = true
	}
	e.mu.Unlock()
	for range 2 {
		e.srv.Refresh(ctx)
		for _, vm := range []string{"vm_a", "vm-a"} {
			h, err := e.c.Host(ctx, vm)
			if err != nil || len(h.LocalDevices) != 1 {
				t.Fatalf("local devices of %s: %+v, %v", vm, h.LocalDevices, err)
			}
			if a, _, err := e.c.Attach(ctx, h.LocalDevices[0], api.AttachRequest{Host: vm}); err != nil || a.Host != vm {
				t.Fatalf("local device %s of %s: %+v, %v", h.LocalDevices[0], vm, a, err)
			}
		}
	}
}

// TestLocalDeviceNameShared checks two backends that get one name, because
// the memdev of vm-a ends like the hash in the name of the memdev of vm_a.
// The device stays with the VM that has it.
func TestLocalDeviceNameShared(t *testing.T) {
	name := localDeviceName("vm_a", "cxl_m0")
	crafted := "cxl_" + strings.TrimPrefix(name, "vm-a.")
	if n := localDeviceName("vm-a", crafted); n != name {
		t.Fatalf("name %q, not %q", n, name)
	}
	e := newTestEnv(t, "")
	e.mu.Lock()
	for i, memdev := range []string{"cxl_m0", crafted} {
		vm := []string{"vm_a", "vm-a"}[i]
		obj := fmt.Sprintf("beram_%s__bus_ds0_hb1__sn_0xc100e2e%d", memdev, 5+i)
		e.procs = append(e.procs, vmCmdline(vm, 120+i, "-object", "memory-backend-ram,id="+obj+",share=on,size=256M"))
		e.fakes["/e2e/"+vm+"/qmp.sock"] = newVMFake()
		e.alive[120+i] = true
	}
	e.mu.Unlock()
	e.srv.Refresh(ctx)
	e.srv.mu.Lock()
	defer e.srv.mu.Unlock()
	d := e.srv.devices[name]
	if d == nil || d.local == nil {
		t.Fatalf("no local device %s: %+v", name, d)
	}
	owner := *d.local
	for _, vm := range []string{"vm_a", "vm-a"} {
		h := e.srv.hosts[vm]
		e.srv.updateLocalDevicesLocked(h, h.proc)
		if *d.local != owner {
			t.Fatalf("after the discovery of %s: %+v, not %+v", vm, *d.local, owner)
		}
	}
}
