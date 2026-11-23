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

package qemu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHMPServer emulates a qemu readline monitor socket.
type fakeHMPServer struct {
	path    string
	l       net.Listener
	mu      sync.Mutex
	handler func(cmd string) string
	cmds    []string
}

func newFakeHMPServer(t *testing.T, handler func(string) string) *fakeHMPServer {
	t.Helper()
	s := &fakeHMPServer{path: filepath.Join(t.TempDir(), "monitor.sock"), handler: handler}
	l, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	s.l = l
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.serve(c) // one client at a time, like qemu
		}
	}()
	return s
}

func (s *fakeHMPServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("QEMU 11.1.1 monitor - type 'help' for more information\r\n(qemu) "))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		s.mu.Lock()
		s.cmds = append(s.cmds, cmd)
		s.mu.Unlock()
		var echo strings.Builder
		for i := 1; i <= len(cmd); i++ {
			echo.WriteString("\x1b[K" + strings.Repeat("\x1b[D", i-1) + cmd[:i])
		}
		echo.WriteString("\x1b[K\r\n")
		out := s.handler(cmd)
		if out != "" {
			out = strings.ReplaceAll(out, "\n", "\r\n") + "\r\n"
		}
		// write in pieces to exercise the reader
		resp := echo.String() + out + "(qemu) "
		for len(resp) > 0 {
			n := min(len(resp), 100)
			_, _ = c.Write([]byte(resp[:n]))
			resp = resp[n:]
		}
	}
}

func (s *fakeHMPServer) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func TestHMPClient(t *testing.T) {
	qtree := CleanHMPOutput(rawSession(t, "hmp-raw-info-qtree-full-crio.txt"))
	var polls atomic.Int32
	srv := newFakeHMPServer(t, func(cmd string) string {
		switch {
		case cmd == "info version":
			return "11.1.1openSUSE Slowroll"
		case cmd == "info qtree":
			return qtree
		case cmd == "info qtree -b":
			if polls.Add(1) < 3 {
				return `  dev: cxl-type3, id "fcp_d0.hp1"`
			}
			return ""
		case cmd == "device_del nosuch":
			return "Error: Device 'nosuch' not found"
		case strings.HasPrefix(cmd, "device_add"), strings.HasPrefix(cmd, "object_add"),
			strings.HasPrefix(cmd, "device_del"), strings.HasPrefix(cmd, "object_del"):
			return ""
		}
		return "unknown command: '" + cmd + "'"
	})
	h := NewHMP(srv.path, t.Logf)
	h.PollInterval = 10 * time.Millisecond
	ctx := context.Background()
	v, err := h.Version(ctx)
	if err != nil || v != "11.1.1 openSUSE Slowroll" {
		t.Fatalf("version: %q %v", v, err)
	}
	tree, err := h.QueryTree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if treeDevice(tree, "cxl_memdev2.hp3") == nil || tree.HostBridge("cxlhb1").NUMANode != 1 {
		t.Fatalf("unexpected tree %+v", tree)
	}
	err = h.DeviceDel(ctx, "nosuch")
	if !IsNotFound(err) {
		t.Fatalf("expected not found error, got %v", err)
	}
	if err := h.ObjectAdd(ctx, MemoryBackend{QomType: MemoryBackendFile, ID: "fcp_d0.hp1", Size: 1 << 28, MemPath: "/tmp/x.raw", Share: true}); err != nil {
		t.Fatal(err)
	}
	if err := h.DeviceAdd(ctx, CXLType3{ID: "fcp_d0.hp1", Bus: "ds0", VolatileMemdev: "fcp_d0.hp1", Serial: 0xc1f00001}); err != nil {
		t.Fatal(err)
	}
	if err := h.DeviceDel(ctx, "fcp_d0.hp1"); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := h.WaitDeviceDeleted(wctx, "fcp_d0.hp1"); err != nil {
		t.Fatal(err)
	}
	if err := h.ObjectDel(ctx, "fcp_d0.hp1"); err != nil {
		t.Fatal(err)
	}
	// a command without output
	if out, err := h.Command(ctx, "object_del x"); err != nil || out != "" {
		t.Fatalf("object_del output %q %v", out, err)
	}
	cmds := strings.Join(srv.commands(), "\n")
	for _, want := range []string{
		"device_add cxl-type3,bus=ds0,volatile-memdev=fcp_d0.hp1,id=fcp_d0.hp1,sn=0xc1f00001",
		"object_del fcp_d0.hp1",
	} {
		if !strings.Contains(cmds, want) {
			t.Fatalf("%q not seen: %v", want, cmds)
		}
	}
}

func TestHMPBusySocketTimesOut(t *testing.T) {
	// a server that accepts but never greets (another client holds qemu's
	// single monitor connection)
	path := filepath.Join(t.TempDir(), "busy.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	h := NewHMP(path, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := h.Version(ctx); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
}

// Close of an HMP monitor does not wait for the running command. It ends the
// command, which returns ErrClosed.
func TestHMPCloseDuringCommand(t *testing.T) {
	// a server that accepts but never greets, like a hung qemu
	path := filepath.Join(t.TempDir(), "hung.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			accepted <- c
		}
	}()
	h := NewHMP(path, t.Logf)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmdErr := make(chan error, 1)
	go func() {
		_, err := h.Version(ctx)
		cmdErr <- err
	}()
	select {
	case c := <-accepted:
		defer func() { _ = c.Close() }()
	case <-time.After(time.Minute):
		t.Fatal("the command did not connect")
	}
	closed := make(chan struct{})
	go func() {
		h.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Minute):
		t.Fatal("Close waits for the running command")
	}
	select {
	case err := <-cmdErr:
		if _, ok := errors.AsType[*NotSentError](err); !ok || !errors.Is(err, ErrClosed) {
			t.Fatalf("command during a Close: %v, expected ErrClosed and that it was not sent", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("Close did not end the running command")
	}
}

// A command that waits for another command of the monitor ends at its own
// deadline. The other command waits for the greeting of a hung qemu.
func TestCommandWaitEndsAtDeadline(t *testing.T) {
	for _, proto := range []string{ProtoHMP, ProtoQMP} {
		t.Run(proto, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hung.sock")
			l, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			accepted := make(chan net.Conn, 2)
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					accepted <- c
				}
			}()
			var mon Monitor = NewHMP(path, t.Logf)
			if proto == ProtoQMP {
				mon = NewQMP(path, t.Logf)
			}
			defer mon.Close()
			long, cancel := context.WithTimeout(context.Background(), time.Minute)
			first := make(chan struct{})
			go func() {
				defer close(first)
				_, _ = mon.Version(long)
			}()
			// The first command logs when it ends, so it ends before the
			// test does.
			defer func() {
				cancel()
				<-first
			}()
			select {
			case c := <-accepted:
				defer func() { _ = c.Close() }()
			case <-time.After(time.Minute):
				t.Fatal("the first command did not connect")
			}
			short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancelShort()
			cmdErr := make(chan error, 1)
			go func() {
				_, err := mon.Version(short)
				cmdErr <- err
			}()
			select {
			case err := <-cmdErr:
				if _, ok := errors.AsType[*NotSentError](err); !ok || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("waiting command: %v, expected its deadline and that it was not sent", err)
				}
			case <-time.After(time.Minute):
				t.Fatal("the waiting command did not end at its deadline")
			}
		})
	}
}

// The error of a command tells whether the monitor sent the command. Qemu may
// have run a command that was sent, also if its reply does not come.
func TestNotSentError(t *testing.T) {
	greeting := map[string]string{
		ProtoHMP: "QEMU 11.1.1 monitor\r\n(qemu) ",
		ProtoQMP: `{"QMP": {}}` + "\n",
	}
	// serve greets a client and answers its qmp_capabilities. It hangs up
	// when it has read device_del.
	serve := func(c net.Conn, greeting string) {
		defer func() { _ = c.Close() }()
		_, _ = c.Write([]byte(greeting))
		for r := bufio.NewReader(c); ; {
			line, err := r.ReadString('\n')
			if err != nil || strings.Contains(line, "device_del") {
				return
			}
			if strings.Contains(line, "qmp_capabilities") {
				_, _ = c.Write([]byte(`{"return": {}, "id": "fcp-1"}` + "\n"))
			}
		}
	}
	for _, proto := range []string{ProtoHMP, ProtoQMP} {
		for _, tc := range []struct {
			name             string
			listen, greet    bool
			closed, wantSent bool
		}{
			{name: "no socket"},
			{name: "no greeting", listen: true},
			{name: "closed monitor", listen: true, greet: true, closed: true},
			{name: "no reply", listen: true, greet: true, wantSent: true},
		} {
			t.Run(proto+" "+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "mon.sock")
				if tc.listen {
					l, err := net.Listen("unix", path)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = l.Close() }()
					if tc.greet {
						go func() {
							if c, err := l.Accept(); err == nil {
								serve(c, greeting[proto])
							}
						}()
					}
				}
				var mon Monitor = NewHMP(path, t.Logf)
				if proto == ProtoQMP {
					mon = NewQMP(path, t.Logf)
				}
				defer mon.Close()
				if tc.closed {
					mon.Close()
				}
				timeout := time.Minute
				if tc.listen && !tc.greet {
					timeout = 100 * time.Millisecond // the command waits until then
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				err := mon.DeviceDel(ctx, "x.hp1")
				_, notSent := errors.AsType[*NotSentError](err)
				if err == nil || notSent == tc.wantSent {
					t.Fatalf("device_del: %v, not sent: %v, want %v", err, notSent, !tc.wantSent)
				}
				if errors.Is(err, ErrClosed) != tc.closed || errors.Is(err, context.DeadlineExceeded) != (tc.listen && !tc.greet) {
					t.Fatalf("device_del: %v", err)
				}
			})
		}
	}
}

// fakeQMPServer emulates a qemu QMP socket.
type fakeQMPServer struct {
	path    string
	mu      sync.Mutex
	devices map[string]bool
	devArgs map[string]map[string]any
	qom     bool // serve qom-list /machine/peripheral
	// anon, if set, has the properties of a cxl-type3 device without an id.
	anon map[string]any
	// other has the driver of the device on a bus that is not a CXL device.
	other   map[string]string
	reqs    []map[string]json.RawMessage
	conns   atomic.Int32
	closed  atomic.Int32
	holdDel bool // do not complete device_del
	// failGet, if set, returns the error class and description with which
	// the qom-get of a property fails, "" for an answer.
	failGet func(path, prop string) (string, string)
	// eventBeforeCaps is a device whose DEVICE_DELETED event comes before
	// the reply to qmp_capabilities.
	eventBeforeCaps string
	// stall, if set, makes the server stop reading after the reply to
	// qmp_capabilities until the test closes it.
	stall chan struct{}
}

func newFakeQMPServer(t *testing.T) *fakeQMPServer {
	t.Helper()
	s := &fakeQMPServer{path: filepath.Join(t.TempDir(), "qmp.sock"), devices: map[string]bool{}, devArgs: map[string]map[string]any{}}
	l, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.conns.Add(1)
			s.serve(c)
			s.closed.Add(1)
		}
	}()
	return s
}

func (s *fakeQMPServer) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	var wmu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		_, _ = c.Write(append(b, '\r', '\n'))
		wmu.Unlock()
	}
	send(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{"oob"}}})
	dec := json.NewDecoder(c)
	negotiated := false
	for {
		var req map[string]json.RawMessage
		if err := dec.Decode(&req); err != nil {
			return
		}
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		s.mu.Unlock()
		var cmd string
		_ = json.Unmarshal(req["execute"], &cmd)
		var args map[string]any
		_ = json.Unmarshal(req["arguments"], &args)
		id := req["id"]
		ret := func(v any) { send(map[string]any{"return": v, "id": id}) }
		fail := func(class, desc string) {
			send(map[string]any{"error": map[string]any{"class": class, "desc": desc}, "id": id})
		}
		if !negotiated && cmd != "qmp_capabilities" {
			fail("CommandNotFound", "Expecting capabilities negotiation with 'qmp_capabilities'")
			continue
		}
		switch cmd {
		case "qmp_capabilities":
			negotiated = true
			s.mu.Lock()
			dev := s.eventBeforeCaps
			s.mu.Unlock()
			if dev != "" {
				send(map[string]any{"event": "DEVICE_DELETED", "data": map[string]any{"device": dev, "path": "/machine/peripheral/" + dev},
					"timestamp": map[string]any{"seconds": 1, "microseconds": 2}})
			}
			ret(map[string]any{})
			if s.stall != nil {
				<-s.stall
			}
		case "query-version":
			ret(map[string]any{"qemu": map[string]any{"major": 10, "minor": 1, "micro": 50}, "package": "v10.1.0-1-gff076b1e6c"})
		case "object-add", "object-del":
			ret(map[string]any{})
		case "device_add":
			if _, ok := args["sn"].(float64); !ok {
				fail("GenericError", "Invalid parameter type for 'sn', expected: integer")
				continue
			}
			s.mu.Lock()
			s.devices[args["id"].(string)] = true
			s.devArgs[args["id"].(string)] = args
			s.mu.Unlock()
			ret(map[string]any{})
		case "device_del":
			dev := args["id"].(string)
			s.mu.Lock()
			ok := s.devices[dev]
			hold := s.holdDel
			s.mu.Unlock()
			if !ok {
				fail("DeviceNotFound", "Device '"+dev+"' not found")
				continue
			}
			ret(map[string]any{})
			if !hold {
				go func() {
					time.Sleep(20 * time.Millisecond)
					s.mu.Lock()
					delete(s.devices, dev)
					s.mu.Unlock()
					send(map[string]any{"event": "DEVICE_DELETED", "data": map[string]any{"device": dev, "path": "/machine/peripheral/" + dev},
						"timestamp": map[string]any{"seconds": 1, "microseconds": 2}})
				}()
			}
		case "qom-list":
			s.mu.Lock()
			qom := s.qom
			s.mu.Unlock()
			if len(s.anon) > 0 && args["path"] == "/machine/peripheral-anon" {
				ret([]map[string]string{{"name": "type", "type": "string"}, {"name": "device[0]", "type": "child<cxl-type3>"}})
				continue
			}
			if bus := filepath.Base(args["path"].(string)); qom && args["path"] == "/machine/peripheral/"+bus+"/"+bus {
				items := []map[string]string{{"name": "hotplug-handler", "type": "link<hotplug-handler>"}}
				if drv := s.other[bus]; drv != "" {
					items = append(items, map[string]string{"name": "child[0]", "type": "link<" + drv + ">"})
				}
				ret(items)
				continue
			}
			if !qom || args["path"] != "/machine/peripheral" {
				fail("DeviceNotFound", "Device '"+args["path"].(string)+"' not found")
				continue
			}
			items := []map[string]string{{"name": "type", "type": "string"}}
			for n, typ := range fakeQOMPorts {
				items = append(items, map[string]string{"name": n, "type": "child<" + typ[0] + ">"})
			}
			s.mu.Lock()
			for d := range s.devices {
				items = append(items, map[string]string{"name": d, "type": "child<cxl-type3>"})
			}
			s.mu.Unlock()
			ret(items)
		case "qom-get":
			dev := strings.TrimPrefix(args["path"].(string), "/machine/peripheral/")
			prop := args["property"].(string)
			if s.failGet != nil {
				if class, desc := s.failGet(args["path"].(string), prop); class != "" {
					fail(class, desc)
					continue
				}
			}
			if dev == "/machine/peripheral-anon/device[0]" && len(s.anon) > 0 {
				if v, ok := s.anon[prop]; ok {
					ret(v)
				} else {
					ret("") // an unset link property
				}
				continue
			}
			if pt, ok := fakeQOMPorts[dev]; ok {
				switch prop {
				case "parent_bus":
					ret(pt[1])
				case "numa_node":
					ret(0)
				default:
					fail("GenericError", "Property '"+prop+"' not found")
				}
				continue
			}
			s.mu.Lock()
			ok := s.devices[dev]
			da := s.devArgs[dev]
			s.mu.Unlock()
			if !ok {
				fail("DeviceNotFound", "Device '"+args["path"].(string)+"' not found")
				continue
			}
			switch prop {
			case "type":
				ret("cxl-type3")
			case "parent_bus":
				ret("/machine/peripheral/" + da["bus"].(string) + "/" + da["bus"].(string))
			case "sn":
				ret(da["sn"])
			case "volatile-memdev", "persistent-memdev", "lsa":
				// an unset link property reads as ""
				if v, ok := da[prop].(string); ok {
					ret("/objects/" + v)
				} else {
					ret("")
				}
			default:
				fail("GenericError", "Property '"+prop+"' not found")
			}
		case "query-memdev":
			ret([]map[string]any{{"id": "m0", "size": 268435456, "merge": true, "dump": true, "prealloc": false, "share": true, "host-nodes": []int{}, "policy": "default"}})
		default:
			fail("CommandNotFound", "The command "+cmd+" has not been found")
		}
	}
}

// A command that waits for the stalled write of another command ends at its
// own deadline, and the connection stays usable. When the context of the
// stalled command ends, its write ends too. Qemu has then read only a part of
// the request, so the next command uses a new connection.
func TestQMPStalledWrite(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.stall = make(chan struct{})
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn, err := q.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := func(ctx context.Context, path string) chan error {
		res := make(chan error, 1)
		go func() {
			_, err := q.QomGet(ctx, path, "type")
			res <- err
		}()
		return res
	}
	end := func(res chan error, want error, wantNotSent bool) {
		t.Helper()
		select {
		case err := <-res:
			if _, notSent := errors.AsType[*NotSentError](err); !errors.Is(err, want) || notSent != wantNotSent {
				t.Fatalf("command: %v (not sent: %v), expected %v (not sent: %v)", err, notSent, want, wantNotSent)
			}
		case <-time.After(time.Minute):
			t.Fatalf("command still runs, expected %v", want)
		}
	}
	stalledCtx, cancelStalled := context.WithCancel(ctx)
	defer cancelStalled()
	// more than the socket buffers take
	stalled := start(stalledCtx, strings.Repeat("x", 16<<20))
	for len(conn.writeSem) == 0 {
		time.Sleep(time.Millisecond)
	}
	for range 2 {
		short, cancelShort := context.WithTimeout(ctx, 50*time.Millisecond)
		end(start(short, "/machine/peripheral/waiting"), context.DeadlineExceeded, true)
		cancelShort()
	}
	select {
	case err := <-stalled:
		t.Fatalf("the write did not stall: %v", err)
	default:
	}
	cancelStalled()
	end(stalled, context.Canceled, false)
	if len(conn.pending) != 0 {
		t.Fatalf("pending requests left: %v", conn.pending)
	}
	close(srv.stall)
	if _, err := q.Version(ctx); err != nil {
		t.Fatalf("command after the stalled write: %v", err)
	}
	if n := srv.conns.Load(); n != 2 {
		t.Fatalf("%d connections, expected 2", n)
	}
	if reqs := srv.requests("qom-get"); len(reqs) != 0 {
		t.Fatalf("the server read a request that was not sent: %.200v", reqs)
	}
}

// A command whose context has ended sends nothing, also when no other
// command writes. Otherwise qemu would run a command that has failed for its
// caller.
func TestQMPEndedContextSendsNothing(t *testing.T) {
	srv := newFakeQMPServer(t)
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn, err := q.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ended, end := context.WithCancel(ctx)
	end()
	args := map[string]any{"path": "/machine/peripheral/ended", "property": "type"}
	for range 100 {
		if _, err := conn.execute(ended, "qom-get", args); !errors.Is(err, context.Canceled) {
			t.Fatalf("command with an ended context: %v", err)
		}
	}
	// The server answers in order, so it has read every earlier request.
	if _, err := q.Version(ctx); err != nil {
		t.Fatal(err)
	}
	if reqs := srv.requests("qom-get"); len(reqs) != 0 {
		t.Fatalf("the server read %d requests of commands with an ended context", len(reqs))
	}
}

// fakeQOMPorts: id -> {driver, parent_bus}
var fakeQOMPorts = map[string][2]string{
	"cxlhb0":    {"pxb-cxl", "/machine/q35/pcie.0"},
	"cxlrp0hb0": {"cxl-rp", "/machine/unattached/device[35]/cxlhb0"},
	"sw0":       {"cxl-upstream", "/machine/peripheral/cxlrp0hb0/cxlrp0hb0"},
	"ds0":       {"cxl-downstream", "/machine/peripheral/sw0/sw0"},
	"ds1":       {"cxl-downstream", "/machine/peripheral/sw0/sw0"},
	"cxlrp1hb0": {"cxl-rp", "/machine/unattached/device[35]/cxlhb0"},
}

func (s *fakeQMPServer) requests(cmd string) []map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]json.RawMessage
	for _, r := range s.reqs {
		var c string
		_ = json.Unmarshal(r["execute"], &c)
		if c == cmd {
			out = append(out, r)
		}
	}
	return out
}

// A cxl-type3 device without an id is in the tree with its backend, and it
// occupies its slot.
func TestQMPTreeDeviceWithoutID(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.qom = true
	srv.anon = map[string]any{"parent_bus": "/machine/peripheral/ds0/ds0", "sn": 0xc100e2e0, "volatile-memdev": "/objects/m0"}
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	tree, err := q.QueryTree(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Type3Device{{Bus: "ds0", VolatileMemdev: "m0", Serial: 0xc100e2e0, HasSerial: true}}
	if !reflect.DeepEqual(tree.Type3, want) {
		t.Fatalf("device without an id in the tree: %+v, expected %+v", tree.Type3, want)
	}
	if p := tree.Port("ds0"); p == nil || p.Occupant() != "<cxl-type3>" {
		t.Fatalf("slot of a device without an id: %+v", p)
	}
}

// A device that is not a CXL device takes its port. A root port with such a
// device is no slot.
func TestQMPTreeOtherDevice(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.qom = true
	srv.other = map[string]string{"ds1": "virtio-rng-pci", "cxlrp1hb0": "nvme"}
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	tree, err := q.QueryTree(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for bus, want := range map[string]string{"ds0": "", "ds1": "<virtio-rng-pci>", "cxlrp1hb0": "<nvme>"} {
		if p := tree.Port(bus); p == nil || p.Occupant() != want {
			t.Errorf("port %s: %+v, want the device %q", bus, p, want)
		}
	}
	if p := tree.Port("cxlrp1hb0"); p == nil || p.IsSlot() {
		t.Errorf("root port with another device: %+v", p)
	}
}

// A property that qemu fails to read fails the tree, because a device whose
// backend is not known looks like a device of nobody. A property that the
// qemu does not have is not set. A device that is unplugged while the tree is
// read is not in the tree.
func TestQMPTreeFailedRead(t *testing.T) {
	const dev = "/machine/peripheral/fcp_d0.hp1"
	srv := newFakeQMPServer(t)
	srv.qom = true
	var path, prop, class, desc string
	srv.failGet = func(pa, pr string) (string, string) {
		if pa != path || pr != prop {
			return "", ""
		}
		return class, desc
	}
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	ctx := context.Background()
	if err := q.DeviceAdd(ctx, CXLType3{ID: "fcp_d0.hp1", Bus: "ds1", VolatileMemdev: "fcp_d0.hp1", Serial: 0xc1f00001}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, prop string }{
		{dev, "parent_bus"}, {dev, "sn"}, {dev, "volatile-memdev"}, {dev, "persistent-memdev"}, {dev, "lsa"},
		{"/machine/peripheral/cxlhb0", "numa_node"},
	} {
		path, prop = c.path, c.prop
		class, desc = "GenericError", "cannot read"
		if tree, err := q.QueryTree(ctx); err == nil {
			t.Errorf("tree after a failed read of %s: %+v", prop, tree)
		}
		if path != dev {
			continue
		}
		class, desc = "DeviceNotFound", "Device '"+dev+"' not found"
		if tree, err := q.QueryTree(ctx); err != nil || len(tree.Type3) != 0 || len(tree.Ports) != 4 {
			t.Errorf("tree of a device that is gone at the read of %s: %+v %v", prop, tree, err)
		}
	}
	path, prop = dev, "sn"
	class, desc = "GenericError", "Property 'cxl-type3.sn' not found"
	tree, err := q.QueryTree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d := treeDevice(tree, "fcp_d0.hp1"); d == nil || d.HasSerial || d.VolatileMemdev != "fcp_d0.hp1" {
		t.Fatalf("device of a qemu without the property sn: %+v", d)
	}
}

func TestQMPClient(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.qom = true
	q := NewQMP(srv.path, t.Logf)
	// A wait for a deleted device ends by the event of qemu, not by a poll.
	q.PollInterval = time.Hour
	ctx := context.Background()
	v, err := q.Version(ctx)
	if err != nil || v != "10.1.50 v10.1.0-1-gff076b1e6c" {
		t.Fatalf("version %q %v", v, err)
	}
	tree, err := q.QueryTree(ctx)
	if err != nil || len(tree.Ports) != 4 {
		t.Fatalf("tree %+v %v", tree, err)
	}
	mds, err := q.QueryMemdevs(ctx)
	if err != nil || len(mds) != 1 || mds[0].Size != 256<<20 {
		t.Fatalf("memdevs %+v %v", mds, err)
	}
	b := MemoryBackend{QomType: MemoryBackendFile, ID: "fcp_d0.hp1", Size: 256 << 20, MemPath: "/tmp/d0.raw", Share: true}
	if err := q.ObjectAdd(ctx, b); err != nil {
		t.Fatal(err)
	}
	d := CXLType3{ID: "fcp_d0.hp1", Bus: "cxlrp0hb0", VolatileMemdev: "fcp_d0.hp1", Serial: 0xc1f00001}
	if err := q.DeviceAdd(ctx, d); err != nil {
		t.Fatal(err)
	}
	reqs := srv.requests("device_add")
	if len(reqs) != 1 || !strings.Contains(string(reqs[0]["arguments"]), `"sn":3253731329`) {
		t.Fatalf("unexpected device_add requests %v", reqs)
	}
	oa := srv.requests("object-add")
	if len(oa) != 1 || !strings.Contains(string(oa[0]["arguments"]), `"mem-path":"/tmp/d0.raw"`) ||
		!strings.Contains(string(oa[0]["arguments"]), `"share":true`) {
		t.Fatalf("unexpected object-add %v", oa)
	}
	if ok, err := q.DeviceExists(ctx, d.ID); err != nil || !ok {
		t.Fatalf("device should exist: %v %v", ok, err)
	}
	if err := q.DeviceDel(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := q.WaitDeviceDeleted(wctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.DeviceDel(ctx, d.ID); !IsNotFound(err) {
		t.Fatalf("expected not found, got %v", err)
	}
	if n := srv.conns.Load(); n != 1 {
		t.Fatalf("%d connections, expected one", n)
	}
	q.Close()
}

func TestQMPWaitTimeout(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.holdDel = true
	q := NewQMP(srv.path, t.Logf)
	q.PollInterval = 20 * time.Millisecond
	ctx := context.Background()
	d := CXLType3{ID: "x.hp1", Bus: "b", VolatileMemdev: "o", Serial: 1}
	if err := q.DeviceAdd(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := q.DeviceDel(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := q.WaitDeviceDeleted(wctx, d.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected timeout, got %v", err)
	}
	// a Close ends a wait at once
	go func() {
		time.Sleep(50 * time.Millisecond)
		q.Close()
	}()
	wctx, cancel = context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := q.WaitDeviceDeleted(wctx, d.ID); !errors.Is(err, ErrClosed) || wctx.Err() != nil {
		t.Fatalf("wait during a Close: %v (context %v)", err, wctx.Err())
	}
}

func TestDialLongPath(t *testing.T) {
	base := t.TempDir()
	short := filepath.Join(base, "s.sock")
	l, err := net.Listen("unix", short)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	long := filepath.Join(base, strings.Repeat("d", 60), strings.Repeat("e", 60))
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	longPath := filepath.Join(long, "qmp.sock")
	if err := os.Rename(short, longPath); err != nil {
		t.Fatal(err)
	}
	if len(longPath) <= maxSunPath {
		t.Fatalf("path not long enough: %d", len(longPath))
	}
	go func() {
		c, err := l.Accept()
		if err == nil {
			_, _ = c.Write([]byte("hi"))
			_ = c.Close()
		}
	}()
	c, err := dialUnix(context.Background(), longPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	b := make([]byte, 2)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "hi" {
		t.Fatalf("read %q %v", b, err)
	}
}

func TestBackendMappedIn(t *testing.T) {
	mtree := "    0000000290000000-000000029fffffff (prio 0, ram): alias cxl-direct-mapping-alias-0 @shared2 0000000000000000-000000000fffffff\r\n" +
		"    00000002a0000000-00000002afffffff (prio 0, ram): alias cxl-direct-mapping-alias-1 @shared20 0000000000000000-000000000fffffff\n"
	if !BackendMappedIn(mtree, "shared2") || !BackendMappedIn(mtree, "shared20") || BackendMappedIn(mtree, "shared") || BackendMappedIn(mtree, "fcp_x.hp1") {
		t.Fatal("wrong mapping detection")
	}
}

func TestQMPTreeFromQOM(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.qom = true
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	ctx := context.Background()
	if err := q.DeviceAdd(ctx, CXLType3{ID: "fcp_d0.hp1", Bus: "ds1", VolatileMemdev: "fcp_d0.hp1", Serial: 0xc1f00001}); err != nil {
		t.Fatal(err)
	}
	tree, err := q.QueryTree(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.HostBridges) != 1 || tree.HostBridges[0].ID != "cxlhb0" || tree.HostBridges[0].NUMANode != 0 {
		t.Fatalf("unexpected host bridges %+v", tree.HostBridges)
	}
	if len(tree.Ports) != 4 {
		t.Fatalf("unexpected ports %+v", tree.Ports)
	}
	if p := tree.Port("cxlrp0hb0"); p == nil || p.IsSlot() || p.Children[0].Driver != "cxl-upstream" {
		t.Fatalf("root port with switch: %+v", p)
	}
	if p := tree.Port("cxlrp1hb0"); p == nil || !p.IsSlot() || p.Occupant() != "" || p.HostBridge != "cxlhb0" {
		t.Fatalf("free root port: %+v", p)
	}
	if p := tree.Port("ds1"); p == nil || p.HostBridge != "cxlhb0" || p.Occupant() != "fcp_d0.hp1" {
		t.Fatalf("occupied downstream port: %+v", p)
	}
	d := treeDevice(tree, "fcp_d0.hp1")
	if d == nil || d.Bus != "ds1" || d.Serial != 0xc1f00001 || d.VolatileMemdev != "fcp_d0.hp1" {
		t.Fatalf("unexpected device %+v", d)
	}
	ok, err := HotRemoveCapable(ctx, q, tree)
	if err != nil || ok {
		// the fake has no power_controller_present: like stock qemu
		t.Fatalf("hot remove capable: %v %v", ok, err)
	}
	// a persistent device: its two backends are deleted after the device
	for _, b := range []MemoryBackend{pmemData, pmemLSA} {
		if err := q.ObjectAdd(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.DeviceAdd(ctx, pmemDev); err != nil {
		t.Fatal(err)
	}
	if tree, err = q.QueryTree(ctx); err != nil {
		t.Fatal(err)
	}
	if d := treeDevice(tree, "fcp_llm0.hp1"); d == nil || d.PersistentMemdev != "fcp_llm0.hp1" || d.LSA != "fcp_llm0.hp1-lsa" || d.VolatileMemdev != "" {
		t.Fatalf("unexpected persistent device %+v", d)
	}
	if err := q.DeviceDel(ctx, pmemDev.ID); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := q.WaitDeviceDeleted(wctx, pmemDev.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{pmemData.ID, pmemLSA.ID} {
		if err := q.ObjectDel(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(srv.requests("object-del")); n != 2 {
		t.Fatalf("%d object-del requests", n)
	}
}

// qemu leaves capabilities negotiation mode before it sends the reply to
// qmp_capabilities, so an event can come first. The dial reads the reply
// anyway, and the monitor records the event.
func TestQMPEventBeforeCapabilitiesReply(t *testing.T) {
	srv := newFakeQMPServer(t)
	srv.eventBeforeCaps = "x.hp1"
	q := NewQMP(srv.path, t.Logf)
	defer q.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := q.Version(ctx); err != nil {
		t.Fatalf("version after an event before the capabilities reply: %v", err)
	}
	q.mu.Lock()
	_, deleted := q.deleted["x.hp1"]
	q.mu.Unlock()
	if !deleted {
		t.Fatal("DEVICE_DELETED event before the capabilities reply not recorded")
	}
	if n := srv.conns.Load(); n != 1 {
		t.Fatalf("%d connections, expected one", n)
	}
}

// Close is final: a goroutine that still holds a closed monitor does not
// redial and take the socket from the replacement monitor.
func TestQMPCloseIsFinal(t *testing.T) {
	srv := newFakeQMPServer(t)
	q := NewQMP(srv.path, t.Logf)
	if _, err := q.Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	q.Close()
	if _, err := q.Version(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed QMP still works: %v (conns=%d)", err, srv.conns.Load())
	}
	wctx, wcancel := context.WithTimeout(context.Background(), time.Minute)
	defer wcancel()
	if err := q.WaitDeviceDeleted(wctx, "x"); !errors.Is(err, ErrClosed) {
		t.Fatalf("WaitDeviceDeleted on a closed QMP: %v", err)
	}
	q2 := NewQMP(srv.path, t.Logf)
	defer q2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := q2.Version(ctx); err != nil {
		t.Fatalf("replacement monitor blocked: %v", err)
	}
	h := NewHMP(filepath.Join(t.TempDir(), "none.sock"), nil)
	h.Close()
	if _, err := h.Version(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed HMP: %v", err)
	}
}

var (
	pmemData = MemoryBackend{QomType: MemoryBackendFile, ID: "fcp_llm0.hp1", Size: 512 << 20, MemPath: "/pool/llm0.raw", Share: true}
	pmemLSA  = MemoryBackend{QomType: MemoryBackendFile, ID: "fcp_llm0.hp1-lsa", Size: 256 << 10, MemPath: "/pool/llm0.lsa", Share: true}
	pmemDev  = CXLType3{ID: "fcp_llm0.hp1", Bus: "ds0", PersistentMemdev: "fcp_llm0.hp1", LSA: "fcp_llm0.hp1-lsa", Serial: 0xc1ae0001}
)

// The HMP command lines and the QMP arguments of object_add and
// device_add.
func TestMonitorCommands(t *testing.T) {
	if LSAObjectID("fcp_llm0.hp1") != "fcp_llm0.hp1-lsa" {
		t.Fatalf("LSA id %q", LSAObjectID("fcp_llm0.hp1"))
	}
	aligned := pmemData
	aligned.Align = HugePageAlign
	for _, tc := range []struct {
		b   MemoryBackend
		hmp string
		qmp map[string]any
	}{
		{aligned, "object_add memory-backend-file,id=fcp_llm0.hp1,size=536870912,share=on,mem-path=/pool/llm0.raw,align=2097152",
			map[string]any{"qom-type": MemoryBackendFile, "id": "fcp_llm0.hp1", "size": uint64(512 << 20), "share": true,
				"mem-path": "/pool/llm0.raw", "align": uint64(2 << 20)}},
		{pmemLSA, "object_add memory-backend-file,id=fcp_llm0.hp1-lsa,size=262144,share=on,mem-path=/pool/llm0.lsa",
			map[string]any{"qom-type": MemoryBackendFile, "id": "fcp_llm0.hp1-lsa", "size": uint64(256 << 10), "share": true,
				"mem-path": "/pool/llm0.lsa"}},
		// qemu takes a path with a space or a quote as it is
		{MemoryBackend{QomType: MemoryBackendFile, ID: "m", Size: 2 << 20, Share: true, MemPath: `/pool dir/a "b",c.raw`},
			`object_add memory-backend-file,id=m,size=2097152,share=on,mem-path=/pool dir/a "b",,c.raw`,
			map[string]any{"qom-type": MemoryBackendFile, "id": "m", "size": uint64(2 << 20), "share": true,
				"mem-path": `/pool dir/a "b",c.raw`}},
		// a RAM backend has no file mapping to align
		{MemoryBackend{QomType: MemoryBackendRAM, ID: "m", Size: 2 << 20, Share: true, Align: HugePageAlign},
			"object_add memory-backend-ram,id=m,size=2097152,share=on",
			map[string]any{"qom-type": MemoryBackendRAM, "id": "m", "size": uint64(2 << 20), "share": true}},
	} {
		if got := HMPObjectAdd(tc.b); got != tc.hmp {
			t.Errorf("HMP object_add of %s: %s", tc.b.ID, got)
		}
		if got := QMPObjectAddArgs(tc.b); !reflect.DeepEqual(got, tc.qmp) {
			t.Errorf("QMP object-add of %s: %v", tc.b.ID, got)
		}
	}
	vol := CXLType3{ID: "fcp_d0.hp1", Bus: "ds0", VolatileMemdev: "fcp_d0.hp1", Serial: 1}
	for _, tc := range []struct {
		d   CXLType3
		hmp string
		qmp map[string]any
	}{
		{pmemDev, "device_add cxl-type3,bus=ds0,persistent-memdev=fcp_llm0.hp1,lsa=fcp_llm0.hp1-lsa,id=fcp_llm0.hp1,sn=0xc1ae0001",
			map[string]any{"driver": "cxl-type3", "bus": "ds0", "persistent-memdev": "fcp_llm0.hp1", "lsa": "fcp_llm0.hp1-lsa",
				"id": "fcp_llm0.hp1", "sn": uint64(0xc1ae0001)}},
		{vol, "device_add cxl-type3,bus=ds0,volatile-memdev=fcp_d0.hp1,id=fcp_d0.hp1,sn=0x1",
			map[string]any{"driver": "cxl-type3", "bus": "ds0", "volatile-memdev": "fcp_d0.hp1", "id": "fcp_d0.hp1", "sn": uint64(1)}},
	} {
		if got := HMPDeviceAdd(tc.d); got != tc.hmp {
			t.Errorf("HMP device_add of %s: %s", tc.d.ID, got)
		}
		if got := QMPDeviceAddArgs(tc.d); !reflect.DeepEqual(got, tc.qmp) {
			t.Errorf("QMP device_add of %s: %v", tc.d.ID, got)
		}
	}
	if pmemDev.Memdev() != "fcp_llm0.hp1" || vol.Memdev() != "fcp_d0.hp1" {
		t.Fatal("wrong Memdev")
	}
}

// portsMonitor answers qom-get of power_controller_present with the value of
// the port at the path.
type portsMonitor struct {
	Monitor
	pcp map[string]string
}

func (m portsMonitor) QomGet(_ context.Context, path, _ string) (json.RawMessage, error) {
	return json.RawMessage(m.pcp[path]), nil
}

// The property power_controller_present belongs to one port, so a VM can have
// downstream ports with and without a power controller. It is capable of hot
// removal only if every downstream port has one.
func TestHotRemoveCapablePorts(t *testing.T) {
	tree := &Tree{Ports: []Port{{Bus: "ds0", Kind: PortDownstream}, {Bus: "ds1", Kind: PortDownstream}}}
	for _, tc := range []struct {
		ds0, ds1 string
		want     bool
	}{
		{"true", "true", true},
		{"true", "false", false},
		{"false", "true", false},
	} {
		m := portsMonitor{pcp: map[string]string{"/machine/peripheral/ds0": tc.ds0, "/machine/peripheral/ds1": tc.ds1}}
		ok, err := HotRemoveCapable(context.Background(), m, tree)
		if err != nil || ok != tc.want {
			t.Errorf("ports %s and %s: %v %v, expected %v", tc.ds0, tc.ds1, ok, err, tc.want)
		}
	}
}
