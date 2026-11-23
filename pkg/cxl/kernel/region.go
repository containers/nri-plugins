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

// Region: a CXL region regionN (/sys/bus/cxl/devices/regionN, a child of
// its root decoder) on one or more memdevs.
//
// Identity: the name only. The kernel reuses the ids of destroyed regions,
// and the nd region of a pmem region has the id of the CXL region. Sysfs
// does not tell which region the driver created. The driver knows it from
// the name that it noted before the creation (CreateRegionRequest.Note).
//
// Facts: the mode (ram or pmem), the address range, the root decoder, the
// target decoders and their memdevs, locked, and the NUMA node of the
// memory. There is one NUMA node per CFMWS window, fixed at boot.
//
// States (RegionState): HOLLOW, DISABLED and ENABLED. A HOLLOW region is
// not committed and has no target decoder set. A region is left hollow when
// its memdev was removed before the region was destroyed, or when a cxl
// create-region was killed half-way. It is also hollow for a moment while
// cxl create-region sets it up. cxl destroy-region refuses a hollow region,
// and DeleteHollowRegion deletes it. A DISABLED region is not hollow, and
// the cxl_region driver is not bound. A destroy that stopped after cxl
// disable-region leaves this state, and DestroyRegionInOrder keeps it when a
// region of another memdev came above. In an ENABLED region cxl_region is
// bound. A ram region has a dax region, and a pmem region has an nd region.
// A region that is not hollow and whose driver link cannot be read is
// ENABLED, because a caller may set a DISABLED region up anew and destroy
// its content.
// A region that is being created looks like a hollow or disabled one. Only
// the driver knows it, from its note. RegionTransitions lists the
// transitions.
//
// Invariants: the memory blocks of a region are offline before the region
// is destroyed, because destroying it would leave online memory that no
// decoder maps, and that memory reads garbage. A locked region is never
// destroyed.
//
// Waits: none. The dax or nd region of a new or enabled region appears
// asynchronously (WaitDaxRegion, WaitNdRegion).

// Region types of cxl create-region -t, and the modes of regions.
const (
	// RegionRAM is a region of volatile memory.
	RegionRAM = "ram"
	// RegionPmem is a region of persistent memory with an nd region.
	RegionPmem = "pmem"
)

// RegionAlign is the alignment of the size of a CXL region and of its
// physical address in its window.
const RegionAlign = 256 << 20

// RegionState is the state of a region.
type RegionState int

const (
	// RegionAbsent: no region has the name.
	RegionAbsent RegionState = iota
	// RegionHollow: not committed and no target decoder set.
	RegionHollow
	// RegionDisabled: not hollow, no driver bound.
	RegionDisabled
	// RegionEnabled: cxl_region bound.
	RegionEnabled
)

var regionStateNames = []string{"ABSENT", "HOLLOW", "DISABLED", "ENABLED"}

func (s RegionState) String() string { return stateText(regionStateNames, int(s)) }

// MarshalText returns the name of the state.
func (s RegionState) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// RegionTransitions lists the state changes of a region.
var RegionTransitions = fsm.Table[RegionState]{
	Object:   "RegionInfo",
	Field:    "State",
	Observed: true,
	States:   fsm.List(RegionAbsent, RegionHollow, RegionDisabled, RegionEnabled),
	Rows: []fsm.Transition[RegionState]{
		{From: fsm.List(RegionAbsent), To: RegionEnabled, When: "CreateRegion",
			Guard:   "the memdev READY; no hole in its ports; room in the root decoder",
			Effects: "the region is pushed on the decoder stack of every port to the endpoint; ram: a dax region with daxN.0 bound to kmem, its memory blocks added; pmem: an nd region probing"},
		{From: fsm.List(RegionAbsent), To: RegionHollow, When: "cxl create-region cut before the target was set, or observed while it sets the region up"},
		{From: fsm.List(RegionAbsent), To: RegionDisabled, When: "observed while cxl create-region sets the region up"},
		{From: fsm.List(RegionHollow), To: RegionEnabled, When: "cxl create-region finished the region"},
		{From: fsm.List(RegionDisabled), To: RegionEnabled, When: "EnableRegion, or cxl create-region finished the region",
			Effects: "the dax or nd region made again"},
		{From: fsm.List(RegionEnabled), To: RegionDisabled, When: "DisableRegion",
			Effects: "the dax region and its dax devices, or the nd region, go; online memory stays (kmem cannot remove it)"},
		{From: fsm.List(RegionDisabled), To: RegionAbsent, When: "DestroyRegion, a reboot",
			Guard:   "every memory block of the region offline; not locked",
			Effects: "popped from the decoder stacks if on top (and the holes below reaped), else a hole left"},
		{From: fsm.List(RegionEnabled), To: RegionHollow, When: "hot-remove of its memdev",
			Effects: "the dax or nd region goes; online memory stays online until a reboot"},
		{From: fsm.List(RegionDisabled), To: RegionHollow, When: "hot-remove of its memdev"},
		{From: fsm.List(RegionHollow), To: RegionAbsent, When: "DeleteHollowRegion, a reboot",
			Guard: "every memory block of its range offline"},
		// changes that one call makes between two observations
		{From: fsm.List(RegionHollow), To: RegionDisabled, When: "observed while cxl create-region sets the region up (its target set, not yet bound)"},
		{From: fsm.List(RegionEnabled), To: RegionAbsent, When: "DestroyRegion, DestroyRegionInOrder (disable, then destroy), observed across them; a reboot",
			Guard:   "every memory block of the region offline after the disable; not locked; in order: no region of another memdev above",
			Effects: "popped from the decoder stacks if on top (and the holes below reaped), else a hole left"},
	},
}

// RegionInfo is the observation of a region.
type RegionInfo struct {
	Name  string      `json:"name"`
	State RegionState `json:"state"`
	// Mode is RegionRAM or RegionPmem.
	Mode      string `json:"mode"`
	Committed bool   `json:"committed"`
	// Locked: the platform locked the region, it is never destroyed.
	Locked bool `json:"locked,omitempty"`
	// Range is the address range of the region, zero while it has none.
	Range Range `json:"range"`
	// Targets are the target decoders that are set (decoderE.K).
	Targets []string `json:"targets,omitempty"`
	// Memdevs are the memdevs (memN) of the targets, Serials their serials.
	Memdevs []string `json:"memdevs,omitempty"`
	Serials []uint64 `json:"serials,omitempty"`
	// RootDecoder is the root decoder of the region (decoder0.N).
	RootDecoder string `json:"rootDecoder,omitempty"`
	// NUMANode is the NUMA node of the memory of the region, -1 if not
	// known (see Kernel.regionNode).
	NUMANode int `json:"numaNode"`
	// DaxRegion is the dax region of an enabled ram region
	// (dax_regionN), "" for none.
	DaxRegion string `json:"daxRegion,omitempty"`
	// NdRegion is the nd region of an enabled pmem region (regionN on the
	// nd bus), "" for none.
	NdRegion string `json:"ndRegion,omitempty"`
}

// topology maps the endpoints and memdevs of the node for the reading of
// regions.
type topology struct {
	memdevOfEndpoint map[string]string
	serialOfMemdev   map[string]uint64
}

// topology returns the endpoints and memdevs of the node at this moment.
func (k *Kernel) topology() topology {
	t := topology{memdevOfEndpoint: map[string]string{}, serialOfMemdev: map[string]uint64{}}
	endpoints, err := k.endpoints()
	k.factErr(err)
	for memdev, ep := range endpoints {
		t.memdevOfEndpoint[ep] = memdev
	}
	names, err := k.memdevNames()
	k.factErr(err)
	for _, name := range names {
		s, err := k.memdevSerial(name)
		if err == nil {
			t.serialOfMemdev[name] = s
		} else if !isGone(err) {
			k.factErr(fmt.Errorf("%s: serial: %w", name, err))
		}
	}
	return t
}

// regionTargets returns the target decoders of a region that are set
// (targetN for N below interleave_ways). A target that is not set is
// empty. It leaves out a target that it cannot read, and returns an error
// for it unless the target is gone. It returns an error too if it cannot list
// the targets.
func (k *Kernel) regionTargets(region string) ([]string, error) {
	m, err := glob(k.cxlDev(region, "target[0-9]*"))
	sortNat(m)
	var out []string
	errs := []error{err}
	for _, p := range m {
		v, err := readTrim(p)
		if err != nil && !isGone(err) {
			errs = append(errs, err)
		}
		if err == nil && v != "" {
			out = append(out, v)
		}
	}
	return out, errors.Join(errs...)
}

// regionCommitted tells whether the region in sysfs directory dir is
// committed. A region without a commit attribute is not committed.
func regionCommitted(dir string) (bool, error) {
	return readFlag(filepath.Join(dir, "commit"))
}

// regionLocked tells whether the platform locked the region in sysfs
// directory dir. A region without a locked attribute is not locked.
func regionLocked(dir string) (bool, error) {
	return readFlag(filepath.Join(dir, "locked"))
}

// regionHollow tells whether the region in sysfs directory dir is hollow:
// it is not committed and has no target decoder set. A region that it
// cannot tell to be hollow is not hollow. The error says why it cannot read
// the commit attribute, list the targets or read one of them.
func regionHollow(dir string) (bool, error) {
	if committed, err := regionCommitted(dir); err != nil || committed {
		return false, err
	}
	targets, err := glob(filepath.Join(dir, "target[0-9]*"))
	if err != nil {
		return false, err
	}
	var errs []error
	for _, t := range targets {
		v, err := readTrim(t)
		switch {
		case isGone(err):
			return false, nil
		case err != nil:
			errs = append(errs, err)
		case v != "":
			return false, nil // a set target decides it
		}
	}
	if err := errors.Join(errs...); err != nil {
		return false, err
	}
	return true, nil
}

// regionState returns the state of the region in sysfs directory dir.
func regionState(dir string) RegionState {
	hollow, _ := regionHollow(dir)
	switch {
	case !exists(dir):
		return RegionAbsent
	case hollow:
		return RegionHollow
	}
	if bound, err := driverBound(dir); bound || err != nil {
		return RegionEnabled
	}
	return RegionDisabled
}

// Region returns the observation of a region. Its only error is of kind
// ErrNotFound, if the region does not exist. A fact that it cannot read is
// missing in the observation.
func (k *Kernel) Region(region string) (RegionInfo, error) {
	return k.region(region, k.topology())
}

// region returns the observation of a region with the endpoints and
// memdevs of t.
func (k *Kernel) region(region string, t topology) (RegionInfo, error) {
	dir := k.cxlDev(region)
	r := RegionInfo{Name: region, State: regionState(dir), NUMANode: -1}
	if r.State == RegionAbsent {
		return r, errorf(ErrNotFound, "%s: %w", region, os.ErrNotExist)
	}
	_, err := driverBound(dir)
	k.factErr(err)
	r.Mode, err = readTrim(filepath.Join(dir, "mode"))
	k.factErr(err)
	r.Committed, err = regionCommitted(dir)
	k.factErr(err)
	r.Locked, err = regionLocked(dir)
	k.factErr(err)
	if r.Range, err = k.RegionRange(region); err != nil {
		// a region without an address range yet has the size 0
		if size, serr := readUint(filepath.Join(dir, "size")); serr != nil || size > 0 {
			k.factErr(err)
		}
	}
	r.Targets, err = k.regionTargets(region)
	k.factErr(err)
	for _, target := range r.Targets {
		ep := "endpoint" + strings.TrimSuffix(strings.TrimPrefix(target, "decoder"), filepath.Ext(target))
		if memdev := t.memdevOfEndpoint[ep]; memdev != "" {
			r.Memdevs = append(r.Memdevs, memdev)
			if s, ok := t.serialOfMemdev[memdev]; ok {
				r.Serials = append(r.Serials, s)
			}
		}
	}
	// A region of the kernel is always under its root decoder.
	var rootErr error
	if r.RootDecoder, rootErr = k.RegionRootDecoder(region); rootErr != nil && !isGone(rootErr) {
		k.factErr(rootErr)
	}
	m, err := glob(filepath.Join(dir, "dax_region*", "dax_region"))
	k.factErr(err)
	if len(m) > 0 {
		r.DaxRegion = filepath.Base(filepath.Dir(m[0]))
	}
	if r.Mode == RegionPmem && r.State == RegionEnabled {
		// The kernel makes the nd region asynchronously.
		if r.NdRegion, err = k.NdRegionOf(region); !errors.Is(err, ErrNotFound) {
			k.factErr(err)
		}
	}
	r.NUMANode = k.regionNUMANode(region, r.Range)
	return r, nil
}

// regionNUMANode returns the NUMA node of the memory of a region: the
// target_node of a dax device of the region with memory, else the node of a
// memory block wholly in its range, -1 if neither tells.
func (k *Kernel) regionNUMANode(region string, rr Range) int {
	for _, dax := range k.DaxDevices(region) {
		if size, err := k.DaxDeviceSize(dax); err != nil || size == 0 {
			continue
		}
		if n := k.TargetNode(dax); n >= 0 {
			return n
		}
	}
	if rr == (Range{}) {
		return -1
	}
	bs, err := k.BlockSize()
	if err != nil {
		return -1
	}
	return k.BlocksNUMANode(rr.Blocks(bs))
}

// errNoRange is the error of RegionRange for a region of size 0, which has
// no address range yet.
var errNoRange = errors.New("the region has no address range")

// RegionRange returns the physical address range of a region.
func (k *Kernel) RegionRange(region string) (Range, error) {
	res, err := readTrim(k.cxlDev(region, "resource"))
	if err != nil {
		return Range{}, err
	}
	sz, err := readTrim(k.cxlDev(region, "size"))
	if err != nil {
		return Range{}, err
	}
	start, err1 := ParseHex(res)
	size, err2 := ParseHex(sz)
	if err := errors.Join(err1, err2); err != nil {
		return Range{}, fmt.Errorf("cannot parse region %s resource %q size %q", region, res, sz)
	}
	if size == 0 {
		return Range{}, fmt.Errorf("%w: region %s resource %q size %q", errNoRange, region, res, sz)
	}
	return Range{Start: start, End: start + size - 1}, nil
}

// HollowRegion tells whether a region is hollow (RegionHollow).
func (k *Kernel) HollowRegion(region string) bool {
	return regionState(k.cxlDev(region)) == RegionHollow
}

// RegionRootDecoder returns the root decoder of a region: the parent of its
// sysfs directory (.../root0/decoder0.1/region1).
func (k *Kernel) RegionRootDecoder(region string) (string, error) {
	real, err := filepath.EvalSymlinks(k.cxlDev(region))
	if err != nil {
		return "", err
	}
	parent := filepath.Base(filepath.Dir(real))
	t, err := readTrim(k.cxlDev(parent, "devtype"))
	if err != nil && !isGone(err) {
		return "", fmt.Errorf("%s: its root decoder: %w", region, err)
	}
	if t != "cxl_decoder_root" {
		return "", fmt.Errorf("%s: its parent device %s is not a root decoder", region, parent)
	}
	return parent, nil
}

// RootDecoder returns the root decoder whose target list is the host bridge
// of the memdev alone and that can map regions of the type (RegionRAM or
// RegionPmem), the first one in natural order. A root decoder that
// interleaves host bridges does not take a region of one memdev. If it finds
// none, it returns an error of kind ErrNotFound, or another error if it
// cannot read a decoder, because that decoder may be the one.
func (k *Kernel) RootDecoder(memdev, regionType string) (string, error) {
	capAttr := ""
	switch regionType {
	case RegionRAM:
		capAttr = "cap_ram"
	case RegionPmem:
		capAttr = "cap_pmem"
	default:
		return "", fmt.Errorf("invalid region type %q (%s or %s)", regionType, RegionRAM, RegionPmem)
	}
	uid, err := k.HostBridgeUID(memdev)
	if err != nil {
		return "", err
	}
	decoders, err := k.listCXL("decoder*")
	if err != nil {
		return "", err
	}
	var errs []error
	read := func(d, attr string) (string, bool) {
		v, err := readTrim(k.cxlDev(d, attr))
		if err != nil && !isGone(err) {
			errs = append(errs, err)
		}
		return v, err == nil
	}
	for _, d := range decoders {
		if t, _ := read(d, "devtype"); t != "cxl_decoder_root" {
			continue
		}
		// a decoder without the attribute can map both types
		v, err := readTrim(k.cxlDev(d, capAttr))
		if err != nil && !isGone(err) {
			errs = append(errs, err)
			continue
		}
		if err == nil && v != "1" {
			continue
		}
		if ways, ok := read(d, "interleave_ways"); !ok || ways != "1" {
			continue
		}
		tl, _ := read(d, "target_list")
		if n, err := strconv.Atoi(strings.TrimSpace(tl)); err == nil && n == uid {
			return d, nil
		}
	}
	if err := errors.Join(errs...); err != nil {
		return "", fmt.Errorf("no root decoder for %s regions of %s found: %w", regionType, memdev, err)
	}
	return "", errorf(ErrNotFound, "no root decoder for %s regions targets host bridge %d of %s", regionType, uid, memdev)
}

// nextRegionAttr returns the attribute of a root decoder with the name of
// its next region of the type.
func nextRegionAttr(regionType string) string {
	if regionType == RegionPmem {
		return "create_pmem_region"
	}
	return "create_ram_region"
}

// NextRegionName returns the name that the root decoder offers for its next
// region of the type (its create_ram_region or create_pmem_region).
func (k *Kernel) NextRegionName(decoder, regionType string) (string, error) {
	return readTrim(k.cxlDev(decoder, nextRegionAttr(regionType)))
}

// CreateRegionRequest is a region to create:
//   - Memdev: the memdev (memN) of the region
//   - Decoder: the root decoder (see RootDecoder)
//   - Type: RegionRAM or RegionPmem
//   - Size: the bytes of the memdev's capacity that the region maps. It is
//     a multiple of 256 MiB, the alignment of CXL regions. Size 0 maps all
//     of the capacity.
//   - Note: a function that CreateRegion calls before cxl create-region
//     with the name that the root decoder offers for the region, or ""
//     if it cannot read the name. If Note returns an error, CreateRegion
//     creates nothing. The created region may get another name, if another
//     process creates a region first. CreateRegion returns the name of the
//     created region.
type CreateRegionRequest struct {
	Memdev  string
	Decoder string
	Type    string
	Size    uint64
	Note    func(next string) error
}

var regionNameRe = regexp.MustCompile(`"region"\s*:\s*"(region\d+)"`)

// CreateRegion creates a region (cxl create-region) and returns its name.
// The dax region or the nd region of the region appears asynchronously.
// The errors are ErrDecoderHole if a port of the memdev has a hole,
// ErrEndpointNotReady if the memdev has no endpoint port, and the error
// of Note unchanged.
func (k *Kernel) CreateRegion(ctx context.Context, req CreateRegionRequest) (string, error) {
	if req.Type != RegionRAM && req.Type != RegionPmem {
		return "", fmt.Errorf("invalid region type %q (%s or %s)", req.Type, RegionRAM, RegionPmem)
	}
	args := []string{"create-region", "-t", req.Type, "-d", req.Decoder, "-m", req.Memdev}
	if req.Size > 0 {
		args = append(args, "-s", strconv.FormatUint(req.Size, 10))
	}
	if req.Note != nil {
		next, _ := k.NextRegionName(req.Decoder, req.Type)
		if err := req.Note(next); err != nil {
			return "", err
		}
	}
	out, err := k.exec(ctx, "cxl", args...)
	if err != nil {
		return "", k.explainCreateRegion(req.Memdev, err)
	}
	region := ""
	if m := regionNameRe.FindStringSubmatch(out); m != nil {
		region = m[1]
	} else {
		return "", fmt.Errorf("cxl create-region did not report a region: %s", out)
	}
	k.logf("%s: created %s (%s) under %s", req.Memdev, region, req.Type, req.Decoder)
	return region, nil
}

// explainCreateRegion returns the error of a failed cxl create-region with
// its kind:
//   - ErrDecoderHole with the decoder holes of the memdev's ports. The
//     kernel's EBUSY does not tell which port refused the region, or until
//     when.
//   - ErrEndpointNotReady if the memdev has no endpoint port. This is the
//     add_dev race after a hot-add.
//   - ErrNoRoom if the window has no room for the region.
//
// If it cannot read the decoders, it returns err unchanged.
func (k *Kernel) explainCreateRegion(memdev string, err error) error {
	if holes, herr := k.DecoderHoles(memdev); herr == nil {
		if derr := newErrDecoderHole(holes, err); derr != nil {
			return derr
		}
	}
	if _, eperr := k.endpoint(memdev); errors.Is(eperr, ErrEndpointNotReady) || strings.Contains(err.Error(), "add_dev") {
		return &kernelError{kind: ErrEndpointNotReady, msg: err.Error(), err: err}
	}
	if strings.Contains(strings.ToLower(err.Error()), "no space left on device") {
		return &kernelError{kind: ErrNoRoom, msg: err.Error(), err: err}
	}
	return err
}

// EnableRegion enables a disabled region (cxl enable-region), and the
// kernel makes its dax or nd region again. It does nothing if the region is
// enabled. It returns an error of kind ErrNotFound if the region does not
// exist, and another error if it cannot tell whether the region is enabled.
func (k *Kernel) EnableRegion(ctx context.Context, region string) error {
	dir := k.cxlDev(region)
	_, err := os.Stat(dir)
	if isGone(err) {
		return errorf(ErrNotFound, "%s: %w", region, err)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", region, err)
	}
	bound, err := driverBound(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", region, err)
	}
	if bound {
		return nil
	}
	if _, err := k.exec(ctx, "cxl", "enable-region", region); err != nil {
		return err
	}
	k.logf("enabled %s", region)
	return nil
}

// DisableRegion disables a region (cxl disable-region). Its dax devices or
// its nd region go away, and its decoders stay committed. A region that
// does not exist is not an error.
func (k *Kernel) DisableRegion(ctx context.Context, region string) error {
	if !exists(k.cxlDev(region)) {
		return nil
	}
	if err := k.regionCommand(ctx, "disable-region", region); err != nil {
		return err
	}
	return nil
}

// regionCommand runs cxl disable-region or destroy-region of the region
// holding daxBus: the command removes the dax devices of a ram region.
func (k *Kernel) regionCommand(ctx context.Context, command, region string) error {
	daxBus.Lock()
	defer daxBus.Unlock()
	_, err := k.exec(ctx, "cxl", command, region)
	return err
}

// checkNotLocked returns an error if the platform locked the region, or if
// it cannot tell.
func (k *Kernel) checkNotLocked(region string) error {
	locked, err := regionLocked(k.cxlDev(region))
	if err != nil {
		return fmt.Errorf("%s: cannot tell whether the platform locked it: %w", region, err)
	}
	if locked {
		return fmt.Errorf("%s is locked: the platform keeps it", region)
	}
	return nil
}

// onlineRegionBlocks returns the memory blocks wholly in the range of the
// region that are online. A region without an address range has none. It
// returns an error if it cannot read the range of the region or the block
// size.
func (k *Kernel) onlineRegionBlocks(region string) ([]int, error) {
	blocks, err := k.RegionBlocks(region)
	if errors.Is(err, errNoRange) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return k.onlineBlocks(blocks), nil
}

// DestroyRegion offlines the memory of a region, and disables and destroys
// the region. Namespaces and labels of a region of persistent memory are
// not touched. A missing region is not an error.
//
// DestroyRegion does not destroy a region that still has online memory
// blocks after it is disabled (ErrBusyOnline). The kernel cannot remove
// that memory, because kmem keeps it "until the next reboot", and
// destroying the region would leave online memory that no decoder maps.
// That memory reads garbage.
func (k *Kernel) DestroyRegion(ctx context.Context, region string) error {
	_, err := k.destroyRegion(ctx, region, nil)
	return err
}

// DestroyRegionInOrder destroys a region of the memdev as DestroyRegion
// does, unless regions of other memdevs lie above the memdev's regions in
// the decoders of its ports (RegionsAbove). Destroying it would leave a
// hole below them (DecoderHole). In that case it returns those regions and
// keeps the region. The region stays as it was if the other regions were
// there before the call, and it is disabled if they appeared during the
// call. If it cannot read the decoders, it returns an error. The region is
// untouched if the error comes before the disable, and disabled if it
// comes after. A missing region is not an error.
func (k *Kernel) DestroyRegionInOrder(ctx context.Context, memdev, region string) ([]string, error) {
	above, err := k.RegionsAbove(memdev)
	if err != nil || len(above) > 0 {
		return above, err
	}
	return k.destroyRegion(ctx, region, func() ([]string, error) { return k.RegionsAbove(memdev) })
}

// destroyRegion destroys a region (DestroyRegion). If above is not nil,
// destroyRegion calls it after cxl disable-region. It destroys the region
// only if above returns no region and no error. Else it returns the
// regions above.
func (k *Kernel) destroyRegion(ctx context.Context, region string, above func() ([]string, error)) ([]string, error) {
	if !exists(k.cxlDev(region)) {
		return nil, nil
	}
	if err := k.checkNotLocked(region); err != nil {
		return nil, err
	}
	// Offline every memory block of the region, whatever the driver of its
	// dax devices, because a failed driver switch can leave blocks added
	// and online without kmem.
	blocks, err := k.RegionBlocks(region)
	if err != nil && !errors.Is(err, errNoRange) {
		return nil, fmt.Errorf("%s: its memory blocks: %w", region, err)
	}
	if len(blocks) > 0 {
		if err := k.setBlocksState(blocks, BlockStateOffline); err != nil {
			return nil, fmt.Errorf("%s: cannot offline memory (in use?): %w", region, err)
		}
	}
	if err := k.regionCommand(ctx, "disable-region", region); err != nil {
		return nil, err
	}
	online, err := k.onlineRegionBlocks(region)
	if err != nil {
		return nil, fmt.Errorf("%s: its memory blocks: %w", region, err)
	}
	if len(online) > 0 {
		return nil, errorf(ErrBusyOnline, "%s: memory blocks %v are online after disabling it (the kernel could not remove them, see dmesg): not destroying the region, the memory would read garbage", region, online)
	}
	destroy := func() error {
		if err := k.regionCommand(ctx, "destroy-region", region); err != nil {
			return err
		}
		k.logf("destroyed %s", region)
		return nil
	}
	if above == nil {
		return nil, destroy()
	}
	rs, err := above()
	if err != nil {
		return nil, fmt.Errorf("not destroying disabled %s: %w", region, err)
	}
	if len(rs) > 0 {
		k.logf("not destroying disabled %s: %s came above it in the decoders", region, strings.Join(rs, ", "))
		return rs, nil
	}
	return nil, destroy()
}

// DeleteHollowRegion deletes a hollow region by writing its name to the
// delete_region attribute of its root decoder. This is the last step of
// cxl destroy-region, which also frees the target decoders that a hollow
// region does not have. A region that cxl create-region sets up is hollow
// for a moment too, so only the name noted before a creation
// (CreateRegionRequest.Note) tells the region of the caller.
//
// DeleteHollowRegion does not delete a region with memory blocks that are
// not offline (ErrBusyOnline), because kmem keeps that memory until a
// reboot. It does not delete a region that is not hollow. A missing region
// is not an error.
func (k *Kernel) DeleteHollowRegion(region string) error {
	dir := k.cxlDev(region)
	if !exists(dir) {
		return nil
	}
	hollow, err := regionHollow(dir)
	if err != nil {
		return fmt.Errorf("%s: cannot tell whether it is hollow: %w", region, err)
	}
	if !hollow {
		return fmt.Errorf("%s is not hollow: it is committed or has a target decoder", region)
	}
	online, err := k.onlineRegionBlocks(region)
	if err != nil {
		return fmt.Errorf("%s: its memory blocks: %w", region, err)
	}
	if len(online) > 0 {
		return errorf(ErrBusyOnline, "%s: memory blocks %v of its address range are not offline (kmem keeps them until a reboot): not deleting it", region, online)
	}
	decoder, err := k.RegionRootDecoder(region)
	if err != nil {
		return err
	}
	res, _ := readTrim(filepath.Join(dir, "resource"))
	attr := k.cxlDev(decoder, "delete_region")
	if err := k.writeFile(attr, region); err != nil {
		return fmt.Errorf("%s: deleting hollow %s: %w", attr, region, err)
	}
	if exists(dir) {
		return fmt.Errorf("%s: %s still exists after its deletion", attr, region)
	}
	k.logf("deleted hollow %s (resource %s) through %s", region, res, attr)
	return nil
}
