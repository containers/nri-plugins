# Design of the CXL DRA driver

CAUTION: experimental. Interfaces may change.

This page explains how `nri-dra-driver-cxl` works inside. It describes
the objects that the driver keeps, how a claim becomes memory that a
container uses, how the driver recovers after a restart, and which files
it keeps on the node. It is written for the developers who change the
driver and for users who want to know what the driver does with their
devices. [usage.md](usage.md) explains how to deploy and use the driver.
[states.md](states.md) is generated from the code. It lists every state
of every record and every transition that the driver allows, with its
trigger, guard and effects. This page links to it for every state that it
names.

- [The parts of the driver](#the-parts-of-the-driver)
- [The objects](#the-objects)
- [How a claim becomes memory](#how-a-claim-becomes-memory)
- [How memory is released](#how-memory-is-released)
- [How a restart recovers](#how-a-restart-recovers)
- [The life of a lease](#the-life-of-a-lease)
- [Files on the node](#files-on-the-node)

## The parts of the driver

One process on every node has these parts:

- Two kubelet plugins of one kind. `cxl.nri.io` serves the memory of the
  node (local memdevs, regions, DRAM and the lease device), and the pool
  driver (`cxl-pool.nri.io` by default) serves the devices of a CXL
  memory pool. They differ only in a few source rules: where the serial
  and the facts of a device come from, where their node mounts live, and
  whether they publish. The facts of a local memdev come from the node's
  own ResourceSlice, and the facts of a pool device come from the claim
  status that the pool controller writes.
- The publisher writes the ResourceSlice of `cxl.nri.io` for the node. It
  scans the node after udev events, after the Prepares and Unprepares of
  both drivers that changed the records, and on the ticks of the
  provenance watch. It writes the slice only when the devices have
  changed. The pool driver publishes nothing, because the pool controller
  does.
- The device engine is the only owner of every CXL kernel object that the
  driver makes on the node, for both drivers: regions, dax devices and
  their drivers, memory blocks, namespaces, block device flags, node
  mounts, loop devices and lease binds. Nothing else in the driver
  changes them. The engine reads and changes the kernel through one
  package that observes sysfs and runs the `cxl` and `ndctl` tools. It
  binds dax devices to their drivers through sysfs.
- The NRI plugin is the only writer of the `cpuset.mems` of containers.
  It writes them through NRI, and in the cgroup of a steered container. It
  keeps containers away from the CXL memory that they did not claim
  (fencing), starts the steering of the containers that opt in, and lends
  NUMA nodes to running containers.
- The lease broker manages the sockets of lease claims, the leases that
  running containers ask for on them, and the companion claims and pods
  that hold the memory of the leases.
- The provenance watcher tells pool devices from local memdevs by their
  serials.
- The store is one document, `state.json`, that holds every record of the
  driver that must outlive the process.

```
  kubelet --> cxl.nri.io plugin --+                 +--> kernel: sysfs, cxl, ndctl,
  kubelet --> pool plugin --------+--> engine ------+    mounts
                  |                     |  ^
                  |                     v  |
  runtime --> NRI plugin ------------> store (state.json)
                  ^                     ^
  container --> lease broker -----------+--> Kubernetes API: companions,
                                        |    ResourceSlices, ResourceClaims
  uevents, lists --> provenance --------+
```

## The objects

This section defines the driver's words for its objects and shows how
the objects relate. The kernel's objects keep the kernel's words: memdev,
region, dax device, memory block, NUMA node, namespace, block device and
mount.

### Memdev

A memdev is a CXL memory device of the node, `memN`. The driver knows it
by its serial, because the name `memN` changes with the probe order. The
driver keeps a [Memdev](states.md#memdev) record while it uses a memdev.
The record holds the facts of the memdev (RAM and persistent capacity,
shared, persistent, block size, host bridge), the regions of the driver
on it and its grants. A memdev with grants is
[ACTIVE](states.md#memdevstate). A memdev whose region the driver keeps
without grants is IDLE_KEPT. Such a memdev is a configured shared device
or a persistent device below newer regions. A memdev that went away while
grants exist is GONE, for example a pool device that the pool detached
under its claims. A memdev without grants and without a region of the
driver has no record. [Memdev (kernel)](states.md#memdev-kernel) shows how
the kernel presents a memdev.

### Region

A region maps the memory of one or more memdevs into the address space of
the host. The driver keeps a [Region](states.md#region) record of every
region on the memdevs that it uses. A region that the driver created goes
through the [states](states.md#regionstate) NOTED, OWNED, KEPT and
HOLLOW_OWNED:

- NOTED: the driver first writes down the name that `cxl create-region`
  will give.
- KEPT: the region is disabled and kept. Its release would leave a hole in
  the decoders of a port, or the region waits for the claim whose Prepare
  did not finish.
- HOLLOW_OWNED: the memdev of the region went away. The driver deletes the
  region when its memory is offline.

The driver never touches a region that it did not create. It publishes
such a region as a `region` device when the region is online RAM, and it
does not publish the memdevs of the region as memdevs. On a memdev that
the driver uses, such a region gets a FOREIGN record, which a refused
Prepare or a start creates. The record goes away with the region.

Linux commits the decoders of a CXL port in order. If the driver destroys
a region below a newer region of another memdev on the same host bridge
or switch, it leaves a hole, and no new region goes through that port
until the regions above are gone. So the driver releases a region by a
release policy for each kind of memdev, described in
[How memory is released](#how-memory-is-released).

### Dax device

A dax device (`daxN.M`) is a part of a region. The driver keeps it in the
region's record as a [DaxDevice](states.md#daxdevice) with the grants that
use it. It is the slice of one claim of a local memdev, or the whole
device of a shared memdev that every claim maps. When the driver binds it
to `kmem`, its memory is system RAM of a NUMA node
([KMEM_ONLINE](states.md#daxdevicestate)). When the driver binds it to
`device_dax`, it is a device node that a container maps (DEVICE_DAX).
The device `daxN.0` of the region of an unshared memdev stays as the SEED
at size 0, because the kernel never deletes it.

### Mount and bind

A mount is a node mount of the filesystem on the block device of a
persistent region. There is one for each access (`direct` or `cached`),
with the grants that use it ([Mount](states.md#mount)). Containers of
claims get a bind of it at their `path`. The mount is read-write while a
writer grant uses it and read-only otherwise
([MOUNTED_RO, MOUNTED_RW](states.md#mountstate)). A bind is the bind of a
node mount into the `lease-fs` directory of a lease claim, which is the
lend of an `fs` lease ([Bind](states.md#bind)). A bind whose unmount is
busy (a file of it is mapped) is STALE, and the driver unmounts it again
later. A node mount whose unmount is busy fails the release, and the
kubelet retries it.

### Grant

A grant is the memory that one allocation result of a claim gets on one
memdev ([Grant](states.md#grant)). It has three parts:

- What the result asks for: mode, read-only, access, filesystem type,
  path, size, shares or exclusive.
- Its intent, what the driver may create for it: the noted region name,
  the namespace, the mount path, the bind target, the lend.
- What it got: the region, the dax device, the NUMA node, the namespace
  and block device, the mount, the bind, the lend.

A grant references the region, dax device and mount that it uses. Those
objects list the grant among their users, so several grants can share one
object. A grant goes through these [states](states.md#grantstate):
JOURNALED (the driver has written the intent), REALISING (kernel work is
in progress), REALISED (usable), REALISED_UNRESTORED (its mount, lease
bind, block device, slice or region did not verify at a start) and
RELEASING. A released grant is gone from the store.

### Preparation

A preparation is the record of one claim as one driver prepares it
([Preparation](states.md#preparation)). The prepared flag of the claim in
the kubelet refers to this record. Its results say what each allocation
result of the driver got: a grant on a memdev, the capacity of a region,
the DRAM nodes, or a lease claim. The driver derives the CDI devices, the
environment variables of the containers and the NUMA nodes that a
container has claimed from the results. A preparation goes through these
[states](states.md#preparationstate): PREPARING (the driver writes it
before it touches any kernel object), PREPARED, PREPARED_UNRESTORED,
PREPARED_STALE (prepared in another boot), UNPREPARING, and KEPT (not
prepared, but the driver keeps a region for the claim).

### Leases and lease claims

A lease claim is a claim on the `lease` device of `cxl.nri.io`
([LeaseClaim](states.md#leaseclaim)). It has a socket, which its
containers see at `/run/cxl/cxl.sock`, a `lease-fs` directory, which they
see at `/run/cxl/fs`, and the pods that it is reserved for. A lease is
one request of a running container for memory on that socket
([Lease](states.md#lease)), known by 8 hex digits. Its memory comes from a
companion claim `cxl-lease-<id>` of a companion pod, which a driver
prepares like any claim. The lease owns its lend: the NUMA node lent to
the requester's `cpuset.mems`, the file descriptor passed to it, or the
bind in its `lease-fs` directory. The grant of the companion records the
lend too, so an Unprepare can revoke it even after the lease record is
gone.

### Container and fence

The NRI plugin keeps a record of every container of the node in memory
([Container (in memory)](states.md#container-in-memory)). The record says
how the NRI plugin manages the memory of the container: STEERED, FENCED or
UNFENCED. The plugin decides this once, when the container is created.
The record also holds the container's own NUMA nodes, the nodes of its
results and the nodes lent to it. After a restart, the plugin builds the
record again from the runtime.

The fence is the set of NUMA nodes on which the driver has onlined CXL
memory since it started. A FENCED container has its own nodes without the
fenced ones, plus the nodes of its results and leases. A node joins the
fence before its memory goes online, and the driver updates the running
containers before that. An update that takes longer than the fence
deadline finishes in the background. A node leaves the fence only when the
driver restarts.

A container whose memory a steering manager of the driver writes has a
[Steered](states.md#steered) record in the store. With this record, the
next process releases exactly the containers that its managers throttled.
A steering manager sets the memory policy of the processes of its
container by injecting a `set_mempolicy` system call into their threads
with ptrace (package `mpolinject`). The injection can crash threaded
programs, and [usage.md](usage.md#steering) lists its risks.

### Provenance

A memdev on the node is either a device of the node or a device of a
memory pool that a pool controller attached. The Kubernetes API does not
always tell which, because a pool controller deletes its ResourceSlices
when it stops while its devices stay attached. The provenance of a serial
([Provenance](states.md#provenance)) is the driver's lasting knowledge of
this fact. The provenance is POOL once a ResourceSlice or a claim of the
pool driver names the serial, and it stays POOL until the driver has
observed the serial absent for 24 hours. It is LOCAL for a device of the
node. It is HELD for a new memdev whose source is uncertain, and the
driver does not publish such a memdev for a while. The driver keeps the
pools whose ResourceSlices it has listed as
[ListedPool](states.md#listedpool) records. An operator removes the
provenance of a serial with `--forget-provenance`
([local.md](local.md#what-the-driver-publishes)).

The publisher applies these rules at every scan, which happens after udev
events, after the Prepares and Unprepares that changed the records, and at
least every 2 minutes plus at most 30 seconds:

- The scan lists the ResourceSlices of `cxl-pool.nri.io`, and it ignores
  those of other drivers. A serial is POOL if a slice lists it, if the
  pool driver prepared it, or if the status of a pool claim allocated to
  the node names it. If the list fails, the driver keeps the serials of
  the last good list. Until a list has succeeded, the driver publishes no
  memdev (it still publishes regions), and it tries the list again every
  30 seconds.
- The driver forgets POOL after it has observed the serial absent (in no
  slice, not prepared, not on the node) for 24 hours. Absence counts over
  scans at most 5 minutes apart. It starts again after a longer gap (a
  stopped driver, failing lists or a step of the clock) and after a
  restart.
- A memdev that the driver published as local stays LOCAL unless the pool
  driver publishes or prepares its serial. Then it becomes POOL, and the
  next scan withdraws it. Local claims that use it at that moment keep
  their memory, and the log has an error. The driver prepares no new local
  claim on it.
- Any other memdev is new. It is HELD while a pool claim that the
  scheduler allocated to the node is not attached yet (its status has
  neither a serial nor a failed attach), because the memdev may be the
  device of that claim. It is also HELD for up to 5 minutes in three
  cases: a remembered pool has been without ResourceSlices for less than
  an hour, the list fails, or the first hour after a start without a
  readable state (LOST). Then the memdev is POOL if the slices list it,
  and otherwise LOCAL. Memdevs on the node at the first start, and a
  memdev that is hot-added while all pools have their slices, are LOCAL at
  once. The hour of a pool without slices starts again at a restart.
- Before the engine creates a region on a local memdev or onlines its
  memory, it reads the provenance again and lists the slices of the pool
  driver. The Prepare of a local claim on a HELD or POOL memdev, or on a
  serial that a pool lists, fails with `memdev 0x... is a pool device
  (HELD|POOL): not used as a local memdev`.

### Probe

The address line probe runs on every new region of a local memdev of RAM
and finds memory that aliases. Its result, the usable size of the memdev,
is a fact about the hardware ([Probe](states.md#probe)). The driver keeps
it in a file of its own, `localProbes.json`, outside the document.

### How they relate

```
  Preparation (claim uid, driver)
    results: grant | region | dram | lease claim
                |                         |
                v                         v
  Grant (claim uid, result index)     LeaseClaim (claim uid)
    serial --> Memdev                    <-- Lease (id): requester container,
    got:   --> Region                            companion claim, lend
                 dax devices, mounts
                 (users: grants)
  Provenance (serial): may a local grant use the memdev?
  Container: the NUMA nodes of the grants of its results and of its
             leases; the fence: the nodes kept away from the others
```

## How a claim becomes memory

Every Prepare of either driver goes through the same steps:

1. Validate. The driver resolves and checks the `MemoryConfig` of every
   result. The device must be in the last ResourceSlice that `cxl.nri.io`
   published (local devices) or have the status data that the pool
   controller wrote (pool devices). The companion claim of a lease must
   pass the companion gate: its name, namespace and owner must be those
   of the lease, and its device must be that of the lease. A refusal in
   this step touches nothing.
2. Write the intent. The driver commits the preparation durably as
   PREPARING with its results before it touches any kernel object.
3. Realise the grants. For each grant, the engine first commits its
   intent (JOURNALED), then does the kernel work (REALISING), and commits
   every object that it made before the next step that depends on it. The
   engine reuses a grant that is REALISED already and still verifies, so a
   Prepare that the kubelet repeats after a cut continues where the first
   one stopped.
   If a grant of an unshared local memdev does not verify, the engine
   releases it first and then realises it again. If another tool resized
   the dax device of a pool device or of a shared local memdev, the
   Prepare fails, because the other tool may use the memory that it
   freed.
4. Open the lease claim of a `lease` result, with its socket and
   directories.
5. Write the CDI spec of the claim and commit the preparation as
   PREPARED. Only then does the kubelet get the result.

Then the kubelet creates the containers. The CDI device of every result
has a marker variable. At CreateContainer, the NRI plugin finds the
results of the container by their markers and sets its `cpuset.mems` or
starts its steering. The NRI plugin ignores, with a warning, a marker of a
claim of another namespace and a marker of a lease claim whose recorded
`reservedFor` does not have the pod. So a container cannot take the
memory of a claim in another namespace, or of another pod's lease claim,
by setting the variable itself. For the other claims, the boundary is
the namespace, as in Kubernetes, where every pod may reference every
ResourceClaim of its namespace. A container that sets the marker of a
prepared claim of its own namespace gets the NUMA nodes of that claim,
even if its pod does not reference the claim.

A Prepare that fails rolls back. It releases what its grants made, with
the release policy of a rollback. If it cannot release a region without
leaving a hole in the decoders, the region stays for the claim and the
preparation is KEPT. A repeated Prepare of the claim reuses the region,
and its Unprepare releases it.

### A local memdev

On the first claim of an unshared local memdev, the engine notes the name
of the region to come and creates a RAM region over the memdev. With
`verifyAddressing`, it runs the address line probe on the region, and it
makes a region whose memory aliases again with the usable size. Every
claim gets a slice of its own: a dax device of the region on whole memory
blocks. In mode `numa`, the NUMA node of the region joins the fence (the
engine updates the running containers first), the engine binds the slice
to `kmem` and onlines its memory blocks as movable. In mode `dax`, the
engine binds the slice to `device_dax` and zeroes it before the claim
gets it. A shared local device has one dax device over the whole region.
The engine binds it to `device_dax` and zeroes it once, when it makes the
region, and every claim maps it. Before any kernel work on a local memdev,
the engine checks that the memdev is not a pool device. Its provenance
must not be POOL or HELD, a fresh list of the pool driver's
ResourceSlices must not name it, and no pool grant may use it.

The size of a slice is the consumed capacity of the allocation (the whole
memdev if the claim has none), rounded up to the memory block size. The
engine reads the block size again for every slice. The first slice uses
`daxX.0` when nothing else uses it, and every other slice is a new dax
device that the kernel places first-fit. Every slice is a multiple of the
block size, so the placement keeps every slice and every free gap of a
block-aligned region block-aligned, also after releases. The engine checks
every range of every slice before it binds a driver. If the region does
not start at a block boundary, first-fit places a slice across a block
boundary. The engine deletes such a slice and makes it again on the first
whole free blocks, and it combines free ranges when one is not enough. As
a result, it never uses the head and tail of such a region. If a region
has less free memory than the slice needs, the Prepare fails with "no
room for the slice". The scheduler accounts the capacity, so only a
smaller usable size that the probe found causes this failure.

The engine binds a `numa` slice to `kmem` through sysfs and onlines its
memory blocks as movable. A udev rule that onlines hot-added memory
onlines the blocks of a new region after the engine has offlined them. The
engine then offlines them again until they stay offline for 500 ms, and it
fails the Prepare after 30 s. The engine never unbinds `kmem` from memory
that is online, and it never destroys a region whose memory is online. The
kernel could not remove the memory, and online memory without its region
would read garbage. The engine binds a `dax` slice to `device_dax` and
zeroes it. It never deletes the seed `daxX.0`, and an Unprepare sets its
size to 0.

A shared local memdev has one dax device over the whole region. The first
claim creates the region and zeroes the device. If the zeroing fails, the
engine destroys the region again and the claim gets nothing. If a region
goes away while the driver runs, the driver forgets the region together
with its claims, and the next claim makes a new region.

### A pool device

The pool controller attaches the device to the node before the driver
prepares the claim. The driver commits the grant's intent and the POOL
provenance of its serial together. The engine waits for the memdev to
appear (`--pool-prepare-timeout`), enables it if it has no driver after a
short grace period, and creates a region over it. In mode `numa`, the
node joins the fence, and the engine onlines the memory blocks of the
region as movable memory in a new NUMA node. In mode `dax`, the engine
binds the dax device of the region to `device_dax`. It never onlines or
zeroes the memory, because a shared device has the same bytes on every
host that has it. Modes `block` and `fs` work as for
[a persistent device](#a-persistent-device). The Unprepare of the last
claim of the device on the node offlines its memory, destroys its region
and disables the memdev, so the pool can hot-remove it.
[pool.md](pool.md#ordering) describes the order of attach, Prepare,
Unprepare and detach.

### A persistent device

The same code prepares a persistent pool device and a persistent local
memdev. The engine creates a region of persistent memory, waits for its
nvdimm region, and finds the fsdax namespace and its block device. A
writable `block` claim creates the namespace if there is none. The block
device stays read-only unless a writer grant uses it. In mode `block`, the
container gets the block device. In mode `fs`, the engine mounts the
filesystem on the node, once for each access, at
`mounts/<serial hex>-<access>` in the data directory of the claim's
driver, and only if its type is in `fsTypes`. The engine verifies that a
`direct` mount maps the memory of the device. The container gets a bind
of the node mount. The driver allows a writer only if no other host may
write the device, or if the device has a cluster filesystem on coherent
memory. The driver never zeroes a persistent device, because its data and
namespace labels outlive the claims. [persistent.md](persistent.md) has
the rules.

If the region of a persistent local memdev goes away while the driver
runs, the driver forgets it as it does for a shared local memdev. It
forgets the region only after the node mounts of the region's claims are
unmounted, because the Unprepare of such a claim needs the record to
unmount its node mount. Until then, the Prepare of the next claim of the
memdev fails and names the claims to unprepare. An `fs` claim whose node
mount is gone has no CDI device any more. Its new containers fail, the
other claims of the node work on, and its Unprepare releases it.

### A lease

A container with a claim on `cxl-lease` asks on its socket with
`cxl-request`. For every request, the broker finds the requester's
container from the id of the process that connected, through the
container table of the NRI plugin. It checks the limits of the claim and
the pod, and it commits the lease as CREATING before it creates any API
object. Then it creates the companion claim and pod (PENDING). The
scheduler allocates the claim, and the kubelet asks the driver of the
device to prepare it. The companion gate passes the claim to the lease
(LENDING), and the engine realises the grant like that of any claim. At
the end of the Prepare, the driver makes the lend and the lease is READY:

- The driver adds the NUMA node of a `numa` lease to the requester's
  `cpuset.mems` through NRI.
- The driver passes the file descriptor of a `dax` or `block` lease to
  the client.
- The driver binds the node mount of an `fs` lease into the claim's
  `lease-fs` directory, where the container sees it at
  `/run/cxl/fs/<name>`.

[leases.md](leases.md#flow) describes the protocol and the flow.

### Regions and DRAM

A result on a `region` or the `dram` device needs no device work. The
claim consumes capacity, and its containers get the NUMA nodes for their
`cpuset.mems` or their steering.

## How memory is released

When the kubelet unprepares a claim, the driver first closes the lease
claims of the claim and releases their leases. For a companion claim, it
also revokes the lend and unbinds the bind. Then the driver commits the
preparation as UNPREPARING and the engine releases each grant. It
unmounts the node mounts that no other grant needs, or it makes a mount
read-only when its last writer goes. It offlines the memory blocks of the
grant and deletes its dax device. If the grant was the last one of its
memdev, the engine releases the region by the release policy. It disables
a pool memdev after it has destroyed its region, so the pool can
hot-remove it. If a step fails (memory that cannot be offlined, or a busy
mount), the Unprepare fails and every record stays as it was. The kubelet
retries, and the retry finds out from the kernel what still exists. A
Prepare of the claim that comes before the retry fails if a part of the
claim's devices is released already. The driver removes a record only by a
successful write of the document without it.

If the release of a slice fails where the kubelet does not retry it (the
release at a start for a claim whose Prepare did not finish, or the
rollback of a failed Prepare), the slice stays recorded with its claim as
[RELEASING](states.md#grantstate). The driver never hands it out again.
The next Prepare or Unprepare of the claim, and every start, release it
first and fail while they cannot. The region stays while such a slice
exists.

The release policy depends on the kind of memdev:

- An unshared local memdev: the driver destroys its region with its last
  slice. A rollback or a recovery releases a region in order only. A
  region below a newer region of another memdev stays for its claim.
- A shared local device: its region stays while the device is in
  `sharedMemdevs`, and the driver zeroes it only when it makes the region.
  After the device has left `sharedMemdevs`, the driver destroys its
  region with its last claim.
- A persistent local memdev: its region stays idle while regions of other
  memdevs lie above it, and the driver destroys it otherwise.
- A pool device: the driver destroys its region with its last grant, also
  below newer regions, because a kept region would block the hot-removal
  of the device. The hole closes when the regions above go.

After `cxl disable-region`, the running driver checks again, under the
lock of the region creations, that no region came above the region
meanwhile, for example one from a pool Prepare on the same host bridge. If
one did, the region stays disabled and is KEPT. A kept region has no
slices. The next Prepare of its claim sets the region up like a new one:
the engine enables it again, deletes its dax devices, makes `daxX.0` over
the whole region, binds it to `device_dax`, probes it, and zeroes it for a
shared memdev. When nothing lies above the region any more, that Prepare
destroys it and creates a new one instead. The engine makes a kept region
whose memory aliases smaller again only when nothing lies above it, and
the Prepare fails meanwhile.

## How a restart recovers

A stop of the process cuts what is running: a Prepare between two of its
steps, a release, or a lease request. The driver writes every record
before it makes the kernel objects that the record names, so the next
start knows what may exist and finishes or undoes it. The start goes in
this order:

1. Read the boot id and open the store: lock `state.lock` and read
   `state.json` (or `state.json.prev` if `state.json` cannot be read).
2. Recover, before NRI and the kubelet can call:
   - Observe the kernel.
   - Mount the node mounts of the prepared claims again, and find them by
     the identity of their block device. Verify their block devices. A
     mismatch makes the claim PREPARED_UNRESTORED.
   - Bind the binds of prepared `fs` companions again, but not the binds
     of companions that are being unprepared. A companion whose bind is
     not bound again becomes PREPARED_UNRESTORED, and its lease fails.
   - Release what the grants of the unfinished Prepares made, with the
     top-most region first, or keep it by the release policy. The
     preparation stays PREPARING or becomes KEPT.
   - Keep what the `numa` companions with an unfinished Prepare have, for
     the kubelet's Unprepare or repeated Prepare.
   - Forget the dax device of a local slice that is gone or is not the
     recorded one. Its claim becomes PREPARED_UNRESTORED, so it has no CDI
     device. A repeated Prepare of it fails, and its Unprepare releases
     it.
   - Delete the dax devices of the driver's regions that no grant uses,
     and its hollow regions whose memory is offline.
   - Make a prepared claim PREPARED_UNRESTORED when its region is gone,
     because the claim has no memory or node mount then. A hollow region
     that the driver deleted counts as gone. A repeated Prepare of such a
     claim fails, and its Unprepare releases it.
   - Unmount the mounts and binds under the driver's directories that no
     prepared claim lists. A mount there that the driver did not make
     stays, also after the claims of its memdev and their region are
     gone.
3. List the pool driver's ResourceSlices for the first time, which gates
   the publication of local memdevs, and build the fence from the NUMA
   nodes of the claims prepared in this boot.
4. Start the lease broker with the lease claims and leases of this boot,
   and listen on their sockets again. Then write the CDI specs again from
   the records, with the devices of the lease claims.
5. Connect the NRI plugin and synchronize it. The plugin builds the
   container records again from the runtime. It does not restart the
   steering of running containers, and the containers that the previous
   process steered get their `memory.high` back. The plugin wires the
   lends.
6. Register the kubelet plugins, publish the ResourceSlice, and start the
   watchers and the periodic passes. These passes unmount stale binds
   again and repair the `cpuset.mems` of fenced containers.

If a Prepare is cut while it creates the region of the first claim of a
memdev, it leaves the region (enabled, or disabled by a cut rollback) and
the noted name. The start destroys that region, and the repeated Prepare
of the claim creates a new one. The start deletes a region that a cut
`cxl create-region` left without a target. A region on the memdev with
another name is not the driver's, so the driver does not touch it and
does not publish the memdev. The driver touches nothing on a memdev that
is a pool device now.

The document records the boot id of the kernel
(`/proc/sys/kernel/random/boot_id`). At the first start of a new boot, the
driver drops the records of regions and slices of the other boot without
touching any region. It then never takes a region that firmware or an
administrator created under the same name for its own region.

The table shows what a restart keeps and what a reboot changes:

| record | restart of the driver | reboot of the node |
|:-------|:----------------------|:-------------------|
| preparation | kept. One whose Prepare did not finish stays PREPARING (or KEPT) for the kubelet's retry | becomes PREPARED_STALE |
| grant | kept, verified | keeps what it asked for, forgets what it got |
| memdev, region | kept, matched with the kernel | dropped: nothing of them survives a reboot, and region names are given anew |
| lease | kept | dropped, and the first reconcile deletes the companions |
| lease claim | kept, socket listened again | kept: kubelet prepares the claim again |
| provenance, listed pools | kept | kept |
| steered container | its container gets its `memory.high` back at the first Synchronize, which keeps the records of the new process's managers only | dropped at the first Synchronize: the containers are gone |
| probe results | kept (own file) | kept (own file) |

A stale preparation is the record of a claim that the driver prepared in
another boot. Nothing that its Prepare made exists any more, and the new
boot gives the names and numbers of those devices to other devices. A
stale preparation has no CDI device and no NUMA node in the fence, and the
driver releases nothing for it at start. The kubelet prepares the claim
again before it starts the containers of the pod, which makes a new
preparation. If the pod went away during the reboot, the kubelet
unprepares the claim instead, and that disables a pool memdev that no
claim of this boot uses.

If the driver can read neither `state.json` nor `state.json.prev`, or if
`state.json` has another schema, the driver starts LOST instead of
crash-looping:

- It writes, releases and recovers nothing.
- It fails every Prepare with the error of the loss and keeps the CDI
  specs.
- It fences every NUMA node of online CXL memory.
- It starts the lease broker without leases and deletes no companion.
- It holds back new memdevs, because it does not know which are pool
  devices.

An operator starts the driver once with `--new-state` to begin with a new
document ([usage.md](usage.md#an-unreadable-state)).

### Node mounts after a restart

The driver finds the node mounts of mode `fs` again by the device number
of their block device. A path does not work, because the loop device of a
cached node mount that the previous driver container set up shows its
backing file in sysfs relative to the root of that container's `/dev`
(`/pmem1`). The driver mounts a missing node mount again if the fsdax
namespace of the region is the prepared one: its name, its block device
and their numbers must match. A node mount may stay unmounted after that,
because the region is gone, the namespace or block device is another one,
or the mount failed. Its claims stay prepared without a CDI device
([PREPARED_UNRESTORED](states.md#preparationstate)). Their containers
then fail at creation because of an unresolvable CDI device, and they do
not bind a missing directory. The next start, the kubelet's repeated
Prepare of such a claim, and the Prepare of another claim of the node
mount mount it again if they can. Otherwise the repeated Prepare fails
with the reason (`its node mount ... is not mounted and cannot be
restored: ...; unprepare the claim (delete its pods) to prepare it anew`).
Before the release of such a claim, the Unprepare waits for the block
device that the region has now, not the recorded one, which may belong to
another device. Companion claims have no CDI device, and the driver binds
their lease bind again only together with the node mount.

### A Prepare cut on a pool device

The region of a cut Prepare is the newest one in the decoders of its host
bridge and switch at that moment. If the driver kept it until the
kubelet's retry, it would lie below the regions that other claims get
meanwhile, and its release by a failing retry, or by the claim's
Unprepare, would leave a hole. So the start releases the device of a cut
Prepare before the kubelet can call, as for a prepared claim, and forgets
the claim. The kubelet's repeated Prepare makes the region anew. The start
keeps the claim as KEPT in three cases: it is a companion claim of a
lease, a region of another memdev lies above its region already, or
something could not be released, such as a busy node mount. The driver
fences the NUMA node of such a `numa` device. The kubelet then prepares
the claim again, which reuses the region. Alternatively, it unprepares
the claim, which revokes the NUMA nodes that a companion claim may have
lent, unmounts its lease bind and releases the device. An Unprepare that
would revoke lent NUMA nodes before the driver has connected to NRI
fails, and the kubelet retries it.

At a reboot, the Unprepare of a stale preparation of a pool device
releases the device (`cxl disable-memdev`) before the controller detaches
it, also if the device was away at a start. The driver does not start if
it cannot read the boot id.

### Hollow regions

A hollow region has no target and is not committed, and the root decoder
keeps its address range. The kernel leaves a hollow region when someone
removes the memdev of a region before the region is destroyed (a forced
deletion). A `cxl create-region` that was killed before it set the target
also leaves one. No decoder maps the address range of a hollow region any
more, and memory of it that `kmem` could not remove stays online until a
reboot. `cxl destroy-region` refuses a hollow region ("error locating
decoder for target0"), but writing its name to
`/sys/bus/cxl/devices/<root decoder>/delete_region` removes it. The driver
deletes only the hollow regions that it knows as its own
([HOLLOW_OWNED](states.md#regionstate)), and only while none of their
memory blocks is online. These are the region of a prepared claim whose
memdev went away, and the regions recorded for a Prepare that did not
finish. The driver deletes the region of a prepared claim when it
unprepares the last claim of the memdev, or at its next start. It does so
also when the memdev is back, because the kernel does not attach a memdev
that comes back to its old region. When a Prepare forgets the region of a
local shared or persistent memdev that is back, it deletes the hollow
region before it makes a new one. The Unprepare of the last claim keeps
the region of a shared local memdev that is back, so there only such a
Prepare or a start deletes it. The scan of `cxl.nri.io` skips every
hollow region. For each hollow region that is not the driver's, it warns
once and names that command.

`cxl create-region` right after a hotplug can fail once with
"add_dev() failed", so the pool driver tries the region creation once more
after 3 s.

## The life of a lease

The driver commits the lease before it creates any companion object. The
driver that prepares the companion claim records the lend with the
claim's grant, so an Unprepare revokes the lend even after a restart or
after the lease record is gone. If the revoke fails in the rollback of a
failed Prepare, the claim keeps its memory, and its Unprepare revokes
again before it releases the memory. A start without a readable state
(LOST) has an empty lease table. It deletes no companion and keeps the
CDI specs.

The Prepare of a lease claim creates
`/var/lib/kubelet/plugins/cxl.nri.io/leases/<claim uid>/cxl.sock` (mode
0666, in a directory with mode 0755 that has the label
`container_file_t` when SELinux is enabled), the empty mount point `fs`
in that directory, and `lease-fs/<claim uid>` (0755, with the same
label). The CDI device `cxl.nri.io/device=lease-<claim uid>` of the claim
binds the socket directory at `/run/cxl` (rbind, ro), the `lease-fs`
directory at `/run/cxl/fs` (rbind, ro, rslave) and the CLI at
`/usr/local/bin/cxl-request` (ro). If `--lease-cli` does not exist, the
driver leaves the CLI out and logs a warning. The CDI device mounts the
directory and not the socket, so a restarted driver can create a new
socket that the running containers see. `/run/cxl/fs` is a slave of the
host's mount. A mount that the driver makes later in
`lease-fs/<claim uid>` appears in every running container of the claim,
and its unmount takes it away there. The directory is separate from the
socket directory and read-only in the containers. A container therefore
cannot replace a mount point by a symlink and make the privileged driver
mount over a host path.

The bind of an `fs` lease is the lend, which the driver makes when it
prepares the companion claim. A read-only lease of a writable type gets a
read-only clone of the node mount (`open_tree` and `mount_setattr` with
`ro`, `nosuid`, `nodev`), which stays read-only when a writer of the node
makes the superblock read-write. A read-only lease of erofs or squashfs,
and a read-write lease, get a plain bind with the flags of the node
mount. After the bind, its mountinfo must show the type and source of the
node mount and the flags of the lease. Otherwise the driver unmounts the
bind and the Prepare fails (`the bind of <node mount> at <target> is not a
read-only nosuid nodev <t> mount`). The unmount of the bind when the
companion claim is unprepared is the revoke. It is never lazy, and it
fails while files of the bind are open or mapped. The driver unmounts the
node mount and releases the region only after the bind is gone and when
no claim of the node uses them. A `block` lease binds and lends nothing.
The driver opens the block device for each response that carries the fd
and closes its own copy. The driver does not see a plain open fd as a
holder, because it checks mounts, loop devices and exclusive opens, so the
release does not wait for the fd. No DAX mapping is involved, so this
cannot crash the node.

The Unprepare of a lease claim starts the release of all leases of the
pod. It waits up to 5 s until the driver has revoked their NUMA nodes and
requested the deletion of their companions. It does not wait for the
companions to be gone, because the kubelet unprepares the companion claim
of a local lease through the same driver, one call at a time. A lease
stays Releasing until its companion pod and claim are gone, also across a
restart. The broker checks them at growing intervals, at most 60 s apart.
A restarted requester container is created with the NUMA nodes of its
`numa` leases in its `cpuset.mems`, and the driver checks them against its
cgroup once the container has started. A fenced container gets them in the
CreateContainer adjustment, because containerd applies an update before
the start to the spec only. A restarted container that the driver steers
gets none of them, and the driver fails its `numa` leases when the
container has started.

The reconcile runs at start, after NRI has synchronized, and every 60 s.
It does the following:

- It restarts interrupted releases.
- It releases the leases that stay in Creating, the leases whose companion
  pod is gone or finished, and the leases whose requester will not come
  back.
- It applies the `numa` lends of Ready leases again, so a restart restores
  them, and it updates a lend that a cgroup lacks.
- It deletes the pods and claims that are labelled with the node and a
  lease, are named `cxl-lease-<lease>` and have no lease in the table. A
  companion pod without the labels counts as gone.

At the first start of a new boot, the driver drops the leases of the other
boot. The first reconcile deletes their companions, and the drivers then
unprepare their claims.

When a lease claim is unprepared, the driver removes its socket, then
`lease-fs/<claim uid>`, then `leases/<claim uid>` (it removes their
entries by name). While a bind is still in `lease-fs/<claim uid>`, both
directories stay, because removing the mount point of `/run/cxl/fs` would
detach the bind lazily in a container that is still there. The driver
removes them when it drops the last lease of the claim. The reconcile and
the start also remove the directories of lease claims that are gone.
Under `lease-fs`, the driver removes only empty directories without a
mount, never recursively, and it removes nothing while it cannot decode
the lease table.

At start, the driver binds a missing bind of a prepared companion claim
again if the node mount is there or the driver can mount it again, and the
claim is not being unprepared. It unmounts the mounts under `lease-fs`
that belong to no prepared companion claim, so they do not hold the
device. A crash between the bind and the write of its record leaves such a
mount. A bind of no prepared companion that the driver cannot unmount
(busy) is [STALE](states.md#bindstate), and the driver unmounts it at the
next Unprepare or failed Prepare of any pool claim on the node. Once the
bind is gone, the driver releases the region of its device if no claim of
the node has the device and nothing holds `/dev/pmemK` within 10 s. The
driver never detaches a mount lazily, and it releases a region only when
nothing holds its block device. A bind that stays mounted keeps the device
and never crashes the node.

If the driver cannot bind the node mount of a prepared companion claim
again at start, or if another mount is at the target, the companion claim
becomes [PREPARED_UNRESTORED](states.md#preparationstate) and its lease
fails. The driver leaves that other mount alone.

## Files on the node

Only the driver writes its files. Do not edit them and do not copy them
to another node. The flags `--forget-provenance` and `--new-state` are the
changes that an operator makes. [usage.md](usage.md#files-on-the-node)
lists every file with its path.

- `state.json` in the plugin data directory of `cxl.nri.io` is the one
  document of both drivers. Every change is a function of the document.
  The writer applies the pending changes in groups and writes each group
  once, in these steps: a synced temporary file, the current file linked
  to `state.json.prev`, a rename, and a synced directory. Anything that
  must be on the disk before something happens outside (a response to the
  kubelet or to a lease client, an NRI update, or a kernel command that
  creates something) waits for that write, and the rest does not wait. A
  failed write discards the group, and the driver never acts on what is
  not on the disk. The document has a schema number, and the driver reads
  it strictly. It cannot read a document of another schema or a document
  with a field that it does not know.
- `state.json.prev` is the document before the last write. The driver
  reads it when it cannot read `state.json`, except when `state.json` has
  another schema. Another build of the driver wrote such a file, so
  `state.json.prev` is older than the last commit of that build, and the
  driver does not roll back to it. `state.json.bad`, `state.json.lost` and
  `state.json.prev.lost` are documents that the driver could not read. It
  keeps them for diagnosis.
- The running driver locks `state.lock`, so a second process (the new pod
  of a rolling update) waits for the first one to exit.
- `localProbes.json` holds the results of the address line probe. These
  are facts about the hardware that outlive every state of the driver.
- `leases/<claim uid>/cxl.sock` are the lease sockets, and
  `lease-fs/<claim uid>` are the directories of the binds of `fs` leases.
  The lease broker owns both. `mounts/` in the data directory of each
  driver holds its node mounts of mode `fs`. The start removes the
  directories that no record names and unmounts what no prepared claim
  lists.
- The driver writes the CDI specs `cxl-claims.json` (with the devices of
  the lease claims) and `cxl-pool-claims.json` in the CDI root from the
  records, and again at every start.
