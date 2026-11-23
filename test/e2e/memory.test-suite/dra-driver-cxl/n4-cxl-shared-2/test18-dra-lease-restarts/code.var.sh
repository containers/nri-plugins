# Leases of CXL memory around restarts of the driver and the kubelet
#
# The driver creates a companion pod for every lease, and the kubelet calls
# the driver to prepare the companion's claim. The kubelet can do that only
# after it has registered the driver. If it fails to prepare a claim, it
# tries again only at its next periodic sync of the pod, after a minute or
# more. So the driver makes the kubelet sync the waiting companions after
# every registration. The requests of this test wait 30 s for their leases,
# so the test fails if a lease needs the periodic sync.
#
# In each case, a container requests a lease and repeats the request with
# the same request id until it gets the lease, because a client has to ask
# again when the driver restarts.
#
# What you will see:
# - The first request after a start of the driver, when the kubelet has not
#   registered the driver yet.
# - A driver that stops while it prepares a companion.
# - A driver that is killed while the kubelet is down and a companion waits.
#
# The local device is the topology's cxl_memdev0, attached as in test14.
# All pods run on VM2, the control plane of the test's cluster. Run
# test00-up of n4-cxl-shared-1, -0 and -2 first, because they create the
# VMs and make them one cluster. The DRA driver comes from its image, which
# also has cxl-request. Build the image first:
#   make PLUGINS=nri-dra-driver-cxl SKIP_LICENSES=1 OTHER_IMAGE_TARGETS= BINARIES= images

if [[ "$distro" != *"fedora"* ]]; then
    echo "Test verdict: SKIP (this test runs only on fedora)"
    exit 0
fi

echo "### preconditions: one cluster, VM2 control plane, VM1 and VM0 workers (test00-up)"
pool-cluster-require

VM2="$OUTPUT_DIR"      # the VM of this test, the control plane
VM2_NAME="$POOL_VM2_NAME"

ask-install() {
    # Usage: ask-install
    #
    # Install /tmp/ask.py in container main of the requester. "ask.py ID"
    # requests a dax lease with request id ID in the background, and repeats
    # the request while the driver does not answer or answers "ask again".
    # Then it writes the last answer to /tmp/ask-ID. "ask.py ID stopped"
    # first waits until the driver does not answer.
    vmdir-command-q "$VM2" "kubectl exec -i -n $DRA_NS requester -c main -- sh -c 'cat > /tmp/ask.py' <<'ASK_EOF'
import os, subprocess, sys, time

name = sys.argv[1]
if os.fork():
    os._exit(0)
os.setsid()
for fd in (0, 1, 2):
    os.dup2(os.open('/dev/null', os.O_RDWR), fd)
cli = '$DRA_REQUEST_CTR_BIN'
if sys.argv[2:] == ['stopped']:
    while subprocess.run([cli, 'list'], capture_output=True).returncode == 0:
        time.sleep(0.01)
args = ['request', '--source', 'local', '--size', '128Mi', '--mode', 'dax', '--wait', '30s', '--request-id', name]
while True:
    p = subprocess.run([cli] + args, capture_output=True, text=True)
    answer = (p.stdout.strip().splitlines() or [''])[-1]
    if '\"state\"' in answer and 'ask again' not in answer:
        break
    time.sleep(0.02)
with open('/tmp/tmp-' + name, 'w') as f:
    f.write(answer)
os.rename('/tmp/tmp-' + name, '/tmp/ask-' + name)
ASK_EOF" || error "cannot install ask.py in pod requester"
}

ask-sh() {
    # Usage: ask-sh ID [stopped]
    #
    # Print the shell commands for a VM that start ask.py in the requester.
    # They go through the runtime, so they work also while the kubelet is down.
    echo "$(dra-container-pid-sh requester main) && crictl exec \$id python3 /tmp/ask.py $*"
}

ask() {
    # Usage: ask ID [stopped]
    #
    # Start ask.py in the requester (ask-sh).
    vmdir-command "$VM2" "$(ask-sh "$@")" ||
        command-error "cannot start ask.py $*"
}

ask-ready() {
    # Usage: ask-ready ID
    #
    # Wait for the answer to request ID and check that the lease is Ready.
    # Then release the lease. The time limit has room for the restarts, and
    # the request itself allows less.
    local answer=""
    retry-until --timeout 180 --interval 1 --message "the answer to request $1" \
        'answer=$(vmdir-command-q "$VM2" "kubectl exec -n $DRA_NS requester -c main -- cat /tmp/ask-'"$1"' 2>/dev/null") && [ -n "$answer" ]' ||
        error "no answer to request $1"
    echo "request $1: $answer"
    dra-assert "$answer" "j.get('state') == 'Ready' and j.get('serial') == '$DRA_LOCAL_SERIAL'"
    dra-exec "$VM2" requester/main "$DRA_REQUEST_CTR_BIN" release --all --wait 60s ||
        command-error "cxl-request release --all failed"
}

echo "### preconditions: QEMU, kernel, tools, the server, the controller and the driver"
pool-vm-require "$VM2" "$(basename "$TOPOLOGY_DIR")"
pool-vm-tools-install "$VM2"
pool-vm-reset "$VM2"
pool-vm-reset "$POOL_VM1_DIR"
dra-memmap-on-memory-off "$VM2"
pool-server-start "
  - name: pooled0
    size: 512Mi
    shared: false
    serial: 0xc1ee0001"
pool-client-install "$VM2"
# The exit trap starts the kubelet first, because the test stops it.
DRA_EXIT_TRAP='vmdir-command "$VM2" "systemctl start kubelet"; dra-cleanup; pool-cleanup'
dra-build
dra-install
dra-pull-images "$VM2" "$DRA_TOOLS_IMAGE" "$DRA_COMPANION_IMAGE"
dra-tools-install "$VM2"
dra-trace-start "$VM2"
dra-local-device "$VM2"
dra-apply "$VM2" <<< "$(dra-lease-template-yaml)
---
$(dra-pod-yaml requester "$VM2_NAME" cxl=template:cxl-lease)"
dra-pod-wait "$VM2" requester Running 60
ask-install

echo "### A: the first request after a start of the driver"
ask started stopped
dra-driver-restart "$VM2"
ask-ready started

echo "### B: the driver stops while it prepares a companion"
# The Prepare of a companion takes about a second. So the VM deletes the pod of
# the driver as soon as the companion pod exists. The new driver logs a
# companion that waits for the kubelet. Try again if there was none, because
# the Prepare was faster.
for i in 1 2 3; do
    dra-driver-restart "$VM2" "$(ask-sh stopping$i) && for n in \$(seq 600); do kubectl get pods -n $DRA_NS -l $DRA_LEASE_LABEL -o name | grep -q . && break; sleep 0.1; done"
    ask-ready stopping$i
    vmdir-command-q "$VM2" "kubectl logs -n kube-system $DRA_DRIVER_POD -c $DRA_CONTAINER" |
        grep "is \(Pending\|Lending\): the kubelet registered" && break
    [ $i -lt 3 ] || error "the driver did not stop during the Prepare of a companion"
done

echo "### C: the driver is killed while the kubelet is down and a companion waits"
driver=$(dra-driver-pod "$VM2") || error "the driver does not run"
vmdir-command "$VM2" "systemctl stop kubelet" || command-error "cannot stop the kubelet"
ask killed
dra-wait "$VM2" companion-scheduled "pods -n $DRA_NS -l $DRA_LEASE_LABEL" "any(p['spec'].get('nodeName') for p in items)" 30
vmdir-command "$VM2" "crictl stop --timeout 0 \$(crictl ps -q --name '^$DRA_CONTAINER\$' --pod \$(crictl pods -q --name '^$driver\$')) && systemctl start kubelet" ||
    command-error "cannot kill the driver and start the kubelet"
ask-ready killed

echo "### trace"
dra-trace-stop
dra-trace-summary

echo "### cleanup"
dra-delete "$VM2" pod requester --grace-period=2 --wait=true --timeout=60s
dra-delete "$VM2" resourceclaimtemplate cxl-lease --wait=true --timeout=60s
dra-cleanup
dra-local-detach "$VM2"
pool-cleanup
trap - EXIT
pool-port-busy && error "port $POOL_PORT is still busy after stopping the server"
echo "trace: $TEST_OUTPUT_DIR/trace.txt, summary: $TEST_OUTPUT_DIR/trace-summary.txt"
