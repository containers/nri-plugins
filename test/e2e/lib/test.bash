# Shared helpers for test cases (code.var.sh files).
#
# This library is not sourced by run.sh. Instead, run_tests.sh seeds the
# *.source.sh chain with it, so that
#
#   - the helpers live in the same subshell as the test code and nowhere else,
#     and cannot clash with the script API of run.sh, and
#   - any *.source.sh file (test suite, policy, topology or test case level) can
#     override a helper defined here, because those are sourced after this file.
#
# Helpers here are documented in the same format as the script API of run.sh,
# that is, a "# script API" marked function followed by indented comment lines.
# Run "./run.sh help" to print the documentation of all available functions.
#
# Add a helper here if more than one test case needs it. Keep policy-specific
# helpers in POLICY/*.source.sh instead.

# Fail if this was sourced without the primitives it builds on.
if ! type -t vm-command >/dev/null; then
    echo "error: lib/test.bash: lib/vm.bash must be sourced first" >&2
    return 1
fi

###
### Waiting for things to happen
###

retry-until() { # script API
    # Usage: retry-until [--timeout SECS] [--interval SECS] [--message MSG] SNIPPET
    #
    # Evaluate SNIPPET on the host repeatedly until it exits with status 0.
    # Give up after SECS seconds (default 30), waiting SECS seconds between
    # the attempts (default 1). Both must be integers. Print MSG before the
    # first attempt and when giving up.
    #
    # Return 0 if SNIPPET succeeded, non-zero if it did not. Never fails the
    # test, so that the caller can choose between error, command-error and
    # ignoring the timeout.
    #
    # SNIPPET is evaluated, so single-quote it to have the values it refers to
    # re-read on every attempt:
    #   retry-until --timeout 10 'vm-command "kubectl get pod $pod"'
    #
    # SNIPPET is evaluated in the scope of this function, so it must not refer
    # to variables named timeout, interval, message or elapsed.
    #
    # This is the host side counterpart of vm-run-until.
    local timeout=30 interval=1 message="" elapsed=0
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --timeout)  timeout="$2"; shift 2;;
            --interval) interval="$2"; shift 2;;
            --message)  message="$2"; shift 2;;
            --)         shift; break;;
            *)          error "retry-until: unknown option \"$1\"";;
        esac
    done
    if [ -n "$message" ]; then
        echo "waiting for: $message"
    fi
    while true; do
        if eval "$*"; then
            return 0
        fi
        if [ "$elapsed" -ge "$timeout" ]; then
            break
        fi
        sleep "$interval"
        elapsed=$(( elapsed + interval ))
    done
    echo "timeout after ${timeout}s${message:+ waiting for: $message}" >&2
    return 1
}

container-state() { # script API
    # Usage: container-state POD CONTAINER
    #
    # Print the state object of CONTAINER of POD, and store it in
    # COMMAND_OUTPUT. CONTAINER is a container name, the index of a container
    # in the pod, or empty for all containers of the pod.
    local pod=$1 ctr=$2 jqsel
    if [ -z "$ctr" ]; then
        jqsel='.[]'
    elif [[ "$ctr" =~ ^[0-9]+$ ]]; then
        jqsel=".[$ctr]"
    else
        jqsel="map(select(.name == \"$ctr\")) | .[0]"
    fi
    vm-command "kubectl get pod $pod -ojson | \
        jq '.status.containerStatuses | $jqsel | .state'"
}

wait-container-waiting-reason() { # script API
    # Usage: wait-container-waiting-reason POD CONTAINER REASON [TIMEOUT]
    #
    # Wait until the waiting reason of CONTAINER of POD becomes REASON,
    # TIMEOUT seconds at most, 5 by default. CONTAINER is passed to
    # container-state, so it can also be a container index or empty.
    # Fail the test on timeout.
    local pod=$1 ctr=$2 reason=$3 timeout=${4:-5}
    retry-until --timeout "$timeout" \
        'container-state "$pod" "$ctr" && grep -q "$reason" <<< "$COMMAND_OUTPUT"' || {
        error "container ${ctr:-*} of pod $pod did not enter the $reason state"
    }
}

verify-container-error() { # script API
    # Usage: verify-container-error POD CONTAINER REGEXP [TIMEOUT]
    #
    # Verify that creating CONTAINER of POD failed with an error matching
    # REGEXP. Wait TIMEOUT seconds, 5 by default, for the container to enter
    # the CreateContainerError state, then require REGEXP to match its state.
    #
    # Create the pod with wait="" to keep the framework from waiting for a
    # pod which is never going to become ready:
    #     wait="" CONTCOUNT=1 create guaranteed
    #     verify-container-error pod0 pod0c0 "invalid IRQ affinity"
    local pod=$1 ctr=$2 regexp=$3 timeout=${4:-5}

    wait-container-waiting-reason "$pod" "$ctr" CreateContainerError "$timeout"
    container-state "$pod" "$ctr"
    grep -q "$regexp" <<< "$COMMAND_OUTPUT" ||
        error "expected an error matching \"$regexp\" from creating container ${ctr:-*} of pod $pod"
}

wait-pod-gone() { # script API
    # Usage: wait-pod-gone POD [TIMEOUT]
    #
    # Wait until POD no longer exists, TIMEOUT seconds at most, 30 by default.
    # Fail the test if the pod is still there after that.
    local pod=$1 timeout=${2:-30}
    vm-run-until --timeout "$timeout" "! kubectl get pod $pod -o name 2>/dev/null | grep -q ." || {
        command-error "pod $pod did not disappear within ${timeout}s"
    }
}

wait-pod-condition() { # script API
    # Usage: wait-pod-condition [--timeout SECS] POD CONDITION [MESSAGE]
    #
    # Wait until POD meets CONDITION, SECS seconds at most, 30 by default.
    # Fail the test with MESSAGE if it does not.
    #
    # CONDITION is what "kubectl wait --for=condition=" takes, so it can also
    # be negative: PodScheduled=false waits for the pod to stay unscheduled.
    #
    # Use this where the pod reaches the condition later than at creation,
    # which is what the wait and wait_t parameters of create are for.
    #
    # Example: wait for a pod which had no CPUs to start once it got some:
    #   wait-pod-condition --timeout 120 pod2 Ready "pod2 did not get CPUs"
    local timeout=30
    if [ "$1" == "--timeout" ]; then
        timeout=$2
        shift 2
    fi
    local pod=$1 condition=$2
    vm-command "kubectl wait --timeout=${timeout}s --for=condition=$condition pod/$pod" || {
        command-error "${3:-pod $pod did not reach condition $condition within ${timeout}s}"
    }
}

###
### Launching the plugin
###

relaunch-policy() { # script API
    # Usage: relaunch-policy POLICY [CONFIG]
    #
    # Terminate the plugin if one is running, then launch POLICY with the
    # configuration helm override values in CONFIG. Without CONFIG, launch it
    # with the configuration helm-launch uses by default.
    #
    # Honour the same environment variables as helm-launch.
    #
    # Example:
    #     relaunch-policy balloons "$TEST_DIR/balloons-reserved.cfg"
    local policy=$1 config=$2

    helm-terminate
    if [ -n "$config" ]; then
        helm_config="$config" helm-launch "$policy"
    else
        helm-launch "$policy"
    fi
}

expect-launch-failure() { # script API
    # Usage: expect-launch-failure POLICY [TIMEOUT]
    #
    # Expect launching POLICY to fail within TIMEOUT, 5s by default. Fail the
    # test if the launch succeeds instead.
    #
    # Read the configuration from the helm_config variable, just like
    # helm-launch does. Use this to test that the plugin refuses an invalid
    # configuration:
    #     helm_config=$(instantiate broken-config.yaml) expect-launch-failure balloons
    local policy=$1 timeout=${2:-5s}

    # helm-launch is run in a subshell, because on some failures it calls
    # error, which would otherwise fail the test we expect to fail.
    e2eish-mark expect-launch-failure
    if ( expect_error=1 launch_timeout=$timeout helm-launch "$policy" ); then
        error "launching $policy succeeded, but was expected to fail"
    fi
    echo "launching $policy failed as expected"
}

follow-plugin() { # script API
    # Usage: follow-plugin [--plugin PLUGIN] [--timeout TIMEOUT]
    #
    # Wait until the DaemonSet of PLUGIN, $POLICY by default, is rolled out,
    # TIMEOUT at most, 60s by default, then collect its logs and forward its
    # port again. Fail the test if it is not rolled out in time.
    #
    # Appends to the log of the plugin, so that what an instance printed
    # before a restart stays readable.
    local plugin="" timeout=60s ds
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --plugin)  plugin="$2"; shift 2;;
            --timeout) timeout="$2"; shift 2;;
            *)         error "follow-plugin: unknown option \"$1\"";;
        esac
    done
    ds=ds/$(plugin-daemonset "$plugin")

    vm-command "kubectl rollout status -n kube-system $ds --timeout=$timeout" ||
        error "the plugin is not running"
    vm-start-log-collection --append -n kube-system "$ds"
    vm-port-forward-enable
}

restart-plugin() { # script API
    # Usage: restart-plugin [--plugin PLUGIN] [--timeout TIMEOUT] [--no-wait]
    #
    # Restart the DaemonSet of PLUGIN, $POLICY by default, keeping its cache,
    # then follow it with follow-plugin. With --no-wait, return as soon as the
    # restart is requested, leaving the follow to the caller.
    #
    # Use this to test what the plugin recovers from its cache. helm-terminate
    # followed by helm-launch starts it with the cache of the test it belongs
    # to, which is not the same thing.
    local plugin="" follow=1 ds
    local -a follow_args=()
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --plugin)  plugin="$2"; follow_args+=(--plugin "$2"); shift 2;;
            --timeout) follow_args+=(--timeout "$2"); shift 2;;
            --no-wait) follow=""; shift;;
            *)         error "restart-plugin: unknown option \"$1\"";;
        esac
    done
    ds=ds/$(plugin-daemonset "$plugin")

    vm-command "kubectl rollout restart -n kube-system $ds" ||
        error "failed to restart the plugin"
    [ -z "$follow" ] || follow-plugin "${follow_args[@]}"
}

###
### Metrics and instrumentation
###

# The instrumentation HTTP server of the plugin, and its metrics endpoint.
# The plugin exports these only if its configuration opens the server.
instrumentation_url="http://localhost:8891"
verify_metrics_url="$instrumentation_url/metrics"

verify-metrics-has-line() { # script API
    # Usage: verify-metrics-has-line REGEXP [TIMEOUT]
    #
    # Wait until the metrics of the plugin have a line matching REGEXP, an
    # extended regular expression. Fail the test on timeout, 10s by default.
    local expected_line="$1"
    vm-run-until --timeout "${2:-10}" "echo 'waiting for metrics line: $expected_line' >&2; curl --silent --noproxy localhost $verify_metrics_url | grep -E '$expected_line'" || {
        command-error "expected line '$1' missing from the output"
    }
}

verify-metrics-has-no-line() { # script API
    # Usage: verify-metrics-has-no-line REGEXP [TIMEOUT]
    #
    # Wait until the metrics of the plugin have no line matching REGEXP. Fail
    # the test on timeout, 10s by default.
    local unexpected_line="$1"
    vm-run-until --timeout "${2:-10}" "echo 'checking absence of metrics line: $unexpected_line' >&2; ! curl --silent --noproxy localhost $verify_metrics_url | grep -Eq '$unexpected_line'" || {
        command-error "unexpected line '$1' found from the output"
    }
}

###
### Node resource topology
###

# The kubectl command which addresses the node resource topology of the node.
#
# The name the run resolved, which is the short hostname and the name the node
# is registered under. A host's own hostname can be a fully qualified one.
export nrt_kubectl_get="kubectl get noderesourcetopologies.topology.node.k8s.io ${VM_HOSTNAME:-\$(hostname)}"

nrt-query() { # script API
    # Usage: nrt-query JQ-EXPRESSION
    #
    # Print the result of evaluating JQ-EXPRESSION on the node resource
    # topology of the node, and store it in COMMAND_OUTPUT.
    #
    # JQ-EXPRESSION must not contain single quotes.
    vm-command "$nrt_kubectl_get -o json | jq -r '$1'"
}

nrt-query-q() { # script API
    # Usage: nrt-query-q JQ-EXPRESSION
    #
    # Print the result of evaluating JQ-EXPRESSION on the node resource
    # topology of the node, without logging the command.
    #
    # Use this instead of nrt-query inside a retry loop, which would otherwise
    # log the same command once per attempt.
    #
    # JQ-EXPRESSION must not contain single quotes.
    vm-command-q "$nrt_kubectl_get -o json | jq -r '$1'"
}

nrt-dump() { # script API
    # Usage: nrt-dump
    #
    # Print the node resource topology of the node as YAML, for debugging.
    vm-command "$nrt_kubectl_get -o yaml"
}

nrt-verify-zone-attribute() { # script API
    # Usage: nrt-verify-zone-attribute ZONE ATTRIBUTE REGEXP
    #
    # Fail the test unless the value of ATTRIBUTE of topology zone ZONE
    # matches REGEXP.
    local zone_name=$1
    local attribute_name=$2
    local expected_value_re=$3
    echo ""
    echo "### Verifying topology zone $zone_name attribute $attribute_name value matches $expected_value_re"
    nrt-query ".zones[] | select (.name == \"$zone_name\").attributes[] | select(.name == \"$attribute_name\").value"
    [[ "$COMMAND_OUTPUT" =~ $expected_value_re ]] ||
        command-error "expected zone $zone_name attribute $attribute_name value $expected_value_re, got: $COMMAND_OUTPUT"
}

nrt-verify-zone-resource() { # script API
    # Usage: nrt-verify-zone-resource ZONE RESOURCE FIELD VALUE
    #
    # Fail the test unless FIELD of RESOURCE of topology zone ZONE equals VALUE.
    local zone_name=$1
    local resource_name=$2
    local resource_field=$3
    local expected_value=$4
    echo ""
    echo "### Verifying topology zone $zone_name resource $resource_name field $resource_field equals $expected_value"
    nrt-query ".zones[] | select (.name == \"$zone_name\").resources[] | select(.name == \"$resource_name\").$resource_field"
    [[ "$COMMAND_OUTPUT" == "$expected_value" ]] ||
        command-error "expected zone $zone_name resource $resource_name.$resource_field $expected_value, got: $COMMAND_OUTPUT"
}

###
### Kubernetes features
###

k8s-feature-enabled() { # script API
    # Usage: k8s-feature-enabled GATE
    #
    # Succeed if the feature gate GATE is enabled in the cluster. Fail if it
    # is disabled. Fail the test if the check itself fails. Fail the test if
    # GATE has no check. Only DRAConsumableCapacity, DRAListTypeAttributes and
    # DRANodeAllocatableResources have one.
    #
    # Example:
    #   k8s-feature-enabled DRAConsumableCapacity ||
    #       { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }
    local gate=$1 field path want

    # field is a device field that needs GATE. path tells where field is in
    # the device. want is what the API server returns if it keeps field.
    case "$gate" in
        DRAConsumableCapacity)
            field='allowMultipleAllocations: true'
            path=.allowMultipleAllocations
            want=true
            ;;
        DRAListTypeAttributes)
            field='attributes: {probe: {strings: [a, b]}}'
            path=.attributes.probe.strings
            want='["a","b"]'
            ;;
        DRANodeAllocatableResources)
            field='nodeAllocatableResources: {cpu: {mapping: {deviceMultiplier: 1}}}'
            path=.nodeAllocatableResources.cpu.mapping.deviceMultiplier
            want=1
            ;;
        *)
            error "no check for feature gate $gate"
            ;;
    esac

    # Without GATE, the API server drops field. A server dry run of a slice
    # with field tells whether the server keeps it. With --validate=false, an
    # API server older than field drops it too.
    vm-command "kubectl create --dry-run=server --validate=false -f - \
                    -o jsonpath='{.spec.devices[0]$path}' <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceSlice
metadata:
  generateName: feature-gate-probe-
spec:
  driver: probe.nri.io
  nodeName: ${VM_HOSTNAME:-\$(hostname)}
  pool:
    name: probe
    generation: 0
    resourceSliceCount: 1
  devices:
  - name: probe
    $field
EOF" || {
        # Without DRAListTypeAttributes, the API server drops the list. It
        # then rejects the empty attribute. No other gate fails the dry run.
        # The other gates fail the check below.
        [[ "$COMMAND_OUTPUT" == *"must specify one of"* ]] ||
            error "failed to check feature gate $gate: $COMMAND_OUTPUT"
        return 1
    }
    [ "$COMMAND_OUTPUT" == "$want" ]
}

###
### Node state
###

require-kernel-version() { # script API
    # Usage: require-kernel-version VERSION [REASON]
    #
    # Fail the test unless the kernel of the VM is newer than VERSION. REASON
    # tells why the test needs it. Note that a kernel whose version equals
    # VERSION counts as too old.
    #
    # Example:
    #   require-kernel-version 6.14 "CPU hot-plug may not work"
    local required=$1 reason=$2 newest

    vm-command "uname -r"
    newest=$( ( echo "$required"; echo "$COMMAND_OUTPUT" ) | sort --version-sort | tail -n 1 )
    if [ "$newest" == "$required" ]; then
        error "the guest kernel is older than $required${reason:+: $reason}"
    fi
}

verify-kubepods-cpus() { # script API
    # Usage: verify-kubepods-cpus CPU...
    #
    # Fail the test unless the cpuset of the kubepods cgroup, that is, the root
    # cgroup of all pods, contains all the given CPUs.
    local cpu line cpus=""

    # containerd puts the pods in kubepods, cri-o in kubepods.slice.
    vm-command "grep . /sys/fs/cgroup/kubepods*/cpuset.cpus"

    # With more than one match grep prefixes the lines with the file name.
    while read -r line; do
        [ -n "$line" ] || continue
        cpus="$cpus $(expand-cpulist "$(sed 's/.*://' <<< "$line" | tr -d '[:space:]')")"
    done <<< "$COMMAND_OUTPUT"

    for cpu in "$@"; do
        [[ " $cpus " == *" $cpu "* ]] ||
            command-error "cpu $cpu is missing from the kubepods cpuset.cpus"
    done
}

clear-isolcpus() { # script API
    # Usage: clear-isolcpus
    #
    # Remove isolcpus from the kernel command line of the node, rebooting the
    # node if it is there. Do nothing if it is not.
    #
    # A test which isolates CPUs and does not get to restore the command line,
    # because it failed, leaves the CPUs isolated. That changes CPU pinning for
    # every test which runs after it on the same VM. Call this in a test which
    # needs to be sure that no CPUs are isolated.
    vm-command "grep isolcpus /proc/cmdline" || return 0

    vm-set-kernel-cmdline-reboot ""
    vm-command "grep isolcpus /proc/cmdline" &&
        error "failed to remove isolcpus from the kernel command line"

    echo "isolcpus removed from the kernel command line"
    return 0
}

disable-numa() { # script API
    # Usage: disable-numa [POLICY]
    #
    # Boot the node with a kernel which has NUMA support disabled, and make
    # sure that the container runtime and POLICY, $POLICY by default, are
    # running afterwards. Do nothing if NUMA is already disabled.
    vm-command '[ -d /sys/devices/system/node ]' || {
        e2eish-mark machine numa:json=false
        return 0
    }

    vm-kernel-pkgs-install
    vm-post-reboot-runtime-check "${1:-$POLICY}"

    vm-command '[ -d /sys/devices/system/node ]' &&
        error "failed to disable NUMA in the kernel"
    e2eish-mark machine numa:json=false
    return 0
}

enable-numa() { # script API
    # Usage: enable-numa [POLICY]
    #
    # Boot the node back with a kernel which has NUMA support, and make sure
    # that the container runtime and POLICY, $POLICY by default, are running
    # afterwards. Do nothing if NUMA is already enabled.
    #
    # Set keep_numa_disabled to 1, true or yes to leave the node as it is.
    vm-command '[ -d /sys/devices/system/node ]' && {
        e2eish-mark machine numa:json=true
        return 0
    }

    case "${keep_numa_disabled:-no}" in
        1|true|yes)
            echo "keep_numa_disabled=$keep_numa_disabled, leaving the node without NUMA..."
            return 0
            ;;
    esac

    vm-kernel-pkgs-uninstall
    vm-post-reboot-runtime-check "${1:-$POLICY}"
    e2eish-mark machine numa:json=true
}

###
### CPU lists
###

expand-cpulist() { # script API
    # Usage: expand-cpulist CPULIST
    #
    # Print the CPUs in CPULIST as a sorted list of space separated CPU ids:
    #     expand-cpulist "0-2,5"   prints "0 1 2 5"
    #
    # A list which is already in the expanded form is printed as it is, so
    # this is safe to use for normalizing a list of unknown form.
    local cpus="$1"

    if [ "${cpus//-/}" == "$cpus" ] && [ "${cpus//,/}" == "$cpus" ]; then
        echo $cpus
        return 0
    fi

    python3 -c '
import sys
r = set()
for part in sys.argv[1].split(","):
    if not part:
        continue
    if "-" in part:
        a, b = part.split("-")
        r.update(range(int(a), int(b) + 1))
    else:
        r.add(int(part))
print(" ".join(str(x) for x in sorted(r)))
' "$cpus"
}

cpulist-difference() { # script API
    # Usage: cpulist-difference CPULIST1 CPULIST2
    #
    # Print the CPUs which are in CPULIST1 but not in CPULIST2, as a sorted
    # list of space separated CPU ids:
    #     cpulist-difference "1 2 3 4" "2 3"   prints "1 4"
    #
    # Both lists can be given in either the compact or the expanded form.
    local ids1="$1" ids2="$2"

    ids1=$(expand-cpulist "$ids1")
    ids2=$(expand-cpulist "$ids2")

    python3 -c 'import sys
allc = set(int(x) for x in sys.argv[1].split())
iso = set(int(x) for x in sys.argv[2].split())
print(" ".join(str(x) for x in sorted(allc - iso)))
' "$ids1" "$ids2"
}

container-cpus() { # script API
    # Usage: container-cpus POD CONTAINER
    #
    # Print the cpuset CONTAINER of POD is currently allowed to run on, as
    # read from inside the container. The list is in the compact form, for
    # instance "4-5,12".
    #
    # This is the live cpuset. Use allowed-cpu-ids instead to read the cpuset
    # from the latest snapshot which "report allowed" took.
    #
    # POD is read in $namespace, as create creates it there.
    local pod=$1 ctr=$2 status
    local ns=""
    [ -z "${namespace:-}" ] || ns="-n $namespace"

    status=$(vm-command-q \
        "kubectl exec $pod $ns -c $ctr -- grep Cpus_allowed_list /proc/1/status") ||
        error "failed to read the cpuset of container $ctr of pod $pod"

    tr -d '\t ' <<< "$status" | cut -d ':' -f 2
}

allowed-cpu-ids() { # script API
    # Usage: allowed-cpu-ids CONTAINER
    #
    # Print the CPU ids CONTAINER is allowed to run on, as a sorted list of
    # space separated ids, for instance "4 5 12".
    #
    # This reads the latest snapshot which "report allowed" took, so it needs
    # a preceding report or verify. Use container-cpus instead to read the
    # live cpuset from inside the container.
    pyexec "print(' '.join(str(i) for i in sorted(cpu_ids(cpus['$1']))))"
}

container-mems() { # script API
    # Usage: container-mems POD CONTAINER
    #
    # Print the memory set CONTAINER of POD is currently allowed to run on, as
    # read from inside the container. The list is in the compact form, for
    # instance "0-1,3".
    #
    # This is the live memory set.
    #
    # POD is read in $namespace, as create creates it there.
    local pod=$1 ctr=$2 status
    local ns=""
    [ -z "${namespace:-}" ] || ns="-n $namespace"

    status=$(vm-command-q \
        "kubectl exec $pod $ns -c $ctr -- grep Mems_allowed_list /proc/1/status") ||
        error "failed to read the memory set of container $ctr of pod $pod"

    tr -d '\t ' <<< "$status" | cut -d ':' -f 2
}

wait-cpuset-change() { # script API
    # Usage: wait-cpuset-change POD CONTAINER CPUSET [MESSAGE] [TIMEOUT]
    #
    # Wait until the cpuset of CONTAINER of POD differs from CPUSET, TIMEOUT
    # seconds at most, 30 by default. Fail the test with MESSAGE on timeout.
    # CPUSET is in the compact form container-cpus prints.
    local pod=$1 ctr=$2 cpuset=$3
    local msg=${4:-"container $ctr of pod $pod kept the cpuset $cpuset"}
    local tmo=${5:-30}

    retry-until --timeout "$tmo" "[ \"\$(container-cpus $pod $ctr)\" != '$cpuset' ]" ||
        error "$msg"
}


###
### Resizing containers
###

resize-cpu() { # script API
    # Usage: resize-cpu POD CONTAINER CPU
    #
    # Change the CPU request and limit of CONTAINER of POD to CPU in place,
    # through the resize subresource. The runtime then asks the plugin to
    # update the container, which is how a policy's UpdateResources is
    # reached.
    #
    # In-place pod resizing is on by default from Kubernetes 1.33. On an older
    # cluster the whole run needs
    # k8s_feature_gates=InPlacePodVerticalScaling=true.
    #
    # Note: the update is asynchronous and needs to be waited for. For
    # instance, with
    #     before=$(container-cpus pod0 pod0c0)
    #     resize-cpu pod0 pod0c0 2
    #     wait-cpuset-change pod0 pod0c0 "$before"
    local pod=$1 ctr=$2 cpu=$3
    local ns=""
    [ -z "${namespace:-}" ] || ns="-n $namespace"
    # The patch below is the resize recorded after it, not a change behind the
    # replay's back, which is what e2eish-mark-command flags.
    local e2eish_resize_cpu=1

    vm-command "kubectl patch pod $pod $ns --subresource resize --patch '
spec:
  containers:
  - name: $ctr
    resources:
      requests:
        cpu: $cpu
      limits:
        cpu: $cpu
'" || command-error "failed to resize $ctr of $pod to $cpu CPUs"
    e2eish-mark resize namespace="${namespace:-default}" name="$pod" container="$ctr" cpu="$cpu"
}

resize-state() { # script API
    # Usage: resize-state POD CONTAINER
    #
    # Print the CPU limit which the kubelet reports for CONTAINER of POD,
    # followed by the in-place resize conditions of POD with their reasons,
    # like "4 PodResizeInProgress:Error".
    #
    # POD is read in $namespace, as create creates it there.
    local pod=$1 ctr=$2
    local ns=""
    [ -z "${namespace:-}" ] || ns="-n $namespace"

    vm-command-q "kubectl get pod $pod $ns -o jsonpath='{.status.containerStatuses[?(@.name==\"$ctr\")].resources.limits.cpu}{range .status.conditions[?(@.type==\"PodResizePending\")]} {.type}:{.reason}{end}{range .status.conditions[?(@.type==\"PodResizeInProgress\")]} {.type}:{.reason}{end}'"
}

wait-resize-state() { # script API
    # Usage: wait-resize-state POD CONTAINER STATE [MESSAGE]
    #
    # Wait until resize-state POD CONTAINER prints STATE, 60 seconds at
    # most. Fail the test with MESSAGE if it does not. That is time enough for
    # the kubelet to retry a refused resize.
    #
    # Example: wait until the resize to 4 CPUs has succeeded:
    #   wait-resize-state pod0 pod0c0 4
    local pod=$1 ctr=$2 state=$3 msg=$4
    retry-until --timeout 60 --message "$ctr of $pod in resize state \"$state\"" \
        '[ "$(resize-state "$pod" "$ctr")" == "$state" ]' ||
        error "${msg:-$ctr of $pod is in resize state \"$(resize-state "$pod" "$ctr")\", expected \"$state\"}"
}

retry-refused-resize() { # script API
    # Usage: retry-refused-resize POD [COUNT]
    #
    # Wait until the policy has refused the resize of POD COUNT more times, 3
    # by default, and make the kubelet retry it at once each time. Fail the
    # test if the policy does not refuse a retry.
    #
    # The kubelet synchronizes a pod when its labels change, and retries the
    # resize then. Its log tells that the plugin refused the resize. The label
    # is removed in the end.
    local pod=$1 count=${2:-3} since i refusals
    since=$(vm-command-q "date +%s.%N")
    refusals="journalctl -u kubelet -o cat --since @$since |
                  grep 'Error syncing pod.*failed to update resources.*pod=\"${namespace:-default}/$pod\"'"
    for i in $(seq "$count"); do
        vm-command "kubectl label pod $pod -n ${namespace:-default} --overwrite resize-retry=$i" ||
            command-error "failed to label $pod"
        retry-until --message "the policy to refuse retry $i of the resize of $pod" \
            '[ "$(vm-command-q "$refusals | wc -l")" -ge "$i" ]' ||
            error "the policy did not refuse retry $i of the resize of $pod"
    done
    vm-command "kubectl label pod $pod -n ${namespace:-default} resize-retry-" ||
        command-error "failed to remove the label of $pod"
}

container-cgroup() { # script API
    # Usage: container-cgroup POD CONTAINER FILE
    #
    # Print FILE of the cgroup of CONTAINER of POD, for instance cpu.max, as
    # the container reads it.
    vm-command-q "kubectl exec $1 -c $2 -- cat /sys/fs/cgroup/$3"
}

verify-cpu-max() { # script API
    # Usage: verify-cpu-max POD CONTAINER CPUS
    #
    # Fail the test unless the CFS quota of CONTAINER of POD is CPUS whole
    # CPUs.
    local pod=$1 ctr=$2 cpus=$3 max
    max=$(container-cgroup "$pod" "$ctr" cpu.max)
    [ "$max" == "$(( cpus * 100000 )) 100000" ] ||
        error "$ctr of $pod has cpu.max \"$max\", expected a quota of $cpus CPUs"
}


###
### Scheduling
###

# Scheduling policies, as reported in /proc/PID/sched.
SCHED_OTHER=0
SCHED_FIFO=1
SCHED_RR=2
SCHED_BATCH=3
SCHED_ISO=4
SCHED_IDLE=5
SCHED_DEADLINE=6

verify-sched() { # script API
    # Usage: expected_policy=POLICY expected_prio=PRIO verify-sched CONTAINER
    #
    # Verify the scheduling policy and priority of the process of CONTAINER.
    # POLICY is one of the SCHED_* constants above. Fail the test unless both
    # expected values are given, so that a typo in a variable name cannot turn
    # the verification into a no-op.
    local podXcY=$1

    vm-command "cat /proc/\$(pgrep -f 'echo $podXcY')/sched | grep -E '^((policy)|(prio))'" ||
        command-error "cannot get /proc/PID/sched for $podXcY"

    if [ "$expected_policy" != "" ]; then
        echo "verify scheduling policy of $podXcY is $expected_policy"
        grep -q -E "policy .* $expected_policy" <<< $COMMAND_OUTPUT ||
            error "expected policy $expected_policy not found"
    else
        error "missing verify-sched expected_policy for $podXcY"
    fi

    if [ "$expected_prio" != "" ]; then
        echo "verify scheduling priority of $podXcY is $expected_prio"
        grep -q -E "prio .* $expected_prio" <<< $COMMAND_OUTPUT ||
            error "expected priority $expected_prio not found"
    else
        error "missing verify-sched expected_prio for $podXcY"
    fi
}

###
### Interrupts
###

resolve-irq() { # script API
    # Usage: resolve-irq IRQ
    #
    # Print the number of interrupt IRQ, which is either an interrupt number
    # or an extended regular expression matching a line in /proc/interrupts,
    # for instance ".*ttyS0.*". Fail the test if there is no such interrupt.
    local irq_or_pattern="$1" irq="" interrupts

    interrupts=$(vm-command-q "cat /proc/interrupts" | tr -s ' \t' ' ')

    # Try an interrupt number first, then a pattern.
    irq=$(grep "^ *$irq_or_pattern:" <<< "$interrupts" | cut -d ':' -f1 | tr -d ' ' | head -n 1)
    if [ -z "$irq" ]; then
        irq=$(grep -E "$irq_or_pattern" <<< "$interrupts" | cut -d ':' -f1 | tr -d ' ' | head -n 1)
    fi
    # Reject a match which is not an interrupt number. Without this, a pattern
    # which happens to match the header line, or one of the non-numbered
    # counters at the end of the file, would resolve to garbage.
    if ! [[ "$irq" =~ ^[0-9]+$ ]]; then
        error "no interrupt matching \"$irq_or_pattern\" found in /proc/interrupts"
    fi
    if [ "$irq" != "$irq_or_pattern" ]; then
        echo "interrupt \"$irq_or_pattern\" resolved to irq $irq" >&2
    fi
    echo "$irq"
}

irq-cpu-ids() { # script API
    # Usage: irq-cpu-ids IRQ
    #
    # Print the CPU ids in the affinity of interrupt IRQ, as a sorted list of
    # space separated ids. IRQ is resolved with resolve-irq.
    local irq
    irq=$(resolve-irq "$1") || return 1
    expand-cpulist "$(vm-command-q "cat /proc/irq/$irq/smp_affinity_list" | tr -d '[:space:]')"
}

verify-irq-cpus() { # script API
    # Usage: verify-irq-cpus IRQ EXPECTED [TIMEOUT]
    #
    # Wait until the affinity of interrupt IRQ becomes EXPECTED, TIMEOUT
    # seconds at most, 20 by default. Fail the test otherwise.
    #
    # Both the expected and the observed CPU list are normalized, so EXPECTED
    # can be given in either the compact or the expanded form.
    local irq expected got tmo=${3:-20}

    irq=$(resolve-irq "$1")
    expected=$(expand-cpulist "$2")

    retry-until --timeout "$tmo" 'got=$(irq-cpu-ids "$irq"); [ "$got" == "$expected" ]' || {
        error "irq $irq affinity: expected CPUs '$expected', got '$got'"
    }
    echo "irq $irq affinity is '$got' as expected"
}

###
### Extended resources of the node
###

get-node-resource() { # script API
    # Usage: get-node-resource [--allocatable] NAME
    #
    # Print the capacity, or with --allocatable the allocatable amount, of
    # resource NAME on the test node, and store it in COMMAND_OUTPUT. NAME is
    # an extended resource such as cpuclass.balloons.nri.io/pct-hp, or a
    # standard one such as cpu or memory.
    # Print "missing" if the node does not have the resource at all.
    local field=capacity
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --capacity)    field=capacity; shift;;
            --allocatable) field=allocatable; shift;;
            *)             error "get-node-resource: unknown option \"$1\"";;
        esac
    done
    vm-command "kubectl get nodes -o json | jq -r '.items[] | (.status.$field[\"$1\"] // \"missing\")'"
}

wait-node-resource() { # script API
    # Usage: wait-node-resource [--allocatable] [--timeout SECS] [--interval SECS] NAME VALUE [MESSAGE]
    #
    # Wait until resource NAME on the test node equals VALUE, which can also
    # be the string "missing". Give up after SECS seconds, 30 by
    # default, checking every SECS seconds, 2 by default. Fail the test with
    # MESSAGE on timeout.
    local fieldopt="" tmo=30 ival=2
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --timeout)  tmo="$2"; shift 2;;
            --interval) ival="$2"; shift 2;;
            *)          fieldopt="$1"; shift;;
        esac
    done
    local name=$1 value=$2 msg=${3:-"unexpected amount of $1 on the node"}
    retry-until --timeout "$tmo" --interval "$ival" \
        'get-node-resource $fieldopt "$name" && [ "$COMMAND_OUTPUT" == "$value" ]' || {
        command-error "$msg (expected '$value', got '$COMMAND_OUTPUT')"
    }
}

###
### Fake device plugins
###
### A fake device plugin can be used to publish devices with a chosen
### NUMA node affinity. Among other things, we use such plugins to test
### pod resource API acquired topology hints.
### See scripts/testing/fake-device-plugin for the configuration format.
###

install-fake-device-plugin() { # script API
    # Usage: install-fake-device-plugin
    #
    # Build and install the fake device plugin on the node unless
    # it is already there. The binary is built on the host into the
    # output directory of the test.
    #
    # start-fake-device-plugin calls this, so tests usually use that
    # directly to install and start a fake device plugin in a single
    # go.
    vm-command "command -v fake-device-plugin" && return 0

    local host_plugin="$OUTPUT_DIR/fake-device-plugin"

    [ -f "$host_plugin" ] ||
        GOARCH=amd64 go build -o "$host_plugin" \
            "$nri_resource_policy_src/scripts/testing/fake-device-plugin/fake-device-plugin.go" ||
        error "failed to build $host_plugin"

    vm-put-file "$host_plugin" "/usr/local/bin/fake-device-plugin"
}

start-fake-device-plugin() { # script API
    # Usage: start-fake-device-plugin NAME CONFIG
    #
    # Write CONFIG, the body of a fake device plugin configuration, to
    # NAME.yaml on the node and start a fake device plugin on it. Redirect
    # its output to NAME.output on the node. Install the plugin first if
    # needed.
    #
    # Example, one device on each of two NUMA nodes:
    #     start-fake-device-plugin fake-tpu 'resourceName: tech.com/tpu
    #     devices:
    #     - id: tcomtpu-0-numa0
    #       numaNodes: [0]
    #     - id: tcomtpu-1-numa1
    #       numaNodes: [1]'
    #
    # Wait for the devices to show up before using them:
    #     wait-node-resource --allocatable tech.com/tpu 2
    local name="$1" config="$2"

    install-fake-device-plugin

    vm-command "cat > $name.yaml <<EOF
$config
EOF
" || command-error "failed to write the $name device plugin configuration"

    vm-command "fake-device-plugin -config $name.yaml >& $name.output &" ||
        command-error "failed to start the $name device plugin"
}

stop-fake-device-plugins() { # script API
    # Usage: stop-fake-device-plugins
    #
    # Stop every fake device plugin running on the node. Does nothing if none
    # is running.
    vm-command 'pidof fake-device-plugin && kill $(pidof fake-device-plugin) && sleep 1' || :
}

###
### Resources exported to containers
###

exported-resource() { # script API
    # Usage: exported-resource POD NAME [CONTAINER]
    #
    # Print the resource NAME which the policy exported to the container of
    # POD, or to its container CONTAINER. The policy writes these into
    # /.nri-resource-policy/resources.sh in the container, as shell variable
    # assignments.
    #
    # Example:
    #   verify "cpus['pod0c0'] == cpuset('$(exported-resource pod0 SHARED_CPUS)')"
    vm-command-q "kubectl exec $1 ${3:+-c $3} -- cat /.nri-resource-policy/resources.sh" |
        sed -n "s/^$2=\"\(.*\)\"$/\1/p"
}

###
### Dynamic resource allocation
###

dra-devices() { # script API
    # Usage: dra-devices [DRIVER]
    #
    # Print the devices which DRIVER, "$POLICY.nri.io" by default, publishes
    # in its ResourceSlices, as a JSON array. Does not log the command, so
    # this is safe to call in a retry loop.
    #
    # Pick the fields apart with jq on the host, so that checking many fields
    # of many devices costs a single round trip to the VM.
    #
    # Example: print the capacity of the first device:
    #   dra-devices | jq -r '.[0].capacity["cpu"].value'
    vm-command-q "kubectl get resourceslices -o json |
                      jq '[.items[] | select(.spec.driver == \"${1:-$POLICY.nri.io}\") |
                           .spec.devices[]]'"
}

dra-device() { # script API
    # Usage: dra-device NAME JQ [DEVICES]
    #
    # Print the jq expression JQ of the device NAME in DEVICES, a JSON array
    # which dra-devices printed. DEVICES defaults to $devices, and to a fresh
    # fetch if that is unset.
    #
    # A test which checks many fields of many devices fetches them once into
    # $devices, so that all the checks cost a single round trip to the VM:
    #     devices=$(dra-devices)
    #     socket=$(dra-device cpudevnuma000 '.attributes["socketID"].int')
    local name=$1 expr=$2 json=${3:-${devices:-$(dra-devices)}}

    jq -r --arg name "$name" '.[] | select(.name == $name) | '"$expr" <<< "$json"
}

wait-dra-devices() { # script API
    # Usage: wait-dra-devices [--timeout SECS] [DRIVER]
    #
    # Wait until DRIVER, "$POLICY.nri.io" by default, has published at least
    # one device, SECS seconds at most, 30 by default. Fail the test if it
    # publishes none in time.
    local timeout=30
    if [ "$1" == "--timeout" ]; then
        timeout=$2
        shift 2
    fi
    retry-until --timeout "$timeout" --message "the plugin to publish its devices" \
        "[ -n \"\$(dra-devices $1 | jq -r '.[0].name // empty')\" ]" ||
        error "the plugin published no devices"
}

dra-claimed-cpus() { # script API
    # Usage: dra-claimed-cpus POD [CONTAINER]
    #
    # Print the CPUs which the DRA claim of POD got, as the container of the
    # pod sees them, or as its container CONTAINER does. Prints nothing if the
    # container holds no claim.
    exported-resource "$1" CLAIMED_CPUS "$2"
}

# The CDI spec directory.
cdi_dir=/var/run/cdi
# The UID of the stale spec.
cdi_stale_uid=00000000-dead-beef-0000-000000000000
# The path of the other vendor spec.
cdi_other_spec=$cdi_dir/other.example.com-device_keep.yaml

plant-test-cdi-specs() { # script API
    # Usage: plant-test-cdi-specs [DRIVER]
    #
    # Plant two CDI specs. One is a stale spec of DRIVER, "$POLICY.nri.io" by
    # default. It is a copy of a live claim's spec under another UID. The other
    # is a spec of another vendor. Set cdi_live_spec to the live claim's spec.
    # Fail the test if DRIVER has no spec to copy.
    #
    # A real orphan cannot be made on demand. The plugin removes the claim's
    # spec on unprepare.
    local driver=${1:-$POLICY.nri.io} live
    live=$(vm-command-q "ls $cdi_dir/$driver-device_*.yaml | head -n 1")
    [ -n "$live" ] || error "no CDI spec of $driver to copy"
    vm-command "sed 's/$(basename "${live##*_}" .yaml)/$cdi_stale_uid/g' $live > \
                    $cdi_dir/$driver-device_$cdi_stale_uid.yaml" ||
        error "failed to plant a stale CDI spec"
    vm-command "printf 'cdiVersion: \"0.6.0\"\nkind: other.example.com/device\ndevices:\n- name: keep\n  containerEdits:\n    env:\n    - OTHER=1\n' > $cdi_other_spec" ||
        error "failed to plant the CDI spec of another vendor"
    cdi_live_spec=$live
}

verify-test-cdi-specs() { # script API
    # Usage: verify-test-cdi-specs [DRIVER]
    #
    # Wait until the plugin logs the removal of the stale spec, 30s at most.
    # Then check that the stale spec is gone. Check that the specs of the live
    # claim and of the other vendor are still there.
    local driver=${1:-$POLICY.nri.io}
    vm-run-until "kubectl logs -n kube-system ds/$(plugin-daemonset) |
                  grep 'removed the CDI spec of claim $cdi_stale_uid'" ||
        error "the plugin did not log the removal of the stale CDI spec"
    vm-command "test ! -e $cdi_dir/$driver-device_$cdi_stale_uid.yaml" ||
        error "the plugin left the stale CDI spec in place"
    vm-command "test -e $cdi_live_spec" ||
        error "the plugin removed the CDI spec of a live claim"
    vm-command "test -e $cdi_other_spec" ||
        error "the plugin removed the CDI spec of another vendor"
}

remove-test-cdi-specs() { # script API
    # Usage: remove-test-cdi-specs [DRIVER]
    #
    # Remove both planted specs if they exist.
    # Never fails.
    vm-command "rm -f $cdi_other_spec $cdi_dir/${1:-$POLICY.nri.io}-device_$cdi_stale_uid.yaml" || :
}

###
### The pod of the plugin
###

plugin-daemonset() { # script API
    # Usage: plugin-daemonset [PLUGIN]
    #
    # Print the name of the DaemonSet of PLUGIN, $POLICY by default.
    #
    # This mirrors the daemonset_name defaults of helm-launch.
    local plugin=${1:-$POLICY}
    case "$plugin" in
        *topology*aware*) echo nri-resource-policy-topology-aware;;
        *balloons*)       echo nri-resource-policy-balloons;;
        *template*)       echo nri-resource-policy-template;;
        *memory-policy*)  echo nri-memory-policy;;
        *memtierd*)       echo nri-memtierd;;
        *)                error "plugin-daemonset: unknown plugin \"$plugin\"";;
    esac
}

plugin-pod() { # script API
    # Usage: plugin-pod [PLUGIN]
    #
    # Print the name of the pod which runs PLUGIN, $POLICY by default. Does
    # not log the command, so this is safe to call in a retry loop.
    vm-command-q "kubectl -n kube-system get pods \
                      -l app.kubernetes.io/name=$(plugin-daemonset "$1") \
                      -o jsonpath='{.items[0].metadata.name}'"
}

plugin-container-status() { # script API
    # Usage: plugin-container-status JSONPATH [PLUGIN]
    #
    # Print JSONPATH of the status of the container which runs PLUGIN, $POLICY
    # by default. Does not log the command, so this is safe to call in a retry
    # loop.
    #
    # Example: wait until the plugin has restarted once:
    #   retry-until --timeout 60 '[ "$(plugin-container-status restartCount)" == "1" ]'
    vm-command-q "kubectl -n kube-system get pods \
                      -l app.kubernetes.io/name=$(plugin-daemonset "$2") \
                      -o jsonpath='{.items[0].status.containerStatuses[0].$1}'" |
        tr -d '[:space:]'
}

###
### Reading the log of the plugin
###

plugin-log() { # script API
    # Usage: plugin-log [--plugin PLUGIN] [--tail LINES] [--ignore-case] [--previous] [PATTERN]
    #
    # Print the log of the DaemonSet of PLUGIN, $POLICY by default, and store
    # it in COMMAND_OUTPUT. If PATTERN is given, print only the lines matching
    # it as an extended regular expression, case-insensitively if
    # --ignore-case is given. If LINES is given, print only the last LINES of
    # the matching lines.
    #
    # With --previous, read the log of the previous instance of the plugin
    # instead of the running one. Use this to inspect what an instance which
    # has been restarted printed before it went away.
    #
    # Return non-zero if PATTERN did not match anything, so that the caller
    # can report a missing log line:
    #     plugin-log 'associated cpus .* to CLOS 0' || command-error "no CLOS 0"
    #
    # Retry while the log of the plugin is not available. That happens for
    # instance right after the plugin has restarted.

    # What kubectl says while the log of a container is not readable yet.
    local unavailable="unable to retrieve container logs for"
    local plugin=$POLICY lines="" pattern="" grepopts="-E" cmd previous=""
    while [ "${1#--}" != "$1" ]; do
        case "$1" in
            --plugin)      plugin="$2"; shift 2;;
            --tail)        lines="$2"; shift 2;;
            --ignore-case) grepopts="$grepopts -i"; shift;;
            --previous)    previous="--previous"; shift;;
            --)            shift; break;;
            *)             error "plugin-log: unknown option \"$1\"";;
        esac
    done
    pattern="$1"

    cmd="kubectl -n kube-system logs $previous ds/$(plugin-daemonset "$plugin") 2>&1"
    if [ -n "$pattern" ]; then
        # Keep the transient availability error visible to the retry below.
        # Filtering it out would leave nothing for the retry to notice, and it
        # would give up after a single attempt.
        cmd="$cmd | grep $grepopts -e '$pattern' -e '$unavailable'"
    fi
    if [ -n "$lines" ]; then
        cmd="$cmd | tail -n $lines"
    fi

    retry-until --timeout 15 --interval 3 \
        'vm-command "$cmd"; ! grep -q "$unavailable" <<< "$COMMAND_OUTPUT"' || :

    # The log never became readable. Say so rather than reporting the status of
    # matching the pattern: with the pattern above that status is the status of
    # matching the availability error itself, that is, success.
    if grep -q "$unavailable" <<< "$COMMAND_OUTPUT"; then
        return 1
    fi

    # Report whether PATTERN matched, not whether the log became available.
    return "$COMMAND_STATUS"
}

plugin-log-tail() { # script API
    # Usage: plugin-log-tail [LINES]
    #
    # Print the last LINES lines of the plugin log which match the extended
    # regular expression in $plugin_log_filter, all lines if the variable is
    # unset. LINES defaults to $plugin_log_tail_lines, or 500.
    #
    # This is what the log assertions below look at. Set plugin_log_filter in
    # a test to restrict them to the log of the subsystem under test:
    #     plugin_log_filter='pct(:| mock:)'
    plugin-log --tail "${1:-${plugin_log_tail_lines:-500}}" "${plugin_log_filter:-}" || :
}

assert-log-contains() { # script API
    # Usage: assert-log-contains REGEXP [MESSAGE]
    #
    # Fail the test unless REGEXP, an extended regular expression, matches the
    # plugin log. See plugin-log-tail for which part of the log is inspected.
    local pattern=$1 msg=${2:-"expected log line missing"}
    plugin-log-tail
    grep -E -q "$pattern" <<< "$COMMAND_OUTPUT" || command-error "$msg (pattern: $pattern)"
}

assert-log-not-contains() { # script API
    # Usage: assert-log-not-contains REGEXP [MESSAGE]
    #
    # Fail the test if REGEXP matches the plugin log.
    local pattern=$1 msg=${2:-"unexpected log line"}
    plugin-log-tail
    if grep -E -q "$pattern" <<< "$COMMAND_OUTPUT"; then
        command-error "$msg (unexpected pattern: $pattern)"
    fi
}

wait-assert-log-contains() { # script API
    # Usage: wait-assert-log-contains REGEXP [MESSAGE] [TIMEOUT]
    #
    # Wait until REGEXP matches the plugin log, TIMEOUT seconds at most, 5 by
    # default. Fail the test on timeout, reporting the log which was inspected.
    local pattern=$1 msg=${2:-"expected log line missing"} tmo=${3:-5}
    retry-until --timeout "$tmo" \
        'plugin-log-tail; grep -E -q "$pattern" <<< "$COMMAND_OUTPUT"' ||
        assert-log-contains "$pattern" "$msg"
}

wait-assert-log-grew() { # script API
    # Usage: wait-assert-log-grew REGEXP COUNT [MESSAGE] [TIMEOUT]
    #
    # Wait until the plugin log has more than COUNT lines matching REGEXP,
    # TIMEOUT seconds at most, 5 by default. Fail the test on timeout.
    #
    # Use this instead of wait-assert-log-contains when REGEXP already matched
    # something in an earlier phase of the test, and the point is that a new
    # line shows up.
    local pattern=$1 count=$2 msg=${3:-"expected new log lines"} tmo=${4:-5}
    retry-until --timeout "$tmo" \
        'plugin-log-tail; [ "$(grep -c -E "$pattern" <<< "$COMMAND_OUTPUT")" -gt "$count" ]' ||
        command-error "$msg (pattern: $pattern, expected more than $count lines)"
}

assert-cpu-clos() { # script API
    # Usage: assert-cpu-clos CPUS CLOS [MESSAGE] [TIMEOUT]
    #
    # Wait until the plugin has associated CPUS to CLOS, for instance
    # "CLOS 0". CPUS is an extended regular expression matching a CPU list, so
    # ".*" matches any CPUs.
    local cpus=$1 clos=$2 msg=${3:-"CPUs '$1' not associated to $2"} tmo=${4:-5}
    wait-assert-log-contains "associated cpus $cpus to $clos" "$msg" "$tmo"
}

assert-cpu-freq() { # script API
    # Usage: assert-cpu-freq CPULIST CLASS [MESSAGE] [TIMEOUT]
    #
    # Wait until the plugin has enforced the CPU frequencies of CPU class
    # CLASS on every CPU in CPULIST.
    local cpus=$1 class=$2 msg=$3 tmo=${4:-5} cpu
    for cpu in $(expand-cpulist "$cpus"); do
        wait-assert-log-contains "enforcing cpu frequency from class .$class@.* on cpu $cpu\$" \
            "${msg:-CPU frequency class $class not enforced on cpu $cpu}" "$tmo"
    done
}

###
### Verifying the state of the node
###

# The expression wait-verify is waiting for. A global, so that the snippet
# retry-until evaluates can reach it without quoting it into it.
wait_verify_expr=""

wait-verify-poll() {
    # Refresh the state verify would look at, then evaluate the expression
    # without asserting it. An expression can raise while the state is still
    # settling, a container missing from cpus[] for instance, which counts as
    # not holding yet rather than as an error.
    get-py-allowed
    get-py-cache
    pyexec "
try:
    print(bool($wait_verify_expr))
except Exception:
    print(False)
"
}

wait-verify() { # script API
    # Usage: wait-verify [--timeout SECS] EXPR...
    #
    # Wait until every EXPR is True, SECS seconds at most, 30 by default, then
    # verify them. Takes the same expressions as verify, and fails the test
    # the same way if they do not hold in time.
    #
    # Use this where the expected state is reached eventually rather than at
    # once. Deleting a pod, for instance, waits for its object to go but not
    # for the kubelet to unprepare its DRA claim, so the CPUs the claim held
    # come back to other containers a moment later.
    #
    # Example: wait for a container to get the CPUs of a deleted claim back:
    #   wait-verify "cpus['pod4c0'] == set($shared)"
    local timeout=30 expr
    if [ "$1" == "--timeout" ]; then
        timeout=$2
        shift 2
    fi
    if [ "$#" == 0 ]; then
        verify
        return
    fi
    wait_verify_expr=""
    for expr in "$@"; do
        wait_verify_expr="${wait_verify_expr:+$wait_verify_expr and }($expr)"
    done
    # Poll with pyexec rather than with verify. A verify which does not hold
    # appends to the test summary and stops the test, and neither is right
    # before the last attempt. Verifying once at the end reports the outcome.
    retry-until --timeout "$timeout" '[ "$(wait-verify-poll)" == True ]'
    verify "$@"
}

###
### Generated test scripts
###

run-generated-tests() { # script API
    # Usage: run-generated-tests
    #
    # Run every generated*.sh script of the test directory in parallel, each
    # with an output directory of its own, and wait for all of them to finish.
    # Prefix every line a script prints with the name of the script.
    #
    # End the test with a warning if the directory has no generated script.
    # Writing them is what the generate.sh of the directory does.
    local genscript count=0 paralleloutdir

    for genscript in "$TEST_DIR"/generated*.sh; do
        if [ ! -f "$genscript" ]; then
            continue
        fi
        (
            paralleloutdir="$outdir/parallel$count"
            [ -d "$paralleloutdir" ] && rm -rf "$paralleloutdir"
            mkdir "$paralleloutdir"
            OUTPUT_DIR="$paralleloutdir"
            COMMAND_OUTPUT_DIR="$paralleloutdir/commands"
            mkdir "$COMMAND_OUTPUT_DIR"
            source "$genscript" 2>&1 | sed -u -e "s/^/$(basename "$genscript"): /g"
        ) &
        count=$(( count + 1 ))
    done

    if [ "$count" == "0" ]; then
        echo "WARNING:"
        echo "WARNING: Skipping fuzz tests:"
        echo "WARNING: - Generated tests not found."
        echo "WARNING: - Generate a test by running:"
        echo "WARNING:   $TEST_DIR/generate.sh"
        echo "WARNING: - See test generation options:"
        echo "WARNING:   $TEST_DIR/generate.sh --help"
        echo "WARNING:"
        sleep 5
        exit 0
    fi

    echo "waiting for $count generated tests to finish..."
    wait
}

###
### Ending the test early
###

skip-test() { # script API
    # Usage: skip-test REASON
    #
    # Report the test as skipped because of REASON, and end it. Clean up
    # first: this does not return.
    #
    # Use this where the test cannot tell anything about the plugin, because
    # the cluster or the kernel does not have what it needs. run.sh writes
    # the verdict to summary.txt after the test. It also prints the verdict.
    echo -n "$1" > "$SKIP_FILE"
    exit 0
}

###
### Cleaning up
###

e2eish() { # script API
    # Usage: e2eish skip [REASON] | e2eish resume
    #
    # Mark a block of the test which the e2eish replay cannot replay, from
    # skip to resume. The replay skips the pod changes and the verifies of
    # the block, and goes on after it. Every container the block creates
    # must be gone at resume, otherwise the replay stops there.
    case "$1" in
        skip)
            shift
            e2eish-mark-pods skip reason="$*"
            ;;
        resume)
            e2eish-mark-pods resume
            ;;
        *)
            error "e2eish: unknown command \"$1\", expected skip or resume"
            ;;
    esac
}

delete-pods() { # script API
    # Usage: delete-pods [-n NAMESPACE] {--all | POD...}
    #
    # Delete pods immediately, ignoring pods which do not exist. Delete the
    # pods in NAMESPACE, or in the default namespace if -n is not given.
    #
    # Returns once the pods are gone: kubectl delete waits for that by
    # default. It does not wait for whatever the kubelet does afterwards, such
    # as unpreparing a DRA claim; use wait-verify for that.
    #
    # Never fails, so this is safe to call both before and after a test.
    local ns=""
    if [ "$1" == "-n" ]; then
        ns="-n $2"
        shift 2
    fi
    if [ $# -eq 0 ]; then
        error "delete-pods: expected --all or a list of pods"
    fi
    vm-command "kubectl delete pods $ns $* --now --ignore-not-found=true" || :
}

# The namespaces create-namespaces has made, for cleanup-test to delete again.
# Every test runs in a shell of its own, so this never carries over to the next.
created_namespaces=()

create-namespaces() { # script API
    # Usage: create-namespaces NAMESPACE...
    #
    # Leave each namespace existing and empty: create it unless it is already
    # there, and delete any pods left in it either way. Never fails.
    #
    # Remember/record created namespaces, so cleanup-test can delete them
    # at will.
    local ns
    for ns in "$@"; do
        vm-command "kubectl get namespace $ns > /dev/null 2>&1 || kubectl create namespace $ns" || :
        delete-pods -n "$ns" --all
        created_namespaces+=("$ns")
    done
}

delete-namespaces() { # script API
    # Usage: delete-namespaces NAMESPACE...
    #
    # Delete all pods in the namespaces, then the namespaces themselves.
    # Namespaces which do not exist are ignored. Never fails.
    local ns
    for ns in "$@"; do
        vm-command "kubectl delete pods -n $ns --all --now --ignore-not-found=true
                    kubectl delete namespace $ns --now --ignore-not-found=true" || :
    done
}

cleanup-test() { # script API
    # Usage: cleanup-test [--helm] [--cache] [--claims] [--preserve-namespaces NS[,NS...]]
    #
    # Delete all pods in the default namespace, and the namespaces which
    # create-namespaces made, so that a test both starts from and leaves
    # behind a clean node. With --helm, terminate the helm release, too. With
    # --cache, also remove the policy cache. With --claims, delete the
    # resource claim templates of the node as well.
    #
    # --cache implies --helm: a running plugin writes its cache back out.
    #
    # --preserve-namespaces keeps the listed namespaces alive, for a test
    # which cleans up between its phases but still needs them. They stay
    # remembered, so a later call without the option still deletes them.
    #
    # Never fails, so this is safe to call both before and after a test.
    # Tests with more to clean up than this call it and add the rest.
    local helm="" cache="" claims="" preserve="" ns keep=() drop=()
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --helm)
                helm=1
                ;;
            --cache)
                cache=1
                helm=1
                ;;
            --claims)
                claims=1
                ;;
            --preserve-namespaces)
                preserve=",$2,"
                shift
                ;;
            *)
                error "cleanup-test: unknown option '$1'"
                ;;
        esac
        shift
    done
    delete-pods --all
    if [ -n "$claims" ]; then
        vm-command "kubectl delete resourceclaimtemplates --all --now" || :
    fi
    # Delete the namespaces while the plugin still runs, so that it sees their
    # pods go the same way as the ones above.
    for ns in "${created_namespaces[@]}"; do
        if [ -n "$preserve" ] && [[ "$preserve" == *",$ns,"* ]]; then
            keep+=("$ns")
        else
            drop+=("$ns")
        fi
    done
    if [ "${#drop[@]}" -gt 0 ]; then
        delete-namespaces "${drop[@]}"
    fi
    created_namespaces=("${keep[@]}")
    if [ -n "$helm" ]; then
        helm-terminate || :
    fi
    if [ -n "$cache" ]; then
        remove-policy-cache
    fi
    return 0
}

remove-policy-cache() { # script API
    # Usage: remove-policy-cache
    #
    # Remove the cache file of the resource policy from the node. Never fails.
    #
    # Use this to prevent the cache of a previously running policy from
    # affecting the policy which the test launches.
    vm-command "rm -f /var/lib/nri-resource-policy/cache" || :
}

kill-test-processes() { # script API
    # Usage: kill-test-processes
    #
    # Kill leftover processes of test containers in the VM. Never fails.
    #
    # The patterns match the commands which the pod templates in files/ run.
    # They use a bracket expression so that they do not match the command
    # line of the shell which runs pkill.
    vm-command 'pkill -9 -f "sleep[ ]inf"
                pkill -9 -f "echo[ ]pod"' || :
}

# Helpers for VMs other than the VM of the test (vmdir-*), for VM networks
# (vm-vmnet-ensure) and for Kubernetes clusters of several VMs
# (vm-k8s-reinit).
source "$(dirname "${BASH_SOURCE[0]}")/k8s.bash"
