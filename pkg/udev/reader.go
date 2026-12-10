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
	"os"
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
	// Lost is true in a loss event, which tells that events were lost
	// before it. The kernel drops events when the socket receive buffer is
	// full, and the reader skips malformed events. The other fields of a
	// loss event are empty. Because the lost events can be of any kind, the
	// receiver should re-read the state that it follows.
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
	// receiveBufferSize is the socket receive buffer size that a Reader
	// requests. The kernel queues events in this buffer until they are
	// read, and drops the events that do not fit. When the kernel creates
	// a network device, it can send several events per CPU at once, and
	// each event takes about 1 KiB of the buffer. systemd-udevd requests
	// the same size. The buffer takes memory only while events are queued.
	receiveBufferSize = 128 << 20

	// maxEventSize is the largest event that an EventReader parses. The
	// header "action@devpath" and 2 KiB of properties fit in it.
	maxEventSize = 8192
)

var (
	log = logger.Get("udev")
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

	addr := syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Pid:    uint32(os.Getpid()),
		Groups: 1,
	}

	if err := syscall.Bind(fd, &addr); err != nil {
		syscall.Close(fd) // nolint:errcheck
		return nil, fmt.Errorf("failed to bind udev reader: %w", err)
	}

	// SO_RCVBUFFORCE needs CAP_NET_ADMIN. Without it, net.core.rmem_max
	// limits SO_RCVBUF.
	if syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUFFORCE, receiveBufferSize) != nil {
		syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, receiveBufferSize) // nolint:errcheck
	}

	return &Reader{sock: fd}, nil
}

// Read implements the io.Reader interface. It reads one event, and drops
// the part that does not fit in p. If the kernel dropped events, Read
// returns the events that the kernel queued before the loss, and then logs
// the loss and returns 0 and no error. Read reports the loss only when the
// queue is empty, because until then the kernel drops every new event.
func (r *Reader) Read(p []byte) (int, error) {
	for !r.closed {
		flags := syscall.MSG_TRUNC
		if r.overflow {
			flags |= syscall.MSG_DONTWAIT
		}
		n, from, err := syscall.Recvfrom(r.sock, p, flags)
		switch {
		case err == syscall.EINTR:
			continue
		case err == syscall.ENOBUFS:
			r.overflow = true
			continue
		case err == syscall.EAGAIN && r.overflow:
			r.overflow = false
			log.Warnf("lost udev events, because the socket receive buffer overflowed")
			return 0, nil
		case err != nil:
			return 0, err
		}
		// The kernel sends events with port id 0. A root process can send
		// messages to the event group too, but they are not events.
		if nl, ok := from.(*syscall.SockaddrNetlink); !ok || nl.Pid != 0 {
			continue
		}
		return min(n, len(p)), nil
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
// Like a Reader, r must return one event at each Read, or 0 and no error
// after a loss.
func NewEventReaderFromReader(r io.ReadCloser) *EventReader {
	return &EventReader{
		r:   r,
		buf: make([]byte, maxEventSize),
	}
}

// Read reads a udev event, blocking until one is available. After a loss,
// and for a malformed event, Read returns a loss event (see Event.Lost).
func (r *EventReader) Read() (*Event, error) {
	n, err := r.r.Read(r.buf)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		e, err := parseEvent(r.buf[:n])
		if err == nil {
			return e, nil
		}
		log.Warnf("skipped a malformed udev event: %v", err)
	}
	return &Event{Lost: true, Properties: map[string]string{}}, nil
}

// parseEvent returns the event in the datagram b. The datagram has the
// header "action@devpath" and the properties "KEY=VALUE", each followed by
// a NUL byte.
func parseEvent(b []byte) (*Event, error) {
	fields := strings.Split(string(b), "\x00")
	if !strings.Contains(fields[0], "@") {
		return nil, fmt.Errorf("invalid header %q", fields[0])
	}

	e := &Event{
		Header:     fields[0],
		Properties: map[string]string{},
	}
	for _, field := range fields[1:] {
		if field == "" {
			continue
		}
		k, v, ok := strings.Cut(field, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid property %q in %q", field, e.Header)
		}
		e.Properties[k] = v
	}

	e.Action = e.Properties[PropertyAction]
	e.Devpath = e.Properties[PropertyDevpath]
	e.Subsystem = e.Properties[PropertySubsystem]
	e.Seqnum = e.Properties[PropertySeqnum]

	return e, nil
}

// Close closes the reader.
func (r *EventReader) Close() error {
	return r.r.Close()
}
