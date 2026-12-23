#!/bin/bash
# latency.sh: realistic CXL memory latency for the demo ("demo latency
# on|off|status", docs/memory/cxl/demo.md). "on" has two setups.
#
# The far setup needs a host with two packages (sockets). It makes the demo
# VMs cross the socket boundary when, and only when, they access their CXL
# memory devices. It does this:
# - It turns off automatic NUMA balancing, KSM and memory demotion, so that
#   no page moves by itself.
# - It pins every thread of each demo VM's qemu to the CPUs of package 0,
#   the near package. It also migrates the VM's memory to the near nodes.
# - It mounts the pool directory as a tmpfs with mpol=bind:<the far nodes>
#   and huge=within_size. The pool server creates the backing files of the
#   devices there. So the pages of every device are memory of package 1,
#   the far package, in 2 MiB pages where possible.
# - With DEMO_LLM_LATENCY_LINK=MHZ, it makes the way to the far memory
#   slower, like a slower CXL link. For this, it pins the uncore frequency
#   of every uncore die of the far package, compute and IO, to MHZ. The
#   near package keeps its own settings, so the VMs' own memory stays at
#   full speed. No process runs for this.
#
# The local setup is the far setup without the far package. It sets the
# same tunables, pins the VMs the same way and keeps their memory. But it
# mounts the pool directory as a tmpfs with mpol=interleave:<the near
# nodes> and huge=within_size. So the device memory is on the nodes of
# the VMs' own package. The local setup sets no link level. It is the best
# placement that the host has for a model in memory, and the baseline for
# the far setup.
#
# "on" first saves every value that it changes in the state file. "off"
# restores all of them. If "on" fails or gets SIGINT, SIGTERM or SIGHUP, it
# restores what it had changed. The script never touches other VMs on the
# host. "status" lists them.

LATENCY_BIN="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=pool-tmpfs.sh # the pool tmpfs, also of the demo setup
source "$LATENCY_BIN/pool-tmpfs.sh"
DEMO_STATE_DIR="${DEMO_STATE_DIR:-$(dirname "$LATENCY_BIN")/run}"
STATE="$DEMO_STATE_DIR/latency.state"
POOL_DIR="${DEMO_POOL_DIR:-}"
VM_DIRS="${DEMO_VM_DIRS:-}"
NODE_SYS=/sys/devices/system/node
CPU_SYS=/sys/devices/system/cpu
NEAR_PKG=0
FAR_PKG=1
LATENCY_LINK="${DEMO_LLM_LATENCY_LINK:-}"
UNCORE_SYS=/sys/devices/system/cpu/intel_uncore_frequency
SETUP=far                    # the setup of "on": far or local
TMPFS_SOURCE=cxl-demo-far    # the source name of the pool tmpfs in the mount table
TMPFS_SOURCES="cxl-demo-far cxl-demo-near"   # the source names of the pool tmpfs of both setups

usage() {
    cat <<EOF
usage: latency.sh on [far|local] | off | status | links
  on       pin the demo VMs and their memory to package 0, turn off
           automatic NUMA balancing, KSM and memory demotion, and mount the
           pool directory as a tmpfs; every changed value is saved first,
           and an "on" that fails or gets SIGINT, SIGTERM or SIGHUP
           restores them. The setup (far if you give none) sets what
           else happens:
             far    the tmpfs is memory of package 1 (mpol=bind), and
                    package 1 gets the link level of DEMO_LLM_LATENCY_LINK
                    if it is set
             local  the tmpfs is memory of package 0, spread over its nodes
                    (mpol=interleave); no link level
  off      restore every saved value (nothing to do without a state)
  status   show the topology, the settings, the demo VMs and their memory,
           the placement of the pool files, the uncore of both packages,
           the other VMs on the host
  links    print the levels of DEMO_LLM_LATENCY_LINK
Environment:
  DEMO_POOL_DIR       the pool directory of the demo: empty or missing, and
                      not a mount point, at "on"
  DEMO_VM_DIRS        the e2e output directories of the demo VMs, separated
                      by spaces
  DEMO_STATE_DIR      the directory of the state file latency.state
                      (now $DEMO_STATE_DIR)
  DEMO_LLM_LATENCY_LINK
                      off (default) or the link level of package 1's
                      memory (the far setup only): $(link-levels). Level
                      MHZ pins every uncore die of package 1, compute and
                      IO, to MHZ. See docs/memory/cxl/demo.md
  LATENCY_TMPFS_SIZE  the size of the pool tmpfs (default: half of the
                      memory of the nodes that the setup puts it on)
"on" and "off" need sudo without a password; "status" uses it if it can.
EOF
}

say() {
    echo "latency: $*"
}

warn() {
    echo "latency: WARNING: $*" >&2
}

die() {
    echo "latency: $*" >&2
    exit 1
}

nri-src() {
    # Usage: nri-src
    #
    # Print the nri-plugins tree. This is NRI_PLUGINS_SRC, or else the
    # nearest directory above this script that has the go.mod of module
    # github.com/containers/nri-plugins.
    local d="$LATENCY_BIN"
    if [ -n "${NRI_PLUGINS_SRC:-}" ]; then
        echo "$NRI_PLUGINS_SRC"
        return 0
    fi
    while [ "$d" != / ] && [ -n "$d" ]; do
        d="$(dirname "$d")"
        if [ -f "$d/go.mod" ] && grep -qx 'module github.com/containers/nri-plugins' "$d/go.mod"; then
            echo "$d"
            return 0
        fi
    done
    return 1
}

# Paths of the programs that the nri-plugins tree builds. They are empty
# without a tree.
NRI_SRC="$(nri-src)" || NRI_SRC=""
POOL_SRC_DIR="${NRI_SRC:+$NRI_SRC/scripts/testing/fake-cxl-pool}"
NUMA_PLACE="${POOL_SRC_DIR:+$POOL_SRC_DIR/bin/cxl-numa-place}"

### Lists of numbers ###

list-expand() {
    # Usage: list-expand LIST
    #
    # Print the numbers of a list like "0-3,8", separated by spaces.
    local item items out=()
    IFS=, read -ra items <<< "$1"
    for item in "${items[@]}"; do
        item="${item//[[:space:]]/}"
        [ -n "$item" ] || continue
        if [[ "$item" == *-* ]]; then
            # shellcheck disable=SC2207 # numbers only
            out+=($(seq "${item%-*}" "${item#*-}"))
        else
            out+=("$item")
        fi
    done
    echo "${out[*]}"
}

list-compact() {
    # Usage: list-compact "NUMBER..."
    #
    # Print the numbers, separated by spaces, as a list with ranges, like
    # "0-3,8".
    [ -n "${1// /}" ] || { echo; return 0; }
    # shellcheck disable=SC2086 # split the numbers
    printf '%s\n' $1 | sort -nu | awk '
        function range() { return a == b ? a : a "-" b }
        NR == 1 { a = b = $1; next }
        $1 == b + 1 { b = $1; next }
        { out = out sep range(); sep = ","; a = b = $1 }
        END { print out sep range() }'
}

list-minus() {
    # Usage: list-minus "NUMBER..." "NUMBER..."
    #
    # Print the numbers in the first set that are not in the second one.
    local n out=()
    for n in $1; do
        [[ " $2 " == *" $n "* ]] || out+=("$n")
    done
    echo "${out[*]}"
}

same-list() {
    # Usage: same-list LIST LIST
    #
    # Succeed if the lists like "0-3,8" have the same numbers.
    [ "$1" == "$2" ] || [ "$(list-compact "$(list-expand "$1")")" == "$(list-compact "$(list-expand "$2")")" ]
}

### The host ###

topology() {
    # Usage: topology
    #
    # Set these variables from the host's NUMA topology:
    # - PACKAGES: the package ids of the nodes with CPUs.
    # - MEM_NODES: the nodes with memory.
    # - NEAR_NODES and FAR_NODES: the nodes with CPUs and memory in
    #   packages 0 and 1.
    # - NEAR_CPUS and FAR_CPUS: the CPUs of packages 0 and 1, as lists like
    #   "0-63,128-191".
    # - MEMLESS_NODES: the nodes with CPUs and no memory.
    # - CPULESS_NODES: the nodes with memory and no CPUs, like CXL memory.
    #   They are neither near nor far.
    # Lists of nodes are separated by spaces.
    local n cpus pkg near_cpus="" far_cpus="" pkgs=()
    MEM_NODES=$(list-expand "$(cat "$NODE_SYS/has_memory")")
    NEAR_NODES="" FAR_NODES="" MEMLESS_NODES="" CPULESS_NODES=""
    for n in $(find "$NODE_SYS" -maxdepth 1 -name 'node[0-9]*' -printf '%f\n' | sed 's/^node//' | sort -n); do
        cpus=$(cat "$NODE_SYS/node$n/cpulist")
        if [ -z "$cpus" ]; then
            [[ " $MEM_NODES " != *" $n "* ]] || CPULESS_NODES+="$n "
            continue
        fi
        pkg=$(cat "$CPU_SYS/cpu${cpus%%[-,]*}/topology/physical_package_id")
        pkgs+=("$pkg")
        if [[ " $MEM_NODES " != *" $n "* ]]; then
            MEMLESS_NODES+="$n "
        elif [ "$pkg" == "$NEAR_PKG" ]; then
            NEAR_NODES+="$n "
        elif [ "$pkg" == "$FAR_PKG" ]; then
            FAR_NODES+="$n "
        fi
        [ "$pkg" != "$NEAR_PKG" ] || near_cpus+=",$cpus"
        [ "$pkg" != "$FAR_PKG" ] || far_cpus+=",$cpus"
    done
    PACKAGES=$(printf '%s\n' "${pkgs[@]}" | sort -nu | xargs)
    NEAR_NODES=${NEAR_NODES% } FAR_NODES=${FAR_NODES% }
    MEMLESS_NODES=${MEMLESS_NODES% } CPULESS_NODES=${CPULESS_NODES% }
    NEAR_CPUS=$(list-compact "$(list-expand "${near_cpus#,}")")
    FAR_CPUS=$(list-compact "$(list-expand "${far_cpus#,}")")
}

topology-problem() {
    # Usage: topology-problem SETUP
    #
    # Print why this host cannot run the setup SETUP, far or local. Print
    # nothing if it can. Run topology first. The far setup needs two
    # packages. The local setup needs only the near package.
    if [ "$1" == far ] && [ "$(wc -w <<< "$PACKAGES")" -lt 2 ]; then
        echo "this host has one package (socket): the far memory of a CXL device needs a second one"
    elif [ -z "$NEAR_NODES" ]; then
        echo "package $NEAR_PKG has no NUMA node with CPUs and memory"
    elif [ "$1" == far ] && [ -z "$FAR_NODES" ]; then
        echo "package $FAR_PKG has no NUMA node with CPUs and memory"
    fi
}

topology-line() {
    # Usage: topology-line
    #
    # Print the host's topology in two lines. Run topology first.
    local others memless cpuless near far
    others=$(list-minus "$PACKAGES" "$NEAR_PKG $FAR_PKG")
    memless=$(list-compact "$MEMLESS_NODES")
    cpuless=$(list-compact "$CPULESS_NODES")
    near=$(list-compact "$NEAR_NODES")
    far=$(list-compact "$FAR_NODES")
    echo "packages $PACKAGES; near package $NEAR_PKG: nodes ${near:-none}, CPUs ${NEAR_CPUS:-none}; far package $FAR_PKG: nodes ${far:-none}, CPUs ${FAR_CPUS:-none}${others:+; packages $others not used}"
    echo "  nodes with CPUs and no memory: ${memless:-none}; with memory and no CPUs (neither near nor far): ${cpuless:-none}"
}

need-root() {
    # Usage: need-root
    #
    # Exit unless sudo works without a password.
    sudo -n true 2>/dev/null || die "this needs sudo without a password (sudo -n true fails)"
}

read-file() {
    # Usage: read-file FILE
    #
    # Print the content of FILE. Read it as root if the user cannot read it.
    cat "$1" 2>/dev/null || sudo -n cat "$1" 2>/dev/null
}

write-file() {
    # Usage: write-file FILE VALUE
    #
    # Write VALUE to FILE as root. Fail unless FILE has VALUE afterwards.
    printf '%s\n' "$2" | sudo -n tee "$1" >/dev/null || return 1
    [ "$(read-file "$1")" == "$2" ]
}

### The state file: lines of KIND <tab> KEY <tab> VALUE ###
# The kinds of lines are:
#   file      FILE (the KEY) had the value VALUE.
#   affinity  The threads of the qemu PID:START had the CPU affinity VALUE.
#   mount     A pool tmpfs with the source VALUE is mounted at KEY.
#   info      Facts for status. "off" does not restore them.

state-put() {
    # Usage: state-put KIND KEY VALUE
    #
    # Append the line KIND KEY VALUE to the state file.
    mkdir -p "$DEMO_STATE_DIR" && printf '%s\t%s\t%s\n' "$1" "$2" "$3" >> "$STATE"
}

state-values() {
    # Usage: state-values KIND KEY
    #
    # Print the VALUE of every line with KIND and KEY in the state file.
    [ -f "$STATE" ] && awk -F'\t' -v kind="$1" -v key="$2" '$1 == kind && $2 == key { print $3 }' "$STATE"
}

state-lines() {
    # Usage: state-lines KIND
    #
    # Print KEY <tab> VALUE for every line with KIND in the state file.
    [ -f "$STATE" ] && awk -F'\t' -v kind="$1" '$1 == kind { print $2 "\t" $3 }' "$STATE"
}

state-drop() {
    # Usage: state-drop KIND KEY
    #
    # Remove every line with KIND and KEY from the state file.
    awk -F'\t' -v kind="$1" -v key="$2" '!($1 == kind && $2 == key)' "$STATE" > "$STATE.tmp" &&
        mv "$STATE.tmp" "$STATE"
}

state-restorable() {
    # Usage: state-restorable
    #
    # Print the lines of the state file that "off" restores. Print the last
    # saved line first.
    [ -f "$STATE" ] && grep -E $'^(file|affinity|mount)\t' "$STATE" | tac
}

set-saved() {
    # Usage: set-saved LABEL FILE VALUE
    #
    # Save FILE's value in the state file, then set FILE to VALUE. Do
    # nothing if FILE has VALUE already. Print the change under LABEL.
    local label="$1" file="$2" want="$3" now
    now=$(read-file "$file") || { warn "$label: cannot read $file"; return 1; }
    if [ "$now" == "$want" ]; then
        say "$label: $now (unchanged)"
        return 0
    fi
    state-put file "$file" "$now" || { warn "cannot write $STATE"; return 1; }
    write-file "$file" "$want" || {
        warn "$label: cannot set $file to $want: it is $(read-file "$file")"
        return 1
    }
    say "$label: $now -> $want"
}

restore-file() {
    # Usage: restore-file FILE VALUE
    #
    # Write the saved VALUE back to FILE and print it.
    write-file "$1" "$2" || { warn "cannot restore $1 to $2: it is $(read-file "$1")"; return 1; }
    say "restored $1: $2"
}

### Tunables ###

tunables-on() {
    # Usage: tunables-on
    #
    # Turn off automatic NUMA balancing, KSM (unmerging what it merged)
    # and memory demotion. Save the values that change.
    local ksm=/sys/kernel/mm/ksm
    if [ -f /proc/sys/kernel/numa_balancing ]; then
        set-saved "automatic NUMA balancing (kernel.numa_balancing)" /proc/sys/kernel/numa_balancing 0 || return 1
    fi
    if [ -f "$ksm/run" ]; then
        if [ "$(read-file "$ksm/run")" != 0 ] || [ "$(read-file "$ksm/pages_sharing")" != 0 ]; then
            set-saved "KSM (run; 2 unmerges and stops it)" "$ksm/run" 2 || return 1
        else
            say "KSM: run 0 and nothing merged (unchanged)"
        fi
    fi
    if [ -f /sys/kernel/mm/numa/demotion_enabled ]; then
        set-saved "memory demotion (demotion_enabled)" /sys/kernel/mm/numa/demotion_enabled false || return 1
    fi
}

tunables-status() {
    # Usage: tunables-status
    #
    # Print the tunables that "on" sets. Print the saved value of each
    # tunable that "on" changed. Print also other host settings that affect
    # where pages go. Name the daemons that may move pages or change
    # settings.
    local f label saved
    for f in /proc/sys/kernel/numa_balancing /sys/kernel/mm/ksm/run /sys/kernel/mm/ksm/pages_sharing \
             /sys/kernel/mm/numa/demotion_enabled /proc/sys/vm/zone_reclaim_mode \
             /sys/kernel/mm/transparent_hugepage/shmem_enabled; do
        [ -f "$f" ] || continue
        label=${f#/proc/sys/}
        label=${label#/sys/kernel/mm/}
        saved=$(state-values file "$f" | head -n 1)
        echo "  $label: $(read-file "$f")${saved:+ (saved: $saved)}"
    done
    for f in numad memtierd tuned; do
        ! pgrep -x "$f" >/dev/null || echo "  $f runs: it may move pages or change settings"
    done
}

### The link levels ###
# A link level makes the way from the near CPUs to the far memory slower,
# like a slower CXL link to the device. Level MHZ pins min_freq_khz and
# max_freq_khz of every uncore die of the far package to MHZ. An uncore die
# is a directory uncoreNN of the intel_uncore_frequency driver (TPMI). A
# compute die has the cores, caches and memory controllers. An IO die has
# the UPI links. A read from the near package crosses both kinds of die in
# the far package. A read of the near package's own memory crosses none of
# them. The hardware keeps each die at or above its own floor. So a
# compute die can run faster than a low level.

link-levels() {
    # Usage: link-levels
    #
    # Print the levels of DEMO_LLM_LATENCY_LINK, separated by spaces.
    echo "1600 800 400"
}

uncore-dies() {
    # Usage: uncore-dies PACKAGE
    #
    # Print the directories of the package PACKAGE's uncore dies, one per
    # line.
    local d
    for d in "$UNCORE_SYS"/uncore[0-9]*; do
        [ -d "$d" ] && [ "$(read-file "$d/package_id")" == "$1" ] && echo "$d"
    done
    return 0
}

link-check() {
    # Usage: link-check
    #
    # Exit unless DEMO_LLM_LATENCY_LINK is unset, off or a level, and the
    # far package has uncore dies. Set LATENCY_LINK to empty for off.
    case "$LATENCY_LINK" in
        ""|off) LATENCY_LINK=""; return 0;;
    esac
    [[ " $(link-levels) " == *" $LATENCY_LINK "* ]] ||
        die "DEMO_LLM_LATENCY_LINK is $LATENCY_LINK: it is off or one of the levels $(link-levels)"
    [ -n "$(uncore-dies "$FAR_PKG")" ] ||
        die "DEMO_LLM_LATENCY_LINK=$LATENCY_LINK needs the uncore dies of package $FAR_PKG in $UNCORE_SYS (the intel_uncore_frequency_tpmi driver)"
}

uncore-pin() {
    # Usage: uncore-pin DIE KHZ
    #
    # Set min_freq_khz and max_freq_khz of the uncore die directory DIE to
    # KHZ, after saving each value that changes. The order of the writes
    # keeps min at most max at every step. "off" restores the values in the
    # reverse order, so it keeps min at most max, too.
    local d="$1" khz="$2" label min
    label="uncore $(basename "$d") of package $(read-file "$d/package_id")"
    min=$(read-file "$d/min_freq_khz") || { warn "$label: cannot read $d/min_freq_khz"; return 1; }
    if [ "$khz" -ge "$min" ]; then
        set-saved "$label: max kHz" "$d/max_freq_khz" "$khz" && set-saved "$label: min kHz" "$d/min_freq_khz" "$khz"
    else
        set-saved "$label: min kHz" "$d/min_freq_khz" "$khz" && set-saved "$label: max kHz" "$d/max_freq_khz" "$khz"
    fi
}

link-on() {
    # Usage: link-on
    #
    # Pin every uncore die of the far package to the link level
    # LATENCY_LINK. Succeed without a level.
    local d
    [ -n "$LATENCY_LINK" ] || return 0
    for d in $(uncore-dies "$FAR_PKG"); do
        uncore-pin "$d" "$((LATENCY_LINK * 1000))" || return 1
    done
    state-put info link "$LATENCY_LINK" || { warn "cannot write $STATE"; return 1; }
    say "link level $LATENCY_LINK: the uncore dies of package $FAR_PKG pinned to $LATENCY_LINK MHz"
}

link-status() {
    # Usage: link-status
    #
    # Print the frequency limits and the current frequency of each uncore
    # die in MHz. Print also the saved values of the limits that "on"
    # changed.
    local d f mhz saved line any=""
    for d in "$UNCORE_SYS"/uncore[0-9]*; do
        [ -d "$d" ] || continue
        any=1
        line="  $(basename "$d"): package $(read-file "$d/package_id")"
        for f in min max current; do
            mhz=$(read-file "$d/${f}_freq_khz") && mhz="$((mhz / 1000))" || mhz="?"
            saved=$(state-values file "$d/${f}_freq_khz" | head -n 1)
            line+=", $f $mhz${saved:+ (saved: $((saved / 1000)))}"
        done
        echo "$line MHz"
    done
    [ -n "$any" ] || echo "  no uncore dies in $UNCORE_SYS"
}

### The demo VMs ###

proc-start() {
    # Usage: proc-start PID
    #
    # Print the start time of the process PID (/proc/PID/stat starttime).
    sed 's/.*) //' "/proc/$1/stat" 2>/dev/null | cut -d' ' -f20
}

qemu-pids() {
    # Usage: qemu-pids
    #
    # Print the pids of the qemu processes on the host.
    pgrep '^qemu-system' || true
}

qemu-name() {
    # Usage: qemu-name PID
    #
    # Print the name of the VM that the qemu process PID runs. This is the
    # vagrant machine name of the process's disk, or else its -name option,
    # or else "qemu".
    local args name
    args=$(tr '\0' '\n' < "/proc/$1/cmdline" 2>/dev/null)
    name=$(sed -n 's|.*file=.*/\.vagrant/machines/\([^/]*\)/.*|\1|p' <<< "$args" | head -n 1)
    [ -n "$name" ] || name=$(grep -A1 -x -- -name <<< "$args" | sed -n '2{s/^guest=//; s/,.*//; p}')
    echo "${name:-qemu}"
}

vm-pid() {
    # Usage: vm-pid VMDIR
    #
    # Print the pid of the qemu process that runs the VM of the e2e output
    # directory VMDIR. This is the process whose disk is in
    # VMDIR/.vagrant/machines/. Fail unless exactly one process matches.
    local dir real pid pids=()
    dir="${1%/}"
    real=$(realpath -e "$dir" 2>/dev/null) || return 1
    for pid in $(qemu-pids); do
        if tr '\0' '\n' < "/proc/$pid/cmdline" 2>/dev/null | grep -qF -e "file=$dir/.vagrant/machines/" -e "file=$real/.vagrant/machines/"; then
            pids+=("$pid")
        fi
    done
    [ "${#pids[@]}" -eq 1 ] || return 1
    echo "${pids[0]}"
}

cpus-allowed() {
    # Usage: cpus-allowed PID TID
    #
    # Print the CPU affinity of the thread TID of the process PID, as a list.
    sed -n 's/^Cpus_allowed_list:[[:space:]]*//p' "/proc/$1/task/$2/status" 2>/dev/null | grep .
}

threads-pinned() {
    # Usage: threads-pinned PID
    #
    # Print "PINNED THREADS". PINNED is the number of the process PID's
    # threads whose CPU affinity is the near CPUs. THREADS is the number of
    # all its threads.
    local task mask pinned=0 threads=0
    for task in "/proc/$1/task"/*; do
        mask=$(cpus-allowed "$1" "${task##*/}") || continue
        threads=$((threads + 1))
        ! same-list "$mask" "$NEAR_CPUS" || pinned=$((pinned + 1))
    done
    echo "$pinned $threads"
}

proc-memory() {
    # Usage: proc-memory PID [DIR]
    #
    # Print the memory of the process PID per NUMA node in MiB, and its
    # share on the near nodes, like "N1 1200.0 N2 3.0 (near 100%)". With
    # DIR, also print the pages of the files below DIR and their share on
    # the far nodes.
    local maps
    maps=$(read-file "/proc/$1/numa_maps") || { echo "(numa_maps not readable)"; return 0; }
    awk -v dir="${2:+$2/}" -v near=" $NEAR_NODES " -v far=" $FAR_NODES " '
        function show(t, set, label,    n, s, tot, sel) {
            for (n = 0; n <= maxn; n++) {
                if (!(n in t)) continue
                s = s sprintf("N%d %.1f ", n, t[n] / 1024)
                tot += t[n]
                if (index(set, " " n " ")) sel += t[n]
            }
            if (tot == 0) return "none"
            return s sprintf("(%s %.0f%%)", label, 100 * sel / tot)
        }
        {
            kb = 4
            if (match($0, /kernelpagesize_kB=[0-9]+/)) kb = substr($0, RSTART + 18, RLENGTH - 18) + 0
            pool = dir != "" && index($0, " file=" dir) > 0
            for (i = 3; i <= NF; i++) {
                if ($i !~ /^N[0-9]+=[0-9]+$/) continue
                split(substr($i, 2), a, "=")
                if (a[1] + 0 > maxn) maxn = a[1] + 0
                if (pool) p[a[1]] += a[2] * kb; else m[a[1]] += a[2] * kb
                if (pool) haspool = 1
            }
        }
        END {
            printf "%s", show(m, near, "near")
            if (dir != "") printf "; pool files: %s", haspool ? show(p, far, "far") : "none"
            print ""
        }' <<< "$maps"
}

vms-find() {
    # Usage: vms-find
    #
    # Set the arrays VM_PIDS, VM_STARTS (start times), VM_NAMES and
    # VM_PATHS (real directory paths) for the VMs in DEMO_VM_DIRS. Exit
    # unless each VM has exactly one running qemu process.
    local dir pid
    VM_PIDS=() VM_STARTS=() VM_NAMES=() VM_PATHS=()
    for dir in $VM_DIRS; do
        pid=$(vm-pid "$dir") || die "no qemu, or more than one, runs the VM of $dir"
        [[ " ${VM_PIDS[*]} " != *" $pid "* ]] || die "the VM of $dir is in DEMO_VM_DIRS twice"
        VM_PIDS+=("$pid")
        VM_STARTS+=("$(proc-start "$pid")")
        VM_NAMES+=("$(basename "$dir")")
        VM_PATHS+=("$(realpath "$dir")")
    done
}

vm-pin() {
    # Usage: vm-pin PID START NAME
    #
    # Pin every thread of the qemu process PID to the near CPUs. The
    # process runs the VM NAME and started at START (proc-start). First
    # save the CPU affinity of its threads in the state file. Then migrate
    # the VM's memory from the other nodes to the near nodes, and print its
    # memory per node. Fail, and pin nothing, if the process has exited.
    local pid="$1" start="$2" name="$3" main task mask saved pinned threads from to mem near
    if [ "$(proc-start "$pid")" != "$start" ] || ! main=$(cpus-allowed "$pid" "$pid"); then
        warn "$name: qemu $pid has exited"
        return 1
    fi
    saved="$main"
    for task in "/proc/$pid/task"/*; do
        mask=$(cpus-allowed "$pid" "${task##*/}") || continue
        [ "$mask" == "$main" ] || saved+=";${task##*/}=$mask"
    done
    state-put affinity "$pid:$start" "$saved" || { warn "cannot write $STATE"; return 1; }
    # A second pass pins the threads that the first pass missed. The first
    # pass can miss a thread because an unpinned thread can start a new
    # thread during the pass.
    for _ in 1 2; do
        sudo -n taskset -a -p -c "$NEAR_CPUS" "$pid" >/dev/null ||
            { warn "$name: cannot pin the threads of qemu $pid to the CPUs $NEAR_CPUS"; return 1; }
        read -r pinned threads <<< "$(threads-pinned "$pid")"
        [ "$pinned" != "$threads" ] || break
    done
    [ "$pinned" == "$threads" ] ||
        { warn "$name: only $pinned of the $threads threads of qemu $pid run on the CPUs $NEAR_CPUS"; return 1; }
    say "$name: the $threads threads of qemu $pid pinned to the CPUs $NEAR_CPUS (were $main)"
    from=$(list-compact "$(list-minus "$MEM_NODES" "$NEAR_NODES")")
    to=$(list-compact "$NEAR_NODES")
    if [ -n "$from" ]; then
        sudo -n migratepages "$pid" "$from" "$to" ||
            { warn "$name: migratepages $pid $from $to failed"; return 1; }
    fi
    mem=$(proc-memory "$pid")
    say "$name: memory MiB $mem"
    near=$(sed -n 's/.*(near \([0-9]*\)%).*/\1/p' <<< "$mem")
    [ "${near:-0}" -ge 99 ] ||
        warn "$name: ${near:-?}% of the memory of qemu $pid is on the near nodes, are they short of free memory?"
}

vm-unpin() {
    # Usage: vm-unpin PID:START SAVED
    #
    # Restore the CPU affinity that SAVED holds for the threads of the qemu
    # process PID. SAVED has the form "MAIN;TID=MASK...". MAIN applies to
    # every thread that is not listed. Succeed without a change if the
    # process has exited.
    local pid="${1%%:*}" start="${1#*:}" saved="$2" main item items
    main="${saved%%;*}"
    if [ "$(proc-start "$pid")" != "$start" ]; then
        say "qemu $pid has exited: its CPU affinity needs no restore"
        return 0
    fi
    sudo -n taskset -a -p -c "$main" "$pid" >/dev/null ||
        { warn "cannot restore the CPU affinity $main of qemu $pid"; return 1; }
    IFS=';' read -ra items <<< "${saved#"$main"}"
    for item in "${items[@]}"; do
        [ -n "$item" ] && [ -d "/proc/$pid/task/${item%%=*}" ] || continue
        sudo -n taskset -p -c "${item#*=}" "${item%%=*}" >/dev/null ||
            { warn "cannot restore the CPU affinity ${item#*=} of thread ${item%%=*} of qemu $pid"; return 1; }
    done
    say "restored the CPU affinity of qemu $pid ($(qemu-name "$pid")): $main${items[*]:+, threads ${items[*]}}"
}

vms-status() {
    # Usage: vms-status POOLDIR
    #
    # Print each demo VM with its pinning and its memory per node. Add its
    # pid to DEMO_PIDS. Take the VMs that "on" saved, or else those in
    # DEMO_VM_DIRS.
    local line pid rest start dir pinned threads now
    local -a vms=()
    mapfile -t vms < <(state-values info vm)
    if [ "${#vms[@]}" -eq 0 ]; then
        for dir in $VM_DIRS; do
            if pid=$(vm-pid "$dir"); then
                vms+=("$pid:$(proc-start "$pid") $dir")
            else
                echo "  $(basename "$dir"): no qemu runs it"
            fi
        done
    fi
    [ "${#vms[@]}" -gt 0 ] || { echo "  none known: set DEMO_VM_DIRS"; return 0; }
    for line in "${vms[@]}"; do
        pid="${line%%:*}"
        rest="${line#*:}"
        start="${rest%% *}"
        dir="${rest#* }"
        DEMO_PIDS+=" $pid"
        if [ "$(proc-start "$pid")" != "$start" ]; then
            now=$(vm-pid "$dir")
            echo "  $(basename "$dir"): qemu $pid has exited${now:+; qemu $now runs it now, not pinned by latency on (RESTARTED)}"
            [ -z "$now" ] || DEMO_PIDS+=" $now"
            continue
        fi
        read -r pinned threads <<< "$(threads-pinned "$pid")"
        echo "  $(basename "$dir"): qemu $pid, $pinned of $threads threads on the near CPUs, affinity $(cpus-allowed "$pid" "$pid")"
        echo "    memory MiB $(proc-memory "$pid" "$1")"
    done
}

other-vms-status() {
    # Usage: other-vms-status
    #
    # Print the qemu processes that are not in DEMO_PIDS, with their CPU
    # affinity and memory per node. Print also the five largest other
    # processes that have over 1 GiB of RSS.
    local pid any=""
    for pid in $(qemu-pids); do
        [[ " $DEMO_PIDS " != *" $pid "* ]] || continue
        any=1
        echo "  $(qemu-name "$pid"): qemu $pid, affinity $(cpus-allowed "$pid" "$pid"), memory MiB $(proc-memory "$pid")"
    done
    [ -n "$any" ] || echo "  none"
    echo "other processes of over 1 GiB (RSS):"
    ps -eo pid=,rss=,comm= --sort=-rss | awk '$2 > 1048576 && $3 !~ /^qemu-system/ { printf "  %s pid %s: %.1f GiB\n", $3, $1, $2 / 1048576; if (++n == 5) exit } END { if (!n) print "  none" }'
}

### The pool tmpfs ###

pool-check() {
    # Usage: pool-check
    #
    # Exit unless the pool directory can become the pool tmpfs. The
    # directory must be an absolute path of at least two levels. It must
    # not be a mount point. It must be empty or missing.
    local files
    [ -n "$POOL_DIR" ] || die "DEMO_POOL_DIR is not set: the pool directory of the demo"
    [[ "$POOL_DIR" == /*/* ]] || die "DEMO_POOL_DIR $POOL_DIR is not an absolute path below a top-level directory"
    [ ! -e "$POOL_DIR" ] || [ -d "$POOL_DIR" ] || die "DEMO_POOL_DIR $POOL_DIR is not a directory"
    ! mountpoint -q "$POOL_DIR" 2>/dev/null ||
        die "the pool directory $POOL_DIR is a mount point already ($(findmnt -n -o SOURCE,FSTYPE --mountpoint "$POOL_DIR")): unmount it first"
    files=$(find "$POOL_DIR" -mindepth 1 -maxdepth 1 -printf '%f ' 2>/dev/null)
    [ -z "$files" ] ||
        die "the pool directory $POOL_DIR is not empty (${files% }): latency on goes before the pool server makes its files (demo teardown first)"
}

memory-half() {
    # Usage: memory-half "NODE..."
    #
    # Print half of the nodes' memory, as a tmpfs size like "1024k". Fail,
    # and print nothing, if their meminfo files give no memory. A tmpfs of
    # size 0 has no limit.
    local n files=()
    for n in $1; do
        files+=("$NODE_SYS/node$n/meminfo")
    done
    awk '/MemTotal:/ { kb += $4 } END { if (kb < 2) exit 1; printf "%dk\n", kb / 2 }' "${files[@]}" 2>/dev/null
}

pool-mount() {
    # Usage: pool-mount
    #
    # Save the mount in the state file. Then mount the pool tmpfs at the
    # pool directory with pool-tmpfs-mount. The far setup binds the tmpfs
    # to the far nodes. The local setup interleaves it over the near nodes.
    # Fail unless the mount has the memory policy and the huge page option.
    local mpol size nodes
    if [ "$SETUP" == local ]; then
        nodes="$NEAR_NODES"
        mpol="interleave:$(list-compact "$NEAR_NODES")"
    else
        nodes="$FAR_NODES"
        mpol="bind:$(list-compact "$FAR_NODES")"
    fi
    size="${LATENCY_TMPFS_SIZE:-$(memory-half "$nodes")}" || size=""
    [ -n "$size" ] ||
        { warn "cannot read the memory of the nodes $nodes of the $SETUP setup from $NODE_SYS: set LATENCY_TMPFS_SIZE"; return 1; }
    state-put mount "$POOL_DIR" "$TMPFS_SOURCE" || { warn "cannot write $STATE"; return 1; }
    if ! pool-tmpfs-mount "$POOL_DIR" "$TMPFS_SOURCE" "$size" "$mpol"; then
        state-drop mount "$POOL_DIR"
        return 1
    fi
    pool-tmpfs-check "$POOL_DIR" "$mpol"
}

pool-status() {
    # Usage: pool-status DIR
    #
    # Print the mount of the pool directory DIR and the placement of its
    # files per node.
    local dir="$1" mnt files=()
    [ -n "$dir" ] || { echo "  none known: set DEMO_POOL_DIR"; return 0; }
    [ -d "$dir" ] || { echo "  $dir: missing"; return 0; }
    mnt=$(findmnt -n -o SOURCE,FSTYPE,OPTIONS -T "$dir")
    if [[ " $TMPFS_SOURCES " == *" $(findmnt -n -o SOURCE --mountpoint "$dir") "* ]]; then
        echo "  $dir: the pool tmpfs of latency on: ${mnt##* }"
    else
        echo "  $dir: on $(findmnt -n -o TARGET -T "$dir") ($mnt), not the pool tmpfs of latency on"
    fi
    mapfile -t files < <(find "$dir" -maxdepth 1 -type f | sort)
    if [ "${#files[@]}" -eq 0 ]; then
        echo "  no files"
    elif [ -x "$NUMA_PLACE" ]; then
        "$NUMA_PLACE" where "${files[@]}" 2>&1 | sed 's/^/  /'
    elif [ -n "$POOL_SRC_DIR" ]; then
        echo "  ${#files[@]} files; cxl-numa-place is not built (make -C $POOL_SRC_DIR bin/cxl-numa-place)"
    else
        echo "  ${#files[@]} files; cxl-numa-place is not built, and there is no nri-plugins source tree (NRI_PLUGINS_SRC) to build it from"
    fi
}

### Commands ###

restore-all() {
    # Usage: restore-all
    #
    # Restore every saved value, the last saved first. Drop each value from
    # the state file when it is restored. Fail if a value stays unrestored.
    local line kind key value failed=0
    local -a lines
    mapfile -t lines < <(state-restorable)
    for line in "${lines[@]}"; do
        IFS=$'\t' read -r kind key value <<< "$line"
        case "$kind" in
            file) restore-file "$key" "$value";;
            affinity) vm-unpin "$key" "$value";;
            mount) pool-tmpfs-umount "$key" "$value";;
        esac && state-drop "$kind" "$key" || failed=1
    done
    return "$failed"
}

lock() {
    # Usage: lock
    #
    # Exit if another "on" or "off" runs. Otherwise hold the lock until
    # exit.
    mkdir -p "$DEMO_STATE_DIR" || die "cannot create $DEMO_STATE_DIR"
    exec 9>>"$DEMO_STATE_DIR/latency.lock"
    flock -n 9 || die "another latency.sh on or off runs"
}

setup-name() {
    # Usage: setup-name NAME
    #
    # Print the setup NAME, far or local. Fail for any other name.
    case "$1" in
        far) echo far;;
        local) echo local;;
        *) return 1;;
    esac
}

link-refuse() {
    # Usage: link-refuse
    #
    # Exit if DEMO_LLM_LATENCY_LINK asks for a link level, because the
    # local setup sets none.
    case "$LATENCY_LINK" in
        ""|off) LATENCY_LINK=""; return 0;;
    esac
    die "DEMO_LLM_LATENCY_LINK is $LATENCY_LINK: the local setup sets no link level, only the far setup does"
}

setup-apply() {
    # Usage: setup-apply
    #
    # Make the changes of the setup SETUP. Save the old value before each
    # change. Fail at the first change that fails. Both setups turn off the
    # tunables, pin the VMs and mount the pool tmpfs. The far setup also
    # sets the far package's link level.
    tunables-on && vms-on && pool-mount || return 1
    [ "$SETUP" == far ] || return 0
    link-on
}

cmd-on() {
    # Usage: cmd-on [SETUP]
    #
    # Turn on the latency setup SETUP, far (default) or local.
    local i problem tool
    SETUP=$(setup-name "${1:-far}") || die "the setup is far or local, not $1"
    [ "$SETUP" == far ] || TMPFS_SOURCE=cxl-demo-near
    need-root
    lock
    [ -z "$(state-restorable)" ] ||
        die "latency is on, or partly ($(state-restorable | wc -l) saved values in $STATE): latency.sh off first"
    topology
    problem=$(topology-problem "$SETUP")
    [ -z "$problem" ] || die "$problem"
    pool-check
    if [ "$SETUP" == far ]; then
        link-check
    else
        link-refuse
    fi
    [ -n "$VM_DIRS" ] || die "DEMO_VM_DIRS is not set: the e2e output directories of the demo VMs"
    vms-find
    for tool in taskset migratepages findmnt mountpoint flock; do
        command -v "$tool" >/dev/null || die "$tool is missing (migratepages is in numactl, the others in util-linux)"
    done
    if [ ! -x "$NUMA_PLACE" ]; then
        if [ -z "$POOL_SRC_DIR" ]; then
            warn "no nri-plugins source tree (NRI_PLUGINS_SRC) to build cxl-numa-place from: status cannot show the pool files"
        else
            make -C "$POOL_SRC_DIR" bin/cxl-numa-place >/dev/null || warn "cannot build cxl-numa-place: status cannot show the pool files"
        fi
    fi
    # From here on, a signal restores what "on" has changed.
    trap 'on-failed "latency on was interrupted"' INT TERM HUP
    [ ! -f "$STATE" ] || mv "$STATE" "$STATE.last"
    state-put info since "$(date '+%Y-%m-%d %H:%M:%S')"
    state-put info setup "$SETUP"
    state-put info pool "$POOL_DIR"
    for i in "${!VM_PIDS[@]}"; do
        state-put info vm "${VM_PIDS[$i]}:${VM_STARTS[$i]} ${VM_PATHS[$i]}"
    done
    say "on, $SETUP setup: $(topology-line | head -n 1)"
    setup-apply || on-failed "latency on failed"
    echo "other VMs on this host (latency on does not touch them):"
    DEMO_PIDS="${VM_PIDS[*]}"
    other-vms-status
    trap - INT TERM HUP
    say "on, $SETUP setup: done; latency.sh status shows it all, latency.sh off restores it"
}

on-failed() {
    # Usage: on-failed REASON
    #
    # Print REASON, restore every value that "on" has saved so far, and
    # exit 1. If a value does not get restored, keep the state file for
    # "off".
    trap '' INT TERM HUP
    warn "$1: restoring what it changed"
    if restore-all; then
        [ ! -f "$STATE" ] || mv "$STATE" "$STATE.last"
    else
        warn "not everything is restored: the rest is in $STATE, latency.sh off again"
    fi
    exit 1
}

vms-on() {
    # Usage: vms-on
    #
    # Pin the demo VMs and migrate their memory to the near package.
    local i
    for i in "${!VM_PIDS[@]}"; do
        vm-pin "${VM_PIDS[$i]}" "${VM_STARTS[$i]}" "${VM_NAMES[$i]}" || return 1
    done
}

cmd-off() {
    if [ ! -f "$STATE" ]; then
        say "off: nothing to restore (no $STATE)"
        return 0
    fi
    need-root
    lock
    if restore-all; then
        mv "$STATE" "$STATE.last"
        say "off: every saved value is restored (the record: $STATE.last); the memory of the VMs stays where it is"
        return 0
    fi
    warn "off: not everything is restored, the rest is in $STATE: latency.sh off again"
    return 1
}

cmd-status() {
    local since setup name pool problem saved link
    DEMO_PIDS=""
    topology
    since=$(state-values info since)
    setup=$(state-values info setup | tail -n 1)
    link=$(state-values info link | tail -n 1)
    saved=$(state-restorable | wc -l)
    if state-restorable | grep -qv $'^mount\t'; then
        echo "latency: on, ${setup:-?} setup, since ${since:-?} ($saved saved values in $STATE)"
    elif [ "$saved" -gt 0 ]; then
        echo "latency: off, but the pool tmpfs of the ${setup:-?} setup stays mounted: its files were in use at latency.sh off ($STATE)"
    elif [ -n "$since" ]; then
        echo "latency: off; $STATE has no saved values left"
    else
        echo "latency: off (no saved values)"
    fi
    echo "topology: $(topology-line)"
    for name in far local; do
        problem=$(topology-problem "$name")
        [ -z "$problem" ] || echo "  latency on $name is not possible: $problem"
    done
    echo "tunables:"
    tunables-status
    pool=$(state-values info pool)
    pool="${pool:-$POOL_DIR}"
    echo "demo VMs:"
    vms-status "$pool"
    echo "pool directory:"
    pool-status "$pool"
    echo "link level: ${link:-none}"
    link-status
    echo "other VMs on this host (latency on does not touch them):"
    other-vms-status
}

main() {
    local cmd="$1"
    case "$cmd" in
        on) cmd-on "${2:-}";;
        off) cmd-off;;
        status) cmd-status;;
        links) link-levels;;
        ""|-h|--help|help) usage;;
        *) usage >&2; exit 2;;
    esac
}

# Run main, unless a test sources this file (selftest-shell.sh does).
if [ "${BASH_SOURCE[0]}" == "$0" ]; then
    main "$@"
fi
