# CXL DRA driver

CAUTION: experimental, do not use on production clusters. Interfaces may
change.

## About the driver

`nri-dra-driver-cxl` gives pods CXL memory. The memory comes from the
CXL memory devices of the node or from the devices of a CXL memory pool.
A pod gets it as system RAM in a NUMA node or as a dax device. Persistent
memory comes as a block device or as a filesystem. One process runs on
every node and has four parts:

- `cxl.nri.io` is a DRA driver. It publishes the memory of the node in the
  node's ResourceSlice (local memdevs, regions that exist already, the
  DRAM and the lease device) and prepares the claims on that memory.
- `cxl-pool.nri.io` is a DRA driver that prepares the claims on pool
  devices. A pool controller, one for each pool product, publishes the
  pool devices and attaches them to the node of the claim
  ([pool.md](pool.md)).
- An NRI plugin (`dra-driver-cxl`, index 30) keeps containers away from
  the CXL memory that they did not claim. It also steers the memory of
  the containers that opt in, which is unsafe for threaded programs
  ([Steering](usage.md#steering)). Finally, it lends memory to running
  containers.
- The lease broker serves running containers that ask for memory with
  `cxl-request` ([leases.md](leases.md)).

The driver needs Kubernetes v1.37 or later and a kernel with CXL and DAX
support, see [Requirements](usage.md#requirements).

## Vocabulary

Device attributes, DeviceClasses, configurations, environment variables
and the lease protocol use the same words for the same things.

| word | meaning |
|:-----|:--------|
| memdev | a CXL memory device, `/sys/bus/cxl/devices/memN`, named by its `serial` |
| local memdev | a memdev of the node. `cxl.nri.io` creates its regions on demand |
| pool device | a device of a memory pool. Its memdev appears on the node that the pool controller attaches it to |
| slice | the part of an unshared local memdev that one claim or lease gets: a dax device of its own, made of whole memory blocks |
| region | a CXL region. `type: region` is a region that existed before the driver and is online as a NUMA node |
| `source` | `local` (a local memdev, prepared by `cxl.nri.io`) or `pool` (a pool device, prepared by `cxl-pool.nri.io`) |
| `type` | what a published device is: `memdev`, `region`, `dram` or `lease` |
| `shared` | several claims may map the same bytes at the same time. The node never onlines such memory as RAM |
| `shares` | the capacity of a shared device. No request takes the whole device, and `shares: "1"` takes one share |
| `persistent` | persistent memory. Its data and namespace labels outlive the claims. It works in modes `block` and `fs` only |
| `coherent` | the hardware keeps the memory coherent between the hosts that use it. Only then can a cluster filesystem be read-write on several hosts |
| `mode` | `numa` (RAM of a NUMA node, the default), `dax` (a dax device, or its fd for a lease), `block` (the block device of the fsdax namespace), `fs` (a filesystem on it) |
| `readOnly` | the device or the fd allows reads only. Mode `fs` is read-only unless `readOnly: false` |
| `access` | mode `fs` only: `direct` (the file pages are the memory of the device) or `cached` (the file pages are in the page cache of the node) |
| `fsType` | mode `fs` only: the type of the filesystem. The node mounts erofs only, unless its `fsTypes` lists more types ([persistent.md](persistent.md)) |
| `serial` | the identity of a memdev in both drivers, written as `0x` and lower-case hex. Environment variable names use upper-case hex without `0x` |
| `size` | a number of bytes in attributes and environment variables. A request takes a quantity that means "at least this much" |
| lease | a request of a running container for memory. The broker serves it through the lease socket from a companion claim |

## DeviceClasses

The Helm chart installs nine DeviceClasses
([`templates/deviceclasses.yaml`](blob:/deployment/helm/dra-driver-cxl/templates/deviceclasses.yaml)).
A class selects a kind of device. A `MemoryConfig` in the claim, or in
the class as a preset, says how the driver prepares the device
([MemoryConfig](usage.md#memoryconfig)).

| class | devices | a claim gets |
|:------|:--------|:-------------|
| `cxl-local` | local memdevs, not shared, not persistent | a slice, as RAM in its NUMA node or as a dax device (`mode: dax`) |
| `cxl-local-shared` | local memdevs in `sharedMemdevs` | the dax device of the whole memdev, alone or as one share (`shares: "1"`) |
| `cxl-local-persistent` | local memdevs of persistent memory | the block device (`mode: block`) or a filesystem on it (`mode: fs`) |
| `cxl-pool` | pool devices, not shared, not persistent | the whole device, as a new NUMA node or as a dax device (`mode: dax`) |
| `cxl-pool-shared` | shared pool devices of volatile memory | a dax device, alone or as one share (`shares: "1"`) |
| `cxl-pool-persistent` | pool devices of persistent memory | the block device or a filesystem on it, on one node or on several nodes |
| `cxl-region` | regions that existed before the driver | capacity of their NUMA node, for steering |
| `cxl-dram` | the DRAM of the node | capacity of the DRAM, for steering |
| `cxl-lease` | the lease device | the lease socket and `cxl-request` in the container |

## Documentation

- [Deploy and configure](usage.md): requirements, installation,
  devices, MemoryConfig, steering, environment variables, flags, the
  configuration file and operations
- [Local CXL memory](local.md): local memdevs, slices, shared and
  persistent local memdevs
- [CXL memory pools](pool.md): pool devices and the contract that a pool
  controller follows
- [Persistent memory](persistent.md): modes `block` and `fs`,
  filesystems, one node and several
- [Leases](leases.md): memory for running containers, `cxl-request` and
  its protocol
- [Helm chart of the driver](../../deployment/helm/dra-driver-cxl.md)

For developers:

- [Design of the driver](design.md): the driver objects, how a claim
  becomes memory, how the driver recovers after a restart, and its files
  on the node
- [States of the driver's records](states.md): every state field and
  its transitions, generated from the code
- [Developer's guide](e2e.md): building, unit tests and the e2e suite on
  qemu VMs with a fake CXL memory pool
- [The demo](demo.md): CXL memory sharing live on qemu VMs, and one
  language model shared from a memory pool

```{toctree}
:maxdepth: 1
:hidden:

usage.md
local.md
pool.md
persistent.md
leases.md
design.md
states.md
e2e.md
demo.md
```
