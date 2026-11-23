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
	"regexp"
	"strconv"
	"strings"

	"github.com/containers/nri-plugins/pkg/cxl/fsm"
)

// Memdev: a CXL memory device memN (/sys/bus/cxl/devices/memN).
//
// Identity: the PCIe serial number. The name memN changes with the probe
// order and with hot-plug, so every call resolves it from the serial.
//
// Facts: the RAM and persistent capacity, the NUMA node of the near CPUs,
// the ports from the CXL root to the endpoint, and the device numbers.
//
// States (MemdevState): ABSENT (no memN has the serial), UNBOUND (no
// driver, because the probe is running, cxl disable-memdev ran, or the
// probe was refused), BOUND (cxl_mem is bound, and there is no endpoint
// port yet) and READY (bound, with its endpoint port, so regions can be
// created). MemdevTransitions lists the transitions.
//
// Invariants: a READY memdev has exactly one endpoint, and the uport of the
// endpoint is the memdev.
//
// Waits: WaitMemdev polls until the memdev reaches a state.

// MemdevState is the state of a memdev.
type MemdevState int

const (
	// MemdevAbsent: no memdev has the serial.
	MemdevAbsent MemdevState = iota
	// MemdevUnbound: the memdev has no driver.
	MemdevUnbound
	// MemdevBound: cxl_mem is bound, the endpoint port is missing.
	MemdevBound
	// MemdevReady: cxl_mem is bound and the endpoint port exists.
	MemdevReady
)

var memdevStateNames = []string{"ABSENT", "UNBOUND", "BOUND", "READY"}

func (s MemdevState) String() string { return stateText(memdevStateNames, int(s)) }

// MarshalText returns the name of the state.
func (s MemdevState) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// MemdevTransitions lists the state changes of a memdev.
var MemdevTransitions = fsm.Table[MemdevState]{
	Object:   "MemdevInfo",
	Field:    "State",
	Observed: true,
	States:   fsm.List(MemdevAbsent, MemdevUnbound, MemdevBound, MemdevReady),
	Rows: []fsm.Transition[MemdevState]{
		{From: fsm.List(MemdevAbsent), To: MemdevUnbound, When: "hot-add (the pool attaches the device), boot",
			Effects: "the probe of cxl_mem starts"},
		{From: fsm.List(MemdevAbsent), To: MemdevBound, When: "hot-add, observed after the probe bound cxl_mem"},
		{From: fsm.List(MemdevAbsent), To: MemdevReady, When: "hot-add, observed after the probe finished"},
		{From: fsm.List(MemdevUnbound), To: MemdevBound, When: "observed during the probe of cxl_mem (EnableMemdev, hot-add)",
			Effects: "the probe adds the endpoint port (add_dev() fails until then)"},
		{From: fsm.List(MemdevUnbound), To: MemdevReady, When: "EnableMemdev, observed after the probe finished"},
		{From: fsm.List(MemdevBound), To: MemdevReady, When: "the endpoint port added", Effects: "regions can be created"},
		{From: fsm.List(MemdevBound), To: MemdevUnbound, When: "DisableMemdev"},
		{From: fsm.List(MemdevReady), To: MemdevUnbound, When: "DisableMemdev",
			Guard: "no committed decoder of its endpoint", Effects: "the endpoint port goes"},
		{From: fsm.List(MemdevUnbound), To: MemdevAbsent, When: "hot-remove (the pool detaches the device)"},
		{From: fsm.List(MemdevBound), To: MemdevAbsent, When: "hot-remove"},
		{From: fsm.List(MemdevReady), To: MemdevAbsent, When: "hot-remove",
			Effects: "its regions become hollow"},
	},
}

// MemdevInfo is the observation of a memdev.
type MemdevInfo struct {
	// Name is memN, or "" if the memdev is absent.
	Name   string      `json:"name,omitempty"`
	Serial uint64      `json:"serial"`
	State  MemdevState `json:"state"`
	// RamSize and PmemSize are the volatile and the persistent capacity
	// in bytes.
	RamSize  uint64 `json:"ramSize,omitempty"`
	PmemSize uint64 `json:"pmemSize,omitempty"`
	// NUMAAffinity is the NUMA node of the CPUs near the memdev, -1 if not
	// known.
	NUMAAffinity int `json:"numaAffinity"`
	// Major and Minor are the numbers of its character device.
	Major int `json:"major,omitempty"`
	Minor int `json:"minor,omitempty"`
	// Endpoint is its endpoint port (endpointN), or "" if the state is not
	// READY.
	Endpoint string `json:"endpoint,omitempty"`
	// Ports are the ports of its decoder path from the CXL root: portN
	// (host bridge, switches), and its endpoint port last.
	Ports []string `json:"ports,omitempty"`
	// Regions are the regions with a target decoder of its endpoint.
	Regions []string `json:"regions,omitempty"`
}

// memdevNames returns the names of the memdevs (memN) in natural order.
func (k *Kernel) memdevNames() ([]string, error) {
	return k.listCXL("mem*")
}

// memdevSerial returns the serial of the memdev.
func (k *Kernel) memdevSerial(name string) (uint64, error) {
	s, err := readTrim(k.cxlDev(name, "serial"))
	if err != nil {
		return 0, err
	}
	return ParseHex(s)
}

// FindMemdev returns the name memN of the memdev with the serial. It
// returns an error of kind ErrNotFound if there is none. If it finds none
// and it cannot list the memdevs or read the serial of one, it returns
// another error, because the memdev may be there. The serial 0 finds no
// memdev, because a memdev without a device serial number cannot be told
// from another one.
func (k *Kernel) FindMemdev(serial uint64) (string, error) {
	if serial == 0 {
		return "", errorf(ErrNotFound, "no memdev with the serial 0x0: a memdev without a device serial number is not used")
	}
	names, err := k.memdevNames()
	errs := []error{err}
	for _, name := range names {
		v, err := k.memdevSerial(name)
		if err == nil && v == serial {
			return name, nil
		}
		if err != nil && !isGone(err) {
			errs = append(errs, fmt.Errorf("%s: serial: %w", name, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", fmt.Errorf("cannot tell whether a memdev has the serial 0x%x: %w", serial, err)
	}
	return "", errorf(ErrNotFound, "no memdev with the serial 0x%x", serial)
}

// Memdev returns the observation of the memdev with the serial, in state
// MemdevAbsent if there is none or if it cannot read it.
func (k *Kernel) Memdev(serial uint64) MemdevInfo {
	m, _ := k.memdevOf(serial)
	return m
}

// memdevOf is Memdev that also returns the error that makes the memdev
// MemdevAbsent, of kind ErrNotFound if there is none.
func (k *Kernel) memdevOf(serial uint64) (MemdevInfo, error) {
	absent := MemdevInfo{Serial: serial, State: MemdevAbsent, NUMAAffinity: -1}
	name, err := k.FindMemdev(serial)
	if err != nil {
		return absent, err
	}
	endpoints, err := k.endpoints()
	k.factErr(err)
	m, err := k.memdev(name, endpoints)
	if err != nil {
		return absent, err
	}
	return m, nil
}

// memdev returns the observation of the memdev name. The map endpoints
// maps memdev names to their endpoints.
func (k *Kernel) memdev(name string, endpoints map[string]string) (MemdevInfo, error) {
	serial, err := k.memdevSerial(name)
	if err != nil {
		return MemdevInfo{}, fmt.Errorf("%s: serial: %w", name, err)
	}
	m := MemdevInfo{Name: name, Serial: serial, State: MemdevUnbound, NUMAAffinity: -1}
	numa, err := readTrim(k.cxlDev(name, "numa_node"))
	if err == nil {
		m.NUMAAffinity, err = strconv.Atoi(numa)
	}
	if err != nil {
		m.NUMAAffinity = -1
	}
	k.factErr(err)
	var ramErr, pmemErr error
	m.RamSize, ramErr = readUint(k.cxlDev(name, "ram", "size"))
	m.PmemSize, pmemErr = readUint(k.cxlDev(name, "pmem", "size"))
	dev, err := readTrim(k.cxlDev(name, "dev"))
	if err == nil {
		m.Major, m.Minor, err = parseDevNumbers(name, dev)
	}
	k.factErr(errors.Join(ramErr, pmemErr, err))
	bound, err := driverBound(k.cxlDev(name))
	if err != nil {
		return MemdevInfo{}, fmt.Errorf("%s: driver: %w", name, err)
	}
	if !bound {
		return m, nil
	}
	m.State = MemdevBound
	if ep := endpoints[name]; ep != "" {
		m.State = MemdevReady
		m.Endpoint = ep
		dirs, err := k.endpointPorts(ep)
		k.factErr(err)
		for _, dir := range dirs {
			m.Ports = append(m.Ports, filepath.Base(dir))
		}
		m.Regions, err = k.endpointRegions(ep)
		k.factErr(err)
	}
	return m, nil
}

// endpoints returns the endpoint port of each memdev that has one, by the
// memdev name. The uport of an endpoint links to its memdev. It returns an
// error too if it cannot list the endpoints or read the link of one that is
// not gone.
func (k *Kernel) endpoints() (map[string]string, error) {
	out := map[string]string{}
	eps, err := k.listCXL("endpoint*")
	errs := []error{err}
	for _, ep := range eps {
		target, err := os.Readlink(k.cxlDev(ep, "uport"))
		if err == nil {
			out[filepath.Base(target)] = ep
		} else if !isGone(err) {
			errs = append(errs, err)
		}
	}
	return out, errors.Join(errs...)
}

// endpoint returns the endpoint port (endpointN) of a memdev. The error is
// ErrEndpointNotReady if the memdev has none.
func (k *Kernel) endpoint(memdev string) (string, error) {
	endpoints, err := k.endpoints()
	if ep := endpoints[memdev]; ep != "" {
		return ep, nil
	}
	if err != nil {
		return "", fmt.Errorf("the endpoint port of %s: %w", memdev, err)
	}
	return "", errorf(ErrEndpointNotReady, "no endpoint port for %s (is it enabled?)", memdev)
}

// Regions returns the regions that have a target decoder of the endpoint of
// the memdev, in natural order. It leaves out a region whose target
// decoders it cannot read.
func (k *Kernel) Regions(memdev string) []string {
	ep, err := k.endpoint(memdev)
	if err != nil {
		return nil
	}
	out, err := k.endpointRegions(ep)
	k.factErr(err)
	return out
}

// MemdevRegions returns the regions of the memdev as Regions does, and an
// error if it cannot tell them all, because it cannot read the endpoint of
// the memdev or the target decoders of a region. A memdev without an
// endpoint has no region.
func (k *Kernel) MemdevRegions(memdev string) ([]string, error) {
	ep, err := k.endpoint(memdev)
	if errors.Is(err, ErrEndpointNotReady) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return k.endpointRegions(ep)
}

// endpointRegions returns the regions with a target decoder of the
// endpoint. It returns an error too if it cannot read a target decoder of
// some region, because that region may be one of them.
func (k *Kernel) endpointRegions(ep string) ([]string, error) {
	prefix := "decoder" + strings.TrimPrefix(ep, "endpoint") + "."
	var out []string
	regions, err := k.listCXL("region*")
	errs := []error{err}
	for _, r := range regions {
		targets, err := k.regionTargets(r)
		errs = append(errs, err)
		for _, t := range targets {
			if strings.HasPrefix(t, prefix) {
				out = append(out, r)
				break
			}
		}
	}
	return out, errors.Join(errs...)
}

// RamSize returns the RAM capacity of a memdev in bytes.
func (k *Kernel) RamSize(memdev string) (uint64, error) {
	return readUint(k.cxlDev(memdev, "ram", "size"))
}

// Persistent tells whether a memdev has persistent memory capacity.
func (k *Kernel) Persistent(memdev string) (bool, error) {
	size, err := readUint(k.cxlDev(memdev, "pmem", "size"))
	if err != nil {
		return false, err
	}
	return size > 0, nil
}

var pciRootRe = regexp.MustCompile(`^(.*/pci[0-9a-f]{4}:[0-9a-f]{2})/`)

// HostBridgeUID returns the uid of the host bridge of a memdev, as root
// decoders list it in target_list. It is the N of the dportN of the CXL
// root that links to the PCI root of the memdev. If no dport does, it
// returns an error of kind ErrNotFound, or another error if it cannot read
// a dport, because that dport may be the one. The uid is the ACPI _UID of
// the host bridge. On real hardware it differs from the bus number of the
// PCI root.
func (k *Kernel) HostBridgeUID(memdev string) (int, error) {
	real, err := filepath.EvalSymlinks(k.cxlDev(memdev))
	if err != nil {
		return 0, err
	}
	m := pciRootRe.FindStringSubmatch(real + "/")
	if m == nil {
		return 0, fmt.Errorf("cannot find the PCI root of %s in %s", memdev, real)
	}
	pciRoot := m[1]
	dports, err := glob(k.cxlDev("root*", "dport*"))
	errs := []error{err}
	for _, dport := range dports {
		target, err := filepath.EvalSymlinks(dport)
		if err != nil && !isGone(err) {
			errs = append(errs, err)
		}
		if err != nil || target != pciRoot {
			continue
		}
		if v, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(dport), "dport")); err == nil {
			return v, nil
		}
	}
	if err := errors.Join(errs...); err != nil {
		return 0, fmt.Errorf("the dports of the CXL root: %w", err)
	}
	return 0, errorf(ErrNotFound, "no dport of the CXL root links to %s, the PCI root of %s", pciRoot, memdev)
}

// EnableMemdev binds cxl_mem to a memdev without a driver (cxl
// enable-memdev). The endpoint port exists when it returns. It does
// nothing if the memdev has a driver. It returns an error and runs no
// command if it cannot tell.
func (k *Kernel) EnableMemdev(ctx context.Context, memdev string) error {
	bound, err := driverBound(k.cxlDev(memdev))
	if err != nil {
		return fmt.Errorf("%s: %w", memdev, err)
	}
	if bound {
		return nil
	}
	if _, err := k.exec(ctx, "cxl", "enable-memdev", memdev); err != nil {
		return err
	}
	k.logf("%s: enabled", memdev)
	return nil
}

// DisableMemdev unbinds cxl_mem from a memdev (cxl disable-memdev). It does
// nothing if the memdev has no driver or does not exist. It returns an error
// if it cannot tell.
func (k *Kernel) DisableMemdev(ctx context.Context, memdev string) error {
	bound, err := driverBound(k.cxlDev(memdev))
	if err != nil {
		return fmt.Errorf("%s: %w", memdev, err)
	}
	if !bound {
		return nil
	}
	if _, err := k.exec(ctx, "cxl", "disable-memdev", memdev); err != nil {
		return err
	}
	k.logf("%s: disabled", memdev)
	return nil
}

// WaitMemdev waits until the memdev with the serial is in state want or a
// later one (MemdevUnbound < MemdevBound < MemdevReady) and returns its
// name. A memdev that it cannot read does not end the wait, because it may
// be another one. Then the error at the end names the failed read too.
func (k *Kernel) WaitMemdev(ctx context.Context, serial uint64, want MemdevState) (string, error) {
	var got MemdevInfo
	var unread error
	err := k.poll(ctx, func() (bool, error) {
		got, unread = k.memdevOf(serial)
		return got.State >= want, nil
	})
	if err != nil {
		if unread != nil && !errors.Is(unread, ErrNotFound) {
			err = fmt.Errorf("%w: %w", err, unread)
		}
		return "", fmt.Errorf("timeout waiting for the memdev with serial 0x%x: %w", serial, err)
	}
	return got.Name, nil
}
