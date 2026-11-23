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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// foreignImage returns a fake with two loop devices over the same image, and
// a mount of the first one in the mount namespace of another process. That
// mount is the only holder of the superblock of loop1 after the local mount
// of it is gone, as a container's bind mount is.
func foreignImage(t *testing.T, fstype string, foreignRO bool) (*Fake, string) {
	t.Helper()
	f := New(t)
	f.mnt.loops = map[string]string{"/dev/loop1": "/img", "/dev/loop2": "/img"}
	f.AddForeign(300, "/dev/loop1", "/run/cxl/fs/x", fstype, foreignRO)
	return f, t.TempDir()
}

// violations returns the recorded violations that contain text.
func violations(f *Fake, text string) []string {
	var out []string
	for _, v := range f.Violations() {
		if strings.Contains(v, text) {
			out = append(out, v)
		}
	}
	return out
}

// TestFSMountForeignSuperblock checks that mounting an image through another
// device finds the superblock that only another mount namespace holds. The
// kernel keeps a superblock while any mount of any namespace uses it, so XFS
// refuses the duplicate UUID and a second writable cache of the image breaks
// the rules.
func TestFSMountForeignSuperblock(t *testing.T) {
	f, dir := foreignImage(t, "xfs", false)
	target := filepath.Join(dir, "a")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	err := f.Kernel().FSMount("/dev/loop2", target, "xfs", true, nil)
	if !errors.Is(err, syscall.EINVAL) || !strings.Contains(err.Error(), "duplicate UUID") {
		t.Fatalf("xfs mount next to a foreign superblock of the image: %v", err)
	}
	if err := f.Kernel().FSMount("/dev/loop2", target, "xfs", true, []string{"nouuid"}); err != nil {
		t.Fatal(err)
	}
	if v := violations(f, "second superblock"); len(v) != 1 {
		t.Fatalf("violations %q, want one second superblock", f.Violations())
	}
}

// TestRemountForeignSuperblock checks that a remount read-write finds the
// superblock of the same image that only another mount namespace holds.
func TestRemountForeignSuperblock(t *testing.T) {
	f, dir := foreignImage(t, "ext4", true)
	target := filepath.Join(dir, "a")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Kernel().FSMount("/dev/loop2", target, "ext4", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Kernel().Remount(target, true); err != nil {
		t.Fatal(err)
	}
	if v := violations(f, "made read-write next to"); len(v) != 1 {
		t.Fatalf("violations %q, want one for the remount", f.Violations())
	}
}
