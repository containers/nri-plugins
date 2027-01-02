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

package leases

import (
	"encoding/json"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/device"
)

// The kubelet prepares the claim of a companion through the kubelet plugin
// of the device's driver. It cannot do that while the driver is down, or
// before it has registered the plugin of a new driver process, which can
// take a few seconds. A Prepare that fails for such a reason is repeated only
// at the kubelet's next periodic sync of the pod, after a minute or more. So
// after every registration, the broker makes the kubelet sync the companions
// that wait for their Prepare.

// syncAnnotation is the annotation of a companion pod that the broker
// changes to make the kubelet sync the pod.
const syncAnnotation = "cxl.nri.io/kubelet-sync"

// KubeletRegistered tells the broker that the kubelet has registered the
// kubelet plugin of the driver, which it does after the start of the driver
// and after every restart of the kubelet. The broker syncs the waiting
// companions in the background.
func (b *Broker) KubeletRegistered(driver string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx.Err() == nil {
		// Stop takes mu before it waits for wg
		b.wg.Go(func() { b.syncCompanions(driver) })
	}
}

// companionDrivers returns the drivers that the companion of the lease l can
// get its device from. It returns none if the lease has no source, which the
// creation of the companion reports.
func (b *Broker) companionDrivers(l *state.Lease) []string {
	sources, err := b.companionSources(l)
	if err != nil {
		return nil
	}
	drivers := make([]string, 0, len(sources))
	for _, s := range sources {
		if s == state.SourcePool {
			drivers = append(drivers, b.opts.PoolDriver)
		} else {
			drivers = append(drivers, device.DriverName)
		}
	}
	return drivers
}

// syncCompanions makes the kubelet sync the companion pods that can wait
// for a Prepare of the driver, those of the leases CREATING, PENDING and
// LENDING. It changes an annotation of each pod, because the kubelet syncs a
// pod at once when its annotations change. A pod that the broker creates
// later needs no sync, because the kubelet knows the driver by then. If the
// change fails, the kubelet prepares the pod at its next periodic sync.
func (b *Broker) syncCompanions(driver string) {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{syncAnnotation: time.Now().UTC().Format(time.RFC3339Nano)},
	}})
	if err != nil {
		klog.Errorf("lease broker: annotation %s: %v", syncAnnotation, err)
		return
	}
	r := b.records()
	for i := range r.Leases {
		l := &r.Leases[i]
		waits := l.State == state.LeaseCreating || l.State == state.LeasePending || l.State == state.LeaseLending
		if !waits || l.ReleaseRequested || !slices.Contains(b.companionDrivers(l), driver) {
			continue
		}
		ctx, cancel := b.apiContext()
		_, err := b.opts.Client.CoreV1().Pods(l.Pod.Namespace).Patch(ctx, CompanionName(l.ID), types.MergePatchType, patch, metav1.PatchOptions{})
		cancel()
		switch {
		case b.ctx.Err() != nil:
			return
		case apierrors.IsNotFound(err):
		case err != nil:
			klog.Warningf("lease broker: lease %s: asking the kubelet to sync its companion pod: %v", l.ID, err)
		default:
			klog.Infof("lease broker: lease %s is %s: the kubelet registered %s, asked it to sync the companion pod", l.ID, stateName(l.State), driver)
		}
	}
}
