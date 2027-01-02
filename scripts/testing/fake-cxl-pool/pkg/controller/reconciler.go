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
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/containers/nri-plugins/pkg/cxl/config"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/client"
)

// attKey identifies an attachment: server device and host names.
type attKey struct {
	device string
	host   string
}

// want is one allocation result of the controller's driver and pool.
type want struct {
	claim  *resourceapi.ResourceClaim
	result resourceapi.DeviceRequestAllocationResult
	device string // server device name, "" if not in the pool
	node   string
	host   *api.Host // nil: the node is not a pool host
	// allShares: a shared device allocated with all of its shares
	// capacity.
	allShares bool
	// writer: a share of a shared device that the result writes with a
	// single-host filesystem (config.NeedsSingleHost).
	writer bool
	// fsType: device.fsType of the MemoryConfig of the result
	fsType string
	// singleHost: allShares or writer, attached with
	// AttachRequest.SingleHost. If the want is attached and its
	// MemoryConfig cannot be resolved, the claim status tells whether it
	// is a writer.
	singleHost bool
	// settings: where to attach, from the MemoryConfig of the result
	settings PoolSettings
	// cfgErr: the result's MemoryConfig is invalid, so the controller does
	// not attach.
	cfgErr error
}

// allShares reports whether an allocation result of a shared device
// consumes all of its shares or records no shares (no shares request). In
// both cases no other host may attach the device while it is attached for
// the claim.
func (c *Controller) allShares(r *resourceapi.DeviceRequestAllocationResult) bool {
	d, ok := c.devices[r.Device]
	if !ok || !d.Shared {
		return false
	}
	q, ok := r.ConsumedCapacity[device.CapacityShares]
	return !ok || q.Value() >= device.SharesUnlimited
}

// firstShared returns the first want that is not single-host, or nil if
// every want is single-host.
func firstShared(ws []*want) *want {
	for _, w := range ws {
		if !w.singleHost {
			return w
		}
	}
	return nil
}

// devicesCoherent tells that the hardware keeps every pool device's memory
// coherent between the hosts that share it. This holds because the devices
// of fake-cxl-pool are qemu memory backends that every host maps from the
// same host memory.
const devicesCoherent = true

// writerResult reports whether an allocation result of a shared device
// with the resolved MemoryConfig makes its attachment single-host. That
// happens for a read-write filesystem that is not a cluster filesystem on
// coherent memory.
func (c *Controller) writerResult(r *resourceapi.DeviceRequestAllocationResult, res *config.Resolved) bool {
	d, ok := c.devices[r.Device]
	if !ok || !d.Shared || res == nil {
		return false
	}
	return config.NeedsSingleHost(res.Config, devicesCoherent)
}

// anySingleHost reports whether any of the wants is single-host.
func anySingleHost(ws []*want) bool {
	for _, w := range ws {
		if w.singleHost {
			return true
		}
	}
	return false
}

// key returns the attachment key of the want.
func (w *want) key() attKey {
	if w.host == nil {
		return attKey{device: w.device}
	}
	return attKey{device: w.device, host: w.host.Name}
}

// String describes the want for logs.
func (w *want) String() string {
	return fmt.Sprintf("claim %s/%s device %s node %s", w.claim.Namespace, w.claim.Name, w.result.Device, w.node)
}

// failure is a failed attach.
type failure struct {
	reason  string
	message string
	// singleHostOnly: making an existing attachment single-host failed.
	// The wants that are not single-host keep the attachment.
	singleHostOnly bool
}

// Owner returns the attachment owner of a claim.
func (c *Controller) Owner(claimUID types.UID) string {
	return c.cfg.OwnerPrefix + "resourceclaim/" + string(claimUID)
}

// reconcile computes the desired attachments from the claims and the
// actual ones from the server. It attaches the missing ones to the hosts of
// the nodes in hm, writes the claim status and detaches the attachments
// that no claim wants.
func (c *Controller) reconcile(ctx context.Context, hm hostMap) error {
	// 1. desired
	claims, err := c.claims.List(labels.Everything())
	if err != nil {
		return err
	}
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].Namespace != claims[j].Namespace {
			return claims[i].Namespace < claims[j].Namespace
		}
		return claims[i].Name < claims[j].Name
	})
	var wants []*want
	desired := map[attKey][]*want{}
	cfgSeen := map[string]bool{}
	for _, claim := range claims {
		if claim.Status.Allocation == nil {
			continue
		}
		node := device.AllocationNode(claim.Status.Allocation)
		for _, r := range claim.Status.Allocation.Devices.Results {
			if r.Driver != device.PoolDriverName || r.Pool != c.cfg.DRAPoolName {
				continue
			}
			w := &want{claim: claim, result: r, node: node, allShares: c.allShares(&r)}
			if d, ok := c.devices[r.Device]; ok {
				w.device = d.Name
			}
			if h, ok := hm.nodeHost[node]; ok {
				w.host = &h
			}
			var res *config.Resolved
			w.settings, res, w.cfgErr = c.poolSettings(claim, &r)
			if res != nil {
				w.fsType = res.Config.DeviceSection().FSType
			}
			w.writer = c.writerResult(&r, res)
			w.singleHost = w.allShares || w.writer
			if w.cfgErr != nil {
				cfgSeen[c.logConfigError(w)] = true
				if hasCondition(claim, r, c.condAttached()) != nil {
					// attached already: a device in use is never detached,
					// and an unknown writer stays single-host
					w.cfgErr = nil
					if res == nil && singleHostData(w) != nil {
						w.singleHost = true
					}
				}
			}
			wants = append(wants, w)
			if w.device != "" && w.host != nil && w.cfgErr == nil {
				desired[w.key()] = append(desired[w.key()], w)
			}
		}
	}

	// 2. actual: the attachments of the controller's owners on the hosts of
	// its nodes. The server adopts the devices that it finds in qemu, for
	// instance after it lost its state file, and these attachments have no
	// owner. Step 3 takes over such an attachment if a claim wants it, so
	// that step 5 can detach it later. Step 3 leaves the attachments of
	// other owners as they are.
	cctx, cancel := c.callContext(ctx)
	defer cancel()
	atts, err := c.pool.Attachments(cctx, "", "")
	if err != nil {
		return fmt.Errorf("list attachments: %w", err)
	}
	actual := map[attKey]api.Attachment{}
	ownerless := map[attKey]api.Attachment{}
	foreign := map[attKey]api.Attachment{}
	for _, a := range atts {
		if _, ours := hm.hostNode[a.Host]; !ours {
			continue
		}
		k := attKey{a.Device, a.Host}
		switch {
		case strings.HasPrefix(a.Owner, c.cfg.OwnerPrefix):
			actual[k] = a
		case a.Owner == "":
			ownerless[k] = a
		default:
			foreign[k] = a
		}
	}

	// 3. attach, or set an attachment's single-host flag to the flag of
	// its claims (an attachment serves all claims of the node), or take
	// over an attachment without owner (the attach request sets the
	// controller's owner).
	// Existing attachments come first. Dropping the single-host flag of one
	// node's attachment lets the new attachments of the other nodes in
	// during the same reconcile. An adopted attachment of a writer gets the
	// flag before another node can attach the device.
	failures := map[attKey]failure{}
	existing := func(k attKey) bool {
		_, owned := actual[k]
		_, adopted := ownerless[k]
		return owned || adopted
	}
	keys := slices.SortedFunc(maps.Keys(desired), cmpAttKey)
	sort.SliceStable(keys, func(i, j int) bool { return existing(keys[i]) && !existing(keys[j]) })
	for _, k := range keys {
		if o, ok := foreign[k]; ok {
			// Another owner has attached the device to the host. An attach
			// request would change the single-host flag of that attachment,
			// and its owner may detach it at any time. So the claims fail.
			f := failure{reason: ReasonConflict, message: fmt.Sprintf("attach %s to %s: attachment %s belongs to the owner %q", k.device, k.host, o.ID, o.Owner)}
			c.logf("ERROR: %s for %s: %s", f.reason, desired[k][0], f.message)
			failures[k] = f
			continue
		}
		singleHost := anySingleHost(desired[k])
		if a, ok := actual[k]; ok && (a.State != api.AttachmentAttached || a.SingleHost == singleHost) {
			continue
		}
		w := desired[k][0]
		if singleHost {
			c.logWriter(k, desired[k])
		}
		_, exists := actual[k]
		if o, ok := ownerless[k]; ok {
			c.logf("attach %s to %s for %s: taking over attachment %s without owner (%s, adopted %v, qemu device %s)",
				k.device, k.host, w, o.ID, o.State, o.Adopted, o.QemuDeviceID)
			exists = true
		}
		a, f := c.attach(ctx, w, k, singleHost, exists, actual, desired)
		if f != nil && singleHost && f.reason == ReasonConflict {
			if _, ok := actual[k]; ok {
				// The existing attachment stays for the other wants.
				f.singleHostOnly = true
			} else if r := firstShared(desired[k]); r != nil {
				// The other wants may have a new attachment that is
				// not single-host.
				c.logf("attach %s to %s for %s: not single-host for the claims that do not need it", k.device, k.host, r)
				// Without an answer (attaching continues, or waits for
				// a detach) the other wants wait. The controller does
				// not refuse them.
				if ra, rf := c.attach(ctx, r, k, false, exists, actual, desired); rf == nil {
					a, f.singleHostOnly = ra, true
				}
			}
		}
		if f != nil {
			failures[k] = *f
		}
		if a != nil {
			actual[k] = *a
		}
	}

	// 4. status
	for _, w := range wants {
		c.writeStatus(ctx, w, actual, failures)
	}

	// 5. detach
	seen := map[string]bool{}
	for _, k := range slices.SortedFunc(maps.Keys(actual), cmpAttKey) {
		a := actual[k]
		seen[a.ID] = true
		if _, ok := desired[k]; ok {
			delete(c.attLogged, a.ID)
			continue
		}
		c.detach(ctx, a, hm, claims)
	}
	for id := range c.attLogged {
		if !seen[id] {
			delete(c.attLogged, id)
		}
	}
	for id := range c.cfgLogged {
		if !cfgSeen[id] {
			delete(c.cfgLogged, id)
		}
	}
	return nil
}

// logWriter logs the wants of a single-host attachment that are
// single-host because they write a single-host filesystem. It logs nothing
// if one of the wants has all shares of the device.
func (c *Controller) logWriter(k attKey, ws []*want) {
	for _, w := range ws {
		if w.allShares {
			return
		}
	}
	for _, w := range ws {
		if !w.writer {
			continue
		}
		fsType := w.fsType
		if fsType == "" {
			fsType = "filesystem"
		}
		c.logf("attach %s to %s for %s: single host for a read-write %s claim", k.device, k.host, w, fsType)
	}
}

// logConfigError logs the configuration error of the want once and returns the
// key of the want in cfgLogged.
func (c *Controller) logConfigError(w *want) string {
	id := string(w.claim.UID) + "/" + w.result.Request + "/" + w.result.Device
	msg := w.cfgErr.Error()
	if c.cfgLogged[id] == msg {
		return id
	}
	c.cfgLogged[id] = msg
	kept := ""
	if hasCondition(w.claim, w.result, c.condAttached()) != nil {
		kept = " (attached already, kept)"
	}
	c.logf("ERROR: claim %s/%s: request %s device %s: invalid configuration: %v%s",
		w.claim.Namespace, w.claim.Name, w.result.Request, w.result.Device, w.cfgErr, kept)
	return id
}

// cmpAttKey orders attachment keys by device, then by host.
func cmpAttKey(a, b attKey) int {
	return cmp.Or(strings.Compare(a.device, b.device), strings.Compare(a.host, b.host))
}

// attach attaches the device of a desired key. The argument exists tells
// that the device is attached already. It returns the attachment, or a
// failure, or neither if attaching continues or waits for a detach.
func (c *Controller) attach(ctx context.Context, w *want, k attKey, singleHost, exists bool, actual map[attKey]api.Attachment, desired map[attKey][]*want) (*api.Attachment, *failure) {
	owner := c.Owner(w.claim.UID)
	req := api.AttachRequest{
		Host:       k.host,
		Owner:      owner,
		Timeout:    c.cfg.AttachTimeout.String(),
		SingleHost: singleHost,
	}
	// The settings place a new attachment only. An existing attachment
	// stays where it is.
	if !exists {
		req.Slot, req.NUMANode = w.settings.Slot, w.settings.NUMANode
		if s := w.settings.String(); s != "" {
			c.debugf("attach %s to %s for %s: %s", k.device, k.host, w, s)
		}
	}
	actx, cancel := context.WithTimeout(ctx, c.cfg.AttachTimeout+10*time.Second)
	defer cancel()
	a, status, err := c.pool.Attach(actx, k.device, req)
	if err == nil {
		switch status {
		case http.StatusAccepted:
			c.logf("attach %s to %s for %s: still attaching after %s", k.device, k.host, w, c.cfg.AttachTimeout)
		case http.StatusOK:
			c.logf("attach %s to %s for %s: already attached (%s, owner %q, single host %v)", k.device, k.host, w, a.State, a.Owner, a.SingleHost)
		default:
			c.logf("attached %s to %s (node %s, slot %s, qemu device %s, owner %s, single host %v) for %s/%s",
				k.device, k.host, w.node, a.Slot.Bus, a.QemuDeviceID, owner, a.SingleHost, w.claim.Namespace, w.claim.Name)
		}
		return a, nil
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	if a.State == api.AttachmentAttaching {
		// The server does not know yet whether qemu plugged the device,
		// after a device_add without an answer for instance. It keeps the
		// attachment and decides from the next device tree of the host.
		c.logf("attach %s to %s for %s: still attaching: %v", k.device, k.host, w, err)
		return a, nil
	}
	f := &failure{reason: ReasonAttachError, message: fmt.Sprintf("attach %s to %s: %v", k.device, k.host, err)}
	switch {
	case actx.Err() != nil || strings.Contains(err.Error(), "deadline exceeded"):
		f.reason = ReasonTimeout
	case api.IsCode(err, api.CodeConflict):
		f.reason = ReasonConflict
		// An unshared device may move between the controller's nodes.
		// This reconcile detaches the old attachment, and the next one
		// attaches again. This avoids failing the new allocation. A failed
		// attachment is never detached, so there is nothing to wait for.
		for ok, oa := range actual {
			if ok.device == k.device && ok.host != k.host && oa.State != api.AttachmentFailed {
				if _, still := desired[ok]; !still {
					c.logf("attach %s to %s for %s: waiting for its detach from %s (%s)", k.device, k.host, w, ok.host, oa.State)
					return nil, nil
				}
			}
		}
	}
	c.logf("ERROR: %s for %s: %s", f.reason, w, f.message)
	return nil, f
}

// writeStatus writes Attached or AttachFailed into the claim status of the want
// if it is not there yet. It also writes the Attached device data when it
// changed, for example for a new attachment after a qemu restart.
func (c *Controller) writeStatus(ctx context.Context, w *want, actual map[attKey]api.Attachment, failures map[attKey]failure) {
	var f *failure
	switch {
	case w.cfgErr != nil:
		f = &failure{reason: ReasonInvalidConfig, message: w.cfgErr.Error()}
	case w.device == "":
		f = &failure{reason: ReasonAttachError, message: fmt.Sprintf("device %s is not in pool %s", w.result.Device, c.cfg.DRAPoolName)}
	case w.host == nil:
		f = &failure{reason: ReasonNoHost, message: fmt.Sprintf("node %q is not a host of the pool", w.node)}
	default:
		if x, ok := failures[w.key()]; ok && (w.singleHost || !x.singleHostOnly) {
			f = &x
		} else if a, ok := actual[w.key()]; ok && a.State == api.AttachmentFailed {
			// The server keeps a failed attachment until its qemu device
			// is gone or a forced detach removes it.
			f = &failure{reason: ReasonAttachError, message: fmt.Sprintf("attachment %s failed: %s", a.ID, a.Error)}
		}
	}
	if f != nil {
		// A single-host attach that conflicts leaves the claim without a
		// single-host attachment, and the node may have the device next
		// to another host. The data of an earlier attachment must not
		// promise a single host to the driver.
		var data any
		if w.singleHost && f.reason == ReasonConflict {
			if d := singleHostData(w); d != nil {
				d.SingleHost = false
				data = *d
			}
		}
		if old := hasCondition(w.claim, w.result, c.condFailed()); data == nil && old != nil && old.Message == f.message && old.Reason == f.reason {
			return
		}
		cond := metav1.Condition{Type: c.condFailed(), Status: metav1.ConditionTrue, Reason: f.reason, Message: f.message}
		c.updateStatus(ctx, w, cond, data, corev1.EventTypeWarning, EventAttachFailed)
		return
	}
	a, ok := actual[w.key()]
	if !ok || a.State != api.AttachmentAttached || (w.singleHost && !a.SingleHost) {
		if ok {
			c.debugf("%s: attachment %s is %s (single host %v, wanted %v)", w, a.ID, a.State, a.SingleHost, w.singleHost)
		}
		return
	}
	d := c.devices[w.result.Device]
	serial := a.Serial
	if serial == "" {
		serial = d.Serial
	}
	data := DeviceData{
		PoolStatusData: device.PoolStatusData{
			Serial:     strings.ToLower(serial),
			Shared:     new(d.Shared),
			Size:       new(uint64(d.Size)),
			Exclusive:  w.allShares,
			Persistent: d.Persistent,
			SingleHost: w.singleHost && a.SingleHost,
			Coherent:   devicesCoherent,
		},
		Host:         a.Host,
		HostUUID:     w.host.UUID,
		Attachment:   a.ID,
		QemuDeviceID: a.QemuDeviceID,
	}
	cond := metav1.Condition{
		Type:    c.condAttached(),
		Status:  metav1.ConditionTrue,
		Reason:  ReasonAttached,
		Message: fmt.Sprintf("%s attached to %s (slot %s)", w.result.Device, a.Host, a.Slot.Bus),
	}
	if attachedUpToDate(w.claim, w.result, cond, data) {
		return
	}
	if s := w.settings.Slot; s != "" && s != a.Slot.Bus {
		c.logf("%s: attachment %s is in slot %s, not in the configured slot %s: kept", w, a.ID, a.Slot.Bus, s)
	}
	c.updateStatus(ctx, w, cond, data, corev1.EventTypeNormal, EventAttached)
}

// updateStatus writes the condition and the data into the claim
// status of the want and records an event if the status changed.
func (c *Controller) updateStatus(ctx context.Context, w *want, cond metav1.Condition, data any, eventType, reason string) {
	written, err := c.setClaimDeviceStatus(ctx, w.claim, w.result, cond, data)
	if err != nil {
		c.logf("ERROR: status of %s: %v", w, err)
		return
	}
	if !written {
		c.debugf("status of %s: up to date or claim no longer allocated", w)
		return
	}
	c.logf("status of %s: %s=True reason %s: %s", w, cond.Type, cond.Reason, cond.Message)
	c.recorder.Event(w.claim, eventType, reason, cond.Message)
}

// detach detaches an attachment that no claim wants. It sends a detach
// request only for attachments in state attached. The server waits for a
// "detaching" attachment until the guest releases the device, and detach
// leaves a "failed" attachment alone.
func (c *Controller) detach(ctx context.Context, a api.Attachment, hm hostMap, claims []*resourceapi.ResourceClaim) {
	switch a.State {
	case api.AttachmentAttaching:
		c.debugf("detach %s: still attaching, later", a.ID)
		return
	case api.AttachmentDetaching:
		if c.attLogged[a.ID] != a.State {
			c.attLogged[a.ID] = a.State
			c.logf("detach %s: still detaching (has the guest released the device?)", a.ID)
		}
		return
	case api.AttachmentFailed:
		if st := a.State + ": " + a.Error; c.attLogged[a.ID] != st {
			c.attLogged[a.ID] = st
			c.logf("ERROR: detach %s: attachment failed: %s; not retried (the guest kept the device: see README, release before detach)", a.ID, a.Error)
		}
		return
	}
	dctx, cancel := context.WithTimeout(ctx, c.cfg.DetachTimeout+10*time.Second)
	defer cancel()
	res, status, err := c.pool.Detach(dctx, a.Device, a.Host, client.DetachOptions{Timeout: c.cfg.DetachTimeout})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		state := a.State
		if res != nil && res.State != "" {
			state = res.State
		}
		// The controller leaves a failed attachment alone.
		next := ", retrying later"
		if state == api.AttachmentFailed {
			next = ""
		}
		c.logf("ERROR: detach %s (owner %s): %v; attachment %s%s", a.ID, a.Owner, err, state, next)
		return
	}
	if status == http.StatusAccepted {
		// The server finishes the detach later, and the attachment stays
		// detaching until then.
		c.attLogged[a.ID] = api.AttachmentDetaching
		c.logf("detach %s: still detaching: the server finishes it later", a.ID)
		return
	}
	node := hm.hostNode[a.Host]
	msg := fmt.Sprintf("%s detached from %s (node %s)", a.Device, a.Host, node)
	c.logf("detached %s from %s (node %s, owner %s)", a.Device, a.Host, node, a.Owner)
	delete(c.attLogged, a.ID)
	var obj runtime.Object
	uid := strings.TrimPrefix(a.Owner, c.cfg.OwnerPrefix+"resourceclaim/")
	for _, claim := range claims {
		if string(claim.UID) == uid {
			obj = claim
			break
		}
	}
	if obj == nil && node != "" {
		if n, err := c.nodes.Get(node); err == nil {
			obj = n
		}
	}
	if obj != nil {
		c.recorder.Event(obj, corev1.EventTypeNormal, EventDetached, msg)
	}
}
