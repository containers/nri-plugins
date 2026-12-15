# Topology-Aware Policy

## Overview

### What Problems Does the Topology-Aware Policy Solve?

On server-grade hardware the CPU cores, I/O devices and other peripherals
form a rather complex network together with the memory controllers, the
I/O bus hierarchy and the CPU interconnect. When a combination of these
resources are allocated to a single workload, the performance of that
workload can vary greatly, depending on how efficiently data is transferred
between them or, in other words, on how well the resources are aligned.

There are a number of inherent architectural hardware properties that,
unless properly taken into account, can cause resource misalignment and
workload performance degradation. There are a multitude of CPU cores
available to run workloads. There are a multitude of memory controllers
these workloads can use to store and retrieve data from main memory. There
are a multitude of I/O devices attached to a number of I/O buses the same
workloads can access. The CPU cores can be divided into a number of groups,
with each group having different access latency and bandwidth to each
memory controller and I/O device.

If a workload is not assigned to run with a properly aligned set of CPU,
memory and devices, it will not be able to achieve optimal performance.
Given the idiosyncrasies of hardware, allocating a properly aligned set
of resources for optimal workload performance requires identifying and
understanding the multiple dimensions of access latency locality present
in hardware or, in other words, hardware topology awareness.

The topology-aware policy addresses these challenges by:

- **Hardware topology awareness**: Automatically builds a tree of pools based on
  detected CPU physical hardware topology (sockets and dies) and logical memory
  hardware topology (NUMA nodes)
- **Aligned resource allocation**: Assigns CPU, memory, and devices with optimal
  topological alignment
- **Multi-tier memory support**: Handles DRAM, PMEM, and HBM memory types
- **Flexible CPU allocation**: Supports shared, exclusive, and mixed CPU core assignments
- **Device locality**: Considers device connection topology to CPU and memory when
  placing workloads

### How the Topology-Aware Policy Works

The `topology-aware` policy automatically builds a tree of pools based on the
detected hardware topology. Each pool has a set of CPUs and memory zones
assigned as their resources. Resource allocation for workloads happens by
first picking the pool which is considered to fit the best the resource
requirements of the workload and then assigning CPU and memory from this pool.

The pool nodes at various depths from bottom to top represent the L3 caches,
NUMA nodes, dies, sockets, and finally the whole of the system at the root node.
L3 cache pools group CPUs sharing the same L3 cache. Leaf NUMA nodes are assigned
the memory behind their controllers / zones and CPU cores
with the smallest distance / access penalty to this memory. If the machine
has multiple types of memory separately visible to both the kernel and user
 space, for instance both DRAM and PMEM,
each zone of special type of memory is assigned to the closest NUMA node pool.

Each non-leaf pool node in the tree is assigned the union of the resources of
its children. So in practice, dies nodes end up containing all the CPU cores
and the memory zones in the corresponding die, sockets nodes end up containing
the CPU cores and memory zones in the corresponding socket's dies, and the root
ends up containing all CPU cores and memory zones in all sockets.

With this setup, each pool in the tree has a topologically aligned set of CPU
and memory resources. The amount of available resources gradually increases in
the tree from bottom to top, while the strictness of alignment is gradually
relaxed. In other words, as one moves from bottom to top in the tree, it is
getting gradually easier to fit in a workload, but the price paid for this is
a gradually increasing maximum potential cost or penalty for memory access and
data transfer between CPU cores.

Another property of this setup is that the resource sets of sibling pools at
the same depth in the tree are disjoint while the resource sets of descendant
pools along the same path in the tree partially overlap, with the intersection
decreasing as the the distance between pools increases. This makes it easy to
isolate workloads from each other. As long as workloads are assigned to pools
which has no other common ancestor than the root, the resources of these
workloads should be as well isolated from each other as possible on the given
hardware.

With such an arrangement, this policy should handle topology-aware alignment
of resources without any special or extra configuration. When allocating
resources, the policy

- filters out all pools with insufficient free capacity
- runs a scoring algorithm for the remaining ones
- picks the one with the best score
- assigns resources to the workload from there

Although the details of the scoring algorithm are subject to change as the
implementation evolves, its basic principles are roughly

- prefer pools lower in the tree, IOW stricter alignment and lower latency
- prefer idle pools over busy ones, IOW more remaining free capacity and
  fewer workloads
- prefer pools with better overall device alignment

### Key Features

The `topology-aware` policy has the following features:

- **Topologically aligned allocation** of CPU and memory
  - Assign CPU and memory to workloads with tightest available alignment
- **Aligned allocation of devices**
  - Pick pool for workload based on locality of devices already assigned
- **Shared allocation** of CPU cores
  - Assign workload to shared subset of pool CPUs
- **Exclusive allocation** of CPU cores
  - Dynamically slice off CPU cores from shared subset and assign to workload
- **Mixed allocation** of CPU cores
  - Assign both exclusive and shared CPU cores to workload
- **Kernel-isolated CPU support** (['isolcpus'](https://www.kernel.org/doc/html/latest/admin-guide/kernel-parameters.html#cpu-lists))
  - Use kernel-isolated CPU cores for exclusively assigned CPU cores
- **Resource exposure**
  - Expose assigned resources to workloads and notify about changes
- **Dynamic memory relaxation**
  - Dynamically widen workload memory set to avoid pool/workload OOM
- **Multi-tier memory allocation**
  - Assign workloads to memory zones of their preferred type
  - Support for DRAM, PMEM (such as Intel® Optane™ memory), and [HBM](https://en.wikipedia.org/wiki/High_Bandwidth_Memory)
- **Cold start support**
  - Pin workload exclusively to PMEM for an initial warm-up period
- **Dynamic Resource Allocation (DRA)**
  - Publish NUMA nodes as DRA devices and allocate CPUs to claims

### Organization of this document

This document is organized as follows:

- **Installation and configuration** describes installation and basic configuration
- **Configuration options** covers detailed configuration options
- **Dynamic Resource Allocation** describes CPU allocation to DRA claims
- **Cookbook** provides recipes for common use cases
- **Troubleshooting** offers troubleshooting guidance

### Integration with Kubernetes

The topology-aware policy integrates with Kubernetes through the
[Node Resource Interface (NRI)](https://github.com/containerd/nri). It uses its
configuration stored as a Kubernetes Custom Resource together with optional
policy-specific Pod annotations to control resource allocation behavior.

## Installation and Configuration

### Prerequisites

- Kubernetes cluster with NRI-enabled container runtime
- NRI plugins support enabled in the container runtime configuration

### Installing with Helm

The topology-aware policy can be installed using Helm charts. Refer to the
[topology-aware Helm documentation](../../deployment/helm/topology-aware.md) for detailed instructions.

### Managing Configuration with kubectl

The policy configuration can be managed using kubectl and the `TopologyAware`
[dynamic configuration][configuration] custom resource. Configuration
changes are applied dynamically without requiring pod restarts.

Example configuration commands:

```bash
# List all topology-aware policy configurations (in the kube-system namespace)
kubectl -n kube-system get topologyawarepolicies.config.nri

# View the default configuration
kubectl -n kube-system get topologyawarepolicies.config.nri/default -o yaml

# Edit/update the default configuration
kubectl -n kube-system edit topologyawarepolicies.config.nri/default
```

Replace `kube-system` with the namespace where the plugin is deployed.

### Configuration Scopes

The topology-aware policy supports three levels of configuration precedence:

1. **Default configuration** (lowest precedence): Applies to all nodes
   without more specific configuration
   - Resource name: `default`

2. **Group-specific configuration**: Applies to nodes labeled with a
   configuration group
   - Resource name: `group.$GROUP_NAME`
   - Node label: `config.nri/group=$GROUP_NAME`

3. **Node-specific configuration** (highest precedence): Applies to a
   single named node
   - Resource name: `node.$NODE_NAME`

## Configuration Options

### Policy-Level Settings

The following policy-level configuration options affect its default
behavior. These options can be supplied as part of the effective
[dynamic configuration][configuration] custom resource.

- `pinCPU`
  - whether to pin workloads to assigned pool CPU sets
- `pinMemory`
  - whether to pin workloads to assigned pool memory zones
- `preferIsolatedCPUs`
  - whether isolated CPUs are preferred by default for workloads that are
    eligible for exclusive CPU allocation
- `preferSharedCPUs`
  - whether shared allocation is preferred by default for workloads that
    would be otherwise eligible for exclusive CPU allocation
- `reservedPoolNamespaces`
  - list of extra namespaces (or glob patterns) that will be allocated to
    reserved CPUs
- `colocatePods`
  - whether try to allocate containers in a pod to the same or close by
    topology pools
- `colocateNamespaces`
  - whether try to allocate containers in a namespace to the same or close by
    topology pools
- `defaultCPUPriority`
  - is the default CPU prioritization, used when a container has not been
    annotated with any other CPU preferences. The possible values are: `high`,
    `normal`, `low`, and `none`. Currently this option only affects exclusive
    CPU allocations. For a more detailed discussion of CPU prioritization see
    the [cpu allocator](../developers-guide/cpu-allocator.md) documentation.
- `unlimitedBurstable`
  - is the default topology level preference for containers with unlimited
    burstability. The policy will try to allocate Burstable containers with
    no CPU limit to a pool at this topology level. The possible values are:
    `system`, `package`, `die`, `numa`, `l3cache`.
- `schedulingClasses`
  - Define scheduling classes recognized by the policy. A scheduling class
    has the following set of associated Linux scheduling policy and I/O
    priority attributes
    - `name` is the name of the scheduling class.
    - `policy` is the Linux scheduling policy. Supported policies are:
    `none`, `other`, `fifo`, `rr`, `batch`, `idle`, and `deadline`.
    - `priority` is the scheduling priority. Refer to
      sched_setscheduler(2) documentation for valid values depending on
      the policy.
    - `flags` is a list of scheduling flags. Supported flags are:
      `reset-on-fork`, `reclaim`, `dl-overrun`, `keep-policy`,
      `keep-params`, `util-clamp-min`, `util-clamp-max`.
    - `nice`: nice value for the container process.
    - `runtime`: runtime value for `deadline` scheduling policy (in
      microseconds).
    - `deadline`: deadline value for `deadline` scheduling policy (in
      microseconds).
    - `period`: period value for `deadline` scheduling policy (in
      microseconds).
    - `ioClass`: IO class for the container process. Supported classes
      are: `none`, `rt` for realtime, `be` for best-effort, and `idle`.
    - `ioPriority`: IO priority for the container process. Refer
      to ionice(1) documentation for valid values.
    These attributes are applied to containers which get assigned to the
    class. Use the `scheduling-class.resource-policy.nri.io` annotation
    key to annotate a pod or a container to a class.
- `namespaceSchedulingClasses`
  - can assign default scheduling classes to namespaces. If a container
    is not annotated to use a specific scheduling class but its namespace
    has a default scheduling class, this will apply to the container.
- `podQoSSchedulingClasses`
  - can assign default scheduling classes to Pod QoS classes. If container
    is neither annotated to use a specific scheduling class nor its namespace
    has a default scheduling class, but its Pod QoS class has a default
    scheduling class, this will apply to the container.
- `cpuClasses`
   - Define a combination of CPU frequency, C-state, and turbo attributes.
     Containers eligible for exclusive CPU allocation can then be annotated to
     a CPU class. See the [CPU Tuning](#class-based-cpu-tuning)
     for more details on defining CPU classes themselves.
- `sharedPoolCPUClass`
   - Controls how CPUs are reconfigured when they are returned from exclusive
     allocation to a shared pool. If any CPU classes are defined a shared CPU
     class must be specified.
- `reservedPoolCPUClass`
   - Controls how CPUs are reconfigured when they are assigned to the reserved
     pool. If no reserved CPU class is designated, the shared CPU class will be
     used for the reserved pool.
- `defaultExclusiveCPUClass`
   - Controls how CPUs are reconfigured when they are assigned for excusive use
     to containers which are not annotated to use any CPU class.

Additionally, the following sub-configuration is available for instrumentation:

- `instrumentation`: configures runtime instrumentation.
  - `httpEndpoint`: the address the HTTP server listens on. Example:
    `:8891`.
  - `prometheusExport`: if set to True, metrics about system and topology zone
     resource assignment are readable through `/metrics` from the configured
     `httpEndpoint`.
  - `reportPeriod`: `/metrics` aggregation interval for polled metrics.

### Reserved and Available Resources

Available and reserved resources are set up using the `availableResources`
and `reservedResources` configuration options.

Available resources can be used to set aside otherwise available CPU and
memory resources and prevent the policy from assigning them to any workload.
If available resources are omitted the policy can and will assign resources
to workloads from the full available set.

Reserved resources reserve resources for the control plane, which by default
is all workloads in the `kube-system` namespace. Reserved resources cannot be
omitted. At least some amount of CPU must be reserved.

Both available and reserved resources can contain CPU and memory. Memory can
be defined using the same quantity notation as in container resource requests
and limits. CPU can be defined as quantity, amount of CPU to allocate to be
available or reserved, or as an explicit CPU set either to be allocated or to
be excluded from the allocated set.

A common case for the reserved resources is to set aside CPU for the control
plane by quantity. The following fragment reserves 0.75 CPUs

```yaml
...
  reservedResources:
    cpu: 750m
...
```

Alternatively, one can reserve full CPU cores explicitly. For instance this
configuration fragment reserves CPUs 0-1 for the control plane.

```yaml
...
  reservedResources:
    cpu: cpuset:0-1
...
```

A typical use case for available resources is to set aside some CPUs for
system daemons unrelated to Kubernetes. The following configuration leaves
CPUs 0-1 unallocated for the available set on a system with 128 CPUs thus
leaving them for use by other daemons.

```yaml
...
  availableResources:
    cpu: cpuset:2-128
...
```

One can also specify available CPUs by explicitly excluding the ones that
should be set aside for other use:

```yaml
...
  availableResources:
    cpu: exclude-cpuset:0-1
...
```

Note that both for the available and reserved resources you should make
sure that the policy settings match any comparable settings of the node
agent, the kubelet.

### CPU Allocation Preferences

There are a number of workload properties this policy actively checks to decide
if the workload could potentially benefit from extra resource allocation
optimizations. Unless configured differently, containers fulfilling certain
corresponding criteria are considered eligible for these optimizations. This
will be reflected in the assigned resources whenever that is possible at the
time the container's creation / resource allocation request hits the policy.

The set of these extra optimizations consist of

- assignment of `kube-reserved` CPUs
- assignment of exclusively allocated CPU cores
- usage of kernel-isolated CPU cores (for exclusive allocation)

The policy uses a combination of the QoS class and the resource requirements of
the container to decide if any of these extra allocation preferences should be
applied. Containers are divided into five groups, with each group having a
slightly different set of criteria for eligibility.

- `kube-system` group
  - all containers in the `kube-system` namespace
- `low-priority` group
  - containers in the `BestEffort` or `Burstable` QoS class
- `sub-core` group
  - Guaranteed QoS class containers with `CPU request < 1 CPU`
- `mixed` group
  - Guaranteed QoS class containers with `1 <= CPU request < 2`
- `multi-core` group
  - Guaranteed QoS class containers with `CPU request >= 2`

The eligibility rules for extra optimization are slightly different among these
groups.

- `kube-system`
  - not eligible for extra optimizations
  - eligible to run on `kube-reserved` CPU cores
  - always run on shared CPU cores
- `low-priority`
  - not eligible for extra optimizations
  - always run on shared CPU cores
- `sub-core`
  - not eligible for extra optimizations
  - always run on shared CPU cores
- `mixed`
  - by default eligible for exclusive and isolated allocation
  - not eligible for either if `preferSharedCPUs` is set to true
  - not eligible for either if annotated to opt out from exclusive allocation
  - not eligible for isolated allocation if annotated to opt out
- `multi-core`
  - CPU request fractional (`(CPU request % 1000 milli-CPU) != 0`):
    - by default not eligible for extra optimizations
    - eligible for exclusive and isolated allocation if annotated to opt in
  - CPU request not fractional:
    - by default eligible for exclusive allocation
    - by default not eligible for isolated allocation
    - not eligible for exclusive allocation if annotated to opt out
    - eligible for isolated allocation if annotated to opt in

Eligibility for kube-reserved CPU core allocation should always be possible to
honor. If this is not the case, it is probably due to an incorrect configuration
which underdeclares `ReservedResources`. In that case, ordinary shared CPU cores
will be used instead of kube-reserved ones.

Eligibility for exclusive CPU allocation should always be possible to honor.
Eligibility for isolated core allocation is only honored if there are enough
isolated cores available to fulfill the exclusive part of the container's CPU
request with isolated cores alone. Otherwise ordinary CPUs will be allocated,
by slicing them off for exclusive usage from the shared subset of CPU cores in
the container's assigned pool.

Containers in the kube-system group are pinned to share all kube-reserved CPU
cores. Containers in the low-priority or sub-core groups, and containers which
are only eligible for shared CPU core allocation in the mixed and multi-core
groups, are all pinned to run on the shared subset of CPU cores in the
container's assigned pool. This shared subset can and usually does change
dynamically as exclusive CPU cores are allocated and released in the pool.

### Shared, Exclusive, and Isolated CPU Preference, CPU Priorities

Containers can be annotated to diverge from the default CPU allocation
preferences the policy would otherwise apply to them. These Pod annotations
can be given both with per pod and per container resolution. If for any
container both of these exist, the container-specific one takes precedence.

A container can opt in to or opt out from shared CPU allocation using the
following Pod annotation.

```yaml
metadata:
  annotations:
    # opt in container C1 to shared CPU core allocation
    prefer-shared-cpus.resource-policy.nri.io/container.C1: "true"
    # opt in the whole pod to shared CPU core allocation
    prefer-shared-cpus.resource-policy.nri.io/pod: "true"
    # selectively opt out container C2 from shared CPU core allocation
    prefer-shared-cpus.resource-policy.nri.io/container.C2: "false"
    # prefer low-prio CPUs for all others except the 'pump' container
    prefer-cpu-priority.resource-policy.nri.io/pod: low
    prefer-cpu-priority.resource-policy.nri.io/container.pump: high
```

Opting in to exclusive allocation happens by opting out from shared allocation,
and opting out from exclusive allocation happens by opting in to shared
allocation.

A container can opt in to or opt out from isolated exclusive CPU core
allocation using the following Pod annotation.

```yaml
metadata:
  annotations:
    # opt in container C1 to isolated exclusive CPU core allocation
    prefer-isolated-cpus.resource-policy.nri.io/container.C1: "true"
    # opt in the whole pod to isolated exclusive CPU core allocation
    prefer-isolated-cpus.resource-policy.nri.io/pod: "true"
    # selectively opt out container C2 from isolated exclusive CPU core allocation
    prefer-isolated-cpus.resource-policy.nri.io/container.C2: "false"
```

These Pod annotations have no effect on containers which are not eligible for
exclusive allocation.

The `require-isolated-cpus.resource-policy.nri.io` annotation key can be
used instead of `prefer-isolated-cpus` to require isolated CPUs for eligible
containers. It is syntactically identical to `prefer-isolate-cpus`, but the
semantics are strict. If the exclusively allocated CPUs for such a container
are not isolated, the policy will fail the creation of the container with an
error.

### Preferred Topology Level for Burstable Containers Without CPU Limit

CPU-unlimited burstable containers are by default preferred to allocate to a
pool at the topology level specified by the `unlimitedBurstable` configuration
option. This global default can be overridden by pod or container using the
`unlimited-burstable.resource-policy.nri.io` annotation. This annotation can
have the same values as the `unlimitedBurstable` configuration option.

```yaml
metadata:
  annotations:
    # prefer to allocate container within the pod by default to a die
    unlimited-burstable.resource-policy.nri.io/pod: "die"
    # prefer to allocate C1 to a single NUMA node
    unlimited-burstable.resource-policy.nri.io/container.C1: "numa"
    # prefer to allocate C2 to a single socket
    unlimited-burstable.resource-policy.nri.io/container.C2: "package"
    # prefer to allocate C3 to all sockets in the system
    unlimited-burstable.resource-policy.nri.io/container.C3: "system"
    # prefer to allocate C4 to a single L3 cache
    unlimited-burstable.resource-policy.nri.io/container.C4: "l3cache"
    # any other containers in the pod will prefer allocation to a single die
```


### Selectively Disabling Hyperthreading

If a container opts to hide hyperthreads, it is allowed to use only
one hyperthread from every physical CPU core allocated to it. Note
that as a result the container may be allowed to run on only half of
the CPUs it has requested. In case of workloads that do not benefit
from hyperthreading this nevertheless results in better performance
compared to running on all hyperthreads of the same CPU cores. If
container's CPU allocation is exclusive, no other container can run on
hidden hyperthreads either.

```yaml
metadata:
  annotations:
    # allow the "LLM" container to use only single thread per physical CPU core
    hide-hyperthreads.resource-policy.nri.io/container.LLM: "true"
```

### Assigning Containers to Scheduling Classes

A container can be assigned to a known 'scheduling class' by name using the
`scheduling-class.resource-policy.nri.io` effective annotation key. The value
of the annotation is the name of the class for the container or the pod. The
class itself needs to be defined in the active policy configuration using the
`schedulingClasses` configuration option. For instance the following Helm
configuration fragment defines two classes, `realtime` and `idle` with the
corresponding scheduling and I/O priority attributes.

```yaml
config:
  reservedResources:
    cpu: 2
  ...
  schedulingClasses:
  - name: realtime
    policy: fifo # SCHED_FIFO
    priority: 42

  - name: idle
    policy: idle # SCHED_IDLE
    nice: 17
    ioClass: be
    ioPriority: 6
...
```

The following pod annotation will assign the container c0 to the `realtime` class:

```
metadata:
  annotations:
    scheduling-class.resource-policy.nri.io/container.c0: realtime
```

### Inherited Default Scheduling Classes

If a container is not assigned to a scheduling class by annotation, it inherits
the default scheduling class for its namespace or Pod QoS class, in this order
of precedence, if either or both is set.


### Class Based CPU Tuning

CPU classes provide fine grained control over CPU behavior and power
management.

#### CPU class definitions.

Each CPU class in the configuration is an object with the following
properties:

- `name` (string): Class name referenced by policy configuration.
- `minFreq` (string): Minimum CPU frequency. Accepts values with
  units: `"3.2GHz"`, `"2900MHz"`, `"2900000kHz"`, or a string
  containing plain number in kHz: `"2900000"`. Also accepts symbolic
  names: `"min"` (platform minimum), `"base"` (CPU base frequency),
  `"turbo"` (maximum turbo frequency), which are resolved at runtime
  from sysfs.
- `maxFreq` (string): Maximum CPU frequency (same format).
- `uncoreMinFreq` / `uncoreMaxFreq` (string): Uncore frequency limits
  (same format).
- `disabledCstates` (list): C-state names to disable (e.g., `["C6", "C8"]`).
  - Disabling deep C-states reduces latency by preventing deep sleep.
  - Disabling intermediate C-states keeps CPU more responsive longer
    after use, but allows it to enter deeper power saving states if
    not needed.
  - List available C-states: `grep
    . /sys/devices/system/cpu/cpu0/cpuidle/state*/name`.
- `energyPerformancePreference` (integer): EPP value for CPUs.
- `freqGovernor` (string): CPUFreq governor (e.g., `"performance"`).
- `turboPriority` (integer): Controls exclusive turbo frequency
  access. Among CPU classes with active allocations, only the class
  with the highest `turboPriority` gets the symbolic frequency
  `"turbo"` resolved to the actual turbo frequency. All other
  classes get `"turbo"` resolved to the base frequency. When the
  highest-priority class no longer has active allocations, the next
  highest-priority class regains turbo. If all classes have
  `turboPriority` 0 (default), every class gets real turbo -- no
  competition occurs. `turboPriority` arbitration is scoped to a
  *turbo domain* (see `turboDomain` below), so on multi-socket
  systems a low-priority class on one socket can keep turbo even
  when a higher-priority class is active on another socket.
- `pctPriority` (string): reset system PCT configuration and use
  `high`  or `low` priority CLOSes for CPUs. See [Priority Core
  Turbo](#priority-core-turbo-pct) for details.
- `sstClosID` (integer): use system PCT configuration and assign
  CPUs to specified CLOS. See [Priority Core
  Turbo](#priority-core-turbo-pct) for details.
- `publishExtendedResource` (bool). If `true` in a class with either
  `pctPriority: high` or `sstClosID: n` policy publishes class's
  available CPU capacity using a policy-specific extended resource.
  Enables Kubernetes to schedule pods on nodes with enough
  CPUs of wanted priority. Notes: container's `cpu` and extended
  resource requests **must be equal** to avoid over and under
  subscription. Extended resources are not cleaned up from node status
  when a plugin is stopped or uninstalled. The agent's reconciliation
  removes extended resources when configured not to publish them.

#### Priority Core Turbo (PCT)

On Intel Xeon CPUs that support [Intel Speed Select
Technology](https://docs.kernel.org/admin-guide/pm/intel-speed-select.html)
(SST), policy plugins can additionally drive *Priority Core
Turbo* (PCT) on a per-cpuClass basis. PCT lets a small number of
*High Priority* (HP) cores reach the maximum turbo frequency
while the remaining *Low Priority* (LP) cores are capped. The
mapping between cpuClasses and the underlying SST-CP CLOSes is
managed by the *PCT allocator* using the
[goresctrl SST library](https://github.com/intel/goresctrl).

Two fields on a `cpuClasses` entry enable PCT:

- `pctPriority` (string, optional): `"high"` or `"low"`. When set,
  the CPU classes for PCT are put into **managed mode** for PCT: it
  performs the full SoC-wide SST setup (CP reset, TF enable, CLOS
  configuration, CP enable) and associates CPUs of any active allocations
  using this cpuClass to the HP CLOS (default CLOS 0) or the LP
  CLOS (default CLOS 3). At most one managed `high` and one
  managed `low` cpuClass is allowed.
- `sstClosID` (integer, optional, 0..*ClosCount-1*): pins this
  cpuClass to a specific CLOS slot and selects **assoc-only
  mode**: the policy only associates CPUs to the given CLOS
  without reconfiguring the SoC-wide SST state. Use this when an
  operator or the BIOS has already configured the CLOSes.

`pctPriority` and `sstClosID` are **mutually exclusive** on the
same cpuClass. Managed and assoc-only cpuClasses cannot be mixed
in the same configuration.

By default the CLOS minimum/maximum frequencies programmed in
managed mode come from the cpuClass's own `minFreq`/`maxFreq`.
Two optional overrides exist for cases where the hardware CLOS
bounds should differ from the OS-visible cpufreq limits:

- `pctMinFreq` (string, optional): CLOS minimum frequency,
  defaults to `minFreq`. Accepts the same units and symbolic
  names. Resolves `"turbo"` directly to the hardware maximum
  turbo frequency, regardless of soft `turboPriority`
  arbitration.
- `pctMaxFreq` (string, optional): CLOS maximum frequency,
  defaults to `maxFreq`. Same caveats as `pctMinFreq`.

On hosts without SST support the PCT fields are ignored with a
warning, so a single cpuClass YAML can be portable across PCT and
non-PCT systems.

#### Assigning Containers To CPU Classes

The topology-aware policy allows assigning containers eligible for
exclusive CPU allocation to designated CPU classes. This happens
either by setting up a `defaultExclusiveCPUClass` in the configuration,
or by annotating the container to a particular CPU class using the
`cpu-class.resource-policy.nri.io` effective annotation base key.

```yaml
config:
  reservedResources:
    cpu: 2
  ...
  cpuClasses:
  - name: low-prio
    minFreq: min
    maxFreq: base
    pctPriority: low
  - name: reserved
    minFreq: base
    maxFreq: turbo
  - name: default-exclusive
    minFreq: min
    maxFreq: turbo
  - name: high-prio
    minFreq: turbo
    maxFreq: turbo
    pctPriority: high
  sharedPoolCPUClass: low-prio
  reservedPoolCPUClass: reserved
  defaultExclusiveCPUClass: default-exclusive
```

Now any CPUs exclusively allocated to `Guaranteed` QoS class containers
will get reconfigured by default according to the `default-exclusive` CPU
class. You can alter this by using the `cpu-class.resource-policy.nri.io`
annotation key:

```yaml
...
metadata:
  annotations:
    cpu-class.resource-policy.nri.io/container.data-pump: high-prio
    cpu-class.resource-policy.nri.io/container.logger: low-prio
...
```

Now if your pod with this annotation has 3 containers, `c0`, `data-pump`
and `logger`, each eligible for exclusive CPU allocation, the CPUs assigned
to them will get reconfigured according to the `default-exclusive`, `high-prio`,
and `low-prio` CPU classes. Moreover every CPU which is part of any other than
the reserved pool will get configured according to the `low-prio` CPU class,
both on startup and when they are returned to the shared pool from exclusive
allocation. The CPU assigned for the reserved pool (`kube-system` namespace)
will get configured according to the `reserved` CPU class.

### IRQ CPU Affinity Tuning

Containers eligible for exclusive CPU allocation can be annotated with IRQ
tuning to claim selected IRQs, mask selected IRQs, or do both, using the
`irq-affinity.resource-policy.nri.io` annotation key.

The annotation has 4 fields:
**`claim`** (list of strings)
- Lists IRQs handled by the exclusive CPUs allocated to the container.
- Each item refers to IRQs either by an exact number, or by a pattern
  matching last columns in `/proc/interrupts`. Supports wildcards, for
  instance "*nvme*".
- The affinity of a claimed IRQ is set to the union of CPUs of all
  containers that claim it.
**`devices`** (list of strings)
- The same as `claim`, but listed IRQs match only devices assigned to
  the container instead of all devices in the system.
**`mask`** (list of strings)
- Lists IRQs which should not be handled by the exclusive CPUs allocated
  to the container.
- Each item refers to IRQs in the same way as for claims.
**`mode`** (string, `mask-first` (default if left empty), `claim-first`)
- The mode in which claims versus masks are applied.
- mask-first: apply masks first then claims
- claim-first: apply claims first then masks

The default (empty) mode is `mask-first`. In this mode IRQs which are
both claimed and masked will be effectively claimed. In `claim-first`
mode IRQs which are both claimed and masked will be effectively masked.

For instance, the following annotation

```yaml
  annotations:
    irq-affinity.resource-policy.nri.io/container.data-pump: |
      claim:
        - "*eth0 *"
      mask:
        - "*"
    irq-affinity.resource-policy.nri.io/container.mgmt: |
      claim:
        - "*"
      mask:
        - "*eth0 *"
      mode: claim-first
```

will set the affinity of the IRQ matching `"*eth0 "` to the
exclusive CPU set of the `data-pump` container, while the `mgmt`
container will grab all other IRQs.

The following annotation

```yaml
metadata:
  annotations:
    irq-affinity.resource-policy.nri.io/container.compute: |
      mask:
        - "*"
```

will mask the exclusive CPUs allocated to the `compute`
container from the CPU affinity of all IRQs.

Any container scoped effective IRQ affinity annotation for containers
without exclusive CPU allocation is considered an error, regardless of
the container's QoS class, and should prevent the creation of the container.

The policy assumes that it is the only entity which manages the
affinities of the IRQs it controls. It caches IRQ data read from procfs,
so affinities changed by other means while the policy runs are neither
noticed nor reverted, and IRQs which appear at runtime are not seen.
Affinities are updated when a policy operation, such as allocating
resources to a container, completes.

#### Restricting IRQ CPU Affinity Tuning

The `controllableInterrupts` configuration setting can be used to restrict
which interrupts the policy can exercise control over. It is a list of
glob patterns which is matched against IRQ descriptions in `/proc/interrupts`.
If an interrupt description is matched by any of the patterns it is allowed
to be controlled. By default all interrupts are controllable.

### Implicit Topological Co-location for Pods and Namespaces

The `colocatePods` or `colocateNamespaces` configuration options control whether
the policy will try to co-locate, that is allocate topologically close, containers
within the same Pod or K8s namespace.

Both of these options are false by default. Setting them to true is a shorthand
for adding to each container an affinity of weight 10 for all other containers
in the same pod or namespace.

Containers with user-defined affinities are never extended with either of these
co-location affinities. However, such containers can still have affinity effects
on other containers that do get extended with co-location. Therefore mixing user-
defined affinities with implicit co-location requires both careful consideration
and a thorough understanding of affinity evaluation, or it should be avoided
altogether.


### CPU and Memory Pinning Controls

Some containers may need to run on all CPUs or access all memories
without restrictions. Annotate these pods and containers to prevent
the resource policy from touching their CPU or memory pinning.

```yaml
cpu.preserve.resource-policy.nri.io/container.CONTAINER_NAME: "true"
cpu.preserve.resource-policy.nri.io/pod: "true"
cpu.preserve.resource-policy.nri.io: "true"

memory.preserve.resource-policy.nri.io/container.CONTAINER_NAME: "true"
memory.preserve.resource-policy.nri.io/pod: "true"
memory.preserve.resource-policy.nri.io: "true"
```


### Memory Configuration

It is not possible for the policy to accurately determine memory requests for
pods in the `Burstable` QoS class. If high accuracy is critical for such containers
you can annotate the pod with exact per container resource requirements, or use the
resource annotator webhook to do this for you. See the related Helm chart
[documentation](../../deployment/helm/resource-annotator.md) for more details.

#### Cold Start

The `topology-aware` policy supports "cold start" functionality. When cold start
is enabled and the workload is allocated to a topology node with both DRAM and
PMEM memory, the initial memory controller is only the PMEM controller. DRAM
controller is added to the workload only after the cold start timeout is
done. The effect of this is that allocated large unused memory areas of
memory don't need to be migrated to PMEM, because it was allocated there to
begin with. Cold start is configured like this in the pod metadata:

```yaml
metadata:
  annotations:
    memory-type.resource-policy.nri.io/container.container1: dram,pmem
    cold-start.resource-policy.nri.io/container.container1: |
      duration: 60s
```

Again, alternatively you can use the following deprecated Pod annotation syntax
to achieve the same, but support for this syntax is subject to be dropped in a
future release:

```yaml
metadata:
  annotations:
    resource-policy.nri.io/memory-type: |
      container1: dram,pmem
    resource-policy.nri.io/cold-start: |
      container1:
        duration: 60s
```

In the above example, `container1` would be initially granted only PMEM
memory controller, but after 60 seconds the DRAM controller would be
added to the container memset.


### Reserved Resources

User is able to mark certain namespaces to have a reserved CPU allocation.
Containers belonging to such namespaces will only run on CPUs set aside
according to the global CPU reservation, as configured by the ReservedResources
configuration option in the policy section.
The `reservedPoolNamespaces` option is a list of namespace globs that will be
allocated to reserved CPU class.

For example:

```yaml
  reservedPoolNamespaces: ["my-pool","reserved-*"]
```

In this setup, all the workloads in `my-pool` namespace and those namespaces
starting with `reserved-` string are allocated to reserved CPU class.
The workloads in `kube-system` are automatically assigned to reserved CPU
class so no need to mention `kube-system` in this list.


User is able to mark certain pods and containers to have a reserved CPU
allocation by using annotations. Containers having a such annotation will only
run on CPUs set aside according to the global CPU reservation, as configured by
the ReservedResources configuration option in the policy section.

For example:

```yaml
metadata:
  annotations:
    prefer-reserved-cpus.resource-policy.nri.io/pod: "true"
    prefer-reserved-cpus.resource-policy.nri.io/container.special: "false"
```


### Topology Hints

`NRI Resource Policy` automatically generates HW `Topology Hints` for devices
assigned to a container, prior to handing the container off to the active policy
for resource allocation. The `topology-aware` policy is hint-aware and normally
takes topology hints into account when picking the best pool to allocate resources.
Hints indicate optimal `HW locality` for device access and they can alter
significantly which pool gets picked for a container.

Since device topology hints are implicitly generated, there are cases where one
would like the policy to disregard them altogether. For instance, when a local
volume is used by a container but not in any performance critical manner.

Containers can be annotated to opt out from and selectively opt in to hint-aware
pool selection using the following Pod annotations.

```yaml
metadata:
  annotations:
    # only disregard hints for container C1
    topologyhints.resource-policy.nri.io/container.C1: "false"
    # disregard hints for all containers by default
    topologyhints.resource-policy.nri.io/pod: "false"
    # but take hints into account for container C2
    topologyhints.resource-policy.nri.io/container.C2: "true"
```

Topology hint generation is globally enabled by default. Therefore, using the
Pod annotation as opt in only has an effect when the whole pod is annotated to
opt out from hint-aware pool selection.


It is possible to control whether and what kind of topology hints are
generated using extra pod annotations. By default hints are generated
from mounts and devices injected into the container. If pod resource API
queries are enabled, query replies are also used for hint generation.

**Enabling Or Disabling Selected Types of Topology Hints**

The `topologyhints.resource-policy.nri.io` annotation key can be used
to enable or disable topology hint generation for one or more containers
altogether, or selectively for mounts, devices, and pod resources types.
More than one type can be specified as a comma-separated list. Additionally,
the `all` and `none` types are recognized to mean all or none of these
types. If no hint type annotations are present, all types of hints are
enabled.

For example:

```yaml
metadata:
  annotations:
    # disable topology hint generation for all containers by default
    topologyhints.resource-policy.nri.io/pod: none
    # enable mount-based hints for the 'diskwriter' container
    topologyhints.resource-policy.nri.io/container.diskwriter: mounts
    # enable device-based hints for the 'videoencoder' container
    topologyhints.resource-policy.nri.io/container.diskwriter: devices
    # enable pod resource-based hints for the 'dpdk' container
    topologyhints.resource-policy.nri.io/container.dpdk: pod-resources
    # enable device and pod resource-based hints for 'networkpump' container
    topologyhints.resource-policy.nri.io/container.networkpump: devices,pod-resources
```

Note that for pod resource based hints, you also need to enable pod
resource API queries using the corresponding configuration option, like
this:

```yaml
apiVersion: config.nri/v1alpha1
kind: TopologyAwarePolicy
metadata:
  name: default
  ...
spec:
  ...
  agent:
    podResourceAPI: true
```

**Controlling Topology Hints by Path**

It is also possible to enable and disable topology hint generation based
on mount or device path, using `allow` and `deny` lists. When the policy
is generating topology hints, it consults these lists to decide whether
hints for a particular mount or device are enabled. The `deny` list is
consulted first, followed by the `allow` list. A common usage pattern is
to deny all paths, then allow only selected ones.

Two types of `allow` and `deny` lists are supported: `glob` and `prefix`.
A path matches a prefix list if it starts with any entry in the list. A
path matches a glob list, where entries include shell-style path globbing
with wildcards, it the full path matches any glob pattern in the list.

For example:

```yaml
metadata:
  annotations:
    # Deny all hints by default.
    deny.topologyhints.resource-policy.nri.io/pod: |+
      type: prefix
      paths:
        - /
    # Allow hints from /sys/devices/pci*/*d7:00.0/*:d8:00.1 for container ctr1.
    allow.topologyhints.resource-policy.nri.io/container.ctr1: |+
      type: glob
      paths:
        - /sys/devices/pci*/*d7:00.0/*:d8:00.*
    # Allow hints for local NVME block devices.
    # I/O backing device for meaningful hint generation) for ctr2
    allow.topologyhints.resource-policy.nri.io/container.ctr2: |+
      type: prefix
      paths:
        - /dev/nvme
```

**Using Pod Resource API for Extra Topology Hints**

If access to the `kubelet`'s `Pod Resource API` is enabled in the
[Node Agent's](../developers-guide/architecture.md#node-agent) configuration,
and pod resource-based hints are not explicitly disabled by annotation, per-
container topology hints are automatically generated whenever a device with
locality to a NUMA node is advertised by the API. Annotated allow and deny
lists can be used to selectively disable or enable per-resource hints, using
`podresapi:$RESOURCE_NAME` as the path for the resource.

**Picking CPU And Memory By Topology Hints**

Normally topology hints are only used to pick the assigned pool for a workload.
Once a pool is selected the available resources within the pool are considered
equally good for satisfying the topology hints. When the policy is allocating
exclusive CPUs and picking pinned memory for the workload, only other potential
criteria and attributes are considered for picking the individual resources.

When multiple devices are allocated to a single container, it is possible that
this default assumption of all resources within the pool being topologically
equal is not true. If a container is allocated misaligned devices, IOW devices
with different memory or CPU locality, it is possible that only some of the CPU
and memory in the selected pool satisfy the device hints and therefore have the
desired locality.

For instance when in a two-socket system with socket #0 having NUMA nodes #0,#1
and socket #1 having NUMA nodes #2,#3, if a container is allocated two devices,
one with locality to node #0 and another with locality to node #3, the only pool
fulfilling topology hints for both devices is the root node. However, half of the
resources in the pool are optimal for one of the devices and the other half are
not optimal for either.

A container can be annotated to prefer hint based selection and pinning of CPU
and memory resources using the `pick-resources-by-hints.resource-policy.nri.io`
annotation. For example,

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: data-pump
  annotations:
    k8s.v1.cni.cncf.io/networks: sriov-net1
    prefer-isolated-cpus.resource-policy.nri.io/container.ctr0: "true"
    pick-resources-by-hints.resource-policy.nri.io/container.ctr0: "true"
spec:
  containers:
  - name: ctr0
    image: dpdk-pump
    imagePullPolicy: Always
    resources:
      requests:
        cpu: 2
        memory: 100M
        vendor.com/sriov_netdevice_A: '1'
        vendor.com/sriov_netdevice_B: '1'
      limits:
        vendor.com/sriov_netdevice_A: '1'
        vendor.com/sriov_netdevice_B: '1'
        cpu: 2
        memory: 100M
```

When annotated like that, the policy will try to pick one exclusive isolated
CPU with locality to one device and another with locality to the other. It will
also try to pick and pin to memory aligned with these devices. If this succeeds
for all devices, the effective resources for the container will be the union of
the individually picked resources. If picking resources by hints fails for any
of the devices, the policy falls back to picking resource from the pool without
considering device hints.

**Strict Topology Hints**

Containers can be annotated for strict topology hints using the
`strict.topologyhints.resource-policy.nri.io` annotation. For instance the
following annotation select strict topology hints for container `highprio`:

```yaml
...
  metadata:
    annotations:
      strict.topologyhints.resource-policy.nri.io/container.highprio: "true"
...
```

If the allocated CPU and memory leave any topology hint unsatisfied for such
a container, the policy will fail container creation with an error.

### Container Affinity and Anti-Affinity

The topology-aware resource policy allow the user to give hints about how
particular containers should be *co-located* within a node. In particular these
hints express whether containers should be located *'close'* to each other or
*'far away'* from each other, in a hardware topology sense.

Since these hints are interpreted always by a particular *policy implementation*,
the exact definitions of 'close' and 'far' are also somewhat *policy-specific*.
However as a general rule of thumb containers running

- on CPUs within the *same NUMA nodes* are considered *'close'* to each other,
- on CPUs within *different NUMA nodes* in the *same socket* are *'farther'*, and
- on CPUs within *different sockets* are *'far'* from each other

These hints are expressed by `container affinity annotations` on the Pod.
There are two types of affinities:

- `affinity` (or `positive affinity`): cause affected containers to *pull* each
  other closer
- `anti-affinity` (or `negative affinity`): cause affected containers to *push*
  each other further away

Policies try to place a container

- close to those the container has affinity towards
- far from those the container has anti-affinity towards.

### Affinity Annotation Syntax

*Affinities* are defined as the `resource-policy.nri.io/affinity` annotation.
*Anti-affinities* are defined as the `resource-policy.nri.io/anti-affinity`
annotation. They are specified in the `metadata` section of the `Pod YAML`, under
`annotations` as a dictionary, with each dictionary key being the name of the
*container* within the Pod to which the annotation belongs to.

```yaml
metadata:
  annotations:
    resource-policy.nri.io/affinity: |
      container1:
        - scope:
            key: key-ref
            operator: op
            values:
            - value1
            ...
            - valueN
          match:
            key: key-ref
            operator: op
            values:
            - value1
            ...
            - valueN
          weight: w
```

An anti-affinity is defined similarly but using `resource-policy.nri.io/anti-affinity`
as the annotation key.

```yaml
metadata:
  annotations:
    resource-policy.nri.io/anti-affinity: |
      container1:
        - scope:
            key: key-ref
            operator: op
            values:
            - value1
            ...
            - valueN
          match:
            key: key-ref
            operator: op
            values:
            - value1
            ...
            - valueN
          weight: w
```

### Affinity Semantics

An affinity consists of three parts:

- `scope expression`: defines which containers this affinity is evaluated against
- `match expression`: defines for which containers (within the scope) the
  affinity applies to
- `weight`: defines how *strong* a pull or a push the affinity causes

*Affinities* are also sometimes referred to as *positive affinities* while
*anti-affinities* are referred to as *negative affinities*. The reason for this is
that the only difference between these are that affinities have a *positive weight*
while anti-affinities have a *negative weight*.

The *scope* of an affinity defines the *bounding set of containers* the
affinity can apply to. The affinity *expression* is evaluated against the
containers *in scope* and it *selects the containers* the affinity really has
an effect on. The *weight* specifies whether the effect is a *pull* or a
*push*. *Positive* weights cause a *pull* while *negative* weights cause a
*push*. Additionally, the *weight* specifies *how strong* the push or the pull
is. This is useful in situations where the policy needs to make some
compromises because an optimal placement is not possible. The weight then also
acts as a way to specify preferences of priorities between the various
compromises: the heavier the weight the stronger the pull or push and the
larger the probability that it will be honored, if this is possible at all.

The scope can be omitted from an affinity in which case it implies *Pod scope*,
in other words the scope of all containers that belong to the same Pod as the
container for which which the affinity is defined.

The weight can also be omitted in which case it defaults to -1 for
anti-affinities and +1 for affinities. Weights are currently limited to the
range [-1000,1000].

Both the affinity scope and the expression select containers, therefore they
are identical. Both of them are *expressions*. An expression consists of three
parts:

- key: specifies what *metadata* to pick from a container for evaluation
- operation (op): specifies what *logical operation* the expression evaluates
- values: a set of *strings* to evaluate the the value of the key against

The supported keys are:

- for pods:
  - `name`
  - `namespace`
  - `qosclass`
  - `labels/<label-key>`
  - `id`
  - `uid`
- for containers:
  - `pod/<pod-key>`
  - `name`
  - `namespace`
  - `qosclass`
  - `labels/<label-key>`
  - `tags/<tag-key>`
  - `id`

Essentially an expression defines a logical operation of the form (key op values).
Evaluating this logical expression will take the value of the key in  which
either evaluates to true or false.
a boolean true/false result. Currently the following operations are supported:

- `Equals`: equality, true if the *value of key* equals the single item in *values*
- `NotEqual`: inequality, true if the *value of key* is not equal to the single
  item in *values*
- `In`: membership, true if *value of key* equals to any among *values*
- `NotIn`: negated membership, true if the *value of key* is not equal to any
  among *values*
- `Exists`: true if the given *key* exists with any value
- `NotExists`: true if the given *key* does not exist
- `AlwaysTrue`: always evaluates to true, can be used to denote node-global
  scope (all containers)
- `Matches`: true if the *value of key* matches the globbing pattern in values
- `MatchesNot`: true if the *value of key* does not match the globbing pattern
  in values
- `MatchesAny`: true if the *value of key* matches any of the globbing patterns
  in values
- `MatchesNone`: true if the *value of key* does not match any of the globbing
  patterns in values

The effective affinity between containers C_1 and C_2, A(C_1, C_2) is the sum
of the weights of all pairwise in-scope matching affinities W(C_1, C_2). To put
it another way, evaluating an affinity for a container C_1 is done by first
using the scope (expression) to determine which containers are in the scope of
the affinity. Then, for each in-scope container C_2 for which the match
expression evaluates to true, taking the weight of the affinity and adding it
to the effective affinity A(C_1, C_2).

Note that currently (for the topology-aware policy) this evaluation is
asymmetric: A(C_1, C_2) and A(C_2, C_1) can and will be different unless the
affinity annotations are crafted to prevent this (by making them fully
symmetric). Moreover, A(C_1, C_2) is calculated and taken into consideration
during resource allocation for C_1, while A(C_2, C_1) is calculated and taken
into account during resource allocation for C_2. This might be changed in a
future version.

Currently affinity expressions lack support for boolean operators (and, or, not).
Sometimes this limitation can be overcome by using joint keys, especially with
matching operators. The joint key syntax allows joining the value of several keys
with a separator into a single value. A joint key can be specified in a simple or
full format:

- simple: `<colon-separated-subkeys>`, this is equivalent to
  `:::<colon-separated-subkeys>`
- full:   `<ksep><vsep><ksep-separated-keylist>`

A joint key evaluates to the values of all the `<ksep>`-separated subkeys
joined by `<vsep>`. A non-existent subkey evaluates to the empty string. For
instance the joint key

  `:pod/qosclass:pod/name:name`

evaluates to

  `<qosclass>:<pod name>:<container name>`

For existence operators, a joint key is considered to exist if any of its
subkeys exists.

### Examples

Put the container `peter` close to the container `sheep` but far away from the
container `wolf`.

```yaml
    resource-policy.nri.io/affinity: |
      peter:
      - match:
          key: name
          operator: Equals
          values:
          - sheep
        weight: 5
    resource-policy.nri.io/anti-affinity: |
      peter:
      - match:
          key: name
          operator: Equals
          values:
          - wolf
        weight: 5
```

### Shorthand Notation

There is an alternative shorthand syntax for what is considered to be the most common
case: defining affinities between containers within the same pod. With this notation
one needs to give just the names of the containers, like in the example below.

```yaml
  annotations:
    resource-policy.nri.io/affinity: |
      container3: [ container1 ]
    resource-policy.nri.io/anti-affinity: |
      container3: [ container2 ]
      container4: [ container2, container3 ]
```

This shorthand notation defines:

- `container3` having
  - affinity (weight 1) to `container1`
  - `anti-affinity` (weight -1) to `container2`
- `container4` having
  - `anti-affinity` (weight -1) to `container2`, and `container3`

The equivalent annotation in full syntax would be

```yaml
metadata:
  annotations:
    resource-policy.nri.io/affinity: |+
      container3:
      - match:
          key: labels/io.kubernetes.container.name
          operator: In
          values:
          - container1
    resource-policy.nri.io/anti-affinity: |+
      container3:
      - match:
          key: labels/io.kubernetes.container.name
          operator: In
          values:
          - container2
      container4:
      - match:
          key: labels/io.kubernetes.container.name
          operator: In
          values:
          - container2
          - container3
```

<!-- Links -->
[configuration]: ../configuration.md


## Dynamic Resource Allocation (DRA)

The topology-aware policy can allocate CPUs and memory to Kubernetes
[Dynamic Resource Allocation](https://kubernetes.io/docs/concepts/scheduling-eviction/dynamic-resource-allocation/)
(DRA) claims. With DRA enabled (`config.dra.enabled: true` in the Helm
chart), the plugin registers the DRA driver `topology-aware.nri.io`, and the
chart adds a `DeviceClass` of the same name. The chart also adds a `DeviceClass`
for each CPU class that a claim may use. See
[CPU Class of a Claim](#cpu-class-of-a-claim). Another `DeviceClass`,
`hp.topology-aware.nri.io`, selects [HP devices](#hp-devices). A pod uses a
`ResourceClaim` to claim CPUs or memory on a NUMA node, a socket or the
machine. The scheduler picks a node with enough capacity. The policy runs the
containers of the pod on the claimed CPUs and memory nodes.

### Requirements

- Kubernetes 1.34 or later, with the `DRAConsumableCapacity` feature gate
  enabled. The gate is on by default from Kubernetes 1.36. It lets several
  claims share a device. Each claim consumes some CPUs or memory of the
  device. Without it, no claim can be prepared.
- The `DRANodeAllocatableResources` feature gate (alpha) is optional. With it,
  the scheduler counts claimed CPUs against the `cpu` resource of the node, so
  claims and CPU requests together cannot overcommit the node. Without it,
  allocation works, but the scheduler does not count claimed CPUs against the
  `cpu` of the node. With the gate, a claim cannot be shared by several pods.
  The gate also makes the scheduler count claimed memory against the `memory`
  resource of the node.
- The `DRAListTypeAttributes` feature gate (alpha) is optional. The plugin
  checks at start whether the API server accepts list attributes. It
  publishes the `pcieRoot` and `cpuClasses` attributes only then. Without
  the gate, the scheduler cannot place claims through the `DeviceClass` of a
  CPU class. The plugin logs a warning about this at start and on each
  reconfiguration. Claims without a CPU class work as before.

### Devices

The policy publishes CPU devices and memory devices. It publishes a CPU
device for each group of CPUs in the topology:

| Device | Level | CPUs |
|---|---|---|
| `cpudevmachine` | `machine` | all CPUs |
| `cpudevsocket000`, `cpudevsocket001`, ... | `socket` | the CPUs of a socket |
| `cpudevnuma000`, `cpudevnuma001`, ... | `numanode` | the CPUs of a NUMA node |

Every level is published, also when it adds no group of its own: a machine
with one socket has a socket device with the same CPUs as its machine device,
and a socket with one NUMA node has a NUMA device with the same CPUs as its
socket device. So a claim written for one level works on every machine.

The capacity `cpu` of a device is the number of its CPUs which claims
hold or can get: the CPUs of the group, minus the reserved CPUs, minus the
CPUs containers hold exclusively, minus the whole CPUs the shared containers
need. The capacity of a device also leaves out the CPUs of claims on devices
which are not larger than it, such as the claims on the NUMA nodes of a socket
device. The scheduler subtracts what claims consume of a device, so the CPUs
of its own claims stay in its capacity. The capacity of a device also has the
CPUs which claims on larger devices hold in it, as many as these claims can
move to other CPUs of their device, also by moving claims on still larger
devices out of the way. The policy publishes the capacity again whenever it
changes. A group with no CPUs left for claims has no device until some are
free again. A new capacity applies to claims allocated after it: claims
already allocated keep their CPUs. The devices have these attributes:

| Attribute | Type | Value |
|---|---|---|
| `level` | string | `machine`, `socket` or `numanode` |
| `socketID` | int | the ID of the socket, on NUMA and socket devices |
| `resource.kubernetes.io/numaNode` | int | the ID of the NUMA node, on NUMA devices |
| `smtEnabled` | bool | whether the CPUs have hyperthreading enabled |
| `numCPUs` | int | the number of CPUs of the device, without the reserved CPUs |
| `resource.kubernetes.io/pcieRoot` | list of strings | the PCIe roots of the sockets of the CPUs, with `DRAListTypeAttributes` only |
| `cpuClasses` | list of strings | the CPU classes a claim may use, with `DRAListTypeAttributes` only |
| `pctPriority` | string | `high`, on [HP devices](#hp-devices) only |

The `cpuClasses` attribute lists the sorted names of the
[CPU classes](#cpu-class-definitions) a claim may use. A claim may not use a
class with `pctPriority: high`. Such a class is for HP cores. The policy does
not count the HP cores that claims take. A claim may also not use a class with
`sstClosID`, because its CLOS settings can make it a class for HP cores.
Classes with `uncoreMinFreq`, `uncoreMaxFreq` or `turboPriority` are not for
claims either. These settings act on a whole package or die. So a claim with
them would change the CPUs of other workloads. The API server refuses a class
name longer than 64 bytes in the attribute, so a claim may not use such a
class. A device has no `cpuClasses` when no class is usable. The policy
updates the list on each reconfiguration.

The API server accepts at most 48 attribute values per device. Each item of a
list counts as one value. The machine device lists every PCIe root of the
host, so it has the most values. The policy refuses a configuration that would
give a CPU device more than 48 values. A reconfiguration then fails and keeps
the old configuration. A start fails with an error that names the device and
its number of values. On a host with many PCIe roots, remove CPU classes that
claims do not need.

Which IDs a device has depends only on its level, so a selector works the
same way on every machine. A socket device has no `numaNode`, even when its
socket has one NUMA node, and the machine device has no IDs, even on a machine
with one socket.

With sub-NUMA clustering, the kernel gives each PCIe root the CPUs of one
NUMA node, but the root serves the whole socket. So every device of a socket
lists every PCIe root of the socket. A claim which needs CPUs of one NUMA node
selects the node with `numaNode` as well.

The policy also publishes a memory device for each group of NUMA nodes with
memory:

| Device | Level | Memory |
|---|---|---|
| `memdevmachine` | `machine` | all DRAM |
| `memdevsocket000`, `memdevsocket001`, ... | `socket` | the DRAM in a socket |
| `memdevnuma000`, `memdevnuma001`, ... | `numanode` | the memory in a NUMA node |

A memory device has memory of one type. A socket or the machine has one
memory device for each memory type of its nodes. The name of a device with
HBM or PMEM ends with the type, for instance `memdevsocket000hbm` or
`memdevmachinepmem`. A NUMA node without CPUs, such as an HBM or PMEM node,
has a memory device. It has no CPU device.

Each memory device has a node with normal memory. The kernel cannot place its
own allocations in movable memory. So a node with only movable memory has no
memory device of its own. A socket or machine device has such a node only if
it also has a node with normal memory. The `daxctl` tool often onlines PMEM
as movable memory. Then the policy publishes no PMEM devices.

A memory device has the capacity `memory`, in bytes. The capacity counts the
free memory on the device nodes. It also counts the memory that claims on the
device hold. The scheduler subtracts these claims from the capacity itself.
Memory that containers or claims on other devices hold is not free. A
container or a claim can hold memory in a group of several nodes. A device on
any of these nodes then has no more free memory than that group. The policy
publishes the capacity again whenever it changes. The policy leaves out a
device when its capacity is less than 1Mi. A device with claims on it stays
published, even when it has no free memory left. The memory devices have
these attributes:

| Attribute | Type | Value |
|---|---|---|
| `level` | string | `machine`, `socket` or `numanode` |
| `memoryType` | string | `DRAM`, `PMEM` or `HBM` |
| `socketID` | int | the ID of the socket, on NUMA and socket devices |
| `resource.kubernetes.io/numaNode` | int | the ID of the NUMA node, on NUMA devices |
| `resource.kubernetes.io/pcieRoot` | list of strings | the PCIe roots of the device's sockets, with `DRAListTypeAttributes` only |

A NUMA node without CPUs is in the socket of its closest DRAM node with CPUs.
Its memory device has the `socketID` of that socket. Some nodes without
CPUs are equally close to nodes in two sockets. Such a node is in no
socket. Its memory device has no `socketID`. The policy logs such a node.

The names `level`, `socketID`, `smtEnabled`, `numCPUs`, `memoryType`, `cpu`
and `memory` have no domain. These attributes and capacities are in the
driver domain, `topology-aware.nri.io`. A selector reads them as
`device.attributes["topology-aware.nri.io"].level` and
`device.capacity["topology-aware.nri.io"].memory`. A constraint names the
attribute `topology-aware.nri.io/level`. A claim names the capacity `memory`.
Version v0.15 of the plugin published `level`, `socketID`, `smtEnabled`,
`numCPUs` and `cpu` in the domain `dra.cpu`. Claims written for that version
need the new names.

A request names its amount: `cpu` for CPUs, `memory` for memory. A
request on a CPU device consumes a number of whole CPUs. A request on a
memory device consumes a number of whole mebibytes, at least 1Mi. A request
without an amount matches both kinds of devices. The scheduler then takes the
first device that fits. On a CPU device such a request gets one CPU, not the
whole device. On a memory device it gets 1Mi. Version v0.15 of the plugin
published CPU devices only. There, a request without an amount always got
one CPU. Claims written for that version need a `cpu` amount now.

The policy picks the CPUs by topology: two CPUs are the two threads of one
core when possible. A request gets CPUs of the smallest group inside its
device which has enough free CPUs. For instance, a request on the machine
device gets CPUs of one NUMA node when a node has enough free CPUs, otherwise
CPUs of one socket, otherwise CPUs of several sockets.

A claim is not bound to its CPUs. When a claim on a smaller device inside its
device needs them, for instance a claim on a NUMA node of a socket, the claim
moves to other CPUs of its device. If claims on larger devices hold these
CPUs, they move out of its device first. The containers of a claim move with
it, and find the new CPUs in the `CLAIMED_CPUS` variable described below.
Their memory stays on the nodes it was on.

### HP Devices

When [PCT](#priority-core-turbo-pct) runs in managed mode and a CPU class has
`pctPriority: high`, the policy publishes an HP device next to each CPU
device. The name of an HP device is the name of its CPU device with `hp`
added: `cpudevnuma000hp`, `cpudevsocket000hp`, `cpudevmachinehp` and so on.
An HP device has the same CPUs as its CPU device. The policy publishes no HP
devices in assoc-only mode, where the classes set `sstClosID`.

The policy also publishes no HP devices in these cases:

- No CPU class has `pctPriority: low`. The CPUs outside the PCT classes then
  stay on the HP CLOS. So no HP room is left for claims.
- The HP class sets `uncoreMinFreq`, `uncoreMaxFreq` or `turboPriority`.
  These settings act on a whole package or die. A claim with them would
  change the CPUs of other workloads.
- The name of the HP class is longer than 64 bytes. The API server refuses
  such a name in the `cpuClasses` attribute.
- The HP class is `sharedPoolCPUClass`. Freed CPUs then go back to the HP
  class. So they would take the HP room of claims.

PCT keeps the top turbo frequency only for a limited number of HP CPUs in
each punit. A punit is a package or a die. The HP room left in a punit is its
guaranteed number of HP CPUs minus its CPUs in the HP class. So containers in
the HP class lower the room. CPUs outside `availableResources` stay on the HP
CLOS. So they lower the room too. The capacity `cpu` of an HP device adds
up, over the punits it has CPUs in, the free CPUs of the device in the punit,
but at most the room left there. The policy counts the free CPUs as for the
CPU device. For instance, when a punit has two NUMA nodes, the HP devices of
both nodes and the HP device of their socket each show the whole room of the
punit. The policy leaves out an HP device with no capacity, for instance on a
punit without HP CPUs. A CPU in no punit has no HP room. This happens when SST
discovery skips a package.

An HP device has the attributes of its CPU device. It also has the attribute
`pctPriority` with the value `high`. The name has no domain, so the attribute
is in the driver domain, `topology-aware.nri.io`. With
`DRAListTypeAttributes`, the `cpuClasses` attribute of an HP device lists
only the HP class. CPU devices have no `pctPriority`. A claim on an HP device
gets the HP class, as [HP Claims](#hp-claims) describes.

The limit of 48 attribute values that [Devices](#devices) describes holds for
HP devices too. The policy counts the HP devices for every configuration with
a class that has `pctPriority` `high`. It counts them even when PCT does not
run in managed mode.

The chart adds the `DeviceClass` `hp.topology-aware.nri.io`. It selects the
devices with `pctPriority` set to `high`. This claim takes two HP CPUs:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: hp-cpus
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: hp.topology-aware.nri.io
          capacity:
            requests:
              cpu: "2"
```

The `DeviceClass` `topology-aware.nri.io` leaves out HP devices, so an
ordinary claim through it never gets the HP class. The chart's device classes
for CPU classes do not match HP devices either, because an HP device lists
only the HP class in `cpuClasses`. Your own `DeviceClass` for the driver needs
the same check. Without it, an ordinary claim can get an HP device. The claim
then gets the HP class. This `DeviceClass` has the check:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: my-cpus
spec:
  selectors:
    - cel:
        expression: >-
          device.driver == "topology-aware.nri.io" &&
          !("pctPriority" in device.attributes["topology-aware.nri.io"])
```

### Selecting Devices

The `topology-aware.nri.io` device class matches the CPU and memory devices
of every level, except [HP devices](#hp-devices). A request asks for CPUs or
memory. The scheduler skips the devices that do not offer what the request
asks for. So a request for `cpu: "2"` never gets a memory device. A
request for `memory: 4Gi` never gets a CPU device.

A selector which reads an attribute that a device does not
have fails the allocation of the claim on the node, instead of skipping the
device. A selector on `numaNode` therefore first checks the level, for
instance
`device.attributes["topology-aware.nri.io"].level == "numanode" && device.attributes["resource.kubernetes.io"].numaNode == 1`.
Claims written for earlier versions of the plugin, which had NUMA devices
only, select `numaNode` without this check, and need it now. The machine
devices have no `socketID`. The memory device of a NUMA node in no socket has
none either. So a selector on `socketID` first checks that the device has it:
`"socketID" in device.attributes["topology-aware.nri.io"] && device.attributes["topology-aware.nri.io"].socketID == 0`
matches every CPU and memory device inside socket 0. The scheduler picks one
of them that has the capacity the request names. CPU devices have no
`memoryType`. A selector on `memoryType` first checks that the device has it:
`"memoryType" in device.attributes["topology-aware.nri.io"] && device.attributes["topology-aware.nri.io"].memoryType == "HBM"`.

### Claims

A claim selects a NUMA node with its `numaNode` attribute, a socket with its
`socketID` attribute, or leaves the choice to the scheduler. This claim asks
for three CPUs of NUMA node 1:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: three-cpus
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                device.attributes["topology-aware.nri.io"].level == "numanode" &&
                device.attributes["resource.kubernetes.io"].numaNode == 1
          capacity:
            requests:
              cpu: "3"
```

A request on a NUMA device gets CPUs of that node, and a request on a socket
device gets CPUs of that socket. A claim which needs more CPUs than one device
offers uses one request per device. Claim constraints work as for any DRA
device. For instance, `matchAttribute: topology-aware.nri.io/socketID`
keeps the requests of a claim in one socket. This claim asks for 20 CPUs of
socket 0, which can be more than one NUMA node has:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: twenty-cpus
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                device.attributes["topology-aware.nri.io"].level == "socket" &&
                device.attributes["topology-aware.nri.io"].socketID == 0
          capacity:
            requests:
              cpu: "20"
```

The policy allocates the CPUs of a claim when the kubelet prepares it, from
the free CPUs of the node. If the node has too few free CPUs, preparing fails,
and the pod events say why. The claimed CPUs stay allocated until the claim is
released, and no other container runs on them.

A request with a `memory` amount gets memory of a memory device. A request on
a NUMA memory device gets memory of that node. For a request on a socket or
machine memory device, the policy picks the smallest group of nodes inside
the device that has enough free memory: one node, otherwise one socket,
otherwise several sockets. The memory has the type of the device. This claim
asks for four CPUs and 8Gi of DRAM in one socket:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: cpus-and-memory
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: topology-aware.nri.io
          capacity:
            requests:
              cpu: "4"
      - name: memory
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                "memoryType" in device.attributes["topology-aware.nri.io"] &&
                device.attributes["topology-aware.nri.io"].memoryType == "DRAM"
          capacity:
            requests:
              memory: 8Gi
      constraints:
      - matchAttribute: topology-aware.nri.io/socketID
```

The machine devices have no `socketID`. So the constraint keeps both requests
off them. A claim which needs the memory on the NUMA node of its CPUs uses
`matchAttribute: resource.kubernetes.io/numaNode` instead.

The policy allocates the memory of a claim when the kubelet prepares it. If
the device has too little free memory, preparing fails. The error names the
device and its free memory. The claimed memory stays allocated until the
claim is released. It stays on its nodes when the CPUs of the claim move. A
container which does not fit next to the claimed memory gets memory on more
nodes. If no group of nodes fits, the container fails to start.

### Containers

A container which holds a claim runs on the CPUs of the claim. A container
with a CPU request of its own runs on both its own CPUs and the claimed ones.
A container which names only some requests of a claim runs on the CPUs of
those requests. The container gets its own CPUs and memory from the pool of
the claimed CPUs.

A container which holds a memory claim has the nodes of the claim in its
`cpuset.mems`. It also has the nodes of its own memory zone. The policy gives
every container a memory zone in its pool, even a container without a memory
request. This zone can include the HBM or PMEM nodes of the pool. A container
which holds memory claims and no CPU claims gets its own CPUs and memory from
the pool of the claimed nodes. This pool can have too few CPUs for the
container. The container then goes to the closest larger pool with enough
CPUs.
A container which names only some requests of a claim gets the nodes of those
requests. With `pinMemory: false`, the policy does not set `cpuset.mems`. A
container with the `memory.preserve.resource-policy.nri.io` annotation keeps
its `cpuset.mems`. It does not get the claimed nodes.

The policy does not set the memory limit of a container from its claims. The
limit is the one in the pod spec.

The policy tells a container which CPUs and memory nodes its claims got in
`/.nri-resource-policy/resources.sh`, for instance `CLAIMED_CPUS="2-3"` and
`CLAIMED_MEMS="0-1"`.

### Memory Policy of a Claim

A claim, or its device class, can set the Linux memory policy of the
containers holding the claim. The policy is given in a
`TopologyAwareClaimConfig` in the opaque configuration of the claim. This
claim takes one CPU of NUMA node 0 and one of NUMA node 1, and interleaves
the memory of its containers over the two nodes:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: interleaved
spec:
  spec:
    devices:
      requests:
      - name: first
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                device.attributes["topology-aware.nri.io"].level == "numanode" &&
                device.attributes["resource.kubernetes.io"].numaNode == 0
          capacity:
            requests:
              cpu: "1"
      - name: second
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                device.attributes["topology-aware.nri.io"].level == "numanode" &&
                device.attributes["resource.kubernetes.io"].numaNode == 1
          capacity:
            requests:
              cpu: "1"
      config:
      - opaque:
          driver: topology-aware.nri.io
          parameters:
            apiVersion: config.nri/v1alpha1
            kind: TopologyAwareClaimConfig
            memoryPolicy:
              mode: interleave
```

The `memoryPolicy` has these fields:

- `mode`: `default`, `preferred`, `bind`, `interleave`, `local`,
  `preferred-many` or `weighted-interleave`.
- `nodes`: the memory nodes of the policy. `all` means all nodes,
  `allowed-mems` the memory nodes of the container, `cpu-nodes` the nodes of
  the CPUs of the container, `cpu-packages` all nodes in the sockets of those
  CPUs, `max-dist:<distance>` the nodes within the distance of `cpu-nodes`,
  and a list such as `0,2-3` those nodes. Unset means `allowed-mems`.
- `flags`: `static-nodes`, `relative-nodes` or `numa-balancing`.
  `numa-balancing` works only with `bind` and `preferred-many`, and `local`
  takes neither `static-nodes` nor `relative-nodes`.

The mode, the nodes and the flags are the same as in the
`policy.memory-policy.nri.io` annotation of the memory-policy plugin, with
short names instead of the `MPOL_` names: `interleave` stands for
`MPOL_INTERLEAVE`, and `static-nodes` for `MPOL_F_STATIC_NODES`. The memory-policy plugin and a claim both set the
memory policy of a container. Use one or the other for a container.

The nodes are resolved for each container, from the CPUs it runs on and the
memory nodes it is allowed to use. A container may also use the nodes of its
memory claims. So a claim with CPUs on node 0 and HBM on node 4 can
interleave the memory of its containers over nodes 0 and 4. If the memory of
the container is not pinned (`pinMemory: false`), all nodes are allowed. A
container which names only some requests of a claim gets the nodes of those
requests. A config with
a `requests` list applies to the containers holding those requests only, so
the requests of a claim can have different memory policies. A container which
holds requests with different memory policies is refused.

The memory policy is set when the container is created. If the policy later
changes the memory nodes of the container, the kernel remaps the nodes of the
memory policy onto the new nodes, but it does not add nodes. A memory policy
for nodes 0-1 stays on two nodes when the memory nodes grow to 0-3.

A claim with a bad configuration fails to prepare, and the pod events say
why. A config may name only subrequests that the scheduler did not pick. It
then applies to no result, so the policy does not check it. Such a config can
be for another node, so its nodes or its class may not exist on this one.

Claims keep their CPUs when the plugin restarts. If the plugin restarts with a
configuration which cannot give a claim its CPUs, for example one which
reserves some of them, the claim moves to other CPUs of the same device, and
its containers move with it. If the claim needs CPUs of a claim on a larger
device, that claim moves to other CPUs of its device. If the device has too
few CPUs left for the claim, the plugin fails to start, and the status of the
configuration names the claim. Revert the configuration to start the plugin
again.

Claims also keep their memory nodes. A memory claim does not move. A new
configuration does not change the memory of a claim. A node can have less
memory after a restart, for example after a hardware change. If the node then
has too little memory for a claim, the plugin fails to start. The status of
the configuration names the claim.

If reverting the configuration does not help, drain the node, remove the cache
file `/var/lib/nri-resource-policy/cache` on the node, and restart the plugin.
A drain alone does not help. The plugin keeps a claim until the kubelet
unprepares it, and the kubelet cannot do that while the plugin is down, so the
drained pods stay in Terminating. Once the plugin starts without the cache,
the kubelet unprepares their claims and the pods go away. Pods which the drain
leaves running, such as DaemonSet pods, lose the CPUs of their claims.

### CPU Class of a Claim

A claim, or its device class, can set the [CPU class](#cpu-class-definitions)
of the claimed CPUs. The `cpuClass` field of a `TopologyAwareClaimConfig`
names an entry in `cpuClasses`.

The Helm chart adds a `DeviceClass` named `<class>.topology-aware.nri.io` for
each class in `config.cpuClasses` that a claim may use. Its selector picks only
CPU devices that list the class in their `cpuClasses` attribute. Its config sets
`cpuClass` to the class. With DRA enabled, the chart fails to render when
such a class name does not give a valid `DeviceClass` name. A valid name has
only lowercase letters, digits, `-` and `.`, and starts and ends with a letter
or a digit. The chart also fails when a class that a claim may use is named
`hp`, because its `DeviceClass` name would clash with
`hp.topology-aware.nri.io`. That `DeviceClass` is for [HP devices](#hp-devices).

This claim takes two CPUs and runs them with the `powersave` class:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: powersave-cpus
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: powersave.topology-aware.nri.io
          capacity:
            requests:
              cpu: "2"
```

The chart creates the device classes when you install or upgrade it. A class
added later through the `TopologyAwarePolicy` custom resource has no
`DeviceClass`. Write one in the form that the chart uses. This one is for the
class `eco`:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata:
  name: eco.topology-aware.nri.io
spec:
  selectors:
    - cel:
        expression: >-
          device.driver == "topology-aware.nri.io" &&
          "cpuClasses" in device.attributes["topology-aware.nri.io"] &&
          "eco" in device.attributes["topology-aware.nri.io"].cpuClasses
  config:
    - opaque:
        driver: topology-aware.nri.io
        parameters:
          apiVersion: config.nri/v1alpha1
          kind: TopologyAwareClaimConfig
          cpuClass: eco
```

The device class selector keeps the claim on nodes that can apply the class.
The policy sets the class on the claimed CPUs when the kubelet prepares the
claim. The pod can have any QoS class, because claimed CPUs are always
exclusive. A config with a `requests` list sets the class only on the CPUs of
those requests. When the claim is released, its CPUs get the
`sharedPoolCPUClass`. Without a `sharedPoolCPUClass`, the CPUs keep the claim's
class, as the exclusive CPUs of a container do. The policy may fail to write a
class setting to sysfs.
It then logs the error. The claim still prepares.

A request without `cpuClass` gets the `defaultExclusiveCPUClass`, as a
Guaranteed container without the `cpu-class` annotation does. The policy does
not save the default class with the claim. After a reconfiguration, claims
without a class get the new default. So a reconfiguration may change or remove
the default class while claims use it. If a claim may not use the default
class, requests without `cpuClass` get no class. The policy logs this at start
and on each reconfiguration.

A reconfiguration fails if it removes a class that a claim holds. It also
fails if it changes the class so that a claim may not use it. The old
configuration then stays. A restart with such a configuration fails. The
configuration status names the claim. The saved claims stay. Revert the
configuration to start the plugin again. A class with `pctPriority` is an
exception. The failed restart may already give the claimed CPUs the shared
pool's priority. The restart after the revert gives them their class again.

Preparing fails in these cases. The pod events say why.

- No class in `cpuClasses` has the name.
- The class is one that a claim may not use. The `cpuClasses` attribute of
  the devices lists the classes a claim may use.
- The config sets `cpuClass` for a request on a memory device. A config
  without a `requests` list applies to every request. So in a claim with
  memory requests, a config with `cpuClass` must list the CPU requests.
- Two configs set different classes for one request. For `memoryPolicy` and
  `irqAffinity`, a later config overrides an earlier one. For `cpuClass`, it
  does not. The scheduler picked the devices for the CPU class that the
  `DeviceClass` names. So the claim's own config must not change that class.

### HP Claims

A claim on an [HP device](#hp-devices) gets the HP class on its CPUs. The HP
class is the class with `pctPriority: high`. The claim needs no `cpuClass`
for it. When the kubelet prepares the claim, the policy associates its CPUs
to the HP CLOS. When the claim is released, its CPUs get the
`sharedPoolCPUClass`. Their punits then get the HP room back.

The policy takes the CPUs of an HP claim only from punits with HP room left.
From each punit, it takes at most the room left there. So a claim on
`cpudevmachinehp` can get CPUs of two sockets when no socket has room for all
of them. Of the CPUs within the room, the policy prefers those that PCT
suggests for the HP class.

Like any other claim, an HP claim can move to other CPUs of its device. Its
new CPUs get the HP class. They also stay within the HP room. So an HP claim
moves to another punit only as many CPUs as that punit has room for. A
claim on a CPU device can move away from these CPUs to make way for the HP
claim. It can also move to other CPUs inside the device of the HP claim. The
capacity of a smaller device counts the CPUs of an HP claim only as far as
they can move.

A container in the HP class also takes HP room if the policy pins its CPUs.
In a punit where an HP claim holds CPUs, the container must fit in the HP
room left there. Otherwise the policy refuses the container. It does not
look for other CPUs for it. In other punits, containers can take more HP
CPUs than the room. This harms no claim.

A restart or a reconfiguration checks that each held HP claim still fits in
the HP room. Fewer available CPUs leave less room. A restart moves a claim
that does not fit within the HP room. If it cannot, the restart fails.
Claims on smaller HP devices get the room first. A claim on a larger device
has more punits to move to. At a reconfiguration, the HP CPUs of containers
also take room. A reconfiguration with a claim that does not fit fails. The
old configuration then stays.

An HP claim holds the HP class. A reconfiguration fails if it renames or
removes that class. It also fails if the class loses `pctPriority: high` or
gets a setting that HP devices do not allow. It fails if no class with
`pctPriority: low` is left. It fails as well if the class becomes
`sharedPoolCPUClass`. The old configuration then stays. A restart
with such a configuration fails too. A restart or a reconfiguration also
fails if PCT no longer runs in managed mode, for example on a host without
SST. The configuration status names the claim. The saved claims stay. Undo
the change to start the plugin again.

Preparing an HP claim fails in these cases. The pod events say why.

- The config sets `cpuClass` for a request on an HP device. The HP device
  already gives the HP class.
- The device punits have less HP room left than the request asks for. The
  scheduler knows only the published capacity. Two claims that it allocates
  before the policy publishes the devices again can together ask for more
  than the room.

### IRQ Affinity of a Claim

A claim, or its device class, can steer IRQs to or away from the claim's
CPUs. The `irqAffinity` field in a `TopologyAwareClaimConfig` has the
`claim`, `mask` and `mode` fields from the `irq-affinity` annotation. They mean
what they mean in the annotation. [IRQ CPU Affinity Tuning](#irq-cpu-affinity-tuning)
describes them. The pod can have any QoS class, because claimed CPUs are
always exclusive.

This claim takes two CPUs of NUMA node 0. The IRQs of `eth0` run on these
CPUs. No other IRQ runs on them:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaimTemplate
metadata:
  name: eth0-cpus
spec:
  spec:
    devices:
      requests:
      - name: cpus
        exactly:
          deviceClassName: topology-aware.nri.io
          selectors:
          - cel:
              expression: >-
                device.attributes["topology-aware.nri.io"].level == "numanode" &&
                device.attributes["resource.kubernetes.io"].numaNode == 0
          capacity:
            requests:
              cpu: "2"
      config:
      - opaque:
          driver: topology-aware.nri.io
          parameters:
            apiVersion: config.nri/v1alpha1
            kind: TopologyAwareClaimConfig
            irqAffinity:
              claim:
              - "*eth0*"
              mask:
              - "*"
```

The policy sets the IRQ affinity when the kubelet prepares the claim. It
applies until the claim is released, also while none of the claim's
containers runs. A config with a `requests` list uses only the CPUs that those
requests get. An IRQ that several claims or containers claim gets the CPUs of
all of them. Masks and modes also work across claims and containers. When a
claim moves to other CPUs, its IRQs move with it. The policy saves the IRQ
affinity with the claim. A restart and a reconfiguration set it again. A claim
prepared again with another IRQ affinity fails.

A claim's `irqAffinity` field has no `devices` field. The policy does not
see the devices that other drivers give the claim. List the IRQs of these
devices in `claim` instead.

The kernel refuses to change the affinity of some IRQs, such as the managed
IRQs of NVMe drives. The policy then logs the IRQ. The claim still prepares.
The IRQ keeps its affinity.

Preparing fails in these cases. The pod events say why.

- `irqAffinity` has a `devices` field.
- `mode` has a value other than `mask-first` or `claim-first`.
- A pattern in `claim` or `mask` matches an IRQ that `controllableInterrupts`
  does not let the policy control.
- The config sets `irqAffinity` for a request on a memory device. A config
  without a `requests` list applies to every request. So in a claim with
  memory requests, a config with `irqAffinity` must list the CPU requests.

### Known Limitations

- A claim can fail to prepare when the node has too few free CPUs or too
  little free memory for it. The pod then waits until enough is free. This
  happens when the scheduler places the claim before the policy publishes a
  new capacity. It also happens when shared containers in a pool above the
  NUMA nodes need the CPUs. Their need is not in the capacity of any one node.
- The scheduler counts the capacity of each device on its own, also of devices
  which share CPUs or memory, such as a NUMA node and its socket. A claim can
  ask for more CPUs or memory of such devices than they have together. So can
  claims which the scheduler places before the policy publishes new
  capacities. Such a claim fails to prepare. Its pod does not start.
- The policy counts the memory of a claim. It does not limit how much memory
  the containers of a claim use. These containers can use more memory on the
  claimed nodes than the claim holds. Only the memory limit of a container
  stops this.
- The memory capacity of a device leaves out only the memory of containers
  and claims. It still counts the memory of the kernel and the memory that
  `kube-reserved` and `system-reserved` set aside. Without
  `DRANodeAllocatableResources`, claims and pods together can get more memory
  than the node allocatable.
- A container which does not fit next to claimed memory gets memory on more
  nodes. It keeps these nodes after the claim is released.
- The memory zone of a container can have both DRAM and HBM or PMEM nodes.
  The policy counts the memory of such a container in the whole zone. So the
  capacity of a DRAM device in the zone does not drop by that memory. The
  kernel can still place the memory of the container on the DRAM node.

## Cookbook

### Mixed Workloads with Different QoS Requirements

Deploy multiple containers with varying QoS on the same node, using pod
annotations and policy configuration:

```yaml
# High-priority realtime container
#   - SCHED_FIFO scheduling policy
#   - prefer isolated CPUs for the single requested one
---
apiVersion: v1
kind: Pod
metadata:
  annotations:
    prefer-isolated-cpus.resource-policy.nri.io/pod: "true"
    scheduling-class.resource-policy.nri.io/pod: "realtime"
spec:
  containers:
  - name: realtime-app
    resources:
      requests:
        cpu: "1"
        memory: "8Gi"
      limits:
        cpu: "1"
        memory: "8Gi"
# Prioritized task with elevated priority
#   - SCHED_OTHER scheduling policy with elevated priority
#   - burstable container (without resource limits)
#   - burstability limited to a NUMA node
---
apiVersion: v1
kind: Pod
metadata:
  annotations:
    scheduling-class.resource-policy.nri.io/pod: "prioritized"
    unlimited-burstable.resource-policy.nri.io/pod: "numa"
spec:
  containers:
  - name: prioritized-app
    resources:
      requests:
        cpu: "1500m"
        memory: "1Gi"

# Best-effort background task
#   - SCHED_IDLE to run only when nothing else needs CPU in the same pool
---
apiVersion: v1
kind: Pod
metadata:
  annotations:
    scheduling-class.resource-policy.nri.io/pod: "idle"
spec:
  containers:
  - name: background-task
    resources:
      requests:
        cpu: "100m"
        memory: "256Mi"
```

```yaml
apiVersion: config.nri/v1alpha1
kind: TopologyAwarePolicy
metadata:
  name: default
spec:
  preferIsolatedCPUs: false
  schedulingClasses:
  - name: realtime
    policy: fifo
    priority: 42
  - name: prioritized
    policy: other
    priority: 30
  - idle:
    policy: idle
```

### Multi-Tier Memory Applications

Use PMEM for warm-up and DRAM for active working set with pod annotations. If you
want this as a default, set it via your admission policy or template the pod
annotations at deployment time.

```yaml
apiVersion: v1
kind: Pod
metadata:
  annotations:
    memory-type.resource-policy.nri.io/container.app: dram,pmem
    cold-start.resource-policy.nri.io/container.app: |
      duration: 60s
spec:
  containers:
  - name: app
    resources:
      requests:
        memory: "32Gi"
      limits:
        memory: "32Gi"
```

### Co-located Pod Workloads

Prefer co-location of containers within the same pod by enabling the policy-level
setting, or use explicit affinity annotations:

```yaml
apiVersion: config.nri/v1alpha1
kind: TopologyAwarePolicy
metadata:
  name: default
spec:
  colocatePods: true
```

```yaml
apiVersion: v1
kind: Pod
metadata:
  annotations:
    resource-policy.nri.io/affinity: |
      backend:
      - match:
          key: name
          operator: Equals
          values:
          - frontend
        weight: 10
spec:
  containers:
  - name: frontend
    resources:
      requests:
        cpu: "2"
        memory: "4Gi"
  - name: backend
    resources:
      requests:
        cpu: "2"
        memory: "4Gi"
```

For more affinity options, see [Container Affinity and Anti-Affinity](#container-affinity-and-anti-affinity).

## Troubleshooting

In order to enable more verbose logging and metrics exporting from the
topology-aware policy, enable instrumentation and policy debugging from
the nri-resource-policy global config:

```yaml
instrumentation:
  # The topology-aware policy can exports various system and topology
  # zone utilisation metrics. Accessible in command line with
  # curl --silent http://$localhost_or_pod_IP:8891/metrics
  httpEndpoint: :8891
  prometheusExport: true
  metrics:
    enabled: # use '*' instead for all available metrics
    - policy
logger:
  debug:
    - policy
```
