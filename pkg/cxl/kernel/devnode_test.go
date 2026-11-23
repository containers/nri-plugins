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

package kernel_test

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// TestOpenBlockDevice checks that OpenDevice opens a block device read-write
// and read-only, waits for a node that appears later, and fails at once with
// any other error. The clock of the test runs only while OpenDevice sleeps.
func TestOpenBlockDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := &kernel.Kernel{}
		ctx := context.Background()
		dir := t.TempDir()
		dev := filepath.Join(dir, "pmem0")
		noErr(t, os.WriteFile(dev, []byte("BLK"), 0o600))
		for _, readOnly := range []bool{false, true} {
			f, err := k.OpenDevice(ctx, dev, readOnly)
			noErr(t, err)
			_, werr := f.Write([]byte("x"))
			_ = f.Close()
			if (werr == nil) == readOnly {
				t.Fatalf("read-only %v: write error %v", readOnly, werr)
			}
		}
		late := filepath.Join(dir, "pmem1")
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = os.WriteFile(late, []byte("BLK"), 0o600)
		}()
		f, err := k.OpenDevice(ctx, late, true)
		noErr(t, err)
		_ = f.Close()
		start := time.Now()
		if _, err := k.OpenDevice(ctx, filepath.Join(dev, "x"), true); err == nil || time.Since(start) > 0 {
			t.Fatalf("open below a file: %v after %v", err, time.Since(start))
		}
	})
}

// TestOpenDeviceContext checks that the error of a wait for a device node
// that the context ends has both the context error and the error of the last
// open.
func TestOpenDeviceContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := &kernel.Kernel{}
		ctx := ctxTimeout(t, time.Second)
		_, err := k.OpenDevice(ctx, filepath.Join(t.TempDir(), "pmem0"), true)
		wantErr(t, err, context.DeadlineExceeded, "pmem0")
		wantErr(t, err, fs.ErrNotExist, "pmem0")
	})
}

// failingDax is a Sys whose OpenDax fails.
type failingDax struct{ kernel.Sys }

func (failingDax) OpenDax(int, int, bool) (*os.File, error) { return nil, fs.ErrPermission }

// TestOpenDaxPrivateNode checks that the error of a failed private node has
// the cause of that failure too.
func TestOpenDaxPrivateNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sys := t.TempDir()
		k := &kernel.Kernel{SysRoot: sys, Sys: failingDax{}}
		numbers := filepath.Join(sys, "bus", "dax", "devices", "dax0.0", "dev")
		noErr(t, os.MkdirAll(filepath.Dir(numbers), 0o755))
		noErr(t, os.WriteFile(numbers, []byte("1:3\n"), 0o644))
		_, err := k.OpenDevice(context.Background(), filepath.Join(t.TempDir(), "dax0.0"), true)
		wantErr(t, err, fs.ErrPermission, "private node 1:3")
		wantErr(t, err, fs.ErrNotExist, "private node 1:3")
	})
}

// countingDax records the numbers that OpenDax gets.
type countingDax struct {
	kernel.Sys
	opened *[]string
}

func (c countingDax) OpenDax(major, minor int, _ bool) (*os.File, error) {
	*c.opened = append(*c.opened, fmt.Sprintf("%d:%d", major, minor))
	return os.Open(os.DevNull)
}

// TestOpenDaxNumbersChange checks that OpenDevice opens the private node with
// the numbers that the dax device has then. The old numbers may belong to
// another dax device after the device was removed during the wait.
func TestOpenDaxNumbersChange(t *testing.T) {
	for _, removed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var opened []string
			sys := t.TempDir()
			k := &kernel.Kernel{SysRoot: sys, Sys: countingDax{opened: &opened}}
			numbers := filepath.Join(sys, "bus", "dax", "devices", "dax0.0", "dev")
			noErr(t, os.MkdirAll(filepath.Dir(numbers), 0o755))
			noErr(t, os.WriteFile(numbers, []byte("252:0\n"), 0o644))
			time.AfterFunc(time.Second, func() {
				if removed {
					_ = os.RemoveAll(filepath.Dir(numbers))
					return
				}
				// A rename, because a read of sysfs never finds half a file.
				_ = os.WriteFile(numbers+".new", []byte("252:7\n"), 0o644)
				_ = os.Rename(numbers+".new", numbers)
			})
			f, err := k.OpenDevice(context.Background(), filepath.Join(t.TempDir(), "dax0.0"), true)
			if removed {
				wantErr(t, err, fs.ErrNotExist, "dax0.0")
				if len(opened) > 0 {
					t.Errorf("opened %v of a removed dax device", opened)
				}
				return
			}
			noErr(t, err)
			_ = f.Close()
			if !slices.Equal(opened, []string{"252:7"}) {
				t.Errorf("opened %v, want the new numbers 252:7", opened)
			}
		})
	}
}

// TestOpenDaxDevice checks that OpenDevice opens a dax device only through a
// node that is the character device with the device numbers from sysfs. It
// also checks that it fails at once for a dax device that sysfs does not
// have, whatever node the path has. The clock of the test runs only while
// OpenDevice sleeps.
func TestOpenDaxDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		sys := t.TempDir()
		k := &kernel.Kernel{SysRoot: sys}
		dir := t.TempDir()
		dax := filepath.Join(dir, "dax0.0")
		// /dev/null is the character device 1:3.
		noErr(t, os.Symlink("/dev/null", dax))
		start := time.Now()
		if f, err := k.OpenDevice(ctx, dax, true); err == nil || time.Since(start) > 0 {
			_ = f.Close()
			t.Fatalf("open of a dax device that sysfs does not have: %v after %v", err, time.Since(start))
		}
		numbers := filepath.Join(sys, "bus", "dax", "devices", "dax0.0", "dev")
		noErr(t, os.MkdirAll(filepath.Dir(numbers), 0o755))
		noErr(t, os.WriteFile(numbers, []byte("1:3\n"), 0o644))
		f, err := k.OpenDevice(ctx, dax, true)
		noErr(t, err)
		_ = f.Close()
	})
}
