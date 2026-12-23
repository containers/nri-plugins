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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// lsaSize is the size of the label storage area file of a persistent
// device.
const lsaSize = 256 << 10

// lsaPath returns the label storage area file of a persistent device whose
// data file is dataPath: the extension of dataPath replaced by ".lsa", or
// ".lsa" appended if dataPath has no extension.
func lsaPath(dataPath string) string {
	return strings.TrimSuffix(dataPath, filepath.Ext(dataPath)) + ".lsa"
}

// ensureBackingFile creates the backing file (and its directory) if it is
// missing, and extends it (sparse) if it is smaller than size. An existing
// larger file is left as is: qemu maps only size bytes of it. Only the user
// of the server can access what it creates, because the file has the memory
// of a VM. An existing file or directory keeps its mode.
func ensureBackingFile(path string, size int64) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("backing file %s is not a regular file", path)
	}
	if st.Size() < size {
		if err := f.Truncate(size); err != nil {
			return err
		}
	}
	return nil
}

// ensureFiles creates the backing files of a device if they are missing:
// the data file of size bytes and, if lsa is not "", the label storage
// area file.
func ensureFiles(path, lsa string, size int64) error {
	if err := ensureBackingFile(path, size); err != nil {
		return err
	}
	if lsa != "" {
		return ensureBackingFile(lsa, lsaSize)
	}
	return nil
}

// removeBackingFile removes a backing file. A missing file is not an error.
func removeBackingFile(path string) error {
	err := os.Remove(path)
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}

// missingFiles returns the paths that do not exist according to stat. With
// os.Stat, these include a symbolic link whose target is missing. With
// os.Lstat, they do not. It skips "".
func missingFiles(stat func(string) (fs.FileInfo, error), paths ...string) []string {
	var out []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, err := stat(p); errors.Is(err, fs.ErrNotExist) {
			out = append(out, p)
		}
	}
	return out
}

// removeDeviceFiles removes backing files of a device, such as the data
// file and the label storage area file. It skips "".
func removeDeviceFiles(name string, logf func(string, ...any), files ...string) {
	for _, f := range files {
		if f == "" {
			continue
		}
		if err := removeBackingFile(f); err != nil {
			logf("device %s: cannot remove %s: %v", name, f, err)
		}
	}
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validName returns an error unless name is a DNS label, the name of a
// pool device in the ResourceSlices of the controller: lowercase letters,
// digits and '-'. A name must not look like a serial (0x... or decimal),
// because the guest commands of fake-cxl-pool-client read such an argument
// as a serial. The local devices of the hosts have names of their own
// (localDeviceName), never published.
func validName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: use lowercase letters, digits and '-', at most 63 characters", name)
	}
	if strings.HasPrefix(name, "0x") || strings.Trim(name, "0123456789") == "" {
		return fmt.Errorf("invalid name %q: a name that starts with 0x or has only digits looks like a serial", name)
	}
	return nil
}
