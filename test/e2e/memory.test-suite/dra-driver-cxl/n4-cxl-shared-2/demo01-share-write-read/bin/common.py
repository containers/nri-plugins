"""Helpers that the demo tools share: state, ssh to the VMs, Kubernetes
objects of the demo and formatting for 50 x 10 terminals.

This module uses the standard library only. It reaches the VMs with
"ssh -F <vm dir>/.ssh-config node". The .ssh-config of the e2e VMs sets
ControlMaster auto, so repeated calls reuse one connection.
"""
import atexit
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time

BIN_DIR = os.path.dirname(os.path.abspath(__file__))
DEMO_DIR = os.path.dirname(BIN_DIR)

# The scripts in testdata/ that write the sample scenarios of the views.
SAMPLE_GENERATORS = ("make-samples.py", "make-samples-pool-fs.py", "make-wizard-samples.py")
_testdata = None


def testdata():
    """Return the samples directory.

    It holds a copy of testdata/ and the scenarios that the generators
    there write. The first call makes the copy in a temporary directory,
    and the process removes it at exit. Later calls return the same
    directory.
    """
    global _testdata
    if _testdata is None:
        src = os.path.join(DEMO_DIR, "testdata")
        d = tempfile.mkdtemp(prefix="demo-testdata-")
        atexit.register(shutil.rmtree, d, True)
        shutil.copytree(src, d, dirs_exist_ok=True)
        for g in SAMPLE_GENERATORS:
            subprocess.run([sys.executable, "-B", os.path.join(src, g), d], check=True, stdout=subprocess.DEVNULL)
        _testdata = d
    return _testdata
STATE_DIR = os.environ.get("DEMO_STATE_DIR", os.path.join(DEMO_DIR, "run"))
STATE_FILE = os.path.join(STATE_DIR, "state.env")
PROBE = os.path.join(BIN_DIR, "probe.py")

terminal_size = shutil.get_terminal_size()
WIDTH = terminal_size.columns
ROWS = terminal_size.lines
CONTENT_ROWS = ROWS - 1

LEASE_LABEL = "cxl.nri.io/lease"
REQUESTER_ANNOTATION = "cxl.nri.io/requester"
REQUESTER_UID_LABEL = "cxl.nri.io/requester-uid"
SHARES = "shares"   # the capacity of a shared device


def state_value(raw):
    """Return the value that a KEY=VALUE line of the state file holds.

    The function decodes RAW the way the shell reads it. Setup writes the
    values with printf %q, which puts backslashes before spaces, commas
    and other special characters, or uses quotes. Teardown sources the
    file. If RAW is not one shell word, the function returns it
    unchanged.
    """
    import shlex
    try:
        words = shlex.split(raw, posix=True)
    except ValueError:
        return raw
    return words[0] if len(words) == 1 else raw


def load_state(path=STATE_FILE):
    """Return the KEY=VALUE pairs of the state file of demo setup, or None."""
    try:
        with open(path) as f:
            text = f.read()
    except OSError:
        return None
    state = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        state[key.strip()] = state_value(value)
    return state


def ssh_base(vmdir):
    """Return the ssh command line to the VM of the e2e output dir VMDIR."""
    return ["ssh", "-F", os.path.join(vmdir, ".ssh-config"),
            "-o", "ConnectTimeout=3", "-o", "BatchMode=yes", "node"]


def run_vm(vmdir, script, timeout=60):
    """Return (exit status, output) of the bash SCRIPT run as root in the VM."""
    try:
        p = subprocess.run(ssh_base(vmdir) + ["sudo", "bash", "-l"], input=script.encode(),
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
    except subprocess.TimeoutExpired as e:
        return 124, (e.output or b"").decode(errors="replace") + "\n(timeout after %ds)" % timeout
    return p.returncode, p.stdout.decode(errors="replace")


def run_probe(vmdir, args, timeout=4.0):
    """Return the JSON that probe.py ARGS prints as root in the VM.

    The function sends probe.py over stdin, so the VM needs no installed
    file. It raises RuntimeError on failure or timeout.
    """
    with open(PROBE, "rb") as f:
        code = f.read()
    try:
        p = subprocess.run(ssh_base(vmdir) + ["sudo", "python3", "-"] + list(args), input=code,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
    except subprocess.TimeoutExpired:
        raise RuntimeError("timeout")
    if p.returncode != 0:
        err = p.stderr.decode(errors="replace").strip().splitlines()
        raise RuntimeError(err[-1] if err else "ssh exit %d" % p.returncode)
    try:
        return json.loads(p.stdout.decode(errors="replace"))
    except ValueError as e:
        raise RuntimeError("bad probe output: %s" % e)


def http_json(url, timeout=3.0):
    """Return the JSON document at URL (the pool server)."""
    import urllib.request
    with urllib.request.urlopen(url, timeout=timeout) as r:
        return json.loads(r.read().decode())


###
### Names
###

def short_node(name, state):
    """Return vm1 or vm2 for a demo node NAME, or NAME cut to 8 characters."""
    if not name:
        return "-"
    for key, short in (("VM1_NODE", "vm1"), ("VM2_NODE", "vm2")):
        if state and state.get(key) == name:
            return short
    m = re.match(r"n4-cxl-shared-(\d)", name)
    if m:
        return "vm" + m.group(1)
    return name[:8]


def short_text(text, state):
    """Return TEXT with vm1 and vm2 for the node names and no namespace prefix."""
    for key, short in (("VM1_NODE", "vm1"), ("VM2_NODE", "vm2")):
        if state and state.get(key):
            text = text.replace(state[key], short)
    text = re.sub(r"n4-cxl-shared-(\d)-[a-z0-9.-]*?-(containerd|crio)", r"vm\1", text)
    ns = (state or {}).get("NS")
    if ns:
        text = text.replace(ns + "/", "")
    return text


###
### Quantities and sizes
###

_SUFFIX = {"": 1, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18, "m": 1e-3,
           "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60}


def quantity(q):
    """Return the value of a Kubernetes quantity string or number.

    The function returns None if it cannot parse it.
    """
    if q is None:
        return None
    if isinstance(q, (int, float)):
        return float(q)
    m = re.fullmatch(r"\s*([+-]?[0-9.]+(?:[eE][+-]?[0-9]+)?)\s*([kMGTPEm]i?|)\s*", str(q))
    if not m or m.group(2) not in _SUFFIX:
        return None
    try:
        return float(m.group(1)) * _SUFFIX[m.group(2)]
    except ValueError:
        return None


def k8s_size(n):
    """Return bytes N as 256Mi, 1Gi, ... (binary units)."""
    if n is None:
        return "?"
    n = int(n)
    for unit, shift in (("Ti", 40), ("Gi", 30), ("Mi", 20), ("Ki", 10)):
        if n >= 1 << shift and n % (1 << shift) == 0:
            return "%d%s" % (n >> shift, unit)
    for unit, shift in (("Ti", 40), ("Gi", 30), ("Mi", 20), ("Ki", 10)):
        if n >= 1 << shift:
            return "%.1f%s" % (n / (1 << shift), unit)
    return str(n)


def kernel_size(n):
    """Return bytes N as 1.0G, 256M, ... (as the kernel view prints them)."""
    if n is None:
        return "?"
    n = int(n)
    if n >= 1 << 30:
        return "%.1fG" % (n / (1 << 30))
    if n >= 1 << 20:
        return "%dM" % (n >> 20)
    if n >= 1 << 10:
        return "%dK" % (n >> 10)
    return str(n)


def int_any(s):
    """Return the int of a decimal or 0x hex string, None if it is neither."""
    try:
        return int(str(s).strip(), 0)
    except (TypeError, ValueError):
        return None


###
### Kubernetes objects
###

def items(doc, kind=None):
    """Return the items of a List document, of KIND only if given."""
    if not doc:
        return []
    its = doc.get("items") if "items" in doc else [doc]
    return [i for i in its or [] if kind is None or i.get("kind") == kind]


def meta(o):
    return o.get("metadata") or {}


def labels(o):
    return meta(o).get("labels") or {}


def requester(o):
    """Return the requester pod name of a companion claim or pod, or None."""
    req = (meta(o).get("annotations") or {}).get(REQUESTER_ANNOTATION)
    if req:
        parts = req.split("/")
        if len(parts) >= 2:
            return parts[1]
    return None


def lease_id(o):
    return labels(o).get(LEASE_LABEL)


def deleting(o):
    return bool(meta(o).get("deletionTimestamp"))


def allocation(claim):
    return (claim.get("status") or {}).get("allocation")


def results(claim):
    a = allocation(claim) or {}
    return (a.get("devices") or {}).get("results") or []


def allocated_node(claim):
    a = allocation(claim) or {}
    for term in (a.get("nodeSelector") or {}).get("nodeSelectorTerms") or []:
        for f in term.get("matchFields") or []:
            if f.get("key") == "metadata.name" and f.get("values"):
                return f["values"][0]
    return None


def subrequests(claim):
    """Return the requests of a claim, firstAvailable subrequests flattened.

    Each entry is a dict with name, deviceClassName, selectors, capacity.
    """
    out = []
    for r in ((claim.get("spec") or {}).get("devices") or {}).get("requests") or []:
        if r.get("exactly"):
            e = dict(r["exactly"])
            e["name"] = r.get("name")
            out.append(e)
        for s in r.get("firstAvailable") or []:
            e = dict(s)
            e["name"] = "%s/%s" % (r.get("name"), s.get("name"))
            out.append(e)
    return out


def claim_serials(claim):
    """Return the serials that the CEL selectors of a claim name."""
    found = []
    for r in subrequests(claim):
        for s in r.get("selectors") or []:
            expr = (s.get("cel") or {}).get("expression") or ""
            for m in re.finditer(r"serial\s*==\s*\"(0x[0-9a-fA-F]+)\"", expr):
                if m.group(1).lower() not in found:
                    found.append(m.group(1).lower())
    return found


MEMORY_CONFIG = ("cxl.nri.io/v1alpha1", "MemoryConfig")


def claim_configs(claim):
    """Return the opaque MemoryConfig entries of a claim.

    Each entry is a tuple (driver, requests, MemoryConfig).
    """
    a = allocation(claim)
    configs = ((a or {}).get("devices") or {}).get("config")
    if configs is None:
        configs = ((claim.get("spec") or {}).get("devices") or {}).get("config") or []
    out = []
    for c in configs:
        op = c.get("opaque") or {}
        params = op.get("parameters") or {}
        if (params.get("apiVersion"), params.get("kind")) == MEMORY_CONFIG:
            out.append((op.get("driver"), c.get("requests") or [], params))
    return out


def claim_params(claim, driver=None, request=None):
    """Return the MemoryConfig for a result of DRIVER and REQUEST, or {}."""
    best = {}
    for drv, reqs, params in claim_configs(claim):
        if driver and drv and drv != driver:
            continue
        if reqs and request and request not in reqs and request.split("/")[0] not in reqs:
            continue
        best = params
    return best


def device_section(claim, driver=None, request=None):
    """Return the device section of the MemoryConfig for DRIVER and REQUEST.

    The function returns {} if there is none.
    """
    return claim_params(claim, driver, request).get("device") or {}


def device_read_only(dev):
    """Return whether the device section DEV is read-only.

    The answer is the readOnly field. If readOnly is unset, it is true
    for mode fs only.
    """
    if dev.get("readOnly") is None:
        return dev.get("mode") == "fs"
    return bool(dev["readOnly"])


def device_mode(dev, shared=False):
    """Return the mode of the device section DEV.

    The answer is the mode field. If it is unset, the mode is dax for a
    shared device and numa for any other.
    """
    return dev.get("mode") or ("dax" if shared else "numa")


def shares_request(claim):
    """Return the shares quantity a claim requests, None if it requests none."""
    for r in subrequests(claim):
        reqs = (r.get("capacity") or {}).get("requests") or {}
        if SHARES in reqs:
            return reqs[SHARES]
    return None


def consumed_shares(result):
    return (result.get("consumedCapacity") or {}).get(SHARES)


def device_kind(dev, source="pool"):
    """Return the kind of a device, as its DeviceClass names it.

    Examples are "pool", "pool shared" and "pool persistent shared".
    SOURCE is "pool" for a device of the pool server and "local" for a
    device of local-pmem.
    """
    kind = source + (" persistent" if dev.get("persistent") else "")
    return kind + (" shared" if dev.get("shared") else "")


def device_attr(dev, name):
    """Return the value of attribute NAME of a ResourceSlice device."""
    attrs = dev.get("attributes") or {}
    a = attrs.get(name)
    if a is None:
        for k, v in attrs.items():
            if k.endswith("/" + name):
                a = v
                break
    if not isinstance(a, dict):
        return None
    for t in ("string", "int", "bool", "version"):
        if t in a:
            return a[t]
    return None


def device_shares(dev):
    return ((dev.get("capacity") or {}).get(SHARES) or {}).get("value")


def slice_devices(slices_doc):
    """Return [(driver, pool, where, device)] of the ResourceSlices.

    WHERE is a node name or None.
    """
    out = []
    for s in items(slices_doc):
        spec = s.get("spec") or {}
        where = spec.get("nodeName")
        for d in spec.get("devices") or []:
            out.append((spec.get("driver"), (spec.get("pool") or {}).get("name"), where, d))
    return out


def holder_name(claim):
    """Return the name that holds or wants CLAIM.

    For a lease, this is its requester pod. Otherwise it is the first
    reserving pod, or the claim name if there is none.
    """
    r = requester(claim)
    if r:
        return r
    reserved = (claim.get("status") or {}).get("reservedFor") or []
    if reserved:
        return reserved[0].get("name") or meta(claim).get("name")
    return meta(claim).get("name")


def holding(claim, result, dev):
    """Return (exclusive, read-only) of an allocation RESULT of CLAIM on the shared device DEV."""
    consumed = quantity(consumed_shares(result))
    total = quantity(device_shares(dev)) if dev else None
    if consumed is not None and total is not None:
        exclusive = consumed >= total
    elif consumed is not None:
        exclusive = consumed > 1
    else:
        exclusive = shares_request(claim) is None
    ro = device_read_only(device_section(claim, result.get("driver"), result.get("request")))
    return exclusive, ro


def lease_memory(claim):
    """Return the MEMORY column text of the lease CLAIM.

    The text is "dax rw excl", "dax ro share", "attaching", "waiting" or
    "releasing".
    """
    if deleting(claim):
        return "releasing"
    res = results(claim)
    if not res:
        return "waiting"
    # The lease owns an allocated pool device only after the driver has
    # attached it.
    why = attach_failure(claim)
    if why:
        return "waiting (%s)" % why
    if attaching(claim):
        return "attaching"
    r = res[0]
    dev = device_section(claim, r.get("driver"), r.get("request"))
    classes = [s.get("deviceClassName") or "" for s in subrequests(claim)]
    mode = device_mode(dev, any(c.endswith("-shared") for c in classes))
    access = "ro" if device_read_only(dev) else "rw"
    consumed = consumed_shares(r)
    if consumed is None and shares_request(claim) is None and not any(c.endswith(("-shared", "-persistent")) for c in classes):
        return "%s %s" % (mode, access)
    q = quantity(consumed)
    share = (q is not None and q <= 1) or (q is None and shares_request(claim) is not None)
    return "%s %s %s" % (mode, access, "share" if share else "excl")


POOL_DRIVER = "cxl-pool.nri.io"


def device_status(claim, result):
    """Return the status.devices entry of CLAIM for the allocation RESULT, {} if none."""
    for d in (claim.get("status") or {}).get("devices") or []:
        if (d.get("driver"), d.get("pool"), d.get("device")) == (result.get("driver"), result.get("pool"), result.get("device")):
            return d
    return {}


def condition(status, ctype):
    """Return the condition of type CTYPE with status True in the status.devices entry STATUS, or None."""
    return next((x for x in status.get("conditions") or [] if x.get("type") == ctype and x.get("status") == "True"), None)


def single_host(claim):
    """Return the node that is the only writer of the pool device of CLAIM.

    This is the case for ReadWriteOnce and singleHost. The function
    returns None otherwise.
    """
    for r in results(claim):
        data = device_status(claim, r).get("data") or {}
        if data.get("singleHost"):
            return data.get("host") or allocated_node(claim)
    return None


def attach_failure(claim, events=None):
    """Return why the pool device of CLAIM is not attached, or None.

    The reason is, for example, Conflict or Timeout. None means that
    nothing failed. For an allocated claim, the reason comes from its
    AttachFailed condition. Sometimes the scheduler deallocated the claim
    after the failure. Sometimes it allocated the claim again and the
    driver has not attached it yet. Then the reason comes from the last
    AttachFailed Event in EVENTS (an Event List), unless an Attached
    Event is newer.
    """
    for r in results(claim):
        if r.get("driver") == POOL_DRIVER:
            failed = condition(device_status(claim, r), POOL_DRIVER + "/AttachFailed")
            if failed:
                return failed.get("reason") or "AttachFailed"
    if allocation(claim) and not attaching(claim):
        return None
    uid = meta(claim).get("uid")
    last = None
    for e in items(events, "Event"):
        io = e.get("involvedObject") or {}
        if io.get("kind") != "ResourceClaim" or io.get("uid") != uid or e.get("reason") not in ("AttachFailed", "Attached"):
            continue
        when = e.get("lastTimestamp") or e.get("eventTime") or ""
        if last is None or when >= last[0]:
            last = (when, e)
    if not last or last[1].get("reason") != "AttachFailed":
        return None
    m = re.match(r"attach \S+ to \S+: (\w+): ", last[1].get("message") or "")
    return m.group(1) if m else "AttachFailed"


def attaching(claim):
    """Return whether CLAIM has an allocated pool device without an Attached condition."""
    return any(r.get("driver") == POOL_DRIVER and not condition(device_status(claim, r), POOL_DRIVER + "/Attached")
               for r in results(claim))


###
### erofs
###

EROFS_MAGIC = 0xE0F5E1E2
EROFS_SUPER_OFFSET = 1024
EROFS_LAYOUTS = {0: "plain", 1: "compressed", 2: "inline", 3: "compressed", 4: "chunk-based"}
EROFS_TEXT_LEN = 48


PFN_INFO = b"NVDIMM_PFN_INFO\0"
PFN_INFO_OFFSET = 4096


def fsdax_data_offset(head):
    """Return the offset where the block device of an fsdax namespace starts.

    The function reads it from the device bytes HEAD. It returns 0 if
    HEAD has no pfn info block.
    """
    import struct
    o = PFN_INFO_OFFSET
    if head[o:o + 16] != PFN_INFO or len(head) < o + 64:
        return 0
    # In struct nd_pfn_sb, dataoff follows the signature, uuid, parent_uuid,
    # flags and the major and minor version. It counts from the start of
    # the namespace.
    return struct.unpack_from("<Q", head, o + 56)[0]


def read_fsdax(f, length):
    """Return (offset, data) of the block device of an fsdax namespace.

    F is the open device file. DATA is LENGTH bytes of the block device,
    and OFFSET is where they start.
    """
    f.seek(0)
    off = fsdax_data_offset(f.read(2 * PFN_INFO_OFFSET))
    f.seek(off)
    return off, f.read(length)


def read_hex(path):
    """Return the bytes of the hex dump file PATH. Lines that start with # are comments."""
    with open(path) as f:
        return bytes.fromhex("".join(l for l in f if not l.lstrip().startswith("#")))


def _erofs_inode(data, sb, nid):
    """Return the fields of the inode NID of the erofs image DATA with the superblock SB."""
    import struct
    off = sb["meta_blkaddr"] * sb["blocksize"] + nid * 32
    if off + 32 > len(data):
        raise ValueError("inode %d at %d is beyond the data" % (nid, off))
    fmt, xcount, mode = struct.unpack_from("<HHH", data, off)
    if fmt & 1 == 0:
        size, raw = struct.unpack_from("<I4xI", data, off + 8)
        isize = 32
    else:
        if off + 64 > len(data):
            raise ValueError("inode %d at %d is beyond the data" % (nid, off))
        size, raw = struct.unpack_from("<QI", data, off + 8)
        isize = 64
    xsize = 12 + (xcount - 1) * 4 if xcount else 0
    return {"nid": nid, "offset": off, "extended": bool(fmt & 1), "layout": (fmt >> 1) & 7, "mode": mode,
            "size": size, "rawBlkaddr": raw, "tail": off + isize + xsize}


def _erofs_data(data, sb, ino, limit):
    """Return up to the first LIMIT bytes of the data of inode INO.

    The function raises ValueError if it cannot read them.
    """
    bs, size = sb["blocksize"], ino["size"]
    want = min(size, limit)
    if ino["layout"] == 0:
        start = ino["rawBlkaddr"] * bs
        out = data[start:start + want]
    elif ino["layout"] == 2:
        full = size // bs * bs
        head = data[ino["rawBlkaddr"] * bs:ino["rawBlkaddr"] * bs + min(full, want)] if full else b""
        out = head + data[ino["tail"]:ino["tail"] + max(0, want - full)]
    else:
        raise ValueError("data layout %s of inode %d" % (EROFS_LAYOUTS.get(ino["layout"], ino["layout"]), ino["nid"]))
    if len(out) < want:
        raise ValueError("the data of inode %d is beyond the data" % ino["nid"])
    return out


def erofs_files(data):
    """Return a dict with type, files, error and super for DATA.

    DATA is the start of an erofs image. The type is "erofs", "zeros"
    (DATA is all zeros) or "none" (DATA has no erofs magic). The files
    list the entries of the root directory as {name, size, type, text}.
    The text is the first 48 bytes of a regular file, up to its first
    newline, as printable ASCII. It is "(not readable)" if DATA does not
    hold the bytes. The super entry has the superblock fields. The error
    says what the function could not read, or "" if it read everything.
    """
    import struct
    out = {"type": "none", "files": [], "error": "", "super": {}}
    if not any(data):
        out["type"] = "zeros"
        return out
    sbo = EROFS_SUPER_OFFSET
    if len(data) < sbo + 128 or struct.unpack_from("<I", data, sbo)[0] != EROFS_MAGIC:
        return out
    out["type"] = "erofs"
    compat, bits, _, root2, inos = struct.unpack_from("<IBBHQ", data, sbo + 8)
    blocks, meta, xattr = struct.unpack_from("<III", data, sbo + 36)
    incompat = struct.unpack_from("<I", data, sbo + 80)[0]
    root = struct.unpack_from("<Q", data, sbo + 112)[0] if incompat & 0x80 else root2
    sb = {"magic": "0x%08x" % EROFS_MAGIC, "blocksize": 1 << bits, "blkszbits": bits, "inos": inos,
          "blocks": blocks, "rootNid": root, "metaBlkaddr": meta, "xattrBlkaddr": xattr,
          "featureCompat": "0x%x" % compat, "featureIncompat": "0x%x" % incompat}
    out["super"] = sb
    geom = {"blocksize": sb["blocksize"], "meta_blkaddr": meta}
    try:
        if not 9 <= bits <= 16:
            raise ValueError("block size 2^%d" % bits)
        rootino = _erofs_inode(data, geom, root)
        if rootino["mode"] & 0o170000 != 0o040000:
            raise ValueError("root inode %d is not a directory" % root)
        dirents = _erofs_data(data, geom, rootino, sb["blocksize"])
        if len(dirents) < 12:
            raise ValueError("root directory without entries")
        count = struct.unpack_from("<H", dirents, 8)[0] // 12
        ents = [struct.unpack_from("<QHBx", dirents, 12 * i) for i in range(count)]
        for i, (nid, nameoff, ftype) in enumerate(ents):
            end = ents[i + 1][1] if i + 1 < count else len(dirents)
            name = dirents[nameoff:end].split(b"\0", 1)[0].decode(errors="replace")
            if name in (".", ".."):
                continue
            f = {"name": name, "size": None, "type": {1: "file", 2: "dir", 7: "symlink"}.get(ftype, "other")}
            try:
                ino = _erofs_inode(data, geom, nid)
                f["size"] = ino["size"]
                if ftype == 1:
                    text = _erofs_data(data, geom, ino, EROFS_TEXT_LEN).split(b"\n", 1)[0]
                    f["text"] = "".join(chr(b) if 32 <= b < 127 else "." for b in text)
            except ValueError as e:
                out["error"] = out["error"] or str(e)
                if ftype == 1:
                    f["text"] = "(not readable)"
            out["files"].append(f)
    except (ValueError, struct.error) as e:
        out["error"] = str(e)
    return out


###
### Formatting
###

def cut(line, width=WIDTH):
    """Return LINE as printable ASCII, cut to WIDTH columns."""
    line = "".join(c if 32 <= ord(c) < 127 else "?" for c in line.expandtabs(4))
    return line[:width]


def title(text, stale=False, now=None, width=WIDTH, extra=""):
    """Return the title line: TEXT left, [stale] [EXTRA] HH:MM:SS right."""
    clock = time.strftime("%H:%M:%S", time.localtime(now if now is not None else time.time()))
    right = ("stale " if stale else "") + (extra + " " if extra else "") + clock
    text = text[:max(0, width - len(right))]
    return text + " " * max(0, (width - len(text) - len(right) - 1)) + right


def fit(lines, rows=CONTENT_ROWS):
    """Return LINES cut to ROWS lines.

    If the function cuts, the last line says how many lines are missing.
    """
    if len(lines) <= rows:
        return lines
    keep = lines[:rows - 1]
    return keep + ["... %d more" % (len(lines) - len(keep))]


def wrap_list(prefix, words, indent=None, width=WIDTH, sep=","):
    """Return PREFIX followed by WORDS, separated by SEP and wrapped at WIDTH.

    Continuation lines start at INDENT.
    """
    ind = " " * (len(prefix) if indent is None else indent)
    lines, cur = [], prefix
    for i, w in enumerate(words):
        piece = w + (sep if i < len(words) - 1 else "")
        fresh = cur in (prefix, ind)
        space = "" if fresh else " "
        if not fresh and len(cur) + len(space) + len(piece) > width:
            lines.append(cur)
            cur, space = ind, ""
        cur += space + piece
    lines.append(cur.rstrip())
    return lines


GREEN, YELLOW, RED, BOLD, RESET = "\033[32m", "\033[33m", "\033[31m", "\033[1m", "\033[0m"
_COLOR_WORDS = [
    (RED, r"\b(refused|Failed|ERROR|error|restarting|down|EACCES|failed)\b"),
    (YELLOW, r"\b(waiting|waits|Pending|releasing|stale|Exiting|attaching|detaching)\b"),
    (GREEN, r"\b(Ready|Running|ok|allocated|excl|share|exclusive|single-host|shared|attached)\b"),
]


def colorize(line):
    """Return LINE with the words of states colored (ANSI)."""
    for code, pattern in _COLOR_WORDS:
        line = re.sub(pattern, lambda m: code + m.group(0) + RESET, line)
    return line


def use_color(argv):
    if "--no-color" in argv or os.environ.get("NO_COLOR"):
        return False
    if "--color" in argv or os.environ.get("DEMO_COLOR") == "1":
        return True
    return sys.stdout.isatty() and os.environ.get("TERM", "dumb") != "dumb"
