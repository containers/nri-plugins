# Test updating the resources of running containers using in-place
# resizing of resources, using a subresource resize patch. This is
# enabled by default from Kubernetes 1.33.
#
# The tests only resize CPU. Memory is left alone, because shrinking
# a memory limit in place may need a restart depending on the resize
# policy of the container, and a restart would reallocate instead of
# updating the resources.

plugin_log_filter='UpdateContainer|updating .reallocating. container'

cleanup-test --helm
AVAILABLE_CPU=cpuset:0-7
helm_config=$(instantiate helm-config.yaml) helm-launch topology-aware

CONTCOUNT=1 CPU=1 MEM=100M create guaranteed
report allowed
verify 'len(cpus["pod0c0"]) == 1'
cpus_before=$(container-cpus pod0 pod0c0)
out "### before the resize: pod0c0=$cpus_before"

# Grow the container from one exclusive CPU to two.
resize-cpu pod0 pod0c0 2

wait-assert-log-contains 'UpdateContainer with real resource changes' \
    "the runtime did not pass the resource update on to the plugin" 30
wait-assert-log-contains 'updating .reallocating. container' \
    "the policy did not update the container" 30
wait-cpuset-change pod0 pod0c0 "$cpus_before" \
    "pod0c0 kept the cpuset $cpus_before across a resize to 2 CPUs"

report allowed
verify 'len(cpus["pod0c0"]) == 2'
cpus_grown=$(container-cpus pod0 pod0c0)
out "### after growing: pod0c0=$cpus_grown"

# Shrink it back and check the CPU returns.
resize-cpu pod0 pod0c0 1
wait-cpuset-change pod0 pod0c0 "$cpus_grown" \
    "pod0c0 kept the cpuset $cpus_grown across a resize back to 1 CPU"

report allowed
verify 'len(cpus["pod0c0"]) == 1'

# Refuse to grow it beyond the 8 CPUs that the policy can use. The kubelet
# accepts the resize, because the node has 16 CPUs. The policy refuses each
# retry of the kubelet, too.
cpus_before=$(container-cpus pod0 pod0c0)
resize-cpu pod0 pod0c0 9
wait-resize-state pod0 pod0c0 "1 PodResizeInProgress:Error" \
    "the resize of pod0c0 to more CPUs than the policy can use was not refused"
retry-refused-resize pod0
verify-cpu-max pod0 pod0c0 1

# pod0c0 still has its exclusive CPU: the new pod1c0 runs on all shared CPUs
# of the socket, and the CPU of pod0c0 is not one of them. The socket has
# CPUs 0-7, and CPU 0 is reserved.
CONTCOUNT=1 CPUREQ=5 CPULIM=6 MEMREQ=100M MEMLIM=100M create burstable
report allowed
verify 'len(cpus["pod0c0"]) == 1' \
       'len(cpus["pod1c0"]) == 6' \
       'disjoint_sets(cpus["pod0c0"], cpus["pod1c0"])'
cpus_after=$(container-cpus pod0 pod0c0)
[ "$cpus_after" == "$cpus_before" ] ||
    error "pod0c0 runs on CPUs $cpus_after instead of $cpus_before after a refused resize"

# A resize that fits replaces the refused one.
delete-pods pod1
resize-cpu pod0 pod0c0 2
wait-resize-state pod0 pod0c0 2
report allowed
verify 'len(cpus["pod0c0"]) == 2'

cleanup-test --helm
