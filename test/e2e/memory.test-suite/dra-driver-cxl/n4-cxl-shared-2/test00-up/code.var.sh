# Bring up a VM for testing CXL memory that is shared by VMs or pooled with
# fake-cxl-pool (scripts/testing/fake-cxl-pool), and check that it is ready.
# The VM is ready if:
# - The CXL kernel and the cxl, daxctl and cxl-dump tools are installed.
#   The kernel has CONFIG_FS_DAX (devdax mmap, the way to share CXL memory),
#   CONFIG_EROFS_FS (erofs on shared CXL persistent memory) and DMI (the VM
#   sees its UUID in /sys/class/dmi/id/product_uuid).
# - Qemu answers on QMP. Its host bridges have HDM decoders
#   (hdm_for_passthrough=on), so a host bridge can have more than one
#   region. Its cxl-downstream ports can hot-remove devices.
# - Qemu has the local CXL memory device of the topology (cxl_memdev0,
#   serial 0xc100e2e1), unplugged, and the empty pool slots for hotplugging
#   pool devices. The serial number tells the kind of a device. 0xc100.... is
#   a boot-time device of one VM, 0xc1ae.... is a shared pool device and
#   0xc1ee.... is an unshared pool device.
# - The VM sees no CXL memory devices.
#
# The function dra-vm-check in dra.source.sh does these checks.
#
# The topologies n4-cxl-shared-0, n4-cxl-shared-1 and n4-cxl-shared-2 have
# the same pool slots, so their VMs can share the same CXL memory devices.
# They differ only in the size of the local device. It is 256M in
# n4-cxl-shared-0 and n4-cxl-shared-1, and 1G in n4-cxl-shared-2.
#
# To hot-remove a device and plug it in again, qemu needs the patches in
# docs/memory/cxl/e2e.md. When you create the VM, pass the patched qemu, for
# instance:
#   qemu_bin=/path/to/qemu-system-x86_64 \
#     ./run_tests.sh memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/test00-up
#
# Then build the Kubernetes cluster of the n4-cxl-shared-2 tests with three
# nodes. This VM (VM2) is the control plane. The VMs of n4-cxl-shared-1 (VM1)
# and n4-cxl-shared-0 (VM0) are workers. Pods run on every node, because
# there is no control-plane taint. The nodes talk over the VM network
# "cxl-pool" (vm_network.var.sh).
#
# Create VM1 and VM0 first with test00-up of n4-cxl-shared-1 and
# n4-cxl-shared-0. This test keeps a cluster that already has this shape. It
# rebuilds any other cluster, which takes minutes. This is the only test that
# changes the shape of a cluster. The other tests of n4-cxl-shared-2 only
# check the shape (pool-cluster-require). They fail at once if the cluster is
# missing.

if [[ "$distro" != *"fedora"* ]]; then
    echo "Test verdict: SKIP (this test runs only on fedora)"
    exit 0
fi

dra-vm-check

echo "### the cluster: VM2 (this VM) control plane, VM1 and VM0 workers"
VM0="$POOL_VM0_DIR"
VM1="$POOL_VM1_DIR"
VM2="$OUTPUT_DIR"
vmdir-up "$VM1" "create VM1 first: ./run_tests.sh memory.test-suite/dra-driver-cxl/n4-cxl-shared-1/test00-up"
vmdir-up "$VM0" "create VM0 first: ./run_tests.sh memory.test-suite/dra-driver-cxl/n4-cxl-shared-0/test00-up"
# Stop the pool controllers of earlier tests first. They are systemd units
# on VM2 and they use the cluster. They must not run while the cluster is
# rebuilt.
vm-command "systemctl stop '$DRA_CONTROLLER_UNITS_GLOB' 2>/dev/null; systemctl reset-failed '$DRA_CONTROLLER_UNITS_GLOB' 2>/dev/null; true" ||
    command-error "cannot stop the pool controllers"
vm-k8s-reinit "$VM2 $VM1 $VM0"
vm-command "kubectl get nodes -o wide" || command-error "cannot list the nodes of the cluster"
