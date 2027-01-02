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

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	cxlapi "github.com/containers/nri-plugins/pkg/cxl/api"
	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/api"
)

// persistedState is the content of the state file.
type persistedState struct {
	Saved       time.Time         `json:"saved"`
	Devices     []persistedDevice `json:"devices,omitempty"`
	Hosts       []persistedHost   `json:"hosts,omitempty"`
	Attachments []api.Attachment  `json:"attachments,omitempty"`
}

// persistedDevice is a pool device. The server restores a device created
// over the API from it. The configuration has the static devices, and the
// server compares it with their saved properties (see checkAttachedLocked).
type persistedDevice struct {
	Name       string    `json:"name"`
	Serial     string    `json:"serial"`
	Size       int64     `json:"size"`
	Shared     bool      `json:"shared,omitempty"`
	Persistent bool      `json:"persistent,omitempty"`
	Path       string    `json:"path"`
	Static     bool      `json:"static,omitempty"`
	Created    time.Time `json:"created"`
}

// newPersistedDevice returns the saved form of a pool device.
func newPersistedDevice(d *device) persistedDevice {
	return persistedDevice{
		Name: d.Name, Serial: d.Serial, Size: d.Size, Shared: d.Shared, Persistent: d.Persistent, Path: d.Path,
		Static: d.Static, Created: d.Created,
	}
}

// memory describes the properties of the device that a VM with the device
// depends on, besides its serial.
func (pd persistedDevice) memory() string {
	return fmt.Sprintf("size %s, shared %v, persistent %v, file %s", api.FormatSize(pd.Size), pd.Shared, pd.Persistent, pd.Path)
}

type persistedHost struct {
	Name      string `json:"name"`
	UUID      string `json:"uuid,omitempty"`
	PID       int    `json:"pid,omitempty"`
	StartTime uint64 `json:"startTime,omitempty"`
	Counter   int    `json:"counter,omitempty"`
	// Unplugged are qemu device ids that may have got device_del (never
	// adopted).
	Unplugged []string `json:"unplugged,omitempty"`
}

func (s *Server) persistenceEnabled() bool {
	return s.cfg.StateFile != "" && s.cfg.StateFile != "-"
}

// loadState restores dynamic devices, hosts and attachments. Devices are
// never dropped silently: problems are logged and the device is kept. A
// device whose serial another device has, one of the configuration for
// instance, is an error: two devices of a serial would make the node
// drivers take one for the other. A configuration that does not fit the
// attachments of a running VM is an error too (see checkAttachedLocked).
// The server then does not start, and the state file and the backing files
// stay as they are for a fix of the configuration.
func (s *Server) loadState() error {
	if !s.persistenceEnabled() {
		return nil
	}
	b, err := os.ReadFile(s.cfg.StateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("state file: %w", err)
	}
	var st persistedState
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("state file %s: %w", s.cfg.StateFile, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	saved := map[string]persistedDevice{}
	for _, pd := range st.Devices {
		saved[pd.Name] = pd
		if _, ok := s.devices[pd.Name]; ok {
			if !pd.Static {
				s.logf("state: device %s is also in the config, using the config", pd.Name)
			}
			continue
		}
		if pd.Static {
			continue // removed from the configuration
		}
		sn, err := cxlapi.ParseSerial(pd.Serial)
		if err != nil {
			sn = s.serials.Next(pd.Name, pd.Shared)
			s.logf("ERROR: state: device %s: %v; kept with the new serial 0x%x", pd.Name, err, sn)
		} else if err := s.serials.Use(sn, pd.Name); err != nil {
			return fmt.Errorf("state file %s: device %s: %w", s.cfg.StateFile, pd.Name, err)
		}
		d := &device{
			Device: api.Device{
				Name:       pd.Name,
				Serial:     cxlapi.FormatSerial(sn),
				Size:       pd.Size,
				Shared:     pd.Shared,
				Persistent: pd.Persistent,
				Backend:    api.BackendFile,
				Path:       pd.Path,
				Scope:      api.ScopePool,
				Created:    pd.Created,
			},
			serial:  sn,
			dynamic: true,
		}
		if pd.Persistent {
			d.LSAPath = lsaPath(pd.Path)
		}
		s.devices[pd.Name] = d
	}
	for _, ph := range st.Hosts {
		unplugged := map[string]bool{}
		for _, id := range ph.Unplugged {
			unplugged[id] = true
		}
		s.hosts[ph.Name] = &host{
			unplugged: unplugged,
			name:      ph.Name,
			uuid:      ph.UUID,
			pid:       ph.PID,
			startTime: ph.StartTime,
			counter:   ph.Counter,
			state:     api.HostStopped,
			fromState: true,
		}
	}
	for _, a := range st.Attachments {
		// An attaching attachment is an interrupted attach. Reconcile
		// decides from the qemu device tree.
		unconfirmed := a.State == api.AttachmentAttaching
		// Qemu may have got the device_del of a detaching or failed one.
		pending := a.State == api.AttachmentDetaching || a.State == api.AttachmentFailed
		s.atts[a.ID] = &attachment{Attachment: a, unconfirmed: unconfirmed, unplugPending: pending}
	}
	if err := s.checkAttachedLocked(saved); err != nil {
		return fmt.Errorf("state file %s: %w: restore the configuration and detach the device first, or stop the VM", s.cfg.StateFile, err)
	}
	s.logf("state: loaded %s: %d devices, %d hosts, %d attachments",
		s.cfg.StateFile, len(st.Devices), len(st.Hosts), len(st.Attachments))
	return nil
}

// checkAttachedLocked returns an error if the configuration changes or
// removes a pool device that is attached to a running VM, because the qemu
// of the VM keeps the device as it was plugged. If the serial changed or
// the device was removed, another device could get the serial that the VM
// still sees. If an unshared device became shared, another VM could get
// memory that this VM uses as its own. The same could happen if
// discovery.names does not match the VM any more, because the server forgets
// the attachments of such a VM.
//
// saved has the devices of the state file. An older server did not save the
// static devices, so for such a device only the serial is checked, which
// the attachment has.
func (s *Server) checkAttachedLocked(saved map[string]persistedDevice) error {
	for _, a := range sortedAttachments(s.atts) {
		if !strings.HasPrefix(a.QemuObjectID, "fcp_") || !s.qemuMayRunLocked(a.Host) {
			continue // a local device, which no other VM can attach, or a stopped VM
		}
		if !s.vmNameKnown(a.Host) {
			return fmt.Errorf("device %s is attached to %s, but discovery.names does not match this VM any more", a.Device, a.Host)
		}
		d := s.devices[a.Device]
		if d == nil {
			return fmt.Errorf("device %s is attached to %s, but the configuration does not have it any more", a.Device, a.Host)
		}
		if sn, err := cxlapi.ParseSerial(a.Serial); err == nil && sn != d.serial {
			return fmt.Errorf("device %s is attached to %s with serial %s, the configuration gives it %s", d.Name, a.Host, a.Serial, d.Serial)
		}
		if was, ok := saved[d.Name]; ok {
			if is := newPersistedDevice(d); was.memory() != is.memory() {
				return fmt.Errorf("device %s is attached to %s with %s, the configuration gives it %s", d.Name, a.Host, was.memory(), is.memory())
			}
		}
	}
	return nil
}

// qemuMayRunLocked returns false if the qemu process that the server knows
// for the host is gone.
func (s *Server) qemuMayRunLocked(hostName string) bool {
	h := s.hosts[hostName]
	return h == nil || h.pid == 0 || s.opts.ProcessAlive(h.pid, h.startTime)
}

// saveStateLocked writes the state file atomically. It logs a failure,
// because the server and qemu keep the state that it failed to write, and
// the next save writes all of it.
func (s *Server) saveStateLocked() {
	if err := s.writeStateLocked(); err != nil {
		s.logf("ERROR: state: %v", err)
	}
}

// writeStateLocked writes the state file atomically.
func (s *Server) writeStateLocked() error {
	if !s.persistenceEnabled() {
		return nil
	}
	st := persistedState{Saved: time.Now().UTC()}
	for _, d := range sortedDevices(s.devices) {
		if d.Scope == api.ScopePool {
			st.Devices = append(st.Devices, newPersistedDevice(d))
		}
	}
	for _, h := range sortedHosts(s.hosts) {
		ph := persistedHost{Name: h.name, UUID: h.uuid, PID: h.pid, StartTime: h.startTime, Counter: h.counter}
		for id := range h.unplugged {
			ph.Unplugged = append(ph.Unplugged, id)
		}
		sort.Strings(ph.Unplugged)
		st.Hosts = append(st.Hosts, ph)
	}
	for _, a := range sortedAttachments(s.atts) {
		pa := a.Attachment
		if pa.State == api.AttachmentDetaching && !a.unplugPending {
			// The server has not sent device_del yet. After a restart, a
			// new detach sends it.
			pa.State = api.AttachmentAttached
		}
		st.Attachments = append(st.Attachments, pa)
	}
	b, err := json.MarshalIndent(&st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	dir := filepath.Dir(s.cfg.StateFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".fake-cxl-pool-state-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), s.cfg.StateFile); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
