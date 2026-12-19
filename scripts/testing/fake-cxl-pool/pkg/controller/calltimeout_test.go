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

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/containers/nri-plugins/scripts/testing/fake-cxl-pool/pkg/client"
)

// TestServerCallsAreBounded checks that a server that accepts a request
// and never answers does not block the controller: every server call of
// a sync returns an error after the call timeout.
func TestServerCallsAreBounded(t *testing.T) {
	e := newEnvWith(t, func(_ *fakePool, cfg *Config) {
		cfg.CallTimeout = 100 * time.Millisecond
	})
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	// The handlers end before the server closes: cleanups run last first.
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })
	e.c.pool = client.New(hung.URL)

	hm := hostMap{}
	calls := map[string]func(context.Context) error{
		"status": func(ctx context.Context) error {
			e.c.cfg.DRAPoolName = ""
			_, err := e.c.resolvePoolName(ctx)
			return err
		},
		"hosts": func(ctx context.Context) error {
			_, err := e.c.mapNodes(ctx)
			return err
		},
		"devices": func(ctx context.Context) error { return e.c.publish(ctx, hm) },
		"attachments": func(ctx context.Context) error {
			return e.c.reconcile(ctx, hm)
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(e.ctx)
			defer cancel()
			go func() { done <- call(ctx) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("the call to a server that does not answer succeeded")
				}
			case <-time.After(5 * time.Second):
				cancel()
				t.Fatal("the call to a server that does not answer did not return")
			}
		})
	}
}
