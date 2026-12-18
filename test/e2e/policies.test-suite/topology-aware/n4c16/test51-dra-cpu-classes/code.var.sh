# This test verifies the CPU classes of DRA claims in the topology-aware
# policy. Every CPU device lists the classes a claim may use in its cpuClasses
# attribute. The Helm chart adds a DeviceClass for each of these classes. A
# claim through such a DeviceClass gets its CPUs with the class. A restart
# keeps the class. A release gives the CPUs the shared pool class back. A
# claim for a class which no device lists stays unscheduled.
#
# The VM has no cpufreq files. So the test fakes them with
# OVERRIDE_SYS_CPUFREQ, and reads the class of a CPU from the cpuclass debug
# log. The plugin logs a class before it writes it to sysfs. The write then
# fails, and the plugin only logs that.

cleanup() {
    vm-command "kubectl delete deviceclass eco.topology-aware.nri.io --ignore-not-found" || :
    cleanup-test --helm --cache --claims
}

cpu-class() {
    # Usage: cpu-class CPU
    #
    # Print the CPU class which the plugin enforced last on CPU. Print nothing
    # if it enforced none.
    vm-command-q "kubectl -n kube-system logs ds/$(plugin-daemonset) 2>&1 |
                      grep -E 'enforcing cpu frequency from class .* on cpu $1\$' | tail -n 1" |
        sed -E 's/.*from class "([^@"]*)[@"].*/\1/'
}

wait-cpu-class() {
    # Usage: wait-cpu-class CPUS CLASS
    #
    # Wait until the plugin has enforced CLASS last on every CPU of CPUS.
    local class=$2 cpu
    for cpu in $(expand-cpulist "$1"); do
        retry-until --timeout 30 --message "CPU $cpu to get class $class" \
            '[ "$(cpu-class $cpu)" == "$class" ]' ||
            error "CPU $cpu has class \"$(cpu-class "$cpu")\", expected $class"
    done
}

cleanup

CPU_CLASSES="[
  { name: shared     , minFreq: min , maxFreq: base },
  { name: powersave  , minFreq: min , maxFreq: min },
  { name: performance, minFreq: base, maxFreq: turbo } ]"

helm_config=$(DRA_ENABLED=true \
              CPU_CLASSES="$CPU_CLASSES" \
              SHARED_CPUCLASS=shared \
              DEBUG_LOGGERS="policy cpuclass" \
              EXTRA_ENV_OVERRIDE_SYS_CPUFREQ='[{"cpus": "0-15", "base": 2900000, "min": 800000, "max": 3800000}]' \
    instantiate helm-config.yaml) helm-launch topology-aware

wait-dra-devices

k8s-feature-enabled DRAConsumableCapacity ||
    { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }
k8s-feature-enabled DRAListTypeAttributes ||
    { cleanup; skip-test "DRAListTypeAttributes is not enabled"; }

vm-command "kubectl get resourceslices -o yaml"

# Every CPU device lists the three classes, sorted. No memory device lists
# any class.
while read -r name classes; do
    case $name in
        cpudev*) expected="performance,powersave,shared" ;;
        *) expected="" ;;
    esac
    [ "$classes" == "$expected" ] ||
        error "device $name has cpuClasses \"$classes\", expected \"$expected\""
done < <(dra-devices | jq -r '.[] | "\(.name) \(.attributes["cpuClasses"].strings // [] | join(","))"')

# The chart adds one DeviceClass per class.
vm-command "kubectl get deviceclass shared.topology-aware.nri.io powersave.topology-aware.nri.io performance.topology-aware.nri.io" ||
    error "the chart did not add a DeviceClass for each CPU class"

# pod0 claims 2 CPUs through the powersave DeviceClass. pod0 is BestEffort,
# because claims do not count in the pod QoS class. Its claimed CPUs still get
# powersave.
NAME=pod0 CLASS=powersave CPUS=2 wait="" create class-claim
NAME=pod0 create claim-pod
cpus0=$(dra-claimed-cpus pod0)
[ "$(wc -w <<< "$(expand-cpulist "$cpus0")")" == "2" ] ||
    error "pod0 got claimed CPUs \"$cpus0\", expected 2 CPUs"
[ "$(container-cpus pod0 pod0c0)" == "$cpus0" ] ||
    error "pod0 runs on CPUs $(container-cpus pod0 pod0c0), expected its claimed CPUs $cpus0"
wait-cpu-class "$cpus0" powersave

# A restart sets powersave again on the claimed CPUs.
restart-plugin
wait-dra-devices
[ "$(container-cpus pod0 pod0c0)" == "$cpus0" ] ||
    error "pod0 runs on CPUs $(container-cpus pod0 pod0c0) after a restart, expected $cpus0"
wait-cpu-class "$cpus0" powersave

# The release gives the CPUs the shared pool class.
delete-pods pod0
wait-cpu-class "$cpus0" shared

# No device lists the class eco. So the scheduler cannot allocate a claim
# through the eco DeviceClass, and pod1 stays pending.
NAME=eco-deviceclass wait="" create eco-deviceclass
NAME=pod1 CLASS=eco CPUS=2 wait="" create class-claim
NAME=pod1 wait="" create claim-pod
retry-until --timeout 60 --message "the events of pod1 to report its unallocated claim" \
    'vm-command-q "kubectl get events --field-selector involvedObject.name=pod1 -o jsonpath={.items[*].message}" |
         grep -q "cannot allocate all claims"' ||
    error "the events of pod1 do not report its unallocated claim"
vm-command "kubectl get events --field-selector involvedObject.name=pod1"
vm-command "kubectl get pod pod1 -o jsonpath={.status.phase}/{.spec.nodeName}"
[ "$COMMAND_OUTPUT" == "Pending/" ] ||
    error "pod1 has phase/node \"$COMMAND_OUTPUT\", expected Pending and no node"

cleanup

echo "OK: CPU devices list the CPU classes, the chart adds a DeviceClass per class, a claim gets its class on the claimed CPUs, a restart keeps the class, the release resets it, and a claim for a class which no device lists stays pending"
