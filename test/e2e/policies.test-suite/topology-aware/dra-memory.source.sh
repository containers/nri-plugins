# Helpers for the tests of the topology-aware DRA memory devices and memory
# claims.

bytes() {
    # Usage: bytes QUANTITY
    #
    # Print QUANTITY, such as 1993Mi or 2Gi, in bytes.
    local q=$1
    case "$q" in
        *Gi) echo $(( ${q%Gi} << 30 )) ;;
        *Mi) echo $(( ${q%Mi} << 20 )) ;;
        *Ki) echo $(( ${q%Ki} << 10 )) ;;
        *) echo "$q" ;;
    esac
}

mem-capacities() {
    # Usage: mem-capacities
    #
    # Print NAME=BYTES for each memory device of the policy. Print them on
    # one line, sorted by name.
    local name value
    dra-devices | jq -r '.[] | select(.name | startswith("memdev")) | "\(.name) \(.capacity.memory.value)"' |
        sort | while read -r name value; do
            echo -n "$name=$(bytes "$value") "
        done
}

wait-mem-capacities() {
    # Usage: wait-mem-capacities EXPECTED
    #
    # Wait until the memory device capacities are EXPECTED.
    local expected="$1"
    retry-until --timeout 30 --message "memory device capacities \"$expected\"" \
        '[ "$(mem-capacities)" == "$expected " ]' ||
        error "memory device capacities are \"$(mem-capacities)\", expected \"$expected\""
}

capacity() {
    # Usage: capacity CAPACITIES DEVICE
    #
    # Print the DEVICE capacity in CAPACITIES. CAPACITIES is in the
    # mem-capacities format.
    local entry
    for entry in $1; do
        if [ "${entry%=*}" == "$2" ]; then
            echo "${entry#*=}"
        fi
    done
}

replaced() {
    # Usage: replaced CAPACITIES DEVICE=BYTES...
    #
    # Print CAPACITIES with the capacity of each DEVICE set to BYTES.
    local capacities=$1 entry change result=""
    shift
    for entry in $capacities; do
        for change in "$@"; do
            if [ "${change%=*}" == "${entry%=*}" ]; then
                entry=$change
            fi
        done
        result+="${result:+ }$entry"
    done
    echo "$result"
}

memory-claim() {
    # Usage: memory-claim POD EXPR MEM
    #
    # Create POD with a claim for MEM of memory. The CEL expression EXPR
    # selects the device. Wait for the pod to start.
    NAME=$1 EXPR=$2 MEM=$3 wait="" create memory-claim
    NAME=$1 create claim-pod
}

claimed-mems() {
    # Usage: claimed-mems POD
    #
    # Print the memory nodes that the POD claim got. The policy exports them
    # to the POD container in CLAIMED_MEMS.
    exported-resource "$1" CLAIMED_MEMS
}
