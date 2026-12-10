# This test verifies the cpuPriority option of DRA claims in the
# topology-aware policy. A claim with cpuPriority: low gets the low priority
# CPUs of its NUMA node. A claim that asks for more CPUs than the node has
# with low priority gets all of them and other CPUs of the node.
#
# The VM has CPUs of one priority only. So the test makes CPUs 6-7 low
# priority CPUs with OVERRIDE_SYS_ATOM_CPUS. NUMA node 1 has CPUs 4-7. A pick
# without a priority takes the core 4-5 first, because it has the lower id.
# The override marks a whole core, because the allocator takes whole idle
# cores before single threads.

cleanup() {
    cleanup-test --helm --cache --claims
}

low_cpus="6-7"

cleanup

helm_config=$(DRA_ENABLED=true \
              EXTRA_ENV_OVERRIDE_SYS_ATOM_CPUS="$low_cpus" \
    instantiate helm-config.yaml) helm-launch topology-aware

wait-dra-devices

k8s-feature-enabled DRAConsumableCapacity ||
    { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }

# pod0 claims two low priority CPUs of node 1. It gets both low priority
# CPUs. Its container runs on them.
NAME=pod0 NODE=1 CPUS=2 PRIORITY=low wait="" create priority-claim
NAME=pod0 create claim-pod
cpus0=$(dra-claimed-cpus pod0)
[ "$cpus0" == "$low_cpus" ] ||
    error "pod0 got claimed CPUs \"$cpus0\", expected the low priority CPUs $low_cpus"
[ "$(container-cpus pod0 pod0c0)" == "$cpus0" ] ||
    error "pod0 runs on CPUs $(container-cpus pod0 pod0c0), expected its claimed CPUs $cpus0"

delete-pods pod0

# pod1 claims three low priority CPUs of node 1. The node has only two. So
# pod1 gets both of them and one other CPU of node 1.
NAME=pod1 NODE=1 CPUS=3 PRIORITY=low wait="" create priority-claim
NAME=pod1 create claim-pod
cpus1=$(dra-claimed-cpus pod1)
case $cpus1 in
    4,6-7|5-7) ;;
    *) error "pod1 got claimed CPUs \"$cpus1\", expected CPUs $low_cpus and one of CPUs 4 and 5" ;;
esac

cleanup

echo "OK: a claim with cpuPriority: low gets the low priority CPUs of its node, and other CPUs of the node when it has too few of them"
