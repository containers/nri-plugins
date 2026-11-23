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
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// treeDevice returns the cxl-type3 device of the tree by id, nil if not
// found.
func treeDevice(t *Tree, id string) *Type3Device {
	for i := range t.Type3 {
		if t.Type3[i].ID == id {
			return &t.Type3[i]
		}
	}
	return nil
}

// rawSession returns the bytes that a client sees after sending the
// command line in a raw socat capture: everything after the first prompt.
func rawSession(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, hmpPrompt)
	if i < 0 {
		t.Fatalf("%s: no prompt", name)
	}
	return s[i+len(hmpPrompt):]
}

func TestParseQtreeFull(t *testing.T) {
	text := CleanHMPOutput(rawSession(t, "hmp-raw-info-qtree-full-crio.txt"))
	tree := ParseQtree(text)
	if hb := tree.HostBridge("cxlhb1"); hb == nil || hb.NUMANode != 1 {
		t.Fatalf("expected cxlhb1 on NUMA node 1: %+v", tree.HostBridges)
	}
	if hb := tree.HostBridge("cxlhb0"); hb == nil || hb.NUMANode != 0 {
		t.Fatalf("expected cxlhb0 on NUMA node 0: %+v", tree.HostBridges)
	}
	d := treeDevice(tree, "cxl_memdev2.hp3")
	if d == nil {
		t.Fatalf("cxl_memdev2.hp3 not found: %+v", tree.Type3)
	}
	if d.VolatileMemdev != "beram_cxl_memdev2__bus_cxlsw_ds0_usrp0hb1__sn_0xc100e2e2" ||
		!d.HasSerial || d.Serial != 0xc100e2e2 || d.Bus != "cxlsw_ds0_usrp0hb1" {
		t.Fatalf("unexpected device %+v", d)
	}
	slots := 0
	for _, p := range tree.Ports {
		if p.IsSlot() {
			slots++
		}
	}
	if slots != 4 {
		t.Fatalf("expected 4 slots in crio VM, got %d", slots)
	}
	// a persistent device in the same tree
	old := `                    memdev = ""
                    persistent-memdev = ""
                    volatile-memdev = "/objects/beram_cxl_memdev2__bus_cxlsw_ds0_usrp0hb1__sn_0xc100e2e2"
                    lsa = ""`
	if !strings.Contains(text, old) {
		t.Fatal("test data changed: cxl_memdev2.hp3 properties not found")
	}
	text = strings.Replace(text, old, `                    memdev = ""
                    persistent-memdev = "/objects/fcp_llm0.hp1"
                    volatile-memdev = ""
                    lsa = "/objects/fcp_llm0.hp1-lsa"`, 1)
	tree = ParseQtree(text)
	d = treeDevice(tree, "cxl_memdev2.hp3")
	if d == nil || d.PersistentMemdev != "fcp_llm0.hp1" || d.LSA != "fcp_llm0.hp1-lsa" || d.VolatileMemdev != "" ||
		d.Memdev() != "fcp_llm0.hp1" {
		t.Fatalf("unexpected persistent device %+v", d)
	}
	v := treeDevice(tree, "cxl_memdev1.hp2")
	if v == nil || v.PersistentMemdev != "" || v.LSA != "" || v.Memdev() != "beram_cxl_memdev1__bus_cxlsw_ds1_usrp0hb0__sn_0xc100e2e1" {
		t.Fatalf("unexpected volatile device %+v", v)
	}
}

// Root ports without a switch are slots. An unassigned NUMA node (qemu
// MAX_NODES = 128) is -1.
func TestParseQtreeRootPortSlot(t *testing.T) {
	text := `bus: main-system-bus
  type System
  dev: pxb-cxl-host, id ""
    bus: cxlhb0
      type pxb-cxl-bus
      dev: cxl-rp, id "cxlrp0hb0"
        bus: cxlrp0hb0
          type CXL
      dev: cxl-rp, id "cxlrp1hb0"
        bus: cxlrp1hb0
          type CXL
          dev: cxl-type3, id "x.hp1"
            volatile-memdev = "/objects/fcp_x.hp1"
            sn = 3253731329 (0xc1f00001)
  dev: pxb-cxl-host, id ""
    bus: cxlhb1
      type pxb-cxl-bus
  dev: q35-pcihost, id ""
    bus: pcie.0
      type PCIE
      dev: pxb-cxl, id "cxlhb0"
        numa_node = 0 (0x0)
      dev: pxb-cxl, id "cxlhb1"
        numa_node = 128 (0x80)
`
	tree := ParseQtree(text)
	if len(tree.Ports) != 2 || !tree.Ports[0].IsSlot() || !tree.Ports[1].IsSlot() {
		t.Fatalf("expected 2 root port slots: %+v", tree.Ports)
	}
	if tree.Port("cxlrp1hb0").Occupant() != "x.hp1" {
		t.Fatalf("unexpected occupant")
	}
	d := treeDevice(tree, "x.hp1")
	if d == nil || d.VolatileMemdev != "fcp_x.hp1" || d.Serial != 0xc1f00001 || d.Bus != "cxlrp1hb0" {
		t.Fatalf("unexpected device %+v", d)
	}
	if tree.HostBridge("cxlhb0").NUMANode != 0 || tree.HostBridge("cxlhb1").NUMANode != -1 {
		t.Fatalf("unexpected numa %+v", tree.HostBridges)
	}
}

// HMP prints the serial as an int64 and in hex. The tree takes the hex, so
// a serial above INT64_MAX and qemu's "no serial" value (all ones) are
// exact.
func TestParseQtreeSerials(t *testing.T) {
	text := `bus: main-system-bus
  type System
  dev: pxb-cxl-host, id ""
    bus: cxlhb0
      type pxb-cxl-bus
      dev: cxl-rp, id "cxlrp0hb0"
        bus: cxlrp0hb0
          type CXL
          dev: cxl-type3, id "a.hp1"
            volatile-memdev = "/objects/fcp_a.hp1"
            sn = -4467570830351532031 (0xc200000000000001)
      dev: cxl-rp, id "cxlrp1hb0"
        bus: cxlrp1hb0
          type CXL
          dev: cxl-type3, id "b.hp2"
            volatile-memdev = "/objects/fcp_b.hp2"
            sn = -1 (0xffffffffffffffff)
      dev: cxl-rp, id "cxlrp2hb0"
        bus: cxlrp2hb0
          type CXL
          dev: cxl-type3, id "c.hp3"
            volatile-memdev = "/objects/fcp_c.hp3"
`
	tree := ParseQtree(text)
	for id, want := range map[string]struct {
		serial uint64
		has    bool
	}{
		"a.hp1": {0xc200000000000001, true},
		"b.hp2": {0xffffffffffffffff, true},
		"c.hp3": {0, false},
	} {
		if d := treeDevice(tree, id); d == nil || d.Serial != want.serial || d.HasSerial != want.has {
			t.Errorf("%s: %+v, want serial 0x%x, has serial %v", id, d, want.serial, want.has)
		}
	}
}

// A cxl-type3 device without an id is in the tree with its backend, and it
// occupies its slot.
func TestParseQtreeDeviceWithoutID(t *testing.T) {
	text := `bus: main-system-bus
  type System
  dev: pxb-cxl-host, id ""
    bus: cxlhb0
      type pxb-cxl-bus
      dev: cxl-rp, id "cxlrp0hb0"
        bus: cxlrp0hb0
          type CXL
          dev: cxl-type3, id ""
            volatile-memdev = "/objects/beram_cxl_memdev0__bus_cxlrp0hb0__sn_0xc100e2e0"
            sn = 3238060768 (0xc100e2e0)
`
	tree := ParseQtree(text)
	want := []Type3Device{{Bus: "cxlrp0hb0", VolatileMemdev: "beram_cxl_memdev0__bus_cxlrp0hb0__sn_0xc100e2e0", Serial: 0xc100e2e0, HasSerial: true}}
	if !reflect.DeepEqual(tree.Type3, want) {
		t.Fatalf("device without an id in the tree: %+v, expected %+v", tree.Type3, want)
	}
	if p := tree.Port("cxlrp0hb0"); p == nil || p.Occupant() != "<cxl-type3>" {
		t.Fatalf("slot of a device without an id: %+v", p)
	}
}

func TestParseInfoMemdev(t *testing.T) {
	mds := ParseInfoMemdev(CleanHMPOutput(rawSession(t, "hmp-raw-info-memdev.txt")))
	if len(mds) != 12 {
		t.Fatalf("expected 12 memdevs, got %d", len(mds))
	}
	found := false
	for _, m := range mds {
		if m.ID == "beram_cxl_memdev6__bus_cxlsw_ds4_usrp0hb1__sn_0xc100e2e6" {
			found = true
			if m.Size != 256<<20 || !m.Share {
				t.Fatalf("unexpected memdev %+v", m)
			}
		}
		if m.ID == "membuiltin_0_node_0" && (m.Size != 4<<30 || m.Share) {
			t.Fatalf("unexpected memdev %+v", m)
		}
	}
	if !found {
		t.Fatalf("memdev6 not found")
	}
}

func readCmdline(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func TestParseCmdline(t *testing.T) {
	p := ParseCmdline(readCmdline(t, "cmdline-n4-cxl-containerd.txt"))
	if p.Name != "n4-cxl-fedora-43-containerd" {
		t.Fatalf("unexpected name %q", p.Name)
	}
	if p.ProjectDir != "/home/user/github.com/containers/nri-plugins/test/e2e/n4-cxl-fedora-43-containerd" {
		t.Fatalf("unexpected project dir %q", p.ProjectDir)
	}
	if len(p.QMPSockets) != 0 {
		t.Fatalf("unexpected qmp sockets %v", p.QMPSockets)
	}
	if len(p.HMPSockets) != 2 || p.HMPSockets[0] != "monitor.sock" ||
		!strings.HasSuffix(p.HMPSockets[1], "/qemu_socket") {
		t.Fatalf("unexpected hmp sockets %v", p.HMPSockets)
	}
	lbs := p.LocalBackends()
	if len(lbs) != 10 {
		t.Fatalf("expected 10 local backends, got %d", len(lbs))
	}
	lb := lbs[3]
	if lb.Memdev != "cxl_memdev3" || lb.Bus != "cxlsw_ds1_usrp0hb1" || lb.Serial != 0xc100e2e3 ||
		lb.Size != 256<<20 || lb.ObjectID != "beram_cxl_memdev3__bus_cxlsw_ds1_usrp0hb1__sn_0xc100e2e3" {
		t.Fatalf("unexpected local backend %+v", lb)
	}
	// daemonized qemu: cwd is "/", sockets are in the project dir
	p.Cwd = "/"
	exists := func(path string) bool { return path == p.ProjectDir+"/monitor.sock" }
	if got := p.ResolvePath("monitor.sock", exists); got != p.ProjectDir+"/monitor.sock" {
		t.Fatalf("unexpected resolved path %q", got)
	}
	p.Cwd = "/some/dir"
	if got := p.ResolvePath("monitor.sock", func(string) bool { return false }); got != "/some/dir/monitor.sock" {
		t.Fatalf("unexpected resolved path %q", got)
	}
}

func TestParseCmdlineQMPAndUUID(t *testing.T) {
	args := []string{"/opt/qemu/bin/qemu-system-x86_64",
		"-name", "guest=vm1,debug-threads=on",
		"-uuid", "6BA7B810-9DAD-11D1-80B4-00C04FD430C8",
		"-qmp", "unix:qmp.sock,server=on,wait=off",
		"-chardev", "socket,id=qmp1,path=/run/vm1.qmp,server=on,wait=off",
		"-mon", "chardev=qmp1,mode=control",
		"-chardev", "socket,id=c2,path=/run/client.sock",
		"-mon", "chardev=c2",
		// without server, qemu connects to the socket as a client
		"-qmp", "unix:/run/qmp-client.sock",
		"-qmp", "unix:/run/qmp-client2.sock,server=off",
		"-monitor", "unix:/run/hmp-client.sock,wait=off",
		"-object", `{"qom-type":"memory-backend-ram","id":"beram_cxl_memdev0__bus_ds0__sn_0xc1f0ee00","size":268435456,"share":true}`,
		"-object", "memory-backend-file,id=befile_cxl_memdev1__bus_ds1__sn_0xc1f0ee01,mem-path=/tmp/f.raw,size=256M",
		"-device", "cxl-type3,bus=ds0,volatile-memdev=beram_cxl_memdev0__bus_ds0__sn_0xc1f0ee00,id=cxl_memdev0,sn=0xc1f0ee00",
		"-daemonize",
	}
	p := ParseCmdline(args)
	if p.Name != "vm1" || p.UUID != "6ba7b810-9dad-11d1-80b4-00c04fd430c8" {
		t.Fatalf("unexpected name/uuid %q %q", p.Name, p.UUID)
	}
	if len(p.QMPSockets) != 2 || p.QMPSockets[0] != "qmp.sock" || p.QMPSockets[1] != "/run/vm1.qmp" {
		t.Fatalf("unexpected qmp sockets %v", p.QMPSockets)
	}
	if len(p.HMPSockets) != 0 {
		t.Fatalf("client sockets must not be monitors: %v", p.HMPSockets)
	}
	// a memory-backend-file is no local backend
	lbs := p.LocalBackends()
	if len(lbs) != 1 || lbs[0].Size != 256<<20 || lbs[0].Serial != 0xc1f0ee00 || lbs[0].Bus != "ds0" {
		t.Fatalf("unexpected local backends %+v", lbs)
	}
}

func TestParseOpts(t *testing.T) {
	o := ParseOpts("memory-backend-file,id=a,mem-path=/tmp/a,,b.raw,share=on,size=1G", "qom-type")
	if o.First != "memory-backend-file" || o.Get("mem-path") != "/tmp/a,b.raw" || o.Get("size") != "1G" {
		t.Fatalf("unexpected opts %+v", o)
	}
	if EscapeOptValue("a,b") != "a,,b" {
		t.Fatalf("bad escape")
	}
	o = ParseOpts("driver=cxl-type3,id=x", "driver")
	if o.First != "cxl-type3" || o.Get("id") != "x" {
		t.Fatalf("unexpected opts %+v", o)
	}
}

func TestDiscoverSelf(t *testing.T) {
	// Discover must not fail on a real /proc, whether or not qemus run.
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc")
	}
	if _, err := Discover("/proc"); err != nil {
		t.Fatal(err)
	}
	if !ProcessAlive("/proc", os.Getpid(), 0) {
		t.Fatal("own process not alive")
	}
}

// A zombie, an exited qemu that is not reaped yet, is not alive. Its
// monitor sockets are closed, so another qemu may serve their paths.
func TestProcessAliveZombie(t *testing.T) {
	root := t.TempDir()
	for pid, state := range map[string]string{"10": "S", "11": "Z", "12": "X"} {
		// starttime is the 22nd field, the 20th after the comm
		stat := pid + " (qemu-system-x86) " + state + strings.Repeat(" 0", 18) + " 500 0 0\n"
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A stat file that cannot be read does not tell that the process is gone.
	if err := os.MkdirAll(filepath.Join(root, "14", "stat"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pid   int
		start uint64
		alive bool
	}{
		{10, 500, true}, {10, 0, true}, {10, 501, false},
		{11, 500, false}, {12, 0, false}, {13, 0, false}, {14, 500, true},
	} {
		if got := ProcessAlive(root, tc.pid, tc.start); got != tc.alive {
			t.Errorf("ProcessAlive(%d, %d) = %v, want %v", tc.pid, tc.start, got, tc.alive)
		}
	}
}

// A process that maps a file still maps it after its removal, also if a new
// file has the path or if the directory is gone, too. The path may lead
// through a symbolic link to the directory or to the file.
func TestMapsFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pool dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link, files := dir+"-link", dir+"-files"
	if err := errors.Join(os.Symlink(dir, link), os.Mkdir(files, 0o755),
		os.Symlink(dir, filepath.Join(files, "dir")),
		os.Symlink("dir/../pool dir-link/d0.raw", filepath.Join(files, "d0.raw")),
		os.Symlink("loop/x", filepath.Join(files, "loop"))); err != nil {
		t.Fatal(err)
	}
	check := func(when, name string, want bool) {
		t.Helper()
		for _, d := range []string{dir, link, files} {
			if got := MapsFile("/proc", os.Getpid(), filepath.Join(d, name)); got != want {
				t.Fatalf("%s: MapsFile(%s/%s) = %v", when, d, name, got)
			}
		}
	}
	create := func() *os.File {
		f, err := os.Create(filepath.Join(dir, "d0.raw"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(4096); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := create()
	mem, err := syscall.Mmap(int(f.Fd()), 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	check("mapped", "d0.raw", true)
	if err := os.Remove(filepath.Join(dir, "d0.raw")); err != nil {
		t.Fatal(err)
	}
	check("removed", "d0.raw", true)
	check("other file", "0.raw", false)
	check("link to a path below itself", "loop", false)
	_ = create().Close()
	check("created again", "d0.raw", true)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	check("directory removed", "d0.raw", true)
	if err := syscall.Munmap(mem); err != nil {
		t.Fatal(err)
	}
	check("unmapped", "d0.raw", false)
}
