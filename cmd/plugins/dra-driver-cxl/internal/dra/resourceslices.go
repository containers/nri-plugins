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

package dra

import (
	"context"
	"errors"
	"maps"
	"time"

	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// resourceSliceSyncDelay is the SyncDelay of the controller of the node's
// cxl.nri.io ResourceSlices. After an informer event of a slice (someone
// else created, changed or deleted it), the controller waits this long
// before it puts the slice back as the driver publishes it.
//
// Kubelet deletes every ResourceSlice of its node when it starts, also when
// only kubelet restarts and the driver keeps running
// (k8s.io/kubernetes pkg/kubelet/cm/dra/plugin/dra_plugin_manager.go,
// NewDRAPluginManager: wipeResourceSlices of all drivers). With the default
// of 30 s (resourceslice.DefaultSyncDelay), the node would have no
// cxl.nri.io devices for up to 30 s after a kubelet restart, and claims of
// them would not schedule. One second is enough to batch the events of a
// burst and to let the informer cache catch up with deletions, because the
// node has only a few slices. Only slice events wait for the delay. The
// driver's own publishes call Update, which syncs at once.
//
// The short delay has a cost. Any other writer of a slice makes the slice
// flap about once a second instead of once in 30 s. Two driver instances on
// one node do this, and so does a Node object that is re-created while the
// driver runs, because the controller looks up the owner UID only once and
// the garbage collector deletes the slice of the old owner. The cost is
// accepted: a slice holds one pool of 128 devices at most, and each slice
// is written at most once a second.
const resourceSliceSyncDelay = time.Second

// errorLogInterval is the time during which the publisher does not log the
// same error of the slice controller again. The controller retries a failed
// write, so without this limit the publisher would log an error that the API
// server keeps returning at every retry.
const errorLogInterval = 10 * time.Minute

// startController starts the controller of the node's ResourceSlices with
// the resources res and returns it after its informer has synced or ctx has
// ended. The controller runs until ctx ends. It uses the same owner and
// names as kubeletplugin.Helper.PublishResources, but it has the SyncDelay
// resourceSliceSyncDelay, which the helper cannot set, and the publisher's
// error handler.
func (p *Publisher) startController(ctx context.Context, res *resourceslice.DriverResources) (*resourceslice.Controller, error) {
	ctx = klog.NewContext(ctx, klog.LoggerWithName(klog.FromContext(ctx), "ResourceSlice controller"))
	return resourceslice.StartController(ctx, resourceslice.Options{
		DriverName: device.DriverName,
		KubeClient: p.opts.Client,
		// The UID is found by the controller.
		Owner:        &resourceslice.Owner{APIVersion: "v1", Kind: "Node", Name: p.opts.NodeName},
		Resources:    res, // a deep copy
		SyncDelay:    ptr(resourceSliceSyncDelay),
		ErrorHandler: p.handleError,
	})
}

// handleError logs an error of the slice controller. If the API server
// dropped the nodeAllocatableResources of a device (the feature gate
// DRANodeAllocatableResources is off), it warns once and publishes the
// table without them from then on, because the controller would otherwise
// write the slice again at every publish. It logs any other error once in
// errorLogInterval. A dropped field counts as one error whether the API
// server dropped it at a create or at an update of the slice.
func (p *Publisher) handleError(ctx context.Context, err error, msg string) {
	key := msg + ": " + err.Error()
	var dropped *resourceslice.DroppedFieldsError
	if errors.As(err, &dropped) && droppedNodeAllocatable(dropped) {
		p.mu.Lock()
		first := !p.noAllocatable
		p.noAllocatable = true
		p.mu.Unlock()
		if first {
			klog.Warning("the API server drops nodeAllocatableResources (feature gate DRANodeAllocatableResources is off): " +
				"claimed memory is not accounted against the node's allocatable memory; publishing the devices without it")
		}
		return
	}
	if dropped != nil {
		key = dropped.Error()
	}
	now := time.Now()
	p.mu.Lock()
	maps.DeleteFunc(p.logged, func(_ string, at time.Time) bool { return now.Sub(at) >= errorLogInterval })
	_, seen := p.logged[key]
	if !seen {
		p.logged[key] = now
	}
	p.mu.Unlock()
	if !seen {
		klog.FromContext(ctx).Error(err, msg)
	}
}

// droppedNodeAllocatable tells whether the API server dropped the
// nodeAllocatableResources of a device of the node's slices.
func droppedNodeAllocatable(dropped *resourceslice.DroppedFieldsError) bool {
	if dropped.DesiredSlice == nil || dropped.ActualSlice == nil {
		return false
	}
	want, got := dropped.DesiredSlice.Spec.Devices, dropped.ActualSlice.Spec.Devices
	for i := range min(len(want), len(got)) {
		if len(want[i].NodeAllocatableResources) > 0 && len(got[i].NodeAllocatableResources) == 0 {
			return true
		}
	}
	return false
}

// ptr returns a pointer to v.
func ptr[T any](v T) *T {
	return &v
}
