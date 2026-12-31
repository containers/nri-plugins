// Copyright 2019 Intel Corporation. All Rights Reserved.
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

package cache

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/containers/nri-plugins/pkg/agent/podresapi"
	resmgr "github.com/containers/nri-plugins/pkg/apis/resmgr/v1alpha1"
	"github.com/containers/nri-plugins/pkg/cgroups"
	"github.com/containers/nri-plugins/pkg/kubernetes"
	libmem "github.com/containers/nri-plugins/pkg/resmgr/lib/memory"
	"github.com/containers/nri-plugins/pkg/topology"
	"github.com/containers/nri-plugins/pkg/utils"

	nri "github.com/containerd/nri/pkg/api"
	"google.golang.org/protobuf/proto"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

type MatchType int

const (
	PrefixMatch MatchType = iota
	GlobMatch

	MountHints       = "mounts"
	DeviceHints      = "devices"
	PodResourceHints = "pod-resources"
	AllHints         = "all"
	NoHints          = "none"
)

type PathList struct {
	Type  MatchType `yaml:"type"`
	Paths []string  `yaml:"paths"`
}

func (t *MatchType) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "\"prefix\"":
		*t = PrefixMatch
	case "\"glob\"":
		*t = GlobMatch
	default:
		return fmt.Errorf("invalid MatchType %s", string(data))
	}

	return nil
}

func (c *container) getAllowDenyPathList(typeStr string) *PathList {
	var (
		key   = typeStr + "." + TopologyHintsKey
		value string
		list  PathList
		ok    bool
	)

	if value, ok = c.GetEffectiveAnnotation(key); !ok {
		log.Infof("no hint %s-list annotation (%s) for %s", typeStr, key, c.PrettyName())
		return nil
	}

	if err := yaml.Unmarshal([]byte(value), &list); err != nil {
		log.Errorf("failed to parse hint %s-list (%s) for %s: %v", typeStr, key, c.PrettyName(), err)
		return nil
	}

	log.Debugf("got hint %s-list for %s: %v", typeStr, c.PrettyName(), list)

	return &list
}

func (c *container) getAllowPathList() *PathList {
	return c.getAllowDenyPathList("allow")
}

func (c *container) getDenyPathList() *PathList {
	return c.getAllowDenyPathList("deny")
}

// Create and initialize a cached container.
func (cch *cache) createContainer(nriCtr *nri.Container, opts ...InsertContainerOption) (*container, error) {
	podID := nriCtr.GetPodSandboxId()
	pod, ok := cch.Pods[podID]
	if !ok {
		return nil, cacheError("can't find cached pod %s for container %s (%s)",
			podID, nriCtr.GetId(), nriCtr.GetName())
	}

	c := &container{
		cache:        cch,
		Ctr:          nriCtr,
		Tags:         make(map[string]string),
		ctime:        time.Now(),
		PodResources: pod.GetPodResources().GetContainer(nriCtr.GetName()),

		KubeletResources: copyCPUAndMemory(nriCtr.GetLinux().GetResources()),
	}

	if c.PodResources == nil {
		log.Infof("no pod resources for container %s", c.PrettyName())
	} else {
		log.Infof("got pod resources %+v", c.PodResources)
	}

	for _, opt := range opts {
		opt(c)
	}

	c.generateTopologyHints()
	c.estimateResourceRequirements()

	c.setDefaultClasses()

	return c, nil
}

func checkAllowedAndDeniedPaths(hostPath string, allowPathList, denyPathList *PathList) bool {
	var denied bool

	// Currently we first check deny list, and then allow list
	if denyPathList != nil {
		for _, path := range denyPathList.Paths {
			var matched bool
			var err error

			if denyPathList.Type == GlobMatch {
				matched, err = filepath.Match(path, hostPath)
				if err != nil {
					log.Errorf("Malformed pattern \"%s\"", path)
					return false
				}
			} else {
				// Note that match requires pattern to match all of name, not just a substring.
				matched = strings.HasPrefix(hostPath, path)
			}

			if matched {
				log.Debugf("Deny match, removing %s from hints", path)
				denied = true
				break
			}
		}
	}

	if allowPathList != nil {
		for _, path := range allowPathList.Paths {
			var matched bool
			var err error

			if allowPathList.Type == GlobMatch {
				matched, err = filepath.Match(path, hostPath)
				if err != nil {
					log.Errorf("Malformed pattern \"%s\"", path)
					return denied
				}
			} else {
				// Note that match requires pattern to match all of name, not just a substring.
				matched = strings.HasPrefix(hostPath, path)
			}

			if matched {
				log.Debugf("Allow match, adding %s to hints", path)
				return false
			}
		}
	}

	return denied
}

func (c *container) generateTopologyHints() {
	var (
		mountHints       = true
		deviceHints      = true
		podResourceHints = true
		testHints        = utils.TestAPIsEnabled()
	)

	if preference, ok := c.GetEffectiveAnnotation(TopologyHintsKey); ok {
		if genHints, err := strconv.ParseBool(preference); err == nil {
			if !genHints {
				log.Infof("%s: automatic topology hint generation disabled", c.PrettyName())
				return
			}
		} else {
			prefList := strings.Split(preference, ",")
			if len(prefList) < 2 {
				prefList = []string{preference}
			}

			mountHints = false
			deviceHints = false
			podResourceHints = false

			for _, pref := range prefList {
				switch pref {
				case DeviceHints:
					deviceHints = true
				case MountHints:
					mountHints = true
				case PodResourceHints:
					podResourceHints = true
				case AllHints:
					mountHints = true
					deviceHints = true
					podResourceHints = true
				case NoHints:
					log.Infof("%s: automatic topology hint generation disabled", c.PrettyName())
					return
				default:
					log.Errorf("%s: invalid preference %s (annotation '%s=%s'): ignoring it",
						c.PrettyName(), pref, TopologyHintsKey, preference)
				}
			}
		}
	}

	allowPathList := c.getAllowPathList()
	denyPathList := c.getDenyPathList()

	if mountHints {
		for _, m := range c.Ctr.GetMounts() {
			readOnly := isReadOnlyMount(m)
			if hints := getTopologyHintsForMount(m.Destination, m.Source, readOnly, allowPathList, denyPathList); len(hints) > 0 {
				c.TopologyHints = topology.MergeTopologyHints(c.TopologyHints, hints)
			}
		}
	} else {
		log.Infof("automatic topology hint generation disabled for mounts")
	}

	if deviceHints {
		for _, d := range c.Ctr.GetLinux().GetDevices() {
			if !isReadOnlyDevice(c.Ctr.GetLinux().GetResources().GetDevices(), d) {
				if hints := getTopologyHintsForDevice(d.Type, d.Major, d.Minor, allowPathList, denyPathList); len(hints) > 0 {
					c.TopologyHints = topology.MergeTopologyHints(c.TopologyHints, hints)
				}
			}
		}
	} else {
		log.Infof("automatic topology hint generation disabled for devices")
	}

	if podResourceHints {
		checkDenied := func(path string) bool {
			return checkAllowedAndDeniedPaths(path, allowPathList, denyPathList)
		}

		if podRes := c.GetPodResources(); podRes != nil {
			hints := podRes.GetDeviceTopologyHints(checkDenied)
			c.TopologyHints = topology.MergeTopologyHints(c.TopologyHints, hints)
		}
	} else {
		log.Infof("automatic topology hint generation disabled for pod resources")
	}

	if testHints {
		hints := map[string]topology.Hint{}
		if value, ok := c.GetEffectiveAnnotation(TestTopologyHintsKey); ok {
			if err := yaml.Unmarshal([]byte(value), &hints); err != nil {
				log.Errorf("failed to parse test topology hints annotation for %s: %v",
					c.PrettyName(), err)
			} else {
				for _, h := range hints {
					testPath := h.Provider
					denied := checkAllowedAndDeniedPaths(testPath, allowPathList, denyPathList)
					if denied {
						log.Infof("%s: denied test topology hint %v", c.PrettyName(), h)
						continue
					}

					log.Infof("%s: injected test topology hint %v", c.PrettyName(), h)
					c.TopologyHints = topology.MergeTopologyHints(
						c.TopologyHints, map[string]topology.Hint{
							h.Provider: h,
						},
					)
				}
			}
		}
	}
}

func isReadOnlyMount(m *nri.Mount) bool {
	return slices.Contains(m.Options, "ro")
}

func isReadOnlyDevice(rules []*nri.LinuxDeviceCgroup, d *nri.LinuxDevice) bool {
	readOnly := true

	for _, r := range rules {
		rType, rMajor, rMinor := r.Type, r.GetMajor().GetValue(), r.GetMinor().GetValue()
		switch {
		case rType == "" && rMajor == 0 && rMinor == 0:
			if strings.Contains(r.Access, "w") {
				readOnly = false
			}
		case d.Type == rType && d.Major == rMajor && d.Minor == rMinor:
			if strings.Contains(r.Access, "w") {
				readOnly = false
			}
			return readOnly
		}
	}

	return readOnly
}

func (c *container) GetAnnotatedResources() (v1.ResourceRequirements, bool) {
	pod, ok := c.GetPod()
	if !ok {
		return v1.ResourceRequirements{}, false
	}

	data, ok := pod.GetAnnotation(AnnotatedResourcesKey)
	if !ok {
		return v1.ResourceRequirements{}, false
	}

	annotated := &kubernetes.AnnotatedResources{}
	if err := annotated.Unmarshal([]byte(data)); err != nil {
		log.Errorf("failed to unmarshal annotated resources for pod %s: %v",
			pod.PrettyName(), err)
		return v1.ResourceRequirements{}, false
	}

	resources, ok := annotated.Containers[c.GetName()]
	return resources, ok
}

// Estimate resource requirements using the containers cgroup parameters and QoS class.
func (c *container) estimateResourceRequirements() {
	if annotated, ok := c.GetAnnotatedResources(); ok {
		log.Infof("%s: using annotated resources %+v", c.PrettyName(), annotated)
		c.Requirements = annotated
		return
	}

	r := c.Ctr.GetLinux().GetResources()
	qosClass := c.GetQOSClass()
	oomAdj := c.Ctr.GetLinux().GetOomScoreAdj().GetValue()
	c.Requirements = estimateResourceRequirements(r, qosClass, oomAdj)
}

func (c *container) setDefaultClasses() {
	if class, ok := c.GetEffectiveAnnotation(RDTClassKey); ok {
		c.SetRDTClass(class)
	}

	if class, ok := c.GetEffectiveAnnotation(BlockIOClassKey); ok {
		c.SetBlockIOClass(class)
	}
}

func (c *container) PrettyName() string {
	if c.prettyName != "" {
		return c.prettyName
	}

	if pod, ok := c.GetPod(); ok {
		c.prettyName = pod.PrettyName()
	} else {
		c.prettyName = fmt.Sprintf("<unknown-pod %s>", c.GetPodID())
	}
	c.prettyName += "/" + c.GetName()

	return c.prettyName
}

func (c *container) GetPod() (Pod, bool) {
	if pod, ok := c.cache.Pods[c.GetPodID()]; ok {
		return pod, ok
	}
	return nil, false
}

func (c *container) GetID() string {
	return c.Ctr.GetId()
}

func (c *container) GetPodID() string {
	return c.Ctr.GetPodSandboxId()
}

func (c *container) GetName() string {
	return c.Ctr.GetName()
}

func (c *container) GetNamespace() string {
	if pod, ok := c.GetPod(); ok {
		return pod.GetNamespace()
	}
	return ""
}

func (c *container) GetCtime() time.Time {
	return c.ctime
}

func (c *container) GetCreatedAt() int64 {
	return c.Ctr.CreatedAt
}

func (c *container) UpdateState(state ContainerState) {
	c.Ctr.State = state
}

func (c *container) GetState() ContainerState {
	return c.Ctr.State
}

func (c *container) GetQOSClass() v1.PodQOSClass {
	if pod, ok := c.GetPod(); ok {
		return pod.GetQOSClass()
	}
	return ""
}

func (c *container) GetArgs() []string {
	args := make([]string, len(c.Ctr.GetArgs()))
	copy(args, c.Ctr.GetArgs())
	return args
}

func (c *container) GetLabel(key string) (string, bool) {
	value, ok := c.Ctr.GetLabels()[key]
	return value, ok
}

func (c *container) GetAnnotation(key string, objPtr any) (string, bool) {
	jsonStr, ok := c.Ctr.GetAnnotations()[key]
	if !ok {
		return "", false
	}

	if objPtr != nil {
		if err := json.Unmarshal([]byte(jsonStr), objPtr); err != nil {
			log.Errorf("failed to unmarshal annotation %s (%s) of pod %s into %T",
				key, jsonStr, c.GetID(), objPtr)
			return "", false
		}
	}

	return jsonStr, true
}

func (c *container) GetEnvList() []string {
	return slices.Clone(c.Ctr.GetEnv())
}

func (c *container) GetEnv(key string) (string, bool) {
	for _, env := range c.Ctr.GetEnv() {
		if idx := strings.IndexRune(env, '='); 0 < idx {
			k, v := env[0:idx], ""
			if idx < len(env)-1 {
				v = env[idx+1:]
			}
			if k == key {
				return v, true
			}
		}
	}
	return "", false
}

func (c *container) GetMounts() []*Mount {
	var mounts []*Mount

	for _, m := range c.Ctr.GetMounts() {
		mounts = append(mounts, &Mount{
			Destination: m.Destination,
			Source:      m.Source,
			Type:        m.Type,
			Options:     slices.Clone(m.Options),
		})
	}

	return mounts
}

func (c *container) GetDevices() []*Device {
	var devices []*Device

	for _, d := range c.Ctr.GetLinux().GetDevices() {
		devices = append(devices, &Device{
			Path:     d.Path,
			Type:     d.Type,
			Major:    d.Major,
			Minor:    d.Minor,
			FileMode: nri.FileMode(d.GetFileMode()),
			Uid:      nri.UInt32(d.Uid),
			Gid:      nri.UInt32(d.Gid),
		})
	}

	return devices
}

func (c *container) GetCDIDevices() []string {
	var names []string

	for _, d := range c.Ctr.GetCDIDevices() {
		names = append(names, d.GetName())
	}

	return names
}

func (c *container) GetResmgrLabel(key string) (string, bool) {
	value, ok := c.GetLabel(kubernetes.ResmgrKey(key))
	return value, ok
}

func (c *container) GetResmgrAnnotation(key string, objPtr any) (string, bool) {
	return c.GetAnnotation(kubernetes.ResmgrKey(key), objPtr)
}

func (c *container) GetEffectiveAnnotation(key string) (string, bool) {
	pod, ok := c.GetPod()
	if !ok {
		return "", false
	}
	return pod.GetEffectiveAnnotation(key, c.GetName())
}

func (c *container) QueryEffectiveAnnotation(key string) (string, AnnotationScope, bool) {
	pod, ok := c.GetPod()
	if !ok {
		return "", UnscopedAnnotation, false
	}
	return pod.QueryEffectiveAnnotation(key, c.GetName())
}

func (c *container) GetResourceRequirements() v1.ResourceRequirements {
	return c.Requirements
}

func (c *container) GetPodResources() *podresapi.ContainerResources {
	pod, ok := c.GetPod()
	if !ok {
		return nil
	}
	return pod.GetPodResources().GetContainer(c.GetName())
}

func (c *container) SetResourceUpdates(r *nri.LinuxResources) bool {
	// The values of a policy do not tell what the container requires, so only
	// the values of the kubelet are compared and merged.
	r = mergeNRIResources(r, c.KubeletResources)
	qosClass := c.GetQOSClass()
	oomAdj := c.Ctr.GetLinux().GetOomScoreAdj().GetValue()
	updated := estimateResourceRequirements(r, qosClass, oomAdj)

	same := true
	orig := c.Requirements

	for res, qty := range updated.Requests {
		old, ok := orig.Requests[res]
		if !ok || qty.Cmp(old) != 0 {
			same = false
			break
		}
	}
	for res, qty := range updated.Limits {
		old, ok := orig.Limits[res]
		if !ok || qty.Cmp(old) != 0 {
			same = false
			break
		}
	}

	// The update is not real if it has the requirements of the container.
	// It is not real either if it repeats the values of the kubelet, because
	// the requirements can be exact, and then the ones estimated from the
	// values can differ from them.
	realUpdate := !same && resourceValuesOf(r) != resourceValuesOf(c.KubeletResources)

	c.KubeletResources = copyCPUAndMemory(r)
	c.ResourceUpdates = nil
	if realUpdate {
		c.ResourceUpdates = &updated
		// The policy decides again which values it sets. Its cpuset stays,
		// because a resize has none.
		old := c.PolicyResources.GetCpu()
		c.PolicyResources = nil
		if old.GetCpus() != "" || old.GetMems() != "" {
			c.policyResources().Cpu.Cpus = old.GetCpus()
			c.policyResources().Cpu.Mems = old.GetMems()
		}
	}
	c.setResourceValues()

	return realUpdate
}

func (c *container) CommitResourceUpdates() {
	if c.ResourceUpdates != nil {
		c.Requirements = *c.ResourceUpdates
		c.ResourceUpdates = nil
	}
}

func (c *container) RepeatPolicyResources() {
	if c.PolicyResources == nil && c.request == nil {
		return
	}
	if req, ok := c.getPendingRequest().(*nri.ContainerUpdate); ok {
		if req.Linux == nil {
			req.Linux = &nri.LinuxContainerUpdate{}
		}
		if req.Linux.Resources == nil {
			req.Linux.Resources = &nri.LinuxResources{}
		}
		// Values that the policy set before a resize can still be pending.
		// They do not count any more, so they are replaced.
		r := c.PolicyResources.Copy()
		req.Linux.Resources.Cpu, req.Linux.Resources.Memory = r.GetCpu(), r.GetMemory()
		c.markPending(NRI)
	}
}

// policyResources returns the values that the policy has set, for changing
// them.
func (c *container) policyResources() *nri.LinuxResources {
	if c.PolicyResources == nil {
		c.PolicyResources = &nri.LinuxResources{Cpu: &nri.LinuxCPU{}, Memory: &nri.LinuxMemory{}}
	}
	return c.PolicyResources
}

// setResourceValues gives the container the values that the policy has set,
// and the values of the kubelet for the others.
func (c *container) setResourceValues() {
	r := mergeNRIResources(copyCPUAndMemory(c.PolicyResources), c.KubeletResources)
	c.ensureLinuxResourcesCPU()
	c.ensureLinuxResourcesMemory()
	cpu, mem := c.Ctr.Linux.Resources.Cpu, c.Ctr.Linux.Resources.Memory
	cpu.Shares, cpu.Quota, cpu.Period = r.Cpu.Shares, r.Cpu.Quota, r.Cpu.Period
	cpu.Cpus, cpu.Mems = r.Cpu.Cpus, r.Cpu.Mems
	mem.Limit, mem.Swap = r.Memory.Limit, r.Memory.Swap
}

// copyCPUAndMemory returns a copy of the CPU and memory resources of r.
func copyCPUAndMemory(r *nri.LinuxResources) *nri.LinuxResources {
	return (&nri.LinuxResources{Cpu: r.GetCpu(), Memory: r.GetMemory()}).Copy()
}

// resourceValues are the values that the kubelet gives a container in every
// update of its resources. The swap limit is not one of them, because the
// runtimes do not tell it to the plugins, and they also change it on their own.
type resourceValues struct {
	cpuShares, cpuQuota, cpuPeriod, memoryLimit int64
}

func resourceValuesOf(r *nri.LinuxResources) resourceValues {
	cpu, mem := r.GetCpu(), r.GetMemory()
	return resourceValues{
		cpuShares:   int64(cpu.GetShares().GetValue()),
		cpuQuota:    cpu.GetQuota().GetValue(),
		cpuPeriod:   int64(cpu.GetPeriod().GetValue()),
		memoryLimit: mem.GetLimit().GetValue(),
	}
}

// refreshResources takes the CPU and memory values which the runtime has for
// the container, and the requirements estimated from them, if the values
// differ from the cached ones. The kubelet can resize a container while the
// plugin is not running, so the cached values can be old. A value which the
// runtime does not report is left as it is.
func (c *container) refreshResources(r *nri.LinuxResources) {
	cached := copyCPUAndMemory(c.Ctr.GetLinux().GetResources())
	r = mergeNRIResources(copyCPUAndMemory(r), cached)

	if c.KubeletResources == nil {
		// The cache file is from a version that did not save which values
		// the policy had set. The policies of these versions set only CPU
		// shares, and only guaranteed containers got other shares than those
		// of their request. The quota tells the request of these containers.
		if c.GetQOSClass() == v1.PodQOSGuaranteed {
			for _, cpu := range []*nri.LinuxCPU{cached.GetCpu(), r.GetCpu()} {
				if v := QuotaToMilliCPU(cpu.GetQuota().GetValue(), int64(cpu.GetPeriod().GetValue())); v > 0 {
					cpu.Shares = nri.UInt64(MilliCPUToShares(v))
				}
			}
		}
		c.KubeletResources = cached
	}

	before, now := resourceValuesOf(cached), resourceValuesOf(r)
	if now == before {
		return
	}

	// The kubelet gives a container all these values at once. So if any of
	// them is new, all of them are from the kubelet. The cpuset is still that
	// of the policy.
	r.Cpu.Cpus, r.Cpu.Mems = "", ""
	if c.SetResourceUpdates(r) {
		c.CommitResourceUpdates()
	} else {
		c.RepeatPolicyResources()
	}
	log.Infof("%s: the runtime changed the resources while the plugin was not running: %+v -> %+v",
		c.PrettyName(), before, now)
}

func mergeNRIResources(u *nri.LinuxResources, orig *nri.LinuxResources) *nri.LinuxResources {
	log.Debugf("merging resource update %+v with fallback/orig %+v", u, orig)

	if orig == nil {
		orig = &nri.LinuxResources{}
	}
	if u.Cpu == nil {
		u.Cpu = &nri.LinuxCPU{}
	}
	if orig.Cpu != nil {
		if u.Cpu.GetShares().GetValue() == 0 {
			u.Cpu.Shares = nri.UInt64(orig.Cpu.Shares)
		}
		if u.Cpu.GetQuota().GetValue() == 0 {
			u.Cpu.Quota = nri.Int64(orig.Cpu.Quota)
		}
		if u.Cpu.GetPeriod().GetValue() == 0 {
			u.Cpu.Period = nri.UInt64(orig.Cpu.Period)
		}
		if u.Cpu.Cpus == "" {
			u.Cpu.Cpus = orig.Cpu.Cpus
		}
		if u.Cpu.Mems == "" {
			u.Cpu.Mems = orig.Cpu.Mems
		}
	}

	if u.Memory == nil {
		u.Memory = &nri.LinuxMemory{}
	}
	if orig.Memory != nil {
		if u.Memory.GetLimit().GetValue() == 0 {
			u.Memory.Limit = nri.Int64(orig.Memory.Limit)
		}
		if u.Memory.GetSwap().GetValue() == 0 {
			u.Memory.Swap = nri.Int64(orig.Memory.Swap)
		}
	}

	log.Debugf("merged resource update: %+v", u)

	return u
}

func (c *container) GetResourceUpdates() (v1.ResourceRequirements, bool) {
	if c.ResourceUpdates == nil {
		return v1.ResourceRequirements{}, false
	}

	return *c.ResourceUpdates, true
}

func (c *container) GetLinuxResources() *nri.LinuxResources {
	return c.Resources
}

func (c *container) GetLinuxScheduler() *nri.LinuxScheduler {
	return c.LinuxScheduler
}

func (c *container) GetLinuxIOPriority() *nri.LinuxIOPriority {
	return c.LinuxIOPriority
}

func (c *container) GetTopologyHints() topology.Hints {
	return c.TopologyHints
}

func (c *container) StrictTopologyHints() bool {
	value, ok := c.GetEffectiveAnnotation(StrictTopologyHintsKey)
	if !ok {
		return false
	}

	strict, err := strconv.ParseBool(value)
	if err != nil {
		log.Errorf("%s: invalid strict topology hints annotation (%q, %q): %v",
			c.PrettyName(), StrictTopologyHintsKey, value, err)
		return false
	}

	return strict
}

func (c *container) SaveResources() func() {
	// The request is any, because its type depends on the state of the
	// container.
	cloneRequest := func(r any) any {
		if msg, ok := r.(proto.Message); ok {
			return proto.Clone(msg)
		}
		return nil
	}
	resources := proto.Clone(c.Ctr.GetLinux().GetResources()).(*nri.LinuxResources)
	kubeletResources, policyResources := c.KubeletResources.Copy(), c.PolicyResources.Copy()
	requirements := c.Requirements
	updates := c.ResourceUpdates
	request := cloneRequest(c.request)
	pending := maps.Clone(c.pending)

	return func() {
		// Restore copies the saved values, so that the saved ones stay as
		// they were and restore can be called again.
		if c.Ctr.Linux != nil {
			c.Ctr.Linux.Resources = proto.Clone(resources).(*nri.LinuxResources)
		}
		c.KubeletResources, c.PolicyResources = kubeletResources.Copy(), policyResources.Copy()
		c.Requirements = requirements
		c.ResourceUpdates = updates
		c.request = cloneRequest(request)
		c.pending = maps.Clone(pending)
		if len(pending) > 0 {
			c.cache.markPending(c)
		} else {
			c.cache.clearPending(c)
		}
	}
}

// SaveResourcesOfOthers saves the resources of all containers but c. The
// function that it returns restores each container whose resources still have
// the saved values. A policy that refuses an update of c can set another
// container to the values that it already has, which leaves a needless update
// pending for it. A container with any other value has really changed, so the
// runtime needs its update.
func SaveResourcesOfOthers(cch Cache, c Container) (restoreUnchanged func()) {
	type saved struct {
		c         *container
		resources *nri.LinuxResources
		restore   func()
	}
	var all []saved
	for _, o := range cch.GetContainers() {
		if o, ok := o.(*container); ok && o.GetID() != c.GetID() {
			resources := proto.Clone(o.Ctr.GetLinux().GetResources()).(*nri.LinuxResources)
			all = append(all, saved{o, resources, o.SaveResources()})
		}
	}
	return func() {
		for _, s := range all {
			if proto.Equal(s.resources, s.c.Ctr.GetLinux().GetResources()) {
				s.restore()
			}
		}
	}
}

func (c *container) getPendingRequest() any {
	if c.request == nil {
		if c.GetState() == ContainerStateCreating {
			c.request = &nri.ContainerAdjustment{}
		} else {
			c.request = &nri.ContainerUpdate{
				ContainerId: c.GetID(),
			}
		}
	}
	return c.request
}

func (c *container) GetPendingAdjustment() *nri.ContainerAdjustment {
	if c.request == nil {
		return nil
	}

	req, ok := c.request.(*nri.ContainerAdjustment)
	if !ok {
		log.Errorf("%s: queried pending adjustment has mismatching type %T",
			c.PrettyName(), c.request)
		req = nil
	}

	c.request = nil
	return req
}

func (c *container) PeekPendingUpdate() *nri.ContainerUpdate {
	if c.request == nil {
		return nil
	}

	req, ok := c.request.(*nri.ContainerUpdate)
	if !ok {
		// Drop a request we cannot deliver as an update, the same way returning
		// one does: keeping it would only repeat this error forever.
		log.Errorf("%s: queried pending update has mismatching type %T",
			c.PrettyName(), c.request)
		c.request = nil
		return nil
	}

	return req
}

func (c *container) ClearPendingUpdate() {
	c.request = nil
}

func (c *container) InsertMount(m *Mount) {
	var adjust *nri.ContainerAdjustment

	adjust, ok := c.getPendingRequest().(*nri.ContainerAdjustment)
	if !ok {
		log.Errorf("%s: can't insert mount %s -> %s, container is not being created",
			c.PrettyName(), m.Source, m.Destination)
		return
	}

	adjust.AddMount(m)
	c.markPending(NRI)
}

func (c *container) ensureLinuxResources() {
	if c.Ctr.Linux == nil {
		c.Ctr.Linux = &nri.LinuxContainer{}
	}
	if c.Ctr.Linux.Resources == nil {
		c.Ctr.Linux.Resources = &nri.LinuxResources{}
	}
}

func (c *container) ensureLinuxResourcesCPU() {
	c.ensureLinuxResources()
	if c.Ctr.Linux.Resources.Cpu == nil {
		c.Ctr.Linux.Resources.Cpu = &nri.LinuxCPU{}
	}
}

func (c *container) ensureLinuxResourcesMemory() {
	c.ensureLinuxResources()
	if c.Ctr.Linux.Resources.Memory == nil {
		c.Ctr.Linux.Resources.Memory = &nri.LinuxMemory{}
	}
}

func (c *container) ensureLinuxScheduler() {
	if c.LinuxScheduler == nil {
		c.LinuxScheduler = &nri.LinuxScheduler{}
	}
}

func (c *container) ensureLinuxIOPriority() {
	if c.LinuxIOPriority == nil {
		c.LinuxIOPriority = &nri.LinuxIOPriority{}
	}
}

func (c *container) SetCPUShares(value int64) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxCPUShares(uint64(value))
	case *nri.ContainerUpdate:
		req.SetLinuxCPUShares(uint64(value))
	default:
		log.Errorf("%s: can't set CPU shares (%d): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesCPU()
	c.Ctr.Linux.Resources.Cpu.Shares = nri.UInt64(value)
	c.policyResources().Cpu.Shares = nri.UInt64(value)
}

func (c *container) SetCPUQuota(value int64) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxCPUQuota(value)
	case *nri.ContainerUpdate:
		req.SetLinuxCPUQuota(value)
	default:
		log.Errorf("%s: can't set CPU quota (%d): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesCPU()
	c.Ctr.Linux.Resources.Cpu.Quota = nri.Int64(value)
	c.policyResources().Cpu.Quota = nri.Int64(value)
}

func (c *container) SetCPUPeriod(value int64) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxCPUPeriod(value)
	case *nri.ContainerUpdate:
		req.SetLinuxCPUPeriod(value)
	default:
		log.Errorf("%s: can't set CPU period (%d): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesCPU()
	c.Ctr.Linux.Resources.Cpu.Period = nri.UInt64(uint64(value))
	c.policyResources().Cpu.Period = nri.UInt64(uint64(value))
}

func (c *container) SetCpusetCpus(value string) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxCPUSetCPUs(value)
	case *nri.ContainerUpdate:
		req.SetLinuxCPUSetCPUs(value)
	default:
		log.Errorf("%s: can't set cpuset CPUs (%s): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesCPU()
	c.Ctr.Linux.Resources.Cpu.Cpus = value
	c.policyResources().Cpu.Cpus = value
}

func (c *container) SetCpusetMems(value string) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxCPUSetMems(value)
	case *nri.ContainerUpdate:
		req.SetLinuxCPUSetMems(value)
	default:
		log.Errorf("%s: can't set cpuset memory (%s): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesCPU()
	c.Ctr.Linux.Resources.Cpu.Mems = value
	c.policyResources().Cpu.Mems = value
}

func (c *container) SetMemoryLimit(value int64) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxMemoryLimit(value)
	case *nri.ContainerUpdate:
		req.SetLinuxMemoryLimit(value)
	default:
		log.Errorf("%s: can't set memory limit (%d): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesMemory()
	c.Ctr.Linux.Resources.Memory.Limit = nri.Int64(value)
	c.policyResources().Memory.Limit = nri.Int64(value)
}

func (c *container) SetMemorySwap(value int64) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		req.SetLinuxMemorySwap(value)
	case *nri.ContainerUpdate:
		req.SetLinuxMemorySwap(value)
	default:
		log.Errorf("%s: can't set memory swap (%d): incorrect pending request type %T",
			c.PrettyName(), value, c.request)
		return
	}
	c.markPending(NRI)

	c.ensureLinuxResourcesMemory()
	c.Ctr.Linux.Resources.Memory.Swap = nri.Int64(value)
	c.policyResources().Memory.Swap = nri.Int64(value)
}

// Scheduling properties can be set only during container creation.
// setSchedulingOnAdjustment is a helper to set scheduling parameters
func (c *container) setSchedulingOnAdjustment(setter func(sch *nri.LinuxScheduler)) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		c.ensureLinuxScheduler()
		sch := c.GetLinuxScheduler()
		setter(sch)
		req.SetLinuxScheduler(sch)
	default:
		log.Errorf("%s: can't set scheduling parameter: incorrect pending request type %T",
			c.PrettyName(), c.request)
		return
	}
	c.markPending(NRI)
}

func (c *container) SetSchedulingPolicy(value nri.LinuxSchedulerPolicy) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Policy = value
	})
}

func (c *container) SetSchedulingNice(value int32) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Nice = value
	})
}

func (c *container) SetSchedulingPriority(value int32) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Priority = value
	})
}

func (c *container) SetSchedulingFlags(value []nri.LinuxSchedulerFlag) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Flags = make([]nri.LinuxSchedulerFlag, len(value))
		copy(sch.Flags, value)
	})
}

func (c *container) SetSchedulingRuntime(value uint64) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Runtime = value
	})
}

func (c *container) SetSchedulingDeadline(value uint64) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Deadline = value
	})
}

func (c *container) SetSchedulingPeriod(value uint64) {
	c.setSchedulingOnAdjustment(func(sch *nri.LinuxScheduler) {
		sch.Period = value
	})
}

func (c *container) setIOPriorityOnAdjustment(setter func(iop *nri.LinuxIOPriority)) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		c.ensureLinuxIOPriority()
		iop := c.GetLinuxIOPriority()
		setter(iop)
		req.SetLinuxIOPriority(iop)
	default:
		log.Errorf("%s: can't set IO priority parameter: incorrect pending request type %T",
			c.PrettyName(), c.request)
		return
	}
	c.markPending(NRI)
}

func (c *container) SetSchedulingIOClass(value nri.IOPrioClass) {
	c.setIOPriorityOnAdjustment(func(iop *nri.LinuxIOPriority) {
		iop.Class = value
	})
}

func (c *container) SetSchedulingIOPriority(value int32) {
	c.setIOPriorityOnAdjustment(func(iop *nri.LinuxIOPriority) {
		iop.Priority = value
	})
}

func (c *container) SetMemoryPolicy(mode nri.MpolMode, nodes string, flags ...nri.MpolFlag) {
	req, ok := c.getPendingRequest().(*nri.ContainerAdjustment)
	if !ok {
		log.Errorf("%s: can't set memory policy: incorrect pending request type %T",
			c.PrettyName(), c.request)
		return
	}
	req.SetLinuxMemoryPolicy(mode, nodes, flags...)
	c.markPending(NRI)
}

func (c *container) GetCPUShares() int64 {
	return int64(c.Ctr.GetLinux().GetResources().GetCpu().GetShares().GetValue())
}

func (c *container) GetCPUQuota() int64 {
	return c.Ctr.GetLinux().GetResources().GetCpu().GetQuota().GetValue()
}

func (c *container) GetCPUPeriod() int64 {
	return int64(c.Ctr.GetLinux().GetResources().GetCpu().GetPeriod().GetValue())
}

func (c *container) GetCpusetCpus() string {
	return c.Ctr.GetLinux().GetResources().GetCpu().GetCpus()
}

func (c *container) GetCpusetMems() string {
	return c.Ctr.GetLinux().GetResources().GetCpu().GetMems()
}

func (c *container) GetMemoryLimit() int64 {
	return c.Ctr.GetLinux().GetResources().GetMemory().GetLimit().GetValue()
}

func (c *container) GetMemorySwap() int64 {
	return c.Ctr.GetLinux().GetResources().GetMemory().GetSwap().GetValue()
}

func (c *container) PreserveCpuResources() bool {
	value, ok := c.GetEffectiveAnnotation(PreserveCpuKey)
	return ok && value == "true"
}

func (c *container) PreserveMemoryResources() bool {
	value, ok := c.GetEffectiveAnnotation(PreserveMemoryKey)
	return ok && value == "true"
}

func (c *container) MemoryTypes() (libmem.TypeMask, error) {
	value, ok := c.GetEffectiveAnnotation(MemoryTypeKey)
	if !ok {
		return libmem.TypeMask(0), nil
	}
	mask, err := libmem.ParseTypeMask(value)
	if err != nil {
		return libmem.TypeMask(0), cacheError("container %s has invalid effective %q annotation (%q): %v", c.PrettyName(), MemoryTypeKey, value, err)
	}
	return mask, nil
}

var (
	// More complex rules, for Kubelet secrets and config maps
	ignoredTopologyPathRegexps = []*regexp.Regexp{
		// Kubelet directory can be different, but we can detect it by structure inside of it.
		// For now, we can safely ignore exposed config maps and secrets for topology hints.
		regexp.MustCompile(`(kubelet)?/pods/[[:xdigit:]-]+/volumes/kubernetes\.io~(configmap|secret)/`),
	}
)

func getTopologyHintsForMount(hostPath, containerPath string, readOnly bool, allowPathList, denyPathList *PathList) topology.Hints {

	if readOnly {
		// if device or path is read-only, assume it as non-important for now
		// TODO: determine topology hint, but use it with low priority
		return topology.Hints{}
	}

	log.Debugf("getting topology hints for mount %s (at %s)", hostPath, containerPath)

	// ignore topology information for small files in /etc, service files in /var/lib/kubelet and host libraries mounts
	ignoredTopologyPaths := []string{"/.nri-resource-policy", "/etc/", "/dev/termination-log", "/lib/", "/lib64/", "/usr/lib/", "/usr/lib32/", "/usr/lib64/"}

	for _, path := range ignoredTopologyPaths {
		if strings.HasPrefix(hostPath, path) || strings.HasPrefix(containerPath, path) {
			return topology.Hints{}
		}
	}

	for _, re := range ignoredTopologyPathRegexps {
		if re.MatchString(hostPath) || re.MatchString(containerPath) {
			return topology.Hints{}
		}
	}

	// First check the hostPath before resolving to device path
	if denied := checkAllowedAndDeniedPaths(hostPath, allowPathList, denyPathList); denied {
		// Ignoring hints for this path
		return topology.Hints{}
	}

	if devPath, err := topology.FindSysFsDevice(hostPath); err == nil {
		// Check against the resolved device path
		if denied := checkAllowedAndDeniedPaths(devPath, allowPathList, denyPathList); denied {
			// Ignoring hints for this path
			return topology.Hints{}
		}

		// errors are ignored
		if hints, err := topology.NewTopologyHints(devPath); err == nil && len(hints) > 0 {
			return hints
		}
	}

	return topology.Hints{}
}

func getTopologyHintsForDevice(devType string, major, minor int64, allowPathList, denyPathList *PathList) topology.Hints {
	log.Debugf("getting topology hints for device <%s %d,%d>", devType, major, minor)

	if devPath, err := topology.FindGivenSysFsDevice(devType, major, minor); err == nil {
		if denied := checkAllowedAndDeniedPaths(devPath, allowPathList, denyPathList); denied {
			// Ignoring hints for this device
			return topology.Hints{}
		}

		// errors are ignored
		if hints, err := topology.NewTopologyHints(devPath); err == nil && len(hints) > 0 {
			return hints
		}
	}

	return topology.Hints{}
}

func (c *container) GetAffinity() ([]*Affinity, error) {
	pod, ok := c.GetPod()
	if !ok {
		log.Errorf("internal error: can't find Pod for container %s", c.PrettyName())
	}
	affinity, err := pod.GetContainerAffinity(c.GetName())
	if err != nil {
		return nil, err
	}
	affinity = append(affinity, c.implicitAffinities(len(affinity) > 0)...)
	log.Debugf("affinity for container %s:", c.PrettyName())
	for _, a := range affinity {
		log.Debugf("  - %s", a.String())
	}

	return affinity, nil
}

func (c *container) GetCgroupDir() string {
	if c.CgroupDir != "" {
		return c.CgroupDir
	}
	if pod, ok := c.GetPod(); ok {
		parent, podID := pod.GetCgroupParent(), pod.GetID()
		ID := c.GetID()
		c.CgroupDir = findContainerDir(parent, podID, ID)
	}
	return c.CgroupDir
}

func (c *container) SetRDTClass(class string) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		if c.cache.rdtControl {
			req.SetLinuxRDTClass(class)
		} else {
			log.Warnf("%s: RDT class control disabled, omitting class %s",
				c.PrettyName(), class)
		}
	case *nri.ContainerUpdate:
		if c.cache.rdtControl {
			req.SetLinuxRDTClass(class)
		} else {
			log.Warnf("%s: RDT class control disabled, omitting class %s",
				c.PrettyName(), class)
		}
	default:
		log.Errorf("%s: can't set RDT class (%s): incorrect pending request type %T",
			c.PrettyName(), class, c.request)
		return
	}

	c.ensureLinuxResources()
	c.Ctr.Linux.Resources.RdtClass = nri.String(class)

	c.markPending(NRI)
}

func (c *container) GetRDTClass() string {
	return c.Ctr.GetLinux().GetResources().GetRdtClass().GetValue()
}

func (c *container) SetBlockIOClass(class string) {
	switch req := c.getPendingRequest().(type) {
	case *nri.ContainerAdjustment:
		if c.cache.blockIOControl {
			req.SetLinuxBlockIOClass(class)
		} else {
			log.Warnf("%s: block I/O class control disabled, omitting class %s",
				c.PrettyName(), class)
		}
	case *nri.ContainerUpdate:
		if c.cache.blockIOControl {
			req.SetLinuxBlockIOClass(class)
		} else {
			log.Warnf("%s: block I/O class control disabled, omitting class %s",
				c.PrettyName(), class)
		}
	default:
		log.Errorf("%s: can't set block I/O class (%s): incorrect pending request type %T",
			c.PrettyName(), class, req)
		return
	}

	c.ensureLinuxResources()
	c.Ctr.Linux.Resources.BlockioClass = nri.String(class)

	c.markPending(NRI)
}

func (c *container) GetBlockIOClass() string {
	return c.Ctr.GetLinux().GetResources().GetBlockioClass().GetValue()
}

func (c *container) GetProcesses() ([]string, error) {
	dir := c.GetCgroupDir()
	if dir == "" {
		return nil, cacheError("%s: unknown cgroup directory", c.PrettyName())
	}
	return cgroups.Cpu.Group(dir).GetProcesses()
}

func (c *container) GetTasks() ([]string, error) {
	dir := c.GetCgroupDir()
	if dir == "" {
		return nil, cacheError("%s: unknown cgroup directory", c.PrettyName())
	}
	return cgroups.Cpu.Group(dir).GetTasks()
}

func (c *container) markPending(controllers ...string) {
	if c.pending == nil {
		c.pending = make(map[string]struct{})
	}
	for _, ctrl := range controllers {
		c.pending[ctrl] = struct{}{}
		c.cache.markPending(c)
	}
}

func (c *container) ClearPending(controller string) {
	delete(c.pending, controller)
	if len(c.pending) == 0 {
		c.cache.clearPending(c)
	}
}

func (c *container) GetPending() []string {
	if c.pending == nil {
		return nil
	}
	pending := make([]string, 0, len(c.pending))
	for controller := range c.pending {
		pending = append(pending, controller)
	}
	sort.Strings(pending)
	return pending
}

func (c *container) HasPending(controller string) bool {
	if c.pending == nil {
		return false
	}
	_, pending := c.pending[controller]
	return pending
}

func (c *container) GetTag(key string) (string, bool) {
	value, ok := c.Tags[key]
	return value, ok
}

func (c *container) SetTag(key string, value string) (string, bool) {
	prev, ok := c.Tags[key]
	c.Tags[key] = value
	return prev, ok
}

func (c *container) DeleteTag(key string) (string, bool) {
	value, ok := c.Tags[key]
	delete(c.Tags, key)
	return value, ok
}

func (c *container) implicitAffinities(hasExplicit bool) []*Affinity {
	affinities := []*Affinity{}
	for name, generate := range c.cache.implicit {
		implicit := generate(c, hasExplicit)
		if implicit == nil {
			log.Debugf("no implicit affinity %s for container %s",
				name, c.PrettyName())
			continue
		}

		log.Debugf("using implicit affinity %s for %s", name, c.PrettyName())
		affinities = append(affinities, implicit)
	}
	return affinities
}

func (c *container) String() string {
	return c.PrettyName()
}

// EvalKey returns the value of a key for expression evaluation.
func (c *container) EvalKey(key string) any {
	switch key {
	case resmgr.KeyPod:
		pod, ok := c.GetPod()
		if !ok {
			return cacheError("%s: failed to find pod %s", c.PrettyName(), c.GetPodID())
		}
		return pod
	case resmgr.KeyName:
		return c.GetName()
	case resmgr.KeyNamespace:
		return c.GetNamespace()
	case resmgr.KeyQOSClass:
		return string(c.GetQOSClass())
	case resmgr.KeyLabels:
		return c.Ctr.GetLabels()
	case resmgr.KeyTags:
		return c.Tags
	case resmgr.KeyID:
		return c.GetID()
	default:
		return cacheError("%s: Container cannot evaluate of %q", c.PrettyName(), key)
	}
}

// EvalRef evaluates the value of a key reference for this container.
func (c *container) EvalRef(key string) (string, bool) {
	return resmgr.KeyValue(key, c)
}

// Expand a string with possible key references.
func (c *container) Expand(src string, mustResolve bool) (string, error) {
	return resmgr.Expand(src, c, mustResolve)
}

// CompareContainersFn compares two containers by some arbitrary property.
// It returns a negative integer, 0, or a positive integer, depending on
// whether the first container is considered smaller, equal, or larger than
// the second.
type CompareContainersFn func(Container, Container) int

// SortContainers sorts a slice of containers using the given comparison functions.
// If the containers are otherwise equal they are sorted by pod and container name.
// If the comparison functions are omitted, containers are compared by QoS class,
// memory and cpuset size.
func SortContainers(containers []Container, compareFns ...CompareContainersFn) {
	if len(compareFns) == 0 {
		compareFns = CompareByQOSMemoryCPU
	}
	sort.Slice(containers, func(i, j int) bool {
		ci, cj := containers[i], containers[j]
		for _, cmpFn := range compareFns {
			switch diff := cmpFn(ci, cj); {
			case diff < 0:
				return true
			case diff > 0:
				return false
			}
		}
		// If two containers are otherwise equal they are sorted by pod and container name.
		if pi, ok := ci.GetPod(); ok {
			if pj, ok := cj.GetPod(); ok {
				ni, nj := pi.GetName(), pj.GetName()
				if ni != nj {
					return ni < nj
				}
			}
		}
		return ci.GetName() < cj.GetName()
	})
}

// CompareByQOSMemoryCPU is a slice for comparing container by QOS, memory, and CPU.
var CompareByQOSMemoryCPU = []CompareContainersFn{CompareQOS, CompareMemory, CompareCPU}

// CompareQOS compares containers by QOS class.
func CompareQOS(ci, cj Container) int {
	qosi, qosj := ci.GetQOSClass(), cj.GetQOSClass()
	switch {
	case qosi == v1.PodQOSGuaranteed && qosj != v1.PodQOSGuaranteed:
		return -1
	case qosj == v1.PodQOSGuaranteed && qosi != v1.PodQOSGuaranteed:
		return +1
	case qosi == v1.PodQOSBurstable && qosj == v1.PodQOSBestEffort:
		return -1
	case qosj == v1.PodQOSBurstable && qosi == v1.PodQOSBestEffort:
		return +1
	}
	return 0
}

// CompareMemory compares containers by memory requests and limits.
func CompareMemory(ci, cj Container) int {
	var reqi, limi, reqj, limj int64

	resi := ci.GetResourceRequirements()
	if qty, ok := resi.Requests[v1.ResourceMemory]; ok {
		reqi = qty.Value()
	}
	if qty, ok := resi.Limits[v1.ResourceMemory]; ok {
		limi = qty.Value()
	}
	resj := cj.GetResourceRequirements()
	if qty, ok := resj.Requests[v1.ResourceMemory]; ok {
		reqj = qty.Value()
	}
	if qty, ok := resj.Limits[v1.ResourceMemory]; ok {
		limj = qty.Value()
	}

	switch diff := reqj - reqi; {
	case diff < 0:
		return -1
	case diff > 0:
		return +1
	}
	switch diff := limj - limi; {
	case diff < 0:
		return -1
	case diff > 0:
		return +1
	}
	return 0
}

// CompareCPU compares containers by CPU requests and limits.
func CompareCPU(ci, cj Container) int {
	var reqi, limi, reqj, limj int64

	resi := ci.GetResourceRequirements()
	if qty, ok := resi.Requests[v1.ResourceCPU]; ok {
		reqi = qty.MilliValue()
	}
	if qty, ok := resi.Limits[v1.ResourceCPU]; ok {
		limi = qty.MilliValue()
	}
	resj := cj.GetResourceRequirements()
	if qty, ok := resj.Requests[v1.ResourceCPU]; ok {
		reqj = qty.MilliValue()
	}
	if qty, ok := resj.Limits[v1.ResourceCPU]; ok {
		limj = qty.MilliValue()
	}

	switch diff := reqj - reqi; {
	case diff < 0:
		return -1
	case diff > 0:
		return +1
	}
	switch diff := limj - limi; {
	case diff < 0:
		return -1
	case diff > 0:
		return +1
	}
	return 0
}

func CompareContainerCtime(ci, cj Container) int {
	ti, tj := ci.GetCtime(), cj.GetCtime()
	return ti.Compare(tj)
}

func ComparePodCtime(ci, cj Container) int {
	pi, oki := ci.GetPod()
	pj, okj := cj.GetPod()
	if !oki || !okj {
		return 0
	}
	ti, tj := pi.GetCtime(), pj.GetCtime()
	return ti.Compare(tj)
}
