# Helpers which check where containers and balloons are placed, and that a
# refused in-place resize leaves everything where it was.

verify-balloons() { # script API
    # Usage: verify-balloons "SIZE CONTAINER..."...
    #
    # Print the CPUs that the containers can use. Then verify for each
    # argument that its containers share the same SIZE CPUs, and that the
    # containers of different arguments share no CPUs.
    #
    # Example: pod0c0 and pod1c0 are in one balloon and pod2c0 in another:
    #   verify-balloons "4 pod0c0 pod1c0" "1 pod2c0"
    local balloon size first others ctr
    local exprs=() firsts=()
    for balloon in "$@"; do
        read -r size first others <<< "$balloon"
        exprs+=("len(cpus[\"$first\"]) == $size")
        for ctr in $others; do
            exprs+=("cpus[\"$ctr\"] == cpus[\"$first\"]")
        done
        firsts+=("cpus[\"$first\"]")
    done
    if [ "${#firsts[@]}" -gt 1 ]; then
        exprs+=("disjoint_sets($(IFS=,; echo "${firsts[*]}"))")
    fi
    report allowed
    verify "${exprs[@]}"
}

balloon-metrics() { # script API
    # Usage: balloon-metrics
    #
    # Print the metrics of all balloons, one balloon on a line. They tell the
    # CPUs, the shared idle CPUs, the memory nodes, the CPU class and the
    # containers of each balloon.
    vm-command-q "curl --silent --noproxy localhost $verify_metrics_url | grep '^nri_policy_balloons_cores{' | sort"
}

save-placement() { # script API
    # Usage: save-placement
    #
    # Save the CPUs and the memory nodes of all test containers in
    # saved_pinning, and the metrics of all balloons in saved_balloons.
    # saved_pinning has expressions for verify, one on a line, like
    #   cpus["pod0c0"] == {"cpu04", "cpu05"}
    verify
    saved_pinning=$(pyexec '
for name, sets in ("cpus", cpus), ("mems", mems):
    for ctr in sorted(sets):
        print("%s[\"%s\"] == {%s}" % (name, ctr, ", ".join("\"%s\"" % i for i in sorted(sets[ctr]))))')
    [ -n "$saved_pinning" ] || error "there are no test containers to save"
    saved_balloons=$(balloon-metrics)
    [ -n "$saved_balloons" ] || error "the plugin has no metrics of balloons"
}

saved-cpus() { # script API
    # Usage: saved-cpus CONTAINER
    #
    # Print the CPUs that CONTAINER had at the last save-placement, as a
    # python set.
    sed -n "s/^cpus\[\"$1\"\] == //p" <<< "$saved_pinning"
}

verify-pinning-unchanged() { # script API
    # Usage: verify-pinning-unchanged [CONTAINER...]
    #
    # Fail the test unless the CPUs and the memory nodes of each CONTAINER,
    # or of all test containers, are what they were at the last
    # save-placement.
    local exprs containers="${*:-.*}"
    mapfile -t exprs < <(grep -E "\[\"(${containers// /|})\"\]" <<< "$saved_pinning")
    [ "${#exprs[@]}" -gt 0 ] || error "save-placement did not save the pinning of $*"
    report allowed
    verify "${exprs[@]}"
}

verify-placement-unchanged() { # script API
    # Usage: verify-placement-unchanged
    #
    # Fail the test unless the test containers and the balloons are exactly
    # what they were at the last save-placement.
    local now
    verify-pinning-unchanged
    now=$(balloon-metrics)
    [ "$now" == "$saved_balloons" ] ||
        error "the balloons changed from
$saved_balloons
to
$now"
}

refuse-resize() { # script API
    # Usage: refuse-resize POD CONTAINER CPU
    #
    # Resize CONTAINER of POD to CPU with resize-cpu, and fail the test unless
    # the policy refuses the resize and all retries of the kubelet, and
    # nothing changes: no CPUs, memory nodes or balloons, and not the CFS
    # quota of CONTAINER. The resize is still in progress afterwards.
    local pod=$1 ctr=$2 cpu=$3 old_cpu
    old_cpu=$(resize-state "$pod" "$ctr")
    save-placement
    resize-cpu "$pod" "$ctr" "$cpu"
    wait-resize-state "$pod" "$ctr" "$old_cpu PodResizeInProgress:Error" \
        "the resize of $ctr from $old_cpu to $cpu CPUs was not refused"
    retry-refused-resize "$pod"
    verify-cpu-max "$pod" "$ctr" "$old_cpu"
    verify-placement-unchanged
}
