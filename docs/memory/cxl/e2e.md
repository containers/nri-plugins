# Developer's guide

This page tells how to build the CXL DRA driver, run its unit tests, and
run its e2e suite: three qemu VMs with emulated CXL memory devices, one
Kubernetes cluster, and a fake CXL memory pool on the host. The user
pages ([index.md](index.md)) tell what the driver does.
[design.md](design.md) and [states.md](states.md) tell how it does it.

## Build

From the root of the repository:

```bash
make PLUGINS=nri-dra-driver-cxl OTHER_IMAGE_TARGETS= BINARIES= images
make -C scripts/testing/fake-cxl-pool
```

The first builds the image of the driver as
`build/images/nri-dra-driver-cxl-image-<id>.tar` (`SKIP_LICENSES=1`
leaves the licenses of the driver out, for a quicker local build). The
second builds the fake pool's server, client and controller into
`scripts/testing/fake-cxl-pool/bin`. The e2e suite takes the newest
image tar: rebuild it after every change of the driver.

## Unit tests

```bash
go test ./cmd/plugins/dra-driver-cxl/... ./pkg/cxl/... ./cmd/cxl-request/...
go test ./scripts/testing/fake-cxl-pool/...
(cd test/e2e/memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/test90-mbt-stress/model &&
    GOWORK=off go test ./...)
```

`-short` leaves out the long model tests of the engine. The model of
test90 is a module of its own (gofmbt). `go generate ./generate.go` in
`cmd/plugins/dra-driver-cxl` renders [states.md](states.md) from the
state tables; a test fails while the file is stale, and another one
while a link of design.md into states.md names no heading. The demo has
a selftest of its own
([`demo01-share-write-read`](tree:/test/e2e/memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/demo01-share-write-read)).

## The e2e setup

The suite is
[`test/e2e/memory.test-suite/dra-driver-cxl`](tree:/test/e2e/memory.test-suite/dra-driver-cxl).
Its three VMs, of the topologies `n4-cxl-shared-0`, `-1` and `-2`, are
the three nodes of one cluster: VM2 is the control plane, without the
control-plane taint, and VM1 and VM0 are workers. The VM name is the
host name and the node name, for instance
`n4-cxl-shared-2-fedora-43-containerd`.

```
 host
 +--------------------------------------------------------------------------+
 | fake-cxl-pool-server 127.0.0.1:9909 (pool A), cabled to VM1 and VM2      |
 |   pool devices: backing files /tmp/fake-cxl-pool/<device>.raw            |
 |   hotplugs and hot-removes cxl-type3 devices over QMP                    |
 |                                                                          |
 |  qemu: VM0               qemu: VM1               qemu: VM2               |
 |  +-------------------+   +-------------------+   +-------------------+   |
 |  | worker            |   | worker            |   | control plane     |   |
 |  | nri-dra-driver-cxl|   | nri-dra-driver-cxl|   | nri-dra-driver-cxl|   |
 |  |                   |   |                   |   | fake-cxl-pool-    |   |
 |  |                   |   |                   |   | controller        |   |
 |  +-------------------+   +-------------------+   +-------------------+   |
 |        +------- VM network cxl-pool (10.76.x.y) -------+                 |
 +--------------------------------------------------------------------------+
```

Each VM has two NUMA nodes of DRAM, a memory block size of 128 MiB, and
two CXL host bridges with a CXL switch of four ports each. The ports
hold empty pool slots, where the fake pool server hotplugs the devices
of the pool, and a local device `cxl_memdev0` (serial `0xc100e2e1`),
which the server attaches to its own VM only. The VMs reach the host at
`192.168.76.2`, so the pool controller on VM2 talks to the server on the
host. A pool server is one pool appliance: pool A is cabled to VM1 and
VM2, and its ResourceSlice lists those nodes. `test19-many-pools` adds
pools B and C, `test21-dra-local-persistent` a server of a persistent
local memdev. [The fake pool's README](tree:/scripts/testing/fake-cxl-pool)
tells its server, client and controller.

### Requirements

The host is a 64-bit x86 Linux machine with KVM
(`test -r /dev/kvm -a -w /dev/kvm && echo ok`). It needs these tools:

- vagrant with the plugins `vagrant-qemu`, `vagrant-proxyconf` and
  `dotenv`: `vagrant plugin install vagrant-qemu vagrant-proxyconf dotenv`.
- ansible with the `ansible.posix` collection
  (`ansible-galaxy collection install ansible.posix`).
- docker, usable without sudo.
- Go, at least the version in `go.mod`.
- `qemu-img` in `PATH`, because vagrant-qemu runs it.
- python3, git, make, rsync, curl and ssh.
- The patched qemu of
  [Patched qemu, Linux and Kubernetes](#patched-qemu-linux-and-kubernetes).
- The CXL guest kernel of
  [`qemu-cxl-kernel.config`](blob:/test/e2e/playbook/files/qemu-cxl-kernel.config)
  (CXL regions, dax, kmem, memory hot-remove, `CONFIG_FS_DAX`, the
  filesystems of mode `fs`, DMI). Provisioning builds it inside the VM
  when the host kernel cache (`~/.cache/nri-plugins/e2e`) has no RPMs of
  that configuration ([`custom-kernel.yaml`](blob:/test/e2e/playbook/custom-kernel.yaml)).
  The build is slow, but it caches the RPMs on the host, so it runs only
  once. `test00-up` fails with the name of the expected tarball when the
  VM runs another kernel.
- `test16-cxl-llm-share`: huggingface.co through `http_proxy` and
  `https_proxy` for the first download of the model (or a copy with
  `llm_model=PATH`); the VMs pull a llama.cpp server image and install
  `erofs-utils`.
- `test20-dra-fs-read-write` and `test21-dra-local-persistent`: the VMs
  install the tools of the filesystems that they build.

Behind a proxy, export `http_proxy`, `https_proxy` and `no_proxy` in
every shell that runs the e2e framework. A VM keeps the proxy that it
was created with. The docker daemon needs the proxy to pull base images
([Configure the daemon to use a proxy](https://docs.docker.com/engine/daemon/proxy/)),
and the image builds need it in `~/.docker/config.json`:

```json
{"proxies": {"default": {"httpProxy": "http://proxy.example.com:8080",
                         "httpsProxy": "http://proxy.example.com:8080",
                         "noProxy": "localhost,127.0.0.1"}}}
```

The framework keeps its downloads in `~/.cache/nri-plugins/e2e`, for
instance the containerd and Helm release tarballs and the kernel RPMs.
If the proxy blocks a download, put the file there under the file name
of its URL, and the framework uses it.

### Patched qemu, Linux and Kubernetes

Each set of patches is two commits on a public branch:

| component | branch | e2e suite and demo |
|:----------|:-------|:-------------------|
| qemu | [`5jL-fix-cxl-hot-remove`](https://github.com/askervin/qemu/commits/5jL-fix-cxl-hot-remove) of `askervin/qemu`, on qemu master (11.1.50) | **required** |
| Linux, the guest kernel | [`5k8-dax-delete-resize-deadlock`](https://github.com/askervin/linux/commits/5k8-dax-delete-resize-deadlock) of `askervin/linux`, on v7.4-rc2 | optional |
| kube-scheduler | [`5jr-dra-requeue`](https://github.com/askervin/kubernetes/commits/5jr-dra-requeue) of `askervin/kubernetes`, on `release-1.37` | optional |

#### qemu

Stock qemu plugs a CXL memory device into a running VM, but it cannot
complete the removal of the device from a switch port. The device stays
in qemu as a zombie until the VM restarts, and the port cannot take a
device again. `test00-up` refuses such a qemu. The two commits:

- `cxl: fix hot-remove -> hotplug for a CXL device` gives the
  `cxl-downstream` ports a power controller (the QOM property
  `power_controller_present`), and makes the `cxl-type3` device unmap
  its memory backend on unplug.
- `hw/cxl: Reset the CXL device DVSEC of a Type 3 device` makes qemu
  reset the CXL registers (the DVSEC) of a `cxl-type3` device when it
  resets the device, for instance at a guest reboot. Without it, the
  guest kernel refuses every CXL memory device after a reboot
  (`Range register decodes outside platform defined CXL ranges`) until
  qemu restarts. Of the tests, only `test90-mbt-stress` with
  `MBT_REBOOT=guest` reboots a guest, and it checks for this fix first.

Build and check qemu:

```bash
git clone -b 5jL-fix-cxl-hot-remove https://github.com/askervin/qemu.git
cd qemu
mkdir build && cd build
../configure --target-list=x86_64-softmmu
make -j"$(nproc)"
./qemu-system-x86_64 -device cxl-downstream,help | grep power_controller_present
```

The last command prints
`power_controller_present=<bool> - on/off (default: on)`, and stock qemu
prints nothing. Give the absolute path of the binary as `qemu_bin` when
you [create the VMs](#create-the-vms). The framework records it as
`QEMU_BIN` in the `env` file of the VM's output directory and uses it
in every later run. To give an existing VM another qemu, edit
`QEMU_BIN` in that file and restart the VM in its output directory: run
`vagrant halt`, wait until `vagrant status` says `stopped` (`vagrant
halt` returns before qemu exits), and run `vagrant up --no-provision`.

#### Linux

The two commits fix two deadlocks in the dax bus driver
(`drivers/dax/bus.c`):

- `dax/bus: avoid deadlock when reading mapping attributes`: a read of
  the `mappingN/start`, `end` or `page_offset` file of a dax device
  deadlocks with a size write that shrinks the device.
- `dax/bus: do not hold dax_region_rwsem across device_del()`: a size or
  mapping write to a dax device deadlocks with the deletion of the
  device, or with `cxl destroy-region` of its region.

The driver orders its own operations on the dax bus, so a deadlock
needs another program that reads the mapping files or writes to a dax
device while the driver works, such as `daxctl list -M`
([Tools on the node](usage.md#tools-on-the-node)). The tests and the
demo run no such program.

The framework builds the guest kernel from the source that
`kernel_getsource` names, by default `vanilla`, the master branch of
Linus Torvalds' tree. To build the patched kernel instead, export a
clone command as `kernel_getsource` before you create the VMs:

```bash
export kernel_getsource="'git clone --depth 1 -b 5k8-dax-delete-resize-deadlock https://github.com/askervin/linux.git linux'"
```

The inner single quotes are part of the value, because the framework
passes the value to ansible as a `key=value` pair. Export it in every
shell that runs the e2e framework, because every run looks up the
kernel of `kernel_getsource` in the kernel cache and builds it when the
cache does not have it.

#### kube-scheduler

The two commits change only the DRA plugin of kube-scheduler
(`pkg/scheduler/framework/plugins/dynamicresources`). They fix two bugs
that delay other pods while a pod waits for the binding conditions of
its device, for instance for the attach of a pool device:

- `DRA scheduler: requeue pods when Unreserve releases in-flight
  allocations`. Without it, the scheduler can turn a pod away because
  another pod holds the device, and then not retry it when the holder is
  deleted during its wait. The pod stays Pending until the scheduler
  retries all unschedulable pods, after 5 minutes by default.
- `DRA scheduler: count consumed capacity of a claim in PreBind once`.
  Without it, the scheduler counts the capacity that a waiting pod's
  claims consume twice. A device that several claims share, such as a
  local memdev, then looks fuller than it is. So the scheduler refuses
  other pods with `cannot allocate all claims` until the wait ends.

`test90-mbt-stress` accepts the first delay within its stall window, 6
minutes by default. With the patched kube-scheduler, set
`MBT_STALL_WINDOW=30s`.

kube-scheduler runs in VM2, the control plane, as a static pod. Build
it for the Kubernetes release of the cluster, which the image of that
pod names, and put the binary into the stock image of that release. The
two commits apply to v1.37.2 and v1.37.3:

```bash
ssh_config=/path/to/nri-plugins/test/e2e/n4-cxl-shared-2-fedora-43-containerd/.ssh-config
release=$(ssh -F $ssh_config node "sudo sed -n 's|.*image: .*kube-scheduler:||p' /etc/kubernetes/manifests/kube-scheduler.yaml")
echo $release
git clone --depth 1 -b $release https://github.com/kubernetes/kubernetes.git
cd kubernetes
git fetch --depth 3 https://github.com/askervin/kubernetes.git 5jr-dra-requeue
git cherry-pick --no-commit FETCH_HEAD~2..FETCH_HEAD
KUBE_GIT_VERSION=$release-dra-requeue make WHAT=cmd/kube-scheduler
mkdir image
cp _output/bin/kube-scheduler image/
cat > image/Dockerfile <<EOF
FROM registry.k8s.io/kube-scheduler:$release
COPY kube-scheduler /usr/local/bin/kube-scheduler
EOF
docker build -t localhost/kube-scheduler:$release-dra-requeue image
docker save -o kube-scheduler.tar localhost/kube-scheduler:$release-dra-requeue
```

Import the image into VM2 and point the pod's manifest at it:

```bash
scp -F $ssh_config kube-scheduler.tar node:
ssh -F $ssh_config node "sudo ctr -n k8s.io images import kube-scheduler.tar &&
    sudo cp /etc/kubernetes/manifests/kube-scheduler.yaml /root/ &&
    sudo sed -i -e 's|image: .*|image: localhost/kube-scheduler:$release-dra-requeue|' \
        -e 's|imagePullPolicy: .*|imagePullPolicy: Never|' /etc/kubernetes/manifests/kube-scheduler.yaml"
```

The kubelet restarts kube-scheduler when its manifest changes. Wait
for the patched version in its log:

```bash
until ssh -F $ssh_config node "kubectl -n kube-system logs -l component=kube-scheduler --tail=-1 2>/dev/null" |
        grep -m 1 'Starting Kubernetes Scheduler.*dra-requeue'; do
    sleep 2
done
```

The patched build reports a version such as
`v1.37.3-dra-requeue-dirty`. To go back to the stock kube-scheduler,
copy the saved manifest back from `/root`. A rebuild of the cluster by
`n4-cxl-shared-2/test00-up` also brings back the stock kube-scheduler.

### Create the VMs

`test00-up` of each topology creates its VM, installs the kernel and the
`cxl` and `daxctl` tools, and checks the qemu devices.
`n4-cxl-shared-2/test00-up` then makes the cluster. Create VM1 and VM0
first:

```bash
cd test/e2e
for t in n4-cxl-shared-0 n4-cxl-shared-1 n4-cxl-shared-2; do
    qemu_bin=/path/to/qemu-system-x86_64 \
        ./run_tests.sh memory.test-suite/dra-driver-cxl/$t/test00-up
done
```

The cluster stays that way. The other tests check its shape and fail at
once, pointing at `n4-cxl-shared-2/test00-up`, when it is not there. The
VMs run the latest Kubernetes release with its default feature gates.
To turn the gate `DRANodeAllocatableResources` on, set
`k8s_feature_gates=DRANodeAllocatableResources=true` when you create the
VMs. Log in to a VM with the ssh configuration of its output directory:

```bash
ssh -F test/e2e/n4-cxl-shared-2-fedora-43-containerd/.ssh-config node
```

## Run the tests

One test at a time, from `test/e2e`, or the whole suite in order:

```bash
./run_tests.sh memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/test10-dra-pool
./run_tests.sh memory.test-suite/dra-driver-cxl
```

Each test installs the driver with the chart on every node, runs the
fake pool server on the host and the controller on VM2, and cleans up
after itself. The output, with the logs of the driver of every node, is
in `test/e2e/n4-cxl-shared-2-fedora-43-containerd/memory.test-suite/dra-driver-cxl/<test>/`.
To look around in the cluster with the driver installed, put
`breakpoint` into the `code.var.sh` of a test where you want to stop:
the test reads commands from the terminal until `exit`.

| test | |
|:-----|:-|
| `test00-up` | create and check the VM of the topology; `n4-cxl-shared-2/test00-up` makes the cluster |
| `test01-fake-pool` | CXL memory shared by VM1 and VM2 through the fake pool, without Kubernetes |
| `test10-dra-pool` | unshared pool devices as NUMA nodes and dax devices; the pool's slice for the nodes it reaches |
| `test12-dra-pool-leases` | leases of pool memory; the directories of a lease claim; refused lease requests |
| `test13-dra-shared-one-writer-many-readers` | single-writer sharing of a shared pool device on two nodes |
| `test14-dra-local` | slices of a local memdev, `numa` and `dax` |
| `test15-dra-local-leases` | leases of local memory |
| `test16-cxl-llm-share` | a language model in an erofs on a persistent pool device, read by llama.cpp servers on two nodes, direct and cached, from claims and leases |
| `test17-dra-local-shared` | a shared local memdev: writer and readers, kept bytes, restarts, leases |
| `test18-dra-lease-restarts` | leases of local memory around restarts of the driver and the kubelet |
| `test19-many-pools` | three pools in one cluster: their slices, scheduling by reach, data shared across racks |
| `test20-dra-fs-read-write` | filesystems of every type on a persistent pool device: ReadWriteOnce, remounts, access cached, recovery, refusals, fs leases |
| `test21-dra-local-persistent` | a persistent local memdev: a block writer, `fsTypes`, read-write and read-only claims, an fs lease |
| `test22-dra-admission-policy` | the admission policies of the chart, rule by rule |
| `test90-mbt-stress` | model-based stress (gofmbt): pods, claims, leases, writes and faults chosen by a model, the cluster checked after each step; a long test, run with `skip_long_tests=no` |
| `test98-demo-setup`, `test99-demo-teardown` | the setup and teardown of the demo ([demo.md](demo.md)); a run of the suite skips them |

The tests need the ports 9909 to 9912 of the host for their pool
servers. `test90-mbt-stress` takes its parameters (`MBT_DURATION`,
`MBT_PROFILE`, `MBT_FENCING` and others) from the environment; its
`code.var.sh` lists them. Its model and its executor follow the
[contract](blob:/test/e2e/memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/test90-mbt-stress/contract.txt):
the kinds of pods, the actions, the protocol, the observations, the
oracle and the rules A1 to A44 that the code cites.

The tests on real hardware are in
[`test/hw/dra-driver-cxl-local`](tree:/test/hw/dra-driver-cxl-local).

## Troubleshooting

- `test00-up` fails while it provisions a VM, for instance on a
  download: run it again with `provision=all`.
- The log of the driver on a node:
  `kubectl logs -n kube-system $(kubectl get pods -n kube-system -l app.kubernetes.io/name=nri-dra-driver-cxl --field-selector spec.nodeName=NODE -o name)`.
  The tests install the chart at verbosity 4.
- The pool controller: `sudo journalctl -u 'fake-cxl-pool-controller*'`
  in VM2. The server logs into the output directory of the test.
- A pod that stays `Pending` or `ContainerCreating`:
  `kubectl describe pod NAME` (scheduling, `BindingConditionsPending`,
  errors of NodePrepareResources) and `kubectl describe resourceclaim NAME`
  (the allocation, the `Attached` or `AttachFailed` condition). A pod
  with a pool claim on a node that no pool with a free device reaches
  stays Pending with "0/3 nodes are available".
- Pin a pod with a `nodeSelector` on `kubernetes.io/hostname`, never with
  `nodeName`: it skips the scheduler, and with it the allocation of the
  claims.
- The CXL devices of a VM: `sudo cxl list -M -R`, `sudo daxctl list`,
  `cat /sys/devices/system/node/online`. The records of the driver are in
  `/var/lib/kubelet/plugins/cxl.nri.io/state.json`
  ([Files on the node](usage.md#files-on-the-node)).
- A CXL device can stay in a VM after you force-delete a pod, or as a
  zombie of a stock qemu. At the start of a test, `test10` and the later
  tests of `n4-cxl-shared-2` restart each VM that still has CXL devices,
  regions or committed decoders. A restart of VM2 makes the API server of
  the cluster unavailable for a while.
- `run_tests.sh` fails with `port 9909 is busy`: another pool server
  runs on the host; stop it.
