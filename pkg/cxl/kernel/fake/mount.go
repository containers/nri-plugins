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

package fake

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// mountTable is the fake's Sys. It holds the mount table, the loop devices
// and the block devices of the node. It follows these kernel rules:
//   - A second mount of a block device shares the superblock, and its super
//     options, with the first mount.
//   - That second mount fails with EBUSY if it would change the read-only
//     state of the superblock.
//   - A remount changes the superblock of every mount of the source.
//   - An autoclear loop device goes away with its last mount.
//   - A read-write superblock on a read-only block device is refused.
//   - A read-only mount of a dirty filesystem on a read-only device fails
//     with EROFS.
//
// It records a violation when the code breaks a rule of persistent devices:
//   - A block device is made read-only under a read-write superblock.
//   - A writable filesystem type is mounted read-only on a writable block
//     device.
//   - One image has two superblocks and one of them is read-write.
//   - A region is deleted against the rules (see Fake.deleteRegion).
//
// The table renders the mounts into the mountinfo files of the fake procfs,
// one file for the mount namespace of the process (self and pid 1) and one
// for the mount namespace of each other process (see AddForeign).
type mountTable struct {
	f  *Fake
	mu sync.Mutex
	// cutAt is the target at which the process stops after a mount, or "".
	cutAt      string
	mounts     []kernel.MountInfo
	calls      []string
	loops      map[string]string // loop device -> backing
	loopOpen   map[string]bool   // loop devices with an open ConfigureLoop handle
	nextLoop   int
	mountErr   map[string]error    // source -> error of Mount and FSMount
	ctxMsgs    map[string]string   // source -> messages of the filesystem context of a failed FSMount
	superOpts  map[string][]string // source -> super options of a new superblock
	busy       map[string]bool     // targets whose Unmount fails with EBUSY
	bindRoot   string              // the root of a new bind, "" for the root of its source
	holders    map[string]string   // block device -> holder, like a container's bind mount
	holderErr  error               // error of OpenExclusive
	detachErr  error               // error of Clear of a loop device
	bindFlags  []string            // the per-mount flags of a new bind, nil for those of its source
	ro         map[string]bool     // read-only flags (BLKROSET)
	roErr      map[string]error    // device -> error of SetReadOnly
	devices    map[string]uint64   // block device -> the serial of its memdev
	data       map[uint64][]byte   // serial -> the head of its block device
	dirty      map[uint64]bool     // serial -> its filesystem needs recovery
	loopRW     map[string]bool     // loop devices whose backing is opened read-write
	writing    map[string]bool     // targets with a file open for writing, where a remount read-only fails with EBUSY
	syncErr    error               // error of Syncfs
	remountErr map[string]error    // target -> error of Remount
	// foreign has the mounts in the mount namespaces of other processes, for
	// example a container's. The process does not see them. The key is the
	// pid of a process in the namespace.
	foreign map[int][]kernel.MountInfo
	// anon has the anonymous device number of the btrfs superblock of each
	// source.
	anon       map[string]string
	violations []string
}

var _ kernel.Sys = &mountTable{}

func newMountTable(f *Fake) *mountTable {
	return &mountTable{
		f:          f,
		loops:      map[string]string{},
		loopOpen:   map[string]bool{},
		mountErr:   map[string]error{},
		ctxMsgs:    map[string]string{},
		superOpts:  map[string][]string{},
		busy:       map[string]bool{},
		holders:    map[string]string{},
		ro:         map[string]bool{},
		roErr:      map[string]error{},
		devices:    map[string]uint64{},
		data:       map[uint64][]byte{},
		dirty:      map[uint64]bool{},
		loopRW:     map[string]bool{},
		writing:    map[string]bool{},
		remountErr: map[string]error{},
		foreign:    map[int][]kernel.MountInfo{},
		anon:       map[string]string{},
	}
}

// mountCall is the format of a mount call in the call log.
const mountCall = "mount %s %s %s 0x%x %s"

func (m *mountTable) call(format string, args ...any) {
	m.calls = append(m.calls, fmt.Sprintf(format, args...))
}

// violate records a violation of the rules. The caller holds m.mu.
func (m *mountTable) violate(format string, args ...any) {
	m.violations = append(m.violations, fmt.Sprintf(format, args...))
}

// image returns the block device under a source. It is the backing of a loop
// device, or the source itself. The caller holds m.mu.
func (m *mountTable) image(source string) string {
	if b, ok := m.loops[source]; ok {
		return kernel.DevPath(b)
	}
	return source
}

// superblock returns a mount that has the superblock of a block device
// source, or nil if there is none. A source that is not a path, such as
// tmpfs, gets a new superblock for every mount. The caller holds m.mu.
func (m *mountTable) superblock(source string) *kernel.MountInfo {
	if !strings.HasPrefix(source, "/") {
		return nil
	}
	for _, mi := range m.allMounts() {
		if mi.Source == source {
			return &mi
		}
	}
	return nil
}

// rwSuper returns a mount that has a read-write superblock on a source that
// match accepts, or nil. The caller holds m.mu.
func (m *mountTable) rwSuper(match func(source string) bool) *kernel.MountInfo {
	for _, mi := range m.allMounts() {
		if match(mi.Source) && !mi.SuperReadOnly() {
			return &mi
		}
	}
	return nil
}

// allMounts returns the mounts of every mount namespace. The caller holds
// m.mu.
func (m *mountTable) allMounts() []kernel.MountInfo {
	all := slices.Clone(m.mounts)
	for _, pid := range slices.Sorted(maps.Keys(m.foreign)) {
		all = append(all, m.foreign[pid]...)
	}
	return all
}

// devNum returns the major:minor of the superblock of a source with the
// filesystem type. For btrfs it is an anonymous device number (major 0), as
// in the kernel. For other types it is the number of the block device. The
// caller holds m.mu.
func (m *mountTable) devNum(source, fstype string) string {
	if fstype == api.FSTypeBtrfs {
		if _, ok := m.anon[source]; !ok {
			m.anon[source] = "0:" + strconv.Itoa(40+len(m.anon))
		}
		return m.anon[source]
	}
	if strings.HasPrefix(filepath.Base(source), "loop") {
		if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(source), "loop")); err == nil {
			return "7:" + strconv.Itoa(n)
		}
	}
	if v := m.f.Read("class/block/" + filepath.Base(source) + "/dev"); v != "" {
		return v
	}
	return "0:99"
}

// render writes the mountinfo of the mount namespaces into the fake procfs.
// The caller holds m.mu.
func (m *mountTable) render() {
	write := func(pid string, ns int, mounts []kernel.MountInfo) {
		var b strings.Builder
		for i, mi := range mounts {
			opts := strings.Join(mi.SuperOpts, ",")
			if opts == "" {
				opts = "rw"
			}
			fmt.Fprintf(&b, "%d 1 %s %s %s %s - %s %s %s\n", 100+i, mi.DevNum, escape(mi.Root), escape(mi.Target),
				strings.Join(mi.MountFlags, ","), mi.FSType, escape(mi.Source), opts)
		}
		m.f.writeProc(pid+"/mountinfo", b.String())
		if pid != "self" {
			link := filepath.Join(m.f.ProcRoot(), pid, "ns", "mnt")
			_ = os.MkdirAll(filepath.Dir(link), 0o755)
			_ = os.Remove(link)
			_ = os.Symlink(fmt.Sprintf("mnt:[%d]", 4026531840+ns), link)
		}
	}
	write("self", 0, m.mounts)
	write("1", 0, m.mounts)
	for pid, mounts := range m.foreign {
		write(strconv.Itoa(pid), pid, mounts)
	}
	m.f.changed()
}

// escape returns a mountinfo field with spaces, tabs, newlines and
// backslashes escaped, as the kernel writes it.
func escape(s string) string {
	r := strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`)
	return r.Replace(s)
}

// cut stops the process with a panic after a mount at the target in cutAt. It
// panics with m.mu held, and the caller's deferred unlock releases it.
func (m *mountTable) cut(target string) {
	if m.cutAt == "" || filepath.Clean(target) != m.cutAt {
		return
	}
	m.cutAt = ""
	panic(ErrCut)
}

func (m *mountTable) Mount(source, target, fstype string, flags uintptr, data string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call(mountCall, source, target, fstype, flags, data)
	if err := m.mountErr[source]; err != nil {
		return err
	}
	if _, err := os.Stat(target); err != nil {
		return err
	}
	if flags&syscall.MS_BIND != 0 {
		// A bind has the superblock and the per-mount flags of its source.
		src := kernel.FindMount(m.mounts, source)
		if src == nil {
			return syscall.EINVAL
		}
		bind := *src
		bind.Target = filepath.Clean(target)
		bind.MountFlags = slices.Clone(src.MountFlags)
		if m.bindFlags != nil {
			bind.MountFlags = slices.Clone(m.bindFlags)
		}
		if m.bindRoot != "" {
			bind.Root = m.bindRoot
		}
		m.mounts = append(m.mounts, bind)
		m.render()
		m.cut(target)
		return nil
	}
	rw := map[bool]string{true: "ro", false: "rw"}[flags&syscall.MS_RDONLY != 0]
	mountFlags := []string{rw}
	for _, fl := range []struct {
		bit  uintptr
		name string
	}{{syscall.MS_NOSUID, "nosuid"}, {syscall.MS_NODEV, "nodev"}} {
		if flags&fl.bit != 0 {
			mountFlags = append(mountFlags, fl.name)
		}
	}
	opts := []string{rw, data}
	if o, ok := m.superOpts[source]; ok {
		opts = o
	}
	if mi := m.superblock(source); mi != nil {
		if mi.SuperReadOnly() != (flags&syscall.MS_RDONLY != 0) {
			return fmt.Errorf("%w: Can't mount, would change RO state", syscall.EBUSY)
		}
		opts = mi.SuperOpts
	}
	m.mounts = append(m.mounts, kernel.MountInfo{DevNum: m.devNum(source, fstype), Root: "/", Target: filepath.Clean(target), FSType: fstype,
		Source: source, SuperOpts: slices.Clone(opts), MountFlags: mountFlags})
	m.render()
	m.cut(target)
	return nil
}

func (m *mountTable) FSMount(source, target, fstype string, readWrite bool, options []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("fsmount %s %s %s %s %s", source, target, fstype, map[bool]string{true: "rw", false: "ro"}[readWrite], strings.Join(options, ","))
	if err := m.mountErr[source]; err != nil {
		if msg := m.ctxMsgs[source]; msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	if _, err := os.Stat(target); err != nil {
		return err
	}
	img := m.image(source)
	devRO := m.ro[source]
	_, isLoop := m.loops[source]
	switch {
	case readWrite && devRO:
		return syscall.EACCES
	case readWrite && isLoop && m.ro[img]:
		return syscall.EIO // the loop device writes to a read-only backing
	case !readWrite && devRO && m.dirty[m.devices[img]]:
		return syscall.EROFS
	case !readWrite && !devRO:
		m.violate("fsmount of %s at %s read-only on a writable block device", source, target)
	}
	var opts []string
	if mi := m.superblock(source); mi != nil {
		if mi.SuperReadOnly() == readWrite {
			return fmt.Errorf("%w: Can't mount, would change RO state", syscall.EBUSY)
		}
		opts = mi.SuperOpts
	}
	if opts == nil {
		// This is a new superblock. A second superblock of the same image
		// is a second cache of it, so the fake checks the rules for it. A
		// superblock lives while a mount in any mount namespace holds it.
		for _, mi := range m.allMounts() {
			if mi.Source != source && m.image(mi.Source) == img {
				if fstype == api.FSTypeXfs && !slices.Contains(options, "nouuid") {
					return fmt.Errorf("%w: Filesystem has duplicate UUID", syscall.EINVAL)
				}
				if readWrite || !mi.SuperReadOnly() {
					m.violate("a second superblock of %s (%s and %s), one read-write", img, mi.Source, source)
				}
			}
		}
		opts = append([]string{map[bool]string{true: "rw", false: "ro"}[readWrite]}, options...)
		if o, ok := m.superOpts[source]; ok {
			opts = o
		}
	}
	m.mounts = append(m.mounts, kernel.MountInfo{DevNum: m.devNum(source, fstype), Root: "/", Target: filepath.Clean(target), FSType: fstype,
		// SysCalls does not set MOUNT_ATTR_RDONLY, so the mount is "rw" also
		// over a read-only superblock, as in the kernel.
		Source: source, SuperOpts: slices.Clone(opts), MountFlags: []string{"rw", "nosuid", "nodev"}})
	m.render()
	m.cut(target)
	return nil
}

func (m *mountTable) Remount(target string, readWrite bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("remount %s %s", target, map[bool]string{true: "rw", false: "ro"}[readWrite])
	if err := m.remountErr[target]; err != nil {
		return err
	}
	mi := kernel.FindMount(m.mounts, target)
	if mi == nil {
		return syscall.EINVAL
	}
	source := mi.Source
	img := m.image(source)
	_, isLoop := m.loops[source]
	switch {
	case readWrite && m.ro[source]:
		return syscall.EACCES
	case readWrite && isLoop && m.ro[img]:
		return syscall.EIO
	case !readWrite && m.sourceWriting(source):
		return syscall.EBUSY
	}
	if readWrite {
		for _, o := range m.allMounts() {
			if o.Source != source && m.image(o.Source) == img {
				m.violate("%s made read-write next to the superblock of %s", source, o.Source)
			}
		}
	}
	setRW := func(mounts []kernel.MountInfo) {
		for i := range mounts {
			if mounts[i].Source == source && len(mounts[i].SuperOpts) > 0 {
				opts := slices.Clone(mounts[i].SuperOpts)
				opts[0] = map[bool]string{true: "rw", false: "ro"}[readWrite]
				mounts[i].SuperOpts = opts
			}
		}
	}
	setRW(m.mounts)
	for _, mounts := range m.foreign {
		setRW(mounts)
	}
	m.render()
	m.cut(target)
	return nil
}

// sourceWriting tells whether a file is open for writing under a mount of
// source in any mount namespace. A remount read-only of the superblock fails
// then, as sb_prepare_remount_readonly does in the kernel. The caller holds
// m.mu.
func (m *mountTable) sourceWriting(source string) bool {
	for _, mi := range m.allMounts() {
		if mi.Source == source && m.writing[mi.Target] {
			return true
		}
	}
	return false
}

func (m *mountTable) Syncfs(target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("syncfs %s", target)
	return m.syncErr
}

func (m *mountTable) BindReadOnly(source, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("robind %s %s", source, target)
	if _, err := os.Stat(target); err != nil {
		return err
	}
	src := kernel.FindMount(m.mounts, source)
	if src == nil {
		return syscall.EINVAL
	}
	bind := *src
	bind.Target = filepath.Clean(target)
	bind.MountFlags = []string{"ro", "nosuid", "nodev"}
	if m.bindFlags != nil {
		bind.MountFlags = slices.Clone(m.bindFlags)
	}
	if m.bindRoot != "" {
		bind.Root = m.bindRoot
	}
	m.mounts = append(m.mounts, bind)
	m.render()
	m.cut(target)
	return nil
}

func (m *mountTable) Unmount(target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("umount %s", target)
	if m.busy[target] {
		return syscall.EBUSY
	}
	mi := kernel.FindMount(m.mounts, target)
	if mi == nil {
		return syscall.EINVAL
	}
	source := mi.Source
	// Remove the topmost mount at the target.
	for i := len(m.mounts) - 1; i >= 0; i-- {
		if m.mounts[i].Target == filepath.Clean(target) {
			m.mounts = slices.Delete(m.mounts, i, i+1)
			break
		}
	}
	m.autoclear(source)
	m.render()
	return nil
}

// autoclear removes an autoclear loop device that has no open handle and no
// mounts in any mount namespace. The caller holds m.mu.
func (m *mountTable) autoclear(loop string) {
	if _, ok := m.loops[loop]; !ok || m.loopOpen[loop] {
		return
	}
	for _, mi := range m.allMounts() {
		if mi.Source == loop {
			return
		}
	}
	for _, b := range m.loops {
		if kernel.DevPath(b) == loop {
			return // a loop device over it holds it
		}
	}
	m.clearLoop(loop)
}

// clearLoop removes a loop device. The caller holds m.mu.
func (m *mountTable) clearLoop(loop string) {
	backing := m.loops[loop]
	defer func() {
		// The backing of a loop device is held by it, so it can now clear.
		if backing != "" {
			m.autoclear(kernel.DevPath(backing))
		}
	}()
	delete(m.loops, loop)
	delete(m.loopOpen, loop)
	delete(m.loopRW, loop)
	delete(m.ro, loop)
	name := filepath.Base(loop)
	n := strings.TrimPrefix(name, "loop")
	_ = os.RemoveAll(m.f.P("block/" + name))
	_ = os.Remove(m.f.P("class/block/" + name))
	_ = os.RemoveAll(m.f.P("dev/block/7:" + n))
	_ = os.Remove(loop)
	m.f.changed()
}

func (m *mountTable) SetReadOnly(dev string, readOnly bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.call("blkroset %s %d", dev, map[bool]int{true: 1, false: 0}[readOnly])
	if err := m.roErr[dev]; err != nil {
		return err
	}
	if _, err := os.Stat(dev); err != nil {
		return err
	}
	if readOnly {
		if mi := m.rwSuper(func(s string) bool { return s == dev || m.image(s) == dev }); mi != nil {
			m.violate("%s made read-only under the read-write superblock of %s at %s", dev, mi.Source, mi.Target)
		}
	}
	m.ro[dev] = readOnly
	m.cut(dev)
	return nil
}

func (m *mountTable) ReadOnly(dev string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := os.Stat(dev); err != nil {
		return false, err
	}
	return m.ro[dev], nil
}

func (m *mountTable) OpenExclusive(dev string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holderErr != nil {
		return m.holderErr
	}
	if _, err := os.Stat(dev); err != nil {
		return err
	}
	if m.holders[dev] != "" {
		return syscall.EBUSY
	}
	for _, mi := range m.allMounts() {
		if mi.Source == dev {
			return syscall.EBUSY
		}
	}
	return nil
}

// loop is a loop device of the fake. It is held open until Close or Clear.
type loop struct {
	m    *mountTable
	path string
}

func (l *loop) Path() string { return l.path }

func (l *loop) Close() error {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	l.m.call("loop-close %s", l.path)
	delete(l.m.loopOpen, l.path)
	l.m.autoclear(l.path)
	return nil
}

func (l *loop) Clear() error {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	l.m.call("loop-clear %s", l.path)
	if l.m.detachErr != nil {
		return l.m.detachErr
	}
	l.m.clearLoop(l.path)
	return nil
}

func (m *mountTable) ConfigureLoop(backing string, writable bool) (kernel.Loop, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := os.Stat(backing)
	if err != nil {
		return nil, err
	}
	n := m.nextLoop
	m.nextLoop++
	path := filepath.Join(m.f.DevRoot(), "loop"+strconv.Itoa(n))
	if writable {
		m.call("loop %s %s rw", path, backing)
	} else {
		m.call("loop %s %s", path, backing)
	}
	m.loops[path] = backing
	m.loopOpen[path] = true
	m.loopRW[path] = writable
	// A read-only loop device is read-only. A writable one is not, even over
	// a read-only backing file.
	m.ro[path] = !writable
	name := filepath.Base(path)
	_ = os.Remove(path)
	if err := os.Symlink(backing, path); err != nil {
		return nil, err
	}
	// A loop device over a block device has the size of the block device
	// (lo_calculate_size). The node of a block device of the fake holds
	// only its data head, so its size comes from sysfs.
	sectors := strconv.FormatInt(st.Size()/512, 10)
	if filepath.Dir(backing) == m.f.DevRoot() {
		if s, err := os.ReadFile(m.f.P("class/block/" + filepath.Base(backing) + "/size")); err == nil {
			sectors = strings.TrimSpace(string(s))
		}
	}
	for rel, val := range map[string]string{
		"block/" + name + "/dev":                     "7:" + strconv.Itoa(n),
		"block/" + name + "/size":                    sectors,
		"block/" + name + "/loop/backing_file":       backing,
		"dev/block/7:" + strconv.Itoa(n) + "/uevent": "MAJOR=7\nMINOR=" + strconv.Itoa(n) + "\nDEVNAME=" + name,
	} {
		if err := writeFile(m.f.P(rel), val, m.f.tmp); err != nil {
			return nil, err
		}
	}
	// Add /sys/class/block/loopN, as the kernel does for every block device.
	m.f.Link("class/block/"+name, "../../block/"+name)
	m.f.changed()
	return &loop{m: m, path: path}, nil
}

func (m *mountTable) LoopRdevice(path string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	backing, ok := m.loops[path]
	if !ok {
		return 0, syscall.ENXIO
	}
	ma, mi, ok := strings.Cut(m.f.Read("class/block/"+filepath.Base(backing)+"/dev"), ":")
	major, err1 := strconv.ParseUint(ma, 10, 32)
	minor, err2 := strconv.ParseUint(mi, 10, 32)
	if !ok || err1 != nil || err2 != nil {
		return 0, nil
	}
	return unix.Mkdev(uint32(major), uint32(minor)), nil
}

func (m *mountTable) ZeroDax(ctx context.Context, major, minor int, size, align uint64) error {
	f := m.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ZeroErr != nil {
		return f.ZeroErr
	}
	f.zeroed = append(f.zeroed, fmt.Sprintf("%d:%d %d %d", major, minor, size, align))
	return nil
}

func (m *mountTable) OpenDax(major, minor int, readOnly bool) (*os.File, error) {
	return nil, fmt.Errorf("no private node of %d:%d in the fake: %w", major, minor, syscall.ENXIO)
}

func (m *mountTable) ProbeDax(ctx context.Context, major, minor int, size uint64) (*kernel.Aliasing, error) {
	f := m.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probed = append(f.probed, fmt.Sprintf("%d:%d %d", major, minor, size))
	if f.cutProbe {
		f.cutProbe = false
		panic(ErrCut)
	}
	if a := f.Aliasing; a != nil {
		f.Aliasing = nil
		return a, nil
	}
	return &kernel.Aliasing{Garbage: -1}, nil
}

// addBlockDevice registers the block device dev of the memdev with the
// serial. The device node holds the memdev's data.
func (m *mountTable) addBlockDevice(dev string, serial uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[dev] = serial
	_ = os.MkdirAll(filepath.Dir(dev), 0o755)
	_ = os.WriteFile(dev, m.data[serial], 0o644)
}

// removeBlockDevice removes the block device dev.
func (m *mountTable) removeBlockDevice(dev string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.devices, dev)
	delete(m.ro, dev)
	_ = os.Remove(dev)
}

// reboot removes the mounts, the loop devices and the other processes' mount
// namespaces. It clears the read-only flags and the holders of block devices.
func (m *mountTable) reboot() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for l := range m.loops {
		m.clearLoop(l)
	}
	m.mounts = nil
	for pid := range m.foreign {
		_ = os.RemoveAll(filepath.Join(m.f.ProcRoot(), strconv.Itoa(pid)))
	}
	m.foreign = map[int][]kernel.MountInfo{}
	m.ro = map[string]bool{}
	m.holders = map[string]string{}
	m.render()
}

// FSImage returns the head of a block device with the signatures of the
// filesystem types. A type is "" (no signature), erofs, squashfs, ext4,
// ext4-dirty (ext4 that needs recovery), xfs, btrfs, gfs2 (with lock_dlm) or
// gfs2-nolock (gfs2 with lock_nolock).
func FSImage(types ...string) []byte {
	img := make([]byte, kernel.FSProbeBytes)
	for _, t := range types {
		switch t {
		case "":
		case "erofs":
			binary.LittleEndian.PutUint32(img[1024:], 0xE0F5E1E2)
		case "squashfs":
			copy(img, "hsqs")
		case "ext4", "ext4-dirty":
			binary.LittleEndian.PutUint16(img[1080:], 0xEF53)
			if t == "ext4-dirty" {
				binary.LittleEndian.PutUint32(img[1024+0x60:], 0x4|0x2)
			} else {
				binary.LittleEndian.PutUint32(img[1024+0x60:], 0x2)
			}
		case "xfs":
			copy(img, "XFSB")
		case "btrfs":
			copy(img[65600:], "_BHRfS_M")
		case "gfs2", "gfs2-nolock":
			binary.BigEndian.PutUint32(img[65536:], 0x01161970)
			binary.BigEndian.PutUint32(img[65540:], 1)
			proto := "lock_dlm"
			if t == "gfs2-nolock" {
				proto = "lock_nolock"
			}
			copy(img[65536+96:], proto+"\x00")
		default:
			panic("FSImage: unknown type " + t)
		}
	}
	return img
}

// SetImage sets the head of the block device dev, and of the data of its
// memdev, to head, as mkfs leaves it.
func (f *Fake) SetImage(dev string, head []byte) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	if serial, ok := m.devices[dev]; ok {
		m.data[serial] = slices.Clone(head)
	}
	_ = os.WriteFile(dev, head, 0o644)
}

// SetDirty sets whether the filesystem of the block device dev needs
// recovery.
func (f *Fake) SetDirty(dev string, dirty bool) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirty[m.devices[dev]] = dirty
}

// SetBusy makes the unmount of target fail with EBUSY if busy is true.
func (f *Fake) SetBusy(target string, busy bool) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy[target] = busy
}

// SetWriting tells the fake whether a file is open for writing under target.
// If one is, a remount read-only fails with EBUSY.
func (f *Fake) SetWriting(target string, writing bool) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writing[target] = writing
}

// SetMountError makes mounts of source fail with err. A failed FSMount adds
// msg, if it is not "", as the message of the filesystem context.
func (f *Fake) SetMountError(source string, err error, msg string) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mountErr[source] = err
	m.ctxMsgs[source] = msg
}

// SetSuperOpts sets the super options of a new superblock of source.
func (f *Fake) SetSuperOpts(source string, opts ...string) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.superOpts[source] = opts
}

// SetHolder makes holder hold the block device dev. A holder of "" means
// that nothing holds it.
func (f *Fake) SetHolder(dev, holder string) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.holders[dev] = holder
}

// SetReadOnlyError makes BLKROSET on dev fail with err.
func (f *Fake) SetReadOnlyError(dev string, err error) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roErr[dev] = err
}

// SetSyscallErrors sets the errors of the exclusive open of block devices, of
// the detach of loop devices and of syncfs. A nil error means no error.
func (f *Fake) SetSyscallErrors(holder, detach, sync error) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.holderErr, m.detachErr, m.syncErr = holder, detach, sync
}

// SetRemountError makes remounts of target fail with err.
func (f *Fake) SetRemountError(target string, err error) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remountErr[target] = err
}

// SetBind sets the root and the per-mount flags of the next binds. An empty
// root and nil flags mean the root and the flags of the bind's source.
func (f *Fake) SetBind(root string, flags []string) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindRoot, m.bindFlags = root, flags
}

// AddForeign adds a mount of source in the mount namespace of the process
// pid. The mount's superblock is read-only if readOnly is true, else
// read-write.
func (f *Fake) AddForeign(pid int, source, target, fstype string, readOnly bool) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.foreign[pid] = append(m.foreign[pid], kernel.MountInfo{DevNum: m.devNum(source, fstype), Root: "/", Target: target, FSType: fstype, Source: source,
		SuperOpts: []string{map[bool]string{true: "ro", false: "rw"}[readOnly]}, MountFlags: []string{"ro", "nosuid", "nodev"}})
	m.render()
}

// RemoveForeign removes the mounts in the mount namespace of the process
// pid.
func (f *Fake) RemoveForeign(pid int) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	gone := m.foreign[pid]
	delete(m.foreign, pid)
	for _, mi := range gone {
		m.autoclear(mi.Source)
	}
	_ = os.RemoveAll(filepath.Join(f.ProcRoot(), strconv.Itoa(pid)))
	m.render()
}

// CutMount stops the process after a mount at target.
func (f *Fake) CutMount(target string) {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cutAt = filepath.Clean(target)
}

// MountCalls returns the logged mount table calls that begin with prefix,
// such as "mount", "fsmount", "umount", "blkroset" or "loop".
func (f *Fake) MountCalls(prefix string) []string {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// BindCall returns the MountCalls entry for a bind mount of source at
// target.
func BindCall(source, target string) string {
	return fmt.Sprintf(mountCall, source, target, "", unix.MS_BIND, "")
}

// MountTable returns the mounts in the process's mount namespace.
func (f *Fake) MountTable() []kernel.MountInfo {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.mounts)
}

// IsReadOnly returns the read-only flag of a block device.
func (f *Fake) IsReadOnly(dev string) bool {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ro[dev]
}

// Violations returns the recorded violations of the rules of persistent
// devices and of the rules for deleting regions.
func (f *Fake) Violations() []string {
	m := f.mnt
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.violations)
}

// HideProc makes the fake procfs unreadable if hidden is true, or readable
// again if it is false. While it is hidden, the code cannot read the mount
// namespaces and the superblocks.
func (f *Fake) HideProc(hidden bool) {
	if hidden {
		_ = os.Rename(f.ProcRoot(), f.ProcRoot()+".hidden")
	} else {
		_ = os.Rename(f.ProcRoot()+".hidden", f.ProcRoot())
	}
	f.changed()
}
