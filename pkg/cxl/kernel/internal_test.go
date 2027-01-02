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

package kernel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/containers/nri-plugins/pkg/udev"
)

// aliasedMapping maps the same size bytes of a memfd n times in a row. The
// mapping has n*size bytes, and the offsets X and X+size reach the same
// memory, as on a device that ignores the address bit log2(size).
func aliasedMapping(t *testing.T, size, n int) []byte {
	fd, err := unix.MemfdCreate("probe-test", 0)
	if err != nil {
		t.Skipf("memfd_create: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		t.Fatal(err)
	}
	all, err := unix.Mmap(-1, 0, size*n, unix.PROT_NONE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Munmap(all) })
	base := uintptr(unsafe.Pointer(&all[0]))
	for i := 0; i < n; i++ {
		_, _, errno := unix.Syscall6(unix.SYS_MMAP, base+uintptr(i*size), uintptr(size),
			unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_FIXED, uintptr(fd), 0)
		if errno != 0 {
			t.Fatalf("mmap: %v", errno)
		}
	}
	return all
}

// TestProbeMemory checks that the address line probe finds no aliasing in
// plain memory and finds it in memory that aliases.
func TestProbeMemory(t *testing.T) {
	if !cacheFlushSupported {
		t.Skip(ErrProbeUnsupported)
	}
	plain, err := unix.Mmap(-1, 0, 64<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Munmap(plain) }()
	if a := ProbeMemory(plain); a.Offset != 0 || a.Garbage >= 0 {
		t.Fatalf("aliasing in plain memory: %s", a)
	}
	// Map 8 MiB three times. It looks like a 192 GiB device with 128 GiB of
	// distinct memory: the offsets from 16 MiB alias those from 0, and the
	// offsets from 8 MiB alias those from 0 too.
	a := ProbeMemory(aliasedMapping(t, 8<<20, 3))
	if a.Offset != 8<<20 || a.Base != 0 {
		t.Fatalf("expected aliasing at +8 MiB from 0, got %s", a)
	}
	if s := a.String(); s != "offsets 0x0 and 0x800000 reach the same memory (address bit 23 is ignored): only the first 8388608 bytes are distinct" {
		t.Fatalf("String() = %q", s)
	}
	if s := (&Aliasing{Garbage: 4096}).String(); s != "no aliasing, but offset 0x1000 did not read back what was written" {
		t.Fatalf("String() = %q", s)
	}
	if s := (*Aliasing)(nil).String(); s != "not probed" {
		t.Fatalf("String() = %q", s)
	}
}

// TestOpenDaxNode checks that openDaxNode retries to open a dax character
// device while the device is not there yet (ENXIO). It retries until the wait
// has passed or the context ends. It returns any other error at once. With no
// wait it opens the node once.
func TestOpenDaxNode(t *testing.T) {
	node := filepath.Join(t.TempDir(), "dax0.0")
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldOpen, oldInterval := openFile, daxOpenInterval
	t.Cleanup(func() { openFile, daxOpenInterval = oldOpen, oldInterval })
	daxOpenInterval = time.Millisecond
	ctx := context.Background()
	fails := 0
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if fails < 3 {
			fails++
			return nil, &os.PathError{Op: "open", Path: name, Err: unix.ENXIO}
		}
		return os.OpenFile(name, flag, perm)
	}
	f, err := openDaxNode(ctx, node, false, time.Second)
	if err != nil || fails != 3 {
		t.Fatalf("open after ENXIO: %v, %d fails", err, fails)
	}
	_ = f.Close()
	calls := 0
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		calls++
		return nil, &os.PathError{Op: "open", Path: name, Err: unix.EACCES}
	}
	if _, err := openDaxNode(ctx, node, false, time.Second); !errors.Is(err, unix.EACCES) || calls != 1 {
		t.Fatalf("expected EACCES at once, got %v after %d calls", err, calls)
	}
	calls = 0
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		calls++
		return nil, &os.PathError{Op: "open", Path: name, Err: unix.ENXIO}
	}
	if _, err := openDaxNode(ctx, node, false, 20*time.Millisecond); !errors.Is(err, unix.ENXIO) || calls < 2 {
		t.Fatalf("expected ENXIO after the wait, got %v after %d calls", err, calls)
	}
	calls = 0
	if _, err := openDaxNode(ctx, node, false, 0); !errors.Is(err, unix.ENXIO) || calls != 1 {
		t.Fatalf("expected ENXIO at once without a wait, got %v after %d calls", err, calls)
	}
	// The end of the context stops the retries.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	_, err = openDaxNode(ctx, node, false, time.Hour)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, unix.ENXIO) {
		t.Fatalf("expected the context error and ENXIO at the end of the context, got %v", err)
	}
}

// TestZeroFile checks that ZeroFile writes zeros through windows that are
// multiples of the align and does not zero past the size. It also checks that
// zeroing a device that does not exist fails.
func TestZeroFile(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "dax"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	oldChunk := zeroChunk
	t.Cleanup(func() { zeroChunk = oldChunk })
	zeroChunk = 1 << 20
	size := 3*zeroChunk + 4096
	data := make([]byte, size)
	for i := range data {
		data[i] = 0xa5
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := ZeroFile(f, size-512, 3<<20); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	for i, b := range got[:size-512] {
		if b != 0 {
			t.Fatalf("byte %d is %#x", i, b)
		}
	}
	if got[size-512] != 0xa5 {
		t.Fatal("zeroed past the size")
	}
	// Zero a device that cannot be opened.
	oldTimeout := daxOpenTimeout
	t.Cleanup(func() { daxOpenTimeout = oldTimeout })
	daxOpenTimeout = 20 * time.Millisecond
	s := &SysCalls{DevRoot: t.TempDir()}
	if err := s.ZeroDax(context.Background(), 0, 0, 1<<20, 2<<20); err == nil {
		t.Fatal("zeroing a device that does not exist")
	}
}

// TestNewSysDevRoot checks that the system calls of a kernel from New make
// device nodes under the kernel's DevRoot, even if the test sets DevRoot
// after New, and that they log with the kernel's Logf.
func TestNewSysDevRoot(t *testing.T) {
	k := New()
	k.DevRoot = t.TempDir()
	k.Logf = func(string, ...any) {}
	s, ok := k.sys().(*SysCalls)
	if !ok || s.devRoot() != k.DevRoot || s.Logf == nil {
		t.Fatalf("system calls %+v of a kernel with DevRoot %s", k.sys(), k.DevRoot)
	}
}

// loopSys is a Sys that reports the device numbers in rdev as the backings of
// loop devices, and the errors in errs. A loop device in neither is over a
// file.
type loopSys struct {
	SysCalls
	rdev map[string]uint64
	errs map[string]error
}

func (s *loopSys) LoopRdevice(loop string) (uint64, error) {
	if err, ok := s.errs[loop]; ok {
		return 0, err
	}
	return s.rdev[loop], nil
}

// TestHolderLoops checks which loop devices Holder reports for a block device.
// A loop device over the block device is a holder. A loop device over a file
// with a similar name is not. The exclusive open says that a device that is
// gone and a plain file have no holder. The backing of a loop device is the
// block device with the loop device's device number, also for a loop device
// that was set up in another mount namespace. Without a device number the
// backing is the path that sysfs shows, taken as a path under /dev.
func TestHolderLoops(t *testing.T) {
	root := t.TempDir()
	write := func(rel, val string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	loop := func(name, backing string) {
		t.Helper()
		write("class/block/"+name+"/loop/backing_file", backing)
	}
	devRoot := filepath.Join(root, "dev")
	sys := &loopSys{rdev: map[string]uint64{}}
	k := &Kernel{SysRoot: root, DevRoot: devRoot, Sys: sys}
	pmem0 := filepath.Join(devRoot, "pmem0")
	loop("loop2", "/var/tmp/pmem0")    // a file named like the device
	loop("loop3", "/dev/disk/x/pmem0") // not in /dev
	if h, err := k.Holder(pmem0); err != nil || h != "" {
		t.Fatalf("holder %q %v of a missing device", h, err)
	}
	loop("loop4", "/dev/pmem0")
	if h, err := k.Holder(pmem0); err != nil || h != "loop4" {
		t.Fatalf("holder %q %v", h, err)
	}
	if b, err := k.LoopBackingFile("/dev/loop4"); err != nil || b != "/dev/pmem0" {
		t.Fatalf("backing file %q %v", b, err)
	}
	if b, err := k.LoopBackingFile("/dev/loop9"); err != nil || b != "" {
		t.Fatalf("backing file of a missing loop device %q %v", b, err)
	}
	// A file that can be opened exclusively has no holder.
	plain := filepath.Join(root, "plain")
	if err := os.WriteFile(plain, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if h, err := k.Holder(plain); err != nil || h != "" {
		t.Fatalf("holder %q %v", h, err)
	}
	for backing, want := range map[string]bool{"/dev/pmem0": true, "/dev/x/pmem0": false, "/tmp/pmem0": false, "pmem0": false} {
		if got := SameDevice(backing, "/dev/pmem0"); got != want {
			t.Errorf("SameDevice(%q) = %v", backing, got)
		}
	}
	// loop0 is over a block device that sysfs shows with another path, and
	// loop1 is over a file.
	loop("loop0", "/pmem1")
	write("dev/block/259:1/uevent", "MAJOR=259\nMINOR=1\nDEVNAME=pmem1\nDEVTYPE=disk")
	loop("loop1", "/var/lib/images/a.img")
	sys.rdev[filepath.Join(devRoot, "loop0")] = unix.Mkdev(259, 1)
	sys.rdev[filepath.Join(devRoot, "loop1")] = 0
	pmem1 := filepath.Join(devRoot, "pmem1")
	if b, err := k.LoopBackingFile("/dev/loop0"); err != nil || b != pmem1 {
		t.Fatalf("backing of loop0 %q %v, expected %s", b, err, pmem1)
	}
	if h, err := k.Holder(pmem1); err != nil || h != "loop0" {
		t.Fatalf("holder of %s %q %v", pmem1, h, err)
	}
	if b, err := k.LoopBackingFile("/dev/loop1"); err != nil || b != "/var/lib/images/a.img" {
		t.Fatalf("backing of loop1 %q %v", b, err)
	}
	// Without a device number, the backing is the path in sysfs, under
	// /dev.
	delete(sys.rdev, filepath.Join(devRoot, "loop0"))
	if b, err := k.LoopBackingFile("/dev/loop0"); err != nil || b != "/pmem1" || !SameDevice(b, "/dev/pmem1") || DevPath(b) != "/dev/pmem1" {
		t.Fatalf("backing of loop0 %q %v", b, err)
	}
	if h, err := k.Holder(pmem1); err != nil || h != "loop0" {
		t.Fatalf("holder of %s through the path in sysfs %q %v", pmem1, h, err)
	}
	// A sysfs entry that has no DEVNAME does not resolve the backing.
	sys.rdev[filepath.Join(devRoot, "loop0")] = unix.Mkdev(259, 1)
	write("dev/block/259:1/uevent", "MAJOR=259\nMINOR=1")
	if b, err := k.LoopBackingFile("/dev/loop0"); err == nil {
		t.Fatalf("backing of loop0 %q without an error", b)
	}
}

// TestLoopBackingUnresolved checks that the guards fail if they cannot get the
// device number of the backing of a loop device. Its path in sysfs is the one
// that its creator saw, so "/pmem-alias" can be an alias of "/dev/pmem0" that the
// driver's mount namespace cannot tell from a file. It fails if the node of
// the loop device cannot be opened, in this mount namespace or for the
// permission, or if the ioctl fails. A loop device that is gone is skipped.
// LoopDevices still lists the loop device, with the path in sysfs.
func TestLoopBackingUnresolved(t *testing.T) {
	root := t.TempDir()
	devRoot := filepath.Join(root, "dev")
	write := func(rel, val string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(val+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("class/block/pmem0/dev", "259:0")
	write("class/block/loop0/dev", "7:0")
	write("class/block/loop0/loop/backing_file", "/pmem-alias")
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	loop0 := filepath.Join(devRoot, "loop0")
	sys := &loopSys{errs: map[string]error{}}
	k := &Kernel{SysRoot: root, ProcRoot: filepath.Join(root, "proc"), DevRoot: devRoot, Sys: sys}
	pmem0 := filepath.Join(devRoot, "pmem0")
	for name, fail := range map[string]error{
		"a node outside the namespace": &os.PathError{Op: "open", Path: loop0, Err: unix.ENOENT},
		"a node without permission":    &os.PathError{Op: "open", Path: loop0, Err: unix.EACCES},
		"an ioctl that fails":          fmt.Errorf("%s: LOOP_GET_STATUS64: %w", loop0, unix.EIO),
	} {
		sys.errs[loop0] = fail
		if h, err := k.Holder(pmem0); err == nil || isGone(err) {
			t.Errorf("%s: holder %q, error %v", name, h, err)
		}
		if _, err := k.Superblocks(pmem0); err == nil || isGone(err) {
			t.Errorf("%s: Superblocks error %v", name, err)
		}
		if l := k.LoopDevices(); len(l) != 1 || l[0].Backing != "/pmem-alias" {
			t.Errorf("%s: loop devices %+v", name, l)
		}
	}
	// The loop device is gone: cleared, or removed with its node left.
	sys.errs[loop0] = unix.ENXIO
	if b, err := k.LoopBackingFile(loop0); err != nil || b != "" {
		t.Errorf("a cleared loop device: backing %q %v", b, err)
	}
	sys.errs[loop0] = &os.PathError{Op: "open", Path: loop0, Err: unix.ENOENT}
	if err := os.Remove(filepath.Join(root, "class/block/loop0/loop/backing_file")); err != nil {
		t.Fatal(err)
	}
	if b, err := k.LoopBackingFile(loop0); err != nil || b != "" {
		t.Errorf("a removed loop device: backing %q %v", b, err)
	}
}

// TestSuperblocksNamespaces checks that Superblocks finds the superblocks of a
// block device and of the loop devices over it. It reads the mountinfo of one
// process per mount namespace. It ignores a loop device over another file and
// a second process in a namespace that it already read. It finds a superblock
// that exists only in another namespace.
func TestSuperblocksNamespaces(t *testing.T) {
	root := t.TempDir()
	sys, proc := filepath.Join(root, "sys"), filepath.Join(root, "proc")
	k := &Kernel{SysRoot: sys, ProcRoot: proc, DevRoot: "/dev", Sys: &loopSys{}}
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	process := func(pid, ns, mountinfo string) {
		t.Helper()
		write(filepath.Join(proc, pid, "mountinfo"), mountinfo)
		if err := os.MkdirAll(filepath.Join(proc, pid, "ns"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("mnt:["+ns+"]", filepath.Join(proc, pid, "ns", "mnt")); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(sys, "class/block/pmem0/dev"), "259:0\n")
	write(filepath.Join(sys, "class/block/loop3/loop/backing_file"), "/dev/pmem0\n")
	write(filepath.Join(sys, "class/block/loop3/dev"), "7:3\n")
	write(filepath.Join(sys, "class/block/loop4/loop/backing_file"), "/var/tmp/img\n")
	write(filepath.Join(sys, "class/block/loop4/dev"), "7:4\n")
	process("100", "1", "301 22 259:0 / /var/lib/kubelet/plugins/cxl-pool.nri.io/mounts/c1ae0001-direct rw,nosuid,nodev shared:150 - ext4 /dev/pmem0 rw,dax=always\n"+
		"302 22 7:4 / /mnt/img rw - ext4 /dev/loop4 rw\n")
	process("200", "1", "301 22 259:0 / /other ro - ext4 /dev/pmem0 ro\n") // the same namespace: not read
	process("300", "2", "401 1 7:3 / /run/cxl/fs/x ro,nosuid,nodev - ext4 /dev/loop3 ro,dax=never\n"+
		"402 1 259:0 / /run/cxl/fs/y ro,nosuid,nodev - ext4 /dev/pmem0 rw,dax=always\n")
	write(filepath.Join(proc, "self", "mountinfo"), "")
	sbs, err := k.Superblocks("/dev/pmem0")
	if err != nil {
		t.Fatal(err)
	}
	want := []Superblock{
		{Device: "/dev/pmem0", DevNum: "259:0", Source: "/dev/pmem0", FSType: "ext4", Where: "pid 100 at /var/lib/kubelet/plugins/cxl-pool.nri.io/mounts/c1ae0001-direct"},
		{Device: "/dev/loop3", DevNum: "7:3", Source: "/dev/loop3", FSType: "ext4", ReadOnly: true, Where: "pid 300 at /run/cxl/fs/x"},
	}
	if !reflect.DeepEqual(sbs, want) {
		t.Fatalf("superblocks %+v", sbs)
	}
	if _, err := k.Superblocks("/dev/pmem9"); err == nil {
		t.Fatal("no error for a device without a number")
	}
}

// newDispatch returns a UdevEvents that has no monitor but runs its dispatch,
// and a channel that is closed when dispatch returns.
func newDispatch(stable time.Duration) (*UdevEvents, <-chan struct{}) {
	w := &UdevEvents{
		stableDuration: stable,
		rawEvents:      make(chan *udev.Event, 64),
		stable:         make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.dispatch()
	}()
	return w, done
}

// TestUdevEventsDispatch checks that every event wakes the waits. Events of
// NUMA nodes, memory blocks and CXL devices, and loss events, give one Stable
// signal after the events have been quiet for the stable duration. Other
// events give none. Stop and the end of the events end the dispatch.
func TestUdevEventsDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const stable = 100 * time.Millisecond
		event := func(w *UdevEvents, subsystem string) { w.rawEvents <- &udev.Event{Subsystem: subsystem} }
		within := func(ch <-chan struct{}, what string) {
			t.Helper()
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatalf("no %s", what)
			}
		}
		w, done := newDispatch(stable)
		changed := w.Changed()
		event(w, "dax")
		within(changed, "wake at a dax event")
		// A second event restarts the quiet time that the first one started.
		event(w, "memory")
		time.Sleep(stable / 2)
		last := time.Now()
		event(w, "node")
		within(w.Stable(), "stable signal")
		if d := time.Since(last); d < stable {
			t.Fatalf("stable signal %v after the last event, expected at least %v", d, stable)
		}
		event(w, "dax")
		event(w, "nd")
		select {
		case <-w.Stable():
			t.Fatal("stable signal after dax and nd events")
		case <-time.After(2 * stable):
		}
		// The kernel may have dropped events of memory blocks before a loss
		// event, so the loss event wakes the waits and gives a stable signal.
		changed = w.Changed()
		w.rawEvents <- &udev.Event{Lost: true}
		within(changed, "wake at a loss event")
		within(w.Stable(), "stable signal after a loss event")
		close(w.stopCh)
		within(done, "end of dispatch at Stop")

		// Without a stable duration, every event signals.
		w, done = newDispatch(0)
		event(w, "cxl")
		within(w.Stable(), "stable signal at once")
		close(w.rawEvents)
		within(done, "end of dispatch at the end of the events")
	})
}

// TestRunCommandContext checks that the error of a command that the context
// ends has both the context error and the error of the command.
func TestRunCommandContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := runCommand(ctx, "sleep", "60")
	var exit *exec.ExitError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &exit) {
		t.Fatalf("expected the context error and the exit error, got %v", err)
	}
}
