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
# The test makes CPUs unavailable with availableResources. The running plugin
# refuses that while a claim holds them or needs their HP room. A restart then
# moves an HP claim within the HP room. Claims on smaller HP devices get the
# room first. The restart fails if a claim cannot move. An unavailable CPU
# stays on the HP CLOS, because the PCT reset puts it there. So it takes HP
# room.
#
# The test makes the CDI spec directory immutable. So the prepare of an HP
# claim fails after the claim got the HP class. The policy gives the room
# back. A failed test makes the directory writable again.
#
# At the end, the test launches the plugin again with HP room in NUMA node 0
# only. A claim has an ordinary request on socket 0 and an HP request on the
# machine. The ordinary request leaves node 0 to the HP request. If that needs
# CPUs of another claim, the other claim moves.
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
    # A killed run can leave the CDI spec directory immutable.
    vm-command "chattr -i /var/run/cdi" || :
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

hp-requests() {
    # Usage: hp-requests POD
    #
    # Create POD with a claim of two requests. cpus0 asks the generic
    # DeviceClass for 4 CPUs of socket 0. cpus1 asks the HP DeviceClass for 3
    # HP CPUs of the machine. Container c0 of POD names cpus0, c1 names cpus1.
    # Do not wait for POD.
    NAME=$1 CLASS0=topology-aware.nri.io CPUS0=4 SELECTOR0="$socket0" \
        CLASS1=hp.topology-aware.nri.io CPUS1=3 SELECTOR1="$machine" wait="" create hp-requests-claim
    NAME=$1 wait="" create requests-pod
}

verify-claimed() {
    # Usage: verify-claimed POD N CPUS [CONTAINER]
    #
    # Fail the test unless the claim of POD holds N CPUs, all of them in CPUS.
    # With CONTAINER, check only the CPUs of the request that it names.
    local got
    got=$(dra-claimed-cpus "$1" "${4:-}")
    [ "$(wc -w <<< "$(expand-cpulist "$got")")" == "$2" ] && [ -z "$(cpulist-difference "$got" "$3")" ] ||
        error "$1 got claimed CPUs \"$got\", expected $2 CPUs of $3"
}

wait-on-claim() {
    # Usage: wait-on-claim POD
    #
    # Wait until the container of POD runs on the CPUs of its claim.
    local pod=$1
    retry-until --timeout 30 --message "$pod to run on its claimed CPUs" \
        '[ "$(expand-cpulist "$(container-cpus $pod ${pod}c0)")" == "$(expand-cpulist "$(dra-claimed-cpus $pod)")" ]' ||
        error "$pod runs on CPUs \"$(container-cpus "$pod" "${pod}c0")\", its claim has \"$(dra-claimed-cpus "$pod")\""
}

unavailable-cpus() {
    # Usage: unavailable-cpus [CPUS]
    #
    # Patch availableResources so that the policy may use all CPUs but CPUS.
    # Without CPUS, remove availableResources.
    local available=null
    if [ -n "${1:-}" ]; then
        available="{\"cpu\":\"cpuset:$(cpulist-difference 0-15 "$1" | tr ' ' ,)\"}"
    fi
    patch-policy-config "{\"spec\":{\"availableResources\":$available}}"
}

machine='device.attributes["topology-aware.nri.io"].level == "machine"'
node0='device.attributes["topology-aware.nri.io"].level == "numanode" && device.attributes["resource.kubernetes.io"].numaNode == 0'
node1='device.attributes["topology-aware.nri.io"].level == "numanode" && device.attributes["resource.kubernetes.io"].numaNode == 1'
socket0='device.attributes["topology-aware.nri.io"].level == "socket" && device.attributes["topology-aware.nri.io"].socketID == 0'
socket1='device.attributes["topology-aware.nri.io"].level == "socket" && device.attributes["topology-aware.nri.io"].socketID == 1'

cleanup

# The classes are JSON, so that the configuration patches can reuse them.
shared_cls='{"name": "shared", "minFreq": "min", "maxFreq": "base", "pctPriority": "low"}'
hp_cls='{"name": "hp-cls", "minFreq": "turbo", "maxFreq": "turbo", "pctPriority": "high"}'
CPU_CLASSES="[$shared_cls, $hp_cls]"
pkg0='{"id": 0, "cpus": "0-7", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "0-7", "max_hp_cpus": 4, "guaranteed_hp_cpus": 3}]}'
pkg1='{"id": 1, "cpus": "8-15", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "8-15", "max_hp_cpus": 4, "guaranteed_hp_cpus": 2}]}'
launch() {
    # Usage: launch PACKAGES
    #
    # Launch the plugin with the PCT mock seeded with the JSON list PACKAGES.
    # Wait for its DRA devices.
    helm_config=$(DRA_ENABLED=true \
                  RESERVED_CPU="cpuset:15" \
                  CPU_CLASSES="$CPU_CLASSES" \
                  SHARED_CPUCLASS=shared \
                  RESERVED_CPUCLASS=shared \
                  DEBUG_LOGGERS="policy cpuclass" \
                  EXTRA_ENV_OVERRIDE_SYS_CPUFREQ='[{"cpus": "0-15", "base": 2900000, "min": 800000, "max": 3800000}]' \
                  EXTRA_ENV_OVERRIDE_SST="{\"supported\": true, \"clos_count\": 4, \"packages\": $1}" \
                  EXTRA_ENV_OVERRIDE_SST_STATE_DIR="$sst_state_dir" \
        instantiate helm-config.yaml) helm-launch topology-aware
    wait-dra-devices
}

launch "[$pkg0, $pkg1]"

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

# A CPU of pod4 becomes unavailable. The running plugin refuses that. A
# restart moves the claim to other CPUs of NUMA node 0. The unavailable CPU
# stays on the HP CLOS and takes HP room. So socket 0 has no HP room left, and
# the HP devices of node 1 and socket 0 go away.
claim pod4 hp.topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod4 Ready
cpus4=$(dra-claimed-cpus pod4)
wait-clos-cpus 0 "$cpus4"
lost=$(expand-cpulist "$cpus4")
lost=${lost%% *}
unavailable-cpus "$lost"
wait-config-status Failure 90s
wait-clos-cpus 0 "$cpus4"
restart-plugin
wait-config-status Success 60s
plugin-log "DRA claim $(claim-uid pod4).*moved it from CPUs" ||
    error "the plugin did not move the claim of pod4"
verify-claimed pod4 2 "$(cpulist-difference 0-3 "$lost" | tr ' ' ,)"
wait-on-claim pod4
moved=$(dra-claimed-cpus pod4)
wait-clos-cpus 0 "$moved,$lost"
lost_cpu="cpudevmachine=12 cpudevmachinehp=2 cpudevnuma000=1 cpudevnuma000hp=2 cpudevnuma001=4"
lost_cpu+=" cpudevnuma002=4 cpudevnuma002hp=2 cpudevnuma003=3 cpudevnuma003hp=2"
lost_cpu+=" cpudevsocket000=5 cpudevsocket001=7 cpudevsocket001hp=2"
wait-capacities "$lost_cpu"
unavailable-cpus
wait-config-status Success 90s
wait-clos-cpus 0 "$moved"
delete-pods pod4
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# pod5 holds 2 HP CPUs of socket 0 through the machine HP device. pod6 holds 1
# HP CPU of NUMA node 1. A free CPU of node 1 becomes unavailable. So socket 0
# has room for 2 claimed HP CPUs. The running plugin refuses that. On a
# restart, the claim on the smaller HP device gets the room first. So pod6
# keeps its CPU, and pod5 moves to socket 1.
claim pod5 hp.topology-aware.nri.io 2 "$machine"
wait-pod-condition --timeout 60 pod5 Ready
verify-claimed pod5 2 0-7
claim pod6 hp.topology-aware.nri.io 1 "$node1"
wait-pod-condition --timeout 60 pod6 Ready
verify-claimed pod6 1 4-7
cpus5=$(dra-claimed-cpus pod5)
cpus6=$(dra-claimed-cpus pod6)
wait-clos-cpus 0 "$cpus5,$cpus6"
free=$(cpulist-difference 4-7 "$cpus5,$cpus6")
free=${free%% *}
unavailable-cpus "$free"
wait-config-status Failure 90s
wait-clos-cpus 0 "$cpus5,$cpus6"
restart-plugin
wait-config-status Success 60s
[ "$(dra-claimed-cpus pod6)" == "$cpus6" ] ||
    error "pod6 got claimed CPUs \"$(dra-claimed-cpus pod6)\" after the restart, expected \"$cpus6\""
verify-claimed pod5 2 8-14
wait-on-claim pod5
wait-on-claim pod6
moved=$(dra-claimed-cpus pod5)
wait-clos-cpus 0 "$moved,$cpus6,$free"
unavailable-cpus
wait-config-status Success 90s
delete-pods pod5 pod6
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# pod7 holds 2 HP CPUs of NUMA node 0. Two CPUs of node 1 become unavailable.
# So socket 0 has room for 1 claimed HP CPU. The claim cannot move. So the
# plugin fails to start until the CPUs are available again. The claim then
# keeps its CPUs.
claim pod7 hp.topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod7 Ready
uid7=$(claim-uid pod7)
cpus7=$(dra-claimed-cpus pod7)
wait-clos-cpus 0 "$cpus7"
unavailable-cpus 4,5
wait-config-status Failure 90s
wait-clos-cpus 0 "$cpus7"
restart-plugin --no-wait
wait-config-status-error "failed to initialize.*DRA claim $uid7.*HP room" 60
unavailable-cpus
# The plugin restarts with the crash-loop backoff of the kubelet.
follow-plugin --timeout 180s
wait-config-status Success 60s
[ "$(dra-claimed-cpus pod7)" == "$cpus7" ] ||
    error "pod7 got claimed CPUs \"$(dra-claimed-cpus pod7)\" after the restart, expected \"$cpus7\""
wait-on-claim pod7
wait-clos-cpus 0 "$cpus7"
delete-pods pod7
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# The CDI spec directory is immutable. So the prepare of pod8 fails after its
# claim got the HP class. The policy gives the CPUs and the HP room back. The
# kubelet retries the prepare. It succeeds once the directory is writable.
# The trap makes it writable again if the test fails before that.
trap 'vm-command "chattr -i /var/run/cdi"' EXIT
vm-command "chattr +i /var/run/cdi"
claim pod8 hp.topology-aware.nri.io 2 "$node0"
wait-pod-condition --timeout 60 pod8 PodScheduled
uid8=$(claim-uid pod8)
retry-until --timeout 60 --message "the prepare of the claim of pod8 to fail" \
    'plugin-log "failed to write CDI spec of claim $uid8"' ||
    error "the prepare of the claim of pod8 did not fail"
wait-clos-cpus 3 0-15
wait-capacities "$idle"
vm-command "chattr -i /var/run/cdi"
trap - EXIT
wait-pod-condition --timeout 120 pod8 Ready
verify-claimed pod8 2 0-3
wait-clos-cpus 0 "$(dra-claimed-cpus pod8)"
delete-pods pod8
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# A second seed gives socket 0 two punits, one per NUMA node. Only NUMA node 0
# has HP room, for 3 HP CPUs. A punit without max_hp_cpus has no HP room. So
# only node 0, socket 0 and the machine have HP devices.
cleanup
pkg0='{"id": 0, "cpus": "0-7", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "0-3", "max_hp_cpus": 4, "guaranteed_hp_cpus": 3}, {"id": 1, "cpus": "4-7"}]}'
pkg1='{"id": 1, "cpus": "8-15", "tf_supported": true, "cp_supported": true, "punits": [{"id": 0, "cpus": "8-15"}]}'
launch "[$pkg0, $pkg1]"
wait-clos-cpus 3 0-15
idle="cpudevmachine=15 cpudevmachinehp=3 cpudevnuma000=4 cpudevnuma000hp=3 cpudevnuma001=4"
idle+=" cpudevnuma002=4 cpudevnuma003=3 cpudevsocket000=8 cpudevsocket000hp=3 cpudevsocket001=7"
wait-capacities "$idle"

# The ordinary request of pod9 picks CPUs first, because its device is
# smaller. It leaves NUMA node 0 to the HP request. So it gets node 1.
hp-requests pod9
wait-pod-condition --timeout 60 pod9 Ready
verify-claimed pod9 4 4-7 pod9c0
verify-claimed pod9 3 0-3 pod9c1
wait-clos-cpus 0 "$(dra-claimed-cpus pod9 pod9c1)"
delete-pods pod9
wait-clos-cpus 3 0-15
wait-capacities "$idle"

# pod10 and pod11 keep the machine claim of pod12 off NUMA node 0 and socket
# 1. So pod12 gets CPUs of node 1. pod13 makes the same claim as pod9. Its HP
# request needs 3 CPUs of node 0. So its ordinary request finds only 3 free
# CPUs of socket 0, and pod12 moves to socket 1.
claim pod10 topology-aware.nri.io 4 "$node0"
claim pod11 topology-aware.nri.io 7 "$socket1"
wait-pod-condition --timeout 60 pod10 Ready
wait-pod-condition --timeout 60 pod11 Ready
claim pod12 topology-aware.nri.io 2 "$machine"
wait-pod-condition --timeout 60 pod12 Ready
verify-claimed pod12 2 4-7
delete-pods pod10 pod11
hp-requests pod13
wait-pod-condition --timeout 60 pod13 Ready
verify-claimed pod13 4 0-7 pod13c0
verify-claimed pod13 3 0-3 pod13c1
wait-clos-cpus 0 "$(dra-claimed-cpus pod13 pod13c1)"
[ -n "$(cpulist-difference "$(dra-claimed-cpus pod12)" 0-7)" ] ||
    error "pod12 got claimed CPUs \"$(dra-claimed-cpus pod12)\", expected some CPUs of socket 1"
wait-on-claim pod12
delete-pods pod12 pod13
wait-clos-cpus 3 0-15
wait-capacities "$idle"

cleanup
