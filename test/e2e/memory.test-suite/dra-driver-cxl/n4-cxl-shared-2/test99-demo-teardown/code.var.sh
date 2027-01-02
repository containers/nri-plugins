# Demo teardown (demo01-share-write-read, docs/memory/cxl/demo.md):
# "demo teardown" runs this through the e2e framework. It undoes
# test98-demo-setup. Afterwards both VMs have no CXL memory devices and the
# host has no pool server. The test does this:
# - It deletes the demo pods and their leases.
# - It unconfigures the shared local device first. The driver restarts
#   without sharedMemdevs and destroys the device's region. Then the
#   device can be detached.
# - It stops the trace and prints its summary in the output of this test.
# - It uninstalls the driver, the controller and the namespace
#   (dra-uninstall).
# - It checks that no filesystem mounts, lease binds or loop devices over
#   pmem are left in the VMs. If any is left, it prints a WARNING with the
#   manual cleanup and keeps the pool device attached. It does this because
#   releasing a region under a live filesystem can crash the guest.
# - It detaches the local device (dra-local-detach) and stops the pool
#   server (pool-cleanup). It removes the files of a persistent pool device
#   (POOL_DEVICE_FILES in the state), the node labels and /root/demo.
# - After the wizard demo, it also removes the claims and claim templates,
#   the local devices of both VMs and the second pool server local-pmem
#   with lp0.
# - After the llm-share demo, it does all of the above for VM0 too. It also
#   stops the model mirror and unmounts the pool tmpfs that setup mounted
#   (bin/pool-tmpfs.sh). It removes the pool directory if the directory is
#   empty and not a mount point. After the test, bin/demo runs latency.sh
#   off, which unmounts its own tmpfs.
# The test also works without the state file of setup, for example after a
# setup that failed half way. It then cleans what it finds.

[ -n "${DEMO_DIR:-}" ] || skip-test "run by bin/demo teardown"

DEMO_STATE_DIR="${DEMO_STATE_DIR:-$DEMO_DIR/run}"
state="$DEMO_STATE_DIR/state.env"
VM2="$OUTPUT_DIR"
VM1="$POOL_VM1_DIR"
VM0_DIR=""   # of the state of llm-share
DRA_NS=cxl-demo
DEMO_CASE=unknown
TRACE_DIR=""
POOL_SERVER_PID=""
POOL_DEVICE_FILES=""
LP_SERVER=local-pmem   # the second server of the wizard demo
LP_PORT=9912
LP_SERVER_PID=""
LLM_MIRROR_PID=""
LLM_MIRROR_PORT=9920 # as in test98-demo-setup
DEMO_POOL_DIR="${DEMO_POOL_DIR:-}"   # of bin/demo, of the state if there is one
# shellcheck source=/dev/null # the pool tmpfs of llm-share
source "$DEMO_DIR/bin/pool-tmpfs.sh"
if [ -f "$state" ]; then
    # The views stop asking the demo when the state file is gone.
    mv "$state" "$state.teardown" || error "cannot move $state"
    # shellcheck source=/dev/null # the state of demo setup
    source "$state.teardown"
    DRA_NS="$NS"
    sleep 2
elif [ -f "$state.teardown" ]; then
    echo "demo teardown: continuing an earlier teardown"
    # shellcheck source=/dev/null # the state of demo setup
    source "$state.teardown"
    DRA_NS="$NS"
else
    echo "demo teardown: no state file $state: cleaning what is there"
    VM0_DIR="$POOL_VM0_DIR"
fi
DEMO_VMS=("$VM2" "$VM1")
[ -z "$VM0_DIR" ] || DEMO_VMS+=("$VM0_DIR")

pool-server-pid-ok() {
    # Usage: pool-server-pid-ok PID
    #
    # Succeed if PID is a fake-cxl-pool-server.
    local exe
    [ -n "$1" ] && exe=$(tr '\0' '\n' < "/proc/$1/cmdline" 2>/dev/null | head -n 1) &&
        [ "${exe##*/}" == fake-cxl-pool-server ]
}

server-pid() {
    # Usage: server-pid PID PORT LABEL
    #
    # Print the pid of the fake-cxl-pool-server LABEL. This is PID from the
    # state, or else the pid that listens on PORT. Leave a pid alone if it
    # is not a fake-cxl-pool-server. The system may have reused the pid
    # since the state was written, or another program may listen on the
    # port.
    local pid="$1" port="$2" label="$3"
    if pool-server-pid-ok "$pid"; then
        echo "$pid"
        return 0
    fi
    pool-port-busy "$port" || return 0
    pid=$(ss -ltnpH "sport = :$port" 2>/dev/null | sed -n 's/.*pid=\([0-9]*\).*/\1/p' | head -n 1)
    if ! pool-server-pid-ok "$pid"; then
        echo "demo teardown: port $port: pid ${pid:-unknown} is no fake-cxl-pool-server, left alone" >&2
        return 0
    fi
    echo "demo teardown: $label on port $port: pid $pid" >&2
    echo "$pid"
}
POOL_SERVER_PID=$(server-pid "$POOL_SERVER_PID" "$POOL_PORT" fake-cxl-pool-server)
LP_SERVER_PID=$(server-pid "$LP_SERVER_PID" "$LP_PORT" "$LP_SERVER")
if [ -n "$LP_SERVER_PID" ]; then
    # pool-cleanup releases, detaches and stops every server in
    # POOL_SERVERS, so list the servers that run.
    POOL_SERVERS=()
    if [ -n "$POOL_SERVER_PID" ]; then
        POOL_SERVERS+=("$POOL_DEFAULT_NAME")
        POOL_SERVER_PIDS["$POOL_DEFAULT_NAME"]="$POOL_SERVER_PID"
        POOL_SERVER_PORTS["$POOL_DEFAULT_NAME"]="$POOL_PORT"
    fi
    POOL_SERVERS+=("$LP_SERVER")
    POOL_SERVER_PIDS["$LP_SERVER"]="$LP_SERVER_PID"
    POOL_SERVER_PORTS["$LP_SERVER"]="$LP_PORT"
fi
DRA_INSTALLED_VMS=("$VM2" "$VM1" "$POOL_VM0_DIR")

echo "### demo teardown: the trace"
if [ -n "$TRACE_DIR" ] && [ -f "$TRACE_DIR/pids" ]; then
    DRA_TRACE_DIR="$TRACE_DIR"
    DRA_TRACE_RUNNING=1
    DRA_TRACE_VMS=("${DEMO_VMS[@]}")
    dra-trace-stop
    dra-trace-summary > /dev/null
    echo "demo teardown: trace $TEST_OUTPUT_DIR/trace.txt, summary $TEST_OUTPUT_DIR/trace-summary.txt"
fi

echo "### demo teardown: the demo pods and leases"
vmdir-command "$VM2" "kubectl delete pods --all -n $DRA_NS --grace-period=2 --ignore-not-found --wait=true --timeout=60s 2>&1 | grep -v 'No resources found'; true"
# The claims of the wizard and of its setup come from no pod's template.
# So deleting the pods leaves them.
vmdir-command "$VM2" "kubectl delete resourceclaims,resourceclaimtemplates -n $DRA_NS -l 'app in (cxl-demo-wizard,cxl-demo-setup)' --ignore-not-found --wait=true --timeout=90s 2>&1 | grep -v 'No resources found'; true"
# shellcheck disable=SC2016 # retry-until evaluates the condition
retry-until --timeout 90 --interval 2 --message "no lease companions in $DRA_NS" \
    'left=$(vmdir-command-q "$VM2" "kubectl get pods,resourceclaims -n $DRA_NS -l $DRA_LEASE_LABEL -o name 2>/dev/null") && [ -z "$left" ]' ||
    echo "demo teardown: WARNING: lease companions remain in $DRA_NS"

echo "### demo teardown: unconfigure the shared local device before detaching it"
local_attached=""
if [ -n "$POOL_SERVER_PID" ]; then
    dra-local-find "$VM2"
    [ "$DRA_LOCAL_ATTACHMENT" == detached ] || local_attached=1
fi
if [ -n "$local_attached" ] && [ "$DEMO_CASE" != wizard ]; then
    gone="by_serial($DRA_LOCAL_SERIAL) is None or not any(by_serial($DRA_LOCAL_SERIAL)['name'] in sorted(r['memdevs']) for r in regions)"
    pool-cxl-dump-json "$VM2" before-unconfigure
    if ! cxl-py assert "$gone" >/dev/null && dra-driver-pod "$VM2" >/dev/null; then
        helm_name="$DRA_HELM_RELEASE" helm-reconfigure "$DRA_CHART" "$DRA_HELPER_DIR/dra-driver-cxl.helm-values.yaml"
        vmdir-command "$VM2" "kubectl rollout status -n kube-system ds/$DRA_DAEMONSET --timeout=120s"
        # shellcheck disable=SC2016 # retry-until evaluates the condition
        retry-until --timeout 90 --interval 2 --message "the driver destroys the region of $DRA_LOCAL_SERIAL" \
            'pool-cxl-dump-json "$VM2" unconfigured && cxl-py assert "$gone" >/dev/null' ||
            echo "demo teardown: WARNING: the region of $DRA_LOCAL_SERIAL is still there after the restart without sharedMemdevs; the guest disable of dra-local-detach destroys it"
    fi
fi

echo "### demo teardown: the driver, the controller, the namespace"
dra-uninstall
if [ -n "$local_attached" ]; then
    dra-local-detach "$VM2"
fi
if [ -n "$POOL_SERVER_PID" ]; then
    # The wizard attaches the (sliced) local device of VM1 too. Without a
    # state file the test does not know the demo. So it detaches the device
    # if the device is attached.
    dra-local-detach "$VM1"
fi
for vm in "${DEMO_VMS[@]}"; do
    dra-state-cleanup "$vm"
done

echo "### demo teardown: no filesystem mounts left in the VMs"
# Check four kinds of leftovers: the drivers' node mounts (the local
# driver mounts the wizard's lp0), the lease mounts, the pmem block devices
# mounted at any target, and the loop devices over pmem.
# The steps above do not release a device that is mounted. The driver fails
# the Unprepare of its claim, so the claim stays allocated, and the
# controller does not detach the device. Only pool-cleanup below does.
held=$(fs-held "${DEMO_VMS[@]}")
if [ -n "$held" ]; then
    # Releasing a region under a live filesystem can crash the guest.
    echo "demo teardown: WARNING: a pool device is still mounted, not releasing or detaching it:
$held
  To clean up by hand in each VM above: stop what uses the mount (fuser -vm MOUNT),
  umount MOUNT (never umount -l; the lease mounts first), check that no /sys/block/loop*/loop/backing_file
  names the pmem device, then run demo teardown again."
    error "demo teardown: the pool device is still mounted, see the WARNING above"
fi

# The system may have reused the pid since the state was written. So stop the
# process only if it listens on the port of the mirror.
if [ -n "$LLM_MIRROR_PID" ] && ss -ltnpH "sport = :$LLM_MIRROR_PORT" 2>/dev/null | grep -q "pid=$LLM_MIRROR_PID,"; then
    echo "### demo teardown: the model mirror"
    kill "$LLM_MIRROR_PID" || error "cannot stop the model mirror, pid $LLM_MIRROR_PID"
fi

echo "### demo teardown: the pool server"
if [ -n "$POOL_SERVER_PID" ] || [ -n "$LP_SERVER_PID" ]; then
    pool-cleanup
fi
if [ -n "$POOL_DEVICE_FILES" ]; then
    # The files are separated by spaces. An array expands no wildcards.
    read -r -a files <<< "$POOL_DEVICE_FILES"
    rm -f "${files[@]}" || error "cannot remove $POOL_DEVICE_FILES"
    echo "demo teardown: removed $POOL_DEVICE_FILES"
fi
if [ -n "$DEMO_POOL_DIR" ] && [ "$(findmnt -n -o SOURCE --mountpoint "$DEMO_POOL_DIR")" == "$POOL_TMPFS_SOURCE" ]; then
    pool-tmpfs-umount "$DEMO_POOL_DIR" "$POOL_TMPFS_SOURCE" || error "cannot unmount the pool tmpfs at $DEMO_POOL_DIR, see above"
fi
if [ -n "$DEMO_POOL_DIR" ] && [ -d "$DEMO_POOL_DIR" ] && ! mountpoint -q "$DEMO_POOL_DIR"; then
    rmdir "$DEMO_POOL_DIR" || echo "demo teardown: $DEMO_POOL_DIR is not empty, left as it is"
fi
pool-port-busy && error "port $POOL_PORT is still busy: a fake-cxl-pool-server that the demo did not start? stop it"
pool-port-busy "$LP_PORT" && error "port $LP_PORT is still busy: a fake-cxl-pool-server $LP_SERVER that the demo did not start? stop it"
vmdir-command "$VM2" "kubectl label node $POOL_VM2_NAME $POOL_VM1_NAME $POOL_VM0_NAME cxl-demo/node- ; rm -rf /root/demo; true"

echo "### demo teardown: the VMs are clean"
for vm in "${DEMO_VMS[@]}"; do
    pool-cxl-dump "$vm" clean
    cxl-assert 'memdevs == [] and regions == []'
done
rm -f "$state.teardown"
echo "demo teardown: done"
