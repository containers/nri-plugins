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
	"syscall"

	logger "github.com/containers/nri-plugins/pkg/log"
)

// Event represents a udev event.
type Event struct {
	Header     string
	Subsystem  string
	Action     string
	Devpath    string
	Seqnum     string
	Properties map[string]string
	// Lost marks a loss event. It means that the kernel has dropped one
	// or more events before it. A loss event has no other data.
	Lost bool `json:",omitempty"`
}

const (
	// PropertyAction is the key for the ACTION property.
	PropertyAction = "ACTION"
	// PropertyDevpath is the key for the DEVPATH property.
	PropertyDevpath = "DEVPATH"
	// PropertySubsystem is the key for the SUBSYSTEM property.
	PropertySubsystem = "SUBSYSTEM"
	// PropertySeqnum is the key for the SEQNUM property.
	PropertySeqnum = "SEQNUM"
)

const (
	// receiveBufferSize is the socket receive buffer size that NewReader
	// asks for. The buffer is large, so the kernel can queue a flood of
	// events without dropping them. The buffer uses memory only for the
	// queued events. systemd-udevd asks for the same size.
	receiveBufferSize = 128 << 20

	// maxEventSize is the EventReader's read buffer size. The kernel puts
	// at most 2 KiB of properties in an event, so an event fits in the
	// buffer.
	maxEventSize = 8192
)

var (
	log = logger.Get("udev")

	// recvfrom reads from a socket. Tests replace it with a fake.
	recvfrom = syscall.Recvfrom
)

// Reader implements an io.ReadCloser for reading raw event data from
// the udev netlink socket.
type Reader struct {
	sock     int
	closed   bool
	overflow bool
}

// NewReader creates a new io.ReadCloser for reading raw udev event data.
func NewReader() (*Reader, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_KOBJECT_UEVENT)
	if err != nil {
		return nil, fmt.Errorf("failed to create udev reader: %w", err)
	}

	// Pid 0 makes the kernel assign the port id, so that several readers
	// of one process can coexist. The process id would work for only the
	// first reader.
	addr := syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Pid:    0,
		Groups: 1,
	}

	if err := syscall.Bind(fd, &addr); err != nil {
		syscall.Close(fd) // nolint:errcheck
		return nil, fmt.Errorf("failed to bind udev reader: %w", err)
	}

	// Only a process with CAP_NET_ADMIN can use SO_RCVBUFFORCE. Other
	// processes get at most net.core.rmem_max bytes with SO_RCVBUF.
	if syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUFFORCE, receiveBufferSize) != nil {
		syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, receiveBufferSize) // nolint:errcheck
	}

	return &Reader{sock: fd}, nil
}

// Read implements the io.Reader interface. Each call reads one event. If
// the kernel has dropped events, Read first returns the events that the
// kernel queued before the drops. Then it returns 0 and no error.
func (r *Reader) Read(p []byte) (int, error) {
	for !r.closed {
		// After an overflow, the kernel drops every new event until the
		// socket receive buffer is empty. Read reports the loss only
		// after that, so the report comes after the last dropped event.
		// With MSG_DONTWAIT, a read fails with EAGAIN on an empty buffer.
		flags := 0
		if r.overflow {
			flags = syscall.MSG_DONTWAIT
		}

		n, _, err := recvfrom(r.sock, p, flags)
		switch {
		case err == syscall.ENOBUFS && r.overflow:
			// The kernel reports a new overflow only after the buffer
			// has been empty, so the previous loss is over. Report it
			// now, because new events may fill the buffer again before
			// any read finds it empty.
			log.Warnf("udev ran out of buffer space (was dropping events)")
			return 0, nil
		case err == syscall.ENOBUFS:
			r.overflow = true
		case err == syscall.EAGAIN && r.overflow:
			r.overflow = false
			log.Warnf("udev ran out of buffer space (was dropping events)")
			return 0, nil
		case err != nil:
			return 0, err
		default:
			return n, nil
		}
	}

	return 0, io.EOF
}

// Close implements the io.Closer interface.
func (r *Reader) Close() error {
	if r.closed {
		return nil
	}

	r.closed = true
	return syscall.Close(r.sock)
}

// EventReader reads udev events.
type EventReader struct {
	r   io.ReadCloser
	buf []byte
}

// NewEventReader creates a new udev event reader.
func NewEventReader() (*EventReader, error) {
	r, err := NewReader()
	if err != nil {
		return nil, err
	}

	return &EventReader{
		r:   r,
		buf: make([]byte, maxEventSize),
	}, nil
}

// NewEventReaderFromReader creates a new udev event reader from an existing
// io.ReadCloser. This can be used to generate synthetic events for testing.
// Like a Reader, r must return one event at each Read. After a loss, r
// must return 0 and no error.
func NewEventReaderFromReader(r io.ReadCloser) *EventReader {
	return &EventReader{
		r:   r,
		buf: make([]byte, maxEventSize),
	}
}

// Read reads a udev event, blocking until one is available. After a loss,
// Read returns a loss event (see Event.Lost). Read skips malformed events.
func (r *EventReader) Read() (*Event, error) {
	for {
		n, err := r.r.Read(r.buf)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return &Event{Lost: true, Properties: map[string]string{}}, nil
		}

		e, err := parseEvent(r.buf[:n])
		if err != nil {
			log.Warnf("skipping malformed udev event: %v", err)
			continue
		}
		return e, nil
	}
}

// parseEvent returns the event in the datagram b. The datagram starts with
// a header. The properties follow as KEY=VALUE strings. A NUL byte ends
// the header and each property.
func parseEvent(b []byte) (*Event, error) {
	fields := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	e := &Event{
		Header:     fields[0],
		Properties: map[string]string{},
	}

	for _, kv := range fields[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("unknown format %q", kv)
		}
		e.Properties[k] = v

		switch k {
		case PropertyAction:
			e.Action = v
		case PropertyDevpath:
			e.Devpath = v
		case PropertySubsystem:
			e.Subsystem = v
		case PropertySeqnum:
			e.Seqnum = v
		}
	}

	return e, nil
}

// Close closes the reader.
func (r *EventReader) Close() error {
	return r.r.Close()
}
