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
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"sigs.k8s.io/yaml"

	"github.com/containers/nri-plugins/pkg/utils"
)

// Script runs the steps of an e2e test, one method for each kind of record
// of its log. Replay drives it from the records of a log, a generated test
// calls it directly. Helm values are given as YAML, pods as Pods.
type Script struct {
	t        *testing.T
	plugin   *Plugin
	h        *Harness
	host     Host // as the machine steps change it
	launched bool
	failed   bool // a launch which may fail did
	skipping string
	at       string // the record being replayed, for messages
	consts   string
	// requirePython makes a verify with no python3 skip the test, as a
	// replay checks nothing else then.
	requirePython bool
	pods          int        // created, for the names of PodSpecs
	e2e           *e2eTarget // of NewE2EScript, nil for others
	verified      int
	skipped       int
	reads         int // of the state, by the accessors of the Go assertions
	dra           *draCluster
	pending       []*pendingPod
}

// pendingPod is a pod whose claims did not fit when it was created. The
// scheduler leaves such a pod unscheduled until claimed resources are
// released, so none of its containers runs yet.
type pendingPod struct {
	ns     string
	pod    *corev1.Pod
	claims []podClaim
}

// NewScript returns a script for the plugin. A test with overrides read when
// the binary starts runs the script in a Reexec child.
func NewScript(t *testing.T, plugin *Plugin) *Script {
	// The e2e deployment enables test hints.
	t.Setenv(utils.EnvVarEnableTestAPIs, "1")
	s := &Script{t: t, plugin: plugin, dra: newDRACluster(plugin.DRADriver)}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if s.skipping != "" {
			t.Errorf("the skip of %q has no resume", s.skipping)
		}
		for _, p := range s.pending {
			t.Errorf("the claims of %s/%s never fit", p.ns, p.pod.Name)
		}
		if r := s.verifyReport(); r != "" {
			t.Log(r)
		}
	})
	return s
}

// verifyReport tells how many python assertions were verified and skipped,
// and how many reads of the state the Go assertions made, "" if a test did
// neither. A require assertion does not go through the Script, so the reads
// of the accessors are all the Script sees of the Go ones: a run with no
// python3 verifies no python assertion at all and the reads are what tells
// that it checked anything.
func (s *Script) verifyReport() string {
	r := ""
	if s.verified+s.skipped > 0 {
		noun := "assertions"
		if s.verified == 1 {
			noun = "assertion"
		}
		r = fmt.Sprintf("%d python %s verified, %d skipped", s.verified, noun, s.skipped)
	}
	if s.reads > 0 {
		noun := "reads"
		if s.reads == 1 {
			noun = "read"
		}
		if r != "" {
			r += ", "
		}
		r += fmt.Sprintf("%d Go state %s", s.reads, noun)
	}
	return r
}

// Harness is the harness of the script, nil before the first launch.
func (s *Script) Harness() *Harness {
	return s.h
}

func (s *Script) unsupported(format string, args ...any) {
	s.t.Helper()
	msg := fmt.Sprintf(format, args...)
	if s.at != "" {
		msg = s.at + ": " + msg
	}
	if r := s.verifyReport(); r != "" {
		msg += ", after " + r
	}
	s.t.Skip(msg)
}

// Launch is helm-launch of the plugin on the topology, with helm values
// files merged in order, as helm merges them.
func (s *Script) Launch(topo Topology, values ...string) {
	s.t.Helper()
	s.e2e.launch(topo, values, launchOK)
	s.launch(topo, s.helmConfig(values), launchOK)
}

// LaunchMayFail is helm-launch with expect_error=1.
func (s *Script) LaunchMayFail(topo Topology, values ...string) {
	s.t.Helper()
	s.e2e.launch(topo, values, launchMayFail)
	s.launch(topo, s.helmConfig(values), launchMayFail)
}

// LaunchFails is expect-launch-failure and the helm-launch after it.
func (s *Script) LaunchFails(topo Topology, values ...string) {
	s.t.Helper()
	s.e2e.launch(topo, values, launchFails)
	s.launch(topo, s.helmConfig(values), launchFails)
}

func (s *Script) helmConfig(values []string) *launchConfig {
	s.t.Helper()
	var files []json.RawMessage
	for _, v := range values {
		data, err := yaml.YAMLToJSON([]byte(v))
		require.NoError(s.t, err, "bad helm values")
		files = append(files, data)
	}
	cfg, env, dra, err := s.plugin.HelmConfig(files...)
	require.NoError(s.t, err, "bad helm values")
	return &launchConfig{config: cfg, env: env, draEnabled: dra}
}

// launchConfig is the configuration and the extra environment of a launch,
// with whether its configuration enables DRA.
type launchConfig struct {
	config     any
	env        map[string]string
	draEnabled bool
}

const (
	launchOK = iota
	launchMayFail
	launchFails
)

func (s *Script) launch(topo Topology, l *launchConfig, how int) {
	s.t.Helper()

	if why := s.plugin.unsupportedConfig(l.config); why != "" {
		s.unsupported("%s", why)
	}
	// Overrides read when the binary starts are those of the process.
	for _, name := range initEnvVars {
		if l.env[name] != os.Getenv(name) {
			s.unsupported("%s other than at the start of the process", name)
		}
	}
	// The plugin discovers the machine at each start, with the overrides
	// of its helm values.
	for _, name := range launchEnvVars {
		s.t.Setenv(name, l.env[name])
	}
	// The SST mock keeps its state in a directory of the test.
	s.t.Setenv("OVERRIDE_SST_STATE_DIR", s.t.TempDir())
	s.host.Caches = l.env["OVERRIDE_SYS_CACHES"]
	if s.h == nil {
		s.h = New(s.t, s.plugin, topo, s.host)
	}
	// Before the policy starts, which is when it publishes its devices.
	s.h.DRAEnabled = l.draEnabled
	s.h.Machine = NewMachine(s.t, topo, s.host)
	s.failed = false
	switch how {
	case launchFails:
		s.h.LaunchFails(l.config)
	case launchMayFail:
		s.launched = s.h.LaunchMayFail(l.config)
		s.failed = !s.launched
	default:
		s.h.Launch(l.config)
		s.launched = true
	}
}

// SetNUMA enables or disables NUMA on the kernel command line, for the next
// launch.
func (s *Script) SetNUMA(enabled bool) {
	s.t.Helper()
	s.e2e.setNUMA(enabled)
	// The node reboots, which restarts a running plugin with no launch.
	if s.launched {
		s.unsupported("changing the machine with the plugin running")
	}
	s.host.NoNUMA = !enabled
}

// SetCmdline sets the kernel command line, for the next launch. Only
// isolcpus is supported.
func (s *Script) SetCmdline(cmdline string) {
	s.t.Helper()
	s.e2e.setCmdline(cmdline)
	if s.launched {
		s.unsupported("changing the machine with the plugin running")
	}
	isolated, err := isolcpus(cmdline)
	if err != nil {
		s.unsupported("%v", err)
	}
	s.host.Isolated = isolated
}

// SyncWithRuntimePods is the Synchronize of a starting plugin, with the pods
// running in the runtime then.
func (s *Script) SyncWithRuntimePods(pods ...*Pod) {
	s.t.Helper()
	s.e2e.none()
	require.NotNil(s.t, s.h, "a sync with no policy launched")
	s.sync(s.syncPods(pods))
}

func (s *Script) syncPods(pods []*Pod) []*syncPod {
	s.t.Helper()
	var list []*syncPod
	for _, p := range pods {
		sp, err := p.syncPod()
		require.NoError(s.t, err)
		list = append(list, sp)
	}
	return list
}

func (s *Script) sync(pods []*syncPod) {
	s.t.Helper()
	for _, p := range pods {
		// A claim of a pod already running is allocated, and only the cache
		// of the policy says what it holds, which a fresh replay has not got.
		if len(p.Spec.ResourceClaims) > 0 {
			s.unsupported("a pod which already holds resource claims")
		}
		if why := s.plugin.unsupportedPod(&p.Pod); why != "" {
			s.unsupported("%s", why)
		}
	}
	s.h.syncPods(pods)
}

// Terminate is helm-terminate.
func (s *Script) Terminate() {
	s.e2e.terminate()
	s.launched = false
}

// CreateGuaranteed is create guaranteed, of the pod of the spec.
func (s *Script) CreateGuaranteed(spec PodSpec) {
	s.t.Helper()
	s.createSpec(spec, Guaranteed)
}

// CreateBurstable is create burstable, of the pod of the spec.
func (s *Script) CreateBurstable(spec PodSpec) {
	s.t.Helper()
	s.createSpec(spec, Burstable)
}

// CreateBestEffort is create besteffort, of the pod of the spec.
func (s *Script) CreateBestEffort(spec PodSpec) {
	s.t.Helper()
	s.createSpec(spec, BestEffort)
}

func (s *Script) createSpec(spec PodSpec, qos string) {
	s.t.Helper()
	name := cmp.Or(spec.Name, fmt.Sprintf("pod%d", s.pods))
	s.e2e.create(spec, qos, name)
	spec.Name = name
	pod, err := NewPod(name, spec.pod(qos)...).k8s()
	require.NoError(s.t, err)
	s.createPod(pod.Namespace, pod)
}

// CreatePod is kubectl create of a pod.
func (s *Script) CreatePod(name string, options ...PodOption) {
	s.t.Helper()
	pod, err := NewPod(name, options...).k8s()
	require.NoError(s.t, err)
	s.e2e.createPod(pod)
	s.createPod(pod.Namespace, pod)
}

// createPod creates a pod in the namespace, unless the pod has its own.
func (s *Script) createPod(ns string, p *corev1.Pod) {
	s.t.Helper()
	s.pods++
	if s.skipping != "" {
		return
	}
	if p.Kind != "" && p.Kind != "Pod" {
		s.unsupported("creating a %s", p.Kind)
	}
	if len(p.Spec.ResourceClaims) > 0 && s.dra.driver == "" {
		s.unsupported("a pod with resource claims, of a policy with no DRA driver")
	}
	if why := s.plugin.unsupportedPod(p); why != "" {
		s.unsupported("%s", why)
	}
	require.NotNil(s.t, s.h, "creating a pod with no policy launched")
	if s.failed {
		s.unsupported("creating a pod after a launch which failed")
	}
	ns = cmp.Or(p.Namespace, ns)
	// The claims of a pod are created when it is admitted, from the
	// templates as they are then, and a cluster keeps them whatever becomes
	// of those templates afterwards. So they are created once here and kept
	// with the pod, rather than built again each time a pod which waits is
	// retried.
	claims, err := s.dra.podClaims(ns, p)
	if err != nil {
		s.unsupported("%v", err)
	}
	if !s.startPod(ns, p, claims) {
		Log.Infof("===== %s/%s stays pending, its claims do not fit", ns, p.Name)
		s.pending = append(s.pending, &pendingPod{ns: ns, pod: p, claims: claims})
	}
}

// startPod allocates the claims of a pod and starts its containers. It tells
// whether the claims fit: a pod whose claims do not is left unscheduled, the
// way the scheduler leaves it, with none of its containers running.
func (s *Script) startPod(ns string, p *corev1.Pod, claims []podClaim) bool {
	s.t.Helper()

	fits, err := s.dra.allocate(s.h.Owner.Devices(), claims)
	require.NoError(s.t, err, "failed to allocate the claims of %s/%s", ns, p.Name)
	if !fits {
		return false
	}

	// The kubelet prepares the claims of a pod before it creates any of its
	// containers, and the policy resolves the claims of a container once,
	// when it allocates resources for it.
	for _, pc := range claims {
		s.h.PrepareClaim(pc.claim, s.dra.results(pc.claim))
	}
	s.dra.own(ns, p.Name, claims)
	s.h.CreateFromPod(ns, p, s.dra.containerDevices(p, claims))
	return true
}

// startPending starts the pods waiting for their claims to fit, in the order
// they were created, up to the first which still does not fit. A cluster's
// scheduler would go on past that one, but the order claims are allocated in
// is what the log of the e2e test recorded.
func (s *Script) startPending() {
	s.t.Helper()

	for len(s.pending) > 0 {
		p := s.pending[0]
		if !s.startPod(p.ns, p.pod, p.claims) {
			return
		}
		s.pending = s.pending[1:]
	}
}

// dropPending forgets the pods in the namespace which are waiting for their
// claims to fit, as a deletion of them does.
func (s *Script) dropPending(ns string, deleted func(string) bool) {
	s.pending = slices.DeleteFunc(s.pending, func(p *pendingPod) bool {
		return p.ns == ns && deleted(p.pod.Name)
	})
}

// CreateDeviceClass is kubectl create of the DRA DeviceClass of the YAML,
// which the device requests of a claim select devices through.
func (s *Script) CreateDeviceClass(y string) {
	s.t.Helper()
	s.e2e.refuse("CreateDeviceClass has no e2e form")
	class := &resourceapi.DeviceClass{}
	require.NoError(s.t, yaml.UnmarshalStrict([]byte(y), class), "bad DeviceClass")
	s.createDeviceClass(class)
}

func (s *Script) createDeviceClass(class *resourceapi.DeviceClass) {
	s.t.Helper()
	if s.skipping != "" {
		return
	}
	if s.dra.driver == "" {
		s.unsupported("a DeviceClass, of a policy with no DRA driver")
	}
	Log.Infof("===== create DeviceClass %s", class.Name)
	s.dra.addClass(class)
}

// CreateClaimTemplate is kubectl create of the DRA ResourceClaimTemplate of
// the YAML, in the namespace, which the claims of a pod naming it are created
// from.
func (s *Script) CreateClaimTemplate(ns, y string) {
	s.t.Helper()
	s.e2e.refuse("CreateClaimTemplate has no e2e form")
	tmpl := &resourceapi.ResourceClaimTemplate{}
	require.NoError(s.t, yaml.UnmarshalStrict([]byte(y), tmpl), "bad ResourceClaimTemplate")
	s.createClaimTemplate(ns, tmpl)
}

func (s *Script) createClaimTemplate(ns string, tmpl *resourceapi.ResourceClaimTemplate) {
	s.t.Helper()
	if s.skipping != "" {
		return
	}
	if s.dra.driver == "" {
		s.unsupported("a ResourceClaimTemplate, of a policy with no DRA driver")
	}
	ns = cmp.Or(tmpl.Namespace, ns)
	Log.Infof("===== create ResourceClaimTemplate %s/%s", ns, tmpl.Name)
	s.dra.addTemplate(ns, tmpl)
}

// DeletePods is kubectl delete of pods in the namespace. Pods not there are
// left alone.
func (s *Script) DeletePods(ns string, names ...string) {
	s.t.Helper()
	s.e2e.deletePods(ns, names)
	s.deletePods(ns, names...)
}

func (s *Script) deletePods(ns string, names ...string) {
	s.t.Helper()
	if s.h == nil || s.skipping != "" {
		return
	}
	ns = canonicalNamespace(ns)
	s.dropPending(ns, func(name string) bool { return slices.Contains(names, name) })
	for _, name := range names {
		if pod, ok := s.h.Pods[name]; ok && canonicalNamespace(pod.GetNamespace()) == ns {
			s.h.DeletePods(name)
			// The kubelet unprepares the claims of a pod once its containers
			// have stopped, and a claim of a template is the pod's own.
			s.h.ReleaseClaims(s.dra.release(ns, name)...)
		}
	}
	s.startPending()
}

// DeleteAllPodsIn is kubectl delete of all the pods in the namespace.
func (s *Script) DeleteAllPodsIn(ns string) {
	s.t.Helper()
	s.e2e.deleteAll(ns)
	if s.h == nil || s.skipping != "" {
		return
	}
	ns = canonicalNamespace(ns)
	s.dropPending(ns, func(string) bool { return true })
	var names []string
	for name, pod := range s.h.Pods {
		if canonicalNamespace(pod.GetNamespace()) == ns {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	s.deletePods(ns, names...)
}

// ResizeContainer is an in-place resize of the resources of a container of
// a pod, which the runtime gives the policy as a resource update. With no
// plugin running, the step does nothing: the runtime applies the resize
// without the policy, and the pods of the next SyncWithRuntimePods have the
// new size. A resize which the policy refuses is tried again after later
// steps, see Harness.ResizeContainer.
func (s *Script) ResizeContainer(ns, pod, ctr string, res Resources) {
	s.t.Helper()
	if s.h == nil || s.skipping != "" {
		// With no state to compare, a resize is recorded as one which
		// moves the cpuset: the e2e test then waits for a cpuset which
		// may not change, which fails loudly, rather than being refused.
		s.e2e.resize(ns, pod, ctr, res, true)
		return
	}
	if !s.launched {
		s.e2e.refuse("a resize with no plugin running, which leaves the cpuset as it is")
		return
	}
	ns = canonicalNamespace(ns)
	p, ok := s.h.Pods[pod]
	require.True(s.t, ok && canonicalNamespace(p.GetNamespace()) == ns, "no pod %s/%s to resize", ns, pod)
	// The allocation is read through the harness rather than through CPUs,
	// which counts a Go state read of an assertion.
	before, _ := s.h.Allowed(ctr)
	// A refused resize is no failure of the test: the pod shows the error,
	// and the kubelet retries the resize, as the harness does.
	_ = s.h.ResizeContainer(pod, ctr, res)
	after, _ := s.h.Allowed(ctr)
	s.e2e.resize(ns, pod, ctr, res, !before.Equals(after))
}

// Consts is the py_consts code for the verify expressions after it.
func (s *Script) Consts(code string) {
	s.e2e.consts(code)
	s.consts = code
}

// VerifyPy is verify of a python expression which held in the e2e test.
func (s *Script) VerifyPy(expr string) {
	s.t.Helper()
	s.e2e.verifyPy(expr)
	s.verify(expr, true)
}

// verify checks that the expression holds in the replay exactly when it held
// in the e2e test, and that the accessors give the state python saw. An
// expression is skipped with no python3, or with names the replay does not
// provide.
func (s *Script) verify(expr string, held bool) {
	s.t.Helper()
	if s.skipping != "" {
		s.skipped++
		return
	}
	require.NotNil(s.t, s.h, "a verify with no policy launched")
	ok, state, snap, err := s.h.evalVerify(expr, s.consts)
	if errors.Is(err, errNoPython) && s.requirePython {
		s.unsupported("%v", err)
	}
	if errors.Is(err, errNoPython) || errors.Is(err, errNoName) {
		Log.Infof("===== verify %q: skipped, %v", expr, err)
		s.skipped++
		return
	}
	require.NoError(s.t, err, "failed to evaluate %q", expr)
	s.crossCheck(state, snap)
	Log.Infof("===== verify %q: e2e held %v, replay held %v", expr, held, ok)
	require.Equal(s.t, held, ok, "%q is %v in the replay, %v in the e2e test", expr, ok, held)
	s.verified++
}

// crossCheck requires that the accessors give the state python computed, for
// every container python has one of. Both sides come from the snapshot of the
// allocations python was given, not from a second read of them: a timer of the
// policy, like the cold start of topology-aware, can change an allocation
// while python runs, and the two sides would differ with both of them right.
func (s *Script) crossCheck(state map[string]map[string][]string, snap map[string]allowed) {
	s.t.Helper()
	names := newTopoNames(s.h.Machine)
	for ctr := range state["cpus"] {
		a, ok := snap[ctr]
		require.True(s.t, ok, "%s has a python state but no allocation in the snapshot", ctr)
		st := names.state(a.cpus, a.mems)
		for _, v := range stateVars {
			want := append([]string{}, state[v][ctr]...)
			got := append([]string{}, slices.Sorted(maps.Keys(st[v]))...)
			require.Equal(s.t, want, got, "%s[%q] in Go and in python", v, ctr)
		}
	}
}

// Skip starts a block of the e2e test the replay cannot follow. The pod
// changes and assertions of the block are ignored.
func (s *Script) Skip(reason string) {
	s.t.Helper()
	s.e2e.refuse("Skip has no e2e form")
	require.Empty(s.t, s.skipping, "a skip of %q within the skip of %q", reason, s.skipping)
	Log.Infof("===== skip: %s", reason)
	s.skipping = reason
}

// ResumeWithRuntimePods ends a skipped block, with the pods running in the
// runtime then. The pods and containers gone since the skip are deleted.
func (s *Script) ResumeWithRuntimePods(pods ...*Pod) {
	s.t.Helper()
	s.e2e.none()
	s.resume(s.syncPods(pods))
}

func (s *Script) resume(pods []*syncPod) {
	s.t.Helper()
	require.NotEmpty(s.t, s.skipping, "a resume with no skip")
	if s.h != nil {
		s.forgetGone(pods)
	}
	Log.Infof("===== resume after skipping %s", s.skipping)
	s.skipping = ""
	if s.h != nil {
		s.resumePending(pods)
	}
}

// forgetGone deletes the pods and stops the containers which the skipped
// block removed, and gives up the claims of the pods it deletes: the kubelet
// unprepares the claims of a pod once its containers have stopped, and the
// block stopped them.
func (s *Script) forgetGone(pods []*syncPod) {
	s.t.Helper()
	for _, gone := range s.h.forgetGone(pods) {
		ns := canonicalNamespace(gone.Namespace)
		s.h.ReleaseClaims(s.dra.release(ns, gone.Name)...)
	}
}

// resumePending reconciles the pods waiting for their claims with the pods
// running in the runtime after a skipped block. A pod which waits runs no
// container, so the snapshot cannot tell one the block deleted from one
// which is still waiting: the pods it does list are running, so those are
// started, with the devices the claims released by the resume gave up, and
// the rest are forgotten.
//
// Forgetting one which is in fact still waiting costs nothing silently: an
// assertion of the e2e test on a pod which never started fails loudly.
// Keeping one would start a pod the e2e test had deleted, which no
// assertion need notice.
func (s *Script) resumePending(pods []*syncPod) {
	s.t.Helper()
	if len(s.pending) == 0 {
		return
	}

	running := map[string]bool{}
	for _, p := range pods {
		running[canonicalNamespace(p.Namespace)+"/"+p.Name] = true
	}
	s.pending = slices.DeleteFunc(s.pending, func(p *pendingPod) bool {
		if running[canonicalNamespace(p.ns)+"/"+p.pod.Name] {
			return false
		}
		Log.Infof("===== forget %s/%s, which waited for its claims and is not running",
			p.ns, p.pod.Name)
		return true
	})
	s.startPending()
	// A pod is started whole, so the containers the snapshot does not
	// report have to be stopped. The reconciliation of the resume ran
	// before any of them existed, and it leaves the pods of the snapshot
	// alone otherwise, so running it again stops exactly those.
	s.forgetGone(pods)
}
