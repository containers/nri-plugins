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

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	"context"

	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// The address line probe finds local memdevs whose memory aliases. Offsets
// X and X+P reach the same memory when a device or platform ignores an
// address bit, so the memdev has only P distinct bytes. When
// Options.ProbeAddressing is set, the engine probes every new region of a
// local memdev. It makes a region whose memory aliases again, with the
// distinct bytes only. It records that usable size (state.Probe) in
// Options.ProbesFile. Every later region of the memdev gets this smaller
// size, and the publisher publishes it.

// loadProbes returns the probe results in the file path by serial. It
// returns no results when the file does not exist.
func loadProbes(path string) (map[state.Serial]state.Probe, error) {
	out := map[state.Serial]state.Probe{}
	if path == "" {
		return out, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	byHex := map[string]state.Probe{}
	if err := json.Unmarshal(data, &byHex); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	for hex, p := range byHex {
		serial, err := strconv.ParseUint(hex, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: serial %q: %w", path, hex, err)
		}
		out[state.Serial(serial)] = p
		klog.Warningf("engine: local memdev 0x%x: using only its first %d bytes, found by the address line probe of %s at %s: %s (remove %s to probe all of it again)",
			serial, p.UsableSize, p.Region, p.Time.Format(time.RFC3339), p.Result, path)
	}
	return out, nil
}

// Probes returns the address line probe results of the local memdevs by
// serial.
func (e *Engine) Probes() map[state.Serial]state.Probe {
	e.qmu.Lock()
	defer e.qmu.Unlock()
	return maps.Clone(e.probes)
}

// saveProbe records the probe result of the memdev with the serial and
// writes all results to Options.ProbesFile by hex serial. Only one save
// runs at a time.
func (e *Engine) saveProbe(serial state.Serial, p state.Probe) error {
	e.probesFile.Lock()
	defer e.probesFile.Unlock()
	e.qmu.Lock()
	e.probes[serial] = p
	byHex := make(map[string]state.Probe, len(e.probes))
	for _, s := range slices.Sorted(maps.Keys(e.probes)) {
		byHex[strconv.FormatUint(uint64(s), 16)] = e.probes[s]
	}
	e.qmu.Unlock()
	if e.opts.ProbesFile == "" {
		return nil
	}
	data, err := json.MarshalIndent(byHex, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", e.opts.ProbesFile, err)
	}
	return store.WriteFileAtomic(e.opts.ProbesFile, data)
}

// usableSize returns the number of bytes that a local memdev's region gets.
// It is the smaller of the configured usable size (Facts.UsableSize) and
// the probed one, rounded down to kernel.RegionAlign. It returns 0 for the
// whole memdev, and an error for a usable size below kernel.RegionAlign.
func (e *Engine) usableSize(req *GrantRequest) (uint64, error) {
	size := req.Facts.UsableSize
	e.qmu.Lock()
	p, ok := e.probes[req.Serial]
	e.qmu.Unlock()
	if ok && p.UsableSize > 0 && (size == 0 || p.UsableSize < size) {
		size = p.UsableSize
	}
	if size > 0 && size < kernel.RegionAlign {
		// Rounded down, it would be 0 and lift the limit.
		return 0, fmt.Errorf("usable size %d is less than %d MiB, the smallest region", size, kernel.RegionAlign>>20)
	}
	return size / kernel.RegionAlign * kernel.RegionAlign, nil
}

// probeAsked tells whether the engine probes a new region for the grant of
// req. It does when the memdev is local and Options.ProbeAddressing is
// set.
func (e *Engine) probeAsked(req *GrantRequest) bool {
	return e.opts.ProbeAddressing && req.Asked.Source == state.SourceLocal
}

// commitProbed records the region as Probed after its address line probe
// found no aliasing, or when a Prepare without the probe takes the region
// into use, so a later Prepare does not probe it again.
func (e *Engine) commitProbed(ctx context.Context, region string) error {
	return e.commit(ctx, func(r *state.Records) error {
		if reg := r.Region(state.RegionRef(region)); reg != nil {
			reg.Probed = true
		}
		return nil
	})
}

// probeRegion runs the address line probe on the region of a local memdev
// through the whole dax device, which spans the region and is bound to
// device_dax. It does nothing when Options.ProbeAddressing is off. It
// returns the usable size when the memory aliases. It returns 0 when the
// memory does not alias or the architecture has no probe. It returns an
// error when the memory does not hold what the probe wrote.
func (e *Engine) probeRegion(ctx context.Context, req *GrantRequest, memdev, region, dax string) (uint64, error) {
	if !e.opts.ProbeAddressing {
		return 0, nil
	}
	s := req.Serial.String()
	start := time.Now()
	size, err := e.k.DaxDeviceSize(dax)
	if err != nil {
		return 0, err
	}
	res, err := e.k.ProbeAliasing(ctx, dax)
	if errors.Is(err, kernel.ErrProbeUnsupported) {
		klog.V(4).Infof("engine: local memdev %s (%s): %v", s, memdev, err)
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("memdev %s (%s): probing %s for address aliasing: %w", s, memdev, region, err)
	}
	klog.Infof("engine: local memdev %s (%s): address line probe of %s (%d bytes): %s in %s", s, memdev, region, size, res, since(start))
	if res.Offset == 0 {
		if res.Garbage >= 0 {
			return 0, fmt.Errorf("memdev %s (%s): %s: %s", s, memdev, region, res)
		}
		return 0, nil
	}
	usable := res.Offset / kernel.RegionAlign * kernel.RegionAlign
	if usable == 0 {
		return 0, fmt.Errorf("memdev %s (%s): %s: %s: less than %d MiB is usable", s, memdev, region, res, kernel.RegionAlign>>20)
	}
	klog.Warningf("engine: local memdev %s (%s): %s: %s; using only the first %d bytes of the memdev from now on", s, memdev, region, res, usable)
	if err := e.saveProbe(req.Serial, state.Probe{UsableSize: usable, Result: res.String(), Region: region, Time: time.Now()}); err != nil {
		klog.Errorf("engine: saving the probe result: %v", err)
	}
	return usable, nil
}

// aliasedBelowError is the error for the region of a local memdev whose
// memory aliases and that lies below regions of other memdevs. The engine
// does not release such a region to make it again with a smaller size,
// because that would leave a hole in the decoders. A later Prepare makes
// the region again once nothing lies above it.
type aliasedBelowError struct {
	memdev, region string
	serial         state.Serial
	usable         uint64
}

// Error returns the error message.
func (e *aliasedBelowError) Error() string {
	return fmt.Sprintf("memdev %s (%s): %s aliases: it is created again with its first %d bytes only once no region of another memory device lies above it in the decoders",
		e.serial.String(), e.memdev, e.region, e.usable)
}
