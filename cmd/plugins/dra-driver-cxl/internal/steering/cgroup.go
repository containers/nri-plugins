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

package steering

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// memoryCurrent returns the memory.current value of the cgroup in bytes.
func memoryCurrent(cgroupPath string) (int64, error) {
	return readInt64(filepath.Join(cgroupPath, "memory.current"))
}

// numaUsage returns the sum of the given memory.numa_stat categories
// in bytes per NUMA node.
//
// Parameters:
//   - cgroupPath: cgroup directory.
//   - categories: memory.numa_stat row names, for example "anon" and "shmem".
func numaUsage(cgroupPath string, categories ...string) (NodeMem, error) {
	path := filepath.Join(cgroupPath, "memory.numa_stat")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	usage, err := parseNumaStat(f, categories)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return usage, nil
}

// procs returns the process IDs listed in cgroup.procs of the cgroup and
// of the cgroups below it, sorted and each ID once. A cgroup below it that
// goes away meanwhile is left out, and so is a threaded cgroup below it.
func procs(cgroupPath string) ([]int, error) {
	var pids []int
	err := filepath.WalkDir(cgroupPath, func(dir string, d fs.DirEntry, err error) error {
		switch {
		case err != nil && dir != cgroupPath && gone(err):
			return fs.SkipDir
		case err != nil:
			return err
		case !d.IsDir():
			return nil
		}
		ids, err := readProcs(filepath.Join(dir, "cgroup.procs"))
		if dir != cgroupPath && gone(err) {
			// The open fails with ENOENT when the cgroup is removed before
			// it, and the read fails with ENODEV when the cgroup is removed
			// after it.
			return fs.SkipDir
		}
		if dir != cgroupPath && errors.Is(err, unix.EOPNOTSUPP) {
			// The read fails with EOPNOTSUPP in a threaded cgroup. A
			// cgroup below a threaded cgroup is threaded, too, or it
			// cannot hold processes (its type is "domain invalid"). The
			// cgroup.procs of the threaded domain, which the walk has
			// read, lists the processes of all of them.
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		pids = append(pids, ids...)
		return nil
	})
	// The kernel can list a process twice in one cgroup.procs, and the walk
	// lists a process twice that moves to a cgroup that it reads later.
	return slices.Compact(slices.Sorted(slices.Values(pids))), err
}

// readProcs returns the process IDs in the cgroup.procs file at path. Tests
// replace it to remove a cgroup during the read.
var readProcs = func(path string) ([]int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	ids, err := parseInts(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return ids, nil
}

// processStart returns the start time of a process, in clock ticks after
// the boot (field 22 of /proc/<pid>/stat). A process is known by its ID
// and its start time together, because the system reuses an ID once its
// process has exited. A process whose start time cannot be read has the
// start time 0.
var processStart = func(pid int) uint64 {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	return parseStartTime(string(data))
}

// parseStartTime returns the start time in the content of a stat file of
// a process, 0 if it has none. The name of the process, in parentheses, may
// contain spaces and parentheses itself, so the fields are counted after
// the last parenthesis. The first of them is field 3, the state.
func parseStartTime(stat string) uint64 {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0
	}
	fields := strings.Fields(stat[end+1:])
	const startField = 22 - 3
	if len(fields) <= startField {
		return 0
	}
	start, err := strconv.ParseUint(fields[startField], 10, 64)
	if err != nil {
		return 0
	}
	return start
}

// readTrim returns the content of the file without the surrounding white
// space.
func readTrim(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// readInt64 returns the integer in the file.
func readInt64(path string) (int64, error) {
	s, err := readTrim(path)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return value, nil
}

// parseNumaStat returns the sum of the values of the given categories
// per node. Rows have the format "<category> N<node>=<bytes> ...".
func parseNumaStat(r io.Reader, categories []string) (NodeMem, error) {
	wanted := make(map[string]bool, len(categories))
	for _, category := range categories {
		wanted[category] = true
	}
	usage := NodeMem{}
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 || !wanted[fields[0]] {
			continue
		}
		for _, field := range fields[1:] {
			nodeStr, valueStr, found := strings.Cut(field, "=")
			if !found || !strings.HasPrefix(nodeStr, "N") {
				return nil, fmt.Errorf("invalid node entry %q", field)
			}
			node, err := strconv.Atoi(nodeStr[1:])
			if err != nil {
				return nil, fmt.Errorf("invalid node entry %q: %w", field, err)
			}
			value, err := strconv.ParseInt(valueStr, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid node entry %q: %w", field, err)
			}
			usage[node] += value
		}
	}
	return usage, scanner.Err()
}

// parseMemoryEvents returns the memory.events counters by name. Rows
// have the format "<name> <count>".
func parseMemoryEvents(r io.Reader) (map[string]int64, error) {
	events := make(map[string]int64)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			continue
		}
		count, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid counter %q: %w", scanner.Text(), err)
		}
		events[fields[0]] = count
	}
	return events, scanner.Err()
}

// parseInts returns the integers listed one per line.
func parseInts(r io.Reader) ([]int, error) {
	var values []int
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		value, err := strconv.Atoi(line)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, scanner.Err()
}

// writeCgroupFile writes data to the cgroup file at path. The kernel makes
// the files of a cgroup with the cgroup, so the write never creates one: a
// cgroup that is gone gives an error that wraps fs.ErrNotExist.
func writeCgroupFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
