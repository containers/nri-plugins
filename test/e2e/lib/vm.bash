source "$(dirname "${BASH_SOURCE[0]}")/command.bash"
source "$(dirname "${BASH_SOURCE[0]}")/e2eish.bash"

export VM_CONTEXT=""
export VM_PROMPT=${VM_PROMPT-"\e[38;5;11mroot@vm>\e[0m "}
export VM_SAVED_PROMPT=""
CACHE_DIR="${CACHE_DIR:-$HOME/.cache/nri-plugins/e2e}"
CACHE_DECAY="${CACHE_DECAY:-$((3 * 24 * 3600))}" # global cached variables valid for 3 days

# Cache of "vagrant package"d images of fully provisioned VMs. Reusing one
# skips installing Kubernetes, the container runtime and the CNI plugin.
#
# Expect a box to be a couple of gigabytes, and note that vagrant unpacks it
# into ~/.vagrant.d/boxes on first use, so the disk cost of a box is roughly
# twice its file size.
#
# The boxes contain a running single-node cluster whose certificates the
# kubeadm defaults give a year to live, so they must not be kept for too long.
BOX_CACHE_DIR="${BOX_CACHE_DIR:-$CACHE_DIR/boxes}"
BOX_CACHE_DECAY="${BOX_CACHE_DECAY:-$((30 * 24 * 3600))}" # cached boxes valid for 30 days

# Name prefix of the vagrant boxes of packaged VMs. It has to differ from the
# name of the distro box, or adding a packaged box would overwrite the distro
# image which was downloaded for it.
BOX_NAME_PREFIX="${BOX_NAME_PREFIX:-nri-e2e}"

# Name of the file which records, in an output directory, the box key of the VM
# in it, that is, the versions it was provisioned with.
#
# vagrant provisions a machine once. An output directory which is kept boots
# the VM it already has, so without this the versions a run resolves say
# nothing about the versions it tests.
VM_KEY_FILE="${VM_KEY_FILE:-.e2e-vm-key}"

# The host an output directory belongs to, when the run was given one instead
# of creating a VM. Two machines answering to the same short hostname would
# otherwise share the directory and the record in it.
VM_HW_ADDR_FILE="${VM_HW_ADDR_FILE:-.e2e-hw-addr}"

# Ansible writes this log to an output directory on a run with --step.
# The log shows the tasks that the user skipped.
VM_HW_STEP_LOG="${VM_HW_STEP_LOG:-ansible-step.log}"

# Where a host we were given carries the versions it was provisioned with.
# On the host, because an output directory is not evidence of what is
# installed on it: it can be deleted, and several can name the same host.
VM_HW_KEY_PATH="${VM_HW_KEY_PATH:-/etc/nri-e2e-vm-key}"

# Name of the file which marks, in an output directory, that provisioning the
# VM in it is under way. vm-setup writes it before vagrant provisions and
# removes it once the VM is up, so one which is still there says that an
# earlier run stopped in the middle of provisioning.
#
# vagrant flags a machine as provisioned whether the provisioner succeeded or
# not, so the next vagrant up skips the playbook and boots a VM with however
# much of the installation the failed run got done. Without this the tests
# then run against that VM and fail for reasons of their own: no kubectl, no
# crictl, no kubelet, no cluster.
VM_PROVISIONING_FILE="${VM_PROVISIONING_FILE:-.e2e-vm-provisioning}"

# Files whose content shapes a provisioned VM. The name of a cached box has a
# hash of them, so that editing any of them invalidates the cached boxes
# instead of a later run reusing an image which predates the change.
#
# The paths are relative to test/e2e. Only what provisioning itself uses
# belongs here: the playbooks which deploy a plugin and the ones which install
# a custom kernel run per test run, after a box has been packaged, so they do
# not affect what is in it.
#
# Add a file here when provisioning starts using one.
BOX_RECIPE_FILES=(
    playbook/provision.yaml
    files/Vagrantfile.in
    files/env.in
    files/10-bridge.conf.in
)

# How long to wait for the cluster in a VM which has just booted to become
# usable. Booting a large topology and starting the control plane, the CNI
# plugin and the cluster DNS all happen within this.
CLUSTER_READY_TIMEOUT="${CLUSTER_READY_TIMEOUT:-300}"

error() {
    (echo ""; echo "error: $1" ) >&2
    exit 1
}

out() {
    if [ -n "$PV" ]; then
        speed=${speed-10}
        echo "$1" | $PV "$speed"
    else
        echo "$1"
    fi
    echo ""
}

vm-set-context() {
    VM_CONTEXT="$1"
    # we can't stack contexts, only original one gets saved/restored
    if [ -z "$VM_SAVED_PROMPT" ]; then
        VM_SAVED_PROMPT="$VM_PROMPT"
    fi
    VM_PROMPT="\e[38;5;11mroot@vm${VM_CONTEXT+ }${VM_CONTEXT:-}>\e[0m "
}

vm-reset-context() {
    VM_PROMPT="$VM_SAVED_PROMPT"
}

vm-create-name() {
    local runtime=$1
    local topology=$2
    local distro=$3

    # Needs topology, distro and container runtime stack.
    case "${runtime}" in
        "containerd")
            ;;
        "crio")
            ;;
        *)
            error "unsupported runtime: \"${runtime}\""
            ;;
    esac

    echo "${topology}-${distro}-${runtime}"
}

vm-save-cached-var() {
    local output_dir="$1"
    local var="$2"
    local val="${3:-}"
    local cache_dir="$output_dir/cache"

    if [ "$cache" = "global" ]; then
        cache_dir="$CACHE_DIR"
    fi

    if [ $# = 3 ]; then
        val="$3"
    else
        val="${!var}"
    fi

    if [ -z "$val" ]; then
        echo "WARNING: not saving cached empty value for variable $var..." 1>&2
        return 0
    fi

    if [ ! -d "$cache_dir" ]; then
        mkdir -p "$cache_dir" || \
            error "failed to create cache dir $cache_dir"
    fi

    echo "$val" > "$cache_dir/$var"
    if [ $? = 0 ]; then
        echo "saved cached variable $var=$val..." 1>&2
        return 0
    fi

    return 1
}

vm-load-cached-var() {
    local output_dir="$1"
    local var="$2"
    local cache_dir="$output_dir/cache"
    local val

    if [ ! -f "$cache_dir/$var" ]; then
        if [ "$cache" != "local" -a -f "$CACHE_DIR/$var" ]; then
            if [ $(( $(stat -c %Y "$CACHE_DIR/$var") + $CACHE_DECAY )) -gt $(date +%s) ]; then
                cache_dir="$CACHE_DIR"
            else
                return 1
            fi
        else
            return 1
        fi
    fi

    val="$(cat $cache_dir/$var)"
    if [ $? = 0 ]; then
        echo "loaded cached variable $var=$val..." 1>&2
        echo $val
        return 0
    fi

    error "failed to load cached variable $var" 1>&2
    return 1
}

vm-box-cache-supported() {
    # Usage: vm-box-cache-supported
    #
    # Return success if the installed vagrant-qemu implements "vagrant
    # package". Older versions declare the action but do not ship the
    # middlewares it uses, so calling it fails.
    local version dir

    version=$(vagrant plugin list 2>/dev/null |
                  sed -n 's/^vagrant-qemu (\([^,)]*\).*/\1/p' | head -n 1)
    if [ -z "$version" ]; then
        return 1
    fi
    for dir in "$HOME"/.vagrant.d/gems/*/gems/"vagrant-qemu-$version"; do
        if [ -f "$dir/lib/vagrant-qemu/action/export.rb" ]; then
            return 0
        fi
    done
    return 1
}

vm-box-cache-enabled() {
    # Usage: vm-box-cache-enabled
    #
    # Return success if the box cache is in use. Set e2e_vm_cache to
    #   yes:     use a cached box if there is one, create one if there is not
    #   refresh: ignore any cached box, provision from scratch, then replace it
    #   cleanup: remove all cached boxes and exit, see vm-cleanup-boxes
    #            (nuke and drop are synonyms)
    #   no:      do not use or create cached boxes (the default)
    case "${e2e_vm_cache:-no}" in
        yes|1|refresh)
            ;;
        *)
            return 1
            ;;
    esac

    if ! vm-box-cache-supported; then
        echo "WARNING: e2e_vm_cache=$e2e_vm_cache, but the installed" \
             "vagrant-qemu does not support \"vagrant package\"." \
             "Provisioning the VM from scratch..." >&2
        return 1
    fi
    if [ -z "$k8s_release" ] || [ -z "$distro" ]; then
        echo "WARNING: e2e_vm_cache=$e2e_vm_cache, but the versions to" \
             "install are not resolved yet. Provisioning the VM from scratch..." >&2
        return 1
    fi

    # Check the recipe here, where failing aborts the run. The hash of it ends
    # up in the name of a box through command substitutions, which would
    # swallow the failure.
    vm-check-provisioning-recipe

    return 0
}

vm-check-provisioning-recipe() {
    # Usage: vm-check-provisioning-recipe
    #
    # Fail unless every file in BOX_RECIPE_FILES can be read.
    #
    # Hashing an incomplete recipe would name boxes which do not correspond to
    # it, so a file which has been renamed, moved or removed without updating
    # BOX_RECIPE_FILES has to be reported rather than quietly skipped.
    #
    # Call this outside a command substitution. error only exits the subshell
    # of one, which is why vm-provisioning-recipe-hash cannot be the only place
    # which checks.
    local e2e_dir="$nri_resource_policy_src/test/e2e"
    local file unreadable=""

    for file in "${BOX_RECIPE_FILES[@]}"; do
        if [ ! -f "$e2e_dir/$file" ] || [ ! -r "$e2e_dir/$file" ]; then
            unreadable="$unreadable $file"
        fi
    done
    if [ -n "$unreadable" ]; then
        error "cannot read provisioning recipe file(s):$unreadable"
    fi
}

vm-provisioning-recipe-hash() {
    # Usage: vm-provisioning-recipe-hash
    #
    # Print a hash of the files in BOX_RECIPE_FILES, that is, of everything
    # which shapes a provisioned VM.
    local e2e_dir="$nri_resource_policy_src/test/e2e"

    vm-check-provisioning-recipe

    ( cd "$e2e_dir" && cat "${BOX_RECIPE_FILES[@]}" ) | sha256sum | cut -c1-12
}

vm-box-key() {
    # Usage: vm-box-key VMNAME
    #
    # Print the cache key of the box of a fully provisioned VM.
    #
    # VMNAME already covers the topology, the distro and the container runtime,
    # and the topology has to be part of the key: the hostname of the VM is
    # derived from it, and kubeadm bakes the hostname into the name of the node,
    # into the certificates and into etcd.
    local vmname="$1" cri_release gates key

    case "$k8scri" in
        crio) cri_release="$crio_release";;
        *)    cri_release="$containerd_release";;
    esac

    # Sorted, so that the same gates given in another order share a box.
    gates="$(tr ',' '\n' <<< "${k8s_feature_gates//[[:space:]]/}" | sed '/^$/d' | sort | paste -sd, -)"

    key="$vmname-k8s$k8s_release-$k8scri$cri_release"
    key="$key-cni$cni_plugin$cni_release-helm$helm_release"
    if [ -n "$gates" ]; then
        key="$key-gates$gates"
    fi
    key="$key-$(vm-provisioning-recipe-hash)"

    echo "${key//[^A-Za-z0-9._-]/-}"
}

vm-box-name() {
    # Usage: vm-box-name VMNAME
    #
    # Print the name of the vagrant box of the packaged VM of VMNAME.
    echo "$BOX_NAME_PREFIX/$(vm-box-key "$1")"
}

# Testing on a host which already exists, real hardware or a VM somebody else
# made, instead of creating one with vagrant. Set
#   test_hw_addr=user@address   the host to log in to
#   test_hw_key=path            the private key to log in with
#   test_hw_port=port           the ssh port of the host, 22 by default
# The host has to let that user in by key and run sudo without a password.

vm-hw-mode() {
    # Usage: vm-hw-mode
    #
    # Return success if this run targets a host we did not create.
    [ -n "${test_hw_addr:-}" ]
}

vm-hw-valid-target() {
    # Usage: vm-hw-valid-target ADDR
    #
    # Return success if ADDR names both a user and a host.
    local addr="$1"

    case "$addr" in
        ?*@?*) return 0;;
    esac
    echo "test_hw_addr=\"$addr\" names no user: it has to read user@host," \
         "since that user is what the run logs in as and runs sudo as" >&2
    return 1
}

vm-hw-valid-port() {
    # Usage: vm-hw-valid-port PORT
    #
    # Return success if PORT is empty or a TCP port number.
    local port="$1"

    if [ -z "$port" ]; then
        return 0
    fi
    if [[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] && [ "$port" -le 65535 ]; then
        return 0
    fi
    echo "test_hw_port=\"$port\" is not a TCP port number" >&2
    return 1
}

vm-hw-valid-key() {
    # Usage: vm-hw-valid-key PATH
    #
    # Return success if PATH is a private key ssh will agree to use.
    local key="$1" mode

    if [ -z "$key" ]; then
        echo "test_hw_key is not set: a run against a host which is not a VM" \
             "logs in with a key" >&2
        return 1
    fi
    if [ -d "$key" ]; then
        echo "test_hw_key=\"$key\" is a directory, not a private key" >&2
        return 1
    fi
    if [ ! -f "$key" ] || [ ! -r "$key" ]; then
        echo "test_hw_key=\"$key\" is not a readable file" >&2
        return 1
    fi
    # The mode of what the path leads to, like ssh, which opens the key
    # rather than reading the link: a symlink is mode 777 of its own.
    mode=$(stat -Lc %a "$key")
    if [ "${mode: -2}" != "00" ]; then
        echo "test_hw_key=\"$key\" is mode $mode: ssh refuses a key which" \
             "group or others can read, so chmod 600 it" >&2
        return 1
    fi
    return 0
}

vm-hw-valid-hostname() {
    # Usage: vm-hw-valid-hostname NAME
    #
    # Return success if NAME can serve as a Kubernetes node name.
    local name="$1"

    if [ -z "$name" ] || [ "$name" = "localhost" ]; then
        echo "the host calls itself \"$name\", which cannot identify a node:" \
             "give it a name of its own" >&2
        return 1
    fi
    if [[ ! "$name" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]]; then
        echo "the host calls itself \"$name\": a node name takes lower case" \
             "letters, digits and dashes, and starts and ends with a letter" \
             "or a digit" >&2
        return 1
    fi
    return 0
}

vm-hw-check-options() {
    # Usage: vm-hw-check-options
    #
    # Fail the run unless the hardware options are usable.
    #
    # The exits live here rather than in the validators: error only exits the
    # subshell of a command substitution.
    vm-hw-valid-target "${test_hw_addr:-}" ||
        error "test_hw_addr is unusable, see above"
    vm-hw-valid-key "${test_hw_key:-}" ||
        error "test_hw_key is unusable, see above"
    vm-hw-valid-port "${test_hw_port:-}" ||
        error "test_hw_port is unusable, see above"
}

vm-hw-user() {
    # Usage: vm-hw-user
    local addr="${test_hw_addr:-}"
    printf '%s\n' "${addr%%@*}"
}

vm-hw-address() {
    # Usage: vm-hw-address
    local addr="${test_hw_addr:-}"
    printf '%s\n' "${addr#*@}"
}

vm-hw-key() {
    # Usage: vm-hw-key
    #
    # Print the private key to log in with, as an absolute path.
    local key="${test_hw_key:-}"

    if [ -z "$key" ]; then
        return 0
    fi

    # Absolute: a relative path stops working as soon as the ssh config or
    # ansible is used from the output directory.
    realpath -m "$key" 2>/dev/null || printf '%s\n' "$key"
}

vm-hw-ssh() {
    # Usage: vm-hw-ssh COMMAND...
    #
    # Run COMMAND on the host over a connection of our own.
    #
    # Options spelled out rather than -F: these probes run before the
    # generated ssh config exists. BatchMode so that an encrypted key fails
    # instead of waiting for a passphrase nobody can type.
    ssh -i "$(vm-hw-key)" \
        -o BatchMode=yes \
        -o StrictHostKeyChecking=no \
        -o UserKnownHostsFile=/dev/null \
        -o IdentitiesOnly=yes \
        -o PasswordAuthentication=no \
        -o LogLevel=FATAL \
        -o ConnectTimeout=10 \
        -p "${test_hw_port:-22}" \
        "$(vm-hw-user)@$(vm-hw-address)" "$@"
}

vm-hw-system() {
    # Usage: vm-hw-system
    #
    # Print the OS, the online CPUs and the NUMA nodes of the host. Print
    # "unknown" when ssh to the host fails.
    vm-hw-ssh '. /etc/os-release &&
        echo "$PRETTY_NAME, CPUs $(cat /sys/devices/system/cpu/online), NUMA nodes $(cat /sys/devices/system/node/online)"' \
        2>/dev/null || echo unknown
}

vm-hw-hostname() {
    # Usage: vm-hw-hostname
    #
    # Print the short hostname of the host, read from it. Fail, and say what
    # ssh said, when the host cannot be reached.
    local out status

    out=$(vm-hw-ssh hostname -s 2>&1)
    status=$?
    if [ "$status" != 0 ]; then
        echo "cannot reach $(vm-hw-user)@$(vm-hw-address) with the key" \
             "$(vm-hw-key):" >&2
        printf '%s\n' "$out" >&2
        return 1
    fi

    # The last line only: an rc file which echoes would otherwise become a
    # hostname nobody can account for.
    printf '%s\n' "$(tail -n 1 <<< "$out")"
}

vm-hw-runtime-version() {
    # Usage: vm-hw-runtime-version
    #
    # Print the version of the container runtime already installed on the
    # host, without a leading v.
    local runtime out

    case "${k8scri:-containerd}" in
        crio) runtime=crio;;
        *)    runtime=containerd;;
    esac

    # Ask the binary the runtime's systemd unit starts. Another one can come
    # first on the PATH. A host with no unit falls back to the PATH.
    #
    # Tagged on the host, so that the runtime's own output can be told from
    # whatever a login shell prints around it: an untagged "Ubuntu 24.04.1"
    # from a banner would otherwise be read as the version of the runtime.
    out=$(vm-hw-ssh "bin=\$(systemctl show -p ExecStart --value $runtime 2>/dev/null |
                          sed -n 's/^{ path=\([^ ;]*\).*/\1/p' | head -n 1)
                     \${bin:-$runtime} --version 2>/dev/null | sed -n 's/^/ver=/p'" \
              2>/dev/null)

    # The whole version, prerelease and build metadata included, so that an
    # rc is not recorded as the release it precedes.
    printf '%s\n' "$(sed -n 's/^ver=//p' <<< "$out" |
                     grep -oE '[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)*' |
                     head -n 1)"
}

vm-resolve-installed-runtime() {
    # Usage: vm-resolve-installed-runtime
    #
    # Turn a release of "installed" into the version the host already has,
    # and record that provisioning is not to install one.
    #
    # The real version, not a sentinel, so that the box key and the recorded
    # versions name what is actually under test.
    local runtime="${k8scri:-containerd}" ver src

    case "$runtime" in
        crio) [ "${crio_release:-}" = "installed" ] || return 0;;
        *)    [ "${containerd_release:-}" = "installed" ] || return 0;;
    esac

    vm-hw-mode ||
        error "a release of \"installed\" only means something with
test_hw_addr set: there is no host to read a version from while the VM it
would come from has yet to be created."

    # The source install answers to the source, not to manage_runtime, so
    # refuse the pair rather than let one of the two silently win.
    case "$runtime" in
        crio) src="${crio_src:-}";;
        *)    src="${containerd_src:-}";;
    esac
    [ -z "$src" ] ||
        error "a release of \"installed\" and ${runtime}_src=\"$src\" do not go
together: one leaves the runtime the host has alone, the other installs the
binaries of that build over it. Unset one of them."

    ver="$(vm-hw-runtime-version)"
    if [ -z "$ver" ]; then
        error "could not read the version of the $runtime installed on
$(vm-hw-address). Does its systemd unit or that user's PATH name it?"
    fi

    export runtime_preinstalled=1
    case "$runtime" in
        crio) export crio_release="$ver";;
        *)    export containerd_release="$ver";;
    esac

    echo "Runtime already installed on the host: $runtime $ver"
}

vm-resolve-installed-helm() {
    # Usage: vm-resolve-installed-helm
    #
    # Replace helm_release=installed with the version of the Helm on the host,
    # and make provisioning skip the Helm installation.
    local out ver

    [ "${helm_release:-}" = "installed" ] || return 0

    vm-hw-mode ||
        error "helm_release=installed needs test_hw_addr: without it there
is no host to read the Helm version from."

    # Through root's login shell, which is how the tests run helm. Tagged
    # inside it, so that what its profile prints is not read as a version.
    out=$(vm-hw-ssh "sudo -n bash -lc 'helm version --short 2>/dev/null |
                     sed -n s/^/ver=/p'" 2>/dev/null)
    ver="$(sed -n 's/^ver=//p' <<< "$out" |
           grep -oE '[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)*' | head -n 1)"
    if [ -z "$ver" ]; then
        error "could not read the version of the Helm installed on
$(vm-hw-address). Is it on root's PATH?"
    fi

    # helm-launch installs with --rollback-on-failure, which Helm 3 lacks.
    if [ "${ver%%.*}" -lt 4 ]; then
        error "the Helm installed on $(vm-hw-address) is $ver, and the tests
need Helm 4 or later. Unset helm_release to install one."
    fi

    export helm_preinstalled=1
    export helm_release="$ver"

    echo "Reusing existing Helm: $ver"
}

vm-hw-k8s-cluster() {
    # Usage: vm-hw-k8s-cluster
    #
    # Print the version of the Kubernetes cluster running on the host,
    # without a leading v, as "ver=VERSION", each of its nodes as
    # "node=NAME", each taint of its nodes as "taint=KEY:EFFECT", and
    # "taints=read" once the taints have been read.
    #
    # admin.conf can be read only by root. Look kubectl up on the login
    # user's PATH: sudo's secure_path can leave out /usr/local/bin, where a
    # hand installed cluster puts it.
    local k='sudo -n "$(command -v kubectl)" --kubeconfig=/etc/kubernetes/admin.conf'

    vm-hw-ssh "$k get --raw /version 2>/dev/null |
                   sed -n 's/.*\"gitVersion\": *\"v\{0,1\}\([^\"]*\)\".*/ver=\1/p'
               $k get nodes -o name 2>/dev/null | sed -n 's|^node/|node=|p'
               $k get nodes -o jsonpath='{range .items[*].spec.taints[*]}taint={.key}:{.effect}{\"\n\"}{end}' 2>/dev/null &&
                   echo taints=read" \
        2>/dev/null
}

vm-resolve-installed-k8s() {
    # Usage: vm-resolve-installed-k8s
    #
    # Replace k8s_release=installed with the version of the Kubernetes
    # cluster on the host, name the node after the one node of that cluster,
    # and make provisioning skip building a cluster.
    local out ver nodes taints

    [ "${k8s_release:-}" = "installed" ] || return 0

    vm-hw-mode ||
        error "k8s_release=installed needs test_hw_addr: without it there
is no cluster to read."

    [ "${provision:-}" != "all" ] ||
        error "k8s_release=installed cannot be used with provision=all:
provision=all takes the cluster down."

    # The feature gates of a running cluster cannot be changed. Accepting
    # k8s_feature_gates here would record gates the cluster does not have.
    [ -z "${k8s_feature_gates:-}" ] ||
        error "k8s_release=installed cannot be used with k8s_feature_gates:
this run cannot change the gates of the running cluster. Start the cluster
with the gates the tests need, and unset k8s_feature_gates."

    out="$(vm-hw-k8s-cluster)"
    ver="$(sed -n 's/^ver=//p' <<< "$out" | head -n 1)"
    nodes="$(sed -n 's/^node=//p' <<< "$out")"
    taints="$(sed -n 's/^taint=//p' <<< "$out" | grep -v ':PreferNoSchedule$')"

    # The taints=read line shows that the taints were read. Without it, an
    # empty list of taints could mean that reading them failed.
    if [ -z "$ver" ] || [ -z "$nodes" ] || ! grep -qx 'taints=read' <<< "$out"; then
        error "could not read the Kubernetes cluster on $(vm-hw-address)
through /etc/kubernetes/admin.conf. Is it running, and is kubectl on that
user's PATH?"
    fi

    # The tests need only one node.
    if [ "$(wc -l <<< "$nodes")" != 1 ]; then
        error "the cluster on $(vm-hw-address) has more than one node:
$(paste -sd' ' <<< "$nodes"). The tests need a single-node cluster."
    fi

    # This run does not remove taints, and the tests cannot run on a tainted
    # node.
    if [ -n "$taints" ]; then
        error "the node $nodes on $(vm-hw-address) has taints:
$(paste -sd' ' <<< "$taints"). The tests cannot run pods on it. Remove the
taints, for example: kubectl taint nodes $nodes KEY:EFFECT-"
    fi

    export k8s_preinstalled=1
    export k8s_release="$ver"
    export VM_HOSTNAME="$nodes"

    echo "Reusing existing Kubernetes cluster: $ver, node $nodes"
}

vm-hw-check-sudo() {
    # Usage: vm-hw-check-sudo
    #
    # Return success if the login user can run sudo without a password.
    vm-hw-ssh sudo -n true > /dev/null 2>&1
}

vm-hw-cluster-kind() {
    # Usage: vm-hw-cluster-kind
    #
    # Print the kind of Kubernetes cluster the host belongs to: kubeadm for
    # one kubeadm made, foreign for one it did not, none for a host in no
    # cluster, and unknown if the question could not be put to the host.
    local probe answer

    # Two questions, because neither answers for the other. kubeadm's own
    # files are there whether or not anything of that cluster still runs,
    # and kubeadm init refuses over either of them: admin.conf names a
    # control plane node, kubelet.conf one which joined a cluster somebody
    # else runs. The ports are what an active node of any other kind has
    # instead, k3s and its like leaving none of kubeadm's files behind, and
    # they are two of the ones kubeadm init claims for itself. The files are
    # asked about first, so a cluster this harness built reads as kubeadm
    # although its ports answer too.
    #
    # A host with no ss says so rather than letting an unanswered question
    # read as a free host.
    probe='
test -f /etc/kubernetes/admin.conf -o -f /etc/kubernetes/kubelet.conf &&
    { echo cluster=kubeadm; exit 0; }
command -v ss > /dev/null 2>&1 ||
    { echo cluster=unknown; exit 0; }
test -n "$(ss -Htln "sport = :6443 or sport = :10250")" &&
    { echo cluster=foreign; exit 0; }
echo cluster=none'

    # The answer is tagged and printed rather than carried by the exit
    # status, which cannot tell a host saying "none" from one which was
    # never reached: ssh exits 255 for its own failures and sudo 1 for a
    # refused password, and neither means the host is free. The words are
    # mapped rather than echoed on, so anything else the connection puts on
    # stdout is unknown instead of a kind.
    answer=$(vm-hw-ssh "sudo -n sh -c '$probe'" 2>/dev/null)

    case "$(sed -n 's/^cluster=//p' <<< "$answer" | tail -n 1)" in
        kubeadm) echo kubeadm;;
        foreign) echo foreign;;
        none)    echo none;;
        *)       echo unknown;;
    esac
}

vm-hw-recorded-key() {
    # Usage: vm-hw-recorded-key
    #
    # Print the versions recorded on the host, or nothing if it carries no
    # record or cannot be asked.
    local out

    vm-hw-mode || return 0

    # Over sudo, since the file is root owned, and tagged on the host so that
    # the answer can be told from anything a login shell prints around it. An
    # absent or empty record prints nothing, and so does a host which cannot
    # be reached: "cannot tell" has to read as "nothing recorded" rather than
    # as a mismatch.
    out=$(vm-hw-ssh "sudo -n sh -c 'test -s $VM_HW_KEY_PATH \
&& sed -n \"1s/^/key=/p\" $VM_HW_KEY_PATH'" 2>/dev/null)

    sed -n 's/^key=//p' <<< "$out" | tail -n 1
}

vm-hw-record-key() {
    # Usage: vm-hw-record-key KEY
    #
    # Record KEY on the host as the versions it has just been provisioned
    # with. An empty KEY records nothing.
    local key="$1"

    vm-hw-mode || return 0

    if [ -z "$key" ]; then
        return 0
    fi

    if ! printf '%s\n' "$key" |
            vm-hw-ssh sudo -n tee "$VM_HW_KEY_PATH" > /dev/null 2>&1; then
        echo "WARNING: failed to record the versions on $(vm-hw-address) as" \
             "$VM_HW_KEY_PATH. A later run cannot tell what is installed on" \
             "the host, and will treat it as provisioned by this run's" \
             "output directory." >&2
    fi
}

vm-hw-forget-key() {
    # Usage: vm-hw-forget-key
    #
    # Drop the record of the versions the host carries. Return success only
    # if the host no longer carries one.
    vm-hw-mode || return 0

    vm-hw-ssh sudo -n rm -f "$VM_HW_KEY_PATH" > /dev/null 2>&1
}

vm-hw-recorded-target() {
    # Usage: vm-hw-recorded-target VAGRANTDIR
    #
    # Print the address of the host an output directory belongs to, or
    # nothing if none was recorded.
    local vagrantdir="$1"

    if [ -s "$vagrantdir/$VM_HW_ADDR_FILE" ]; then
        head -n 1 "$vagrantdir/$VM_HW_ADDR_FILE"
    fi
}

vm-hw-check-target() {
    # Usage: vm-hw-check-target VAGRANTDIR
    #
    # Fail the run if an output directory belongs to another host, and claim
    # it for this one when it belongs to none.
    local vagrantdir="$1" addr recorded

    # A directory with a Vagrantfile belongs to a VM, and what is recorded in
    # it describes that VM. Claiming it would read those versions as the
    # host's and report a cluster nobody here built.
    if [ -f "$vagrantdir/Vagrantfile" ]; then
        error "the output directory $vagrantdir belongs to a VM, and this run
targets the host $(vm-hw-address). Give the run an output directory of its
own, or unset test_hw_addr to use the VM in this one."
    fi

    # Two VMs that forward their ssh ports to 127.0.0.1 are two hosts. So the
    # address carries a port other than 22.
    addr="$(vm-hw-address)"
    if [ "${test_hw_port:-22}" != 22 ]; then
        addr="$addr:$test_hw_port"
    fi
    recorded="$(vm-hw-recorded-target "$vagrantdir")"

    # The address alone, not user@address: the cluster belongs to the machine,
    # so two runs logging in as different users are the same host. provision=all
    # claims the directory instead, having rebuilt whatever was on it.
    if [ -n "$recorded" ] && [ "$recorded" != "$addr" ] &&
       [ "${provision:-}" != "all" ]; then
        error "the output directory $vagrantdir was recorded against
$recorded, and this run targets $addr. Two hosts which answer to the same
short hostname land in the same directory. If this is that host under a new
address, set vm_name to keep the two runs apart, or provision=all to take
down what is on $addr and build a cluster there again."
    fi

    if [ "$recorded" = "$addr" ]; then
        return 0
    fi

    # A preview changes nothing on the host. So it claims nothing.
    if vm-hw-ansible-preview; then
        return 0
    fi

    if ! echo "$addr" > "$vagrantdir/$VM_HW_ADDR_FILE"; then
        echo "WARNING: failed to record $addr as the host of $vagrantdir." \
             "A later run cannot tell whether it is pointed at the same" \
             "host." >&2
    fi
}

vm-hw-check-provisionable() {
    # Usage: vm-hw-check-provisionable RECORDED
    #
    # Fail the run rather than provision over a cluster nobody asked to lose.
    # RECORDED is the versions the host carries, empty if it carries none.
    local recorded="$1"

    vm-hw-check-sudo ||
        error "$(vm-hw-user)@$(vm-hw-address) cannot run sudo without a
password, which provisioning and the tests both need. Check the host's
sudoers, and that test_hw_key is the key that user accepts."

    # With k8s_release=installed the cluster is used as it is, so the checks
    # below do not apply.
    if [ -n "${k8s_preinstalled:-}" ]; then
        return 0
    fi

    # provision=all is permission to take down a cluster this harness could
    # have built, and nothing more: the playbook resets what kubeadm made
    # and leaves anything else running, so a foreign cluster would keep the
    # ports kubeadm init needs and the run would die having already changed
    # the host's packages, runtime and networking.
    case "$(vm-hw-cluster-kind)" in
        kubeadm)
            if [ "${provision:-}" != "all" ] && [ -z "$recorded" ]; then
                error "$(vm-hw-address) is already part of a Kubernetes cluster
and this run has no record of what went into it. Set provision=all to take
what is there down and build a cluster again, or point the run at a host which
is in none."
            fi
            ;;
        foreign)
            error "$(vm-hw-address) runs a Kubernetes cluster this harness did
not build: the ports kubeadm init needs are taken and the host has no kubeadm
configuration, which is what k3s and its like look like. The tests run on a
kubeadm cluster of their own, and somebody else's is not this harness's to
take down, provision=all included. Take it down and run again, or point the
run at another host."
            ;;
        unknown)
            error "cannot tell what $(vm-hw-address) runs: it did not answer,
or could not. ss is what the question needs, from iproute2. Provisioning
would reconfigure the host's runtime and CNI, so it is not attempted on an
answer this run does not have."
            ;;
    esac

    return 0
}

vm-hw-refuse-reboot() {
    # Usage: vm-hw-refuse-reboot WHAT
    #
    # Fail the run, naming WHAT, if the node is a host we were given.
    #
    # Rebooting goes through vagrant, and a host we were given has no
    # Vagrantfile, so the same path would switch it off for good.
    vm-hw-mode || return 0

    error "$1 needs the node rebooted, which $(vm-hw-address) does not get:
the framework can halt a host we were given but has no way to switch it back
on. Run this on a VM of its own, or leave it out of a run against a host."
}

vm-hw-ansible-args() {
    # Usage: vm-hw-ansible-args
    #
    # Print the ansible-playbook options that ansible and e2e_ansible_args
    # ask for, on one line. Fail on an unknown value of ansible.
    local modes=() mode words=""

    IFS=, read -r -a modes <<< "${ansible:-}"
    for mode in "${modes[@]}"; do
        case "$mode" in
            dry-run)
                words+="--check --diff "
                ;;
            step)
                words+="--step --diff "
                ;;
            *)
                echo "ansible=\"$ansible\": $mode is not supported. Use" \
                     "dry-run, step or dry-run,step." >&2
                return 1
                ;;
        esac
    done

    words+="${e2e_ansible_args:-}"
    echo "${words% }"
}

vm-hw-ansible-preview() {
    # Usage: vm-hw-ansible-preview
    #
    # Return success if ansible or e2e_ansible_args makes the playbook change
    # nothing. Fail the run on an option that is not in the list below.
    local args=() arg preview="" words

    # read takes only the first line.
    if [[ "${ansible:-}${e2e_ansible_args:-}" == *$'\n'* ]]; then
        error "ansible and e2e_ansible_args must be on a single line."
    fi
    words="$(vm-hw-ansible-args)" || error "ansible is unusable, see above"

    # Split as vm-provision-hw splits it.
    read -r -a args <<< "$words"
    for arg in "${args[@]}"; do
        # Take only options that keep the host, the connection, the tasks
        # and the variables of the run.
        case "$arg" in
            --check|-C|--syntax-check|--list-hosts|--list-tasks|--list-tags|\
            --help|-h|--version)
                preview=1
                ;;
            --diff|-D|--step|-v|-vv|-vvv|-vvvv)
                ;;
            *)
                error "e2e_ansible_args=\"$e2e_ansible_args\": $arg is not
supported. Use --check, -C, --diff, -D, --step, -v to -vvvv, --syntax-check,
--list-hosts, --list-tasks, --list-tags, --help, -h or --version, each one on
its own."
                ;;
        esac
    done

    [ -n "$preview" ]
}

vm-provision-hw() {
    # Usage: vm-provision-hw VAGRANTDIR
    #
    # Run the provisioning playbook against the host. Add the options that
    # ansible and e2e_ansible_args ask for to its command line.
    local vagrantdir="$1"
    local playbook="$nri_resource_policy_src/test/e2e/playbook/provision.yaml"
    local login_args=()
    local extra_args=()
    local reset=false

    mapfile -t login_args < <(vm-ansible-login-args "$VM_HOSTNAME" "$vagrantdir")
    read -r -a extra_args <<< "$(vm-hw-ansible-args)"

    if [ "${provision:-}" = "all" ]; then
        reset=true
    fi

    # Ansible appends to its log. Remove the log of an earlier run.
    rm -f "$vagrantdir/$VM_HW_STEP_LOG"

    echo "provisioning $VM_HOSTNAME..."
    (cd "$vagrantdir";
     export ANSIBLE_PIPELINING=True;
     if [[ " ${extra_args[*]} " == *" --step "* ]]; then
         export ANSIBLE_LOG_PATH="$vagrantdir/$VM_HW_STEP_LOG"
     fi
     # The options of ansible and e2e_ansible_args come before the variables
     # of the run. A later --extra-vars wins. So the options cannot override
     # the run's own variables.
     ANSIBLE_SSH_ARGS="-F $vagrantdir/.ssh-config" ansible-playbook "$playbook" \
          "${extra_args[@]}" \
          -i "$VM_HOSTNAME," "${login_args[@]}" \
          --ssh-common-args "-F $vagrantdir/.ssh-config" \
          --extra-vars "@$vagrantdir/ansible-vars.json" \
          --extra-vars "kubeadm_reset=$reset"
    ) || error "failed to provision $VM_HOSTNAME"
}

vm-hw-skipped-tasks() {
    # Usage: vm-hw-skipped-tasks VAGRANTDIR
    #
    # Print the tasks that the latest provisioning in VAGRANTDIR skipped, one
    # per line.
    local log="$1/$VM_HW_STEP_LOG"

    [ -f "$log" ] || return 0

    # Each prompt leaves a "Perform task: TASK: NAME" line in the log. After
    # a yes answer, ansible logs a "TASK [NAME]" line.
    awk '
        / \| Perform task: TASK: / {
            if (asked != "") print asked
            asked = $0
            sub(/.* \| Perform task: TASK: /, "", asked)
            sub(/ \(N\)o\/\(y\)es\/\(c\)ontinue: .*/, "", asked)
            next
        }
        / \| (TASK|RUNNING HANDLER) \[/ { asked = "" }
        END { if (asked != "") print asked }
    ' "$log"
}

vm-hw-confirm-record() {
    # Usage: vm-hw-confirm-record VAGRANTDIR
    #
    # Return success to record the host as provisioned. Ask the user first
    # when the latest provisioning in VAGRANTDIR skipped tasks.
    local skipped answer

    skipped="$(vm-hw-skipped-tasks "$1")"
    [ -n "$skipped" ] || return 0

    echo ""
    echo "These provisioning tasks were skipped:"
    sed 's/^/    /' <<< "$skipped"
    echo "Later runs do not run the playbook again on a recorded host."
    echo "Set provision=all to run it again."
    read -r -p "Record the host as provisioned? [y/N] " answer || answer=""
    case "$answer" in
        y|Y|yes|YES)
            return 0
            ;;
    esac

    echo "The run does not record the host as provisioned."
    return 1
}

vm-hw-resolve-names() {
    # Usage: vm-hw-resolve-names
    #
    # Set VM_HOSTNAME to the host's own name and vm_name to that plus the
    # runtime, so that a containerd run and a crio one against the same host
    # keep separate output directories.
    local hostname="${VM_HOSTNAME:-}"

    # An exported name is taken as the answer: reading it costs an ssh round
    # trip, and run.sh and run_tests.sh both default vm_name.

    if [ -z "$hostname" ]; then
        vm-hw-check-options
        hostname="$(vm-hw-hostname)" ||
            error "could not read the name of the host, see above"
        # With k8s_release=installed the node name comes from the cluster, so
        # the hostname is not checked.
        [ "${k8s_release:-}" = "installed" ] ||
            vm-hw-valid-hostname "$hostname" ||
            error "the host does not have a usable name, see above"
    fi

    export VM_HOSTNAME="$hostname"
    export vm_name="${vm_name:-$hostname-${k8scri:-containerd}}"
}

vm-write-hw-ssh-config() {
    # Usage: vm-write-hw-ssh-config VAGRANTDIR HOSTNAME
    #
    # Write the ssh config of a host we did not create into
    # $VAGRANTDIR/.ssh-config.
    local vagrantdir="$1" hostname="$2" aliases="node $2"
    local vm_alias="${vm_name:-}"

    # Answer to both names the framework uses: vm-command goes through
    # VM_HOSTNAME, and ansible is given the inventory host, which run.sh
    # normalises the slashes out of.
    vm_alias="${vm_alias//\//-}"
    if [ -n "$vm_alias" ] && [ "$vm_alias" != "$hostname" ]; then
        aliases="$aliases $vm_alias"
    fi

    # The shape vagrant ssh-config produces, alias included. Host key checking
    # is off and known hosts discarded, as on the vagrant path.
    cat > "$vagrantdir/.ssh-config" <<EOF
Host $aliases
  HostName $(vm-hw-address)
  Port ${test_hw_port:-22}
  User $(vm-hw-user)
  UserKnownHostsFile /dev/null
  StrictHostKeyChecking no
  PasswordAuthentication no
  BatchMode yes
  IdentityFile "$(vm-hw-key)"
  IdentitiesOnly yes
  LogLevel FATAL

  ControlMaster auto
  ControlPersist 60
  ControlPath /tmp/ssh-%C
EOF
}

vm-sed-escape() {
    # Usage: vm-sed-escape STRING
    #
    # Print STRING escaped for the replacement of a sed s command, so that
    # the replacement is exactly STRING. The command can use any of the
    # delimiters / | and :. Without the escape, a "&" in STRING would insert
    # the matched text.
    printf '%s\n' "$1" | sed -e 's/[\\\/&|:]/\\&/g'
}

vm-write-env-file() {
    # Usage: vm-write-env-file VAGRANTDIR [NO_PROVISION [VM_UUID]]
    #
    # Write the dotenv file of a run, unless it is already there, and keep its
    # provisioning flag in step. VM_UUID is the SMBIOS system UUID of the VM,
    # and the file records it.
    #
    # A host which is not a VM needs it too: the proxy settings are read back
    # out of it.
    local vagrantdir="$1" no_provision="${2:-}" vm_uuid="${3:-}"
    local files="$nri_resource_policy_src/test/e2e/files"
    local SSH_PORT ESCAPED_PROXY ESCAPED_QEMU_BIN

    if [ ! -f "$vagrantdir/env" ]; then
	ESCAPED_QEMU_BIN=$(vm-sed-escape "${qemu_bin:-}")
	# Get a random port between 50023 - 52071 to be used to access the VM
	SSH_PORT="$[ $RANDOM % 2048 + 50023 ]"

	if [ ! -z "${proxy:-}" ]; then
	    ESCAPED_PROXY=$(vm-sed-escape "$proxy")

	    sed -e "s/\#PROXY=\"\"/PROXY=\"$ESCAPED_PROXY\"/g" \
		-e "s/\#HTTP/HTTP/g" \
		-e "s/DNS_NAMESERVER=\"\"/DNS_NAMESERVER=\"${dns_nameserver:-}\"/g" \
		-e "s/DNS_SEARCH_DOMAIN=\"\"/DNS_SEARCH_DOMAIN=\"${dns_search_domain:-}\"/g" \
		-e "s/SSH_PORT=/SSH_PORT=$SSH_PORT/g" \
                -e "s:CACHE_DIR=:CACHE_DIR=\"${CACHE_DIR:-}\":g" \
                -e "s:E2E_NO_PROVISION=:E2E_NO_PROVISION=$no_provision:g" \
                -e "s:QEMU_BIN=:QEMU_BIN=\"$ESCAPED_QEMU_BIN\":g" \
                -e "s:VM_UUID=:VM_UUID=$vm_uuid:g" \
		"$files/env.in" > "$vagrantdir/env"
	else
	    sed -e "s/DNS_NAMESERVER=\"\"/DNS_NAMESERVER=\"${dns_nameserver:-}\"/g" \
		-e "s/DNS_SEARCH_DOMAIN=\"\"/DNS_SEARCH_DOMAIN=\"${dns_search_domain:-}\"/g" \
		-e "s/SSH_PORT=/SSH_PORT=$SSH_PORT/g" \
                -e "s:CACHE_DIR=:CACHE_DIR=\"${CACHE_DIR:-}\":g" \
                -e "s:E2E_NO_PROVISION=:E2E_NO_PROVISION=$no_provision:g" \
                -e "s:QEMU_BIN=:QEMU_BIN=\"$ESCAPED_QEMU_BIN\":g" \
                -e "s:VM_UUID=:VM_UUID=$vm_uuid:g" \
		"$files/env.in" > "$vagrantdir/env"
	fi
    fi

    # An env file written before this VM was known to come from a box has no
    # flag, or a stale one. Keep it in sync, so that a vagrant up which is not
    # ours, from make up or make ssh, does not provision the VM either.
    if [ -n "$no_provision" ] && [ -f "$vagrantdir/env" ] &&
           ! grep -q '^E2E_NO_PROVISION=1$' "$vagrantdir/env"; then
        sed -i 's/^E2E_NO_PROVISION=.*$/E2E_NO_PROVISION=1/' "$vagrantdir/env"
        grep -q '^E2E_NO_PROVISION=1$' "$vagrantdir/env" ||
            echo "E2E_NO_PROVISION=1" >> "$vagrantdir/env"
    fi
}

vm-hw-check-cache-conflict() {
    # Usage: vm-hw-check-cache-conflict
    #
    # Fail the run if it asks for the box cache against a host we did not
    # create: there is nothing to package and no cached box to use.
    case "${e2e_vm_cache:-no}" in
        yes|1|refresh)
            error "e2e_vm_cache=$e2e_vm_cache and test_hw_addr do not go
together: a host we were given is never created from a box and cannot be
packaged into one. Unset one of them."
            ;;
    esac
    return 0
}

vm-hw-check-kernel-conflict() {
    # Usage: vm-hw-check-kernel-conflict
    #
    # Fail the run if it asks for a custom kernel on a host we were given.
    #
    # Sooner than vm-kernel-pkgs-install: custom-kernel.yaml writes a grub
    # drop-in and builds a kernel first, and both outlive the run.
    #
    # The pair, as in the playbook: one of the two on its own builds nothing.
    if [ -z "${kernel_getsource:-}" ] || [ -z "${kernel_config:-}" ]; then
        return 0
    fi

    error "kernel_getsource and kernel_config do not go together with
test_hw_addr: a custom kernel is installed by booting into it, and a host we
were given is never rebooted. Unset them, or run this on a VM of its own."
}

vm-setup-hw() {
    # Usage: vm-setup-hw OUTPUT_DIR VMNAME KEY RECORDED
    #
    # Prepare a host we were given, instead of creating a VM. RECORDED is the
    # versions the host carries, empty if it carries none.
    local output_dir="$1" vmname="$2" vm_key="$3" recorded="$4"
    local vagrantdir="$output_dir" first="" previewdir

    mkdir -p "$vagrantdir"
    vm-write-env-file "$vagrantdir"

    # Nothing recorded on the host is a host which has not been provisioned.
    [ -n "$recorded" ] || first=1

    # A preview runs on a recorded host, too. It changes nothing. So the
    # record stays as it is. The run ends when the playbook finishes.
    if vm-hw-ansible-preview; then
        vm-hw-check-provisionable "$recorded"
        # The ssh config and the variables go to a temporary directory.
        # With provision=all, the output directory can belong to another
        # host. Its files must keep pointing at that host.
        previewdir="$(mktemp -d)" ||
            error "cannot create a directory for the preview"
        trap "rm -rf \"$previewdir\"" EXIT
        cp "$vagrantdir/env" "$previewdir/env" ||
            error "cannot copy $vagrantdir/env to $previewdir"
        vm-write-hw-ssh-config "$previewdir" "$VM_HOSTNAME"
        vm-write-ansible-vars "$previewdir"
        vm-provision-hw "$previewdir"
        # The report reads the verdict from summary.txt.
        echo "Test verdict: SKIP (provisioning previewed with" \
             "ansible-playbook $(vm-hw-ansible-args))" |
            tee -a "$SUMMARY_FILE"
        exit 0
    fi

    vm-write-hw-ssh-config "$vagrantdir" "$VM_HOSTNAME"
    vm-write-ansible-vars "$vagrantdir"

    # provision at all: a first run, or one which was asked to.
    if [ -n "$first" ] || [ -n "${provision:-}" ]; then
        vm-hw-check-provisionable "$recorded"
        # Provisioning installs and restarts the runtime this run resolved,
        # whether or not it goes on to rebuild the cluster, so the recorded
        # versions stop being true the moment it starts. A run which dies in
        # between must not leave them for the next one to read as a host
        # which is ready.
        vm-hw-forget-key ||
            error "cannot remove $VM_HW_KEY_PATH on $(vm-hw-address). A run
which failed partway would leave it naming versions the host no longer has,
and the next run would trust them, so one is not started."
        # After it, so that only a host which really carries these versions
        # is recorded as carrying them.
        vm-provision-hw "$vagrantdir"
        if vm-hw-confirm-record "$vagrantdir"; then
            vm-record-box-key "$vagrantdir" "$vm_key"
        fi
    fi

    mkdir -p "$COMMAND_OUTPUT_DIR"
    rm -f "$COMMAND_OUTPUT_DIR"/0*

    # The cluster may have been built days ago, on a host rebooted since.
    wait-for-node-ready
    wait-for-cluster-recovery
    wait-for-dns-ready
}

vm-json-quote() {
    # Usage: vm-json-quote VALUE
    #
    # Print VALUE as a JSON string.
    local s="${1//\\/\\\\}"

    s="${s//\"/\\\"}"
    printf '"%s"' "$s"
}

vm-write-ansible-vars() {
    # Usage: vm-write-ansible-vars VAGRANTDIR
    #
    # Write the variables the provisioning playbook takes into
    # $VAGRANTDIR/ansible-vars.json, which both ways of provisioning read.
    #
    # kubeadm_reset is not among them. The file outlives the run which wrote
    # it, and permission to take a cluster down belongs to the command which
    # is running, so both ways of provisioning pass that one on the command
    # line instead.
    local vagrantdir="$1"
    local cri_runtime="${k8scri:-containerd}"
    local containerd_rel="" containerd_source=""
    local crio_rel="1.28.1" crio_source=""
    local http_p="" https_p="" no_p=""
    local hardware=false manage_rt=true manage_k8s=true manage_helm=true

    # Only the selected runtime's release is passed on. crio keeps a fallback
    # so the tarball URL the playbook builds from it stays well formed when it
    # goes unused.
    if [ "$cri_runtime" = "containerd" ]; then
        containerd_rel="${containerd_release:-}"
        containerd_source="${containerd_src:-}"
    else
        crio_rel="${crio_release:-}"
        crio_source="${crio_src:-}"
    fi

    # All three proxy variables are read back from the env file, which is
    # where files/env.in spells NO_PROXY out.
    if [ -f "$vagrantdir/env" ]; then
        { read -r http_p; read -r https_p; read -r no_p; } < <(
            set +u
            . "$vagrantdir/env" > /dev/null 2>&1
            printf '%s\n%s\n%s\n' "${http_proxy:-}" "${https_proxy:-}" \
                   "${no_proxy:-}"
        )
    fi

    # Tells the playbook it is on a host somebody owns. Anything fine to do to
    # a throwaway VM and rude to do to such a host is gated on this.
    if vm-hw-mode; then
        hardware=true
    fi

    # Set when the host's own runtime is being used, so provisioning knows to
    # configure it rather than replace it.
    if [ -n "${runtime_preinstalled:-}" ]; then
        manage_rt=false
    fi

    # Set when the existing cluster is used, so provisioning
    # neither installs Kubernetes nor builds a cluster.
    if [ -n "${k8s_preinstalled:-}" ]; then
        manage_k8s=false
    fi

    # Set when the existing Helm is used.
    if [ -n "${helm_preinstalled:-}" ]; then
        manage_helm=false
    fi

    cat > "$vagrantdir/ansible-vars.json" <<EOF
{
  "network": "10.217.0.0/16",
  "hostname": $(vm-json-quote "${VM_HOSTNAME:-}"),
  "dns_nameserver": $(vm-json-quote "${dns_nameserver:-}"),
  "dns_search_domain": $(vm-json-quote "${dns_search_domain:-}"),
  "https_proxy": $(vm-json-quote "$https_p"),
  "http_proxy": $(vm-json-quote "$http_p"),
  "no_proxy": $(vm-json-quote "$no_p"),
  "kernel_getsource": $(vm-json-quote "${kernel_getsource:-}"),
  "kernel_config": $(vm-json-quote "${kernel_config:-}"),
  "k8s_release": $(vm-json-quote "${k8s_release:-}"),
  "k8s_version": $(vm-json-quote "${k8s_version:-}"),
  "k8s_feature_gates": $(vm-json-quote "${k8s_feature_gates:-}"),
  "is_hardware": $hardware,
  "manage_runtime": $manage_rt,
  "manage_k8s": $manage_k8s,
  "manage_helm": $manage_helm,
  "helm_release": $(vm-json-quote "${helm_release:-}"),
  "cri_runtime": $(vm-json-quote "$cri_runtime"),
  "containerd_release": $(vm-json-quote "$containerd_rel"),
  "containerd_src": $(vm-json-quote "$containerd_source"),
  "crio_release": $(vm-json-quote "$crio_rel"),
  "crio_src": $(vm-json-quote "$crio_source"),
  "cache_dir": $(vm-json-quote "${CACHE_DIR:-}"),
  "cni_plugin": $(vm-json-quote "${cni_plugin:-}"),
  "cni_release": $(vm-json-quote "${cni_release:-}"),
  "nri_resource_policy_src": $(vm-json-quote "${nri_resource_policy_src:-}")
}
EOF
}

vm-recorded-box-key() {
    # Usage: vm-recorded-box-key VAGRANTDIR
    #
    # Print the box key recorded for the VM of an output directory, or nothing
    # if there is none to read.
    #
    # vm-record-box-key writes the file when a VM is created. A VM which
    # predates the file and came from a cached box still names that box in its
    # Vagrantfile, and the name holds the key, so read it as a fallback. A VM
    # which predates the file and was provisioned from a distro image has
    # nothing to read, which is why an empty answer means "cannot tell" and
    # never "does not match".
    #
    # A host we were given answers for itself, and nothing in an output
    # directory speaks for it: several directories can name one host, and what
    # any of them was told stops being true as soon as another rebuilds it.
    local vagrantdir="$1" key

    if vm-hw-mode; then
        vm-hw-recorded-key
        return
    fi

    if [ -s "$vagrantdir/$VM_KEY_FILE" ]; then
        head -n 1 "$vagrantdir/$VM_KEY_FILE"
        return 0
    fi

    key="$(sed -n "s|^IMAGE_NAME = \"$BOX_NAME_PREFIX/\(.*\)\"$|\1|p" \
               "$vagrantdir/Vagrantfile" 2>/dev/null | head -n 1)"
    if [ -n "$key" ]; then
        echo "$key"
    fi
}

vm-record-box-key() {
    # Usage: vm-record-box-key VAGRANTDIR KEY
    #
    # Record KEY as the versions the VM of an output directory has just been
    # created with. An empty KEY records nothing.
    #
    # Only for a VM which this run created. Rewriting the file for a VM which
    # was already there would bless a mismatch instead of reporting it.
    #
    # A host we were given is recorded on the host and nowhere else, so that
    # no copy of this can be read as its state once it has moved on.
    local vagrantdir="$1" key="$2"

    if [ -z "$key" ]; then
        return 0
    fi

    if vm-hw-mode; then
        vm-hw-record-key "$key"
        return
    fi

    if ! echo "$key" > "$vagrantdir/$VM_KEY_FILE"; then
        echo "WARNING: failed to record the versions of the VM in" \
             "$vagrantdir. A later run cannot tell whether they are still" \
             "the ones it resolves." >&2
    fi
}

vm-report-box-key-mismatch() {
    # Usage: vm-report-box-key-mismatch RECORDED CURRENT
    #
    # Print how the versions of an existing VM differ from the ones this run
    # resolved.
    #
    # A key is a "-" separated list whose components hold "-" themselves, so
    # the fields of two keys only line up when there are as many of them.
    # Which is the usual case, both keys starting with the same VM name and
    # carrying the same components, and the exception is a run which added or
    # dropped the feature gates. Print the keys whole when they do not line up.
    local recorded="$1" current="$2"
    local -a was now
    local i last label files

    IFS=- read -r -a was <<< "$recorded"
    IFS=- read -r -a now <<< "$current"

    if [ "${#was[@]}" = "${#now[@]}" ]; then
        # The last field is the hash of the provisioning recipe, which says
        # nothing to a reader on its own.
        last=$(( ${#was[@]} - 1 ))
        for i in "${!was[@]}"; do
            if [ "${was[$i]}" = "${now[$i]}" ]; then
                continue
            fi
            label=""
            if [ "$i" = "$last" ]; then
                label="provisioning recipe "
            fi
            echo "  $label${was[$i]} -> ${now[$i]}" >&2
        done
        if [ "${was[$last]}" != "${now[$last]}" ]; then
            files=$(printf '%s, ' "${BOX_RECIPE_FILES[@]}")
            echo "" >&2
            echo "The recipe is these files under test/e2e:
  ${files%, }
Editing any of them changes the hash. A different hash means this machine
was provisioned from a different copy of these files. It does not mean the
versions installed on it differ." >&2
        fi
    else
        echo "  VM:  $recorded" >&2
        echo "  run: $current" >&2
    fi
}

vm-box-key-recipe-only() {
    # Usage: vm-box-key-recipe-only RECORDED CURRENT
    #
    # Return success if two box keys differ in the provisioning recipe alone.
    local recorded="$1" current="$2"

    # The recipe hash is the last field and holds no "-" itself, so what is
    # in front of it is everything else the key says.
    [ "${recorded%-*}" = "${current%-*}" ] && [ "$recorded" != "$current" ]
}

vm-check-recorded-box-key() {
    # Usage: vm-check-recorded-box-key VAGRANTDIR KEY RECORDED
    #
    # Fail unless the VM of an output directory was provisioned with KEY, the
    # versions this run resolved. RECORDED is the versions it was provisioned
    # with, empty if none are recorded. An empty KEY checks nothing.
    #
    # vagrant provisions a machine once, so an output directory which is kept
    # boots the VM it has however old the Kubernetes, the container runtime,
    # the CNI plugin or Helm in it have become, while the run goes on
    # reporting the versions it resolved. Set e2e_vm_versions to
    #   check:  refuse to run against a VM which does not match (the default)
    #   ignore: warn and run against the VM as it is
    #
    # A run which was asked to provision again only warns: provisioning is
    # what changes the versions in a VM, so refusing to start would block the
    # one thing which resolves the difference. Only provision=all rebuilds
    # the cluster, so only it ends up matching.
    local vagrantdir="$1" key="$2" recorded="$3" what

    case "${e2e_vm_versions:-check}" in
        check|ignore)
            ;;
        *)
            error "invalid e2e_vm_versions value: \"$e2e_vm_versions\"," \
                  "expected check or ignore"
            ;;
    esac

    if [ -z "$key" ]; then
        return 0
    fi

    if [ -z "$recorded" ]; then
        echo "WARNING: the versions of the VM in $vagrantdir are not" \
             "recorded, so what is installed in it cannot be told apart" \
             "from what this run resolved." >&2
        return 0
    fi

    if [ "$recorded" = "$key" ]; then
        return 0
    fi

    echo "" >&2
    if vm-hw-mode; then
        echo "$(vm-hw-address) is not provisioned with what this run" \
             "resolved:" >&2
    else
        echo "The VM in $vagrantdir is not provisioned with what this run" \
             "resolved:" >&2
    fi
    vm-report-box-key-mismatch "$recorded" "$key"

    if [ "${provision:-}" = "all" ]; then
        echo "" >&2
        echo "WARNING: provision=all, so the VM is provisioned again," \
             "cluster included, and is expected to end up with what this" \
             "run resolved." >&2
        echo "" >&2
        return 0
    fi

    if [ -n "${provision:-}" ]; then
        echo "" >&2
        echo "WARNING: provision=$provision, so provisioning runs again but" \
             "the cluster is left as it is. Use provision=all to rebuild it" \
             "with the versions above." >&2
        echo "" >&2
        return 0
    fi

    # A preview changes nothing. It shows what provisioning would change.
    if vm-hw-mode && vm-hw-ansible-preview; then
        echo "" >&2
        echo "WARNING: ansible-playbook $(vm-hw-ansible-args) only previews" \
             "provisioning." >&2
        echo "" >&2
        return 0
    fi

    if [ "${e2e_vm_versions:-check}" = "ignore" ]; then
        echo "" >&2
        echo "WARNING: e2e_vm_versions=ignore, so the tests run against the" \
             "VM as it is. Every version this run reports is one it" \
             "resolved, not one it installed." >&2
        echo "" >&2
        return 0
    fi

    # Naming the recipe rather than the versions when the versions all
    # matched: claiming otherwise sends the reader looking for a version
    # difference which the report above does not show.
    what="is provisioned with other versions"
    if vm-box-key-recipe-only "$recorded" "$key"; then
        what="was not provisioned by this recipe"
    fi

    # A host we were given keeps what is installed on it however many
    # directories are deleted, so the way out differs.
    if vm-hw-mode; then
        error "$(vm-hw-address) $what.
Set provision=all to provision it again, or set e2e_vm_versions=ignore to run
the tests against the host as it is. Deleting the output directory will not
help: the host keeps what is on it."
    fi

    error "the VM in $vagrantdir $what.
Remove the output directory to provision a new VM, set provision=all to
reprovision this one in place, or set e2e_vm_versions=ignore to run the tests
against the VM as it is."
}

vm-mark-provisioning() {
    # Usage: vm-mark-provisioning VAGRANTDIR
    #
    # Note down that provisioning the VM of an output directory starts now.
    # vm-unmark-provisioning removes the note once the VM is up.
    local vagrantdir="$1"

    if ! date -Is > "$vagrantdir/$VM_PROVISIONING_FILE"; then
        echo "WARNING: failed to note down that provisioning the VM in" \
             "$vagrantdir started. A later run cannot tell whether it" \
             "finished." >&2
    fi
}

vm-unmark-provisioning() {
    # Usage: vm-unmark-provisioning VAGRANTDIR
    #
    # Remove the note of vm-mark-provisioning: the VM is up and provisioned.
    local vagrantdir="$1"

    rm -f "$vagrantdir/$VM_PROVISIONING_FILE"
}

vm-provisioning-runs() {
    # Usage: vm-provisioning-runs VAGRANTDIR VMNAME NO_PROVISION
    #
    # Return success if the playbook runs for the VM of an output directory.
    #
    #   VAGRANTDIR:   output directory of the VM.
    #   VMNAME:       name of the VM, which is also its vagrant machine name.
    #   NO_PROVISION: --no-provision to keep the provisioner out of vagrant
    #                 up, empty to leave it in.
    local vagrantdir="$1" vmname="$2" no_provision="$3"

    # E2E_NO_PROVISION goes with this, and it leaves the provisioner out of
    # the Vagrantfile, so nothing runs the playbook: neither vagrant up, nor
    # provision= below.
    if [ -n "$no_provision" ]; then
        return 1
    fi

    # provision= forces the playbook with vagrant up --provision, whatever
    # state the machine is in.
    if [ -n "${provision:-}" ]; then
        return 0
    fi

    # Otherwise the playbook only gets its chance from vagrant up, which
    # takes it once per machine: vagrant notes a machine it has provisioned
    # in action_provision, in the state directory of that machine, and skips
    # the provisioner for as long as that note is there.
    [ ! -f "$vagrantdir/.vagrant/machines/$vmname/qemu/action_provision" ]
}

vm-check-provisioning-finished() {
    # Usage: vm-check-provisioning-finished VAGRANTDIR
    #
    # Fail if an earlier run left the VM of an output directory in the middle
    # of provisioning. See VM_PROVISIONING_FILE for why running the tests
    # against such a VM is worse than not running them at all.
    #
    # A run which was asked to provision again only warns: provisioning is
    # the one thing which finishes what the earlier run started.
    local vagrantdir="$1" started

    if [ ! -f "$vagrantdir/$VM_PROVISIONING_FILE" ]; then
        return 0
    fi

    started="$(head -n 1 "$vagrantdir/$VM_PROVISIONING_FILE" 2>/dev/null)"

    if [ -n "${provision:-}" ]; then
        echo "WARNING: provisioning the VM in $vagrantdir started" \
             "${started:+at $started }and did not finish, but" \
             "provision=$provision, so it runs again." >&2
        return 0
    fi

    error "provisioning the VM in $vagrantdir started ${started:+at $started }and did not finish.
vagrant flags the machine as provisioned all the same, so the tests would run
against however much of the installation that run got done. Remove the output
directory to provision a new VM, or set provision=all to provision this one
again."
}

vm-box-cache-cleanup-requested() {
    # Usage: vm-box-cache-cleanup-requested
    #
    # Return success if e2e_vm_cache asks for removing the cached boxes.
    case "${e2e_vm_cache:-no}" in
        cleanup|nuke|drop)
            return 0
            ;;
    esac
    return 1
}

vm-cleanup-boxes() {
    # Usage: vm-cleanup-boxes
    #
    # Remove every cached box, printing each of them as it goes.
    #
    # This removes both halves of a cached box: the file in the box cache, and
    # the copy which vagrant unpacked into its own box directory when a VM was
    # created from it. Together they take a couple of gigabytes per box.
    local box name files=0 boxes=0 bytes=0

    for box in "$BOX_CACHE_DIR"/*.box "$BOX_CACHE_DIR"/*.box.tmp.*; do
        if [ ! -f "$box" ]; then
            continue
        fi
        echo "removing $box ($(du -h "$box" | cut -f1))"
        bytes=$(( bytes + $(stat -c %s "$box") ))
        if rm -f "$box"; then
            files=$(( files + 1 ))
        else
            echo "WARNING: failed to remove $box" >&2
        fi
    done

    while read -r name _; do
        case "$name" in
            "$BOX_NAME_PREFIX"/*)
                echo "removing vagrant box $name"
                if vagrant box remove --force "$name" > /dev/null 2>&1; then
                    boxes=$(( boxes + 1 ))
                else
                    echo "WARNING: failed to remove vagrant box $name" >&2
                fi
                ;;
        esac
    done < <(vagrant box list 2>/dev/null)

    if [ "$files" = 0 ] && [ "$boxes" = 0 ]; then
        echo "no cached boxes to remove"
    else
        echo "removed $files cached box file(s), $(( bytes / (1024 * 1024) )) MB" \
             "from $BOX_CACHE_DIR, and $boxes vagrant box(es)"
    fi
}

vm-cached-box-usable() {
    # Usage: vm-cached-box-usable BOXFILE
    #
    # Return success if BOXFILE exists and is not too old to be reused.
    local box="$1"

    if [ ! -f "$box" ]; then
        return 1
    fi
    if [ $(( $(stat -c %Y "$box") + BOX_CACHE_DECAY )) -lt $(date +%s) ]; then
        echo "cached box $box is more than $(( BOX_CACHE_DECAY / 86400 )) days" \
             "old, provisioning the VM from scratch..." >&2
        return 1
    fi
    return 0
}

vm-package-box() {
    # Usage: vm-package-box VAGRANTDIR BOXFILE
    #
    # Export the provisioned VM in VAGRANTDIR into BOXFILE.
    #
    # Note that packaging shuts the VM down, so the caller has to bring it back
    # up. Write to a temporary file first, so that a run which fails or is
    # interrupted halfway does not leave a truncated box behind for the next
    # one to use.
    local vagrantdir="$1" box="$2" tmp="$2.tmp.$$"

    if ! mkdir -p "$(dirname "$box")"; then
        echo "WARNING: cannot create box cache dir $(dirname "$box")" >&2
        return 1
    fi

    echo "packaging the provisioned VM into $box..."
    if ! ( cd "$vagrantdir" && vagrant package --output "$tmp" ); then
        rm -f "$tmp"
        echo "WARNING: failed to package the VM into a box" >&2
        return 1
    fi
    if ! mv "$tmp" "$box"; then
        rm -f "$tmp"
        echo "WARNING: failed to move the packaged box to $box" >&2
        return 1
    fi

    echo "packaged the provisioned VM into $box ($(du -h "$box" | cut -f1))"
    return 0
}

vm-setup() {
    local output_dir="$1"
    local vmname="$2"
    local distro="$3"
    local topology_dir="$4"
    local topology="$5"
    local playbook="$output_dir"
    local inventory="$playbook/inventory"
    local vagrantdir="$output_dir"
    local files="$nri_resource_policy_src/test/e2e/files"
    local qemu_dir="${qemu_dir:-/usr/share/qemu}"
    local efi_code efi_vars kind
    local box_name="$distro" box_file="" package_box="" use_cached_box=""
    local no_provision="" e2e_no_provision="" new_vm="" vm_key="" recorded=""

    # The key names the versions a VM has, and both the check below and the
    # record at the end of this function need it. Compute it here, before
    # anything expensive happens: it hashes the provisioning recipe, and a
    # recipe file which cannot be read has to be reported rather than
    # discovered once a VM has been built. It stays empty when the versions
    # are not resolved, which leaves the check and the record out.
    if [ -n "$k8s_release" ] && [ -n "$distro" ]; then
        # Outside the command substitution, which would swallow the failure.
        vm-check-provisioning-recipe
        # A host we were given carries its record itself, and answers for it
        # to every output directory which names the host. So the key names
        # the host and the runtime installed on it, not the label of a
        # directory: vm_name is one of several a host can be reached under,
        # and changing it leaves the node and the software on it untouched.
        if vm-hw-mode; then
            vm_key="$(vm-box-key "$VM_HOSTNAME-${k8scri:-containerd}")"
        else
            vm_key="$(vm-box-key "$vmname")"
        fi
    fi

    # What was asked for, before anything is written: an option combination
    # which is refused must not leave the directory claimed for a new host.
    #
    # Then which host the directory is about, before the checks below read
    # what is recorded in it: another host of the same name left the same
    # record.
    if vm-hw-mode; then
        vm-hw-check-cache-conflict
        vm-hw-check-kernel-conflict
        vm-hw-check-options
        mkdir -p "$vagrantdir"
        vm-hw-check-target "$vagrantdir"
    fi

    # Read once, for the version check below and for the provisioning
    # decision both: on a host we were given this costs an ssh round trip
    # which can fail, and an answer to one of the two and not the other
    # leaves them disagreeing about the same host.
    recorded="$(vm-recorded-box-key "$vagrantdir")"

    # A host we were given has no Vagrantfile, so its record is what tells a
    # first run from a later one.
    if vm-hw-mode; then
        [ -n "$recorded" ] || new_vm=1
    elif [ ! -f "$vagrantdir/Vagrantfile" ]; then
        new_vm=1
    fi

    if [ -z "$new_vm" ]; then
        # The tests run on the host this directory already has, so check that
        # it was provisioned, and provisioned with what this run resolved.
        # A host whose provisioning stopped halfway has no recorded versions
        # either, so report that first: it is the more specific of the two,
        # and it says what to do about it.
        vm-check-provisioning-finished "$vagrantdir"
        vm-check-recorded-box-key "$vagrantdir" "$vm_key" "$recorded"
    fi

    # A host we were given shares the version check above and nothing below
    # it: the rest of this function is about making a VM.
    if vm-hw-mode; then
        vm-setup-hw "$output_dir" "$vmname" "$vm_key" "$recorded"
        return
    fi

    # Reuse an already provisioned VM if we have one for this topology and for
    # the versions we are about to install. Otherwise provision as usual and
    # keep the result for the next run.
    #
    # This only concerns a VM which does not exist yet. An output directory
    # which already has a Vagrantfile keeps the VM and the box it was created
    # from, so start from a clean output directory to benefit from the cache.
    if [ -n "$new_vm" ] && vm-box-cache-enabled; then
        box_file="$BOX_CACHE_DIR/$(vm-box-key "$vmname").box"
        if [ "$e2e_vm_cache" != "refresh" ] && vm-cached-box-usable "$box_file"; then
            echo "using cached provisioned VM $box_file..."
            use_cached_box=1
            box_name="$(vm-box-name "$vmname")"
            distro_img="file://$box_file"
            # The box already has everything the playbook installs, and
            # kubeadm init cannot run a second time. Keep the provisioner out
            # of the Vagrantfile as well: --no-provision leaves the machine
            # flagged as not provisioned, so the next vagrant up, whether it
            # comes from the next test case or from make ssh, would run it.
            no_provision="--no-provision"
            e2e_no_provision=1
        else
            package_box=1
        fi
    elif grep -q "^IMAGE_NAME = \"$BOX_NAME_PREFIX/" "$vagrantdir/Vagrantfile" 2>/dev/null; then
        # The VM of this output directory was created from a packaged box, so it
        # is provisioned whatever this run was asked to do. Skip provisioning
        # here too: vagrant would otherwise run it either on a VM which is
        # already up, or on one which it is re-importing from that box.
        echo "the VM of this output directory comes from a packaged box," \
             "skipping provisioning..."
        use_cached_box=1
        no_provision="--no-provision"
        e2e_no_provision=1
    fi

    local distro_name=$(printf '%s\n' "$box_name" | sed -e 's/[\/&]/\\&/g')

    mkdir -p "$inventory"
    if [ ! -f "$inventory/vagrant.ini" ]; then
	sed "s/SERVER_NAME/$vmname/g" "$files/vagrant.ini.in" > "$inventory/vagrant.ini"
    fi

    VM_QEMU_CPUMEM=$(echo "$topology" | SEPARATED_OUTPUT_VARS=1 "$LIB_DIR/topology2qemuopts.py")
    if [ "$?" -ne  "0" ]; then
        error "error in topology"
    fi

    local MACHINE=$(echo $VM_QEMU_CPUMEM | sed 's/MACHINE:-machine \([^|]*\).*/\1/g')
    local CPU=$(echo $VM_QEMU_CPUMEM | sed 's/MACHINE:.*CPU:-cpu \([^|]*\).*/\1/g')
    local SMP=$(echo $VM_QEMU_CPUMEM | sed 's/MACHINE:.*CPU:.*SMP:-smp \([^|]*\).*/\1/g')
    local MEM=$(echo $VM_QEMU_CPUMEM | sed 's/MACHINE:.*CPU:.*SMP:.*MEM:-m \([^|]*\).*/\1/g')
    local EXTRA_ARGS=$(echo $VM_QEMU_CPUMEM | sed 's/MACHINE:.*CPU:.*SMP:.*MEM:.*EXTRA:\([^|]*\).*/\1/g')
    local EXTRA_ARGS+="${EXTRA_ARGS:+,} \"-monitor\", \"unix:monitor.sock,server,nowait\""
    # Give the VM two QMP sockets, because a QMP socket serves one client at
    # a time. qmp.sock is for clients that keep the connection open, such as
    # a CXL memory pool emulator that waits for device events. qmp-e2e.sock
    # is for vm-qmp, which connects for one command at a time. Qemu creates
    # the sockets in the output directory, its working directory.
    EXTRA_ARGS+=", \"-qmp\", \"unix:qmp.sock,server,nowait\", \"-qmp\", \"unix:qmp-e2e.sock,server,nowait\""

    # Give the VM an SMBIOS system UUID. It is a version 5 UUID of the VM
    # name, so the host knows it without asking the VM. The VM sees it in
    # /sys/class/dmi/id/product_uuid, and kubelet reports it as
    # node.status.nodeInfo.systemUUID, so tools on the host can map
    # Kubernetes nodes to qemu processes. The env file records it as
    # VM_UUID. cloud-init takes a UUID that starts with "ec2" as the mark of
    # an EC2 instance, so in that case the UUID is the hash of "<VM name>-1",
    # "<VM name>-2" and so on instead.
    local vm_uuid
    vm_uuid=$(python3 -c '
import sys, uuid
name, suffix = sys.argv[1], 0
vm_uuid = uuid.uuid5(uuid.NAMESPACE_DNS, name)
while str(vm_uuid).startswith("ec2"):
    suffix += 1
    vm_uuid = uuid.uuid5(uuid.NAMESPACE_DNS, "%s-%d" % (name, suffix))
print(vm_uuid)' "$vmname") || error "cannot create UUID for VM $vmname"
    EXTRA_ARGS+=", \"-uuid\", \"$vm_uuid\""

    # qemu_bin, if set when the VM is created, is the qemu that runs the VM,
    # for instance a development build. The env file records it, so every
    # later vagrant up uses the same qemu. A VM that has an env file already
    # ignores qemu_bin (see the warning below), so the check below skips it.
    if [ -n "$qemu_bin" ] && [ ! -f "$vagrantdir/env" ] &&
           { [[ "$qemu_bin" != /* ]] || [ ! -x "$qemu_bin" ]; }; then
        error "qemu_bin=$qemu_bin is not an absolute path of an executable"
    fi

    case $efi in
        "") ;;
        1) efi=/usr/share/OVMF;;
        /*) ;;
        *) error "invalid efi value: $efi, should be 1 or absolute path to OVMF";;
    esac

    if [ -n "$efi" ]; then
        if [ ! -f "$vagrantdir/OVMF_CODE.fd" -o ! -f "$vagrantdir/OVMF_VARS.fd" ]; then
            for kind in "" _4M; do
                if [ -e "$efi/OVMF_CODE${kind}.fd" -a -e "$efi/OVMF_VARS${kind}.fd" ]; then
                    efi_code="OVMF_CODE${kind}.fd"
                    efi_vars="OVMF_VARS${kind}.fd"
                    break
                fi
            done
            if [ -z "$efi_code" -o -z "$efi_vars" ]; then
                error "EFI requested but OVMF files not found in $efi"
            fi
            echo "copying OVMF files to $vagrantdir..."
            rm -f "$vagrantdir/OVMF_*.fd"
            cp "$efi/$efi_code" "$vagrantdir/OVMF_CODE.fd" || \
                error "cannot copy $efi/$efi_code"
            cp "$efi/$efi_vars" "$vagrantdir/OVMF_VARS.fd" || \
                error "cannot copy $efi/$efi_vars"
        fi

        EXTRA_ARGS+="${EXTRA_ARGS:+,} \"-drive\", \"file=$vagrantdir/OVMF_CODE.fd,format=raw,if=pflash\", \"-drive\", \"file=$vagrantdir/OVMF_VARS.fd,format=raw,if=pflash\""
    fi

    VM_MONITOR="(cd \"$output_dir\" && socat STDIO unix-connect:monitor.sock)"
    VM_QMP="$output_dir/qmp-e2e.sock"

    if [ "$vagrant_debug" == "1" ]; then
	echo "MACHINE: $MACHINE"
	echo "CPU: $CPU"
	echo "SMP: $SMP"
	echo "MEM: $MEM"
	echo "EXTRA: $EXTRA_ARGS"
        echo "image: ${distro_img:-vagrant default}"
    fi

    if [ -n "$distro_img" ]; then
        CUSTOM_IMAGE="config.vm.box_url = \"$distro_img\""
    else
        CUSTOM_IMAGE="# config.vm.box_url = vagrant default image"
    fi

    if [ ! -f "$vagrantdir/Vagrantfile" ]; then
	sed -e "s/SERVER_NAME/$vmname/g" \
	    -e "s/DISTRO/$distro_name/g" \
	    -e "s/QEMU_MACHINE/$MACHINE/" \
	    -e "s/QEMU_CPU/$CPU/" \
	    -e "s/QEMU_SMP/$SMP/" \
	    -e "s/QEMU_MEM/$MEM/" \
	    -e "s|QEMU_EXTRA_ARGS|$(vm-sed-escape "$EXTRA_ARGS")|" \
            -e "s:QEMU_DIR:$qemu_dir:" \
            -e "s|^.*config.vm.box_url.*$|$CUSTOM_IMAGE|g" \
	    "$files/Vagrantfile.in" > "$vagrantdir/Vagrantfile.erb"
    fi

    if [ ! -f "$vagrantdir/Makefile" ]; then
	sed -e "s/SERVER_NAME/$vmname/g" -e "s/DISTRO/$distro_name/g" "$files/Makefile.in" > "$vagrantdir/Makefile"
    fi

    vm-write-env-file "$vagrantdir" "$e2e_no_provision" "$vm_uuid"
    if [ -n "$qemu_bin" ] && ! grep -qx "QEMU_BIN=\"$qemu_bin\"" "$vagrantdir/env"; then
        echo "WARNING: ignoring qemu_bin=$qemu_bin, the VM exists already." \
             "Its qemu is QEMU_BIN in $vagrantdir/env." >&2
    fi

    # Record the VM network of the topology, if it has one, in the env file
    # and add it to NO_PROXY there.
    if [ -n "$vm_network" ]; then
        vm-vmnet-record "$vagrantdir" "$vm_network" ||
            error "cannot record VM network $vm_network in $vagrantdir/env"
    fi

    # Reads the env file, so it has to come after that file is written.
    vm-write-ansible-vars "$vagrantdir"

    # Note it down if the playbook is about to run, so that a run which stops
    # while it does leaves the VM behind marked as the half built one it is.
    # A run which installs nothing leaves the VM as complete as it found it,
    # and marking it would turn an interrupted boot into a VM reported as
    # half built.
    if vm-provisioning-runs "$vagrantdir" "$vmname" "$no_provision"; then
        vm-mark-provisioning "$vagrantdir"
    fi

    # Allow transparent huge pages for the qemu of the VM, whatever Ruby
    # does to its own process. An existing VM gets them when its qemu starts
    # next.
    vm-thp-patch-vagrantfile "$vagrantdir/Vagrantfile.erb" ||
        error "cannot enable transparent huge pages in $vagrantdir/Vagrantfile.erb"
    vm-thp-patch-vagrantfile "$vagrantdir/Vagrantfile" ||
        error "cannot enable transparent huge pages in $vagrantdir/Vagrantfile"

    # Add the NIC of the VM network of the topology, if it has one, to the
    # qemu arguments. An existing VM gets the NIC when its qemu starts next.
    if [ -n "$vm_network" ]; then
        vm-vmnet-patch-vagrantfile "$vagrantdir/Vagrantfile.erb" "$vagrantdir" ||
            error "cannot add the NIC of VM network $vm_network to $vagrantdir/Vagrantfile.erb"
        vm-vmnet-patch-vagrantfile "$vagrantdir/Vagrantfile" "$vagrantdir" ||
            error "cannot add the NIC of VM network $vm_network to $vagrantdir/Vagrantfile"
    fi

    (cd "$vagrantdir";
     export ANSIBLE_PIPELINING=True;
     # Make sure the vagrant plugins are installed
     make install || error "failed to check/install vagrant plugins"

     if [ ! -d .vagrant ]; then
	 vagrant init ${vagrant_debug:+--debug} --template Vagrantfile $box_name || \
             error "failed to vagrant init $box_name"
     fi

     # Create the directories of file-backed memory, such as CXL memory
     # shared with other VMs, because qemu creates the files but not their
     # directories. Do it on every start, before any vagrant up starts qemu,
     # because a tmpfs may have lost the directories after the VM creation.
     local mem_path
     while IFS= read -r mem_path; do
         mkdir -p "$(dirname "$mem_path")" ||
             error "cannot create directory for qemu memory backend file $mem_path"
     done < <(grep -o 'mem-path=[^,"]*' Vagrantfile | sed 's/^mem-path=//')

     # If you want to force provisioning of already provisioned vm,
     # then you can set provision=1 when calling e2e test script.
     # That leaves the cluster alone, so it stops at kubeadm init
     # unless provisioning failed before kubernetes was set up.
     # provision=all takes the cluster down first and rebuilds it.
     #
     # provision=all reaches the playbook through the Vagrantfile,
     # which is generated once, so a VM created before it existed
     # cannot be reprovisioned this way: kubeadm init fails as it
     # used to, and the way out is a clean output directory.
     if [ ! -z "$provision" ]; then
         if ! (export ANSIBLE_SSH_ARGS="$SSH_PERSIST_OPTS"
          vagrant up --provision --provider qemu ${vagrant_debug:+--debug} || \
              error "failed to provision VM"); then
             exit 1
         fi
     fi

     if ! (export ANSIBLE_SSH_ARGS="$SSH_PERSIST_OPTS"
           vagrant up $no_provision --provider qemu || error "failed to bring up VM"); then
         exit 1
     fi

     # Keep the freshly provisioned VM for the next run. Packaging shuts the
     # VM down, so bring it back up afterwards. Failing to package is not
     # fatal: the VM we have is fine, we just do not get to reuse it.
     if [ -n "$package_box" ]; then
         vm-package-box "$vagrantdir" "$box_file" || :
         if ! (export ANSIBLE_SSH_ARGS="$SSH_PERSIST_OPTS"
               vagrant up --no-provision --provider qemu || \
                   error "failed to bring the VM back up after packaging it"); then
             exit 1
         fi
     fi

     vagrant ssh-config > .ssh-config
     cat >> .ssh-config <<EOF
  ControlMaster auto
  ControlPersist 60
  ControlPath /tmp/ssh-%C
EOF

     # Add hostname alias to the ssh config so that we can ssh
     # with shorter hostname "node"
     sed -i 's/^Host /Host node /' .ssh-config
    ) || exit $?

    # The VM is up and provisioned, so the note about provisioning it goes.
    vm-unmark-provisioning "$vagrantdir"

    # The VM is up and provisioned, so record what went into it for the next
    # run to check. A VM which was already there keeps the record it has,
    # since overwriting it would hide a mismatch rather than report it, and
    # the exception is provision=all: that run rebuilt the cluster, so the
    # VM really does have what this one resolved.
    if [ -n "$new_vm" ] || [ "${provision:-}" = "all" ]; then
        vm-record-box-key "$vagrantdir" "$vm_key"
    fi

    mkdir -p "$COMMAND_OUTPUT_DIR"
    rm -f "$COMMAND_OUTPUT_DIR"/0*

    # A VM which has just booted from a box, or which was brought back up after
    # being packaged, has a cluster which is still starting up. Wait for it
    # before letting the tests run. The waits need vm-command, so they cannot
    # happen before the ssh config above is in place.
    if [ -n "$use_cached_box" ] || [ -n "$package_box" ]; then
        wait-for-node-ready
        wait-for-cluster-recovery
        wait-for-dns-ready
    fi
}

vm-ansible-login-args() {
    # Usage: vm-ansible-login-args VM VAGRANTDIR
    #
    # Print how ansible-playbook is to log in, one argument per line: the
    # user, then the private key.
    local vm="$1" vagrantdir="$2"

    if vm-hw-mode; then
        printf '%s\n' "-u" "$(vm-hw-user)" "--private-key=$(vm-hw-key)"
        return 0
    fi

    # private_key may be under qemu/ or libvirt/ directory
    printf '%s\n' "-u" "vagrant" \
           "--private-key=$(echo "$vagrantdir/.vagrant/machines/${vm}"/*/private_key)"
}

# A VM network connects the VMs of the topologies that set vm_network (in
# vm_network.var.sh of the topology). Each VM gets a second virtio NIC on a
# root port of its own. A qemu socket netdev on a multicast group of the host
# loopback backs the NIC, so it needs no host privileges, allows any number
# of VMs and sends nothing out of the host. The VM keeps its slirp NIC for
# all other traffic. vm-setup adds the NIC to the qemu command line, and
# vm-vmnet-ensure (lib/k8s.bash) configures it in the VM.
VMNET_CIDR_PREFIX=10.76
VMNET_PREFIX_LEN=16

vm-vmnet-values() {
    # Usage: vm-vmnet-values VMDIR NETWORK
    #
    # Print the settings of the VM in output directory VMDIR on VM network
    # NETWORK as the env file lines VMNET_NAME, VMNET_MCAST, VMNET_MAC and
    # VMNET_IP. The function derives the values and has no configuration.
    # The multicast group and port come from the user, the e2e output root
    # (the parent of VMDIR) and NETWORK, so the VMs of two users or of two
    # checkouts never share a segment. Set vm_network_mcast=GROUP:PORT to
    # override the group and port. The MAC and the IP address (in
    # $VMNET_CIDR_PREFIX.0.0/$VMNET_PREFIX_LEN) come from VM_UUID in
    # VMDIR/env, so they depend on the VM name only.
    local vmdir="$1" network="$2" vm_uuid
    vm_uuid=$(sed -n 's/^VM_UUID=//p' "$vmdir/env" 2>/dev/null)
    [ -n "$vm_uuid" ] || {
        echo "vm-vmnet-values: no VM_UUID in $vmdir/env" >&2
        return 1
    }
    python3 - "$vmdir" "$network" "$vm_uuid" "${vm_network_mcast:-}" "$VMNET_CIDR_PREFIX" <<'EOF'
import hashlib, os, sys, uuid
vmdir, network, vm_uuid, mcast, prefix = sys.argv[1:6]
root = os.path.dirname(os.path.realpath(vmdir))
h = hashlib.sha256(("%d:%s:%s" % (os.getuid(), root, network)).encode()).digest()
if not mcast:
    mcast = "239.255.%d.%d:%d" % (h[0], h[1], 17600 + (h[2] * 256 + h[3]) % 2000)
b = uuid.UUID(vm_uuid).bytes
c, d = b[3], b[4]
if (c, d) == (0, 0):
    d = 1
elif (c, d) == (255, 255):
    d = 254
print("VMNET_NAME=%s" % network)
print("VMNET_MCAST=%s" % mcast)
print("VMNET_MAC=52:54:00:%02x:%02x:%02x" % (b[0], b[1], b[2]))
print("VMNET_IP=%s.%d.%d" % (prefix, c, d))
EOF
}

vm-vmnet-get() {
    # Usage: vm-vmnet-get VMDIR VAR
    #
    # Print VAR (VMNET_NAME, VMNET_MCAST, VMNET_MAC or VMNET_IP) from the
    # env file of the VM in VMDIR, or nothing if the file has no VAR.
    sed -n "s/^$2=//p" "$1/env" 2>/dev/null | tail -n 1
}

vm-vmnet-record() {
    # Usage: vm-vmnet-record VMDIR NETWORK
    #
    # Record the VM network settings of the VM in VMDIR in its env file,
    # unless the file has them, and add the network to NO_PROXY there. Fail
    # if the VM is in another VM network.
    local vmdir="$1" network="$2" old cidr="$VMNET_CIDR_PREFIX.0.0/$VMNET_PREFIX_LEN"
    old=$(vm-vmnet-get "$vmdir" VMNET_NAME)
    if [ -n "$old" ] && [ "$old" != "$network" ]; then
        echo "vm-vmnet-record: $(basename "$vmdir") is in VM network $old, not $network" >&2
        return 1
    fi
    if [ -z "$old" ]; then
        vm-vmnet-values "$vmdir" "$network" >> "$vmdir/env" || return 1
    fi
    if grep -q '^NO_PROXY="' "$vmdir/env" && ! grep -q "^NO_PROXY=\".*$cidr" "$vmdir/env"; then
        sed -i "s#^NO_PROXY=\"\([^\"]*\)\"#NO_PROXY=\"\1,$cidr\"#" "$vmdir/env" || return 1
    fi
}

vm-thp-patch-vagrantfile() {
    # Usage: vm-thp-patch-vagrantfile FILE
    #
    # Add Ruby code to FILE, a Vagrantfile or Vagrantfile.erb, that allows
    # transparent huge pages (THP) again in the vagrant process, and so in the
    # qemu that vagrant-qemu starts from it. Do nothing if FILE has the code
    # already. Fail and leave FILE as it was if FILE has no line to put the
    # code after, or if FILE is not valid Ruby with the code.
    local file="$1" patch="$1.thp-patch.rb" patched="$1.thp-patched"
    local anchor="ENV['VAGRANT_DEFAULT_PROVIDER'] = 'qemu'"
    [ -f "$file" ] || return 0
    grep -q 'PR_SET_THP_DISABLE' "$file" && return 0
    grep -qxF "$anchor" "$file" || {
        echo "vm-thp-patch-vagrantfile: no VAGRANT_DEFAULT_PROVIDER line in $file to put it after" >&2
        return 1
    }
    # When the host's THP mode is "always", Ruby calls
    # prctl(PR_SET_THP_DISABLE, 1) at its start. The process and its children
    # then get no huge pages (THP_enabled: 0 in /proc/PID/status), so the
    # guest RAM and any file-backed memory of a VM, including the backing
    # files of CXL memory devices, would have 4 KiB pages only. The patch goes
    # into the Vagrantfile of the VM, not into files/Vagrantfile.in, because
    # Vagrantfile.in belongs to the box recipe, and editing it would change
    # the box key without changing the box.
    cat > "$patch" <<'EOF'

# Ruby disables transparent huge pages (THP) for its own process when the
# host sets THP to "always". The qemu that vagrant-qemu starts from this
# process inherits that, so its guest RAM and file-backed memory would have
# 4 KiB pages only. Allow THP again before any qemu starts. The
# PR_SET_THP_DISABLE prctl clears the flag when called as (41, 0, 0, 0, 0).
begin
  require 'fiddle'
  prctl = Fiddle::Function.new(Fiddle.dlopen(nil)['prctl'],
                               [Fiddle::TYPE_INT] + [Fiddle::TYPE_LONG] * 4,
                               Fiddle::TYPE_INT)
  warn "prctl(PR_SET_THP_DISABLE, 0) failed, qemu runs without THP" unless prctl.call(41, 0, 0, 0, 0) == 0
rescue LoadError, StandardError => e
  warn "cannot allow THP for qemu: #{e.message}"
end
EOF
    # Write the patched text to a copy of FILE, and replace FILE with the copy
    # only after the copy is valid Ruby.
    cp -p "$file" "$patched" &&
        awk -v anchor="$anchor" -v patch="$patch" '{ print } $0 == anchor { while ((getline line < patch) > 0) print line; close(patch) }' "$file" > "$patched" || {
        rm -f "$patch" "$patched"
        return 1
    }
    rm -f "$patch"
    if command -v ruby >/dev/null && ! ruby -c "$patched" >/dev/null; then
        echo "vm-thp-patch-vagrantfile: $file is not valid Ruby after the patch" >&2
        rm -f "$patched"
        return 1
    fi
    mv "$patched" "$file" || return 1
    echo "vm-thp-patch-vagrantfile: $file allows transparent huge pages for qemu"
}

vm-vmnet-patch-vagrantfile() {
    # Usage: vm-vmnet-patch-vagrantfile FILE VMDIR
    #
    # Add the NIC of the VM network of the VM in VMDIR (VMNET_* in its env
    # file) to the qemu arguments in FILE, a Vagrantfile or Vagrantfile.erb,
    # unless FILE has the NIC. A running VM gets the NIC when its qemu starts
    # next. The NIC has a root port of its own, after the devices of the
    # topology, so it takes no CXL slot and moves no PCI address of another
    # device. Fail and leave FILE as it was if FILE has no line to put the
    # NIC before, or if FILE is not valid Ruby with the NIC.
    local file="$1" vmdir="$2" patched="$1.vmnet-patched" mcast mac line
    [ -f "$file" ] || return 0
    grep -q 'id=vmnet0' "$file" && return 0
    mcast=$(vm-vmnet-get "$vmdir" VMNET_MCAST)
    mac=$(vm-vmnet-get "$vmdir" VMNET_MAC)
    [ -n "$mcast" ] && [ -n "$mac" ] || {
        echo "vm-vmnet-patch-vagrantfile: no VMNET_MCAST/VMNET_MAC in $vmdir/env" >&2
        return 1
    }
    line="    qemu.extra_qemu_args += [\"-netdev\", \"socket,id=vmnet0,mcast=$mcast,localaddr=127.0.0.1\", \"-device\", \"pcie-root-port,id=rp_vmnet,bus=pcie.0,port=0xa,chassis=6\", \"-device\", \"virtio-net-pci,netdev=vmnet0,bus=rp_vmnet,mac=$mac\"] # VM network $(vm-vmnet-get "$vmdir" VMNET_NAME)"
    grep -q '^ *qemu\.disk_resize' "$file" || {
        echo "vm-vmnet-patch-vagrantfile: no qemu.disk_resize line in $file to put the NIC before" >&2
        return 1
    }
    # Write the patched text to a copy of FILE, and replace FILE with the copy
    # only after the copy is valid Ruby. A FILE left patched but invalid
    # would pass the id=vmnet0 check above on the next call.
    cp -p "$file" "$patched" &&
        sed "/^ *qemu\.disk_resize/i\\
$line" "$file" > "$patched" || {
        rm -f "$patched"
        return 1
    }
    if command -v ruby >/dev/null && ! ruby -c "$patched" >/dev/null; then
        echo "vm-vmnet-patch-vagrantfile: $file is not valid Ruby after the patch" >&2
        rm -f "$patched"
        return 1
    fi
    mv "$patched" "$file" || return 1
    echo "vm-vmnet-patch-vagrantfile: added the NIC of VM network $(vm-vmnet-get "$vmdir" VMNET_NAME) ($mac, $mcast) to $file"
}

vm-play() {
    local vm="$1"
    local playbook="$2"
    local vagrantdir="$3"
    local login_args=()

    mapfile -t login_args < <(vm-ansible-login-args "$vm" "$vagrantdir")

    (cd "$vagrantdir";
     export ANSIBLE_PIPELINING=True;
     # ansible synchronize does not respect --ssh-common-args,
     # therefore pass the same in the environment variable, too
     ANSIBLE_SSH_ARGS="-F $vagrantdir/.ssh-config" ansible-playbook "$playbook" \
	  -i "${vm}," "${login_args[@]}" \
	  --ssh-common-args "-F $vagrantdir/.ssh-config" \
	  --extra-vars "cri_runtime=${k8scri} nri_resource_policy_src=${nri_resource_policy_src} cache_dir=$CACHE_DIR kernel_getsource=$kernel_getsource kernel_config=$kernel_config"
    )
}

vm-nri-plugin-deploy() {
    local output_dir="$1"
    local vm_name="$2"
    local policy="$3"
    local vagrantdir="$output_dir"
    local playbook="$nri_resource_policy_src/test/e2e/playbook"

     # We do not setup NRI plugin during provisioning because provisioning is
     # only run once but we can execute the tests multiple times and we might
     # have to use newer version of nri plugin.
    vm-play "$vm_name" "$playbook/nri-${policy}-plugin-deploy.yaml" "$vagrantdir"
    if [ $? -ne 0 ]; then
        error "Cannot deploy $policy nri plugin"
    fi
}

vm-command() { # script API
    # Usage: vm-command COMMAND
    #
    # Execute COMMAND on virtual machine as root.
    # Returns the exit status of the execution.
    # Environment variable COMMAND_OUTPUT contains what COMMAND printed
    # in standard output and error.
    #
    # Examples:
    #   vm-command "kubectl get pods"
    #   vm-command "whoami | grep myuser" || command-error "user is not myuser"
    e2eish-mark-command "$1"
    command-start "vm" "$VM_PROMPT" "$1"
    if [ "$2" == "bg" ]; then
        ( $SSH "$VM_HOSTNAME" sudo bash -l <<<"$COMMAND" 2>&1 | command-handle-output ;
          command-end "${PIPESTATUS[0]}"
        ) &
        command-runs-in-bg
    else
        $SSH "$VM_HOSTNAME" sudo bash -l <<<"$COMMAND" 2>&1 | command-handle-output ;
        command-end "${PIPESTATUS[0]}"
    fi
    return "$COMMAND_STATUS"
}

vm-command-q() {
    $SSH "$VM_HOSTNAME" sudo bash -l <<<"$1"
}

vm-reboot() { # script API
    # Usage: vm-reboot
    #
    # Reboots the virtual machine and waits that the ssh server starts
    # responding again. The cluster is still recovering then: follow with
    # vm-post-reboot-runtime-check before using it.

    local _deadline=${deadline:-}
    local _vagrantdir=${1:-$OUTPUT_DIR}
    local _shutdown=0
    local _pid

    vm-hw-refuse-reboot "vm-reboot"

    if [ -z "$deadline" ]; then
        _deadline=$(( $(date +%s) + ${timeout:-60} ))
    fi

    vm-command "sync; echo 3 > /proc/sys/vm/drop_caches; shutdown -h 0"
    (
        cd "$_vagrantdir"
        while (( $(date +%s) < $_deadline )); do
            vagrant status 2>/dev/null | grep running || {
                echo "vm-reboot: qemu shutdown gracefully"
                _shutdown=1
                break
            }
            sleep 1
        done

        if [ $_shutdown = 0 ]; then
            vagrant halt
            sleep 5
            vagrant status 2>/dev/null | grep running || {
                echo "vm-reboot: qemu shutdown with vagrant halt"
                _shutdown=1
            }
        fi

        if [ $_shutdown = 0 ]; then
            vm-monitor "quit"
            sleep 3
            vagrant status 2>/dev/null | grep running || {
                echo "vm-reboot: qemu shutdown with vm-monitor quit"
                _shutdown=1
            }
        fi

        if [ $_shutdown = 0 ]; then
            for _pid in $(vm-qemu-pid "$_vagrantdir"); do
                kill $_pid || :
            done
            sleep 3
            vagrant status 2>/dev/null | grep running || {
                echo "vm-reboot: qemu shutdown with SIGTERM"
                _shutdown=1
            }
        fi

        if [ $_shutdown = 0 ]; then
            for _pid in $(vm-qemu-pid "$_vagrantdir"); do
                kill -9 $_pid || :
            done
            sleep 3
            vagrant status 2>/dev/null | grep running || {
                echo "vm-reboot: qemu shutdown with SIGKILL"
                _shutdown=1
            }
        fi

        if [ $_shutdown = 0 ]; then
            vagrant status 2>/dev/null | grep running && {
                error "vm-reboot: immortal qemu error, cannot reboot"
            }
        fi

        vagrant up --no-provision
    )
    deadline=$_deadline host-wait-vm-ssh-server $_vagrantdir
}

vm-qemu-pid() { # script API
    # Usage: vm-qemu-pid [VAGRANTDIR]
    #
    # Print the process id of the qemu of the VM in VAGRANTDIR, the output
    # directory. The default is $OUTPUT_DIR.
    #
    # The function finds the process by the path of the disk image of the VM,
    # which is in VAGRANTDIR, because the other parts of the qemu command
    # lines do not tell VMs apart. Every qemu has the same relative socket
    # paths and works in "/" after daemonizing, and the executable can have
    # any name, because qemu_bin is any path.
    local _dir
    _dir="$(realpath "${1:-$OUTPUT_DIR}")"
    # pgrep reads the pattern as a regular expression, so sed escapes the path.
    pgrep -f "file=$(sed -e 's/[][\\.*^$+?(){}|]/\\&/g' <<< "$_dir")/\\.vagrant/machines/" || true
}

vm-cpu-hotplug() { # script API
    # Usage: vm-cpu-hotplug SOCKETID COREID THREADID
    #
    # Hotplug currently unplugged CPU to VM.
    #
    # Examples:
    #   vm-cpu-hotplug 0 255 0
    local socketid=$1
    local coreid=$2
    local threadid=$3
    local deviceid="cpu-s$socketid-c$coreid-t$threadid"
    if [[ -z "$threadid" ]]; then
        error "missing one or more IDs: socket core thread"
        return 1
    fi
    vm-monitor "device_add driver=host-x86_64-cpu,id=${deviceid},socket-id=${socketid},core-id=${coreid},thread-id=${threadid}"
}

vm-cpu-hotremove() { # script API
    # Usage: vm-cpu-hotremove SOCKETID COREID THREADID
    #
    # Hotremove currently plugged CPU from VM.
    #
    # Examples:
    #   vm-cpu-hotremove 0 255 0
    local socketid=$1
    local coreid=$2
    local threadid=$3
    local deviceid="cpu-s$socketid-c$coreid-t$threadid"
    if [[ -z "$threadid" ]]; then
        error "missing one or more IDs: socket core thread"
        return 1
    fi
    vm-monitor "device_del ${deviceid}"
}

_vm_cxl_hotplug_count=""

vm-cxl-hw() { # script API
    # Usage: vm-cxl-hw
    #
    # List hotpluggable and removable cxl memory devices
    # See also: vm-cxl-hotplug, vm-cxl-hotremove
    local plugged plugged_id
    declare -A plugged
    for plugged_id in $(vm-monitor "info qtree -b" | awk -F\" '/dev: cxl-type3/{print $2}' | sed 's/\.hp.*//g'); do
        plugged[$plugged_id]=1
    done
    # A device backend is beram_* (memory-backend-ram) or befile_*
    # (memory-backend-file), as topology2qemuopts.py creates them.
    vm-monitor "info memdev" | awk '/ be(ram|file)_cxl_memdev/{print $3}' | while read be_id; do
        read dev bus sn <<< "$(sed -e 's/^be\(ram\|file\)_\(cxl_memdev[0-9]\+\)__bus_\(.*\)__sn_\(.*\)$/\2 \3 \4/g' <<< "$be_id")"
        echo -n "$dev"
        [ "$show_bus" = 1 ] && echo -n " bus=$bus"
        [ "$show_sn" = 1 ] && echo -n " sn=$sn"
        [ "$show_be" = 1 ] && echo -n " volatile-memdev=$be_id"
        [ "${plugged[$dev]}" = 1 ] && echo -n " plugged"
        echo
    done
}

vm-cxl-hotplug() { # script API
    # Usage: vm-cxl-hotplug
    #
    # Hotplug CXL memory device.
    #
    # Example: vm-cxl-hotplug cxl_memdev1
    local memmatch memline devadd
    memmatch=$1
    if [ -z "$memmatch" ]; then
        error "missing CXL_MEMDEV"
        return 1
    fi
    memline="$(show_bus=1 show_sn=1 show_be=1 vm-cxl-hw | grep "${memmatch}__bus")"
    if [ -z "$memline" ]; then
        error "no cxl memory devices matching '$memmatch'"
        return 1
    fi
    while read dev bus sn be dontcare; do
        # Qemu does not allow hotplugging a device with same ID twice,
        # even if it would be deleted. Workaround by adding a hotplug
        # counter as device ID suffix
        _vm_cxl_hotplug_count=$(( _vm_cxl_hotplug_count + 1 ))
        dev=${dev}.hp${_vm_cxl_hotplug_count}
        vm-monitor "device_add cxl-type3,$bus,$be,id=$dev,$sn"
    done <<< "$memline"
}

vm-cxl-hotremove() { # script API
    # Usage: vm-cxl-remove
    #
    # Hotremove CXL memory device.
    #
    # Example: vm-cxl-remove cxl_memdev1
    local memmatch memline devadd
    memmatch=$1
    if [ -z "$memmatch" ]; then
        error "missing CXL_MEMDEV"
        return 1
    fi
    memline="$(vm-monitor "info qtree -b" | awk -F\" '/dev: cxl-type3/{print $2}' | grep "$memmatch")"
    echo "$memline" | while read dev dontcare; do
        vm-monitor "device_del $dev"
    done
}

vm-mem-hotplug() { # script API
    # Usage: vm-mem-hotplug MEMORY
    #
    # Hotplug currently unplugged MEMORY to VM.
    # Find unplugged memory with "vm-mem-hw | grep unplugged".
    #
    # Examples:
    #   vm-mem-hotplug mem2
    local memmatch memline memid memdimm memnode memdriver
    memmatch=$1
    if [ -z "$memmatch" ]; then
        error "missing MEMORY"
        return 1
    fi
    memline="$(vm-mem-hw | grep unplugged | grep "$memmatch")"
    if [ -z "$memline" ]; then
        error "unplugged memory matching '$memmatch' not found"
        return 1
    fi
    memid="$(awk '{print $1}' <<<"$memline")"
    memid=${memid#mem}
    memid=${memid%[: ]*}
    memdimm="$(awk '{print $2}' <<<"$memline")"
    memnode="$(awk '{print $4}' <<<"$memline")"
    memnode=${memnode#node}
    if [ "$memdimm" == "nvdimm" ]; then
        memdriver="nvdimm"
    else
        memdriver="pc-dimm"
    fi
    vm-monitor "device_add ${memdriver},id=${memdimm}${memid},memdev=mem${memdimm}_${memid}_node_${memnode},node=${memnode}"
}

vm-mem-hotremove() { # script API
    # Usage: vm-mem-hotremove MEMORY
    #
    # Hotremove currently plugged MEMORY from VM.
    # Find plugged memory with "vm-mem-hw | grep ' plugged'".
    #
    # Examples:
    #   vm-mem-hotremove mem2
    local memmatch memline memid memdimm memnode memdriver
    memmatch=$1
    if [ -z "$memmatch" ]; then
        error "missing MEMORY"
        return 1
    fi
    memline="$(vm-mem-hw | grep \ plugged | grep "$memmatch")"
    if [ -z "$memline" ]; then
        error "plugged memory matching '$memmatch' not found"
        return 1
    fi
    memid="$(awk '{print $1}' <<<"$memline")"
    memid=${memid#mem}
    memid=${memid%[: ]*}
    memdimm="$(awk '{print $2}' <<<"$memline")"
    vm-monitor "device_del ${memdimm}${memid}"
}

vm-mem-hw() { # script API
    # Usage: vm-mem-hw
    #
    # List VM memory hardware with current status.
    # See also: vm-mem-hotplug, vm-mem-hotremove
    vm-monitor "$(
        echo info memdev
        echo info memory-devices
    )" | awk '
      /memdev: /{
          split($2,a,"_");
          state[a[2]]="plugged  ";
      }
      /memory backend: membuiltin/{
          split($3,a,"_"); backend=1;
          type[a[2]]="ram    "; state[a[2]]="builtin  "; node[a[2]]=a[4];
      }
      /memory backend: memnvbuiltin/{
          split($3,a,"_"); backend=1;
          type[a[2]]="nvram  "; state[a[2]]="builtin  "; node[a[2]]=a[4];
      }
      /memory backend: memnvdimm/{
          split($3,a,"_"); backend=1;
          type[a[2]]="nvdimm "; state[a[2]]="unplugged"; node[a[2]]=a[4];
      }
      /memory backend: memdimm/{
          split($3,a,"_"); backend=1;
          type[a[2]]="dimm   "; state[a[2]]="unplugged"; node[a[2]]=a[4];
      }
      /size: /{sz=$2/1024/1024; if (backend==1) {size[a[2]]=sz;backend=0;}}
      END{
          for (m in node) print "mem"m": "type[m]" "state[m]" node"node[m]" size="size[m]"M";
      }'
}

vm-monitor() { # script API
    # Usage: vm-monitor COMMAND
    #
    # Execute COMMAND on Qemu monitor.
    #
    # Example: VM monitor help:
    #  vm-monitor "help" | less
    #
    # Example: print memdev objects and plugged in memory devices:
    #  vm-monitor "info memdev"
    #  vm-monitor "info memory-devices"
    #
    # Example: hot plug a NVDIMM to NUMA node 1 when launched with topology
    # topology='[{"cores":2,"mem":"2G"},{"nvmem":"4G","dimm":"unplugged"}]':
    #   vm-monitor "device_add pc-dimm,id=nvdimm0,memdev=nvmem0,node=1"
    [ -n "$VM_MONITOR" ] ||
        error "VM is not running"
    eval "$VM_MONITOR" <<<"$1" | sed 's/\r//g'
    if [ "${PIPESTATUS[0]}" != "0" ]; then
        error "sending command to Qemu monitor failed"
    fi
    echo ""
}

vm-qmp() { # script API
    # Usage: vm-qmp COMMAND [ARGUMENTS_JSON]
    #        vm-qmp QMP_REQUEST_JSON
    #
    # Execute COMMAND on the Qemu Machine Protocol (QMP) monitor and print
    # the response, {"return": ...} or {"error": ...}, as one line of JSON.
    # Return a non-zero exit status if the response is an error. Fail the
    # test if no response arrives in ${qmp_timeout:-30} seconds. Events that
    # qemu sends before the response are not printed.
    #
    # vm-qmp has its own QMP socket, so it works while another QMP client is
    # connected to qmp.sock in the output directory.
    #
    # Examples:
    #   vm-qmp query-version
    #   vm-qmp qom-list '{"path": "/machine/peripheral"}'
    #   vm-qmp '{"execute": "query-memdev"}'
    local rv
    [ -n "$VM_QMP" ] ||
        error "VM is not running"
    [ -S "$VM_QMP" ] ||
        error "QMP socket $VM_QMP not found, VM created without it?"
    python3 - "$VM_QMP" "$1" "$2" "${qmp_timeout:-30}" <<'EOF'
import json, os, socket, sys, time

sock_path, command, arguments, timeout = sys.argv[1:5]
if command.lstrip().startswith("{"):
    request = json.loads(command)
else:
    request = {"execute": command}
    if arguments:
        request["arguments"] = json.loads(arguments)

try:
    # One deadline covers the whole exchange, because a socket timeout
    # limits only the wait for the next message, and every event that qemu
    # sends would start that wait again.
    deadline = time.monotonic() + float(timeout)
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(float(timeout))
    # Connect by the file name from the socket's directory, because the
    # absolute path of a socket in an output directory may be too long for
    # connect().
    os.chdir(os.path.dirname(sock_path))
    s.connect(os.path.basename(sock_path))
    f = s.makefile("rwb")

    def send(msg):
        f.write(json.dumps(msg).encode() + b"\n")
        f.flush()

    def receive():
        """Return the next greeting or response and skip events."""
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("no response in %s seconds" % timeout)
            s.settimeout(remaining)
            line = f.readline()
            if not line:
                raise EOFError("connection closed by qemu")
            msg = json.loads(line)
            if "QMP" in msg or "return" in msg or "error" in msg:
                return msg

    receive()
    send({"execute": "qmp_capabilities"})
    receive()
    send(request)
    response = receive()
except Exception as e:
    print("vm-qmp: %s: %s" % (sock_path, e), file=sys.stderr)
    sys.exit(2)
print(json.dumps(response))
sys.exit(1 if "error" in response else 0)
EOF
    rv=$?
    if [ "$rv" = "2" ]; then
        error "sending command to Qemu QMP monitor failed"
    fi
    return $rv
}

vm-run-until() { # script API
    # Usage: vm-run-until [--timeout TIMEOUT] CMD
    #
    # Keep running CMD (string) until it exits successfully.
    # The default TIMEOUT is 30 seconds.
    local cmd timeout invalid
    timeout=30
    while [ "${1#-}" != "$1" ] && [ -n "$1" ]; do
        case "$1" in
            --timeout)
                timeout="$2"
                shift; shift
                ;;
            *)
                invalid="${invalid}${invalid:+,}\"$1\""
                shift
                ;;
        esac
    done
    if [ -n "$invalid" ]; then
        error "invalid options: $invalid"
        return 1
    fi
    cmd="$1"
    if ! vm-command-q "retry=$timeout; until $cmd; do retry=\$(( \$retry - 1 )); [ \"\$retry\" == \"0\" ] && exit 1; sleep 1; done"; then
        error "waiting for command \"$cmd\" to exit successfully timed out after $timeout s"
    fi
}

vm-wait-process() { # script API
    # Usage: vm-wait-process [--timeout TIMEOUT] [--pidfile PIDFILE] PROCESS
    #
    # Wait for a PROCESS (string) to appear in process list (pidof output).
    # If pidfile parameter is given, we also check that the process has that file open.
    # The default TIMEOUT is 30 seconds.
    local process timeout pidfile invalid
    timeout=30
    while [ "${1#-}" != "$1" ] && [ -n "$1" ]; do
        case "$1" in
            --timeout)
                timeout="$2"
                shift 2
                ;;
            --pidfile)
                pidfile="$2"
                shift 2
                ;;
            *)
                invalid="${invalid}${invalid:+,}\"$1\""
                shift
                ;;
        esac
    done
    if [ -n "$invalid" ]; then
        error "invalid options: $invalid"
        return 1
    fi
    process="$1"
    vm-run-until --timeout "$timeout" "pidof \"$process\" > /dev/null" || error "timeout while waiting $process"

    # As we first wait for the process, and then wait for the pidfile (if enabled)
    # we might wait longer than expected. Accept that anomaly atm.
    if [ ! -z "$pidfile" ]; then
	vm-run-until --timeout $timeout "[ ! -z \"\$(fuser $pidfile 2>/dev/null)\" ]" || error "timeout while waiting $pidfile"
	vm-run-until --timeout $timeout "[ \$(fuser $pidfile 2>/dev/null) -eq \$(pidof $process) ]" || error "timeout while waiting $process and $pidfile"
    fi
}

vm-wait-pod-regexp() {
    # Usage: [VAR=VALUE] vm-wait-pod-regexp <pod-name-with-regexp>
    #
    # Wait until pod (found using regexp) is created and ready.
    #
    # Parameters:
    #   pod-name-with-regexp: pod name, for example "nri-resource-policy-"
    #   would find the first pod that contains "nri-resource-policy-" string.
    #
    # Optional parameters (VAR=VALUE):
    #   namespace: namespace to which instances are checked
    #   wait: condition to be waited for (see kubectl wait --for=condition=).
    #         If empty (""), skip waiting. The default is wait="Ready".
    #   wait_t: wait timeout in seconds. The default is wait_t=240.
    local namespace_args
    local wait=${wait-Ready}
    local wait_t=${wait_t-240}

    if [ -n "${namespace:-}" ]; then
        namespace_args="-n $namespace"
    else
        namespace_args=""
    fi

    pod_regexp="$1"

    # Rudimentary wait as "kubectl wait" will timeout immediately if pod is not yet there.
    vm-run-until --timeout "$wait_t" "kubectl get pods $namespace_args | grep -q $pod_regexp" || error "timeout while waiting $pod_regexp"

    # Print a single pod and never a terminating one.
    local POD="$(vm-command-q "kubectl get pods $namespace_args | \
        awk '/${pod_regexp}/ && \$3 != \"Terminating\" { print \$1; exit }'")"
    if [ -z "$POD" ]; then
        command-error "Pod $pod_regexp not found"
    fi

    #vm-command "kubectl wait --timeout=${wait_t}s --for=condition=${wait} $namespace_args pod/$POD" >/dev/null 2>&1 ||
    #    command-error "waiting for ${POD} to become ready timed out"
    vm-command "kubectl wait --timeout=${wait_t}s --for=condition=${wait} $namespace_args pod/$POD" >/dev/null 2>&1
    ret=$?

    echo "$POD"

    return $ret
}

vm-put-file() { # script API
    # Usage: vm-put-file [--cleanup] [--append] SRC-HOST-FILE DST-VM-FILE
    #
    # Copy SRC-HOST-FILE to DST-VM-FILE on the VM, removing
    # SRC-HOST-FILE if called with the --cleanup flag, and
    # appending instead of copying if the --append flag is
    # specified.
    #
    # Example:
    #   src=$(mktemp) && \
    #       echo 'Ahoy, Matey...' > $src && \
    #       vm-put-file --cleanup $src /etc/motd
    local cleanup append invalid
    while [ "${1#-}" != "$1" ] && [ -n "$1" ]; do
        case "$1" in
            --cleanup)
                cleanup=1
                shift
                ;;
            --append)
                append=1
                shift
                ;;
            *)
                invalid="${invalid}${invalid:+,}\"$1\""
                shift
                ;;
        esac
    done
    if [ -n "$cleanup" ] && [ -n "$1" ]; then
        # shellcheck disable=SC2064
        trap "rm -f \"$1\"" RETURN EXIT
    fi
    if [ -n "$invalid" ]; then
        error "invalid options: $invalid"
        return 1
    fi
    [ "$(dirname "$2")" == "." ] || vm-command-q "[ -d \"$(dirname "$2")\" ]" || vm-command "mkdir -p \"$(dirname "$2")\"" ||
        command-error "cannot create vm-put-file destination directory to VM"
    host-command "$SCP \"$1\" ${VM_HOSTNAME}:\"vm-put-file.${1##*/}\"" ||
        command-error "failed to copy file to VM"
    if [ -z "$append" ]; then
        vm-command "mv \"vm-put-file.${1##*/}\" \"$2\"" ||
            command-error "failed to rename file"
    else
        vm-command "touch \"$2\" && cat \"vm-put-file.${1##*/}\" >> \"$2\" && rm -f \"vm-put-file.${1##*/}\"" ||
            command-error "failed to append file"
    fi
}

vm-nri-resource-policy-pod-name() {
    echo "$(namespace=kube-system wait_t=5 vm-wait-pod-regexp nri-resource-policy-)"
}

port_forward_log_file=/tmp/nri-resource-policy-port-forward

vm-port-forward-enable() {
    local pod_name=$(vm-nri-resource-policy-pod-name)

    vm-port-forward-disable

    vm-command "kubectl port-forward $pod_name 8891:8891 -n kube-system > $port_forward_log_file 2>&1 &"
}

vm-port-forward-disable() {
    vm-command "fuser --kill $port_forward_log_file 2>/dev/null || :"
}

# Collect the logs of the object kubectl logs ARGS names into $log_file,
# nri-resource-policy.output.txt by default. Truncate the file first, or keep
# what it has with --append.
vm-start-log-collection() {
    local log_file="${log_file:-nri-resource-policy.output.txt}"
    local redirect=">"

    if [ "$1" == "--append" ]; then
        redirect=">>"
        shift
    fi

    local log_args="$*"

    log_file="$log_file" vm-stop-log-collection
    vm-command "kubectl logs -f $log_args $redirect$log_file 2>&1 &"
}

vm-stop-log-collection() {
    local log_file="${log_file:-nri-resource-policy.output.txt}"
    vm-command "fuser --kill $log_file 2>/dev/null || :"
}

# We can collect coverage data from the instrumented plugins during e2e
# tests. The data is dumped by the go runtime during graceful exit, and
# the plugins can also serve it over HTTP. Set up here the dump directory
# for the runtime, the URL and command the tests can use to pull data
# over HTTP and the subdirectory for coverage reports. We keep reports
# in their own directory, separate from other coverage data.

vm_coverage_dir=/var/lib/nri-resource-policy/coverage
vm_coverage_url=http://localhost:8891/coverage
vm_coverage_curl="curl --silent --show-error --fail --noproxy localhost"
vm_coverage_report_dir=coverage-report

# Print GOCOVERDIR we should launch plugins with.
vm-coverage-gocoverdir() {
    echo "$vm_coverage_dir"
}

# Return success if earlier coverage data should be discarded before running
# any tests. Refuse anything but 1 and 0, so that an unrecognized value cannot
# silently leave the data of earlier runs in the report.
vm-coverage-reset-requested() {
    case "${reset_coverage:-0}" in
        1)
            return 0
            ;;
        0)
            return 1
            ;;
    esac

    error "invalid reset_coverage=\"$reset_coverage\", expected 1 or 0"
}

# Discard all coverage data and the report collected under the given
# directory if coverage reset was requested.
vm-coverage-discard-collected() {
    local dir="$1"

    vm-coverage-reset-requested || return 0

    case "$dir" in
        ""|/)
            echo "WARNING: refusing to discard coverage data under \"$dir\""
            return 0
            ;;
    esac
    [ -d "$dir" ] || return 0

    echo "Discarding all coverage data collected earlier under $dir..."

    find "$dir" -type f \( -path '*/coverage/covmeta.*' \
                           -o -path '*/coverage/covcounters.*' \) -delete
    rm -rf "$dir/$vm_coverage_report_dir"
}

# Discard the coverage data an earlier test left on the VM.
vm-coverage-reset() {
    vm-command-q "rm -rf $vm_coverage_dir && mkdir -p $vm_coverage_dir" ||
        echo "WARNING: failed to reset coverage directory $vm_coverage_dir"
}

# Prepare for collecting the coverage data of a plugin about to be launched.
vm-coverage-prepare() {
    vm-command-q "mkdir -p $vm_coverage_dir" ||
        echo "WARNING: failed to create coverage directory $vm_coverage_dir"
}

# Dump the coverage data of the running plugin on the VM.
vm-coverage-snapshot() {
    local id

    id=$(vm-command-q "$vm_coverage_curl $vm_coverage_url/id")
    if [ -z "$id" ]; then
        # uninstrumented build, test APIs off, or a terminated plugin
        echo "no coverage data to dump from the plugin"
        return 0
    fi

    vm-command-q "cd $vm_coverage_dir && \
        $vm_coverage_curl -o covmeta.$id $vm_coverage_url/meta && \
        $vm_coverage_curl -o covcounters.$id.1.\$(date +%s%N) $vm_coverage_url/counters" \
        >/dev/null ||
        echo "WARNING: failed to dump coverage data of the plugin"
}

# Copy the coverage data collected on the VM to the host.
vm-coverage-collect() {
    local dir="$1"

    if ! vm-command-q "ls $vm_coverage_dir/covmeta.* >/dev/null 2>&1"; then
        echo "no coverage data collected on the VM"
        return 0
    fi

    # Start from scratch, so that we don't mix in the data of an earlier
    # run of this test, potentially with a different build of the plugin.
    rm -rf "$dir"
    if ! mkdir -p "$dir"; then
        echo "WARNING: failed to create coverage directory $dir"
        return 0
    fi

    host-command "$SCP $VM_HOSTNAME:$vm_coverage_dir/'cov*' \"$dir/\"" ||
        echo "WARNING: copying coverage data from the VM failed"
}

vm-seconds-now() {
    vm-command-q "date +%s"
}

vm-seconds-since() {
    echo $(( $(vm-seconds-now) - $1 + 1 ))
}

vm-pull-journal() {
    local _service="${service:+-u} ${service:-} "
    local _since="${since:+--since }${since:-}"

    vm-command-q "journalctl $_service $_since" || \
        command-error "failed to pull journal logs (service: ${service:-all}, since: ${since:--}"
}

fedora-set-kernel-cmdline() {
    local e2e_defaults="$*"
    vm-command "mkdir -p /etc/default; touch /etc/default/grub; sed -i '/e2e:fedora-set-kernel-cmdline/d' /etc/default/grub"
    vm-command "echo 'GRUB_CMDLINE_LINUX_DEFAULT=\"\${GRUB_CMDLINE_LINUX_DEFAULT} ${e2e_defaults}\" # by e2e:fedora-set-kernel-cmdline' >> /etc/default/grub" || {
        command-error "writing new command line parameters failed"
    }
    vm-command "grub2-mkconfig -o /boot/grub2/grub.cfg" || {
        command-error "updating grub failed"
    }
}

ubuntu-set-kernel-cmdline() {
    local e2e_defaults="$*"
    vm-command "echo 'GRUB_CMDLINE_LINUX_DEFAULT=\"\${GRUB_CMDLINE_LINUX_DEFAULT} ${e2e_defaults}\"' > /etc/default/grub.d/60-e2e-defaults.cfg" || {
        command-error "writing new command line parameters failed"
    }
    vm-command "update-grub" || {
        command-error "updating grub failed"
    }
}

vm-set-kernel-cmdline() {
    if [[ "$distro" == *fedora* ]]; then
        fedora-set-kernel-cmdline "$*"
    else
        ubuntu-set-kernel-cmdline "$*"
    fi
}

vm-cpus-enabled() { # script API
    # Usage: vm-cpus-enabled CPU...
    #
    # Return success if all the given CPUs are enabled in the VM, that is,
    # they are either present from the start or have been hot-plugged.
    #
    # Example:
    #   vm-cpus-enabled 511 1535 || vm-cpu-hotplug ...
    local enabled cpu
    vm-command "cat /sys/devices/system/cpu/enabled"
    enabled=$(expand-cpulist "$(tr -d '[:space:]' <<< "$COMMAND_OUTPUT")")
    for cpu in "$@"; do
        [[ " $enabled " == *" $cpu "* ]] || return 1
    done
    return 0
}

vm-wait-cpus() { # script API
    # Usage: vm-wait-cpus CPU...
    #
    # Wait until the kernel of the VM has exposed all the given CPUs in sysfs.
    # Use this after hot-plugging CPUs.
    local cpu test=""
    for cpu in "$@"; do
        test="${test}${test:+ && }[ -d /sys/devices/system/cpu/cpu$cpu ]"
    done
    vm-run-until "$test"
}

vm-online-all-cpus() { # script API
    # Usage: vm-online-all-cpus
    #
    # Bring every offline CPU of the VM online. Print the resulting state of
    # each CPU. Never fails: a CPU which cannot be onlined is reported but
    # tolerated, as not all of them can be.
    vm-command 'for cpuX in /sys/devices/system/cpu/cpu[1-9]*; do
            echo onlining $cpuX
            ( echo 1 > $cpuX/online && echo Successful: write 1 to $cpuX/online ) || echo Failed: write 1 to $cpuX/online
        done
       grep . /sys/devices/system/cpu/cpu[1-9]*/online'
}

vm-restart-kubelet() { # script API
    # Usage: vm-restart-kubelet
    #
    # Restart kubelet and wait until the node is ready again.
    vm-command "systemctl restart kubelet"
    wait-for-node-ready
}

vm-set-kernel-cmdline-reboot() { # script API
    # Usage: [timeout=SECS] vm-set-kernel-cmdline-reboot [CMDLINE]
    #
    # Set the kernel command line parameters of the VM to CMDLINE, none by
    # default, reboot the VM, and wait until the cluster has recovered, see
    # wait-for-cluster-recovery. Verify that CMDLINE took effect, and fail the
    # test if it did not.
    #
    # timeout is the time to wait for the VM to reboot, 600 seconds by default.
    local cmdline="$1"

    # Before vm-set-kernel-cmdline, not only before the reboot: a host we
    # were given would otherwise keep a boot configuration of ours which only
    # takes effect the next time somebody else reboots it.
    vm-hw-refuse-reboot "setting the kernel command line"

    vm-set-kernel-cmdline "$cmdline"
    timeout=${timeout:-600} vm-reboot
    if [ -n "$cmdline" ]; then
        vm-command "grep -q -- '$cmdline' /proc/cmdline" ||
            error "failed to set kernel command line parameters \"$cmdline\""
    fi
    e2eish-mark machine cmdline="$cmdline"
    vm-restart-kubelet
    timeout=$CLUSTER_READY_TIMEOUT wait-for-cluster-recovery
}

vm-kernel-pkgs-install() { # script API
    # Usage: vm-kernel-pkgs-install
    #
    # Install custom kernel packages from a tar file.
    # Does nothing if requested packages are already installed.
    #
    # Environment variables:
    #   file       contains the name of the tarball on vm.
    #              The default is ~/kernel-pkgs.tar.
    #
    # Saves previous default to ~/.vm-kernel-pkgs.default-kernel.
    # That kernel can be restored with vm-kernel-pkgs-uninstall.
    local file="${file:-kernel-pkgs.tar}"
    local feat="vm-kernel-pkgs"

    # Before the packages are installed and the default kernel repointed,
    # both of which outlive the run on a host we were given.
    vm-hw-refuse-reboot "installing a kernel"

    vm-command "tar tf $file" || \
        command-error "cannot list contents of kernel packages file $file"
    local to_be_installed="$COMMAND_OUTPUT"

    vm-command "cat .$feat.installed_packages 2>/dev/null || echo ''" || \
        command-error "cannot read previously installed kernel packages list"
    local already_installed="$COMMAND_OUTPUT"

    if [ "$to_be_installed" == "$already_installed" ]; then
        echo "vm-kernel-pkgs-install: kernel packages from $file already installed, skipping installation"
        return 0
    fi

    vm-command "[ -d $feat ] && rm -rf $feat; mkdir $feat; tar xvf $file -C $feat | tee .$feat.extracted_packages" ||
        command-error "cannot extract kernel packages from $file"

    if grep -q .rpm <<< "$to_be_installed"; then
        # Store current kernel / Fedora
        vm-command "grubby --default-kernel | tee .$feat.default-kernel" || \
            command-error "cannot save current default kernel"
        # Install new kernel packages / Fedora
        vm-command "rpm -Uvh --force $feat/*.rpm" || \
            command-error "cannot install kernel rpm packages from $file"
    elif grep -q .deb <<< "$to_be_installed"; then
        # Store current kernel / Ubuntu
        vm-command "uname -r | tee .$feat.default-kernel"
        # Install new kernel packages / Ubuntu
        vm-command "dpkg -i $feat/*.deb" || \
            command-error "cannot install kernel deb packages from $file"
        # In lack of grubby, set GRUB_DEFAULT in both "original" (for current) and "override" (for new kernel) configs.
        # They both boot the system with current kernel and new kernel, respectively.
        # When wish to change back from the new to the original kernel, it suffices to remove the "override" config
        # and update grub.
        vm-command "
            oldkernelversion=\$(uname -r)
            newkernelversion=\$(dpkg --contents $feat/linux-image-*.deb | awk -Fvmlinuz- /vmlinuz-/'{print \$2}')
            submenu=\$(grep -i submenu.*advanced /boot/grub/grub.cfg | awk -F\' '{print \$2}')
            oldmenuchoice=\$(grep \"menuentry.*\$oldkernelversion\" /boot/grub/grub.cfg | grep -v recovery | awk -F\' '{print \$2}')
            newmenuchoice=\$(grep \"menuentry.*\$newkernelversion\" /boot/grub/grub.cfg | grep -v recovery | awk -F\' '{print \$2}')
            echo 'Save original grub default'
            echo \"GRUB_DEFAULT='\$submenu>\$oldmenuchoice'\" | tee /etc/default/grub.d/e2e-00-original-default-kernel.cfg
            echo 'Override original grub default with:'
            echo \"GRUB_DEFAULT='\$submenu>\$newmenuchoice'\" | tee /etc/default/grub.d/e2e-01-override-default-kernel.cfg
            update-grub
            "
    else
        command-error "no kernel packages found in $file"
    fi
    vm-command "cat .$feat.extracted_packages >> .$feat.installed_packages && rm .$feat.extracted_packages" || \
        command-error "cannot save installed kernel packages list"

    echo "Booting to new kernel..."
    vm-reboot || \
        error "vm-kernel-pkgs-install: reboot failed after installing new kernel packages"

    vm-command "uname -a"
}

vm-kernel-pkgs-uninstall() { # script API
    # Usage: vm-kernel-pkgs-uninstall
    #
    # Boot to previous kernel before vm-kernel-pkgs-install and
    # uninstall custom kernel packages installed with vm-kernel-pkgs-install.
    local feat="vm-kernel-pkgs"
    local default_kernel
    local installed_packages
    vm-command "cat .$feat.default-kernel" || {
        echo "vm-kernel-pkgs-uninstall: kernel-pkgs not installed"
        return 0
    }

    default_kernel="$COMMAND_OUTPUT"
    if [ -z "$default_kernel" ]; then
        command-error "cannot restore previous default kernel, file ~/.$feat.default-kernel is missing or empty"
    fi

    vm-command "cat .$feat.installed_packages" || \
        command-error "cannot find installed kernel packages list file ~/.$feat.installed_packages"
    installed_packages="$COMMAND_OUTPUT"
    if [ -z "$installed_packages" ]; then
        command-error "cannot uninstall kernel packages, file ~/.$feat.installed_packages is missing or empty"
    fi

    # Modify grub to select previous kernel on next boot
    if grep -q rpm <<< "$installed_packages"; then
        vm-command "grubby --set-default=\"$default_kernel\"" || \
            command-error "cannot restore previous default kernel to $default_kernel"
    else
        vm-command "rm -f /etc/default/grub.d/e2e-01-override-default-kernel.cfg; update-grub"
    fi

    echo "Booting to previous kernel: $default_kernel."
    vm-reboot

    # Uninstall previously installed custom kernel packages.
    if grep -q rpm <<< "$installed_packages"; then
        vm-command "sed 's/.rpm//g' < .$feat.installed_packages | xargs rpm -e --nodeps" || \
            command-error "failed to uninstall packages: $installed_packages"
    elif grep -q deb <<< "$installed_packages"; then
        vm-command "xargs -a .$feat.installed_packages dpkg -r" || \
            command-error "failed to uninstall packages: $installed_packages"
        vm-command "rm -f /etc/default/grub.d/e2e-00-original-default-kernel.cfg; update-grub"
    else
        command-error "no kernel packages found in ~/.$feat.installed_packages"
    fi
    vm-command "rm -f .$feat.installed_packages .$feat.default-kernel" || \
        command-error "cannot remove ~/.$feat.installed_packages and ~/.$feat.default-kernel files"

    vm-command "uname -a"
}

vm-post-reboot-runtime-check() { # script API
    # Usage: [timeout=SECS] vm-post-reboot-runtime-check [image_type]
    #
    # Wait until the cluster has recovered from a reboot, as
    # wait-for-cluster-recovery does. Meanwhile, and once after it, check
    # whether the reboot rendered some runtime image blobs unreadable and
    # try to fix it. If it did, optionally also reimport and tag a local
    # image from a tarball for the given (balloons or topology-aware) image
    # type.
    #
    # The blob problem is known to be triggerable when the underlying fs
    # is BTRFS and the old or new running kernel was from Torvalds tree
    # ('vanilla' in provisioning). The exact reasons are unknown.

    local image_type=$1
    local blobs_fixed=""

    wait-for-cluster-recovery vm-fix-unreadable-blobs-once
    # The cluster may have recovered before the hook ran: check once more,
    # and wait again if the fix restarted the runtime.
    vm-fix-unreadable-blobs-once

    if [ -z "$blobs_fixed" ]; then
        echo "no post-boot runtime blob read failures detected..."
        return 0
    fi

    wait-for-cluster-recovery
    $k8scri-reimport-image $image_type
}

vm-fix-unreadable-blobs-once() {
    # Usage: vm-fix-unreadable-blobs-once
    #
    # Fix the runtime if it has logged image blobs which it cannot read, and
    # set blobs_fixed, unless it is set already. This is the hook which
    # vm-post-reboot-runtime-check gives to wait-for-cluster-recovery: the
    # runtime logs the blobs when it starts the first containers after the
    # boot, which can be later than a single check would look.
    [ -z "$blobs_fixed" ] || return 0
    $k8scri-check-unreadable-blobs || return 0

    echo "post-boot runtime blob read failures detected... trying to fix them"
    vm-command "systemctl stop kubelet"
    vm-command "systemctl stop $k8scri"
    vm-command "killall -9 etcd"
    vm-command "killall -9 kube-apiserver"
    vm-command "killall -9 kube-scheduler"
    vm-command "killall -9 kube-controller-manager"

    $k8scri-fix-unreadable-blobs

    vm-command "systemctl start $k8scri"
    vm-command "systemctl start kubelet"
    blobs_fixed=1
}

wait-for-dns-ready() {
    # Usage: [timeout=SECS] wait-for-dns-ready
    #
    # Wait until the cluster DNS is available, $CLUSTER_READY_TIMEOUT seconds
    # at most.
    #
    # The cluster of a VM which has just booted is still starting up. A test
    # which creates pods before the DNS is up can fail for reasons which have
    # nothing to do with what it tests, so wait for it here.
    #
    # Note that kubectl wait fails immediately if it cannot reach the API
    # server, so wait for the node to be ready before calling this.
    local timeout="${timeout:-$CLUSTER_READY_TIMEOUT}"

    vm-command "kubectl -n kube-system wait deployments/coredns \
                    --for=condition=Available --timeout=${timeout}s" ||
        command-error "cluster DNS did not become available in ${timeout}s"
}

wait-for-cluster-recovery() { # script API
    # Usage: [timeout=SECS] wait-for-cluster-recovery [HOOK]
    #
    # Wait until the cluster has recovered from a boot of the VM,
    # $CLUSTER_READY_TIMEOUT seconds at most. Run HOOK, if given, each time
    # the cluster is found still recovering. See vm-cluster-pending for what
    # a recovered cluster is.
    #
    # The API server first serves what it stored before the boot: the node
    # and its pods are Ready and the leases are held, by processes which no
    # longer run. Waiting for the node to be Ready is not enough then. A test
    # which starts too early finds no scheduler or controller manager to run
    # its pods, and can time out for reasons which have nothing to do with
    # what it tests.
    local timeout="${timeout:-$CLUSTER_READY_TIMEOUT}"
    local hook="$1"
    local deadline=$(( $(date +%s) + timeout ))
    local pending="" reported=""

    while pending=$(vm-cluster-pending); [ -n "$pending" ]; do
        if [ "$pending" != "$reported" ]; then
            echo "waiting for the cluster: $pending"
            reported="$pending"
        fi
        if [ "$(date +%s)" -ge "$deadline" ]; then
            command-error "the cluster did not recover in ${timeout}s: $pending"
        fi
        [ -z "$hook" ] || $hook
        sleep 2
    done
    echo "the cluster has recovered since the boot of $VM_HOSTNAME"
}

vm-cluster-pending() {
    # Usage: vm-cluster-pending
    #
    # Print why the cluster has not recovered yet from the boot of the VM,
    # print nothing if it has. It has recovered when
    # - the kubelet has reported the node since the boot, and it is Ready,
    # - the control plane, kube-proxy, cluster DNS and cilium pods on the
    #   node are Ready, and their containers are running, and
    # - the controller manager and scheduler on the node, if any, hold their
    #   leases, taken since they started.
    local script output

    script=$(cat <<'EOF'
pending() { echo "$*"; exit 1; }
# A request to an API server that has stalled would block the wait.
kubectl() { command kubectl --request-timeout=10s "$@"; }

info=$(kubectl get node "$node" -o jsonpath='{.status.nodeInfo.bootID} {.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) ||
    pending "cannot get node $node from the API server"
[ "${info% *}" = "$(cat /proc/sys/kernel/random/boot_id)" ] ||
    pending "the kubelet has not reported node $node since the boot"
[ "${info#* }" = "True" ] ||
    pending "node $node is not Ready"

running=$(crictl ps -q --no-trunc 2>/dev/null) ||
    pending "cannot list the running containers"
running=" $(tr '\n' ' ' <<< "$running") "
for sel in "tier=control-plane" "k8s-app in (kube-proxy,kube-dns,cilium)"; do
    pods=$(kubectl get pods -n kube-system --field-selector "spec.nodeName=$node" -l "$sel" -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.status.conditions[?(@.type=="Ready")].status}{"|"}{.status.containerStatuses[*].containerID}{"\n"}{end}' 2>/dev/null) ||
        pending "cannot list the pods of $sel"
    while IFS='|' read -r pod ready ids; do
        [ -n "$pod" ] || continue
        [ "$ready" = "True" ] ||
            pending "pod $pod is not Ready"
        for id in $ids; do
            id=${id#*://}
            [[ "$running" == *" $id "* ]] ||
                pending "pod $pod: container ${id:0:13} is not running"
        done
    done <<< "$pods"
done

for c in kube-controller-manager kube-scheduler; do
    started=$(kubectl get pod -n kube-system "$c-$node" --ignore-not-found -o jsonpath='{.status.containerStatuses[0].state.running.startedAt}' 2>/dev/null) ||
        pending "cannot get pod $c-$node"
    [ -n "$started" ] || continue
    lease=$(kubectl get lease -n kube-system "$c" --ignore-not-found -o jsonpath='{.spec.holderIdentity} {.spec.acquireTime}' 2>/dev/null) ||
        pending "cannot get the lease of $c"
    [ -n "$lease" ] || continue
    holder=${lease% *} acquired=${lease#* }
    [ -n "$holder" ] ||
        pending "nobody holds the lease of $c"
    # Another node of the control plane leads. A holder is named after the
    # hostname of its host (os.Hostname). On a real host that is the fqdn,
    # not the node name.
    [[ "$holder" == "$(cat /proc/sys/kernel/hostname)_"* ]] || continue
    [ "$(date -d "$acquired" +%s)" -ge "$(date -d "$started" +%s)" ] ||
        pending "$c has not taken its lease since it started"
done
EOF
)
    output=$(vm-command-q "node=$VM_HOSTNAME
$script" 2>&1) && return 0
    echo "${output:-no answer from $VM_HOSTNAME}" | tail -n 1
}

wait-for-node-ready() {
    local now=$(date +%s)
    local deadline=$(($now + 5 * 60))

    # Ask the API server itself whether it is ready, instead of looking for
    # its container in this VM, because the API server runs on the control
    # plane VM of the cluster, and that is another VM when this VM is a
    # worker.
    while true; do
        vm-command "kubectl get --raw=/readyz --request-timeout=10s 2>&1"
        if grep -q "^ok" <<< $COMMAND_OUTPUT; then
            vm-command "kubectl wait --for=condition=Ready=True nodes/$VM_HOSTNAME --timeout=15s"
            if grep -q "condition met" <<< $COMMAND_OUTPUT; then
                break
            fi
        fi

        now=$(date +%s)
        if [ $now -gt $deadline ]; then
            command-error "failed to wait for VM k8s node to get ready"
        fi
        sleep 1
    done
}

containerd-check-unreadable-blobs() {
    # Succeed only if containerd has logged a blob it cannot read. The status
    # of a pipeline is that of its last command, so grep is last: head would
    # succeed whether or not anything matched. Quiet, as it is checked again
    # and again while the cluster recovers from a reboot.
    vm-command-q "journalctl -u containerd -I | grep blob | \
                     grep -m 1 'operation not supported'"
}

containerd-fix-unreadable-blobs() {
    vm-command "mv /var/lib/containerd /var/lib/containerd.unreadable-blobs.$(date +%s)" || \
        command-error "failed to fix unreadable blobs"
    vm-command "mkdir /var/lib/containerd" || \
        command-error "failed to fix unreadable blobs"
}

containerd-reimport-image() {
    local image_type="$1" tarball="" sha256="" ref="" tag=""

    if [ -z "$image_type" ]; then
        return 0
    fi

    # Resolve which image to reimport on the host rather than on the node. A
    # node accumulates one tarball per distinct build deployed to it, so the
    # name is ambiguous there, and insisting on exactly one of them failed
    # every reboot once a node had seen a second build. A test which reboots
    # to change the kernel was then left on that kernel, which breaks every
    # test which runs after it.
    #
    # Take the newest tarball of this image type from build/images which is
    # also present on the node: a newer build on the host might never have
    # been deployed here, and only a tarball which is on the node can be
    # reimported there. 'ls -1t' orders the host builds newest first and
    # 'grep -f' preserves that order, so the first match is the newest
    # deployed build, which is the one running on the node.
    local on_node="" host_builds=""

    on_node=$(vm-command-q "ls -1 *$image_type*-image-*.tar 2>/dev/null")
    host_builds=$(cd "$nri_resource_policy_src/build/images" && \
                      ls -1t *"$image_type"*-image-*.tar 2>/dev/null)
    tarball=$(grep -Fx -m 1 -f <(echo "$on_node") <<< "$host_builds")

    if [ -z "$tarball" ]; then
        command-error "failed to reimport image, no $image_type image tarball in build/images and on the node"
    fi
    echo "reimporting $image_type image $tarball..."

   case $tarball in
        *balloons*)
            tag=localhost/balloons:testing
            ;;
        *topology-aware*)
            tag=localhost/topology-aware:testing
            ;;
        *)
            command-error "failed to reimport, unknown image type/name for $image_type ($tarball)"
            ;;
    esac

    vm-command "ctr -n k8s.io images import $tarball" || \
        command-error "failed to reimport image tarball $tarball"

    sha256=${tarball%.tar}
    sha256=${sha256##*-image-}

    vm-command "ctr -n k8s.io images ls | grep sha256:$sha256 | head -n 1 | tr -s '\t' ' ' | cut -d ' ' -f1"
    ref="$COMMAND_OUTPUT"
    if [ -z "$ref" ]; then
        command-error "failed to resolve image ref for sha256:$sha256"
    fi

    vm-command "ctr -n k8s.io images tag --force $ref $tag" || \
        command-error "failed to tag reimported image"
}

crio-check-unreadable-blobs() {
    # TODO: implement unreadable blob check for CRI-O. Assume no errors for
    # now, quietly, as this is checked again and again while the cluster
    # recovers from a reboot.
    return 1
}

crio-fix-unreadable-blobs() {
    echo "TODO: implement unreadable blob fix for CRI-O (if possible)... assuming no-op for now"
}

crio-reimport-image() {
    echo "TODO: implement image reimport for CRI-O... assuming no-op for now"
}
