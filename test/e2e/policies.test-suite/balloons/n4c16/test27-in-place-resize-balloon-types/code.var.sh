# Test in-place resize in balloon types that need special care: a balloon
# of component balloons, balloons that exist without containers, a balloon
# whose containers also use the idle CPUs of the node, and the reserved
# balloon. Test also containers that the policy handles in another way: one
# that is in no balloon, a burstable one, and one that restarts when it is
# resized.
#
# The first container stays in the balloon that shares idle CPUs. So its
# CPUs show whether a resize took or gave back CPUs of the node.
#
# The node has 16 CPUs, and the reserved balloon has one of them.

balloon="balloon.balloons.resource-policy.nri.io"

patch-resources() {
    # Usage: patch-resources POD CONTAINER RESOURCES
    #
    # Change the resources of CONTAINER of POD in place to RESOURCES, which
    # is JSON, like {"limits": {"cpu": "2"}}.
    vm-command "kubectl patch pod $1 --subresource resize --patch \
        '{\"spec\": {\"containers\": [{\"name\": \"$2\", \"resources\": $3}]}}'" ||
        command-error "failed to change the resources of $2 of $1"
}

wait-cgroup() {
    # Usage: wait-cgroup POD CONTAINER FILE VALUE
    #
    # Wait until FILE in the cgroup of CONTAINER of POD has VALUE, 30
    # seconds at most. Fail the test if it does not.
    local pod=$1 ctr=$2 file=$3 value=$4
    retry-until --timeout 30 --message "$file of $ctr to be \"$value\"" \
        '[ "$(container-cgroup "$pod" "$ctr" "$file")" == "$value" ]' ||
        error "$ctr of $pod has $file \"$(container-cgroup "$pod" "$ctr" "$file")\", expected \"$value\""
}

cleanup() {
    delete-pods -n kube-system pod3
    cleanup-test --cache
}

cleanup
relaunch-policy balloons "$TEST_DIR/balloons-in-place-resize-types.cfg"

# Idle CPUs: pod0c0 uses its own CPU and the 10 idle CPUs of the node. When
# it grows to 3 CPUs, two of the idle CPUs become its own, so its cpuset
# does not change.
CPU=1 MEM=100M ANN0="$balloon: sharer" create guaranteed
verify-balloons "11 pod0c0"
save-placement
resize-cpu pod0 pod0c0 3
wait-resize-state pod0 pod0c0 3
verify-metrics-has-line 'balloon="sharer\[0\]".*cpus_count="3"'
verify-pinning-unchanged
resize-cpu pod0 pod0c0 1
wait-resize-state pod0 pod0c0 1
verify-metrics-has-line 'balloon="sharer\[0\]".*cpus_count="1"'
verify-pinning-unchanged

# No change: the runtime asks the policy to update pod0c0 with the CPU
# shares it already has. Nothing changes.
save-placement
vm-command "crictl update --cpu-share 1024 $(get-ctr-id pod0 pod0c0)" ||
    command-error "failed to update pod0c0 with the CPU shares it has"
verify-cpu-max pod0 pod0c0 1
verify-placement-unchanged

# Component balloons: pod1c0 has one CPU on both nodes. When it grows to 3
# CPUs, both components grow to 2 CPUs, which pod0c0 loses.
CPU=2 MEM=100M ANN0="$balloon: both-nodes" create guaranteed
verify-balloons "2 pod1c0" "9 pod0c0"
verify 'nodes["pod1c0"] == {"node2", "node3"}'
save-placement

resize-cpu pod1 pod1c0 3
wait-resize-state pod1 pod1c0 3
verify-balloons "4 pod1c0" "7 pod0c0"
verify 'len(cores["pod1c0"]) == 2' \
       'nodes["pod1c0"] == {"node2", "node3"}' \
       "cpus[\"pod0c0\"] == $(saved-cpus pod0c0) - cpus[\"pod1c0\"]"

# The node resource topology shows the new size: one CPU of the balloon is
# more than what pod1c0 requests.
retry-until --timeout 30 --message "the new size of the balloon in the node resource topology" \
    '[ "$(nrt-query-q ".zones[] | select(.name == \"both-nodes[0]\").attributes[] | select(.name == \"excess cpus\").value")" == 1000m ]' ||
    error "the node resource topology does not show the resized balloon"

# The components can have 4 CPUs at most. A smaller resize replaces the
# refused one.
refuse-resize pod1 pod1c0 5
resize-cpu pod1 pod1c0 1
wait-resize-state pod1 pod1c0 1
verify-balloons "2 pod1c0" "9 pod0c0"
verify 'nodes["pod1c0"] == {"node2", "node3"}'

# Balloons that exist without containers: pod2c0 grows beyond the size of
# its balloon. The other balloon of the type is empty, and it is too small,
# too.
CPU=1 MEM=100M ANN0="$balloon: precreated" create guaranteed
verify-balloons "2 pod2c0"
refuse-resize pod2 pod2c0 3
resize-cpu pod2 pod2c0 1
wait-resize-state pod2 pod2c0 1

# Reserved balloon: it grows and shrinks with a container in kube-system.
namespace=kube-system CPU=500m MEM=100M create guaranteed
report allowed
save-placement
reserved_size=$(pyexec 'print(len(cpus["pod3c0"]))')
namespace=kube-system resize-cpu pod3 pod3c0 1500m
namespace=kube-system wait-resize-state pod3 pod3c0 1500m
report allowed
verify "len(cpus[\"pod3c0\"]) == $(( reserved_size + 1 ))" \
       "$(saved-cpus pod3c0).issubset(cpus[\"pod3c0\"])"
namespace=kube-system resize-cpu pod3 pod3c0 500m
namespace=kube-system wait-resize-state pod3 pod3c0 500m
report allowed
verify "len(cpus[\"pod3c0\"]) == $reserved_size"
delete-pods -n kube-system pod3

# No balloon: the policy leaves the CPUs of pod4c0 alone. Its resize is
# accepted, and it changes only the CPU quota.
CPU=1 MEM=100M ANN0='cpu.preserve.resource-policy.nri.io/pod: "true"' create guaranteed
verify-balloons "16 pod4c0"
save-placement
resize-cpu pod4 pod4c0 2
wait-resize-state pod4 pod4c0 2
verify-cpu-max pod4 pod4c0 2
verify-placement-unchanged
delete-pods pod4

e2eish skip "resizes requests and limits separately, and restarts a container"

# Burstable: the CPU request of pod5c0 decides the size of its balloon. A
# change of only the CPU limit or only the memory limit moves nothing.
CPUREQ=500m CPULIM=2 MEMREQ=100M MEMLIM=200Mi ANN0="$balloon: dynamic" create burstable
verify-balloons "1 pod5c0"
patch-resources pod5 pod5c0 '{"requests": {"cpu": "1500m"}}'
wait-verify 'len(cpus["pod5c0"]) == 2'
wait-resize-state pod5 pod5c0 2
verify-cpu-max pod5 pod5c0 2

save-placement
patch-resources pod5 pod5c0 '{"limits": {"cpu": "3"}}'
wait-cgroup pod5 pod5c0 cpu.max "300000 100000"
wait-resize-state pod5 pod5c0 3
verify-placement-unchanged

patch-resources pod5 pod5c0 '{"limits": {"memory": "300Mi"}}'
wait-cgroup pod5 pod5c0 memory.max $(( 300 * 1024 * 1024 ))
wait-resize-state pod5 pod5c0 3
verify-cpu-max pod5 pod5c0 3
verify-placement-unchanged

patch-resources pod5 pod5c0 '{"requests": {"cpu": "500m"}}'
wait-verify 'len(cpus["pod5c0"]) == 1'
delete-pods pod5

# Restart: the kubelet restarts pod6c0 to resize it. The policy finds a
# place for the new container, and the old one leaves its CPUs.
CPU_RESIZE_POLICY=RestartContainer CPU=1 MEM=100M ANN0="$balloon: dynamic" create guaranteed
verify-balloons "1 pod6c0"
resize-cpu pod6 pod6c0 3
wait-resize-state pod6 pod6c0 3
wait-pod-condition pod6 Ready
vm-command "kubectl get pod pod6 -o jsonpath='{.status.containerStatuses[0].restartCount}'"
[ "$COMMAND_OUTPUT" == 1 ] ||
    error "pod6c0 restarted $COMMAND_OUTPUT times in its resize, expected 1"
verify-balloons "3 pod6c0" "6 pod0c0" "2 pod1c0" "2 pod2c0"
delete-pods pod6

e2eish resume

cleanup
