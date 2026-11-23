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
	"testing"
)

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
