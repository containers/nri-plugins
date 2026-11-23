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

// Package device has the names that the CXL DRA driver shows to Kubernetes:
// the driver, device, attribute, capacity, DeviceClass, label and CDI
// names. It also has the contract between the pool driver and a pool
// controller.
package device

import (
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/dynamic-resource-allocation/deviceattribute"

	"github.com/containers/nri-plugins/pkg/cxl/api"
)

const (
	// CDIClass is the CDI class of the devices of both drivers (see
	// CDIKind).
	CDIClass = "device"
	// ClaimsCDISpecName is the CDI spec file for the claims of cxl.nri.io,
	// including its lease claims.
	ClaimsCDISpecName = "cxl-claims.json"
	// PoolCDISpecName is the CDI spec file for the claims of the pool
	// driver.
	PoolCDISpecName = "cxl-pool-claims.json"

	// DriverName is the name of the DRA driver for the devices that are
	// attached to a node.
	DriverName = "cxl.nri.io"
	// PoolDriverName is the default name of the pool driver. The pool
	// driver prepares the memdevs of pool devices. See
	// docs/memory/cxl/pool.md.
	PoolDriverName = "cxl-pool.nri.io"

	// DeviceTypeMemdev is a CXL memory device. A claim gets a slice of a
	// local memdev or a whole pool device.
	DeviceTypeMemdev = "memdev"
	// DeviceTypeRegion is a region that exists before the driver starts
	// and is online as a NUMA node.
	DeviceTypeRegion = "region"
	// DeviceTypeDRAM is the system DRAM of the node.
	DeviceTypeDRAM = "dram"
	// DeviceTypeLease is the device whose claims give the lease socket to
	// containers.
	DeviceTypeLease = "lease"

	// Device attributes.
	AttrType            resourcev1.QualifiedName = "type"
	AttrSource          resourcev1.QualifiedName = "source"
	AttrSerial          resourcev1.QualifiedName = "serial"
	AttrShared          resourcev1.QualifiedName = "shared"
	AttrPersistent      resourcev1.QualifiedName = "persistent"
	AttrSize            resourcev1.QualifiedName = "size"
	AttrMemoryBlockSize resourcev1.QualifiedName = "memoryBlockSize"
	// AttrMemoryNUMANode is the NUMA node of the online memory of a
	// region. AttrMemoryNUMANodes is the list of NUMA nodes of the DRAM
	// device, in cpuset syntax.
	AttrMemoryNUMANode  resourcev1.QualifiedName = "memoryNUMANode"
	AttrMemoryNUMANodes resourcev1.QualifiedName = "memoryNUMANodes"
	// AttrNUMANode is the CPU NUMA node of a memdev, or of a region whose
	// memdevs agree on it. It is absent if the node is unknown. It is the
	// standard attribute, so a claim can match it with the devices of
	// other drivers.
	AttrNUMANode = deviceattribute.StandardDeviceAttributeNUMANode
	// AttrCoherent tells whether the hardware keeps the memory of a pool
	// device coherent between the hosts that share it. Absent means false.
	AttrCoherent resourcev1.QualifiedName = "coherent"

	// CapacityMemory is the memory capacity of a device in bytes. It
	// matches v1.ResourceMemory.
	CapacityMemory resourcev1.QualifiedName = "memory"
	// CapacityShares is the capacity of a shared device, local or pool.
	// It is published without a requestPolicy. A claim that requests no
	// shares consumes the whole value, which is exclusive use. A claim
	// that requests 1 gets one share.
	CapacityShares resourcev1.QualifiedName = "shares"
	// SharesUnlimited is the shares value of local shared devices and of
	// the fake pool. It is the largest number of claims that can hold a
	// device at a time. It is a bound of the model, not a hardware limit.
	SharesUnlimited = 1000000

	// DeviceClasses of the driver. These are the names that its Helm chart
	// installs.
	ClassLocal = "cxl-local"
	// ClassLocalShared selects local memdevs that the driver
	// configuration declares as shared.
	ClassLocalShared = "cxl-local-shared"
	// ClassLocalPersistent selects local memdevs with persistent memory.
	ClassLocalPersistent = "cxl-local-persistent"
	ClassPool            = "cxl-pool"
	ClassPoolShared      = "cxl-pool-shared"
	// ClassPoolPersistent selects pool devices with persistent memory.
	ClassPoolPersistent = "cxl-pool-persistent"
	ClassRegion         = "cxl-region"
	ClassDRAM           = "cxl-dram"
	ClassLease          = "cxl-lease"

	// LeaseDeviceName is the name of the lease device.
	LeaseDeviceName = "lease"
	// MemdevDevicePrefix is the prefix of the device name of a local
	// memdev. The name is the prefix and the serial in lower-case hex.
	MemdevDevicePrefix = "memdev-"
	// DRAMDeviceName is the name of the DRAM device.
	DRAMDeviceName = "dram"

	// Labels and annotation of the companion claim and pod of a lease.
	LeaseLabel          = "cxl.nri.io/lease"
	RequesterUIDLabel   = "cxl.nri.io/requester-uid"
	NodeLabel           = "cxl.nri.io/node"
	RequesterAnnotation = "cxl.nri.io/requester" // <namespace>/<pod>/<container>
)

// The contract between the pool driver and a pool controller is in
// docs/memory/cxl/pool.md. The controller attaches the device of an
// allocation result to the host of the node of the allocation. Then it
// writes the condition AttachedCondition and the status data into the
// entry of the result in claim.status.devices. If the attach fails, it
// writes the condition AttachFailedCondition.

// CDIKind returns the CDI kind of the devices of a DRA driver. The kind
// has the driver name as the vendor and the class CDIClass. The resource
// manager names the kinds of its DRA drivers the same way (pkg/resmgr/dra).
func CDIKind(driver string) string {
	return driver + "/" + CDIClass
}

// AttachedCondition returns the condition that the pool controller of the
// driver sets when it has attached the device for the claim.
func AttachedCondition(driver string) string {
	return driver + "/Attached"
}

// AttachFailedCondition returns the condition that the pool controller of
// the driver sets when it could not attach the device for the claim.
func AttachFailedCondition(driver string) string {
	return driver + "/AttachFailed"
}

// PoolStatusData is the JSON of the status data of a pool device. Serial,
// shared and size are required. Shared and Size are pointers, so a reader
// can tell a missing key from false or 0. The flags are false when
// missing:
//   - Exclusive: the claim has all shares of a shared device
//   - Persistent: the device has persistent memory
//   - SingleHost: no other host has the device while the claim is
//     allocated
//   - Coherent: the writes of other hosts are visible without cache
//     maintenance
type PoolStatusData struct {
	Serial     string  `json:"serial"`
	Shared     *bool   `json:"shared"`
	Size       *uint64 `json:"size"`
	Exclusive  bool    `json:"exclusive,omitempty"`
	Persistent bool    `json:"persistent,omitempty"`
	SingleHost bool    `json:"singleHost,omitempty"`
	Coherent   bool    `json:"coherent,omitempty"`
}

// PoolDevice is the parsed status data of a pool device.
type PoolDevice struct {
	Serial     uint64
	Shared     bool
	Size       uint64
	Exclusive  bool
	Persistent bool
	SingleHost bool
	Coherent   bool
}

// ParsePoolStatusData returns the pool device that the JSON status data
// describes. It returns an error if the JSON does not parse or a required
// key is missing.
func ParsePoolStatusData(raw []byte) (*PoolDevice, error) {
	var d PoolStatusData
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("invalid device data %s: %w", string(raw), err)
	}
	if d.Serial == "" || d.Shared == nil || d.Size == nil {
		return nil, fmt.Errorf("device data %s: serial, shared and size are required", string(raw))
	}
	serial, err := api.ParseSerial(d.Serial)
	if err != nil {
		return nil, fmt.Errorf("device data: %w", err)
	}
	return &PoolDevice{Serial: serial, Shared: *d.Shared, Size: *d.Size, Exclusive: d.Exclusive, Persistent: d.Persistent,
		SingleHost: d.SingleHost, Coherent: d.Coherent}, nil
}

// PoolStatus returns the pool device that the status data of an allocation
// result describes. The data is in the entry that StatusOf finds. It
// returns an error if the result has no entry, if the entry has no data or
// if the data does not parse.
func PoolStatus(claim *resourcev1.ResourceClaim, r *resourcev1.DeviceRequestAllocationResult) (*PoolDevice, error) {
	st := StatusOf(claim, r)
	if st == nil {
		return nil, fmt.Errorf("claim status has no entry for device %s/%s (not attached by the pool controller yet?)", r.Pool, r.Device)
	}
	if st.Data == nil || len(st.Data.Raw) == 0 {
		return nil, fmt.Errorf("status of device %s/%s has no data (written by the pool controller with the Attached condition)", r.Pool, r.Device)
	}
	return ParsePoolStatusData(st.Data.Raw)
}

// StatusOf returns the entry of claim.status.devices for an allocation
// result, or nil if the claim has none. The entry has the driver, pool,
// device and share id of the result. A result without a share id matches
// an entry without one, because the API server keys the entries by device
// and share id.
func StatusOf(claim *resourcev1.ResourceClaim, r *resourcev1.DeviceRequestAllocationResult) *resourcev1.AllocatedDeviceStatus {
	for i := range claim.Status.Devices {
		st := &claim.Status.Devices[i]
		if st.Driver != r.Driver || st.Pool != r.Pool || st.Device != r.Device {
			continue
		}
		if (r.ShareID == nil) != (st.ShareID == nil) || r.ShareID != nil && *st.ShareID != string(*r.ShareID) {
			continue
		}
		return st
	}
	return nil
}

// AllocationNode returns the node that an allocation binds to, or "" if it
// binds to no single node. The scheduler writes such a binding for a device
// in the ResourceSlice of a node: a node selector with one term that has
// the matchFields requirement metadata.name In [node].
func AllocationNode(a *resourcev1.AllocationResult) string {
	ns := a.NodeSelector
	if ns == nil || len(ns.NodeSelectorTerms) != 1 {
		return ""
	}
	for _, f := range ns.NodeSelectorTerms[0].MatchFields {
		if f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && len(f.Values) == 1 {
			return f.Values[0]
		}
	}
	return ""
}
