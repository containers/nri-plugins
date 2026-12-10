# This test verifies the irqAffinity option of DRA claims in the
# topology-aware policy. A claim claims the ttyS0 IRQ and masks all IRQs. So
# ttyS0 gets the claim's CPUs. The other IRQs get all other CPUs. The affinity
# applies from the prepare, before the claim's container starts. The release
# gives the IRQs all CPUs back.
#
# The pod's init container waits until the test creates a file in it. The
# kubelet prepares the claim before it starts the init container. So the test
# can check the IRQs before the claim's container starts.

cleanup() {
    cleanup-test --helm --cache --claims
}

ALLCPUS=0-15
NODE1_CPUS=4-7

cleanup

helm_config=$(DRA_ENABLED=true \
              DEBUG_LOGGERS="policy irq" \
    instantiate helm-config.yaml) helm-launch topology-aware

wait-dra-devices

k8s-feature-enabled DRAConsumableCapacity ||
    { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }

# The replay controls no IRQ. So it refuses the claim, which masks all IRQs.
e2eish skip "DRA claim IRQ affinity depends on host interrupts"

# pod0 claims two CPUs of node 1. When its init container runs, the claim is
# prepared. The claim's container has not started yet. Even so, ttyS0 has the
# claim's CPUs. rtc0 has all other CPUs.
NAME=pod0 NODE=1 CPUS=2 wait="" create irq-claim
NAME=pod0 wait="" create gated-claim-pod
retry-until --timeout 60 --message "pod0's init container to run" \
    '[ -n "$(vm-command-q "kubectl get pod pod0 -o jsonpath={.status.initContainerStatuses[0].state.running.startedAt}")" ]' ||
    error "pod0's init container does not run"
retry-until --timeout 20 --message "ttyS0 to get two CPUs" \
    'cpus0=$(irq-cpu-ids ".*ttyS0.*"); [ "$(wc -w <<< "$cpus0")" == "2" ]' ||
    error "ttyS0 has the affinity \"$cpus0\", expected two claimed CPUs"
[ -z "$(cpulist-difference "$cpus0" $NODE1_CPUS)" ] ||
    error "ttyS0 has the affinity \"$cpus0\", expected CPUs of node 1"
verify-irq-cpus ".*rtc0.*" "$(cpulist-difference $ALLCPUS "$cpus0")"

# The claim's container starts on the claimed CPUs. The IRQs keep their
# affinity.
vm-command "kubectl exec pod0 -c pod0gate -- touch /tmp/open" ||
    error "failed to open the pod0 gate"
vm-command "kubectl wait --for=condition=Ready pod/pod0 --timeout=60s" ||
    error "pod0 is not ready"
[ "$(expand-cpulist "$(dra-claimed-cpus pod0)")" == "$cpus0" ] ||
    error "pod0 got claimed CPUs \"$(dra-claimed-cpus pod0)\", expected the ttyS0 affinity \"$cpus0\""
[ "$(expand-cpulist "$(container-cpus pod0 pod0c0)")" == "$cpus0" ] ||
    error "pod0 runs on CPUs $(container-cpus pod0 pod0c0), expected its claimed CPUs \"$cpus0\""
verify-irq-cpus ".*ttyS0.*" "$cpus0"
verify-irq-cpus ".*rtc0.*" "$(cpulist-difference $ALLCPUS "$cpus0")"

# The release gives both IRQs all CPUs back.
delete-pods pod0
verify-irq-cpus ".*ttyS0.*" $ALLCPUS
verify-irq-cpus ".*rtc0.*" $ALLCPUS
e2eish resume

cleanup
