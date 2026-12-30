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
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

// Dump returns everything which can be reached from v as text, private
// fields included. Two states are equal if their dumps are equal, except for
// what skip leaves out: the types and the fields ("type.field") listed in it.
// A test uses Dump to check that a policy which undoes a change is exactly as
// it was before the change.
//
// The dump has no addresses. A pointer or a map gets a number in the order in
// which Dump meets it, and Dump prints only the number when it meets it again.
// So the dumps of two states are equal if their objects are connected in the
// same way, even if they are different objects.
func Dump(v any, skip ...string) string {
	var b strings.Builder
	type object struct {
		addr unsafe.Pointer
		typ  reflect.Type
	}
	numbers := map[object]int{}
	// number returns the number of the pointer or map v, and whether Dump
	// has met it before.
	number := func(v reflect.Value) (int, bool) {
		o := object{v.UnsafePointer(), v.Type()}
		n, seen := numbers[o]
		if !seen {
			n = len(numbers) + 1
			numbers[o] = n
		}
		return n, seen
	}
	var dump func(v reflect.Value, indent string)
	dump = func(v reflect.Value, indent string) {
		if slices.Contains(skip, v.Type().String()) {
			fmt.Fprintf(&b, "<%s>\n", v.Type())
			return
		}
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				fmt.Fprintf(&b, "%s nil\n", v.Type())
				return
			}
			n, seen := number(v)
			if seen {
				fmt.Fprintf(&b, "#%d\n", n)
				return
			}
			if msg, ok := reflect.NewAt(v.Type().Elem(), v.UnsafePointer()).Interface().(proto.Message); ok {
				fmt.Fprintf(&b, "#%d {%s}\n", n, prototext.MarshalOptions{}.Format(msg))
				return
			}
			fmt.Fprintf(&b, "#%d -> ", n)
			dump(v.Elem(), indent)
		case reflect.Interface:
			if v.IsNil() {
				b.WriteString("nil\n")
				return
			}
			dump(v.Elem(), indent)
		case reflect.Struct:
			fmt.Fprintf(&b, "%s{\n", v.Type())
			for i := range v.NumField() {
				name := v.Type().Field(i).Name
				fmt.Fprintf(&b, "%s  %s: ", indent, name)
				if slices.Contains(skip, v.Type().String()+"."+name) {
					b.WriteString("<skipped>\n")
					continue
				}
				dump(v.Field(i), indent+"  ")
			}
			fmt.Fprintf(&b, "%s}\n", indent)
		case reflect.Map:
			if v.IsNil() {
				b.WriteString("nil map\n")
				return
			}
			n, seen := number(v)
			if seen {
				fmt.Fprintf(&b, "#%d\n", n)
				return
			}
			keys := v.MapKeys()
			slices.SortFunc(keys, func(a, b reflect.Value) int {
				return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
			})
			fmt.Fprintf(&b, "#%d map[%d]{\n", n, len(keys))
			for _, k := range keys {
				fmt.Fprintf(&b, "%s  %v => ", indent, k)
				dump(v.MapIndex(k), indent+"  ")
			}
			fmt.Fprintf(&b, "%s}\n", indent)
		case reflect.Slice, reflect.Array:
			if v.Kind() == reflect.Slice && v.IsNil() {
				b.WriteString("nil slice\n")
				return
			}
			fmt.Fprintf(&b, "[%d]{\n", v.Len())
			for i := range v.Len() {
				b.WriteString(indent + "  ")
				dump(v.Index(i), indent+"  ")
			}
			fmt.Fprintf(&b, "%s}\n", indent)
		case reflect.Func, reflect.Chan, reflect.UnsafePointer:
			fmt.Fprintf(&b, "%s nil=%v\n", v.Type(), v.IsNil())
		default:
			fmt.Fprintf(&b, "%v\n", v)
		}
	}
	dump(reflect.ValueOf(v), "")
	return b.String()
}
