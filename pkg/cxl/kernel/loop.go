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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// LoopDevice: a loop device /dev/loopN over a block device. It is the
// device of a cached node mount: a read-only, direct-I/O, autoclear loop
// device, which gives one page-cache copy per node.
//
// Identity: the loop device has a name. Its backing is identified by the
// device number of the backing (LOOP_GET_STATUS64 lo_rdevice). The sysfs
// path (loop/backing_file) is not reliable, because it is the path of the
// backing file as the process that set it up saw it, relative to the root
// of a mount that the reader may not see. For example, it is "/pmem1" for
// "/dev/pmem1" after a restart of the driver container.
//
// States: CONFIGURED (held by the fd of ConfigureLoop), MOUNTED (the fd is
// closed, and the mount holds the device) and CLEARED (the kernel clears an
// autoclear loop device at its last close, and Loop.Clear clears it before
// a mount). The loop driver does not hold its backing exclusively, so
// Holder lists the loop devices by backing.
//
// Waits: none. ConfigureLoop retries LOOP_CONFIGURE when another process
// took the free device first.

// LoopDevice is the observation of a loop device with a backing.
type LoopDevice struct {
	// Name is loopN.
	Name string `json:"name"`
	// DevNum is its major:minor.
	DevNum string `json:"devNum"`
	// Backing is its backing file: /dev/<name> of a block device, else
	// the path in sysfs.
	Backing string `json:"backing"`
}

// loopNames returns the names of the loop devices with a backing file. It
// returns an error too if it cannot list them all.
func (k *Kernel) loopNames() ([]string, error) {
	m, err := glob(k.blockDev("loop*", "loop", "backing_file"))
	out := make([]string, 0, len(m))
	for _, p := range m {
		out = append(out, filepath.Base(filepath.Dir(filepath.Dir(p))))
	}
	sortNat(out)
	return out, err
}

// LoopDevices returns the loop devices with a backing file. It is for
// information: a loop device whose backing LoopBackingFile cannot resolve
// gets the path in sysfs.
func (k *Kernel) LoopDevices() []LoopDevice {
	out, err := k.loopDevices()
	if err != nil {
		k.debugf("loop devices: %v", err)
	}
	return out
}

// loopDevices is LoopDevices that also returns the errors of the listing and
// of the backing files.
func (k *Kernel) loopDevices() ([]LoopDevice, error) {
	var out []LoopDevice
	loops, err := k.loopNames()
	errs := []error{err}
	for _, loop := range loops {
		l := LoopDevice{Name: loop}
		if n, err := k.blockDevNum(loop); err == nil {
			l.DevNum = n
		}
		var err error
		if l.Backing, err = k.LoopBackingFile(loop); err != nil {
			errs = append(errs, err)
			l.Backing = k.loopPath(loop)
		}
		out = append(out, l)
	}
	return out, errors.Join(errs...)
}

// loopPath returns the backing file of a loop device as sysfs shows it,
// or "" if it has none.
func (k *Kernel) loopPath(loop string) string {
	b, _ := os.ReadFile(k.blockDev(filepath.Base(loop), "loop", "backing_file"))
	return strings.TrimSpace(string(b))
}

// LoopBackingFile returns the backing file of a loop device (/dev/loopN or
// loopN), or "" if it has none or the loop device is gone. For a block
// device it returns /dev/<name>, found by the device number, whatever mount
// namespace set the loop device up. For a file it returns the path in
// sysfs.
//
// It returns an error if it cannot get the device number of the backing,
// because the path in sysfs may name a block device in the mount namespace
// of the process that set the loop device up, for example "/pmem1" for
// "/dev/pmem1". That happens if the node of the loop device is not in this
// mount namespace or cannot be opened, or if the ioctl fails. A guard such
// as Holder or Superblocks must not take the loop device as not being over
// a device then. A loop device that is gone is no error: LOOP_GET_STATUS64
// says ENXIO, and a node that is missing while sysfs has no backing file
// either is not an unknown, so the guards skip it.
func (k *Kernel) LoopBackingFile(loop string) (string, error) {
	b, err := os.ReadFile(k.blockDev(filepath.Base(loop), "loop", "backing_file"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(string(b))
	dev, err := k.loopBackingDevice(loop)
	switch {
	case errors.Is(err, unix.ENXIO) || (errors.Is(err, fs.ErrNotExist) && k.loopCleared(loop)):
		return "", nil // the loop device is gone
	case errors.Is(err, fs.ErrNotExist):
		// The node is not in this mount namespace, or the block device of
		// the backing is gone. The error does not wrap ErrNotExist, so
		// that it is not taken for a loop device that went away.
		return "", fmt.Errorf("the block device of the backing file %s of %s: %v", path, loop, err)
	case err != nil:
		return "", fmt.Errorf("the block device of the backing file %s of %s: %w", path, loop, err)
	case dev != "":
		return dev, nil
	}
	return path, nil
}

// loopCleared tells whether sysfs has no backing file of the loop device. It
// is false if it cannot read the attribute.
func (k *Kernel) loopCleared(loop string) bool {
	v, err := readTrim(k.blockDev(filepath.Base(loop), "loop", "backing_file"))
	return isGone(err) || err == nil && v == ""
}

// loopBackingDevice returns /dev/<name> of the block device that backs a
// loop device, or "" if the backing file is not a block device. It gets
// the device number of the backing file (Sys.LoopRdevice) and the name from
// sysfs (/sys/dev/block/<major>:<minor>/uevent DEVNAME).
func (k *Kernel) loopBackingDevice(loop string) (string, error) {
	rdev, err := k.sys().LoopRdevice(filepath.Join(k.devRoot(), filepath.Base(loop)))
	if err != nil {
		return "", err
	}
	if rdev == 0 {
		return "", nil
	}
	major, minor := unix.Major(rdev), unix.Minor(rdev)
	uevent := filepath.Join(k.sysRoot(), "dev", "block", fmt.Sprintf("%d:%d", major, minor), "uevent")
	data, err := os.ReadFile(uevent)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if name, ok := strings.CutPrefix(line, "DEVNAME="); ok && name != "" {
			return filepath.Join(k.devRoot(), name), nil
		}
	}
	return "", fmt.Errorf("no DEVNAME in %s", uevent)
}

// DevPath returns backing under /dev if it is relative to the root of a
// devtmpfs mount that the reader does not see. Such a path has one
// component, for example "/pmem1". Else it returns backing unchanged.
func DevPath(backing string) string {
	if filepath.Dir(backing) == "/" && backing != "/" {
		return "/dev" + backing
	}
	return backing
}

// SameDevice tells whether backing, the path of a loop device's backing
// file as the process that set it up saw it, is the device node dev.
func SameDevice(backing, dev string) bool {
	backing = DevPath(backing)
	return backing == dev || (filepath.Dir(backing) == "/dev" && filepath.Base(backing) == filepath.Base(dev))
}

// ConfigureLoop returns a new direct-I/O, autoclear loop device over the
// file or block device backing (see Sys.ConfigureLoop).
func (k *Kernel) ConfigureLoop(backing string, writable bool) (Loop, error) {
	return k.sys().ConfigureLoop(backing, writable)
}
