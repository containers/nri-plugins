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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/dra"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/klogtest"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/leases"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/store"
	"github.com/containers/nri-plugins/pkg/cxl/config"
	"github.com/containers/nri-plugins/pkg/cxl/device"
	"github.com/containers/nri-plugins/pkg/cxl/kernel"
)

// TestDriverConfigKeys checks how the driver decodes the configuration. The
// keys are the lower-camel json tags, in JSON or YAML, from the --config
// file or from none. The driver refuses unknown keys, values of another type
// and invalid memdevs. manageMemdevs is true unless the file sets it false.
func TestDriverConfigKeys(t *testing.T) {
	cfg := &DriverConfig{IgnoreMemdevs: []string{"mem0"}, IgnoreRegions: []string{"region0"}, IgnoreNUMANodes: []int{1},
		IgnoreDRAMNodes: true, ManageMemdevs: ptr(true)}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ignoreMemdevs":["mem0"],"ignoreRegions":["region0"],"ignoreNUMANodes":[1],"ignoreDRAM":true,"manageMemdevs":true}`
	if string(data) != want {
		t.Errorf("configuration %s, expected %s", data, want)
	}
	const parseErr = "parse: error unmarshaling JSON: while decoding JSON: json: "
	const memdevErr = "not a name (mem0, cxl/mem0), major:minor (251:0) or serial in decimal or 0x hex"
	for _, tc := range []struct {
		config string
		want   string // the configuration as JSON, or the start of the error
	}{
		{"", "{}"},
		{"{}", "{}"},
		{`{"ignoreMemdevs": ["mem0"], "manageMemdevs": false}`, `{"ignoreMemdevs":["mem0"],"manageMemdevs":false}`},
		{"ignoreMemdevs: [mem0, mem1]\nignoreRegions: [region0]\nignoreNUMANodes: [1, 3]\nignoreDRAM: true\nmanageMemdevs: true",
			`{"ignoreMemdevs":["mem0","mem1"],"ignoreRegions":["region0"],"ignoreNUMANodes":[1,3],"ignoreDRAM":true,"manageMemdevs":true}`},
		{`sharedMemdevs: ["0xc100e2e1", "mem1"]`, `{"sharedMemdevs":["0xc100e2e1","mem1"]}`},
		{"ignoreDevice: [mem0]", parseErr + `unknown field "ignoreDevice"`},
		{`sharedDevice: ["0xc100e2e1"]`, parseErr + `unknown field "sharedDevice"`},
		{`sharedMemdevs: "0xc100e2e1"`, parseErr + "cannot unmarshal string into "},
		{"sharedMemdevs: [{serial: 1}]", parseErr + "cannot unmarshal object into "},
		{`sharedMemdevs: ["c100e2e1"]`, `sharedMemdevs: invalid memdev "c100e2e1": ` + memdevErr},
		{`ignoreMemdevs: ["mem0", "cxl/c100e2e1"]`, `ignoreMemdevs: invalid memdev "cxl/c100e2e1": ` + memdevErr},
	} {
		cfg, err := newDriverConfigFromString(tc.config)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			data, err := json.Marshal(cfg)
			noErr(t, err)
			got = string(data)
		}
		// The json package words the other errors.
		if got != tc.want && (err == nil || !strings.HasPrefix(got, tc.want)) {
			t.Errorf("%q: %s, expected %s", tc.config, got, tc.want)
		}
	}
	if !(&DriverConfig{}).manageMemdevs() || !(&DriverConfig{ManageMemdevs: ptr(true)}).manageMemdevs() ||
		(&DriverConfig{ManageMemdevs: ptr(false)}).manageMemdevs() {
		t.Error("manageMemdevs is not true unless set false")
	}
	file := filepath.Join(t.TempDir(), "config.yaml")
	noErr(t, os.WriteFile(file, []byte("ignoreMemdevs: [mem1]"), 0o600))
	if s, err := readConfig(file); err != nil || s != "ignoreMemdevs: [mem1]" {
		t.Errorf("the configuration file: %q, %v", s, err)
	}
	if s, err := readConfig(""); err != nil || s != "" {
		t.Errorf("no configuration: %q, %v", s, err)
	}
	_, err = readConfig(file + ".gone")
	wantErr(t, err, `configuration: open `+file+`.gone: `)
}

func TestDriverConfigDefaults(t *testing.T) {
	for _, tc := range []struct {
		config string
		want   string // fencing and steering policy, or the error
	}{
		{"{}", "allowed-mems none"},
		{"defaults: {}", "allowed-mems none"},
		{"defaults: {container: {}}", "allowed-mems none"},
		{"defaults: {container: {fencing: allowed-mems}}", "allowed-mems none"},
		{"defaults:\n  container:\n    fencing: none\n    steering: {policy: auto}", "none auto"},
		{`{"defaults": {"container": {"steering": {"policy": "first-dram", "maxStep": "1Gi"}}}}`, "allowed-mems first-dram"},
		{"defaults: {container: {fencing: hard}}", `defaults.container.fencing: invalid value "hard" (allowed-mems or none)`},
		{"defaults: {container: {steering: {policy: bogus}}}", `defaults.container.steering.policy: invalid policy "bogus" (none, auto, first-dram, first-cxl, start-interleaved, end-interleaved or waypoints)`},
		{"defaults: {container: {steering: {maxStep: 1Gi}}}", "defaults.container.steering.maxStep needs a policy other than none"},
		{"defaults: {container: {Fencing: none}}", `defaults: json: unknown field "container.Fencing"`},
		{"defaults: {device: {mode: dax}}", `defaults: json: unknown field "device"`},
		{"containerMemory: {default: none}", "parse: "},
	} {
		cfg, err := newDriverConfigFromString(tc.config)
		got := ""
		if err != nil {
			got = err.Error()
		} else {
			got = cfg.fencing() + " " + cfg.steeringPolicy()
		}
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, expected %q", tc.config, got, tc.want)
		}
	}
	cfg, err := newDriverConfigFromString("defaults: {container: {steering: {policy: auto, minStep: 64Mi}}}")
	noErr(t, err)
	if got := cfg.containerDefaults(); got.Steering == nil || got.Steering.Policy != config.PolicyAuto || got.Steering.MinStep != "64Mi" || got.Fencing != "" {
		t.Errorf("container defaults %+v", got)
	}
	if got := (&DriverConfig{}).containerDefaults(); got.Steering != nil || got.Fencing != "" {
		t.Errorf("container defaults of no defaults %+v", got)
	}
	data, err := json.Marshal(cfg)
	if err != nil || string(data) != `{"defaults":{"container":{"steering":{"minStep":"64Mi","policy":"auto"}}}}` {
		t.Errorf("configuration %s %v", data, err)
	}
}

// TestDriverConfigFSTypes checks that fsTypes defaults to erofs, that it returns a copy
// and that the driver refuses invalid or misspelt settings.
func TestDriverConfigFSTypes(t *testing.T) {
	cfg, err := newDriverConfigFromString("")
	noErr(t, err)
	if got := cfg.fsTypes(); !slices.Equal(got, []string{"erofs"}) {
		t.Fatalf("default fsTypes %v", got)
	}
	cfg.fsTypes()[0] = "x"
	if cfg.fsTypes()[0] != "erofs" || defaultFSTypes[0] != "erofs" {
		t.Fatal("fsTypes() is not a copy")
	}
	cfg, err = newDriverConfigFromString("fsTypes: [erofs, f2fs]")
	noErr(t, err)
	if got := cfg.fsTypes(); !slices.Equal(got, []string{"erofs", "f2fs"}) {
		t.Fatalf("fsTypes %v", got)
	}
	cfg, err = newDriverConfigFromString("fsTypes: []")
	noErr(t, err)
	if got := cfg.fsTypes(); got == nil || len(got) != 0 {
		t.Fatalf("empty fsTypes %#v", got)
	}
	_, err = newDriverConfigFromString("fsTypes: [ext4, Ext4]")
	wantErr(t, err, `fsTypes: invalid filesystem type "Ext4" (lower-case letters, digits, "_" and "-")`)
	_, err = newDriverConfigFromString("fsType: [ext4]")
	wantErr(t, err, `unknown field "fsType"`)
}

// TestOpenDriverStore checks that the state store is in the plugin data
// directory of cxl.nri.io.
func TestOpenDriverStore(t *testing.T) {
	dir := t.TempDir()
	config := &pluginConfig{Flags: &flags{}, KubeletPluginDir: dir}
	_, closeStore, err := openDriverStore(context.Background(), config, config.Flags, "b0")
	noErr(t, err)
	closeStore()
	if _, err := os.Stat(filepath.Join(dir, store.FileName)); err != nil {
		t.Fatal(err)
	}
}

// TestPrepareWaitsForNRI checks that a Prepare of either driver waits for
// the first NRI Synchronize, also for a claim that is prepared already. After
// nriPrepareWait it fails before it touches any device. Without an NRI plugin
// it does not wait.
func TestPrepareWaitsForNRI(t *testing.T) {
	old := nriPrepareWait
	t.Cleanup(func() { nriPrepareWait = old })
	const why = "NRI not synchronized yet: context deadline exceeded: the containers of the claims would be created before the NRI plugin sees them; kubelet retries the Prepare"
	for _, tc := range []struct {
		driver string
		claim  *resourcev1.ResourceClaim
	}{
		{device.DriverName, localClaim("u1", 16*mib)},
		{device.PoolDriverName, poolClaim("u1")},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			e := newDriverTestEnv(t)
			e.start()
			// plugin returns the claim's driver.
			plugin := func() *dra.Plugin {
				if tc.driver == device.DriverName {
					return e.d.local
				}
				return e.d.pool
			}
			prepare := func(p *dra.Plugin) kubeletplugin.PrepareResult {
				res, err := p.PrepareResourceClaims(context.Background(), []*resourcev1.ResourceClaim{tc.claim})
				if err != nil {
					return kubeletplugin.PrepareResult{Err: err}
				}
				return res[tc.claim.UID]
			}
			// waits runs a Prepare in the background and checks that it
			// waits until the NRI plugin synchronizes, then succeeds.
			waits := func() {
				t.Helper()
				nriPrepareWait = time.Minute
				p := plugin()
				done := make(chan kubeletplugin.PrepareResult, 1)
				go func() { done <- prepare(p) }()
				select {
				case res := <-done:
					t.Fatalf("did not wait for NRI: %+v", res)
				case <-time.After(50 * time.Millisecond):
				}
				e.synchronize()
				select {
				case res := <-done:
					noErr(t, res.Err)
				case <-time.After(time.Minute):
					t.Fatal("still waiting after Synchronize")
				}
				e.check("prepared u1")
			}

			nriPrepareWait = 20 * time.Millisecond
			cmds := e.commands()
			wantErr(t, prepare(plugin()).Err, why)
			if prep := e.records().Preparation(tc.driver, "u1"); prep != nil || e.commands() != cmds {
				t.Fatalf("preparation %+v, commands:\n%s", prep, strings.TrimPrefix(e.commands(), cmds))
			}
			waits()
			// A claim that is prepared already waits too.
			e.restart()
			waits()
			// There is no NRI plugin.
			e.runtime.onStart = func() error { return errors.New("no runtime") }
			e.restart()
			noErr(t, prepare(plugin()).Err)
			e.mustUnprepare(plugin(), "u1")
			e.wantClean()
		})
	}
}

// When the kubelet tells either kubelet plugin that it registered the
// plugin, the lease broker makes the kubelet sync the companion pods that
// wait for a Prepare. The test makes the kubelet's call on the plugins'
// registration sockets. The lease is one of an earlier driver process.
func TestRegistrationSyncsCompanions(t *testing.T) {
	ctx := context.Background()
	e := newDriverTestEnv(t)
	e.config.Flags.Leases = true
	const id = "0000aaaa"
	st, err := store.Open(ctx, store.Options{Dir: e.config.KubeletPluginDir, BootID: e.k.BootID()})
	noErr(t, err)
	noErr(t, st.Commit(ctx, store.Durable, func(doc *store.Document) error {
		doc.Leases = append(doc.Leases, state.Lease{ID: id, Claim: "lc1", Pod: state.PodRef{Namespace: testNS, Name: "pod", UID: "u1"},
			Container: "ctr", State: state.LeasePending, Created: time.Now().UTC(), Asked: state.LeaseAsked{Mode: state.ModeNUMA}})
		return nil
	}))
	noErr(t, st.Close())
	pods, companion := e.client.CoreV1().Pods(testNS), leases.CompanionName(id)
	_, err = pods.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: companion}}, metav1.CreateOptions{})
	noErr(t, err)
	synced := func() string {
		pod, err := pods.Get(ctx, companion, metav1.GetOptions{})
		noErr(t, err)
		return pod.Annotations["cxl.nri.io/kubelet-sync"]
	}

	e.start()
	last := synced()
	if last != "" {
		t.Fatalf("the companion pod is synced before a registration: %s", last)
	}
	for _, driver := range []string{device.DriverName, device.PoolDriverName} {
		sock := filepath.Join(e.config.KubeletPluginsRegistryDir, driver+"-reg.sock")
		conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
		noErr(t, err)
		_, err = registerapi.NewRegistrationClient(conn).NotifyRegistrationStatus(ctx, &registerapi.RegistrationStatus{PluginRegistered: true})
		noErr(t, err)
		noErr(t, conn.Close())
		for deadline := time.Now().Add(time.Minute); synced() == last; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the companion pod is not synced a minute after the registration of %s", driver)
			}
		}
		last = synced()
	}
}

// TestPublishedDevice checks that the lease broker finds the published local
// memdev of a serial, or else the device in the last list of the pool
// ResourceSlices. Without the pool driver it finds no pool device.
func TestPublishedDevice(t *testing.T) {
	e := newDriverTestEnv(t)
	e.start()
	node := &dra.Node{Publisher: e.d.publisher, Pool: e.d.pool, Watcher: e.d.watcher}
	find := publishedDevice(node)
	for _, tc := range []struct {
		serial       uint64
		driver, name string
	}{
		{localSerial, device.DriverName, dra.MemdevDeviceName(localSerial)},
		{poolSerial, device.PoolDriverName, "pooled0"},
		{0x1234, "", ""},
	} {
		driver, d := find(tc.serial)
		if driver != tc.driver || (d == nil) != (tc.name == "") || (d != nil && d.Name != tc.name) {
			t.Errorf("serial 0x%x: driver %q, device %+v", tc.serial, driver, d)
		}
	}
	node.Pool = nil
	if driver, d := find(poolSerial); d != nil {
		t.Errorf("without the pool driver: driver %q, device %+v", driver, d)
	}
}

// TestEveryPeriod checks that everyPeriod runs its pass at every period until
// it is stopped.
func TestEveryPeriod(t *testing.T) {
	stop := make(chan struct{})
	passes := make(chan struct{}, 10)
	done := make(chan struct{})
	go func() {
		everyPeriod(time.Millisecond, stop, func() { passes <- struct{}{} })
		close(done)
	}()
	for range 3 {
		select {
		case <-passes:
		case <-time.After(time.Minute):
			t.Fatal("no pass")
		}
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("not stopped")
	}
}

// TestShutdownWaitsForPass checks that Shutdown closes the store only after
// a running pass has returned, because the pass may still change devices,
// and the closed store lets another driver process start.
func TestShutdownWaitsForPass(t *testing.T) {
	running, release, closed := make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
	d := &driver{stop: make(chan struct{}), closeStore: func() { close(closed) }}
	d.startPass(time.Millisecond, func() {
		select {
		case running <- struct{}{}:
		default:
		}
		<-release
	})
	select {
	case <-running:
	case <-time.After(time.Minute):
		t.Fatal("no pass")
	}
	done := make(chan struct{})
	go func() {
		d.Shutdown()
		close(done)
	}()
	select {
	case <-closed:
		t.Fatal("the store closed while a pass runs")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("Shutdown did not return after the pass")
	}
	select {
	case <-closed:
	default:
		t.Fatal("the store is not closed")
	}
}

// fakeEvents are kernel uevents for tests.
type fakeEvents struct {
	kernel.Changes
	started, stopped bool
	stable           chan struct{}
}

func (f *fakeEvents) Start()                  { f.started = true }
func (f *fakeEvents) Stop()                   { f.stopped = true }
func (f *fakeEvents) Stable() <-chan struct{} { return f.stable }

// TestWakeOnUevents checks that one watch of the kernel objects' uevents
// wakes the waits of the engine's kernel. It gives the stable signal after
// udevStableDuration, and every stable signal makes one rescan until the
// driver stops. Without uevents the waits only poll and nothing rescans. The
// driver refuses the keys ignoreNewNodes and udevStableDuration as unknown.
func TestWakeOnUevents(t *testing.T) {
	old := newKernelEvents
	t.Cleanup(func() { newKernelEvents = old })
	ev := &fakeEvents{}
	var stable time.Duration
	newKernelEvents = func(d time.Duration) (kernelEvents, error) { stable = d; return ev, nil }
	k := &kernel.Kernel{}
	got, stop := wakeOnUevents(k)
	if !ev.started || stable != udevStableDuration || got != kernelEvents(ev) || k.Events != kernel.Events(ev) {
		t.Fatalf("events %+v, stable %v, kernel events %v", ev, stable, k.Events)
	}
	stop()
	if !ev.stopped {
		t.Fatal("not stopped")
	}
	for _, key := range []string{"ignoreNewNodes: true", "udevStableDuration: 1s", "ignoreNewMemoryDevices: true"} {
		if _, err := newDriverConfigFromString(key); err == nil {
			t.Errorf("%s accepted", key)
		}
	}
	newKernelEvents = func(time.Duration) (kernelEvents, error) { return nil, errors.New("no netlink") }
	k = &kernel.Kernel{}
	logs := klogtest.Capture(t, 3)
	got, stop = wakeOnUevents(k)
	stop()
	if got != nil || k.Events != nil {
		t.Fatalf("kernel events %v without uevents", k.Events)
	}
	// This is an error, not a warning, because nothing rescans the
	// ResourceSlice.
	if out := logs(); !strings.HasPrefix(out, "E") || !strings.Contains(out, "the ResourceSlice is not rescanned on uevents") {
		t.Fatalf("no error line in\n%s", out)
	}

	stopRescans, signals, rescans := make(chan struct{}), make(chan struct{}), make(chan struct{}, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rescanLoop(stopRescans, signals, func() { rescans <- struct{}{} })
	}()
	signals <- struct{}{}
	select {
	case <-rescans:
	case <-time.After(time.Minute):
		t.Fatal("no rescan after a stable signal")
	}
	close(stopRescans)
	<-done
	if len(rescans) != 0 {
		t.Fatalf("%d rescans more", len(rescans))
	}
	if !strings.Contains(logs(), "kernel uevents: sysfs stabilized, signaling rescan") {
		t.Fatalf("no rescan line in\n%s", logs())
	}
	// Without uevents nothing rescans.
	d := &driver{stop: make(chan struct{})}
	d.startRescans(context.Background())
}
