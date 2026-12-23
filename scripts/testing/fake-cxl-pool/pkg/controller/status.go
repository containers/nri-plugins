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

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// Condition reasons.
const (
	ReasonAttached    = "Attached"
	ReasonNoHost      = "NoHost"
	ReasonAttachError = "AttachError"
	ReasonTimeout     = "Timeout"
	ReasonConflict    = "Conflict"
	// ReasonInvalidConfig means that the result's MemoryConfig or the
	// controller's object in it is invalid.
	ReasonInvalidConfig = "InvalidConfig"
	// Event reasons.
	EventAttached     = "Attached"
	EventAttachFailed = "AttachFailed"
	EventDetached     = "Detached"
)

func (c *Controller) condAttached() string { return device.AttachedCondition(device.PoolDriverName) }
func (c *Controller) condFailed() string   { return device.AttachFailedCondition(device.PoolDriverName) }

// DeviceData is the status data of an attached device. It has the pool
// contract data that the pool driver reads and the pool server's
// attachment.
type DeviceData struct {
	device.PoolStatusData
	Host         string `json:"host"`
	HostUUID     string `json:"hostUUID,omitempty"`
	Attachment   string `json:"attachment"`
	QemuDeviceID string `json:"qemuDeviceID"`
}

// hasCondition returns the condition condType of the result's status entry
// if it is True, otherwise nil.
func hasCondition(claim *resourceapi.ResourceClaim, r resourceapi.DeviceRequestAllocationResult, condType string) *metav1.Condition {
	e := device.StatusOf(claim, &r)
	if e == nil {
		return nil
	}
	if cond := meta.FindStatusCondition(e.Conditions, condType); cond != nil && cond.Status == metav1.ConditionTrue {
		return cond
	}
	return nil
}

// attachedUpToDate returns true if the result's status entry has the
// Attached condition cond (True, same reason and message) and the device
// data.
func attachedUpToDate(claim *resourceapi.ResourceClaim, r resourceapi.DeviceRequestAllocationResult, cond metav1.Condition, data DeviceData) bool {
	old := hasCondition(claim, r, cond.Type)
	if old == nil || old.Reason != cond.Reason || old.Message != cond.Message {
		return false
	}
	e := device.StatusOf(claim, &r)
	var oldData DeviceData
	return e.Data != nil && json.Unmarshal(e.Data.Raw, &oldData) == nil && reflect.DeepEqual(oldData, data)
}

// withoutSingleHost returns the device data of the claim status entry of w
// with singleHost cleared. It returns false if the entry has no data with
// singleHost.
func withoutSingleHost(w *want) (DeviceData, bool) {
	var data DeviceData
	e := device.StatusOf(w.claim, &w.result)
	if e == nil || e.Data == nil || json.Unmarshal(e.Data.Raw, &data) != nil || !data.SingleHost {
		return data, false
	}
	data.SingleHost = false
	return data, true
}

// hasResult returns true if the claim is still allocated with the result. A
// result without a share id is not a result with one, because the claim
// status has a separate entry for each share.
func hasResult(claim *resourceapi.ResourceClaim, r resourceapi.DeviceRequestAllocationResult) bool {
	if claim.Status.Allocation == nil {
		return false
	}
	for _, x := range claim.Status.Allocation.Devices.Results {
		if x.Driver == r.Driver && x.Pool == r.Pool && x.Device == r.Device && x.Request == r.Request &&
			ptr.Equal(x.ShareID, r.ShareID) {
			return true
		}
	}
	return false
}

// setClaimDeviceStatus sets a True condition and the data in the result's
// status entry and clears the opposite condition. It works on a fresh copy
// of the claim and retries on conflict. It returns false if it wrote
// nothing, because the claim is gone, the claim is not allocated with the
// result on the same node, or the entry is up to date.
func (c *Controller) setClaimDeviceStatus(ctx context.Context, claim *resourceapi.ResourceClaim, r resourceapi.DeviceRequestAllocationResult, cond metav1.Condition, data any) (bool, error) {
	var raw []byte
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return false, err
		}
		raw = b
	}
	opposite := c.condFailed()
	if cond.Type == c.condFailed() {
		opposite = c.condAttached()
	}
	written := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		written = false
		fresh, err := c.kube.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		// The claim may be allocated again on another node. Then the data
		// belongs to the attachment on the old allocation's node.
		if fresh.UID != claim.UID || !hasResult(fresh, r) ||
			device.AllocationNode(fresh.Status.Allocation) != device.AllocationNode(claim.Status.Allocation) {
			return nil
		}
		e := device.StatusOf(fresh, &r)
		if e == nil {
			fresh.Status.Devices = append(fresh.Status.Devices, resourceapi.AllocatedDeviceStatus{
				Driver: r.Driver, Pool: r.Pool, Device: r.Device,
			})
			e = &fresh.Status.Devices[len(fresh.Status.Devices)-1]
		}
		changed := false
		if r.ShareID != nil {
			if id := string(*r.ShareID); e.ShareID == nil || *e.ShareID != id {
				e.ShareID = &id
				changed = true
			}
		}
		if meta.RemoveStatusCondition(&e.Conditions, opposite) {
			changed = true
		}
		if old := meta.FindStatusCondition(e.Conditions, cond.Type); old == nil || old.Status != cond.Status ||
			old.Reason != cond.Reason || old.Message != cond.Message {
			meta.SetStatusCondition(&e.Conditions, cond)
			changed = true
		}
		if raw != nil && (e.Data == nil || !bytes.Equal(e.Data.Raw, raw)) {
			e.Data = &runtime.RawExtension{Raw: raw}
			changed = true
		}
		if !changed {
			return nil
		}
		if e.Conditions == nil {
			e.Conditions = []metav1.Condition{}
		}
		if _, err := c.kube.ResourceV1().ResourceClaims(fresh.Namespace).UpdateStatus(ctx, fresh, metav1.UpdateOptions{}); err != nil {
			return err
		}
		written = true
		return nil
	})
	return written, err
}
