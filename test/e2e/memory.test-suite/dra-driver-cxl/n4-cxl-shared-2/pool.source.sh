# Helpers for testing CXL memory pooling and sharing with fake-cxl-pool
# (scripts/testing/fake-cxl-pool) in the VMs of n4-cxl-shared-0,
# n4-cxl-shared-1 and n4-cxl-shared-2.
#
# fake-cxl-pool-server runs on the host, next to qemu. It hotplugs CXL
# memory devices into running VMs over their QMP (or HMP) sockets. Tests
# run fake-cxl-pool-client in the VMs.
#
# A test runs against the VM of n4-cxl-shared-2 (vm-command, "VM2"). From
# the host, it drives the VMs of n4-cxl-shared-1 ("VM1") and
# n4-cxl-shared-0 ("VM0") over ssh. The VMs reach the host at
# 192.168.76.2, the slirp gateway. They reach each other only over their
# VM network "cxl-pool" (vm_network.var.sh).
#
# Over that network the VMs form one Kubernetes cluster of three nodes.
# VM2 is the control plane. VM1 and VM0 are workers. Test00-up of
# n4-cxl-shared-2 makes the cluster (vm-k8s-reinit). The other tests only
# check it (pool-cluster-require).
#
# A pool server is one CXL memory pool appliance, connected to some of the
# VMs. Most tests start the server with pool-server-start without
# options. This server connects to VM1 and VM2 only (pool A of
# test19-many-pools). VM0 is a node that it cannot reach. A test can start
# several servers (pool-server-start --name ...). Each server has its own
# port, devices, pool directory and VMs. The dra-install helper runs a
# pool controller for each server.
#
# The helpers that work on any VM take the output directory of the VM,
# VMDIR: $OUTPUT_DIR for VM2, $POOL_VM1_DIR for VM1, $POOL_VM0_DIR for VM0.
# The commands in the VMs are those of lib/k8s.bash (vmdir-*). The labels
# of the VMs are vm, vm1 and vm0.

POOL_SRC_DIR="$nri_resource_policy_src/scripts/testing/fake-cxl-pool"
POOL_BIN_DIR="$POOL_SRC_DIR/bin"
POOL_DIR="/tmp/fake-cxl-pool"                   # pool of device backing files of the default server
POOL_PORT="${FAKE_CXL_POOL_PORT:-9909}"         # the port of a server without --port
POOL_URL="http://127.0.0.1:$POOL_PORT"          # the first server, seen from the host
POOL_GUEST_URL="http://192.168.76.2:$POOL_PORT" # the first server, seen from the VMs
POOL_DEFAULT_NAME="fake-cxl-pool"               # the name of a server without --name
POOL_VM2_DIR="$OUTPUT_DIR"
POOL_VM2_NAME="$VM_HOSTNAME"
# The VMs of n4-cxl-shared-1 and -0 with the same distro and runtime as
# this one.
POOL_VM1_DIR="${POOL_VM1_DIR:-$(dirname "$OUTPUT_DIR")/n4-cxl-shared-1${VM_HOSTNAME#"$(basename "$TOPOLOGY_DIR")"}}"
POOL_VM1_NAME="$(basename "$POOL_VM1_DIR")"
POOL_VM0_DIR="${POOL_VM0_DIR:-$(dirname "$OUTPUT_DIR")/n4-cxl-shared-0${VM_HOSTNAME#"$(basename "$TOPOLOGY_DIR")"}}"
POOL_VM0_NAME="$(basename "$POOL_VM0_DIR")"
# shellcheck disable=SC2034 # the map of lib/k8s.bash, see vmdir-label
VMDIR_LABELS+=(["$POOL_VM2_DIR"]=vm ["$POOL_VM1_DIR"]=vm1 ["$POOL_VM0_DIR"]=vm0)
# The pid and the log of the first server that pool-server-start started.
# The URLs above are the URLs of this server.
POOL_SERVER_PID=""
POOL_SERVER_LOG=""
# Every server that pool-server-start started. POOL_SERVERS has their names
# in start order. The other arrays have, by name, their pids, ports, logs
# and VMs (VMDIRs separated by spaces).
POOL_SERVERS=()
declare -A POOL_SERVER_PIDS=()
declare -A POOL_SERVER_PORTS=()
declare -A POOL_SERVER_LOGS=()
declare -A POOL_SERVER_HOSTS=()
POOL_BUILT=""                                   # pool-server-start built fake-cxl-pool
# The EXIT trap that pool-server-start sets. Empty means pool-cleanup.
POOL_EXIT_TRAP=""
POOL_DEVICE_DATA=""                             # pool-device-files: the backing file of a device
POOL_DEVICE_LSA=""                              # and its label storage area file

pool-vm-dir() {
    # Usage: pool-vm-dir VMNAME
    #
    # Print the output directory of the VM VMNAME, the host name that
    # fake-cxl-pool uses. Return 1 if the name is unknown.
    case "$1" in
        "$POOL_VM2_NAME") echo "$POOL_VM2_DIR";;
        "$POOL_VM1_NAME") echo "$POOL_VM1_DIR";;
        "$POOL_VM0_NAME") echo "$POOL_VM0_DIR";;
        *) return 1;;
    esac
}

pool-vm-qmp() {
    # Usage: pool-vm-qmp VMDIR COMMAND [ARGUMENTS_JSON]
    #
    # Run vm-qmp on the qemu of the VM in VMDIR, through its qmp-e2e.sock.
    # The qmp.sock belongs to fake-cxl-pool-server.
    local vmdir="$1"
    shift
    VM_QMP="$vmdir/qmp-e2e.sock" vm-qmp "$@"
}

pool-vm-monitor() {
    # Usage: pool-vm-monitor VMDIR COMMAND
    #
    # Run vm-monitor on the qemu of the VM in VMDIR.
    VM_MONITOR="(cd \"$1\" && socat STDIO unix-connect:monitor.sock)" vm-monitor "$2"
}

pool-vm-cxl-devices() {
    # Usage: pool-vm-cxl-devices VMDIR
    #
    # Print the number of CXL memory devices (cxl-type3) in the qemu of the
    # VM in VMDIR. Return non-zero, printing nothing, if the monitor does not
    # answer with a device tree. The count must not be read through a pipe
    # into grep, which turns a monitor that does not answer into "no devices".
    local qtree
    qtree=$(pool-vm-monitor "$1" "info qtree -b") || return 1
    grep -q '^ *bus: ' <<< "$qtree" || return 1
    grep -c 'dev: cxl-type3' <<< "$qtree" || true
}

pool-vm-assert-no-cxl-devices() {
    # Usage: pool-vm-assert-no-cxl-devices VMDIR [CONTEXT]
    #
    # Fail the test unless the qemu of the VM in VMDIR has no CXL memory
    # device, that is, every detach has completed in qemu. Fail also if the
    # monitor does not answer. Prefix the failure message with CONTEXT.
    local plugged label
    label=$(vmdir-label "$1")
    plugged=$(pool-vm-cxl-devices "$1") || error "${2:+$2: }cannot read the qemu device tree of $label"
    [ "$plugged" == "0" ] || error "${2:+$2: }qemu of $label still has a CXL memory device"
}

pool-vm-require() {
    # Usage: pool-vm-require VMDIR TOPOLOGY
    #
    # Fail unless the VM in VMDIR, created from TOPOLOGY, can share CXL
    # memory devices with other VMs through fake-cxl-pool. The function
    # checks that:
    # - Its qemu can hot-remove CXL memory devices. This needs the patched
    #   build where cxl-downstream ports have power_controller_present.
    #   Stock qemu cannot delete a device from a cxl-downstream port. So
    #   every detach would leave a zombie device in qemu until it restarts.
    # - Its host bridges have hdm_for_passthrough=on. With this option, a
    #   host bridge can have more than one region.
    # - Its kernel has CONFIG_FS_DAX=y. Without it, dax devices cannot be
    #   mmapped ("vma is not DAX capable"). Devdax is the only safe way to
    #   share memory. Onlining the same memory as system RAM in two VMs
    #   corrupts both.
    local vmdir="$1" topology="$2" name version qemu_bin hb response
    local recreate="recreate the VM: vagrant destroy in $vmdir, remove the directory, and run
  qemu_bin=/path/to/qemu-system-x86_64 ./run_tests.sh memory.test-suite/dra-driver-cxl/$topology/test00-up"
    name="$(basename "$vmdir")"
    version=$(pool-vm-qmp "$vmdir" query-version) ||
        error "QMP query-version failed on $name: $version"
    qemu_bin=$(readlink "/proc/$(vm-qemu-pid "$vmdir" | head -n 1)/exe")
    echo "$name: qemu $qemu_bin: $version"
    response=$(pool-vm-qmp "$vmdir" qom-get '{"path": "/machine/peripheral/cxlsw_ds0_usrp0hb0", "property": "power_controller_present"}')
    [ "$response" == '{"return": true}' ] ||
        error "qemu $qemu_bin of $name cannot hot-remove CXL memory devices: cxl-downstream port has no power_controller_present ($response). A detach would leave a zombie device in qemu. Use the patched qemu (docs/memory/cxl/e2e.md): set QEMU_BIN in $vmdir/env and restart the VM in $vmdir (vagrant halt, wait until vagrant status says stopped, vagrant up --no-provision), or $recreate"
    for hb in cxlhb0 cxlhb1; do
        response=$(pool-vm-qmp "$vmdir" qom-get "{\"path\": \"/machine/peripheral/$hb\", \"property\": \"hdm_for_passthrough\"}")
        [ "$response" == '{"return": true}' ] ||
            error "host bridge $hb of $name has no hdm_for_passthrough=on ($response): one region per host bridge only: $recreate"
    done
    vmdir-command "$vmdir" 'uname -r; grep -x CONFIG_FS_DAX=y /boot/config-$(uname -r)' ||
        error "kernel of $name lacks CONFIG_FS_DAX=y: dax devices cannot be mmapped. The kernel of the topology has it: run test00-up of $topology, or $recreate"
    echo "$name: patched qemu, hdm_for_passthrough=on, CONFIG_FS_DAX=y"
}

pool-vm-tools-install() {
    # Usage: pool-vm-tools-install VMDIR
    #
    # Install cxl, daxctl and numactl in the VM in VMDIR if they are
    # missing. In the test's own VM, also install cxl-dump with
    # cxl-tools-install. In the other VMs, copy the cxl-dump that
    # cxl-tools-install built.
    local vmdir="$1"
    if [ "$vmdir" == "$OUTPUT_DIR" ]; then
        cxl-tools-install
    else
        [ -f "$OUTPUT_DIR/cxl-dump" ] || error "pool-vm-tools-install: run it on the VM of the test first"
        vmdir-put-file "$vmdir" "$OUTPUT_DIR/cxl-dump" /usr/local/bin/cxl-dump
    fi
    vmdir-command-q "$vmdir" "command -v cxl >/dev/null && command -v daxctl >/dev/null && command -v numactl >/dev/null" ||
        vmdir-command "$vmdir" "dnf install -y /usr/bin/cxl daxctl numactl" ||
            command-error "cannot install cxl, daxctl and numactl in $(basename "$vmdir")"
}

pool-cluster-require() {
    # Usage: pool-cluster-require [CLUSTER]
    #
    # Fail the test unless the VMs of CLUSTER are one Kubernetes cluster in
    # shape (vm-k8s-cluster-in-shape). The error message says why not, and
    # that test00-up of n4-cxl-shared-2 makes the cluster. CLUSTER is a
    # cluster in the form that vm-k8s-reinit takes. The default is
    # "$POOL_VM2_DIR $POOL_VM1_DIR $POOL_VM0_DIR". VM2 is the control plane
    # and VM1 and VM0 are workers.
    local cluster="${1:-$POOL_VM2_DIR $POOL_VM1_DIR $POOL_VM0_DIR}" why
    why=$(vm-k8s-cluster-in-shape "$cluster") ||
        error "the cluster \"$(vm-k8s-cluster-names "$cluster")\" is not in shape: ${why:-no reason given}
run memory.test-suite/dra-driver-cxl/n4-cxl-shared-2/test00-up first"
    echo "pool-cluster-require: cluster \"$(vm-k8s-cluster-names "$cluster")\" is in shape"
}

pool-vm-decoders() {
    # Usage: pool-vm-decoders VMDIR
    #
    # Print the CXL ports and endpoints of the VM in VMDIR that have
    # committed HDM decoders, as "portN=COUNT" separated by spaces. Print
    # nothing if there are none. Return non-zero if the function cannot
    # read the VM.
    #
    # COUNT is the port's decoders_committed in the kernel. The decoders
    # 0..COUNT-1 are either committed, or released out of order below a
    # committed one. The latter stay pinned until the committed one is
    # released. A port with a pinned decoder refuses every new region with
    # EBUSY. Without CXL memory devices and regions every count is 0.
    #
    # Decoders that only keep the start and size of a destroyed region in
    # sysfs are not committed. Linux does not clear that bookkeeping of
    # host bridge and switch decoders when it tears a region down. Their
    # registers are zero, and the next region reuses them.
    vmdir-command-q "$1" 'cd /sys/bus/cxl/devices || exit 0
for f in port*/decoders_committed endpoint*/decoders_committed; do
    [ -f "$f" ] || continue
    n=$(cat "$f") || exit 1
    [ "$n" == 0 ] || printf "%s=%s " "${f%%/*}" "$n"
done' | sed 's/ $//'
    return "${PIPESTATUS[0]}"
}

pool-vm-reset() {
    # Usage: pool-vm-reset VMDIR
    #
    # Make sure that the VM in VMDIR has no CXL memory devices, neither in qemu
    # nor in the kernel. It must also have no CXL regions and no committed HDM
    # decoders (pool-vm-decoders). Also disable automatic onlining of
    # hotplugged memory, because onlined shared memory would be system RAM of
    # several VMs at once. If the VM has devices, regions or committed
    # decoders, restart the VM. Then wait until its Kubernetes node is Ready
    # again.
    local vmdir="$1" name plugged guest_devs committed
    name="$(basename "$vmdir")"
    plugged=$(pool-vm-cxl-devices "$vmdir") || error "pool-vm-reset: cannot read the qemu device tree of $name"
    guest_devs=$(vmdir-command-q "$vmdir" "ls /sys/bus/cxl/devices/" | grep -cE '^(mem|region)[0-9]')
    committed=$(pool-vm-decoders "$vmdir") || error "pool-vm-reset: cannot read the CXL decoders of $name"
    if [ "$plugged" != "0" ] || [ "$guest_devs" != "0" ] || [ -n "$committed" ]; then
        echo "pool-vm-reset: $name has $plugged CXL memory devices in qemu, $guest_devs CXL memory devices or regions in the kernel, committed CXL decoders: ${committed:-none}: restarting it"
        vmdir-restart "$vmdir"
        plugged=$(pool-vm-cxl-devices "$vmdir") || error "pool-vm-reset: cannot read the qemu device tree of $name"
        [ "$plugged" == "0" ] || error "pool-vm-reset: $name still has $plugged CXL memory devices after restart"
        committed=$(pool-vm-decoders "$vmdir") || error "pool-vm-reset: cannot read the CXL decoders of $name"
        [ -z "$committed" ] || error "pool-vm-reset: $name still has committed CXL decoders after restart: $committed"
        # The restart keeps the cluster's shape, but the node needs time to
        # become Ready. If the VM is the control plane, the whole cluster
        # needs this time.
        retry-until --timeout 300 --interval 2 --message "node $name Ready after the restart" \
            'vmdir-command-q "$vmdir" "kubectl wait --for=condition=Ready node/$name --timeout=10s" >/dev/null 2>&1' ||
            error "pool-vm-reset: node $name is not Ready after the restart of its VM"
    fi
    echo "pool-vm-reset: $name has no CXL memory devices, regions or committed CXL decoders"
    vmdir-command "$vmdir" "echo offline > /sys/devices/system/memory/auto_online_blocks && cat /sys/devices/system/memory/auto_online_blocks" ||
        command-error "cannot disable automatic onlining of hotplugged memory in $name"
}

pool-cxl-dump() {
    # Usage: pool-cxl-dump VMDIR LABEL
    #
    # Run cxl-dump in the VM in VMDIR and save the output under LABEL. In
    # the other VMs than the test's own, the output file names have the VM's
    # short name after LABEL. For example, cxl-dump.LABEL.vm1.json.
    # Afterwards cxl-assert and cxl-value work on this dump.
    local vmdir="$1" label="$2" suffix
    if [ "$vmdir" == "$OUTPUT_DIR" ]; then
        cxl-dump "$label"
        return 0
    fi
    suffix="$(vmdir-label "$vmdir")"
    pool-cxl-dump-json "$vmdir" "$label" || error "pool-cxl-dump: running cxl-dump in $(basename "$vmdir") failed"
    vmdir-command-q "$vmdir" "grep -s '' /sys/devices/system/memory/block_size_bytes /sys/devices/system/memory/memory*/state; grep -H MemTotal /sys/devices/system/node/node*/meminfo" \
        > "$TEST_OUTPUT_DIR/memory.$label.$suffix.txt"
    echo "cxl-dump $label ($suffix): $(cxl-value 'summary()')"
}

pool-cxl-dump-json() {
    # Usage: pool-cxl-dump-json VMDIR LABEL
    #
    # Save the cxl-dump JSON of the VM in VMDIR under LABEL and set
    # CXL_DUMP_FILE to the file.
    local vmdir="$1" label="$2" json
    if [ "$vmdir" == "$OUTPUT_DIR" ]; then
        cxl-dump-json "$label"
        return
    fi
    json=$(vmdir-command-q "$vmdir" "cxl-dump") || return 1
    CXL_DUMP_FILE="$TEST_OUTPUT_DIR/cxl-dump.$label.$(vmdir-label "$vmdir").json"
    echo "$json" > "$CXL_DUMP_FILE"
}

pool-cxl-wait() {
    # Usage: pool-cxl-wait VMDIR LABEL EXPRESSION [TIMEOUT]
    #
    # Wait until the cxl-dump of the VM in VMDIR matches EXPRESSION, for up
    # to TIMEOUT seconds (default 30). Fail the test if it does not. In the
    # test's own VM this is cxl-wait.
    local vmdir="$1" label="$2" expression="$3" tmo="${4:-30}"
    if [ "$vmdir" == "$OUTPUT_DIR" ]; then
        cxl-wait "$label" "$expression" "$tmo"
        return 0
    fi
    retry-until --timeout "$tmo" --message "cxl-dump in $(vmdir-label "$vmdir"): $expression" \
        'pool-cxl-dump-json "$vmdir" "$label" && cxl-py assert "$expression" >/dev/null' || {
        pool-cxl-dump "$vmdir" "$label"
        error "cxl-dump in $(basename "$vmdir") did not show the expected state in ${tmo}s: $expression"
    }
    pool-cxl-dump "$vmdir" "$label"
}

pool-port-busy() {
    # Usage: pool-port-busy [PORT]
    #
    # Return 0 if something listens on PORT. The default is $POOL_PORT, the
    # port of a server without --port.
    (exec 3<>"/dev/tcp/127.0.0.1/${1:-$POOL_PORT}") 2>/dev/null
}

pool-url() {
    # Usage: pool-url [NAME]
    #
    # Print the URL of the server NAME on the host. The default is the first
    # started server. Return 1 if no such server was started.
    pool-server-url "${1:-}" "127.0.0.1"
}

pool-guest-url() {
    # Usage: pool-guest-url [NAME]
    #
    # Print the URL of the server NAME as the VMs see it. The default is the
    # first started server. Return 1 if no such server was started.
    pool-server-url "${1:-}" "192.168.76.2"
}

pool-server-url() {
    # Usage: pool-server-url NAME ADDRESS
    #
    # Print the URL of the server NAME at ADDRESS. An empty NAME selects the
    # first started server. If this test started no server, print POOL_URL
    # or POOL_GUEST_URL. They can point to a server that the test did not
    # start. Then the test sets POOL_SERVER_PID.
    local name="$1" address="$2"
    if [ -z "$name" ]; then
        if [ "${#POOL_SERVERS[@]}" -eq 0 ]; then
            if [ "$address" == "127.0.0.1" ]; then echo "$POOL_URL"; else echo "$POOL_GUEST_URL"; fi
            return 0
        fi
        name="${POOL_SERVERS[0]}"
    fi
    if [ -z "${POOL_SERVER_PORTS[$name]:-}" ]; then
        echo "pool-url: no server $name, started: ${POOL_SERVERS[*]:-none}" >&2
        return 1
    fi
    echo "http://$address:${POOL_SERVER_PORTS[$name]}"
}

pool-server-first() {
    # Usage: pool-server-first
    #
    # Set POOL_SERVER_PID, POOL_SERVER_LOG, POOL_URL and POOL_GUEST_URL to
    # the values of the first server in POOL_SERVERS. Without servers, clear
    # POOL_SERVER_PID and keep the other variables.
    local first
    if [ "${#POOL_SERVERS[@]}" -eq 0 ]; then
        POOL_SERVER_PID=""
        return 0
    fi
    first="${POOL_SERVERS[0]}"
    POOL_SERVER_PID="${POOL_SERVER_PIDS[$first]}"
    # shellcheck disable=SC2034 # the tests and dra.source.sh read it
    POOL_SERVER_LOG="${POOL_SERVER_LOGS[$first]}"
    POOL_URL="http://127.0.0.1:${POOL_SERVER_PORTS[$first]}"
    POOL_GUEST_URL="http://192.168.76.2:${POOL_SERVER_PORTS[$first]}"
}

pool-server-start() {
    # Usage: pool-server-start [OPTIONS] [DEVICES]
    #
    # Build fake-cxl-pool and start a fake-cxl-pool-server on the host as a
    # pool appliance. DEVICES is the YAML list of the server's static
    # devices, the value of "devices:" in its configuration.
    #
    # Serials follow the server's scheme: 0xc1ae.... for shared and
    # 0xc1ee.... for unshared devices (0xc100.... are the VMs' boot-time
    # devices). With several servers the serials are 0xc1aeP... and
    # 0xc1eeP..., where P is the pool index. So the serials are unique in
    # the cluster. Device names must be unique among the servers of a VM.
    #
    # OPTIONS:
    #   --name NAME        server name, the DRA pool name of its controller
    #                      (default fake-cxl-pool)
    #   --port PORT        port on 127.0.0.1 (default $POOL_PORT: 9909, or
    #                      $FAKE_CXL_POOL_PORT)
    #   --hosts "VMDIR..." the VMs it is connected to (default "$POOL_VM1_DIR
    #                      $POOL_VM2_DIR"): discovery.names, their names
    #   --index P          pool index, one hex digit: serial bases
    #                      0xc1aeP000 and 0xc1eeP000 (default: the server's
    #                      defaults 0xc1ae0000 and 0xc1ee0000)
    #   --control qmp|hmp  discovery.control, the monitor of every VM
    #                      (default: the server's choice, QMP). A VM that
    #                      another server holds over QMP needs hmp.
    #   --slots "PAT..."   discovery.slots, the CXL slots it is connected to
    #                      (path patterns of slot names, default: all)
    #   --local-devices yes|no  discovery.localDevices (default yes)
    #   --dir DIR          the pool directory, of the device backing files
    #                      (default $POOL_DIR, or /tmp/fake-cxl-pool-NAME)
    # The configuration, the state and the log are in $TEST_OUTPUT_DIR. For
    # the default name the files are fake-cxl-pool.yaml,
    # fake-cxl-pool.state.json and fake-cxl-pool-server.log. For other names
    # they are fake-cxl-pool-NAME.yaml, fake-cxl-pool-NAME.state.json and
    # fake-cxl-pool-server-NAME.log. The function removes the state first,
    # so every server starts empty.
    #
    # The server discovers only the VMs of --hosts. So it never connects to
    # the monitors of other VMs on the host. The function fails if a server
    # NAME runs already or if the port is busy, for example because someone
    # else runs a server. Only one server at a time can use a VM's QMP
    # socket.
    #
    # The function sets these variables for the first started server:
    # POOL_SERVER_PID, POOL_SERVER_LOG, POOL_URL and POOL_GUEST_URL. It sets
    # these for every server: POOL_SERVERS, POOL_SERVER_PIDS,
    # POOL_SERVER_PORTS, POOL_SERVER_LOGS and POOL_SERVER_HOSTS.
    #
    # The function sets an EXIT trap (pool-cleanup, or POOL_EXIT_TRAP). The
    # trap detaches the devices that the test left attached and stops the
    # servers.
    local name="$POOL_DEFAULT_NAME" port="$POOL_PORT" hosts="$POOL_VM1_DIR $POOL_VM2_DIR"
    local index="" control="" slots="" local_devices=yes dir=""
    local devices config state log suffix="" names="" vmdir vmdirs=() pat pats=() slot_list="" pid url
    while [ $# -gt 0 ]; do
        case "$1" in
            --name) name="$2"; shift 2;;
            --port) port="$2"; shift 2;;
            --hosts) hosts="$2"; shift 2;;
            --index) index="$2"; shift 2;;
            --control) control="$2"; shift 2;;
            --slots) slots="$2"; shift 2;;
            --local-devices) local_devices="$2"; shift 2;;
            --dir) dir="$2"; shift 2;;
            --*) error "pool-server-start: unknown option $1";;
            *) break;;
        esac
    done
    devices="${1:- []}"
    [[ "$name" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]] ||
        error "pool-server-start: --name $name is not a DNS label (lower-case letters, digits, '-')"
    [[ "$port" =~ ^[0-9]+$ ]] || error "pool-server-start: --port $port is not a port number"
    [ -z "$index" ] || [[ "$index" =~ ^[0-9a-fA-F]$ ]] ||
        error "pool-server-start: --index $index is not one hex digit"
    [ -z "$control" ] || [ "$control" == qmp ] || [ "$control" == hmp ] ||
        error "pool-server-start: --control $control is not qmp or hmp"
    [ "$local_devices" == yes ] || [ "$local_devices" == no ] ||
        error "pool-server-start: --local-devices $local_devices is not yes or no"
    [ -n "$hosts" ] || error "pool-server-start: --hosts is empty"
    [ -z "${POOL_SERVER_PIDS[$name]:-}" ] ||
        error "pool-server-start: the server $name is running already, pid ${POOL_SERVER_PIDS[$name]}"
    if [ "${#POOL_SERVERS[@]}" -eq 0 ] && [ -n "$POOL_SERVER_PID" ]; then
        error "pool-server-start: the server is running already, pid $POOL_SERVER_PID"
    fi
    if [ -z "$POOL_BUILT" ]; then
        host-command "make -C \"$POOL_SRC_DIR\"" || command-error "cannot build fake-cxl-pool"
        POOL_BUILT=1
    fi
    if pool-port-busy "$port"; then
        if [ "$port" == "$POOL_PORT" ]; then
            error "port $port is busy, is another fake-cxl-pool-server running? ($(ss -ltnpH "sport = :$port" 2>/dev/null)) Stop it, or set FAKE_CXL_POOL_PORT"
        fi
        error "port $port of server $name is busy, is another fake-cxl-pool-server running? ($(ss -ltnpH "sport = :$port" 2>/dev/null)) Stop it, or give another --port"
    fi
    if [ "$name" != "$POOL_DEFAULT_NAME" ]; then
        suffix="-$name"
        dir="${dir:-/tmp/fake-cxl-pool-$name}"
    fi
    dir="${dir:-$POOL_DIR}"
    config="$TEST_OUTPUT_DIR/fake-cxl-pool$suffix.yaml"
    state="$TEST_OUTPUT_DIR/fake-cxl-pool$suffix.state.json"
    log="$TEST_OUTPUT_DIR/fake-cxl-pool-server$suffix.log"
    rm -f "$state" "$state".*
    # Split the words with read, because it does not expand the globs of
    # the slot patterns.
    read -r -a vmdirs <<< "$hosts"
    for vmdir in "${vmdirs[@]}"; do
        names+="${names:+, }\"$(basename "$vmdir")\""
    done
    read -r -a pats <<< "$slots"
    for pat in "${pats[@]}"; do
        slot_list+="${slot_list:+, }\"$pat\""
    done
    {
        echo "# fake-cxl-pool-server configuration of $(basename "$TEST_DIR"), written by pool-server-start"
        [ -z "$suffix" ] || echo "name: $name"
        echo "listen: 127.0.0.1:$port"
        if [ -n "$index" ]; then
            echo "sharedSerialBase: 0xc1ae${index,,}000"
            echo "serialBase: 0xc1ee${index,,}000"
        fi
        cat <<EOF
dir: $dir
devices:$devices
discovery:
  interval: 10s
  names: [$names]
EOF
        [ -z "$control" ] || echo "  control: $control"
        [ -z "$slot_list" ] || echo "  slots: [$slot_list]"
        if [ "$local_devices" == yes ]; then
            echo "  localDevices: true"
        else
            echo "  localDevices: false"
        fi
        echo "detachTimeout: 15s"
    } > "$config" || error "pool-server-start: cannot write $config"
    echo "pool-server-start: configuration $config:"
    cat "$config"
    "$POOL_BIN_DIR/fake-cxl-pool-server" -config "$config" -state "$state" -v \
        </dev/null >"$log" 2>&1 &
    pid=$!
    if [ "${#POOL_SERVERS[@]}" -eq 0 ]; then
        # shellcheck disable=SC2064 # the value is the trap command itself
        trap "${POOL_EXIT_TRAP:-pool-cleanup}" EXIT
    fi
    POOL_SERVERS+=("$name")
    POOL_SERVER_PIDS["$name"]="$pid"
    POOL_SERVER_PORTS["$name"]="$port"
    POOL_SERVER_LOGS["$name"]="$log"
    # shellcheck disable=SC2034 # the tests read it
    POOL_SERVER_HOSTS["$name"]="$hosts"
    pool-server-first
    url="http://127.0.0.1:$port"
    echo "pool-server-start: fake-cxl-pool-server $name pid $pid, $url, log $log"
    # Wait for the server. It discovers the VMs and connects to their
    # monitors before it answers the first request.
    retry-until --timeout 60 --message "fake-cxl-pool-server $name on $url" \
        'kill -0 "$pid" 2>/dev/null && curl -sf --max-time 5 "$url/api/v1/status" >/dev/null' || {
        cat "$log"
        error "fake-cxl-pool-server $name did not start, see $log"
    }
    host-command "curl -sS --max-time 30 $url/api/v1/status" ||
        command-error "cannot get the status of the server $name"
}

pool-server-restart() {
    # Usage: pool-server-restart NAME
    #
    # Restart the server NAME that pool-server-start started, as a pool
    # appliance restarts. Stop it (SIGTERM, SIGKILL after 10 s, see
    # pool-server-kill) and start it again on the same port. The new server
    # has the same configuration, the same state file and the same log (the
    # function appends to it).
    #
    # Unlike pool-server-start, this function keeps the state file. The
    # server loads its devices, hosts and attachments from it. It adopts the
    # CXL memory devices in qemu that it has no attachment for.
    #
    # Wait until the server answers its status, 60 s at most. Then
    # POOL_SERVER_PIDS[NAME] (POOL_SERVER_PID for the first server) is the
    # new process. Return non-zero if no server NAME was started or if the
    # new one does not answer. In the second case, show the end of its log.
    local name="$1" suffix="" config state log port pid url
    if [ -z "$name" ] || [ -z "${POOL_SERVER_PIDS[$name]:-}" ]; then
        echo "pool-server-restart: no server '$name', started: ${POOL_SERVERS[*]:-none}" >&2
        return 2
    fi
    [ "$name" == "$POOL_DEFAULT_NAME" ] || suffix="-$name"
    config="$TEST_OUTPUT_DIR/fake-cxl-pool$suffix.yaml"
    state="$TEST_OUTPUT_DIR/fake-cxl-pool$suffix.state.json"
    log="${POOL_SERVER_LOGS[$name]}"
    port="${POOL_SERVER_PORTS[$name]}"
    url="http://127.0.0.1:$port"
    pool-server-kill "${POOL_SERVER_PIDS[$name]}" "$name"
    retry-until --timeout 10 --message "port $port of $name free" '! pool-port-busy "$port"' || return 1
    "$POOL_BIN_DIR/fake-cxl-pool-server" -config "$config" -state "$state" -v \
        </dev/null >>"$log" 2>&1 &
    pid=$!
    POOL_SERVER_PIDS["$name"]="$pid"
    pool-server-first
    echo "pool-server-restart: fake-cxl-pool-server $name pid $pid, $url, state $state, log $log"
    retry-until --timeout 60 --message "fake-cxl-pool-server $name on $url" \
        'kill -0 "$pid" 2>/dev/null && curl -sf --max-time 5 "$url/api/v1/status" >/dev/null' || {
        tail -n 20 "$log"
        return 1
    }
}

pool-server-kill() {
    # Usage: pool-server-kill PID LABEL
    #
    # Stop the server process PID with SIGTERM. Use SIGKILL if the process
    # is still there after 10 s.
    local pid="$1" label="$2" i
    kill -TERM "$pid" 2>/dev/null
    for i in $(seq 20); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.5
    done
    if kill -0 "$pid" 2>/dev/null; then
        echo "pool-server-stop: server${label:+ $label} pid $pid did not stop in 10s, killing it"
        kill -KILL "$pid" 2>/dev/null
    fi
    wait "$pid" 2>/dev/null
    echo "pool-server-stop: stopped fake-cxl-pool-server${label:+ $label} pid $pid"
}

# shellcheck disable=SC2120 # the tests give NAME
pool-server-stop() {
    # Usage: pool-server-stop [NAME]
    #
    # Stop the server NAME that pool-server-start started. Without NAME,
    # stop every server, the last started first. Without servers of
    # pool-server-start, stop the server POOL_SERVER_PID if it is set.
    local name names=() keep=() i
    if [ -n "${1:-}" ]; then
        [ -n "${POOL_SERVER_PIDS[$1]:-}" ] || return 0
        names=("$1")
    else
        if [ "${#POOL_SERVERS[@]}" -eq 0 ]; then
            [ -n "$POOL_SERVER_PID" ] || return 0
            pool-server-kill "$POOL_SERVER_PID" ""
            POOL_SERVER_PID=""
            return 0
        fi
        for (( i = ${#POOL_SERVERS[@]} - 1; i >= 0; i-- )); do
            names+=("${POOL_SERVERS[$i]}")
        done
    fi
    for name in "${names[@]}"; do
        pool-server-kill "${POOL_SERVER_PIDS[$name]}" "$name"
        unset "POOL_SERVER_PIDS[$name]" "POOL_SERVER_PORTS[$name]" "POOL_SERVER_LOGS[$name]" "POOL_SERVER_HOSTS[$name]"
    done
    for name in "${POOL_SERVERS[@]}"; do
        [ -z "${POOL_SERVER_PIDS[$name]:-}" ] || keep+=("$name")
    done
    POOL_SERVERS=("${keep[@]}")
    pool-server-first
}

pool-cleanup() {
    # Usage: pool-cleanup
    #
    # Release and detach the devices that the test left attached, delete the
    # devices that the test created, and stop the servers. The function
    # releases the devices in the VMs first. So the next test finds VMs
    # without devices. Without servers of pool-server-start, do this on the
    # server POOL_SERVER_PID at POOL_URL.
    local name
    if [ "${#POOL_SERVERS[@]}" -eq 0 ]; then
        if [ -n "$POOL_SERVER_PID" ] && kill -0 "$POOL_SERVER_PID" 2>/dev/null; then
            pool-cleanup-server "" "$POOL_URL"
        fi
    fi
    for name in "${POOL_SERVERS[@]}"; do
        kill -0 "${POOL_SERVER_PIDS[$name]}" 2>/dev/null || continue
        pool-cleanup-server "$name" "$(pool-url "$name")"
    done
    pool-server-stop
}

pool-cleanup-server() {
    # Usage: pool-cleanup-server NAME URL
    #
    # Release and detach what the server NAME at URL has attached, and
    # delete its dynamic devices.
    local name="$1" url="$2" atts devs lines line dev host serial vmdir pool=()
    [ -z "$name" ] || pool=(--pool "$name")
    atts=$(curl -s --max-time 30 "$url/api/v1/attachments" | python3 -c '
import json, sys
for a in json.load(sys.stdin) or []:
    if not a.get("adopted"):
        print(a["device"], a["host"], a["serial"])' 2>/dev/null)
    if [ -n "$atts" ]; then
        echo "pool-cleanup: detaching devices left attached${name:+ on $name}:"
        echo "$atts"
        mapfile -t lines <<< "$atts"
        for line in "${lines[@]}"; do
            read -r dev host serial <<< "$line"
            vmdir=$(pool-vm-dir "$host") || continue
            vmdir-command "$vmdir" "fake-cxl-pool-client guest disable $serial"
            pool-host-client "${pool[@]}" detach "$dev" --host "$host"
        done
    fi
    devs=$(curl -s --max-time 30 "$url/api/v1/devices?scope=pool" | python3 -c '
import json, sys
for d in json.load(sys.stdin) or []:
    if not d.get("static"):
        print(d["name"])' 2>/dev/null)
    for dev in $devs; do
        pool-host-client "${pool[@]}" delete "$dev" --force
    done
}

pool-client-install() {
    # Usage: pool-client-install VMDIR...
    #
    # Copy fake-cxl-pool-client and dax-rw.py to /usr/local/bin in the VMs
    # of VMDIRs. If the client is missing, build it first.
    local vmdir
    [ -x "$POOL_BIN_DIR/fake-cxl-pool-client" ] ||
        host-command "make -C \"$POOL_SRC_DIR\" bin/fake-cxl-pool-client" ||
            command-error "cannot build fake-cxl-pool-client"
    for vmdir in "$@"; do
        vmdir-put-file "$vmdir" "$POOL_BIN_DIR/fake-cxl-pool-client" /usr/local/bin/fake-cxl-pool-client
        vmdir-put-file "$vmdir" "$DRA_DAX_TOOL" /usr/local/bin/dax-rw.py
        vmdir-command "$vmdir" "chmod 755 /usr/local/bin/fake-cxl-pool-client /usr/local/bin/dax-rw.py && fake-cxl-pool-client --help | head -n 1" ||
            command-error "cannot run fake-cxl-pool-client in $(basename "$vmdir")"
    done
}

pool-client() {
    # Usage: pool-client [--pool NAME] VMDIR [-o json] COMMAND [ARGS...]
    #
    # Run fake-cxl-pool-client as root in the VM of VMDIR, connected to the
    # server NAME. The default is the first started server. Return the exit
    # status of the client: 0 ok, 1 error, 2 usage, 3 conflict or timeout.
    # COMMAND_OUTPUT has what the client printed.
    local url="$POOL_GUEST_URL" vmdir server=""
    if [ "$1" == "--pool" ]; then
        url=$(pool-guest-url "$2") || error "pool-client: no server $2"
        shift 2
    fi
    vmdir="$1"
    shift
    # The client's default server is the host at the default port. So
    # --server is needed only for another URL.
    [ "$url" == "http://192.168.76.2:9909" ] || server=" --server $url"
    vmdir-command "$vmdir" "fake-cxl-pool-client$server$(printf ' %q' "$@")"
}

pool-host-client() {
    # Usage: pool-host-client [--pool NAME] [-o json] COMMAND [ARGS...]
    #
    # Run fake-cxl-pool-client on the host, connected to the server NAME.
    # The default is the first started server.
    local url="$POOL_URL"
    if [ "$1" == "--pool" ]; then
        url=$(pool-url "$2") || error "pool-host-client: no server $2"
        shift 2
    fi
    host-command "$POOL_BIN_DIR/fake-cxl-pool-client --server $url$(printf ' %q' "$@")"
}

pool-attachments() {
    # Usage: pool-attachments [--pool NAME] DEVICE
    #
    # Print the attachments of DEVICE on the server NAME as JSON, and keep
    # them in COMMAND_OUTPUT. The default server is the first started
    # server. Fail the test if the server does not answer.
    local pool=()
    if [ "$1" == "--pool" ]; then
        pool=(--pool "$2")
        shift 2
    fi
    pool-host-client "${pool[@]}" -o json attachments --device "$1" || command-error "cannot list the attachments of $1"
}

pool-device-files() {
    # Usage: pool-device-files [--pool NAME] DEVICE
    #
    # Set POOL_DEVICE_DATA to the host path of DEVICE's backing file. Set
    # POOL_DEVICE_LSA to the path of its label storage area file ("" for a
    # volatile device). The server NAME gives both paths in its JSON of the
    # device (path and lsaPath). The default server is the first started
    # server. COMMAND_OUTPUT has that JSON. Fail the test if the server does
    # not know DEVICE or if a persistent device has no LSA file.
    local pool=() dev
    if [ "$1" == "--pool" ]; then
        pool=(--pool "$2")
        shift 2
    fi
    dev="$1"
    pool-host-client "${pool[@]}" -o json devices "$dev" || command-error "cannot get $dev"
    POOL_DEVICE_DATA=$(pool-value "$COMMAND_OUTPUT" 'j.get("path") or ""')
    POOL_DEVICE_LSA=$(pool-value "$COMMAND_OUTPUT" 'j.get("lsaPath") or ""')
    [ -n "$POOL_DEVICE_DATA" ] || error "pool-device-files: $dev has no backing file"
    if [ "$(pool-value "$COMMAND_OUTPUT" 'j.get("persistent") is True')" == True ]; then
        [ -n "$POOL_DEVICE_LSA" ] || error "pool-device-files: the persistent device $dev has no lsaPath"
    fi
    echo "pool-device-files: $dev: data $POOL_DEVICE_DATA, LSA ${POOL_DEVICE_LSA:-none}"
}

pool-device-free-wait() {
    # Usage: pool-device-free-wait [--pool NAME] DEVICE VMDIR...
    #
    # Wait until the VMs of VMDIRs have no CXL memory devices. Wait 60 s at
    # most for each VM (pool-cxl-wait, label DEVICE-released). Then wait
    # until DEVICE is free and attached nowhere in the server NAME, 60 s at
    # most. The default server is the first started server. Fail the test
    # on timeout.
    local pool=() dev vmdir
    if [ "$1" == "--pool" ]; then
        pool=(--pool "$2")
        shift 2
    fi
    dev="$1"
    shift
    for vmdir in "$@"; do
        pool-cxl-wait "$vmdir" "$dev-released" "memdevs == []" 60
    done
    retry-until --timeout 60 --message "$dev free" \
        'pool-host-client "${pool[@]}" -o json devices "$dev" >/dev/null && pool-py assert "$COMMAND_OUTPUT" "j[\"state\"] == \"free\" and j[\"attachments\"] in (None, [])"' ||
        error "$dev is not free: $COMMAND_OUTPUT"
}

pool-snapshot() {
    # Usage: pool-snapshot LABEL
    #
    # Save what every server says about its hosts, devices and attachments.
    # For the server of the default name (or a server that this test did not
    # start), the file is $TEST_OUTPUT_DIR/pool.LABEL.json. For any other
    # server NAME, the file is pool.LABEL.NAME.json.
    local label="$1" name names=("") out url
    [ "${#POOL_SERVERS[@]}" -eq 0 ] || names=("${POOL_SERVERS[@]}")
    for name in "${names[@]}"; do
        out="$TEST_OUTPUT_DIR/pool.$label.json"
        url="$POOL_URL"
        if [ -n "$name" ]; then
            url=$(pool-url "$name")
            [ "$name" == "$POOL_DEFAULT_NAME" ] || out="$TEST_OUTPUT_DIR/pool.$label.$name.json"
        fi
        {
            echo '{"hosts":'
            curl -sS --max-time 30 "$url/api/v1/hosts"
            echo ',"devices":'
            curl -sS --max-time 30 "$url/api/v1/devices"
            echo ',"attachments":'
            curl -sS --max-time 30 "$url/api/v1/attachments"
            echo '}'
        } > "$out" || error "pool-snapshot: cannot query the server ${name:-at $url}"
        echo "pool-snapshot $label${name:+ ($name)}: $out"
    done
}

pool-py() {
    # Usage: pool-py assert|eval JSON EXPRESSION
    #
    # Evaluate the Python EXPRESSION. In EXPRESSION, j is the parsed JSON
    # document (kind pool of e2e_json.py).
    python3 "$E2E_JSON" "$1" pool "$3" <<< "$2"
}

pool-assert() {
    # Usage: pool-assert JSON EXPRESSION
    #
    # Fail the test unless the Python EXPRESSION is true. In EXPRESSION, j is
    # the JSON document. For example, the output of "fake-cxl-pool-client
    # -o json ...".
    pool-py assert "$1" "$2" ||
        error "fake-cxl-pool assertion failed: $2
on: $(head -c 3000 <<< "$1")"
    echo "fake-cxl-pool ok: $2"
}

pool-value() {
    # Usage: pool-value JSON EXPRESSION
    #
    # Print the value of the Python EXPRESSION on the JSON document j.
    pool-py eval "$1" "$2" || error "fake-cxl-pool expression failed: $2"
}

pool-file-string() {
    # Usage: pool-file-string FILE OFFSET
    #
    # Print the NUL-terminated string at byte OFFSET of the host FILE. For
    # example, FILE can be the backing file of a device.
    python3 -c '
import sys
with open(sys.argv[1], "rb") as f:
    f.seek(int(sys.argv[2], 0))
    print(f.read(4096).split(b"\0", 1)[0].decode(errors="replace"))' "$1" "$2"
}
