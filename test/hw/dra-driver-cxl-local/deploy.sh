#!/bin/bash
# Usage: deploy.sh [--image TAR] [--prepare-node] local|local-shared
#
# Deploys nri-dra-driver-cxl with this repository's Helm chart on TARGET's
# single-node cluster (see lib.sh), or reconfigures a deployed driver:
#
#   local    the driver slices the local memdev $CXL_SERIAL (DeviceClass
#            cxl-local, modes numa and dax). This is the default
#            configuration.
#   local-shared  the memdev is in sharedMemdevs. The driver publishes one
#            devdax device of the whole memdev, and cxl-local-shared claims
#            map it.
#
# --image TAR       first copy the image tarball TAR to TARGET and import
#                   it into containerd (namespace k8s.io)
# --prepare-node    prepare the node for the driver:
#                   - install /etc/udev/rules.d/40-redhat.rules without its
#                     memory hotplug section, if the system rule onlines
#                     hot-added memory (RHEL, CentOS Stream, Fedora). The
#                     rule overrides auto_online_blocks=offline, so it races
#                     the driver when the driver creates regions.
#                   - offline and destroy a region that the BIOS or an admin
#                     created on the memdev, because the driver manages only
#                     memdevs without foreign regions. A reboot (BIOS) or
#                     "cxl create-region" brings such a region back.
#
# Environment (and the variables of lib.sh):
#   CONTAINER_FENCING  sets defaults.container.fencing in the driver
#                      configuration: allowed-mems or none. If unset, the
#                      configuration omits it and the driver's default,
#                      allowed-mems, applies.
#
# To switch between local and local-shared, first delete the pods and claims
# of the device, because the switch needs an idle device.
set -o pipefail
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

RELEASE=${RELEASE:-cxl}
CHART_DIR="$REPO_DIR/deployment/helm/dra-driver-cxl"
IMAGE_NAME=${IMAGE_NAME:-docker.io/library/nri-dra-driver-cxl}
IMAGE_TAG=${IMAGE_TAG:-}
tar="" prepare="" mode=""

while [ $# -gt 0 ]; do
    case "$1" in
        --image) tar="$2"; shift ;;
        --prepare-node) prepare=1 ;;
        local|local-shared) mode="$1" ;;
        *) echo "usage: $0 [--image TAR] [--prepare-node] local|local-shared" >&2; exit 2 ;;
    esac
    shift
done
[ -n "$mode" ] || { echo "usage: $0 [--image TAR] [--prepare-node] local|local-shared" >&2; exit 2; }

set -e
if [ -n "$tar" ]; then
    # Tag the image with its id too. A rebuild with the same version tag
    # then gets a new tag, so helm rolls the DaemonSet.
    # ctr imports the image under the normalized Docker reference of its
    # RepoTag, so ref gets the same form. The first component of a name is
    # a registry only if it has a "." or ":", or an uppercase letter, or
    # is "localhost". Other names are on Docker Hub, and a Docker Hub name
    # without a namespace is in "library".
    read -r ref id < <(tar -xOf "$tar" manifest.json | python3 -c 'import json, sys
m = json.load(sys.stdin)[0]
ref = m["RepoTags"][0]
domain, _, rest = ref.partition("/")
if not rest or (not any(c in domain for c in ".:") and domain != "localhost" and domain == domain.lower()):
    domain, rest = "docker.io", ref
if domain == "index.docker.io":
    domain = "docker.io"
if domain == "docker.io" and "/" not in rest:
    rest = "library/" + rest
print(domain + "/" + rest, m["Config"].split("/")[-1][:12])')
    IMAGE_TAG="${ref##*:}-$id"
    log "importing $tar ($ref) on $TARGET as $IMAGE_NAME:$IMAGE_TAG"
    scp -q "$tar" "$TARGET:/tmp/nri-dra-driver-cxl-image.tar"
    t "ctr -n k8s.io images import /tmp/nri-dra-driver-cxl-image.tar >/dev/null && rm -f /tmp/nri-dra-driver-cxl-image.tar && ctr -n k8s.io images tag --force $ref $IMAGE_NAME:$IMAGE_TAG >/dev/null"
fi
if [ -z "$IMAGE_TAG" ]; then
    # Use the image of the running driver.
    img=$(t "kubectl get ds -n kube-system nri-dra-driver-cxl -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null" || true)
    if [ -n "$img" ]; then
        IMAGE_NAME=${img%:*}
        IMAGE_TAG=${img##*:}
    fi
    [ -n "$IMAGE_TAG" ] || { echo "the driver is not deployed on $TARGET, use --image TAR" >&2; exit 1; }
fi

S=$(serial)
log "memdev $S, memory block size $(block_bytes) bytes, auto_online_blocks $(t cat /sys/devices/system/memory/auto_online_blocks)"
if [ "$(t cat /sys/devices/system/memory/auto_online_blocks)" != offline ]; then
    log "setting auto_online_blocks to offline"
    t "echo offline > /sys/devices/system/memory/auto_online_blocks"
fi

udev_onlines_memory() { # does a udev rule online hot-added memory on TARGET
    t 'for f in /usr/lib/udev/rules.d/*.rules /etc/udev/rules.d/*.rules; do [ -e "/etc/udev/rules.d/${f##*/}" ] && [ "${f%/*}" = /usr/lib/udev/rules.d ] && continue; grep -l "SUBSYSTEM!=\"memory\"" "$f" 2>/dev/null | xargs -r grep -l "ATTR{state}=\"\$env{.state}\"" ; done | grep .'
}
if rules=$(udev_onlines_memory); then
    if [ -z "$prepare" ]; then
        echo "WARNING: udev rules that online hot-added memory on $TARGET: $rules (use --prepare-node)" >&2
    else
        for r in $rules; do
            log "installing /etc/udev/rules.d/${r##*/} without the memory hotplug section of $r"
            # $r may be the override itself, so write a new file and rename it
            o=/etc/udev/rules.d/${r##*/}
            t "sed '/^# Memory hotadd request/,/^LABEL=\"memory_hotplug_end\"/d' $r > $o.new && mv $o.new $o && udevadm control --reload"
        done
        if rules=$(udev_onlines_memory); then
            echo "udev rules still online hot-added memory on $TARGET: $rules" >&2
            exit 1
        fi
    fi
fi

if [ -n "$prepare" ]; then
    # List the regions on the memdev $S. Fail if a region interleaves it
    # with another memdev.
    regions=$(t "python3 - $S" <<'PY'
import json, subprocess, sys

def cxl_list(*args):
    out = subprocess.run(("cxl", "list") + args, capture_output=True, text=True, check=True).stdout
    return json.loads(out) if out.strip() else []

serial = int(sys.argv[1], 0)
names = {m["memdev"] for m in cxl_list("-M") if m.get("serial") == serial}
if not names:
    sys.exit("no memdev with serial %s" % sys.argv[1])
for r in cxl_list("-R", "-T"):
    on = {m.get("memdev") for m in r.get("mappings", [])}
    if on & names and on - names:
        sys.exit("%s interleaves memdev %s with %s: destroy it by hand" % (r["region"], sys.argv[1], " ".join(sorted(on - names))))
    if on & names:
        print(r["region"])
PY
    )
    # A deployed driver may have made regions on the memdev. The driver
    # publishes the memdev only if it has no foreign regions, so if the
    # driver publishes it, all regions on it are the driver's. Without the
    # publication, the script cannot tell the driver's regions from the
    # BIOS region that a reboot brings back.
    if [ -n "$regions" ] && t "kubectl get ds -n kube-system nri-dra-driver-cxl" >/dev/null 2>&1; then
        if slice_json >/dev/null 2>&1; then
            log "the driver publishes $(device_name): its regions $(echo $regions) are the driver's, nothing to prepare"
            regions=""
        else
            echo "--prepare-node: memdev $S has regions ($(echo $regions)) and the driver is deployed on $TARGET without publishing it." >&2
            echo "Delete the pods and claims of the device, uninstall the driver (helm uninstall -n kube-system $RELEASE) and run $0 --prepare-node again." >&2
            exit 1
        fi
    fi
    # The script destroys a region only after its memory has gone offline,
    # and without -f. "cxl destroy-region -f" disables a region even if its
    # memory does not go offline, and then the memory stays online until a
    # reboot while the region's decoders are reset. "cxl disable-region"
    # without -f fails instead (ndctl 79 and later). "daxctl list -r" needs
    # -D to list the devices of the region, not the region. The script
    # skips a device without online memory blocks, because "daxctl
    # offline-memory" fails for memory that is offline already.
    for r in $regions; do
        log "offlining and destroying foreign $r (memory of its dax devices goes offline)"
        devs=$(t "daxctl list -D -r ${r#region}" | python3 -c 'import json, sys
s = sys.stdin.read()
print(" ".join(d["chardev"] for d in (json.loads(s) if s.strip() else [])
               if d.get("mode") == "system-ram" and d.get("online_memblocks", 1)))') ||
            { echo "--prepare-node: listing the dax devices of $r failed, so $r is not destroyed" >&2; exit 1; }
        for d in $devs; do
            t "daxctl offline-memory $d" ||
                { echo "--prepare-node: the memory of $d does not go offline, so $r is not destroyed" >&2; exit 1; }
        done
        t "cxl disable-region $r && cxl destroy-region $r" ||
            { echo "--prepare-node: destroying $r failed" >&2; exit 1; }
    done
fi

log "copying the chart to $TARGET"
t "rm -rf /root/dra-driver-cxl-chart"
scp -q -r "$CHART_DIR" "$TARGET:/root/dra-driver-cxl-chart"

values="image:
  name: $IMAGE_NAME
  tag: $IMAGE_TAG
  pullPolicy: Never
logLevel: 4"
config=""
if [ "$mode" == local-shared ]; then
    config+="
  sharedMemdevs: [\"$S\"]"
fi
if [ -n "$CONTAINER_FENCING" ]; then
    config+="
  defaults: {container: {fencing: $CONTAINER_FENCING}}"
fi
if [ -n "$config" ]; then
    values+="
config:$config"
fi
echo "$values" | t "cat > /root/dra-driver-cxl-values.yaml"
log "helm values:"
echo "$values" | sed 's/^/    /'

log "installing/upgrading release $RELEASE ($mode)"
out=$(t "helm upgrade --install -n kube-system $RELEASE /root/dra-driver-cxl-chart -f /root/dra-driver-cxl-values.yaml --wait --timeout 180s" 2>&1) ||
    { echo "$out" >&2; echo "helm upgrade --install of $RELEASE failed on $TARGET" >&2; exit 1; }
grep -E "STATUS|REVISION" <<< "$out" || true
t "kubectl rollout status -n kube-system ds/nri-dra-driver-cxl --timeout=180s"

want=False
[ "$mode" == local-shared ] && want=True
published() {
    local d
    d=$(slice_json) && [ "$(jget "$d" 'j["attributes"]["shared"]["bool"]')" == "$want" ]
}
wait_for 120 "$(device_name) published with shared=$want" published ||
    { echo "the driver does not publish $(device_name) as $mode" >&2; driver_log | tail -n 30; exit 1; }
log "published device:"
slice_json | python3 -m json.tool | sed 's/^/    /'
