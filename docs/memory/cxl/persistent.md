# Persistent memory

CAUTION: experimental. Interfaces may change.

A device of persistent memory keeps its data and its namespace labels
when its claims end. A writer can store a filesystem image once, and
readers on many nodes then use the image in place. Alternatively, the
claims of one node can read and write a filesystem together. Two
DeviceClasses offer such devices:

| class | devices | driver |
|:------|:--------|:-------|
| `cxl-pool-persistent` | pool devices with `persistent: true`, shared or not ([pool.md](pool.md)) | `cxl-pool.nri.io` |
| `cxl-local-persistent` | local memdevs of persistent memory, in `sharedMemdevs` or not ([local.md](local.md#persistent-local-memdevs)) | `cxl.nri.io` |

Both drivers prepare these devices with the same code and the same
rules. A persistent device has two modes, `block` and `fs`, and no
default mode.

- [Claims](#claims)
- [Modes](#modes)
- [Filesystems](#filesystems)
- [One node](#one-node)
- [Several nodes](#several-nodes)
- [Filesystem images](#filesystem-images)
- [Errors](#errors)

## Claims

A shared pool device and a persistent local memdev have a `shares`
capacity. A claim without a capacity request has the device alone, and a
claim with `capacity: {requests: {shares: "1"}}` is one of its sharers.
An unshared pool device has one claim at a time.

| the claim gets | capacity request | `device` |
|:---------------|:-----------------|:---------|
| the block device, writable: the writer of an image | none | `{mode: block}` |
| the block device, read-only | `shares: "1"` | `{mode: block, readOnly: true}` |
| the filesystem, read-only | `shares: "1"` | `{mode: fs}` |
| the filesystem, read-write | `shares: "1"` | `{mode: fs, readOnly: false}` |

This example shows a writer of an erofs image and its readers on a pool
device:

```yaml
# the writer
requests: [{name: mem, exactly: {deviceClassName: cxl-pool-persistent}}]
config:
- opaque: {driver: cxl-pool.nri.io, parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, device: {mode: block}}}
---
# a reader, after the writer is done
requests: [{name: mem, exactly: {deviceClassName: cxl-pool-persistent, capacity: {requests: {shares: "1"}}}}]
config:
- opaque: {driver: cxl-pool.nri.io, parameters: {apiVersion: cxl.nri.io/v1alpha1, kind: MemoryConfig, device: {mode: fs, path: /data}}}
```

The container of the reader sees these variables:

```
CXL_C1AE0002_ACCESS=direct
CXL_C1AE0002_FS_TYPE=erofs
CXL_C1AE0002_MODE=fs
CXL_C1AE0002_PATH=/data
CXL_C1AE0002_READ_ONLY=1
CXL_C1AE0002_SERIAL=0xc1ae0002
CXL_C1AE0002_SHARED=1
CXL_C1AE0002_SIZE=534773760
```

The writer sees `CXL_C1AE0002_PATH=/dev/pmem1` and
`CXL_C1AE0002_READ_ONLY=0`. The samples
[pool-persistent-erofs.yaml](blob:/deployment/samples/dra-driver-cxl/pool-persistent-erofs.yaml)
(a writer and two readers of an erofs),
[pool-persistent-fs-rw.yaml](blob:/deployment/samples/dra-driver-cxl/pool-persistent-fs-rw.yaml)
(a read-write and a read-only pod of one ext4 on one node) and
[local-persistent-fs.yaml](blob:/deployment/samples/dra-driver-cxl/local-persistent-fs.yaml)
(a writer and a reader of a persistent local memdev) are complete
examples. A running container leases a persistent device with
`cxl-request request --serial 0x<hex> --mode fs`. Add `--read-only=false`
to write, or use `--mode block` to get the block device
([leases.md](leases.md#cxl-request)).

## Modes

The driver creates a pmem region on the device. It finds the fsdax
namespace (map `mem`) of the nvdimm region in the labels of the device.
If there is none, a writable `block` claim creates it
(`ndctl create-namespace -f -r regionK -m fsdax -M mem`), which writes
the labels. If the device has a namespace of another mode (raw, sector or
devdax), that claim turns the namespace into the fsdax namespace, and what
the namespace had is lost. The claim fails if the device has an fsdax
namespace with map `dev`. A read-only claim never creates a namespace or
changes labels, and the driver never creates a filesystem.

- `mode: block`: the container gets the block device `/dev/pmemK` of the
  fsdax namespace, read-only if `readOnly` is set. `CXL_<KEY>_PATH` is
  the device node, and `CXL_<KEY>_SIZE` is the size of the namespace. Only
  a claim that has a shared device alone, without a `shares` request, can
  write it.
- `mode: fs`: the container gets the filesystem of the namespace at
  `path` (default `/run/cxl-fs/<KEY>`) and no device node. The driver
  mounts the filesystem once for each device and access on the node. This
  mount is the *node mount*, and it lies at `mounts/<serial hex>-<access>`
  in the data directory of the claim's driver. Every claim of the node
  gets a bind of the node mount, read-only unless the claim says
  `readOnly: false`. `CXL_<KEY>_FS_TYPE` is the type of the filesystem,
  and `CXL_<KEY>_ACCESS` is the access.

`device.access` of mode `fs` says where the file pages are:

- `direct` mounts `/dev/pmemK` with `dax=always`, so the mappings of the
  files are the memory of the device and there is no page cache. It is
  the default for the types with DAX (erofs, ext4, xfs).
- `cached` mounts a direct-I/O loop device over `/dev/pmemK`, and the
  kernel reads the files into the page cache of the node once. It is the
  default, and the only access, for the other types.

Claims of one device on a node may mix `block` and `fs` and both
accesses, within the rules of [One node](#one-node).

## Filesystems

The driver detects the type of the filesystem from the signatures in the
first 128 KiB of the block device. Each type has a class that says who
may write it:

| type | class | DAX |
|:-----|:------|:----|
| `erofs` | read-only | yes |
| `squashfs` | read-only | no |
| `ext4` | single-host | yes |
| `xfs` | single-host | yes |
| `btrfs` | single-host | no |
| `gfs2` | cluster with lock protocol `lock_dlm` in its superblock, single-host with `lock_nolock` | no |
| any other type | single-host | no |

- *read-only*: the driver never mounts it read-write, and any number of
  hosts can read it.
- *single-host*: it is read-write on one host at a time. Other hosts can
  read it only while no host writes it ([Several nodes](#several-nodes)).
- *cluster*: it is read-write on several hosts at a time, on memory that
  is coherent between the hosts.

`device.fsType` is optional. With it, the claim says which type it
expects. The declared type must be the detected one, or one of the
detected ones if a filesystem was written over another one. If the
device has no signature, the driver mounts a declared type that it does
not know as declared (class single-host, no DAX). Without a signature
and without such a type, the driver refuses the claim.

The types that a node mounts are its `fsTypes`
([configuration file](usage.md#configuration-file)), by default only
`[erofs]`. When a node mounts a filesystem, its kernel parses metadata
that whoever wrote the device chose. erofs is designed for untrusted
images, but squashfs, ext4, xfs, btrfs and gfs2 are not hardened against
crafted images. Whoever can write a device raw chooses what the kernels
of the nodes that mount it parse. Such writers are a read-write `block`
claim or lease of the device on any node of any cluster that shares the
pool, and a read-write `fs` claim. A type that you add to `fsTypes`
therefore trusts all of them, for example `fsTypes: [erofs, ext4]` for
the read-write samples. With the default, no read-write mount is
possible. The driver never mounts a type that `/proc/filesystems` marks
`nodev` (`tmpfs`, `nfs`, `overlay`).

The driver passes only the mount data of the access and the class:
`dax=always` or `dax=never` for the types with DAX, `nouuid` for a
read-only xfs (so its direct and cached superblocks can coexist), and
`spectator` for a read-only gfs2. It never passes `lockproto`,
`locktable`, `noload`, `norecovery` or options of the user. As a result,
it does not mount a filesystem that needs recovery read-only, and the
lock protocol of gfs2 is the one in its superblock.

## One node

A *writer* of a device is a prepared claim (or lease) of the node that
writes the device: mode `fs` with `readOnly: false`, or mode `block`
without read-only. These rules apply to the prepared claims of a device
on the node:

- The node has one superblock for each device and access. It is
  read-write while the device has a writer on the node and read-only
  otherwise. Writers get read-write binds and readers get read-only
  binds, so the claims of one node share one consistent filesystem and
  the readers see what the writers write. A write through a read-only
  bind fails with `Read-only file system`.
- With a writer, the node mount is the only mount of the device on the
  node. A claim with the other access waits, and so does a writer while
  the other access is mounted. A writable `block` claim needs the device
  alone on the node.
- The block device (`/dev/pmemK`, and the loop device of `cached`) is
  read-only while the device has no writer on the node. Nothing writes
  to it, not even a read-only mount (xfs writes its log at mount, and
  ext4 and xfs replay a dirty journal). The kernel refuses to make the
  superblock writable while the block device is read-only, also for
  root. But a process with `CAP_SYS_ADMIN` that can open the block
  device, such as root on the node or a privileged container, can clear
  the read-only flag (`blockdev --setrw`) and then write the device. The
  driver refuses a filesystem that needs recovery until a read-write
  claim recovers it.
- If a writer comes while read-only claims have the filesystem mounted,
  the driver remounts it read-write in place for ext4 and xfs, and the
  binds of the readers stay read-only. For the other types, the writer
  waits until the read-only claims of the node are gone, and the kubelet
  retries its Prepare. When the last writer goes, the driver syncs the
  filesystem and remounts it read-only. A file that is still open for
  writing fails the Unprepare, and the kubelet retries.
- A mount of the device that no claim of the node explains, for example
  one that a crashed container or an administrator left, keeps writers
  back until it is gone. It also keeps back a reader that would make the
  node mount, unless the type is erofs or squashfs.
- The last claim of the device on the node waits up to 10 s until
  nothing holds `/dev/pmemK` (no mount, no loop device, no container
  with the bind) before the driver releases the region. Otherwise the
  Unprepare fails and the kubelet retries. Releasing the region touches
  neither labels nor data, and the driver never zeroes a persistent
  device.

The kernel enforces read-only mode for every process of the container,
except in privileged containers. A privileged container may remount its
own bind read-write, and it then writes while a writer of the node has
the superblock read-write. After a restart, the driver mounts the node
mounts of the prepared claims again
([design.md](design.md#how-a-restart-recovers)).

The driver logs the mounts at verbosity 0. `pool` or `local` names the
source of the device:

```
engine: pool memdev 0xc1ae0002: mounted /dev/pmem1 at <mnt> (erofs, ro, dax=always)
engine: pool memdev 0xc1ae0003: remounted <mnt> read-write
engine: pool memdev 0xc1ae0003: /dev/pmem2 read-only
engine: pool memdev 0xc1ae0002: unmounted <mnt>
```

## Several nodes

A single-host filesystem corrupts data or shows wrong data if one host
writes it and another host uses it at the same time. Two writers have
two allocators and journals for the same blocks. A reader next to a
writer on another host sees metadata that is only half written and keeps
stale pages. So a read-write claim of a single-host filesystem has the
device on its own node only, like a Kubernetes volume of access mode
ReadWriteOnce:

- The pool controller attaches the device to the writer's node alone and
  writes `singleHost: true` into the claim status
  ([pool.md](pool.md#what-the-pool-controller-writes)). Meanwhile, the
  pool attaches the device to no other host, not even for another cluster
  that uses the pool. The claims of the writer's node share the
  attachment, read-write and read-only alike.
- Claims on other nodes wait. They get the condition
  `cxl-pool.nri.io/AttachFailed` with reason `Conflict`, and the
  scheduler allocates them again until the writing claims are
  deallocated. The scheduler does not prefer the writer's node. To put
  the readers and writers of one device on one node, use a `podAffinity`
  to the writer's pod (`topologyKey: kubernetes.io/hostname`) or a node
  selector, as
  [pool-persistent-fs-rw.yaml](blob:/deployment/samples/dra-driver-cxl/pool-persistent-fs-rw.yaml)
  does.
- The node mounts the device read-write only if the claim status says
  `singleHost` or `exclusive`, if the device is not shared, or if the
  claim uses a cluster filesystem on a `coherent` device
  ([pool.md](pool.md#what-the-pool-controller-writes)). A pool
  controller that does not implement this makes the writes fail, and it
  never corrupts data.
- The attachment becomes shareable again after the writing claims are
  deallocated. Their Unprepare syncs the filesystem before that, so no
  other host sees the device before the data is in it. pmem writes go
  through the CPU caches to the memory, and Linux writes back and
  invalidates the CPU caches of a CXL region when it creates and
  destroys the region. So host B reads what host A wrote, synced and
  released, after B creates its region.

A persistent local memdev that is not in `sharedMemdevs` is on one host
by construction, and its claims write like the claims of one node do. Other
hosts may use a memdev in `sharedMemdevs` (`shared: true`), and no pool
controller coordinates them. The driver never writes such a memdev in
mode `block`, and in mode `fs` it writes only a cluster filesystem on
coherent memory. Its readers see a consistent filesystem only while no
other host writes it, and the hosts must agree on that among themselves.

A cluster filesystem is read-write on several hosts at a time if
everything agrees. The claim declares `fsType: gfs2`, the driver finds
gfs2 with lock protocol `lock_dlm` on the device, and the device is
coherent. The attribute `coherent` of a pool device says this
([pool.md](pool.md#what-the-pool-controller-publishes)), and so does
`memdevSettings[].coherent` of a local memdev:

```yaml
sharedMemdevs: ["0xc100f5e2"]
memdevSettings:
- memdev: "0xc100f5e2"
  coherent: true   # the hardware keeps the memory coherent between the hosts
```

The pool controller then makes no single-host attachment. When two hosts
use the memory at the same time and one of them writes, the hardware must
keep the memory coherent between them (CXL shared memory with
back-invalidation). Without that, one host reads stale cache lines of the
other host's writes, and the cluster filesystem is corrupted like a
single-host one. The node administrator provides the cluster stack
(corosync and `dlm_controld`), and without it the mount fails.

## Filesystem images

A writer in mode `block` makes the filesystem. It writes an image into
the block device, for example with
`dd if=IMAGE of=$CXL_<KEY>_PATH bs=2M oflag=direct conv=fsync`, or it
runs `mkfs` on the device. The image must fit `CXL_<KEY>_SIZE`.

For `access: direct`, the block size of ext4 and xfs must be the page
size. ext4 refuses `dax=always` with another block size, and xfs mounts
without DAX, which the driver refuses. This command makes an ext4 image
with the files of a directory:

```bash
mkfs.ext4 -F -b 4096 -d DIR IMAGE SIZE
```

An erofs image for `access: direct` must keep each file in one plain,
2 MiB-aligned extent. Without `-Enoinline_data`, the tail of a file is
inline in its inode, and the kernel silently uses the page cache for the
whole file although the mount says `dax=always`. Build the image with
exactly this command (erofs-utils 1.8.6 or newer):

```bash
mkfs.erofs -b4096 --dsunit=512 -Enoinline_data IMAGE DIR
```

## Errors

A claim that the rules refuse fails its Prepare. The kubelet retries, and
the pod event shows the error. The driver reports the errors of the
configuration first, before it touches anything
([MemoryConfig](usage.md#errors)). The errors about the device name its
memdev:

```
cxl.nri.io: claim ns/writer: request mem: MemoryConfig: device.mode block: the device is writable only exclusively (no shares request)
cxl.nri.io: claim ns/data: device memdev-c100f5e1 (memdev 0xc100f5e1): memdev 0xc100f5e1: filesystem type ext4 is not allowed on this node (fsTypes: erofs)
```

These are the errors that users meet most often:

| error | |
|:------|:-|
| `no fsdax namespace in regionK: has a writer written the device?` | a reader of a device that no writer has written yet |
| `filesystem type <t> is not allowed on this node (fsTypes: ...)` | add the type to `fsTypes` and consider what the type trusts |
| `<dev> has no filesystem of a type that the driver knows (...): set device.fsType` | the driver found no signature |
| `<t> is a read-only filesystem: set readOnly: true` | a read-write claim of erofs or squashfs. A claim that declares `fsType: erofs` or `squashfs` gets `MemoryConfig: device.readOnly: false: <t> is a read-only filesystem` instead |
| `<t> on <dev> needs recovery (it was not unmounted cleanly): ...` | a read-only claim. A read-write claim on one node recovers the filesystem |
| `<t> is mounted read-only on this node and cannot be remounted read-write: ...` | a writer of a type that the driver does not remount in place waits |
| `<dev> has a superblock that no claim of this node explains (...)` | a mount that the driver did not make. The claim waits until the mount is gone |
| `MemoryConfig: device.readOnly: false: other hosts may use the device: ...` | a read-write `fs` claim of a device that other hosts may use: a shared local memdev, or a shared pool device whose claim status has neither `singleHost` nor `exclusive`. Only `fsType: gfs2` on a coherent device may be read-write there |
| `read-write on several hosts needs a cluster filesystem on coherent memory: <reason>` | a read-write claim of `fsType: gfs2` on such a device, when the filesystem on the device is not a cluster filesystem |
| `/dev/pmemK is still in use` | Unprepare: something still holds the block device |
