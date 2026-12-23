# Test in-place resize of the CPU of running containers. When the CPU
# request of a container changes, the policy keeps the container in its
# balloon if the balloon has room or can be resized, moves only the
# resized container to another balloon if not, and refuses the resize if
# no balloon can take the container. A refused resize changes nothing,
# and the kubelet retries it.
#
# resize-cpu sets the CPU request and limit of a container to the same
# value, so the containers stay guaranteed.
#
# The node has 16 CPUs, and the reserved balloon has one of them.

plugin_log_filter='in-place resize|while the plugin was not running'
balloon="balloon.balloons.resource-policy.nri.io"
cfg=$(instantiate balloons-in-place-resize.cfg)

cleanup-test --cache
relaunch-policy balloons "$cfg"

# Fit: two 1-CPU containers are in a balloon of 4 CPUs, and one of them
# grows to 2 CPUs. Both stay where they are.
CPU=1 MEM=100M ANN0="$balloon: fixed4" create guaranteed
CPU=1 MEM=100M ANN0="$balloon: fixed4" create guaranteed
verify-balloons "4 pod0c0 pod1c0"
save-placement
resize-cpu pod0 pod0c0 2
wait-resize-state pod0 pod0c0 2
wait-assert-log-contains 'resize of container default/pod0/pod0c0 from 1000 to 2000 mCPU: fits in balloon fixed4\[0\]' \
    "the policy did not fit the grown pod0c0 in its balloon"
verify-cpu-max pod0 pod0c0 2
verify-pinning-unchanged

# Move to a new balloon: pod0c0 grows to 4 CPUs, which do not fit in the
# balloon next to pod1c0. pod1c0 keeps its CPUs.
resize-cpu pod0 pod0c0 4
wait-resize-state pod0 pod0c0 4
wait-assert-log-contains 'resize of container default/pod0/pod0c0 from 2000 to 4000 mCPU: moved from fixed4\[0\] to balloon fixed4\[1\]' \
    "the policy did not move the grown pod0c0 to a new balloon"
verify-cpu-max pod0 pod0c0 4
verify-balloons "4 pod0c0" "4 pod1c0"
verify-pinning-unchanged pod1c0

# Refuse: no balloon of the type can have 5 CPUs. The pod shows the error
# of the policy. Changing the resources back ends the refused resize.
refuse-resize pod0 pod0c0 5
vm-command "kubectl get pod pod0 -o jsonpath='{.status.conditions[?(@.type==\"PodResizeInProgress\")].message}'"
grep -q 'cannot resize container default/pod0/pod0c0 from 4000 to 5000 mCPU' <<< "$COMMAND_OUTPUT" ||
    command-error "the resize condition of pod0 does not have the error of the policy"
resize-cpu pod0 pod0c0 4
wait-resize-state pod0 pod0c0 4 "reverting the refused resize of pod0c0 did not end it"
verify-placement-unchanged

# Move to an existing balloon: pod0c0 shrinks and leaves room in its
# balloon, which cannot get smaller. pod2c0 fills the balloon of pod1c0.
# When pod1c0 grows, it moves to pod0c0.
resize-cpu pod0 pod0c0 1
wait-resize-state pod0 pod0c0 1
verify-cpu-max pod0 pod0c0 1
CPU=3 MEM=100M ANN0="$balloon: fixed4" create guaranteed
verify-balloons "4 pod0c0" "4 pod1c0 pod2c0"
save-placement
resize-cpu pod1 pod1c0 2
wait-resize-state pod1 pod1c0 2
verify-balloons "4 pod0c0 pod1c0" "4 pod2c0"
verify-pinning-unchanged pod0c0 pod2c0

# Inflate: the balloon of pod3c0 has no fixed size. It grows with pod3c0,
# and the other containers keep their CPUs.
CPU=1 MEM=100M ANN0="$balloon: dynamic" create guaranteed
verify-balloons "1 pod3c0" "4 pod0c0 pod1c0" "4 pod2c0"
save-placement
weight_before=$(container-cgroup pod3 pod3c0 cpu.weight)
resize-cpu pod3 pod3c0 3
wait-resize-state pod3 pod3c0 3
verify-balloons "3 pod3c0" "4 pod0c0 pod1c0" "4 pod2c0"
verify-pinning-unchanged pod0c0 pod1c0 pod2c0
weight=$(container-cgroup pod3 pod3c0 cpu.weight)
[ "$weight" -gt "$weight_before" ] ||
    error "pod3c0 grew from 1 to 3 CPUs, but its cpu.weight went from $weight_before to $weight"

# pod4c0 joins the balloon, and the policy pins pod3c0 again. pod3c0 keeps
# the CPU weight and quota of its new size.
CPU=1 MEM=100M ANN0="$balloon: dynamic" create guaranteed
verify-balloons "4 pod3c0 pod4c0" "4 pod0c0 pod1c0" "4 pod2c0"
verify-cpu-max pod3 pod3c0 3
[ "$(container-cgroup pod3 pod3c0 cpu.weight)" == "$weight" ] ||
    error "cpu.weight of pod3c0 changed when pod4c0 joined its balloon"

# Deflate: pod3c0 shrinks, and both containers stay in the smaller balloon.
resize-cpu pod3 pod3c0 1
wait-resize-state pod3 pod3c0 1
verify-balloons "2 pod3c0 pod4c0" "4 pod0c0 pod1c0" "4 pod2c0"

# Refuse for lack of free CPUs: pod3c0 cannot grow to 7 CPUs, because only
# 5 CPUs of the node are free. When pod2 is deleted, 4 more CPUs are free,
# and the kubelet's own retry succeeds.
refuse-resize pod3 pod3c0 7
delete-pods pod2
wait-resize-state pod3 pod3c0 7 \
    "the resize of pod3c0 did not succeed after pod2 was deleted"
verify-balloons "8 pod3c0 pod4c0" "4 pod0c0 pod1c0"
resize-cpu pod3 pod3c0 1
wait-resize-state pod3 pod3c0 1

# Two containers of a pod: they are in the only balloon of a type with a
# size limit. pod5c0 cannot grow beyond the limit before pod5c1 shrinks.
CONTCOUNT=2 CPU=1 MEM=100M ANN0="$balloon: single" create guaranteed
resize-cpu pod5 pod5c1 2
wait-resize-state pod5 pod5c1 2
verify-balloons "3 pod5c0 pod5c1" "2 pod3c0 pod4c0" "4 pod0c0 pod1c0"
refuse-resize pod5 pod5c0 2
resize-cpu pod5 pod5c1 1
wait-resize-state pod5 pod5c1 1
wait-resize-state pod5 pod5c0 2 \
    "the resize of pod5c0 did not succeed when pod5c1 shrank"
verify-cpu-max pod5 pod5c0 2
verify-cpu-max pod5 pod5c1 1
verify-pinning-unchanged

# Move to CPUs of the old balloon: pod6c0 grows to 3 CPUs. Its balloon has as
# many CPUs as it can have, and only 2 CPUs of the node are free. The move
# works because pod6c0 leaves its balloon first, which gives up the third CPU.
# pod7c0 stays there.
CPU=1 MEM=100M ANN0="$balloon: upto4" create guaranteed
CPU=3 MEM=100M ANN0="$balloon: upto4" create guaranteed
verify-balloons "4 pod6c0 pod7c0" "3 pod5c0" "2 pod3c0" "4 pod0c0"
save-placement
resize-cpu pod6 pod6c0 3
wait-resize-state pod6 pod6c0 3 \
    "pod6c0 did not grow to the free CPUs and the CPU that its old balloon gave up"
verify-balloons "3 pod6c0" "3 pod7c0" "3 pod5c0 pod5c1" "2 pod3c0 pod4c0" "4 pod0c0 pod1c0"
verify "cpus[\"pod7c0\"].issubset($(saved-cpus pod7c0))"

# Refuse on a full node.
refuse-resize pod4 pod4c0 2

# Restart: while the plugin is not running, nobody refuses the resize of
# pod4c0. The runtime applies it, and a new resize of pod6c0, and leaves the
# CPUs of the containers as they were when refuse-resize saved them. When
# the policy starts, it notices the new sizes and allocates all containers
# again.
helm-terminate
resize-cpu pod6 pod6c0 1
wait-resize-state pod6 pod6c0 1
wait-resize-state pod4 pod4c0 2 \
    "the runtime did not apply the resize of pod4c0 without the plugin"
get-py-allowed
[ "$(pyexec "print(all([${saved_pinning//$'\n'/, }]))")" == True ] ||
    error "the CPUs of containers changed while the plugin was not running"
helm_config="$cfg" helm-launch balloons
for ctr in pod4/pod4c0 pod6/pod6c0; do
    wait-assert-log-contains "default/$ctr: the runtime changed the resources while the plugin was not running" \
        "the policy did not notice the resize of $ctr while it was not running"
done
verify-balloons "4 pod6c0 pod7c0" "3 pod5c0 pod5c1" "3 pod3c0 pod4c0" "4 pod0c0 pod1c0"

# Reconfigure: a new configuration raises the size limit of the balloon of
# pod5, which lets a refused resize succeed. The policy allocates all
# containers again, with the sizes they have now.
refuse-resize pod5 pod5c1 2
e2eish skip "changes the configuration of a running plugin"
helm-reconfigure balloons "$(SINGLE_MAXCPUS=4 instantiate balloons-in-place-resize.cfg)"
wait-resize-state pod5 pod5c1 2 \
    "the resize of pod5c1 did not succeed after its balloon type got a larger size limit"
verify-balloons "4 pod6c0 pod7c0" "4 pod5c0 pod5c1" "3 pod3c0 pod4c0" "4 pod0c0 pod1c0"
e2eish resume

# All containers of the 7 pods have been running all the time.
vm-command "kubectl get pods -o jsonpath='{.items[*].status.containerStatuses[*].restartCount}'"
[ "$COMMAND_OUTPUT" == "0 0 0 0 0 0 0 0" ] ||
    error "containers restarted or are gone, their restart counts are: $COMMAND_OUTPUT"

cleanup-test --helm
