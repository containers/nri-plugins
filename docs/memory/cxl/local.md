# Local CXL memory

CAUTION: experimental. Interfaces may change.

A local memdev is attached to the node at boot or by hotplug. It holds no
usable memory until a region exists on it. The driver `cxl.nri.io`
publishes such memdevs in the ResourceSlice of the node and creates and
destroys their regions on demand. Every claim gets a slice of a memdev,
either as RAM in a NUMA node or as a dax device. Slices of both modes can
share one memdev. A memdev in `sharedMemdevs` is not sliced, and every
claim maps all of it ([Shared local memdevs](#shared-local-memdevs)). A
memdev of persistent memory gives its claims its block device or a
filesystem ([Persistent local memdevs](#persistent-local-memdevs)). A
running container can lease local memory with
`cxl-request request --source local --size 64Mi` ([leases.md](leases.md)).

The driver publishes regions that exist already (created by the BIOS or
an administrator and online as RAM) as `region` devices
([usage.md](usage.md#devices-of-cxlnriio)). This page covers only the
memdevs that the driver manages itself.

## What the driver publishes

The driver publishes a memdev as a device of type `memdev` when all of
these conditions hold:

- The memdev is enabled (bound to `cxl_mem`). The kernel enables a
  hotplugged memdev, and the driver never disables a local one.
- The memdev has RAM capacity, or only persistent capacity
  ([Persistent local memdevs](#persistent-local-memdevs)).
- The memdev is not a pool device (see below) and is not in
  `ignoreMemdevs`.
- The memdev has no region that the driver did not create.

The driver leaves a memdev with a foreign region alone. The RAM region of
such a memdev with online memory is a `region` device, and the driver
does not publish any other region of it. Destroy the foreign region to
let the driver manage the memdev. `manageMemdevs: false` in the
[configuration file](usage.md#configuration-file) turns all of this off,
so the driver publishes no memdev and creates no region. At verbosity 4,
the driver logs each memdev that it does not publish, with the reason.

The driver tells local memdevs and pool devices apart by their serials. A
memdev is a pool device when a ResourceSlice of `cxl-pool.nri.io` lists
its serial or when the pool driver prepares it. A pool controller
publishes a device before it attaches the device to a node, so the driver
never offers a pool device as a local one. The driver remembers the
serials of pool devices in its state, also across restarts and reboots
and while a pool controller is stopped. A stopped controller deletes its
ResourceSlices, but its devices stay attached. The driver never
publishes such a memdev as a local memdev. If the source of a new memdev
is uncertain, for instance while a remembered pool has no
ResourceSlices, the driver holds the memdev for up to 5 minutes before it
publishes it (`provenance: holding new memdev ...`).
[design.md](design.md#provenance) describes the rules.

A pool device that stays attached stays a pool device. To use a former
pool device as a local memdev, start the driver once with
`--forget-provenance 0x<serial>`
([usage.md](usage.md#forgetting-a-serial)).

If the driver loses the remembered serials (it cannot read its state, or
you use `--new-state`) while a pool controller is stopped, the driver may
take an unprepared pool device on the node for a local memdev. The node
must never online shared pool memory as RAM, so keep the state of the
driver on the node.

[usage.md](usage.md#devices-of-cxlnriio) shows the published device. Its
`memory` capacity is the amount that whole memory blocks of its region
are sure to hold:

- Every slice, `numa` or `dax`, is a multiple of the memory block size
  of the node (`/sys/devices/system/memory/block_size_bytes`: 128 MiB in
  the e2e VMs and up to 2 GiB on servers with much RAM) and lies on whole
  memory blocks. The attribute `memoryBlockSize` gives the size.
- The capacity is the usable RAM capacity rounded down to whole blocks.
  CXL regions have a 256 MiB alignment in their window. With blocks
  larger than 256 MiB, a region can therefore start up to block size
  minus 256 MiB after a block boundary, and the driver leaves out that
  head first.
- The request policy makes the scheduler account for what the driver
  carves out. It rounds a request up to the block size, and a request
  without an amount gets the whole capacity. The driver does not publish
  a memdev that has no room for one whole block.

## Slices

The DeviceClass `cxl-local` offers the local memdevs that are neither
shared nor persistent. Every claim gets a slice of its own, in one of two
modes:

- `numa` (default): the driver onlines the slice as system RAM in movable
  memory blocks of the NUMA node of the memdev. All `numa` slices of a
  memdev, and of the memdevs under one CXL host bridge, are on the same
  NUMA node. The kernel isolates containers by NUMA node
  (`cpuset.mems`), not by slice.
- `dax`: the slice is a dax device `/dev/daxX.Y` of its own, and the
  driver zeroes it before the claim gets it. A read-only slice has a
  device node that allows reads only. Applications `mmap` the device
  (`MAP_SHARED`, aligned to 2 MiB) and agree on the layout of the memory
  themselves.

The NUMA node grows by every block of a `numa` slice that the driver
prepares, and it shrinks when the slice is released. It has no memory
when the last `numa` slice is gone. `dax` slices add nothing to it.
Capacity that no claim has stays offline. The containers whose claims or
leases are on the NUMA node share it, and `memory.max` limits what each
container uses. Steering does not limit it: past its last waypoint, a
steered container allocates beyond its claims
([usage.md](usage.md#steering)).

| the claim gets | claim on `cxl-local` |
|:---------------|:---------------------|
| 128Mi as RAM | `exactly: {deviceClassName: cxl-local, capacity: {requests: {memory: 128Mi}}}` |
| a 128Mi dax slice | the same and `device: {mode: dax}` |
| a read-only dax slice | `device: {mode: dax, readOnly: true}` |
| RAM, steered | `container: {steering: {policy: auto}}` |
| a specific memdev | `selectors: [{cel: {expression: 'device.attributes["cxl.nri.io"].serial == "0xc100e2e1"'}}]` |
| the whole memdev | no capacity request |
| one slice for several pods | one ResourceClaim (not a template) that the pods reference |

The driver rounds a request up to the memory block size, so 64Mi gets a
128Mi slice with 128 MiB blocks. Pods that reference one ResourceClaim
land on the node of its memdev. The kubelet prepares the claim once, so
all of the pods get the same slice. The samples
[local-numa.yaml](blob:/deployment/samples/dra-driver-cxl/local-numa.yaml),
[local-dax-readonly.yaml](blob:/deployment/samples/dra-driver-cxl/local-dax-readonly.yaml)
and
[local-dax-shared-claim.yaml](blob:/deployment/samples/dra-driver-cxl/local-dax-shared-claim.yaml)
(two pods, one claim) are complete examples.

The first claim of a memdev creates a region on it, and the last claim
destroys the region. The memdev stays enabled and returns to its initial
state. Unprepare offlines the memory blocks of a `numa` slice. If pages
cannot move, the Unprepare fails and the kubelet retries. After the
driver restarts, it finds the prepared slices again. A reboot leaves no
region, and the Prepare that the kubelet runs after the reboot gets a new
slice ([design.md](design.md#how-a-restart-recovers)).

The driver logs the steps of a slice at verbosity 0. The first slice of a
region is the region's first dax device (`dax0.0` below), and every other
slice is a new dax device:

```
engine: local memdev 0xc100e2e1 (mem1): created region0 (devdax, dax dax0.0, NUMA node 2) in <t>
engine: local memdev 0xc100e2e1 (mem1): claim <uid>: created slice dax0.0 mode numa size 134217728 at [0x250000000-0x257ffffff] in <t>
engine: local memdev 0xc100e2e1 (mem1): claim <uid>: onlined slice dax0.0 mode numa size 134217728 blocks [74] NUMA node 2 in <t>
engine: local memdev 0xc100e2e1 (mem1): claim <uid>: offlined slice dax0.0 mode numa size 134217728 blocks [74] in <t>
engine: local memdev 0xc100e2e1 (mem1): claim <uid>: deleted slice dax0.0 mode numa size 134217728 in <t>
engine: local memdev 0xc100e2e1 (mem1): destroyed region0 in <t>
```

## Shared local memdevs

A local memdev in `sharedMemdevs` is not sliced. It is one dax device of
the whole memdev, and every claim and lease of the memdev maps the same
bytes in mode `dax`. This mode is the only one that a shared memdev
supports. A claim without a `shares` request has the memdev alone. It is
the writer in single-writer data sharing. A claim with `shares: "1"` is
one of the sharers, usually a reader with `readOnly: true`. This model
matches shared pool devices on one node.

```yaml
sharedMemdevs: ["0xc100e2e2"]
```

The published device has a `shares` capacity without a request policy.
It has no `memory` capacity, no `memoryBlockSize` and no
`nodeAllocatableResources`, because the driver onlines none of it
([usage.md](usage.md#devices-of-cxlnriio)). The DeviceClass
`cxl-local-shared` offers the device, and `cxl-local` never does.

| the claim gets | claim on `cxl-local-shared` |
|:---------------|:----------------------------|
| the memdev alone (the writer) | `exactly: {deviceClassName: cxl-local-shared}` and a `serial` selector, no capacity request |
| one share | the same and `capacity: {requests: {shares: "1"}}` |
| one share, read-only (a reader) | the same and `device: {readOnly: true}` |
| one share for several pods | one ResourceClaim (not a template) that the pods reference |

While a claim has the memdev alone, the scheduler allocates the memdev
to no other claim, and the pods of the waiting claims stay Pending.
[local-shared-writer-readers.yaml](blob:/deployment/samples/dra-driver-cxl/local-shared-writer-readers.yaml)
has a writer and three readers. A running container leases the memdev
with `cxl-request request --serial 0xc100e2e2` (alone) or
`--serial 0xc100e2e2 --share --read-only` (one read-only share,
[leases.md](leases.md#cxl-request)). Every claim gets
`CXL_<KEY>_SHARED=1`, the dax device `/dev/daxX.0` of the region and its
size.

The first claim creates the region and zeroes the whole dax device, so
the first sharer never reads what earlier users of the memdev left
there. After that, the region and its bytes stay when the last claim is
gone and when the driver restarts. They stay until the node reboots or
the memdev leaves `sharedMemdevs`. A claim reads what the last writer
left, even after the memdev was idle. The kernel refuses a hot-remove
while the region exists, so remove the memdev from `sharedMemdevs` and
restart the driver first.

The driver reads the configuration at start, and the chart restarts the
DaemonSet when its `config` value changes. A memdev switches between
unshared and shared use only when it is idle. While claims of the other
use are prepared, the driver does not publish the memdev, and it keeps
serving those claims. A memdev that left `sharedMemdevs` loses its
region with its last claim, and the driver then publishes it as an
unshared memdev again.

## Persistent local memdevs

A local memdev with persistent capacity and no RAM capacity is a device
of persistent memory. Its data and namespace labels outlive the claims
and the reboots of the node. The DeviceClass `cxl-local-persistent`
offers it in modes `block` and `fs`, with the rules of
[persistent.md](persistent.md) that both drivers share. It differs from a
persistent pool device in these ways:

- `cxl.nri.io` publishes it with `persistent: true`, its persistent
  capacity as `size`, and a `shares` capacity. A claim without a capacity
  request has the memdev alone, and a claim with `shares: "1"` is a
  sharer. The device has no `memory` capacity, no `memoryBlockSize` and no
  `nodeAllocatableResources`. `usableSize` and `verifyAddressing` do not
  apply to it.
- The driver publishes a memdev with both RAM and persistent capacity by
  its RAM and does not use its persistent capacity.
- Its facts come from the configuration file and not from a claim status.
  It is shared when it is in `sharedMemdevs` and single host otherwise,
  and it is coherent with `memdevSettings[].coherent`. The driver never
  writes a memdev in `sharedMemdevs` in mode `block`, and in mode `fs` it
  writes only a cluster filesystem on coherent memory
  ([persistent.md](persistent.md#several-nodes)).
- Its node mounts are under `/var/lib/kubelet/plugins/cxl.nri.io/mounts`.
- The last claim of the memdev on the node destroys its region, also for
  a memdev in `sharedMemdevs`. If regions of other memdevs lie above the
  region on the same host bridge, the idle memdev keeps its region, and
  the next claim uses it. The memdev stays enabled.

[local-persistent-fs.yaml](blob:/deployment/samples/dra-driver-cxl/local-persistent-fs.yaml)
has a writer and a reader. A running container leases the memdev with
`cxl-request request --source local --serial 0xc100f5e1 --mode fs`.
Add `--read-only=false` to write, or use `--mode block` to get the block
device.

## Broken and aliased memory

A memdev may decode fewer address lines than its size needs. Offsets X
and X+P then reach the same memory, and a slice above P silently
overwrites the slice of another claim below it, in modes `numa` and `dax`
alike. The driver protects against such memdevs in two ways:

- `verifyAddressing` (default `true`) makes the driver run an address
  line test on every new region of a memdev of RAM before the first slice
  or shared claim. For every power of two P from 4 KiB up to the region
  size, the test writes a marker at a few offsets X and X+P, bypassing
  the CPU caches, and reads X back. If X holds the marker of X+P, only
  the first P bytes are distinct. The driver then creates the region
  again with only those bytes and publishes the memdev with that size
  from the next scan on. It keeps the result in `localProbes.json`, also
  across reboots. A marker that reads back as something else fails the
  claim.

  ```
  engine: local memdev 0x... (mem0): address line probe of region0 (206158430208 bytes): offsets 0x0 and 0x2000000000 reach the same memory (address bit 37 is ignored): only the first 137438953472 bytes are distinct in <t>
  ```

  The scheduler allocated the claim that triggers the probe against the
  capacity that the driver published before the probe. If the slice does
  not fit in the usable size, its Prepare fails with "no room for the
  slice". Create the claim again.

- `memdevSettings[].usableSize` limits a memdev by configuration, before
  any claim. Regions map only the first `usableSize` bytes, and the
  driver computes the published capacity from that size.

  ```yaml
  memdevSettings:
  - memdev: "0x..."
    usableSize: 128Gi
  ```

## Limitations

- A memdev has one region, and the driver does not interleave memdevs.
- `numa` memory is online per claim but not isolated per claim. All
  containers with `numa` claims or leases on a NUMA node share its
  memory, and `memory.max` limits each of them. Other containers do not
  get the NUMA node ([usage.md](usage.md#containers-without-claims)).
- Slice sizes are multiples of the memory block size, also for `dax`
  slices. A 64Mi dax claim gets 128Mi with 128 MiB blocks and 2Gi with
  2 GiB blocks. With blocks larger than 256 MiB, a memdev publishes one
  block less than its RAM capacity.
- The memory of a NUMA node can be a little less than its `numa` slices
  if the kernel takes the struct pages of hotplugged memory from the
  memory itself (`memory_hotplug.memmap_on_memory`).
- With `DRANodeAllocatableResources`, a dax claim raises the memory limit
  of the container by the slice size, although the cgroup does not charge
  dax memory.
- With `DRANodeAllocatableResources`, the scheduler counts a `numa` slice
  against the allocatable memory of the node. The kubelet reads that
  memory when it starts, so the figure holds the DRAM and only the CXL
  memory that was online at that time
  ([usage.md](usage.md#kubernetes-and-numa-memory)).
- If an administrator creates a region on a memdev while the driver uses
  the memdev, the driver does not publish the region as a `region` device
  until it has released the memdev.
- A memdev that is shared with other hosts but not managed by a pool
  controller looks like a local memdev. Onlining it as RAM corrupts the
  data of the other hosts. Exclude it with `ignoreMemdevs`, or list it in
  `sharedMemdevs`, so the driver never onlines it. The driver of one node
  does not coordinate exclusive use across hosts.
- The driver does not support hot-removing a local memdev that is in use,
  because the kernel refuses to remove a memdev with an online region.
- The sharers of a shared local memdev are all users who may create a
  claim of `cxl-local-shared` on the node. `readOnly` guards against
  writes and not against reads.
- Leases of local memory have the limitations of every lease
  ([leases.md](leases.md#limitations)).

## Node requirements

The node needs what [usage.md](usage.md#requirements) lists: the kernel
options, the memory onlining setting and the udev rule. Persistent
memdevs also need the kernel options of persistent memory.
