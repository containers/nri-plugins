# This test verifies the topology-aware DRA memory devices of nodes without
# CPUs. Each such node gets the socket of its closest DRAM node. A socket and
# the machine get a device for each memory type. A claim on an HBM or a PMEM
# device gets memory of the claimed type. A container holding the claim runs
# in the socket of the claimed node. A claim keeps its memory across a
# restart.
#
# n6-hbm-cxl has two sockets. Each socket has one DRAM node with CPUs, one
# HBM node and one PMEM node. Socket 0 has CPUs 0-3, DRAM node 0, HBM node 2
# and PMEM node 4. Socket 1 has CPUs 4-7, DRAM node 1, HBM node 3 and PMEM
# node 5.

cleanup() {
    cleanup-test --helm --cache --claims
}

socket-of-node() {
    # Usage: socket-of-node NODE
    #
    # Print the socket of NODE.
    echo $(( $1 % 2 ))
}

in-socket() {
    # Usage: in-socket SOCKET IDS KIND
    #
    # Succeed if every ID in the list IDS is in SOCKET. KIND is "cpus" for
    # CPU IDs and "nodes" for memory node IDs.
    local socket=$1 ids=$2 kind=$3 id
    for id in $(expand-cpulist "$ids"); do
        case $kind in
            cpus) [ $(( id / 4 )) == "$socket" ] || return 1 ;;
            nodes) [ "$(socket-of-node "$id")" == "$socket" ] || return 1 ;;
        esac
    done
}

type-selector() {
    # Usage: type-selector SOCKET TYPE
    #
    # Print a CEL expression that selects the socket device of memory type
    # TYPE in SOCKET. The CPU devices of the socket have no memoryType. So
    # the expression first checks that the device has it.
    local attrs='device.attributes["topology-aware.nri.io"]'
    echo "$attrs.level == \"socket\" && device.attributes[\"topology-aware.nri.io\"].socketID == $1 &&" \
        "\"memoryType\" in $attrs && $attrs.memoryType == \"$2\""
}

check-type-claim() {
    # Usage: check-type-claim POD NODE
    #
    # Check that the POD claim got memory node NODE. Check that the POD
    # container runs on the CPUs and the memory nodes of the NODE socket. Its
    # cpuset.mems must also have NODE.
    local pod=$1 node=$2 socket mems cpus
    socket=$(socket-of-node "$node")
    [ "$(claimed-mems "$pod")" == "$node" ] ||
        error "$pod got claimed memory nodes \"$(claimed-mems "$pod")\", expected $node"
    mems=$(container-mems "$pod" "${pod}c0")
    grep -qw "$node" <<< "$(expand-cpulist "$mems")" ||
        error "$pod runs on memory nodes $mems, expected them to have $node"
    in-socket "$socket" "$mems" nodes ||
        error "$pod runs on memory nodes $mems, expected only nodes of socket $socket"
    cpus=$(container-cpus "$pod" "${pod}c0")
    in-socket "$socket" "$cpus" cpus ||
        error "$pod runs on CPUs $cpus, expected only CPUs of socket $socket"
}

cleanup

helm_config=$(DRA_ENABLED=true instantiate helm-config.yaml) helm-launch topology-aware

wait-dra-devices

k8s-feature-enabled DRAConsumableCapacity ||
    { cleanup; skip-test "DRAConsumableCapacity is not enabled"; }

vm-command "kubectl get resourceslices -o yaml"

# The policy publishes a device for each node, and a device for each memory
# type in each socket and in the machine.
names="memdevmachine memdevmachinehbm memdevmachinepmem"
names+=" memdevnuma000 memdevnuma001 memdevnuma002 memdevnuma003 memdevnuma004 memdevnuma005"
names+=" memdevsocket000 memdevsocket000hbm memdevsocket000pmem"
names+=" memdevsocket001 memdevsocket001hbm memdevsocket001pmem"
idle=$(mem-capacities)
idle=${idle% }
echo "idle memory device capacities: $idle"
got=$(for entry in $idle; do echo -n "${entry%=*} "; done)
[ "${got% }" == "$names" ] ||
    error "memory devices are \"${got% }\", expected \"$names\""

numa='"\(.attributes["level"].string)/\(.attributes["memoryType"].string)/\(.attributes["resource.kubernetes.io/numaNode"].int)/\(.attributes["socketID"].int)"'
types=(DRAM DRAM HBM HBM PMEM PMEM)
for name in $names; do
    type=DRAM
    case $name in
        *hbm) type=HBM ;;
        *pmem) type=PMEM ;;
    esac
    case $name in
        memdevnuma*)
            node=$((10#${name#memdevnuma}))
            expected="numanode/${types[node]}/$node/$(socket-of-node "$node")"
            ;;
        memdevsocket*)
            socket=${name#memdevsocket}
            expected="socket/$type/null/$((10#${socket:0:3}))"
            ;;
        memdevmachine*) expected="machine/$type/null/null" ;;
    esac
    got=$(dra-device "$name" "$numa")
    [ "$got" == "$expected" ] ||
        error "device $name has level/memoryType/numaNode/socketID $got, expected $expected"
done

# Each socket has one node of each memory type. So a socket device and the
# device of its node have the same memory and the same capacity.
for node in 0 1 2 3 4 5; do
    socket=memdevsocket00$(socket-of-node "$node")
    case ${types[node]} in
        HBM) socket+=hbm ;;
        PMEM) socket+=pmem ;;
    esac
    [ "$(capacity "$idle" "$socket")" == "$(capacity "$idle" memdevnuma00$node)" ] ||
        error "device $socket has capacity $(capacity "$idle" "$socket"), expected the capacity $(capacity "$idle" memdevnuma00$node) of memdevnuma00$node"
done

# pod0 claims 256Mi of HBM in socket 0. It gets HBM node 2. pod1 claims 256Mi
# of PMEM in socket 1. It gets PMEM node 5. The scheduler subtracts each claim
# from its socket device itself. So the socket devices keep their capacities.
# The nodes and the machine devices of these types have 256Mi less to give.
mi256=$((256 << 20))
memory-claim pod0 "$(type-selector 0 HBM)" 256Mi
check-type-claim pod0 2
memory-claim pod1 "$(type-selector 1 PMEM)" 256Mi
check-type-claim pod1 5
claimed=$(replaced "$idle" \
    memdevnuma002=$(( $(capacity "$idle" memdevnuma002) - mi256 )) \
    memdevmachinehbm=$(( $(capacity "$idle" memdevmachinehbm) - mi256 )) \
    memdevnuma005=$(( $(capacity "$idle" memdevnuma005) - mi256 )) \
    memdevmachinepmem=$(( $(capacity "$idle" memdevmachinepmem) - mi256 )))
wait-mem-capacities "$claimed"

# A restart keeps both claims. The containers keep their CPUs and memory
# nodes. The capacities stay.
mems0=$(container-mems pod0 pod0c0)
mems1=$(container-mems pod1 pod1c0)
restart-plugin
wait-dra-devices
wait-mem-capacities "$claimed"
check-type-claim pod0 2
check-type-claim pod1 5
[ "$(container-mems pod0 pod0c0)" == "$mems0" ] ||
    error "pod0 runs on memory nodes $(container-mems pod0 pod0c0) after a restart, expected $mems0"
[ "$(container-mems pod1 pod1c0)" == "$mems1" ] ||
    error "pod1 runs on memory nodes $(container-mems pod1 pod1c0) after a restart, expected $mems1"

# Deleting the pods releases their claims. The capacities grow back.
delete-pods pod0 pod1
wait-mem-capacities "$idle"

vm-command "kubectl get resourceslices -o yaml" || :

cleanup

echo "OK: nodes without CPUs in the socket of their closest DRAM node, memory devices for each memory type in each socket and the machine, HBM and PMEM claims on the claimed nodes, and claims kept across a restart"
