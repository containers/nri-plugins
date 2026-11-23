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
#     ./run_tests.sh memory.test-suite/dra-driver-cxl/n4-cxl-shared-0/test00-up
#
# This VM (VM0) is the second worker of the Kubernetes cluster of the
# n4-cxl-shared-2 tests. Test00-up of n4-cxl-shared-2 builds that cluster.
# This test only checks the VM and leaves the cluster as it is.
#
# Pool A is the pool server of most tests. It connects to VM1 and VM2 only.
# Test19-many-pools connects VM0 to pool B and to pool C. Pool C reaches
# every VM.

if [[ "$distro" != *"fedora"* ]]; then
    echo "Test verdict: SKIP (this test runs only on fedora)"
    exit 0
fi

dra-vm-check

echo "### Kubernetes role of the VM, left as it is"
echo "$(basename "$OUTPUT_DIR"): $(vm-k8s-shape "$OUTPUT_DIR")"
