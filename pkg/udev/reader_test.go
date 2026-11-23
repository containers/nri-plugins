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
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TestReaderOverflow checks when Reader reports the losses of two
// overflows. New events fill the buffer between the overflows, so no read
// finds the buffer empty before the second overflow.
func TestReaderOverflow(t *testing.T) {
	reads := []struct {
		data string
		err  error
	}{
		{data: "a"},
		{err: syscall.ENOBUFS}, // the first overflow
		{data: "b"},            // queued before the first overflow
		{data: "c"},            // queued after the buffer was empty
		{err: syscall.ENOBUFS}, // the second overflow
		{data: "d"},
		{err: syscall.EAGAIN}, // the buffer is empty
		{data: "e"},
	}
	var flags []int
	var got []string
	defer func(f func(int, []byte, int) (int, syscall.Sockaddr, error)) { recvfrom = f }(recvfrom)
	recvfrom = func(_ int, p []byte, f int) (int, syscall.Sockaddr, error) {
		flags = append(flags, f)
		if len(reads) == 0 {
			t.Fatalf("too many reads, got %v", got)
		}
		read := reads[0]
		reads = reads[1:]
		if read.err != nil {
			return -1, nil, read.err
		}
		return copy(p, read.data), nil, nil
	}

	r := &Reader{}
	p := make([]byte, 16)
	for range 7 {
		n, err := r.Read(p)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n == 0 {
			got = append(got, "lost")
		} else {
			got = append(got, string(p[:n]))
		}
	}

	want := "a, b, c, lost, d, lost, e"
	if s := strings.Join(got, ", "); s != want {
		t.Errorf("got %q, want %q", s, want)
	}
	// Reads after an overflow do not block, until a read finds the buffer
	// empty.
	nb := syscall.MSG_DONTWAIT
	if wantFlags := []int{0, 0, nb, nb, nb, nb, nb, 0}; !slices.Equal(flags, wantFlags) {
		t.Errorf("got flags %v, want %v", flags, wantFlags)
	}
}

// Two readers of the uevents in one process coexist, because the kernel
// assigns the port id of each socket.
func TestTwoReaders(t *testing.T) {
	first, err := NewReader()
	if err != nil {
		t.Fatalf("first reader: %v", err)
	}
	defer func() { _ = first.Close() }()
	second, err := NewReader()
	if err != nil {
		t.Fatalf("second reader: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}
