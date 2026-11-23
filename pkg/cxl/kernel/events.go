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
	"sync/atomic"
	"time"

	"github.com/containers/nri-plugins/pkg/udev"
)

// Changes is a broadcast of changes. Notify closes every channel that
// Changed returned before it. The zero value is ready to use. Changes takes
// no lock.
type Changes struct {
	ch atomic.Pointer[chan struct{}]
}

// Changed returns a channel that is closed at the next Notify.
func (c *Changes) Changed() <-chan struct{} {
	for {
		if p := c.ch.Load(); p != nil {
			return *p
		}
		ch := make(chan struct{})
		if c.ch.CompareAndSwap(nil, &ch) {
			return ch
		}
	}
}

// Notify closes the channels of Changed taken before it.
func (c *Changes) Notify() {
	ch := make(chan struct{})
	if old := c.ch.Swap(&ch); old != nil {
		close(*old)
	}
}

// UdevEvents watches the uevents of the kernel objects of this package:
// NUMA nodes (add, remove), memory blocks, CXL devices, dax devices and nd
// devices. Every event wakes the waits of the Kernels that use it as their
// Events. The events of NUMA nodes, memory blocks and CXL devices also
// feed a debounced signal (Stable). It sends one signal when the events of
// a hotplug sequence have been quiet for the stable duration. Such a
// sequence is a CXL device bind, a region creation, memory onlining and
// the appearance of a NUMA node. A loss event (udev.Event.Lost) feeds
// Stable too, because the kernel may have dropped events of these objects.
type UdevEvents struct {
	monitor        *udev.Monitor
	stableDuration time.Duration
	rawEvents      chan *udev.Event
	stable         chan struct{}
	stopCh         chan struct{}
	changes        Changes
	// Logf logs the start of the watch and its problems. If Logf is nil,
	// nothing is logged.
	Logf func(format string, args ...any)
}

var _ Events = &UdevEvents{}

// stableSubsystems are the subsystems whose events feed Stable.
var stableSubsystems = map[string]bool{"node": true, "memory": true, "cxl": true}

// NewUdevEvents returns a watcher of the uevents of the kernel objects. Its
// Stable channel signals after stableDuration without events, or at every
// event if stableDuration is 0.
func NewUdevEvents(stableDuration time.Duration) (*UdevEvents, error) {
	m, err := udev.NewMonitor(
		udev.WithFilters(
			map[string]string{udev.PropertySubsystem: "node", udev.PropertyAction: "add"},
			map[string]string{udev.PropertySubsystem: "node", udev.PropertyAction: "remove"},
			map[string]string{udev.PropertySubsystem: "memory"},
			map[string]string{udev.PropertySubsystem: "cxl"},
			map[string]string{udev.PropertySubsystem: "dax"},
			map[string]string{udev.PropertySubsystem: "nd"},
		),
	)
	if err != nil {
		return nil, err
	}
	return &UdevEvents{
		monitor:        m,
		stableDuration: stableDuration,
		rawEvents:      make(chan *udev.Event, 64),
		stable:         make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
	}, nil
}

func (w *UdevEvents) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
	}
}

// Start starts the watch.
func (w *UdevEvents) Start() {
	w.monitor.Start(w.rawEvents)
	go w.dispatch()
	w.logf("udev events: started (stableDuration=%v)", w.stableDuration)
}

// Stop stops the watch.
func (w *UdevEvents) Stop() {
	close(w.stopCh)
	w.monitor.Stop() //nolint:errcheck
}

// Changed returns a channel that is closed at the next event.
func (w *UdevEvents) Changed() <-chan struct{} {
	return w.changes.Changed()
}

// Stable returns a channel that receives a signal each time the events of
// NUMA nodes, memory blocks and CXL devices have been quiet for the stable
// duration.
func (w *UdevEvents) Stable() <-chan struct{} {
	return w.stable
}

// signalStable sends the stable signal unless one is pending.
func (w *UdevEvents) signalStable() {
	select {
	case w.stable <- struct{}{}:
	default:
	}
}

// dispatch wakes the waits at every event and debounces the stable signal.
func (w *UdevEvents) dispatch() {
	var timer *time.Timer
	var timerCh <-chan time.Time
	debounce := func() {
		if w.stableDuration == 0 {
			w.signalStable()
			return
		}
		if timer == nil {
			timer = time.NewTimer(w.stableDuration)
			timerCh = timer.C
		} else {
			timer.Reset(w.stableDuration)
		}
	}
	for {
		select {
		case evt, ok := <-w.rawEvents:
			if !ok {
				if timer != nil {
					timer.Stop()
				}
				return
			}
			w.changes.Notify()
			if evt.Lost || stableSubsystems[evt.Subsystem] {
				debounce()
			}
		case <-timerCh:
			w.signalStable()
			timer = nil
			timerCh = nil
		case <-w.stopCh:
			if timer != nil {
				timer.Stop()
			}
			return
		}
	}
}
