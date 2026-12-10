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

package udev

import (
	"fmt"
	"io"
	"strings"
	"testing"
)

// fakeReader returns one datagram at each Read, as a Reader does. An empty
// datagram stands for a loss, because a Reader returns 0 bytes and no
// error after a loss. At the end, fakeReader returns io.EOF.
type fakeReader struct {
	datagrams []string
}

func (f *fakeReader) Read(p []byte) (int, error) {
	if len(f.datagrams) == 0 {
		return 0, io.EOF
	}
	d := f.datagrams[0]
	f.datagrams = f.datagrams[1:]
	return copy(p, d), nil
}

func (f *fakeReader) Close() error { return nil }

// uevent returns a datagram with an "add" event for device n in the
// subsystem.
func uevent(subsystem string, n int) string {
	return fmt.Sprintf("add@/devices/%[1]s/%[2]d\x00ACTION=add\x00DEVPATH=/devices/%[1]s/%[2]d\x00"+
		"SUBSYSTEM=%[1]s\x00SEQNUM=%[2]d\x00", subsystem, n)
}

func TestMonitor(t *testing.T) {
	r := &fakeReader{datagrams: []string{
		uevent("test", 1),
		uevent("other", 2), // filtered out
		"",                 // a loss
		"add@/devices/test/3\x00NO_EQUALS_SIGN\x00", // malformed, skipped
		uevent("test", 4),
	}}
	m := &Monitor{
		r:       NewEventReaderFromReader(r),
		filters: []map[string]string{{PropertySubsystem: "test"}},
		stop:    make(chan struct{}),
	}
	events := make(chan *Event)
	m.Start(events)

	// The loop ends because the Monitor closes events after io.EOF.
	var got []string
	for e := range events {
		if e.Lost {
			got = append(got, "lost")
		} else {
			got = append(got, e.Devpath)
		}
	}
	want := "/devices/test/1, lost, /devices/test/4"
	if s := strings.Join(got, ", "); s != want {
		t.Errorf("got %q, want %q", s, want)
	}
}
