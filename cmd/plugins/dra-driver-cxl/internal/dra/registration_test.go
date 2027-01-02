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

package dra

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
)

// The OnRegistered function runs after each call in which the kubelet
// tells the plugin that it registered the plugin, and after no other call.
func TestRegistration(t *testing.T) {
	p := &Plugin{rules: SourceRules{Name: "cxl.nri.io"}}
	n := 0
	p.OnRegistered(func() { n++ })
	(*Plugin)(nil).OnRegistered(func() { t.Error("a nil plugin registered") })
	ok := func(context.Context, any) (any, error) { return "resp", nil }
	failed := func(context.Context, any) (any, error) { return nil, errors.New("failed registration process") }
	for _, tc := range []struct {
		method  string
		handler grpc.UnaryHandler
		want    int
	}{
		{registerapi.Registration_GetInfo_FullMethodName, ok, 0},
		{registerapi.Registration_NotifyRegistrationStatus_FullMethodName, failed, 0},
		{registerapi.Registration_NotifyRegistrationStatus_FullMethodName, ok, 1},
		{"/k8s.io.kubelet.pkg.apis.dra.v1.DRAPlugin/NodePrepareResources", ok, 1},
		// the kubelet restarted
		{registerapi.Registration_NotifyRegistrationStatus_FullMethodName, ok, 2},
	} {
		resp, err := p.registration(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: tc.method}, tc.handler)
		if wantResp, _ := tc.handler(context.Background(), nil); resp != wantResp || (err == nil) != (wantResp != nil) {
			t.Fatalf("%s: the interceptor changed the answer: %v, %v", tc.method, resp, err)
		}
		if n != tc.want {
			t.Fatalf("%s: %d registrations, expected %d", tc.method, n, tc.want)
		}
	}
	// no function: nothing to run
	q := &Plugin{rules: SourceRules{Name: "cxl-pool.nri.io"}}
	if _, err := q.registration(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: registerapi.Registration_NotifyRegistrationStatus_FullMethodName}, ok); err != nil {
		t.Fatal(err)
	}
}
