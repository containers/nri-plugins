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

package e2eish

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"
	"k8s.io/utils/ptr"
)

type dumped struct {
	Int    int
	hidden bool
	Map    map[string]int
	Slice  []int
	Ptr    *int
	Any    any
	Msg    *wrapperspb.StringValue
	Left   *int
	Right  *int
	Ignore int
}

func TestDump(t *testing.T) {
	// Each pair differs in one thing only.
	for name, pair := range map[string][2]dumped{
		"private field":  {{hidden: false}, {hidden: true}},
		"map key":        {{Map: map[string]int{"a": 1}}, {Map: map[string]int{"b": 1}}},
		"map value":      {{Map: map[string]int{"a": 1}}, {Map: map[string]int{"a": 2}}},
		"nil and empty":  {{Map: nil}, {Map: map[string]int{}}},
		"slice element":  {{Slice: []int{1, 2}}, {Slice: []int{1, 3}}},
		"slice length":   {{Slice: []int{1}}, {Slice: []int{1, 1}}},
		"nil slice":      {{Slice: nil}, {Slice: []int{}}},
		"pointer target": {{Ptr: ptr.To(1)}, {Ptr: ptr.To(2)}},
		"nil pointer":    {{Ptr: nil}, {Ptr: ptr.To(0)}},
		"interface":      {{Any: 1}, {Any: 2}},
		"proto message":  {{Msg: wrapperspb.String("a")}, {Msg: wrapperspb.String("b")}},
	} {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, Dump(pair[0]), Dump(pair[1]))
		})
	}

	// The dump of an object does not depend on where it is. The objects
	// that share a pointer differ from the ones that have equal pointers.
	require.Equal(t, Dump(dumped{Ptr: ptr.To(1), Map: map[string]int{"a": 1}}), Dump(dumped{Ptr: ptr.To(1), Map: map[string]int{"a": 1}}))
	shared := ptr.To(1)
	require.NotEqual(t, Dump(dumped{Left: shared, Right: shared}), Dump(dumped{Left: ptr.To(1), Right: ptr.To(1)}))

	// What skip lists is left out.
	require.Equal(t, Dump(dumped{Ignore: 1}, "e2eish.dumped.Ignore"), Dump(dumped{Ignore: 2}, "e2eish.dumped.Ignore"))
	require.Equal(t, Dump(dumped{Msg: wrapperspb.String("a")}, "*wrapperspb.StringValue"), Dump(dumped{Msg: wrapperspb.String("b")}, "*wrapperspb.StringValue"))

	// A cycle ends.
	type node struct{ Next *node }
	n := &node{}
	n.Next = n
	require.NotEmpty(t, Dump(n))
}
