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
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The functions below read sysfs attributes. The units differ per
// attribute: hex with 0x (memdev ram/size, region size and resource), hex
// without 0x (block_size_bytes), decimal (dax device size, available_size),
// 512-byte sectors (block device size) and kB (node meminfo).

// readTrim returns the content of a file without leading and trailing
// white space.
func readTrim(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// readFlag returns whether a boolean sysfs attribute is set. It is not set
// if the file does not exist, because the kernel does not have it or the
// object is gone. Any other read error is returned.
func readFlag(path string) (bool, error) {
	v, err := readTrim(path)
	if isGone(err) {
		return false, nil
	}
	return err == nil && v != "0", err
}

// ParseHex returns the hex number in s, with or without 0x.
func ParseHex(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X"), 16, 64)
}

// readUint returns the number in a sysfs attribute, decimal or 0x hex.
func readUint(path string) (uint64, error) {
	s, err := readTrim(path)
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q in %s: %w", s, path, err)
	}
	return v, nil
}

// readCount returns the count in a sysfs attribute, a decimal integer that
// is not negative.
func readCount(path string) (int, error) {
	s, err := readTrim(path)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(s)
	if err == nil && n < 0 {
		err = errors.New("a negative count")
	}
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q in %s: %w", s, path, err)
	}
	return n, nil
}

// readInt returns the decimal number in a sysfs attribute.
func readInt(path string) (int, error) {
	s, err := readTrim(path)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("cannot parse %q in %s: %w", s, path, err)
	}
	return n, nil
}

// parseDevNumbers returns the device numbers in "major:minor".
func parseDevNumbers(name, v string) (major, minor int, err error) {
	ma, mi, ok := strings.Cut(v, ":")
	if ok {
		major, err = strconv.Atoi(ma)
		if err == nil {
			minor, err = strconv.Atoi(mi)
		}
	}
	if !ok || err != nil {
		return 0, 0, fmt.Errorf("%s: cannot parse device numbers %q", name, v)
	}
	return major, minor, nil
}

var trailingNum = regexp.MustCompile(`^(.*?)(\d+)$`)

// NatCompare compares names in natural order. It compares names with the
// same prefix by their trailing numbers (region2 before region10) and other
// names lexically.
func NatCompare(a, b string) int {
	ma, mb := trailingNum.FindStringSubmatch(a), trailingNum.FindStringSubmatch(b)
	if ma != nil && mb != nil && ma[1] == mb[1] {
		na, _ := strconv.Atoi(ma[2])
		nb, _ := strconv.Atoi(mb[2])
		if c := cmp.Compare(na, nb); c != 0 {
			return c
		}
	}
	return strings.Compare(a, b)
}

// sortNat sorts names in natural order.
func sortNat(names []string) {
	slices.SortFunc(names, NatCompare)
}

// driverBound tells whether a device directory has a bound driver. It
// returns an error if it cannot tell.
func driverBound(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, "driver"))
	if isGone(err) {
		return false, nil
	}
	return err == nil, err
}

// noDriver returns "" if a device directory has a bound driver. Else it
// returns why it has none, or why it cannot tell.
func noDriver(dir string) string {
	link := filepath.Join(dir, "driver")
	bound, err := driverBound(dir)
	switch {
	case err != nil:
		return fmt.Sprintf("cannot read %s: %v", link, err)
	case !bound:
		return "no " + link
	}
	return ""
}

// driverOf returns the driver bound to a device directory, "" if none. It
// returns an error if it cannot tell.
func driverOf(dir string) (string, error) {
	t, err := os.Readlink(filepath.Join(dir, "driver"))
	if isGone(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return filepath.Base(t), nil
}

// exists tells whether a path exists, following symlinks. A path that it
// cannot look up exists, because only a missing one is known to be gone.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !isGone(err)
}

func (k *Kernel) cxlDev(p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "bus", "cxl", "devices"}, p...)...)
}

func (k *Kernel) daxDev(dax string, p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "bus", "dax", "devices", dax}, p...)...)
}

func (k *Kernel) daxDriver(driver string, p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "bus", "dax", "drivers", driver}, p...)...)
}

func (k *Kernel) ndDev(p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "bus", "nd", "devices"}, p...)...)
}

// blockDev returns the path of a block device in sysfs
// (/sys/class/block/<name>), or of a file p in it.
func (k *Kernel) blockDev(name string, p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "class", "block", name}, p...)...)
}

func (k *Kernel) block(n int, p ...string) string {
	return filepath.Join(append([]string{k.sysRoot(), "devices", "system", "memory", "memory" + strconv.Itoa(n)}, p...)...)
}

// glob returns the paths that match pattern, as filepath.Glob does. Unlike
// filepath.Glob, it returns an error if it cannot list a directory or look up
// a path, because then a match may be missing. A directory or a path that
// does not exist matches nothing and is no error. The error comes with the
// matches that glob found.
func glob(pattern string) ([]string, error) {
	const meta = `*?[`
	none := func(err error) bool { return isGone(err) || errors.Is(err, unix.ENOTDIR) }
	dir, name := filepath.Split(pattern)
	dir = filepath.Clean(dir)
	dirs, errs := []string{dir}, []error(nil)
	if strings.ContainsAny(dir, meta) {
		var err error
		dirs, err = glob(dir)
		errs = append(errs, err)
	}
	var out []string
	for _, d := range dirs {
		if !strings.ContainsAny(name, meta) {
			path := filepath.Join(d, name)
			switch _, err := os.Lstat(path); {
			case err == nil:
				out = append(out, path)
			case !none(err):
				errs = append(errs, err)
			}
			continue
		}
		entries, err := os.ReadDir(d)
		if err != nil && !none(err) {
			errs = append(errs, err)
		}
		for _, e := range entries {
			if ok, _ := filepath.Match(name, e.Name()); ok {
				out = append(out, filepath.Join(d, e.Name()))
			}
		}
	}
	return out, errors.Join(errs...)
}

// listCXL returns the names of the CXL devices that match pattern, in
// natural order. It returns an error too if it cannot list them all.
func (k *Kernel) listCXL(pattern string) ([]string, error) {
	m, err := glob(k.cxlDev(pattern))
	out := make([]string, 0, len(m))
	for _, p := range m {
		out = append(out, filepath.Base(p))
	}
	sortNat(out)
	return out, err
}
