# Deploy and configure

CAUTION: experimental. Interfaces may change.

This page explains how to install `nri-dra-driver-cxl`, how to configure
it and its claims, and what a container gets. It uses the words of the
[Vocabulary](index.md#vocabulary). The pages [local.md](local.md),
[pool.md](pool.md), [persistent.md](persistent.md) and
[leases.md](leases.md) explain how to use each kind of memory.

- [Requirements](#requirements)
- [Install with Helm](#install-with-helm)
- [RBAC and admission policies](#rbac-and-admission-policies)
- [Devices of cxl.nri.io](#devices-of-cxlnriio)
- [MemoryConfig](#memoryconfig)
- [Steering](#steering)
- [Containers without claims](#containers-without-claims)
- [Environment variables](#environment-variables)
- [What the memory contains](#what-the-memory-contains)
- [Example claims](#example-claims)
- [Flags](#flags)
- [Configuration file](#configuration-file)
- [Files on the node](#files-on-the-node)
- [Operations](#operations)

## Requirements

- Kubernetes v1.37 or later, with the [feature gates](#feature-gates)
  below.
- A container runtime with CDI and NRI enabled. The driver is tested
  with containerd 2 and not with CRI-O. Through NRI the driver keeps
  containers away from the CXL memory that they did not claim, steers
  their memory, and lends memory to them.
- cgroup v2.
- Linux 6.12 or later, with `CONFIG_CXL_REGION`, `CONFIG_DEV_DAX`,
  `CONFIG_DEV_DAX_CXL`, `CONFIG_DEV_DAX_KMEM`, `CONFIG_MEMORY_HOTPLUG`,
  `CONFIG_MEMORY_HOTREMOVE`, `CONFIG_FS_DAX` (without it every `mmap` of
  a dax device fails), `CONFIG_CPUSETS` and `CONFIG_MEMCG`. Devices of
  persistent memory also need `CONFIG_CXL_PMEM`, `CONFIG_LIBNVDIMM`,
  `CONFIG_BLK_DEV_PMEM`, `CONFIG_ND_PFN`, `CONFIG_BLK_DEV_LOOP` (for
  `access: cached`) and the filesystems that the node mounts
  (`CONFIG_EROFS_FS`, ...). A cluster filesystem needs its cluster stack
  on every host ([persistent.md](persistent.md#several-nodes)).
- The CXL and dax modules must be loaded on the nodes with CXL memory.
  On a node without `/sys/bus/cxl`, the driver publishes only the DRAM and
  the lease device.
- `/sys/devices/system/memory/auto_online_blocks` must be `offline`. The
  driver onlines the memory of `numa` slices and pool devices itself, and
  the kernel must never online a shared device as RAM. A new RAM region is
  bound to kmem for a moment before the driver takes it over. With
  `online`, the kernel onlines the region in a kernel zone, and the
  driver may then fail to offline it.
- No udev rule may online hot-added memory. The file `40-redhat.rules` of
  RHEL, CentOS Stream and Fedora has such a rule
  (`ATTR{state}="online_movable"` for `SUBSYSTEM=="memory"`,
  `ACTION=="add"`), and it applies whatever `auto_online_blocks` says.
  Override the file with a copy that has no "Memory hotadd request"
  section:

  ```bash
  sed '/^# Memory hotadd request/,/^LABEL="memory_hotplug_end"/d' \
      /usr/lib/udev/rules.d/40-redhat.rules > /etc/udev/rules.d/40-redhat.rules
  udevadm control --reload
  ```

  With such a rule, a Prepare offlines the memory again and again until
  it stays offline, and it fails after 30 s. It logs
  `memoryN: online again after offlining it (auto-onlined by udev?)`.

The driver image contains the `cxl` and `ndctl` tools that the driver
runs.

### Feature gates

| feature gate | used for |
|:-------------|:---------|
| `DRADeviceBindingConditions` | pool devices: the scheduler waits until the pool controller has attached the device |
| `DRAResourceClaimDeviceStatus` | pool devices: the pool controller writes the facts of the device into the claim status |
| `DRAConsumableCapacity` | many claims on one device: slices of a local memdev, regions, DRAM, `shares` of a shared device |
| `DRAPrioritizedList` | `firstAvailable` requests, for instance local memory first and then pool memory |
| `DRANodeAllocatableResources` | the node counts claimed memory against its allocatable memory, which the kubelet measured at its start ([Kubernetes and NUMA memory](#kubernetes-and-numa-memory)) |

The driver needs the first four gates. Without
`DRANodeAllocatableResources`, the API server drops
`nodeAllocatableResources` from the ResourceSlices of the driver. The
driver then logs a warning once and publishes its devices without the
field, so the node does not count claimed memory against its allocatable
memory. Turn a gate on in the API server, in the scheduler and in the
kubelet of every node, for instance with kubeadm:

```yaml
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
apiServer:
  extraArgs:
  - {name: feature-gates, value: DRANodeAllocatableResources=true}
scheduler:
  extraArgs:
  - {name: feature-gates, value: DRANodeAllocatableResources=true}
---
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
featureGates:
  DRANodeAllocatableResources: true
```

## Install with Helm

`make images` builds the image `nri-dra-driver-cxl` together with the
other images of the repository, from
[`cmd/plugins/dra-driver-cxl/Dockerfile`](blob:/cmd/plugins/dra-driver-cxl/Dockerfile).
The command `make PLUGINS=nri-dra-driver-cxl OTHER_IMAGE_TARGETS= BINARIES= images`
builds only this image. `IMAGE_REPO` and `IMAGE_VERSION` set its
repository and tag. The image is based on `gcr.io/distroless/static`. It
contains the driver (its entrypoint), the static `cxl-request`, the `cxl`
and `ndctl` tools of ndctl v85, and the licenses of all of them in
`/licenses/`.

The chart [`deployment/helm/dra-driver-cxl`](tree:/deployment/helm/dra-driver-cxl)
deploys the driver as a DaemonSet. [Its documentation](../../deployment/helm/dra-driver-cxl.md)
lists the values. The following example ignores one memdev, shares
another one, and runs the DaemonSet only on the nodes that have CXL
memory:

```bash
cat > cxl-values.yaml <<'EOF'
config:
  ignoreMemdevs: ["0xc100e2e0"]
  sharedMemdevs: ["0xc100e2e2"]
nodeSelector:
  example.com/cxl: "true"
EOF
helm install -n kube-system cxl deployment/helm/dra-driver-cxl -f cxl-values.yaml
```

The chart creates the DaemonSet `nri-dra-driver-cxl` with its
ServiceAccount, the ClusterRole and ClusterRoleBinding of the driver, the
admission policies of [RBAC and admission policies](#rbac-and-admission-policies),
a ConfigMap with the [configuration file](#configuration-file), and the
nine [DeviceClasses](index.md#deviceclasses). The pod of the DaemonSet
has these properties:

- It is privileged and runs in the host PID namespace. The NRI plugin
  needs this to read the cgroups of container processes, and the lease
  broker needs it to map the processes that connect to it to their
  containers.
- It mounts `/var/lib/kubelet/plugins`, `/var/lib/kubelet/plugins_registry`,
  `/var/run/cdi`, `/var/run/nri`, `/sys`, `/dev` and `/lib/modules` of the
  host at the same paths. The mounts of `/var/run/nri` and `/lib/modules`
  are read-only.
- It has `mountPropagation: Bidirectional` on `/var/lib/kubelet/plugins`,
  so the filesystems of mode `fs` that the driver mounts there reach the
  host, where the runtime binds them into containers.
- At start, it copies its static `cxl-request` to the host
  (`--lease-cli-source /bin/cxl-request`,
  `--lease-cli /var/lib/kubelet/plugins/cxl.nri.io/cxl-request`). The
  containers of lease claims get the copy mounted from there.

`helm uninstall -n kube-system cxl` removes the driver and its
DeviceClasses. Delete the pods that have claims of the driver first,
because the kubelet needs the running driver to unprepare their claims,
and the pool controller detaches a pool device only after that.

## RBAC and admission policies

The ClusterRole `nri-dra-driver-cxl` lets the driver get nodes. It also
lets the driver list, watch, create, update and delete ResourceSlices,
and get, list, create and delete ResourceClaims and pods in every
namespace, for the [companions of leases](leases.md#companion-objects).
The driver may also patch pods, so that it can make the kubelet sync a
companion pod.
With the Helm value `leases.enabled: false` the chart grants only get and
list of ResourceClaims, and no rights for pods, and it installs neither the
DeviceClass `cxl-lease` nor the companions' policy below. Two ValidatingAdmissionPolicies of the chart, bound with
`validationActions: [Deny]`, narrow these rights for the user
`system:serviceaccount:<release namespace>:nri-dra-driver-cxl`:

- `resourceslices-policy-nri-dra-driver-cxl` allows the driver to create,
  update and delete only the ResourceSlices of its own node
  (`spec.nodeName`) and of the chart's drivers (`spec.driver`). These are
  `cxl.nri.io` and, unless `pool.enabled` is `false`, `cxl-pool.nri.io`.
- `lease-companions-policy-nri-dra-driver-cxl` allows the driver to
  create and delete only pods and ResourceClaims that are named
  `cxl-lease-<lease>`. They need the labels `cxl.nri.io/lease=<lease>`,
  `cxl.nri.io/requester-uid` and `cxl.nri.io/node`, and the node label
  must name the node of the driver. The claims have one device request,
  of the classes `cxl-local` and `cxl-pool` or their `-shared` and
  `-persistent` variants, without `adminAccess`. A required node affinity
  (`matchFields` on `metadata.name`) pins the pods to the node of the
  driver. The pods have one ResourceClaim, the claim of their own name,
  and run `leases.companionImage` without a command or args. They have no
  volumes, host network, PID or IPC namespace, host ports, privileged
  containers or added capabilities. Their environment variables have a
  value or come from the pod's own fields and resources (`fieldRef`,
  `resourceFieldRef`), so the kubelet does not load a Secret or a
  ConfigMap into a companion. The policy does not limit
  `imagePullSecrets`, because Kubernetes adds the pull secrets of the
  namespace's ServiceAccount to every pod. The kubelet of the node reads
  the Secrets that a pod names there, and it passes them to no
  container. But the driver is privileged and has `hostPID`, so a
  compromised driver could take the kubelet's credentials and read such
  a Secret too. With `leases.priorityClassNames: []` (the default), a pod
  may have any priority class except `system-node-critical` and
  `system-cluster-critical`. With a list, a pod has no priority class or
  one from the list. Of an existing companion pod, the driver may change
  only the annotation `cxl.nri.io/kubelet-sync`.

The API server learns the node of the user from the token of the driver's
pod (the user extra `authentication.kubernetes.io/node-name`). The
policies therefore need the `ServiceAccountTokenPodNodeInfo` feature.
Without it, they refuse every request of the ServiceAccount.

Two things make the companion policy refuse the companions, and then the
leases fail:

- A mutating admission webhook adds volumes, containers, or variables
  from a Secret or a ConfigMap to the pods in the requesters'
  namespaces, or rewrites their images (sidecar injection, registry
  mirrors). Exempt the pods that have the label `cxl.nri.io/lease` from
  such a webhook.
- A `leases.priorityClassNames` list does not contain the `globalDefault`
  PriorityClass of the cluster. A companion pod has the priority class of
  the pod that requests the lease, and the `Priority` admission plugin
  gives a pod without a class the `globalDefault` class.

With `leases.namespaceLabels`, the chart adds a third policy,
`lease-namespaces-policy-nri-dra-driver-cxl`, which binds every user. It
allows only namespaces that have all those labels to have ResourceClaims
and ResourceClaimTemplates that request the class `cxl-lease`
([leases.md](leases.md#opting-in)).

## Devices of cxl.nri.io

The driver `cxl.nri.io` publishes the devices of a node in one pool. The
pool name is the node name. The ResourceSlices have at most 128 devices
each:

```yaml
- name: memdev-c100e2e1              # "memdev-" + serial in lower-case hex
  attributes:
    type:            {string: memdev}
    source:          {string: local}
    serial:          {string: "0xc100e2e1"}
    shared:          {bool: false}
    persistent:      {bool: false}
    size:            {int: 1073741824}          # usable RAM capacity of the memdev
    resource.kubernetes.io/numaNode: {int: 0}   # CPU NUMA node; absent if unknown
    memoryBlockSize: {int: 134217728}           # every slice is a multiple of it
  capacity:
    memory: {value: 1Gi, requestPolicy: {default: 1Gi, validRange: {min: 128Mi, step: 128Mi}}}
  allowMultipleAllocations: true
  nodeAllocatableResources: {memory: {mapping: {capacityKey: memory, capacityMultiplier: "1"}}}
- name: memdev-c100e2e2              # a shared local memdev (sharedMemdevs)
  attributes:
    type:            {string: memdev}
    source:          {string: local}
    serial:          {string: "0xc100e2e2"}
    shared:          {bool: true}
    persistent:      {bool: false}
    size:            {int: 1073741824}
    resource.kubernetes.io/numaNode: {int: 0}
  capacity:
    shares: {value: 1M}                         # no requestPolicy
  allowMultipleAllocations: true
- name: region0-numa2                # region0, online as NUMA node 2
  attributes:
    type:            {string: region}
    source:          {string: local}
    memoryNUMANode:  {int: 2}
    size:            {int: 2147483648}
    resource.kubernetes.io/numaNode: {int: 0}   # if all memdevs of the region agree
  capacity: {memory: {value: 2Gi}}
  allowMultipleAllocations: true
  nodeAllocatableResources: {memory: {mapping: {capacityKey: memory, capacityMultiplier: "1"}}}
- name: dram
  attributes:
    type:            {string: dram}
    source:          {string: local}
    memoryNUMANodes: {string: "0-1"}            # cpuset syntax
    size:            {int: 16777216000}
  capacity: {memory: {value: 16000Mi}}
  allowMultipleAllocations: true
  nodeAllocatableResources: {memory: {mapping: {capacityKey: memory, capacityMultiplier: "1"}}}
- name: lease
  attributes:
    type:            {string: lease}
  allowMultipleAllocations: true
```

| attribute | devices | value |
|:----------|:--------|:------|
| `type` | all | `memdev`, `region`, `dram` or `lease` |
| `source` | `memdev`, `region`, `dram` | `local` (pool devices have `pool`) |
| `size` | `memdev`, `region`, `dram` | bytes: the usable RAM capacity of a memdev (the persistent capacity of a persistent memdev), the online memory of a region, or the DRAM of the nodes |
| `serial` | `memdev` | `0x` and lower-case hex |
| `shared` | `memdev` | `true`: a memdev in `sharedMemdevs`. Its claims map the same bytes |
| `persistent` | `memdev` | `true`: persistent memory, used in modes `block` and `fs` |
| `memoryNUMANode` | `region` | the NUMA node of the region's memory |
| `memoryNUMANodes` | `dram` | the DRAM NUMA nodes, cpuset syntax |
| `resource.kubernetes.io/numaNode` | `memdev`, `region` | the CPU NUMA node of the device. It is absent if unknown (for a region: unless all its memdevs agree). This is the standard attribute, so `matchAttribute` can align the device with the devices of other drivers |
| `memoryBlockSize` | `memdev`, not shared, not persistent | the memory block size of the node in bytes |

- `memdev-<serial hex>` is a local memdev without a region. Every claim
  gets a slice of it ([local.md](local.md)). A memdev in `sharedMemdevs`
  has a `shares` capacity instead, and every claim maps the whole memdev
  ([local.md](local.md#shared-local-memdevs)). A persistent memdev also
  has a `shares` capacity ([persistent.md](persistent.md)).
- `<region>-numa<N>` is a region of RAM that exists already (the BIOS or
  an administrator created it), is enabled and has its memory online as
  NUMA node N. Its size is the size of its online memory. Claims consume
  its capacity, and the containers that opt in to steering are steered
  to N.
- `dram` is one device for all DRAM NUMA nodes, for steering. It is
  absent with `ignoreDRAM`.
- `lease` is the device of lease claims ([leases.md](leases.md)). It is
  absent with `--leases=false`.

A selector should test `type` first. Every device has `type`, and every
memory device has `source` and `size`. The other attributes exist on some
devices only, and a selector that reads an attribute that the device does
not have fails the allocation of the claim. The classes of the chart
guarantee the attributes of their devices. The pool controller publishes
pool devices under `cxl-pool.nri.io` with the same memdev attributes and
with `coherent` ([pool.md](pool.md#what-the-pool-controller-publishes)).
Local memdevs have no `coherent`.

The driver scans the node after udev events, after every Prepare and
Unprepare that changed its records, and at least every 2 minutes. It
writes the ResourceSlice when its devices have changed.

## MemoryConfig

Both drivers take one kind of opaque configuration, `MemoryConfig` of
apiVersion `cxl.nri.io/v1alpha1`, in claims and in DeviceClasses. The
`driver` field of an entry selects the driver that reads it. The
parameters are the same for local and pool devices. Every section and
every field is optional:

```yaml
config:
- opaque:
    driver: cxl-pool.nri.io            # or cxl.nri.io
    parameters:
      apiVersion: cxl.nri.io/v1alpha1  # for both drivers
      kind: MemoryConfig
      device:                          # how the device of a result is prepared
        mode: numa
      container:                       # how a container that uses the result is managed
        steering: {policy: auto}
      pool:                            # cxl-pool.nri.io only: for the pool controller
        opaque:
          fake-cxl-pool: {numaNode: 1}
```

Each section has one owner, which reads only that section:

| section | owner | when | its errors |
|:--------|:------|:-----|:-----------|
| `device` | the kubelet plugin of the device's driver | NodePrepareResources, per allocation result | fail the Prepare: the kubelet retries and the pod does not start |
| `container` | the NRI plugin | CreateContainer of a container that uses the result | invalid values fail the Prepare. Results of one container that disagree fail its CreateContainer, and the container is not created |
| `pool` | the pool controller of the device | after the allocation, before the attach | claim condition `cxl-pool.nri.io/AttachFailed` with reason `InvalidConfig`. The scheduler allocates the claim again until the binding timeout |

The driver checks the structure of `pool` (it allows no unknown fields
next to `opaque`), but it never checks the object of a controller.

### Fields

In the "set in" column, *class* means an entry of a DeviceClass, *claim*
means an entry of a claim, and *node* means the `defaults.container` of
the [configuration file](#configuration-file).

| field | values | default | set in | |
|:------|:-------|:--------|:-------|:-|
| `device.mode` | `numa`, `dax`, `block`, `fs` | by the device, below | class, claim | `numa`: system RAM of a NUMA node. `dax`: a dax device `/dev/daxX.Y` of its own to `mmap`. `block`, `fs`: devices of persistent memory only ([persistent.md](persistent.md)) |
| `device.readOnly` | `false`, `true` | `false`, and `true` in mode `fs` | class, claim | `dax`, `block`: the device node allows reads only. `fs`: `false` mounts read-write. `null` returns the default of the mode |
| `device.access` | `direct`, `cached` | `direct` when the filesystem has DAX | class, claim | `fs` only: file pages in the device (DAX) or in the page cache of the node |
| `device.fsType` | lower-case letters, digits, `_` and `-` | detected | class, claim | `fs` only: the expected type of the filesystem ([persistent.md](persistent.md#filesystems)) |
| `device.path` | an absolute path | `/run/cxl-fs/<KEY>` | class, claim | `fs` only: the directory of the filesystem in the container. It cannot be `/` or lie in `/dev`, `/proc`, `/sys`, `/run/cxl` or `/var/run/cxl` |
| `container.steering.policy` | `none`, `auto`, `first-dram`, `first-cxl`, `start-interleaved`, `end-interleaved`, `waypoints` | `none` | class, claim, node | how the allocations of the container are spread over the DRAM and CXL memory of its results ([Steering](#steering)) |
| `container.steering.waypoints` | list of `{targetUsages: [{memoryType: DRAM or CXL, usage: <quantity>}]}` | | class, claim, node | policy `waypoints` only, which needs them: the target usage per memory type at each waypoint. A type that is not listed keeps its usage of the previous waypoint. Usages never decrease, and at least one usage is above 0 |
| `container.steering.minStep` | quantity | a sixteenth of the smallest change of a usage between two waypoints, at most `maxStep` | class, claim, node | the smallest amount of new allocations after which the plan is evaluated again |
| `container.steering.maxStep` | quantity | the total quota | class, claim, node | the largest amount of new allocations after which the plan is evaluated again |
| `container.fencing` | `allowed-mems`, `none` | `allowed-mems` | node | whether containers are kept off the CXL NUMA nodes that they did not claim ([Containers without claims](#containers-without-claims)) |
| `pool.opaque.<key>` | an object that the controller defines | | class, claim of `cxl-pool.nri.io` | the settings of the pool controllers with controller key `<key>` ([pool.md](pool.md#configuration-of-a-pool-controller)) |

The modes by DeviceClass:

| class | modes | default |
|:------|:------|:--------|
| `cxl-local`, `cxl-pool` | `numa`, `dax` | `numa` |
| `cxl-local-shared`, `cxl-pool-shared` | `dax` | `dax` |
| `cxl-local-persistent`, `cxl-pool-persistent` | `block`, `fs` | none |
| `cxl-region`, `cxl-dram` | `numa` | `numa` |
| `cxl-lease` | none: no `device` settings | |

`readOnly` needs mode `dax`, `block` or `fs`, and `access`, `fsType` and
`path` need mode `fs`. Regions and DRAM work in mode `numa` only. If a
claim has regions or DRAM next to memdevs in mode `dax`, the entry with
`mode: dax` must list the memdev requests in its `requests`.

The kernel enforces read-only mode for every process of the container,
whatever its capabilities. Privileged containers are the exception,
because their device cgroup allows everything. Read-only is a property of
the claim and not of the device. Another claim of the same device may
write, and the readers see what it writes.

### Merge order

A driver resolves the configuration of every allocation result of a
claim in these steps:

1. It selects the entries of the result's driver that have no `requests`,
   that list the result's request, or, for a subrequest `r/s` of a
   `firstAvailable` request, that list `r` or `r/s`.
2. It orders the entries: first the entries of the DeviceClass, then the
   entries of the claim, each in the order of its list.
3. It decodes each entry alone, strictly and case-sensitively. It checks
   every entry of the driver this way, including an entry for another
   request.
4. It merges the parameters in that order as a JSON merge patch
   (RFC 7386). Objects merge field by field, scalars and lists
   (`waypoints`) replace the earlier value, and `null` removes a field,
   which returns it to its default.
5. It validates the result again and checks it against the device (type,
   shared, persistent, single host, coherent).

So a class with `device: {mode: dax}` and a claim with
`device: {readOnly: true}` give a read-only dax slice, and a claim with
`device: {mode: null}` of the same class gives a `numa` slice.

### Container settings

A container uses the results of the requests that it references. These
are all results of a claim that it lists without a `request`, and only
the result of the request that `resources.claims[].request` names. Only
those results count for the container: their memory counts for its
steering and its `cpuset.mems`, and their `container` sections apply to
it. A container that uses the `dax` request of a claim is neither steered
by the `numa` request of the same claim nor given its NUMA node, because
another container uses that request.

1. If several results of the container set the same `container` field,
   they must set the same value. A field that only some of the results
   set gets its value from those results. A conflict fails CreateContainer,
   and the container is not created.
2. The effective settings are the `defaults.container` of the
   configuration file, overlaid by these fields. The `waypoints`,
   `minStep` and `maxStep` of the defaults apply only if the results set
   no policy or set the policy of the defaults. For example, a claim with
   `policy: none` on a node whose default is
   `{policy: first-dram, maxStep: 1Gi}` is not steered. A container
   without results gets the defaults.
3. The effective steering takes `waypoints`, `minStep` and `maxStep`
   only with a policy other than `none`. Policy `waypoints` needs
   `waypoints`, and at least one of them needs a usage above 0, because
   a plan without usage has no NUMA node to steer to. Otherwise
   CreateContainer fails.

The `container` sections of different requests of one claim may differ,
because they reach different containers.

### Presets in DeviceClasses

A DeviceClass may carry `MemoryConfig` entries for its driver. They are
the first layer of the [merge](#merge-order), so a claim of the class can
change single fields of them. This is a class for dax slices:

```yaml
apiVersion: resource.k8s.io/v1
kind: DeviceClass
metadata: {name: cxl-local-dax}
spec:
  selectors:
  - cel: {expression: 'device.driver == "cxl.nri.io" && device.attributes["cxl.nri.io"].type == "memdev" && device.attributes["cxl.nri.io"].shared == false && device.attributes["cxl.nri.io"].persistent == false'}
  config:
  - opaque:
      driver: cxl.nri.io
      parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, device: {mode: dax}}
```

The Helm value `deviceClassConfig` gives the classes of the chart such an
entry. It maps a class name to a `MemoryConfig` body (`device`,
`container`, and `pool` for the classes of `cxl-pool.nri.io`, but only
`container` for `cxl-lease`). The following value turns steering on for
every container with memory of `cxl-local` or `cxl-pool`, unless its
claim says `container: {steering: {policy: none}}`:

```yaml
deviceClassConfig:
  cxl-local:
    container: {steering: {policy: auto}}
  cxl-pool:
    container: {steering: {policy: auto}}
```

A preset applies to every claim of the class, including the companion
claims of leases. The lease broker sets the mode and `readOnly` of a
companion itself, and the other fields of the preset apply to the
companion as to any claim. To turn steering on for every container of a
node, set `defaults.container.steering: {policy: auto}` in the
[configuration file](#configuration-file).

### Examples of configurations

This configuration turns steering on for the containers of a claim. For
pool memory, use `driver: cxl-pool.nri.io` instead:

```yaml
config:
- opaque: {driver: cxl.nri.io, parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, container: {steering: {policy: auto}}}}
```

This claim has requests for two containers. The container `app` uses
`numa` and is steered, DRAM first, in 1Gi steps. The container `cache`
uses `dax` and gets neither the NUMA node nor steering:

```yaml
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata: {name: app-memory}
spec:
  devices:
    requests:
    - {name: dram, exactly: {deviceClassName: cxl-dram,  capacity: {requests: {memory: 4Gi}}}}
    - {name: numa, exactly: {deviceClassName: cxl-local, capacity: {requests: {memory: 4Gi}}}}
    - {name: dax,  exactly: {deviceClassName: cxl-local, capacity: {requests: {memory: 1Gi}}}}
    config:
    - requests: [dram, numa]
      opaque: {driver: cxl.nri.io, parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, container: {steering: {policy: first-dram, maxStep: 1Gi}}}}
    - requests: [dax]
      opaque: {driver: cxl.nri.io, parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, device: {mode: dax}}}
---
apiVersion: v1
kind: Pod
metadata: {name: app}
spec:
  resourceClaims:
  - {name: mem, resourceClaimName: app-memory}
  containers:
  - name: app
    image: docker.io/library/python:3-alpine
    command: ["sleep", "infinity"]
    resources: {claims: [{name: mem, request: dram}, {name: mem, request: numa}]}
  - name: cache
    image: docker.io/library/python:3-alpine
    command: ["sleep", "infinity"]
    resources: {claims: [{name: mem, request: dax}]}
```

### Errors

An error message about a configuration starts with `MemoryConfig: ` and
the path of the field. If the error is in an entry, the message names the
entry as `FromClass` or `FromClaim` and gives its index among the entries
of its source, counted from 0. Both drivers put `DRIVER: claim NS/NAME: `
before this text in a Prepare error, and `request R: ` or
`device D (memdev 0xS): ` before an error about a result. A
CreateContainer error starts with `container NS/POD/CTR: ` and names
where the settings came from:

```
cxl.nri.io: claim ns/a: MemoryConfig: FromClaim config 0: json: unknown field "device.online"
cxl.nri.io: claim ns/a: request mem: MemoryConfig: device.readOnly needs mode dax
cxl-pool.nri.io: claim ns/b: device pooled0 (memdev 0xc1ee0001): MemoryConfig: device.mode block needs a persistent device
container ns/pod/ctr: container.steering.policy: claim ns/a request r says first-cxl, claim ns/b request s says none
container ns/pod/ctr: MemoryConfig: container.steering.maxStep needs a policy other than none (policy none (default), maxStep 1Gi from claim ns/a request r)
```

## Steering

Steering is opt-in. The NRI plugin steers a container when its effective
`container.steering.policy` ([Container settings](#container-settings))
is not `none` and its results have memory in mode `numa`. A claim opts in
with one line ([Examples of configurations](#examples-of-configurations)),
a DeviceClass opts in all its claims
([Presets in DeviceClasses](#presets-in-deviceclasses)), and a node opts
in all its containers (`defaults.container.steering` in the
[configuration file](#configuration-file)).

The NRI plugin finds the results of a container by their markers
(`CXL_CLAIM_<uid>_<n>`). The DRAM quota is the consumed capacity of every
`dram` device. The CXL quota is the consumed capacity of every `region`
device, every `numa` slice and every pool device in mode `numa`. The
policy decides how the container uses the quotas:

| policy | |
|:-------|:-|
| `none` | not steered (default) |
| `auto` | by the memory types of the results: `first-cxl` with only CXL memory, `first-dram` with only DRAM, `start-interleaved` with both |
| `first-dram` | the DRAM quota first, then CXL |
| `first-cxl` | the CXL quota first, then DRAM |
| `start-interleaved` | DRAM and CXL interleaved until the smaller quota is used, then the rest of the other |
| `end-interleaved` | the excess of the larger quota first, then interleaved |
| `waypoints` | along `waypoints` |

A quota is per memory type. Every policy spreads the usage of a memory
type evenly over the NUMA nodes of that type, also when the results of
the container have different sizes on these nodes.

The policies work through three controls. The NRI plugin adds NUMA nodes
to the container's `cpuset.mems` as the plan reaches them, and it never
migrates memory. It sets the memory policy of the container's threads.
It also throttles each step with `memory.high`. Past the last waypoint,
the container keeps the memory policy of the last segment of the plan,
and `memory.high` is `max`. The container's allocations go on in that
direction beyond its claims, as far as `memory.max` and the free memory
of the NUMA nodes allow. The steering resumes when the usage of the
container drops below the last waypoint again by `minStep` or more.

A container that has only CXL memory onlined as movable has no NUMA node
with normal (not movable) memory in its `cpuset.mems`. The container
would not start in that case, because unmovable user allocations, such as
pipe buffers, obey `cpuset.mems` but cannot use movable memory. The
steering therefore adds the nearest NUMA node with normal memory to the
`cpuset.mems`. The memory policy keeps the allocations of the container
on the CXL NUMA node.

Steering does not suit every workload. It narrows `cpuset.mems` to the
NUMA nodes of the plan, and it holds the cgroup at `memory.high` until the
plan moves on. At each step, it sets the memory policy of the processes
of the container. Between the steps, it looks for new processes once a
second and sets their memory policy too. A process that `kubectl exec`
starts has the default memory policy until then. Leave workloads that
place their memory themselves, such as HPC applications and databases,
unsteered. A steered container cannot take a `numa` lease
([leases.md](leases.md#limitations)).

Steering can crash or disturb the programs that it steers. The NRI
plugin sets the memory policy of a running process by injecting a
`set_mempolicy` system call into each of its threads with ptrace. For a
moment, the injection writes that system call and a breakpoint
instruction into the code of the process. A task that shares the memory
of the process and runs meanwhile can execute that code and kill the
process with SIGTRAP. Such a task can be a thread that the plugin could
not stop, a thread that appeared during the injection, or a child made
with `vfork`. Such children are common: glibc's `posix_spawn`, Go's
`os/exec` and Python's `subprocess` make them to start other programs.
The process dies in the same way if the driver is killed during an
injection, because the kernel then resumes the thread with that code in
place. So the driver lets the running injections finish before it stops.
When the runtime closes the NRI connection, the driver waits for them
for at most 5 seconds before it exits
([A restart of the runtime](#a-restart-of-the-runtime)).

If the process ignores SIGTRAP or a thread blocks it, the injection sets
the action of SIGTRAP back to the default and unblocks it, so a later
SIGTRAP kills the process. A SIGTRAP handler of a thread that does not
block the signal stays. The injection can also lose a signal that arrives
meanwhile, and kill a 32-bit process. It leaves the nodemask in the
memory below the stack pointer of each thread. A thread in an
uninterruptible sleep stalls the injection without a time limit, and the
stop of the container waits for it. The first injection happens when the
container starts, before the runtime executes the workload. The process
is then the init process of the OCI runtime, which for runc is a threaded
Go program. The injection leaves out the worker threads that the kernel
runs in a process, such as io_uring workers and vhost tasks, because
they run no user code. Such a worker keeps the memory policy that its
creator had when the kernel started it.

Threaded programs may misbehave. Use steering for experiments or with
programs that are simple enough: few threads, no subprocesses, no
tracer, and no use of SIGTRAP. Steering is off unless a claim, a
DeviceClass or the node defaults opt in.

A restart of the driver neither continues the steering of running
containers nor steers the containers that were created while the driver
was down. The driver manages them like containers that are not steered,
and they keep their memory policies. The restarted driver sets the
`memory.high` of the containers that it steered to `max`, as it does when
a steering ends.

Steering needs the following:

- An amd64 node.
- Ptrace access to the processes of the container, because the NRI plugin
  stops their threads to set their memory policy. This needs
  `CAP_SYS_PTRACE`, the host PID namespace (the chart has both) and a
  Yama `ptrace_scope` below 3.
- A seccomp profile of the container that allows `set_mempolicy`.
  containerd's `RuntimeDefault` allows it only with `CAP_SYS_NICE`.
- `memory.high` set to `max` at the start of the container, because
  steering never replaces a bound that others set, such as the kubelet's
  MemoryQoS.

If the steering of a container cannot start, or if its process refuses
the memory policy after the first step, the driver manages the container
like a container that is not steered, and the NRI plugin logs one warning
with the reason:

```
failed to start memory steering: <reason>; memory fenced
memory steering ended: <reason>; memory fenced
```

The driver manages a container that is not steered (policy `none`, or no
`numa` memory) like a [container without claims](#containers-without-claims).
With fencing `allowed-mems`, its `cpuset.mems` has the NUMA nodes of its
`numa` results and leases next to its own NUMA nodes. The driver leaves
its memory policy and `memory.high` alone. The kernel allocates its
memory from the NUMA nodes of its CPUs first. The workload binds memory
to the CXL NUMA node itself with the number in `CXL_<KEY>_NUMA_NODE`, for
example with `numactl --membind` or `mbind`. Its `dram` and `region`
results reserve capacity only.

At verbosity 3, the NRI plugin logs how it manages every container. The
log shows the effective policy and fencing and where they came from:

```
NRI CreateContainer: ctr=<ctr>: memory steered (steering auto from claim ns/a request r, fencing allowed-mems (default))
NRI CreateContainer: ctr=<ctr>: memory fenced (steering none (default), fencing allowed-mems (default))
```

## Containers without claims

The driver keeps the NUMA nodes on which it onlines CXL memory away from
the containers that have not claimed memory there. These are the NUMA
nodes of `numa` slices and of pool devices in mode `numa`, including
those of the companion claims of leases. The NUMA nodes of `region`
devices (regions that the driver did not create) and of DRAM are not
among them, because they are system RAM from boot and host processes and
running containers use them.

A container gets such a NUMA node only in one of two ways:

- It has a `numa` result on the NUMA node. A steered container gets the
  NUMA node from the steering. Any other container gets it in its
  `cpuset.mems` next to its own NUMA nodes.
- It has a lease in mode `numa`, which lends the NUMA node
  ([leases.md](leases.md#flow)).

Every container that is not steered gets a `cpuset.mems` that contains
its own NUMA nodes without these CXL NUMA nodes, plus the NUMA nodes of
its `numa` results and leases. Its own NUMA nodes are the `cpuset.mems`
of its spec (set by the kubelet memory manager or an earlier NRI plugin),
or all NUMA nodes with memory if the spec has none. The driver updates
the running containers before the memory of a new NUMA node goes online,
so they do not see the node. The driver waits up to 10 s for the
updates. After that, the memory goes online anyway, and the log says
`fencing NUMA node <n> did not finish in 10s: its memory goes online anyway`.
The driver tries a failed update again every 60 s. Until an update
succeeds, a container without `cpuset.mems` in its spec can allocate on
the new node, because it inherits every NUMA node with memory. A NUMA
node stays fenced off after its last claim is released, until the
driver restarts.

`defaults.container.fencing` in the configuration file selects this
behavior for every container of the node. Claims and DeviceClasses cannot
set it:

| value | |
|:------|:-|
| `allowed-mems` | (default) a container that has not claimed memory on a CXL NUMA node of the driver does not have that node in its `cpuset.mems`. It cannot allocate there even with `mbind` or `set_mempolicy`, and the kernel OOM-kills a container that runs out of other memory instead of letting it spill to CXL memory. |
| `none` | the driver leaves containers as they are: a container without its own `cpuset.mems` inherits every NUMA node with memory, including CXL NUMA nodes |

Steering and leases work with both values. At start, the driver logs the
node defaults:

```
defaults.container.fencing: allowed-mems: containers get the CXL NUMA nodes of the driver only by claims and leases
defaults.container.steering.policy: none: containers are steered only when their claims opt in
```

The fencing does not cover these cases:

- Pod sandboxes (the `pause` containers): NRI cannot update their
  `cpuset.mems`. The pause process allocates nothing after its start.
- Processes outside containers (kubelet, the container runtime and
  systemd services) keep every NUMA node.

An NRI resource policy that sets the `cpuset.mems` of containers
(nri-resource-policy balloons or topology-aware) needs
`defaults.container.fencing` set to `none` and no steering. NRI refuses a
container whose `cpuset.mems` two plugins set, and then the container is
not created.

## Kubernetes and NUMA memory

The kubelet reads the node's memory once, when it starts, and reports it
as the node's memory capacity until it starts again. The memory that the
driver onlines later, such as the `numa` slices of local memdevs and the
pool devices in mode `numa`, is not part of that figure. Region devices
are part of it, because their memory is online from boot.

With `DRANodeAllocatableResources`, the scheduler counts the memory of a
claim on a `dram`, `memdev` or `region` device against the node's
allocatable memory. So a `numa` claim competes for the same figure as
DRAM, although its memory is CXL memory:

- The scheduler does not place a pod whose `numa` claim is larger than
  the node's free allocatable memory, even if the CXL memory is free.
- The kubelet limits the memory of all pods together with the
  `memory.max` of the `kubepods` cgroup. It sets this limit from the same
  figure, and the kernel charges DRAM and CXL pages to it alike.

When the kubelet restarts while CXL NUMA nodes are online, it counts
their memory as the node's memory. Most pods cannot use that memory,
because the driver keeps them away from CXL NUMA nodes ([Containers
without claims](#containers-without-claims)). For local `numa` claims the
figures still agree, because the scheduler counts each claim with the
size of its slice. However, no claim accounts for two kinds of this
memory. The first kind is the memory of pool devices in mode `numa`,
because pool devices have no `nodeAllocatableResources`. The second kind
is the CXL memory that the driver releases after the restart. Until the
kubelet restarts again, the scheduler can place pods that request memory
in their `resources` against this memory, so the node overcommits DRAM.

The kubelet also sees each CXL NUMA node as a NUMA node without CPUs:

- The Topology Manager counts it toward `max-allowable-numa-nodes` (8 by
  default). If the node has more NUMA nodes than that, the kubelet does
  not start with a Topology Manager policy other than `none`.
- The Memory Manager policy `Static` saves the NUMA nodes and their
  memory in a checkpoint. The kubelet does not start with this policy if
  the NUMA nodes differ from the checkpoint, for example because a CXL
  NUMA node appeared or went away after the last start.

Until Kubernetes handles CXL NUMA memory, these settings avoid most of
the problems:

- Request DRAM with claims on the `dram` device, so the scheduler checks
  the request against the DRAM capacity that the driver publishes.
- Use the Memory Manager policy `None` on nodes with CXL memory.
- If you can, restart the kubelet when no CXL NUMA memory of the driver
  is online, so its memory figure stays the DRAM of the node.

## Environment variables

Every memory device of a claim and the memory of every lease give a
container the same set of variables:

| variable | value | present for |
|:---------|:------|:------------|
| `CXL_<KEY>_SERIAL` | `0x<hex>` | memdevs (local and pool) |
| `CXL_<KEY>_SHARED` | `0` or `1` | memdevs: the attribute `shared`, whatever the `shares` request |
| `CXL_<KEY>_MODE` | `numa`, `dax`, `block` or `fs` | every memory device |
| `CXL_<KEY>_SIZE` | bytes | every memory device: what the claim or lease got (the slice of a local memdev, the whole pool device, or the consumed capacity of a region or DRAM). In modes `block` and `fs` it is the size of the fsdax namespace |
| `CXL_<KEY>_NUMA_NODE` | NUMA node | mode `numa`: slices, pool devices, regions |
| `CXL_<KEY>_NUMA_NODES` | cpuset syntax | `dram` |
| `CXL_<KEY>_DAX` | `/dev/daxX.Y` | mode `dax`: the device node of a claim, or the host path of a lease (informational, because the container has no such node) |
| `CXL_<KEY>_FD` | file descriptor number | leases of modes `dax` and `block`, in the command of `cxl-request ... --exec`, instead of `DAX` or `PATH` |
| `CXL_<KEY>_PATH` | path | mode `block`: the block device node of a claim, or the host path of a lease (informational). Mode `fs`: the directory of the filesystem in the container (the `path` of a claim, or `/run/cxl/fs/<name>` for a lease) |
| `CXL_<KEY>_ACCESS` | `direct` or `cached` | mode `fs`: the effective access |
| `CXL_<KEY>_FS_TYPE` | filesystem type | mode `fs`: the type that is mounted |
| `CXL_<KEY>_READ_ONLY` | `0` or `1` | modes `dax`, `block` and `fs` |

`<KEY>` is the serial of a memdev in upper-case hex without `0x`
(`C100E2E1`), `REGION<n>` for a region (`REGION0`) and `DRAM` for the
DRAM. The second and later devices with the same key in one claim (two
slices of one memdev, two requests on one region) get the suffix `_2`,
`_3` and so on, for example `C100E2E1_2`. The count runs over the
allocation results of the claim, whatever requests a container
references. A program finds what it got by scanning `CXL_*_MODE`.

Other variables:

| variable | |
|:---------|:-|
| `CXL_CLAIM_<uid>_<n>=1` | the marker of allocation result n of a claim (the claim uid with `_` for `-`). The NRI plugin uses it to find the results that a container uses |
| `CXL_LEASE_SOCKET=/run/cxl/cxl.sock` | containers of claims on `cxl-lease` |
| `CXL_LEASE=<id>` | the output of `cxl-request env` and the commands of `cxl-request ... --exec` ([leases.md](leases.md)) |

The variables and device nodes come from CDI devices, one for each
allocation result of a claim: `cxl.nri.io/device=claim-<uid>-<n>` and
`cxl-pool.nri.io/device=claim-<uid>-<n>`. Each CDI device has the
marker, the variables and the device node (or, in mode `fs`, the bind
mount) of its own result only. The kubelet gives a container the CDI
devices of the requests that it references, or all of them if it names no
request. If a container has two claims of the same memdev, both set the
same variable names, and the container sees one value of each.

## What the memory contains

- Mode `numa`, from any source: the memory is system RAM, and the kernel
  gives a process only zeroed pages.
- `dax` slices of local memdevs: the driver writes zeros to the whole
  slice before the claim gets it, so a claim never reads what an earlier
  claim left there.
- Unshared pool devices in mode `dax`: the content stays. Nothing clears
  the device between claims, so a claim, possibly on another node, reads
  what the previous claim wrote.
- Shared local memdevs: every claim and lease of the memdev on the node
  sees the same bytes. The driver zeroes them only when it creates the
  region, so a claim reads what the last writer left, even after the
  memdev was idle, until the node reboots
  ([local.md](local.md#shared-local-memdevs)).
- Shared pool devices: every host that has the device attached sees the
  same bytes, as long as the pool keeps the device.
- Devices of persistent memory: the data and the namespace labels stay as
  long as the device keeps them, also while no host has it attached and
  across reboots. A new device is all zeros and has no labels. The driver
  never zeroes a persistent device ([persistent.md](persistent.md)).

## Example claims

[`deployment/samples/dra-driver-cxl`](tree:/deployment/samples/dra-driver-cxl)
has a complete claim and pod for each case:

| sample | class | configuration | the container gets |
|:-------|:------|:--------------|:-------------------|
| [local-numa.yaml](blob:/deployment/samples/dra-driver-cxl/local-numa.yaml) | `cxl-local` | | a slice as RAM. The container is not steered and has the NUMA node in its `cpuset.mems` |
| [local-dax-readonly.yaml](blob:/deployment/samples/dra-driver-cxl/local-dax-readonly.yaml) | `cxl-local` | `device: {mode: dax, readOnly: true}` | a read-only dax slice |
| [local-dax-shared-claim.yaml](blob:/deployment/samples/dra-driver-cxl/local-dax-shared-claim.yaml) | `cxl-local` | `device: {mode: dax}` | one ResourceClaim that several pods reference: the same slice in all of them |
| [local-shared-writer-readers.yaml](blob:/deployment/samples/dra-driver-cxl/local-shared-writer-readers.yaml) | `cxl-local-shared` | readers: `shares: "1"`, `device: {readOnly: true}` | a writer that has the memdev alone, then readers of one share each |
| [local-persistent-fs.yaml](blob:/deployment/samples/dra-driver-cxl/local-persistent-fs.yaml) | `cxl-local-persistent` | `device: {mode: block}`, then `{mode: fs, readOnly: false}` and `{mode: fs}` | a formatter of an ext4, then a read-write and a read-only pod of it ([persistent.md](persistent.md)) |
| [pool-numa.yaml](blob:/deployment/samples/dra-driver-cxl/pool-numa.yaml) | `cxl-pool` | | a whole pool device as a new NUMA node |
| [pool-dax.yaml](blob:/deployment/samples/dra-driver-cxl/pool-dax.yaml) | `cxl-pool` | `device: {mode: dax}` | the pool device as a dax device |
| [pool-shared-writer-readers.yaml](blob:/deployment/samples/dra-driver-cxl/pool-shared-writer-readers.yaml) | `cxl-pool-shared` | readers: `shares: "1"`, `device: {readOnly: true}` | a writer that has the device alone, then readers on any node |
| [pool-persistent-erofs.yaml](blob:/deployment/samples/dra-driver-cxl/pool-persistent-erofs.yaml) | `cxl-pool-persistent` | `device: {mode: block}`, then `{mode: fs}` | a writer of an erofs image, then readers on any node |
| [pool-persistent-fs-rw.yaml](blob:/deployment/samples/dra-driver-cxl/pool-persistent-fs-rw.yaml) | `cxl-pool-persistent` | `device: {mode: block}`, then `{mode: fs, readOnly: false}` and `{mode: fs}` | a formatter of an ext4, then a read-write and a read-only pod of it on one node |
| [local-then-pool-dax.yaml](blob:/deployment/samples/dra-driver-cxl/local-then-pool-dax.yaml) | `cxl-local`, then `cxl-pool` | `device: {mode: dax}` for both drivers | a `firstAvailable` request: local memory if a local memdev has room, else pool memory |
| [region-dram-policy.yaml](blob:/deployment/samples/dra-driver-cxl/region-dram-policy.yaml) | `cxl-dram`, `cxl-region` | `container: {steering: {policy: first-dram}}` | steering, DRAM first, then a region |
| [lease.yaml](blob:/deployment/samples/dra-driver-cxl/lease.yaml) | `cxl-lease` | | the lease socket and `cxl-request` ([leases.md](leases.md)) |

The samples need the devices that their selectors name or that the e2e
VMs have. The persistent samples with ext4 need `fsTypes: [erofs, ext4]`
on the nodes. To request a specific memdev, add a selector on its serial:

```yaml
requests:
- name: mem
  exactly:
    deviceClassName: cxl-local
    capacity: {requests: {memory: 128Mi}}
    selectors: [{cel: {expression: 'device.attributes["cxl.nri.io"].serial == "0xc100e2e1"'}}]
```

The container of `local-numa.yaml` sees these variables:

```
CXL_C100E2E1_MODE=numa
CXL_C100E2E1_NUMA_NODE=2
CXL_C100E2E1_SERIAL=0xc100e2e1
CXL_C100E2E1_SHARED=0
CXL_C100E2E1_SIZE=134217728
CXL_CLAIM_<uid>_0=1
```

The container of `pool-dax.yaml` sees:

```
CXL_C1EE0001_DAX=/dev/dax0.0
CXL_C1EE0001_MODE=dax
CXL_C1EE0001_READ_ONLY=0
CXL_C1EE0001_SERIAL=0xc1ee0001
CXL_C1EE0001_SHARED=0
CXL_C1EE0001_SIZE=536870912
CXL_CLAIM_<uid>_0=1
```

The container of `region-dram-policy.yaml` sees:

```
CXL_CLAIM_<uid>_0=1
CXL_CLAIM_<uid>_1=1
CXL_DRAM_MODE=numa
CXL_DRAM_NUMA_NODES=0-1
CXL_DRAM_SIZE=67108864
CXL_REGION0_MODE=numa
CXL_REGION0_NUMA_NODE=2
CXL_REGION0_SIZE=67108864
```

[persistent.md](persistent.md#claims) has the variables of modes `block`
and `fs`.

## Flags

The flags `--node-name` and `--kubeconfig` take their defaults from the
environment variables `NODE_NAME` and `KUBECONFIG`. Both `-flag` and
`--flag` work.

| flag | default | |
|:-----|:--------|:-|
| `--node-name` | `$NODE_NAME` | the node of the driver (required) |
| `--kubeconfig` | `$KUBECONFIG` | empty: the in-cluster configuration |
| `--cdi-root` | `/var/run/cdi` | where the CDI spec files are written |
| `--config` | (none) | the [configuration file](#configuration-file), JSON or YAML |
| `--nri-name` | `dra-driver-cxl` | NRI plugin name |
| `--nri-idx` | `30` | NRI plugin index (place in the plugin chain, higher is later) |
| `--pool` | `true` | run the pool driver `cxl-pool.nri.io`. `false` disables it |
| `--pool-prepare-timeout` | `30s` | how long the pool driver waits for the memdev of a pool device to appear, and then for the kernel to set up its region |
| `--leases` | `true` | lend memory to running containers: publish the `lease` device, serve lease sockets, create companions (needs NRI) |
| `--lease-cli` | `/usr/local/bin/cxl-request` | host path of the static `cxl-request`, mounted into the containers of lease claims |
| `--lease-cli-source` | (empty) | at start, before any CDI spec is written, copy this file to `--lease-cli` (mode 0755, replaced atomically) |
| `--lease-wait` | `120s` | how long a lease request waits for Ready if the request gives no time. The maximum is `1h` |
| `--lease-companion-image` | `registry.k8s.io/pause:3.10` | image of the companion pods of leases |
| `--lease-max-connections` | `64` | the maximum number of open connections of the lease socket of one lease claim. The driver closes an extra connection at once |
| `--lease-idle-timeout` | `10m0s` | how long a connection of a lease socket may stay without a request before the driver closes it |
| `--lease-max-per-pod` | `16` | the maximum number of leases of the containers of one pod. The driver refuses a request beyond it |
| `--lease-max-per-node` | `32` | the maximum number of leases of the node. The driver refuses a request beyond it |
| `--lease-requests-per-minute` | `32` | the maximum number of lease requests of one lease claim per minute, which is also the burst size. The driver answers a request beyond it with `too many requests` |
| `--new-state` | `false` | start with a new `state.json` when neither `state.json` nor `state.json.prev` can be used ([An unreadable state](#an-unreadable-state)) |
| `--forget-provenance` | (none) | a serial (`0x<hex>` or decimal) whose remembered provenance the driver removes at start, so a memdev with that serial is new again. You can repeat the flag or give a comma-separated list ([Forgetting a serial](#forgetting-a-serial)) |

The driver refuses to start with a negative value of `--lease-wait` (also one above `1h`), `--lease-max-connections`, `--lease-idle-timeout`, `--lease-max-per-pod`, `--lease-max-per-node` or `--lease-requests-per-minute`. For the limits, `--lease-wait` and `--pool-prepare-timeout`, `0` means the default. So `--lease-wait 0s` does not make requests return at once, unlike the `--wait 0s` of a request ([leases.md](leases.md#cxl-request)).

The driver accepts `-v` and the other logging flags of klog too.
`nri-dra-driver-cxl -help` lists them all. The driver stops on SIGTERM
and SIGINT, also while it starts. A second signal during the stop kills
it at once.

## Configuration file

`--config FILE` (the `config` value of the Helm chart) names a JSON or
YAML file. The driver refuses unknown keys. All keys are optional:

```yaml
ignoreMemdevs: ["mem0", "0xc100e2e0"]
sharedMemdevs: ["0xc100e2e2"]
manageMemdevs: true
memdevSettings:
- memdev: "0xc1ffe2ef"
  usableSize: 128Gi
- memdev: "0xc100f5e2"
  coherent: true
fsTypes: [erofs, ext4]          # default [erofs]
verifyAddressing: true
defaults:
  container:
    steering: {policy: none}    # none (default) | auto | first-dram | ...
    fencing: allowed-mems       # allowed-mems (default) | none
```

| key | type | default | |
|:----|:-----|:--------|:-|
| `ignoreMemdevs` | list of memdevs | | memdevs to leave alone |
| `sharedMemdevs` | list of memdevs | | local memdevs to publish as shared: their claims and leases map the whole memdev ([local.md](local.md#shared-local-memdevs)) |
| `ignoreRegions` | list of strings | | regions to leave alone (`region0`) |
| `ignoreNUMANodes` | list of integers | | NUMA nodes to leave alone |
| `ignoreDRAM` | bool | `false` | publish no `dram` device |
| `manageMemdevs` | bool | `true` | publish the local memdevs that have no region and create their regions for claims ([local.md](local.md#what-the-driver-publishes)) |
| `memdevSettings` | list | | settings of single local memdevs. `memdev` names the memdev. `usableSize` (quantity) limits a memdev of RAM: the driver publishes and maps only its first `usableSize` bytes ([local.md](local.md#broken-and-aliased-memory)). `coherent` (bool, default `false`) says that the memory is coherent between the hosts that share it, so a cluster filesystem may be read-write on it ([persistent.md](persistent.md#several-nodes)) |
| `fsTypes` | list of strings | `[erofs]` | the filesystem types that mode `fs` mounts on the node, for both drivers. A type that you add to the list trusts every party that can write the devices of the node raw ([persistent.md](persistent.md#filesystems)). `[]` mounts nothing |
| `verifyAddressing` | bool | `true` | run an address line test on every new region of a local memdev of RAM, and use only the distinct bytes of a memdev whose memory aliases ([local.md](local.md#broken-and-aliased-memory)) |
| `defaults.container.steering` | object | `{policy: none}` | the steering of every container of the node whose results do not set it ([Steering](#steering)) |
| `defaults.container.fencing` | string | `allowed-mems` | `allowed-mems` or `none` ([Containers without claims](#containers-without-claims)) |

A memdev is named by `mem<N>`, `cxl/mem<N>` or its serial (decimal or
`0x` hex, any case). The lists `ignoreMemdevs` and `sharedMemdevs` accept
also `<major>:<minor>` (`251:0`). The serial is the only form that does
not change across reboots. The `defaults` key has the `container` section
of a [MemoryConfig](#fields) only, and the driver decodes it strictly and
case-sensitively. The results of a container override it field by field
([Container settings](#container-settings)).

The driver reads the configuration at start, so a change takes effect
when the driver restarts. An invalid file stops the driver, and the error
names the key, for example
`defaults.container.fencing: invalid value "X" (allowed-mems or none)`
or `sharedMemdevs: invalid memdev "X": not a name (mem0, cxl/mem0), major:minor (251:0) or serial in decimal or 0x hex`.
At start, the driver logs the filesystem types of the node:

```
fsTypes: erofs, ext4: the filesystem types that mode fs mounts on this node
```

## Files on the node

In the table, `D` is `/var/lib/kubelet/plugins/cxl.nri.io`, the data
directory of the driver, and `P` is `/var/lib/kubelet/plugins/cxl-pool.nri.io`,
the data directory of the pool driver. Only the driver writes these
files. Do not edit them and do not copy them to another node.
[design.md](design.md#files-on-the-node) explains how the driver writes
them.

| file | |
|:-----|:-|
| `D/state.json` | the records of both drivers: the prepared claims and the memory they got, the memdevs and regions of the driver, the provenance of serials, the lease claims and leases, the steered containers |
| `D/state.json.prev` | the document before the last write, which the driver reads when it cannot read `state.json` |
| `D/state.json.tmp`, `D/state.json.prev.tmp` | exist only while the driver writes the document |
| `D/state.json.bad` | a `state.json` that the driver could not read. The driver moves it aside when it starts from `state.json.prev` |
| `D/state.json.lost`, `D/state.json.prev.lost` | the documents that the driver could not read. `--new-state` moves them aside |
| `D/state.lock` | locked by the running driver, with its holder (`pid <pid> host <host>`) |
| `D/localProbes.json` | the usable size of every local memdev whose memory aliases ([local.md](local.md#broken-and-aliased-memory)). It survives restarts, reboots and `--new-state`. Delete it, with the driver stopped, to probe every memdev again |
| `D/leases/<claim uid>/cxl.sock` | the lease socket of a lease claim. The directory is the container's `/run/cxl` |
| `D/lease-fs/<claim uid>/<name>` | the bind of the node mount of an `fs` lease. The directory of the claim is the container's `/run/cxl/fs` |
| `D/cxl-request` | the lease CLI that the driver of the chart copies from its image |
| `D/mounts/<serial hex>-<access>`, `P/mounts/<serial hex>-<access>` | the node mounts of mode `fs` ([persistent.md](persistent.md#modes)) |
| `<cdi root>/cxl-claims.json`, `<cdi root>/cxl-pool-claims.json` | the CDI devices of the prepared claims of each driver, and of the lease claims |

The driver replaces `state.json` and never writes it in place, so you can
read it to see the records, also while the driver runs.
[states.md](states.md) lists its records and their states.

## Operations

### Logs

```bash
POD=$(kubectl get pods -n kube-system -l app.kubernetes.io/name=nri-dra-driver-cxl \
    --field-selector spec.nodeName=NODE -o name)
kubectl logs -n kube-system "$POD"
```

The `logLevel` of the chart (`-v`) is 2. The driver logs its diagnostics
at levels 3 to 5. Level 3 shows how the driver manages every container,
and level 4 shows the memdevs that it does not publish.

### A restart of the runtime

The driver exits with status 1 when the container runtime closes its NRI
connection (for example, when containerd restarts). The DaemonSet then
restarts its container, and the driver connects again. The driver exits
the same way when a gRPC server of its kubelet plugins fails. A driver
that cannot reach NRI at start runs on without it. It prepares claims,
but it neither steers containers nor keeps them away from the CXL NUMA
nodes of the driver, and lease requests fail with
`lending unavailable: NRI not connected`. The driver connects to NRI
before it registers its kubelet plugins, and a Prepare waits until NRI
has synchronized. After at most 30 s, the Prepare fails. The kubelet
tries again at its next sync of the pod, after its `syncFrequency` (one
minute by default) or somewhat later.

### A restart of kubelet

A restart of the kubelet does not change the prepared claims, their
memory or the fencing, because the driver keeps them. When the kubelet
asks the driver to prepare a claim again, the driver answers from its
records. The kubelet then reports the memory that is online now as the
node's memory ([Kubernetes and NUMA memory](#kubernetes-and-numa-memory)).

### A rolling update

The new pod of the DaemonSet waits up to 2 minutes for the lock of the
old pod (`state.lock`) and exits if it does not get the lock. The new
driver reads the records of the old driver, so the prepared claims, their
memory and their mounts stay. It does not read a `state.json` of another
schema ([An unreadable state](#an-unreadable-state)).

### Forgetting a serial

The driver tells pool devices from local memdevs by their serials. It
remembers the serials of pool devices across restarts and reboots, so it
never publishes a pool device that stays attached to the node as a local
memdev ([local.md](local.md#what-the-driver-publishes)). To use such a
device as a local memdev, start the driver once with
`--forget-provenance 0x<serial>`. The start removes the record of the
serial, and a memdev with that serial is new again. While a ResourceSlice
of the pool driver lists the serial, the driver learns it as a pool
device again. The chart has no value for this flag, so add the flag to
the `args` of the container of the DaemonSet
(`kubectl -n kube-system edit daemonset nri-dra-driver-cxl`) and remove
it again when the driver has started. The DaemonSet passes the flag to
every node, but `--forget-provenance` acts only on the nodes that
remember the serial, and on them at every start while the flag is
present.

### An unreadable state

If `state.json` is damaged and the driver cannot read it, the driver uses
`state.json.prev` instead, when it can read that file. The driver starts
LOST in two cases. In the first case, it can read neither file. In the
second case, `state.json` has another schema. Another build of the driver
wrote that file, so `state.json.prev` is older than the last commit of
that build, and the driver does not roll back to it. When the driver
starts LOST, it logs

```
store: the driver state is lost: state.json: <error>; state.json.prev: <error>; start the driver with --new-state to create a new one
```

A LOST driver does not crash or restart. At start, it writes, releases
and recovers nothing. It fails every Prepare and every Unprepare with
that error, because it does not know what the claims have, and it keeps
the CDI specs. It fences off every NUMA node of online CXL memory. Its
lease broker has no leases and deletes no companion. The driver has lost
the remembered provenance, so it holds every new memdev for up to 5
minutes in its first hour. Drain the claims of the node and start the
driver once with `--new-state`. Until then, the pods of the drained
claims stay terminating, because kubelet retries their Unprepares. The
driver then moves both files aside (`.lost`) and starts with a new
document, and the next Unprepare of each claim succeeds. What the lost
records named is foreign to the new driver.

### Tools on the node

Do not read the mapping files of dax devices
(`/sys/bus/dax/devices/*/mapping*`, `daxctl list -M`) on a node where
the driver runs. If a process reads `mappingN/start` or `end` while the
driver resizes or deletes a dax device, the two can deadlock in the
kernel, and then every later CXL operation of the node waits.

The two commits of the branch
[`5k8-dax-delete-resize-deadlock`](https://github.com/askervin/linux/commits/5k8-dax-delete-resize-deadlock)
of `askervin/linux`, on Linux v7.4-rc2, remove this deadlock and a
similar one between a size write and the deletion of a dax device. The
driver itself does not need the commits, because it orders its own
operations on the dax bus.
