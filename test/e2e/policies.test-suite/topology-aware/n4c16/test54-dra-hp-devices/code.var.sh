# This test verifies the HP devices of the topology-aware policy. PCT runs in
# managed mode, and a CPU class has pctPriority high. So the policy publishes
# an HP device next to each CPU device. The HP room of its punits caps the
# capacity of an HP device. A claim through the HP DeviceClass gets CPUs on
# the HP CLOS. Its release gives the room back. A claim through the generic
# DeviceClass never gets an HP device.
#
# A reconfiguration that renames or removes the HP class fails while a claim
# holds it. The claim keeps its CPUs on the HP CLOS.
#
# The VM has no PCT. So the test seeds the PCT mock with OVERRIDE_SST, as
# test19-cpuclass does. The mock writes its state to a file on the node. The
# test reads the CLOS of each CPU from that file. Each socket is one punit
# with 4 HP CPUs at most. Socket 0 has 3 guaranteed HP CPUs. Socket 1 has 2.
# The HP room is the guaranteed count.
#
# n4c16 has two sockets of two NUMA nodes with four CPUs each: socket 0 has
# CPUs 0-7, socket 1 CPUs 8-15. The test reserves CPU 15.

sst_state_dir=/var/lib/nri-resource-policy/pct-mock

cleanup() {
    cleanup-test --helm --cache --claims
    vm-command "rm -rf $sst_state_dir" || :
}

capacities() {
    # Usage: capacities
    #
    # Print NAME=CAPACITY of each of our CPU and HP devices, sorted, on one
    # line.
    dra-devices | jq -r '.[] | select(.name | startswith("cpudev")) |
                         "\(.name)=\(.capacity["cpu"].value)"' | LC_ALL=C sort | tr '\n' ' '
}

wait-capacities() {
    # Usage: wait-capacities EXPECTED
    #
    # Wait until the capacities of our CPU and HP devices are EXPECTED.
    local expected="$1"
    retry-until --timeout 30 --message "device capacities \"$expected\"" \
        '[ "$(capacities)" == "$expected " ]' ||
        error "device capacities are \"$(capacities)\", expected \"$expected\""
}

clos-cpus() {
    # Usage: clos-cpus CLOS
    #
    # Print the CPUs which the PCT mock has on CLOS, as space separated IDs.
    expand-cpulist "$(vm-command-q "cat $sst_state_dir/state.json" |
        jq -r --argjson id "$1" '[.packages[].clos[]? | select(.id == $id) | .cpus // empty] | join(",")')"
}

wait-clos-cpus() {
    # Usage: wait-clos-cpus CLOS CPUS
    #
    # Wait until the PCT mock has exactly CPUS on CLOS.
    local clos=$1 cpus
    cpus=$(expand-cpulist "$2")
    retry-until --timeout 30 --message "CLOS $clos to have CPUs \"$cpus\"" \
        '[ "$(clos-cpus $clos)" == "$cpus" ]' ||
        error "CLOS $clos has CPUs \"$(clos-cpus "$clos")\", expected \"$cpus\""
}

claim-device() {
    # Usage: claim-device POD
    #
    # Print the device which the scheduler allocated to the claim of POD.
    vm-command-q "kubectl get resourceclaim -o jsonpath='{.status.allocation.devices.results[*].device}' \
        \$(kubectl get pod $1 -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}')"
}

claim-uid() {
    # Usage: claim-uid POD
    #
    # Print the UID of the claim of POD.
    vm-command-q "kubectl get resourceclaim -o jsonpath='{.metadata.uid}' \
        \$(kubectl get pod $1 -o jsonpath='{.status.resourceClaimStatuses[0].resourceClaimName}')"
}

claim() {
    # Usage: claim POD CLASS CPUS SELECTOR
    #
    # Create POD with a claim for CPUS CPUs through the DeviceClass CLASS, from
    # the devices that match the CEL expression SELECTOR. Do not wait for POD.
    NAME=$1 CLASS=$2 CPUS=$3 SELECTOR=$4 wait="" create claim
    NAME=$1 wait="" create claim-pod
}

node0='device.attributes["topology-aware.nri.io"].level == "numanode" && device.attributes["resource.kubernetes.io"].numaNode == 0'

cleanup

# The classes are JSON, so that the configuration patches can reuse them.
shared_cls='{"name": "shared", "minFreq": "min", "maxFreq": "base", "pctPriority": "low"}'
hp_cls='{"name": "hp-cls", "minFreq": "turbo", "maxFreq": "turbo", "pctPriority": "high"}'
CPU_CLASSES="[$shared_cls, $hp_cls]"
pkg0='{"id": 0, "cpus": "0-7", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "0-7", "max_hp_cpus": 4, "guaranteed_hp_cpus": 3}]}'
pkg1='{"id": 1, "cpus": "8-15", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "8-15", "max_hp_cpus": 4, "guaranteed_hp_cpus": 2}]}'
OVERRIDE_SST="{\"supported\": true, \"clos_count\": 4, \"packages\": [$pkg0, $pkg1]}"

helm_config=$(DRA_ENABLED=true \
              RESERVED_CPU="cpuset:15" \
              CPU_CLASSES="$CPU_CLASSES" \
              SHARED_CPUCLASS=shared \
              RESERVED_CPUCLASS=shared \
              DEBUG_LOGGERS="policy cpuclass" \
              EXTRA_ENV_OVERRIDE_SYS_CPUFREQ='[{"cpus": "0-15", "base": 2900000, "min": 800000, "max": 3800000}]' \
              EXTRA_ENV_OVERRIDE_SST="$OVERRIDE_SST" \
              EXTRA_ENV_OVERRIDE_SST_STATE_DIR="$sst_state_dir" \
    instantiate helm-config.yaml) helm-launch topology-aware

wait-dra-devices

k8s-feature-enabled DRAConsumableCapacity ||
    { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }

vm-command "kubectl get resourceslices -o yaml"

# The shared and reserved pools have all CPUs. Both use the class shared, so
# all CPUs are on the LP CLOS 3. Without a reserved class, CPU 15 would stay
# on CLOS 0.
wait-clos-cpus 3 0-15

# Each CPU device has an HP device next to it. The capacity of an HP device is
# the room of its socket: 3 on socket 0 and 2 on socket 1. The machine HP
# device sums the two.
idle="cpudevmachine=15 cpudevmachinehp=5 cpudevnuma000=4 cpudevnuma000hp=3 cpudevnuma001=4 cpudevnuma001hp=3"
idle+=" cpudevnuma002=4 cpudevnuma002hp=2 cpudevnuma003=3 cpudevnuma003hp=2"
idle+=" cpudevsocket000=8 cpudevsocket000hp=3 cpudevsocket001=7 cpudevsocket001hp=2"
wait-capacities "$idle"

# An HP device has the attributes of its CPU device, and pctPriority high. It
# lists only the HP class in cpuClasses. A CPU device has no pctPriority, and
# does not list the HP class.
cpu_classes=""
hp_classes=""
if k8s-feature-enabled DRAListTypeAttributes; then
    cpu_classes=shared
    hp_classes="hp-cls"
fi
devices=$(dra-devices)
for name in cpudevmachine cpudevnuma000 cpudevnuma001 cpudevnuma002 cpudevnuma003 cpudevsocket000 cpudevsocket001; do
    hp=${name}hp
    [ "$(dra-device "$hp" '.attributes | del(.pctPriority, .cpuClasses) | tojson')" == \
      "$(dra-device "$name" '.attributes | del(.cpuClasses) | tojson')" ] ||
        error "device $hp has attributes $(dra-device "$hp" '.attributes | tojson'), expected those of $name"
    got=$(dra-device "$hp" '"\(.attributes["pctPriority"].string)/\(.attributes["cpuClasses"].strings // [] | join(","))"')
    [ "$got" == "high/$hp_classes" ] ||
        error "device $hp has pctPriority/cpuClasses $got, expected high/$hp_classes"
    got=$(dra-device "$name" '"\(.attributes["pctPriority"].string)/\(.attributes["cpuClasses"].strings // [] | join(","))"')
    [ "$got" == "null/$cpu_classes" ] ||
        error "device $name has pctPriority/cpuClasses $got, expected null/$cpu_classes"
done

# pod0 claims 2 CPUs of NUMA node 0 through the HP DeviceClass. Its CPUs are
# on the HP CLOS. The claim cannot leave node 0. So the CPU devices of node 0,
# socket 0 and the machine drop by 2. The room of socket 0 drops to 1. The HP
# device of node 0 keeps its capacity, because the 2 CPUs are its own claim.
claim pod0 hp.topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod0 Ready
[ "$(claim-device pod0)" == "cpudevnuma000hp" ] ||
    error "the claim of pod0 got device \"$(claim-device pod0)\", expected cpudevnuma000hp"
cpus0=$(dra-claimed-cpus pod0)
[ "$(wc -w <<< "$(expand-cpulist "$cpus0")")" == "2" ] && [ -z "$(cpulist-difference "$cpus0" 0-3)" ] ||
    error "pod0 got claimed CPUs \"$cpus0\", expected 2 CPUs of NUMA node 0"
wait-clos-cpus 0 "$cpus0"
held="cpudevmachine=13 cpudevmachinehp=3 cpudevnuma000=2 cpudevnuma000hp=3 cpudevnuma001=4 cpudevnuma001hp=1"
held+=" cpudevnuma002=4 cpudevnuma002hp=2 cpudevnuma003=3 cpudevnuma003hp=2"
held+=" cpudevsocket000=6 cpudevsocket000hp=1 cpudevsocket001=7 cpudevsocket001hp=2"
wait-capacities "$held"

# pod1 claims 2 CPUs of NUMA node 0 through the generic DeviceClass. It gets
# the CPU device of node 0, and the other 2 CPUs of the node. They stay on the
# LP CLOS.
claim pod1 topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod1 Ready
[ "$(claim-device pod1)" == "cpudevnuma000" ] ||
    error "the claim of pod1 got device \"$(claim-device pod1)\", expected cpudevnuma000"
cpus1=$(dra-claimed-cpus pod1)
[ "$(cpulist-difference 0-3 "$cpus0")" == "$(expand-cpulist "$cpus1")" ] ||
    error "pod1 got claimed CPUs \"$cpus1\", expected the CPUs of NUMA node 0 which pod0 does not have"
wait-clos-cpus 0 "$cpus0"

# The releases give the room back. The CPUs of pod0 go back to the LP CLOS.
delete-pods pod0 pod1
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# pod2 asks the generic DeviceClass for a device with pctPriority. No device
# matches, because the class leaves out HP devices. So pod2 stays pending.
claim pod2 topology-aware.nri.io 1 '"pctPriority" in device.attributes["topology-aware.nri.io"]'
wait-pod-condition --timeout 60 pod2 PodScheduled=false \
    "pod2 was scheduled although the generic DeviceClass leaves out HP devices"
delete-pods pod2

# pod3 holds the HP class. So the plugin refuses a configuration that renames
# or removes it. The claim keeps its CPUs on the HP CLOS, and the capacities
# stay. The original classes apply again after each refusal.
claim pod3 hp.topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod3 Ready
uid3=$(claim-uid pod3)
cpus3=$(dra-claimed-cpus pod3)
wait-clos-cpus 0 "$cpus3"
wait-capacities "$held"
for classes in "[$shared_cls, ${hp_cls/hp-cls/hp-new}]" "[$shared_cls]"; do
    patch-policy-config "{\"spec\":{\"cpuClasses\":$classes}}"
    wait-config-status Failure 90s
    verify-config-status-error "DRA claim $uid3 cannot keep its CPU class"
    wait-clos-cpus 0 "$cpus3"
    wait-capacities "$held"
    patch-policy-config "{\"spec\":{\"cpuClasses\":$CPU_CLASSES}}"
    wait-config-status Success 90s
done
delete-pods pod3
wait-clos-cpus 3 0-15
wait-capacities "$idle"

cleanup
