# Model-based reliability test of the CXL DRA driver and the pool
# controllers with gofmbt (contract.txt).
#
# The test uses the cluster of test19-many-pools (three nodes, three pool
# servers, three pool controllers). It attaches the local memdev of every
# VM. A model chooses the steps of a long run. The model is the Go program
# mbt-cxl in model/. The test builds it with the gofmbt version in
# model/go.mod. The steps are:
# - Create, delete and crash pods with every kind of CXL memory: unshared
#   and shared pool devices in numa and dax mode, read-only shares, local
#   slices, steering, leases and no claim. The pods write and read data.
# - Write, read, hold and wipe persistent pool devices (amendments
#   A22-A27): a block writer, erofs readers (direct and cached), read-only
#   block readers, and persistent leases of block and fs.
# - Inject the faults that the driver must survive. Kill the driver in
#   place or restart it, also at a chosen point of a persistent Prepare.
#   Kill, start and restart a pool controller. Restart a pool server on its
#   state, and restart kubelet and containerd. With MBT_REBOOT, reboot a
#   worker node.
# After the steps that change the cluster, a "settle" observes the cluster. It
# looks at the pods, the claims, the pool attachments, the CXL devices of the
# VMs, the driver state files, the CDI specs and the cpusets of the containers.
# The model compares the observation with its prediction. contract.txt
# describes the actions, the protocol and the observations. A failure stops the
# run. The steps are in mbt-steps.txt, so MBT_REPLAY can replay them.
#
# This test is long, so run_tests.sh skips it unless skip_long_tests=no.
#
# Modes (MBT_MODE):
#   online   mbt-cxl runs as a coprocess and sends one step at a time. It
#            plans the next step meanwhile (default).
#   replay   as online, but with the steps of MBT_REPLAY (an mbt-steps.txt)
#   offline  runs the steps and predictions of MBT_SCRIPT, a code.gen.sh
#            from "mbt-cxl generate". "mbt-cxl check" checks them.
#
# Parameters, set in the environment of run_tests.sh (contract 8):
#   MBT_SEED          random seed (default: time-based)
#   MBT_DURATION      length of the run (20m)
#   MBT_STEPS         maximum number of steps (0: no limit)
#   MBT_DEPTH         search depth of the planner (3)
#   MBT_PROFILE       slot profile (fullp)
#   MBT_UNSETTLED     operations in flight before a forced settle (3)
#   MBT_SETTLE_TIMEOUT  seconds that a settle may take (180)
#   MBT_POLL          seconds between settle observations (3). The model
#                     does not use it.
#   MBT_AVOID         verbs or verb:arg that the model leaves out
#   MBT_FENCING       the fencing mode of the drivers (amendments A36,
#                     A37):
#                       allowed-mems  the driver default
#                       none          the driver configuration has
#                                     "defaults: {container: {fencing: none}}"
#                       switch        the default. The drivers start in
#                                     allowed-mems. The model may switch
#                                     the mode of every driver with the step
#                                     fencing-switch.
#                     An empty MBT_FENCING means allowed-mems.
#                     The model gets --fencing=MODE. A replay and an offline
#                     run take the mode from the header of MBT_REPLAY or
#                     MBT_SCRIPT. If MBT_FENCING is set, it must match the
#                     header, or the test fails.
#   MBT_REBOOT        how the verb node-reboot reboots vm0 and vm1 (rules
#                     A41-A44):
#                       guest   a guest reboot with systemctl reboot. Qemu
#                               keeps running with its devices.
#                       qemu    a restart of the qemu process. This is a
#                               power cycle. Afterwards the pool
#                               controllers attach their devices again and
#                               the executor attaches the local memdev.
#                       empty   no reboot (default)
#                     A reboot step takes far longer than any other step.
#                     The model gets --reboot=MODE. A replay and an offline
#                     run take the mode from the header of their file, as
#                     for MBT_FENCING. An empty MBT_REBOOT must match the
#                     header too. The mode guest needs a qemu whose
#                     cxl-type3 device resets its CXL DVSEC at a guest
#                     reset (ct3d_reset_device_dvsec in
#                     hw/mem/cxl_type3.c) in the qemu processes of vm0 and
#                     vm1. The test checks this at the start.
#   MBT_STALL_WINDOW  --stall-window of the model (A28). Default: the
#                     default of the model, 6m.
#   MBT_REPLAY, MBT_SCRIPT  the input files of the modes replay and offline
#   MBT_ARGS          more flags of mbt-cxl, for instance
#                     "--plan-ahead=false"
# Parameters of the executor only:
#   MBT_TRACE         1: collect the dra-trace of every component, 0: none
#   MBT_OBS_KEEP      number of observations kept in mbt-obs/ (30)
#   MBT_BIN           a generator to use instead of the model
#   MBT_KILLAT_TIMEOUT  seconds until a driver-kill-at watcher gives up (60)
#   MBT_REBOOT_WAIT   seconds that node-reboot waits for ssh with a new
#                     boot id (180)
#   MBT_LEASE_PUT_WAIT  time that lease-put of persistent leases waits for
#                     Released (20s)
#
# Persistent pool devices (A22): pool-c has c-pmem0 (256Mi, shared,
# 0xc1ae2002) and c-pmem1 (256Mi, exclusive, 0xc1ee2002) in every profile.
# Their backing files are new every time, because the test removes them
# before the server starts and at the end. The files use host RAM. The
# settle observation reads the device content from these files ("pdevs").
# The pods write and read the devices with pmem-rw.py and the erofs
# template hello.erofs.hex. Both are in the ConfigMap tools at /tools. So
# the test needs no mkfs.erofs and builds no image.
#
# Output in the test output directory:
#   mbt-steps.txt      the steps, for MBT_REPLAY
#   mbt-cxl.log        the log of the generator
#   mbt-fail.txt       the report of the generator about a failure
#   mbt-exec.log       every command of every step with its output
#   mbt-times.tsv, mbt-obs-times.tsv  the duration of each step and of each
#                      observation
#   mbt-obs/           the last observations and fail-N.json
#   trace.txt, trace-summary.txt  dra-trace
# The output also has what test19 leaves.
#
# Before this test, run test00-up of n4-cxl-shared-1, -0 and -2, and build
# fake-cxl-pool and the driver image (see test19-many-pools).

if [[ "$distro" != *"fedora"* ]]; then
    echo "Test verdict: SKIP (this test runs only on fedora)"
    exit 0
fi

MBT_MODE="${MBT_MODE:-online}"
MBT_SEED="${MBT_SEED:-$(date +%s)}"
MBT_DURATION="${MBT_DURATION:-20m}"
MBT_STEPS="${MBT_STEPS:-0}"
MBT_DEPTH="${MBT_DEPTH:-3}"
MBT_PROFILE="${MBT_PROFILE:-fullp}"
MBT_UNSETTLED="${MBT_UNSETTLED:-3}"
MBT_AVOID="${MBT_AVOID:-}"
MBT_REPLAY="${MBT_REPLAY:-}"
MBT_SCRIPT="${MBT_SCRIPT:-}"
MBT_TRACE="${MBT_TRACE:-1}"
NUMA_NODE_HB0=2   # the NUMA node of the CXL memory under host bridge 0 (local memdev, pool-a, pool-b)
NUMA_NODE_HB1=3   # and under host bridge 1 (pool-c)

case "$MBT_MODE" in
    online) ;;
    replay) [ -f "$MBT_REPLAY" ] || error "MBT_MODE=replay needs MBT_REPLAY, a file of steps (mbt-steps.txt), not '$MBT_REPLAY'";;
    offline) [ -f "$MBT_SCRIPT" ] || error "MBT_MODE=offline needs MBT_SCRIPT, a code.gen.sh of mbt-cxl generate, not '$MBT_SCRIPT'";;
    *) error "MBT_MODE is $MBT_MODE: online, replay or offline";;
esac
# The fencing mode (A36) and the reboot variant (A41) configure both the
# cluster and the model. In the cluster they set the driver configuration
# and the node-reboot verb. A replay and an offline run take both from the
# header of their file (MBT_REPLAY, MBT_SCRIPT). If the user sets
# MBT_FENCING or MBT_REBOOT, the value must match the header. Otherwise
# the test fails here. An empty value is a value too: MBT_FENCING= means
# allowed-mems, and MBT_REBOOT= means no reboot. The model refuses such a
# contradiction as well. To run a file in another mode, edit its header. A
# file without a header has no mode, so the test uses MBT_FENCING and
# MBT_REBOOT or their defaults.
mbt_mode_file=""
case "$MBT_MODE" in
    replay) mbt_mode_file=$MBT_REPLAY;;
    offline) mbt_mode_file=$MBT_SCRIPT;;
esac
if [ -n "$mbt_mode_file" ] && grep -q '^# --' "$mbt_mode_file"; then
    hdr_fencing=$(mbt-header-mode "$mbt_mode_file" fencing) ||
        error "the header of $mbt_mode_file has no --fencing: not a file of this mbt-cxl"
    hdr_reboot=$(mbt-header-mode "$mbt_mode_file" reboot) ||
        error "the header of $mbt_mode_file has no --reboot: not a file of this mbt-cxl"
    [ -z "${MBT_FENCING+x}" ] || [ "${MBT_FENCING:-allowed-mems}" == "$hdr_fencing" ] ||
        error "MBT_FENCING=$MBT_FENCING, but $mbt_mode_file is of --fencing $hdr_fencing: unset MBT_FENCING, or edit the header of the file"
    [ -z "${MBT_REBOOT+x}" ] || [ "$MBT_REBOOT" == "$hdr_reboot" ] ||
        error "MBT_REBOOT='$MBT_REBOOT', but $mbt_mode_file is of --reboot='$hdr_reboot': unset MBT_REBOOT, or edit the header of the file"
    MBT_FENCING=$hdr_fencing MBT_REBOOT=$hdr_reboot
    echo "mbt: the header of $mbt_mode_file: --fencing $MBT_FENCING --reboot='$MBT_REBOOT'"
fi
MBT_FENCING="${MBT_FENCING-switch}"
MBT_FENCING="${MBT_FENCING:-allowed-mems}"
case "$MBT_FENCING" in
    allowed-mems|switch) MBT_FENCING_START=allowed-mems;;
    none)
        MBT_FENCING_START=none
        # Add the node default of every container to the driver
        # configuration that dra-install gives to Helm (dra-helm-values).
        # Keep the rest of the configuration.
        ! grep -q '^defaults:' <<< "$DRA_DRIVER_CONFIG" ||
            error "MBT_FENCING=none: DRA_DRIVER_CONFIG has defaults already: $DRA_DRIVER_CONFIG"
        DRA_DRIVER_CONFIG+="${DRA_DRIVER_CONFIG:+
}defaults: {container: {fencing: none}}";;
    *) error "MBT_FENCING is $MBT_FENCING: allowed-mems, none or switch";;
esac
MBT_FENCING_RUN=$MBT_FENCING
MBT_REBOOT="${MBT_REBOOT:-}"
case "$MBT_REBOOT" in
    ""|guest|qemu) ;;
    *) error "MBT_REBOOT is $MBT_REBOOT: guest, qemu or empty (no node-reboot)";;
esac
MBT_REBOOT_RUN=$MBT_REBOOT
echo "### mbt: mode $MBT_MODE, seed $MBT_SEED, duration $MBT_DURATION, steps $MBT_STEPS, profile $MBT_PROFILE, depth $MBT_DEPTH, fencing $MBT_FENCING, reboot ${MBT_REBOOT:-none}"

echo "### 0: the generator"
# Build the model before the cluster setup, so a model that does not
# build stops the test at once.
if [ -n "$MBT_BIN" ]; then
    echo "MBT_BIN is set: the generator is $MBT_BIN"
else
    # The model is a module of its own (model/go.mod). Build it without
    # the go.work file of the main module.
    host-command "cd $(printf %q "$TEST_DIR/model") && GOWORK=off go build -o $(printf %q "$TEST_OUTPUT_DIR/mbt-cxl") . && go version -m $(printf %q "$TEST_OUTPUT_DIR/mbt-cxl") | grep -w github.com/askervin/gofmbt" ||
        command-error "cannot build the model in $TEST_DIR/model"
    MBT_BIN="$TEST_OUTPUT_DIR/mbt-cxl"
fi
[ -x "$MBT_BIN" ] || error "the generator $MBT_BIN is not executable"
echo "the generator: $MBT_BIN"

echo "### 0: preconditions: one cluster, VM2 control plane, VM1 and VM0 workers (test00-up)"
pool-cluster-require

VM0="$POOL_VM0_DIR"    # worker, the rack of pool-b
VM1="$POOL_VM1_DIR"    # worker, the rack of pool-a
VM2="$OUTPUT_DIR"      # control plane, the rack of pool-a, the VM of this test
VMS=("$VM2" "$VM1" "$VM0")
POOLS=(pool-a pool-b pool-c)
declare -A POOL_HOSTS=([pool-a]="$VM1 $VM2" [pool-b]="$VM0" [pool-c]="$VM0 $VM1 $VM2")
declare -A POOL_CONTROL=([pool-a]=qmp [pool-b]=qmp [pool-c]=hmp)
declare -A POOL_BRIDGE=([pool-a]=cxlhb0 [pool-b]=cxlhb0 [pool-c]=cxlhb1)
# The pool server that knows the local memdev of each VM. Only pool-a and
# pool-b have local devices. Each VM is cabled to one of them.
declare -A LOCAL_SERVER=(["$VM2"]=pool-a ["$VM1"]=pool-a ["$VM0"]=pool-b)

echo "### 0: preconditions: patched qemu, hdm_for_passthrough=on, CONFIG_FS_DAX in the three VMs"
pool-vm-require "$VM2" "$(basename "$TOPOLOGY_DIR")"
pool-vm-require "$VM1" n4-cxl-shared-1
pool-vm-require "$VM0" n4-cxl-shared-0
if [ "$MBT_REBOOT" == guest ]; then
    echo "### 0: preconditions: MBT_REBOOT=guest: the qemu of vm1 and vm0 resets the CXL DVSEC at a guest reset"
    mbt-qemu-fixed-require "$VM1" "$VM0"
fi
echo "### 0: preconditions: the kernel features of persistent pool devices (pmem, fsdax, erofs, loop) in the three VMs"
for vm in "${VMS[@]}"; do
    mbt-kernel-require "$vm"
done

echo "### 0: preconditions: cxl, daxctl and cxl-dump in the VMs, no CXL memory devices"
for vm in "${VMS[@]}"; do
    pool-vm-tools-install "$vm"
done
for vm in "${VMS[@]}"; do
    pool-vm-reset "$vm"
    pool-cxl-dump "$vm" no-devices
    cxl-assert 'memdevs == [] and regions == [] and endpoints == []'
    dra-memmap-on-memory-off "$vm"
done

echo "### 0: preconditions: three pool servers on the host"
pool-server-start --name pool-a --hosts "$VM1 $VM2" --index 0 --slots "*hb0" "
  - name: a-pooled0
    size: 512Mi
    shared: false
    serial: ${MBT_POOLED_SERIAL[a]}
  - name: a-shared0
    size: 256Mi
    shared: true
    serial: ${MBT_SHARED_SERIAL[a]}"
pool-server-start --name pool-b --port 9910 --hosts "$VM0" --index 1 --slots "*hb0" "
  - name: b-pooled0
    size: 512Mi
    shared: false
    serial: ${MBT_POOLED_SERIAL[b]}
  - name: b-shared0
    size: 256Mi
    shared: true
    serial: ${MBT_SHARED_SERIAL[b]}"
# The persistent devices of pool-c start fresh, with no data and no
# labels. The server creates missing files as zeros. It never rewrites
# existing files.
mbt-pdev-files-remove "$MBT_PDEV_DIR" c-pmem0 c-pmem1
pool-server-start --name pool-c --port 9911 --hosts "$VM0 $VM1 $VM2" --index 2 --control hmp --slots "*hb1" --local-devices no "
  - name: c-shared0
    size: 256Mi
    shared: true
    serial: ${MBT_SHARED_SERIAL[c]}
  - name: c-pooled0
    size: 256Mi
    shared: false
    serial: ${MBT_POOLED_SERIAL[c]}
  - name: c-pmem0
    size: 256Mi
    shared: true
    persistent: true
    serial: ${MBT_PMEM_SERIAL[c]}
  - name: c-pmem1
    size: 256Mi
    shared: false
    persistent: true
    serial: ${MBT_XPMEM_SERIAL[c]}"
# Until dra-install sets its own trap (mbt-exit-trap), this trap removes
# the device files too.
trap 'pool-cleanup; mbt-pdev-files-remove "$MBT_PDEV_DIR" c-pmem0 c-pmem1' EXIT
mbt-pdev-files c-pmem0 c-pmem1
for pool in "${POOLS[@]}"; do
    want=""
    for vm in ${POOL_HOSTS[$pool]}; do
        want+="'$(basename "$vm")', "
    done
    pool-host-client --pool "$pool" -o json hosts || command-error "cannot list the hosts of $pool"
    pool-assert "$COMMAND_OUTPUT" "sorted(h['name'] for h in j) == sorted([$want])"
    pool-assert "$COMMAND_OUTPUT" "all(h.get('control') == '${POOL_CONTROL[$pool]}' and h.get('state') == 'running' for h in j)"
    pool-assert "$COMMAND_OUTPUT" "all(len(h['slots']) == 4 and all(s['hostBridge'] == '${POOL_BRIDGE[$pool]}' for s in h['slots']) for h in j)"
done
pool-client-install "$VM2" "$VM1" "$VM0"

echo "### 0: preconditions: three pool controllers, the driver on every node"
dra-build
# dra-install uses mbt-exit-trap as its EXIT trap. The trap stops the
# generator and brings the controllers and drivers back. Then it runs the
# usual dra-cleanup and pool-cleanup.
DRA_EXIT_TRAP=mbt-exit-trap
mbt-setup-ids "$VM2" "$VM1" "$VM0"
dra-install
[ "${DRA_CONTROLLER_UNITS[*]}" == "${MBT_POOL_UNIT[a]} ${MBT_POOL_UNIT[b]} ${MBT_POOL_UNIT[c]}" ] ||
    error "dra-install started the controllers ${DRA_CONTROLLER_UNITS[*]}, expected one per pool"
vmdir-command "$VM2" "systemctl is-active ${DRA_CONTROLLER_UNITS[*]}" ||
    command-error "the pool controllers do not all run"
for p in "${MBT_POOL_IDS[@]}"; do
    vmdir-command "$VM2" "journalctl --no-pager -o cat -u ${MBT_POOL_UNIT[$p]} | grep -m1 -F 'pool ${MBT_POOL_SERVER[$p]} (from the server)'" ||
        command-error "${MBT_POOL_UNIT[$p]} did not take the pool name ${MBT_POOL_SERVER[$p]} from its server"
done
echo "### 0: the fencing mode of every driver: $MBT_FENCING_START (MBT_FENCING=$MBT_FENCING)"
mbt-fencing-check "$MBT_FENCING_START"
trap 'echo "mbt: SIGTERM"; exit 143' TERM

echo "### 0: the local memdev of every VM, attached by the server that knows it"
for vm in "${VMS[@]}"; do
    dra-local-device --pool "${LOCAL_SERVER[$vm]}" "$vm"
    [ "$DRA_LOCAL_SERIAL" == "$MBT_LOCAL_SERIAL" ] ||
        error "the local memdev of $(vmdir-label "$vm") is $DRA_LOCAL_SERIAL, expected $MBT_LOCAL_SERIAL"
done
LOCAL_BLOCKS=$(mbt-local-blocks) ||
    error "a node does not publish the local memdev memdev-${MBT_LOCAL_HEX,,} with its capacity in its cxl.nri.io ResourceSlice"
echo "local memdevs in blocks of $MBT_LOCAL_SIZE: $LOCAL_BLOCKS"

echo "### 0: images, tools, claim templates, the observer"
for vm in "${VMS[@]}"; do
    dra-pull-images "$vm" "$DRA_TOOLS_IMAGE" "$DRA_COMPANION_IMAGE"
done
dra-tools-install "$VM2" "pmem-rw.py=$TEST_DIR/pmem-rw.py" "hello.erofs.hex=$TEST_DIR/hello.erofs.hex"
mbt-templates-apply
vmdir-command "$VM2" "kubectl get resourceclaimtemplates -n $DRA_NS" ||
    command-error "cannot list the ResourceClaimTemplates"
mbt-observer-install "$VM2" "$VM1" "$VM0"
mbt-observe 0 1
echo "a settle observation took ${MBT_OBS_SECONDS} s ($(wc -c < "$MBT_OBS_FILE") bytes): $MBT_OBS_FILE"
dra-py assert "$MBT_OBS" "j['errors'] == [] and j['pods'] == [] and all(j['vms'][v] and j['vms'][v]['errors'] == [] for v in ('vm0', 'vm1', 'vm2'))" ||
    error "the first observation has errors or pods: $(head -c 2000 "$MBT_OBS_FILE")"
# The persistent devices must be fresh. No VM may have a trace of an
# earlier run, such as a pmem region, a node mount, a lease bind or a loop
# device over pmem.
dra-py assert "$MBT_OBS" "all(j['pdevs'][d]['lsa'] == 'zero' and not j['pdevs'][d]['pfn'] for d in ('c-pmem0', 'c-pmem1')) and all(j['vms'][v][k] == [] for v in ('vm0', 'vm1', 'vm2') for k in ('pmem', 'fsMounts', 'leaseBinds', 'loops'))" ||
    error "the first observation has persistent devices that are not fresh, or pmem regions, mounts or loop devices: $(head -c 2000 "$MBT_OBS_FILE")"
[ "$MBT_TRACE" == 0 ] || dra-trace-start "$VM2" "$VM1" "$VM0"

echo "### 0: the kube-scheduler, whose requeueing the stall window of A19/A28 follows"
sched=$(vmdir-command-q "$VM2" "p=\$(kubectl get pods -n kube-system -l component=kube-scheduler -o jsonpath='{.items[0].metadata.name}')
echo \"image \$(kubectl get pod -n kube-system \$p -o jsonpath='{.spec.containers[0].image}')\"
echo \"version \$(kubectl logs -n kube-system \$p 2>/dev/null | grep -m1 -o 'Starting Kubernetes Scheduler.*version=[^ ]*' | sed 's/.*version=//')\"") ||
    echo "WARNING: cannot read the kube-scheduler of the cluster: $sched"
echo "kube-scheduler: $(tr '\n' ' ' <<< "$sched")"
echo "mbt: stall window: ${MBT_STALL_WINDOW:-the default of the model}"

echo "### 1: the run"
export MBT_OUT="$TEST_OUTPUT_DIR"
# Flags of the model: the MBT_* parameters, the facts of the cluster and
# MBT_ARGS. For the model flags, the header of a replayed file wins over
# the MBT_* parameters. The model says so on its stderr (A16). The
# fencing mode and the reboot variant of the header are already the mode
# of the run.
MBT_FLAGS=()
if [ "$MBT_MODE" == replay ]; then
    hdr_blocks=$(sed -n 's/^# .*--local-blocks[ =]\([^ ]*\).*/\1/p' "$MBT_REPLAY" | head -n 1)
    [ -z "$hdr_blocks" ] || [ "$hdr_blocks" == "$LOCAL_BLOCKS" ] ||
        echo "WARNING: $MBT_REPLAY was recorded with --local-blocks $hdr_blocks, the cluster has $LOCAL_BLOCKS: the replay may diverge"
    hdr_stall=$(sed -n 's/^# .*--stall-window[ =]\([^ ]*\).*/\1/p' "$MBT_REPLAY" | head -n 1)
    [ -z "$hdr_stall" ] || [ "$(mbt-duration-seconds "$hdr_stall")" == "$(mbt-duration-seconds "${MBT_STALL_WINDOW:-6m}")" ] ||
        echo "WARNING: $MBT_REPLAY was recorded with --stall-window $hdr_stall, this run has ${MBT_STALL_WINDOW:-the default}: the replay may diverge"
fi
MBT_FLAGS+=(
    --seed="$MBT_SEED"
    --depth="$MBT_DEPTH"
    --profile="$MBT_PROFILE"
    --unsettled="$MBT_UNSETTLED"
    --fencing="$MBT_FENCING"
    --reboot="$MBT_REBOOT"
    --duration="$MBT_DURATION"
    --steps="$MBT_STEPS"
    --settle-timeout="${MBT_SETTLE_TIMEOUT}s"
    --local-blocks="$LOCAL_BLOCKS"
    --numa-node-hb0="$NUMA_NODE_HB0"
    --numa-node-hb1="$NUMA_NODE_HB1"
    --out="$TEST_OUTPUT_DIR"
)
[ -z "$MBT_AVOID" ] || MBT_FLAGS+=(--avoid="$MBT_AVOID")
# The stall window depends on the cluster's kube-scheduler. Use the
# model's default or the user's value.
[ -z "${MBT_STALL_WINDOW:-}" ] || MBT_FLAGS+=(--stall-window="$MBT_STALL_WINDOW")
# Split MBT_ARGS into words. They are more flags of mbt-cxl, for
# instance --plan-ahead=false.
read -r -a words <<< "${MBT_ARGS:-}"
MBT_FLAGS+=("${words[@]}")
case "$MBT_MODE" in
    online) mbt-online online "${MBT_FLAGS[@]}";;
    replay) mbt-online online --replay="$MBT_REPLAY" "${MBT_FLAGS[@]}";;
    offline) mbt-offline "$MBT_SCRIPT";;
esac
echo "### mbt: $(( $(wc -l < "$MBT_TIMES") - 1 )) steps, $(( $(wc -l < "$MBT_OBS_TIMES") - 1 )) observations; times in $MBT_TIMES and $MBT_OBS_TIMES"

echo "### 2: teardown: every pod deleted, every device back"
mbt-teardown
for vm in "${VMS[@]}"; do
    pool-vm-monitor "$vm" "info qtree -b" | grep -c 'dev: cxl-type3' | grep -qx 1 ||
        error "qemu of $(vmdir-label "$vm") does not have exactly its local CXL memory device: $(pool-vm-monitor "$vm" "info qtree -b" | grep -c 'dev: cxl-type3') devices"
done
if [ -n "$DRA_TRACE_RUNNING" ]; then
    dra-trace-stop
    dra-trace-summary > /dev/null
fi

echo "### cleanup"
dra-cleanup
for vm in "${VMS[@]}"; do
    dra-local-detach --pool "${LOCAL_SERVER[$vm]}" "$vm"
done
pool-cleanup
mbt-pdev-files-remove "$MBT_PDEV_DIR" c-pmem0 c-pmem1
trap - EXIT
trap - TERM
for port in "$POOL_PORT" 9910 9911; do
    pool-port-busy "$port" && error "port $port is still busy after stopping the servers"
done
for vm in "${VMS[@]}"; do
    pool-vm-assert-no-cxl-devices "$vm"
done
[ "$MBT_TRACE" == 0 ] || echo "trace: $TEST_OUTPUT_DIR/trace.txt, summary: $TEST_OUTPUT_DIR/trace-summary.txt"
echo "mbt: steps $TEST_OUTPUT_DIR/mbt-steps.txt, executor log $MBT_EXEC_LOG, generator log $MBT_LOG"
