# This test verifies the CPU classes of DRA claims in the topology-aware
# policy. Every CPU device lists the classes a claim may use in its cpuClasses
# attribute. The Helm chart adds a DeviceClass for each of these classes. A
# claim through such a DeviceClass gets CPUs with that class. A restart keeps
# the class. A release gives the CPUs the shared pool class back. A claim for a
# class which no device lists stays unscheduled. Without DRAListTypeAttributes,
# no device lists a class. The plugin then logs a warning.
#
# The VM has no cpufreq files. So the test fakes them with
# OVERRIDE_SYS_CPUFREQ. It reads each CPU's class from the cpuclass debug log.
# The plugin logs a class before it writes it to sysfs. The write then fails.
# The plugin only logs the failure.

cleanup() {
    vm-command "kubectl delete deviceclass eco.topology-aware.nri.io --ignore-not-found" || :
    cleanup-test --helm --cache --claims
}

cpu-class() {
    # Usage: cpu-class CPU
    #
    # Print the CPU class which the plugin enforced last on CPU. Print nothing
    # if it enforced none.
    plugin-log --tail 1 "enforcing cpu frequency from class .* on cpu $1\$" > /dev/null
    sed -E 's/.*from class "([^@"]*)[@"].*/\1/' <<< "$COMMAND_OUTPUT"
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
if ! k8s-feature-enabled DRAListTypeAttributes; then
    [ -z "$(dra-devices | jq -r '.[] | select(.attributes["cpuClasses"]) | .name')" ] ||
        error "a device lists cpuClasses without DRAListTypeAttributes"
    plugin-log "claims through a CPU class DeviceClass cannot be scheduled" > /dev/null ||
        error "the plugin did not warn about CPU class claims without DRAListTypeAttributes"
    cleanup
    exit 0
fi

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
wait-cpu-class "$cpus0" powersave

# A restart sets powersave again on the claimed CPUs.
restart-plugin
wait-dra-devices
wait-cpu-class "$cpus0" powersave

# The release gives the CPUs the shared pool class.
delete-pods pod0
wait-cpu-class "$cpus0" shared

# No device lists the class eco. So the scheduler cannot allocate a claim
# through the eco DeviceClass. pod1 stays pending.
NAME=eco-deviceclass wait="" create eco-deviceclass
NAME=pod1 CLASS=eco CPUS=2 wait="" create class-claim
NAME=pod1 wait="" create claim-pod
wait-pod-condition --timeout 60 pod1 PodScheduled=false \
    "pod1 was scheduled although no device lists the class eco"

cleanup
