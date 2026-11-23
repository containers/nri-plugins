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
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// deviceNodeWait is how long OpenDevice waits for a device node.
const deviceNodeWait = 5 * time.Second

// deviceNodePoll is the time between two open attempts of OpenDevice.
const deviceNodePoll = 100 * time.Millisecond

// OpenDevice opens the device node path of a dax device (daxX.Y) or of a
// block device, read-only or read-write.
//
// udev creates the node after the driver binds the device. The node of an
// earlier dax device with the same name may still have the old numbers.
// OpenDevice therefore retries for up to 5 s while the node is missing
// (ENOENT, ENXIO) or, for a dax device, while the opened node is not the
// char device with the numbers in sysfs. After that it opens a dax device
// through a private node (Sys.OpenDax). It reads the numbers again before
// every attempt, because the kernel gives those of a removed dax device to
// another one. A dax device that sysfs does not have is an error, because
// then no node can be identified as its own. If
// the context ends the retries, the error has both the context error and the
// error of the last open.
func (k *Kernel) OpenDevice(ctx context.Context, path string, readOnly bool) (*os.File, error) {
	name := filepath.Base(path)
	dax := strings.HasPrefix(name, "dax")
	var major, minor int
	deadline := time.Now().Add(deviceNodeWait)
	for {
		if dax {
			var err error
			if major, minor, err = k.DaxDevNumbers(name); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		f, err := openDeviceNode(path, readOnly, major, minor, dax)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, errOtherNode) && !nodeNotYet(err) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return k.openPrivateDax(path, readOnly, major, minor, err)
		}
		if serr := sleep(ctx, deviceNodePoll); serr != nil {
			return nil, fmt.Errorf("%w: %w", serr, err)
		}
	}
}

// openPrivateDax opens the char device major:minor of the dax device at
// path through a private node. It fails with lastErr, the error that ended
// the wait for the node, if path is a block device.
func (k *Kernel) openPrivateDax(path string, readOnly bool, major, minor int, lastErr error) (*os.File, error) {
	if !strings.HasPrefix(filepath.Base(path), "dax") {
		return nil, lastErr
	}
	f, err := k.sys().OpenDax(major, minor, readOnly)
	if err != nil {
		return nil, fmt.Errorf("%w; opening private node %d:%d: %w", lastErr, major, minor, err)
	}
	k.logf("%s was not usable within %v (%v), opened %d:%d through a private node", path, deviceNodeWait, lastErr, major, minor)
	return f, nil
}

// errOtherNode is the error for a dax device node that is not yet the char
// device of the dax device.
var errOtherNode = errors.New("not the char device")

// nodeNotYet tells whether an open failed with ENOENT or ENXIO, which means
// that the device node does not exist yet.
func nodeNotYet(err error) bool {
	return errors.Is(err, unix.ENXIO) || errors.Is(err, unix.ENOENT)
}

// openDeviceNode opens the device node path. If check is set, the node must
// be the char device major:minor. The check is on the opened file, because
// udev may replace the node between a check of the path and the open.
func openDeviceNode(path string, readOnly bool, major, minor int, check bool) (*os.File, error) {
	flag := os.O_RDWR
	if readOnly {
		flag = os.O_RDONLY
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil || !check {
		return f, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	rdev := uint64(st.Rdev)
	if st.Mode&unix.S_IFMT != unix.S_IFCHR || int(unix.Major(rdev)) != major || int(unix.Minor(rdev)) != minor {
		_ = f.Close()
		return nil, fmt.Errorf("%s is %w %d:%d yet", path, errOtherNode, major, minor)
	}
	return f, nil
}
