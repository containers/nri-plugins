// Copyright The NRI Plugins Authors. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package leases

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"
	cdiSpecs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
	"github.com/containers/nri-plugins/pkg/cxl/api"
)

// A LeaseClaim is a claim on the lease device "lease" of cxl.nri.io. The
// driver prepares it for the containers that reference it. OpenClaim
// creates <data dir>/leases/<uid>/cxl.sock and <data dir>/lease-fs/<uid>.
// cxl.nri.io writes the CDI device lease-<uid> with the CDIEdits. They
// bind-mount three things into the containers. The socket directory goes
// to /run/cxl. The lease-fs directory goes read-only as a slave mount to
// /run/cxl/fs, where the device's driver binds the filesystems of fs
// leases, and they appear in the running containers. The cxl-request CLI
// goes to /usr/local/bin.
//
// Identity: the record state.LeaseClaim. UID is the claim UID, which also
// names the socket directory and the CDI device. Namespace and Name are
// the claim's.
//
// States: state.LeaseClaimState. CLOSED and REMOVING have no record. The
// removal of the directories of a claim that is not in the store goes
// through them in memory (removeClaimDirs, with the claim's entry in
// removing while it runs). The claim is REMOVING after the lease-fs
// directory is gone, while the socket directory is removed.
//
// Transitions: state.LeaseClaimTable defines them, and applyClaim runs
// them.
//
// Invariants: a lease claim that is OPEN or CLOSING has its socket
// listened, except for a short window after a commit that failed or ended
// late. The next reconcile listens again on an OPEN claim without a socket
// (listenAgain), and CloseClaim of a claim without a record stops a
// socket that a late removal left. The broker removes the directories of
// a claim without a record, unless a bind is mounted in its lease-fs
// directory. Then it removes them when its last lease is released or in a
// later sweep.
//
// Persistence: the record lives only in the store. The broker commits it
// before it starts the socket and the CDI device. It commits the record's
// removal before the socket stops (closed) and the CDI device goes. Lease
// claims survive a reboot because kubelet prepares them again. If the
// store is lost, the broker keeps every directory.
//
// Locks and waits: the store's commits order the changes. The kubelet
// plugin helper serializes the Prepares and Unprepares, so OpenClaim and
// CloseClaim never run at the same time. The broker's mutex guards the
// sockets, but not the removal of the directories. The
// broker waits for a removal in progress of a claim's directories, and it
// does not start the claim's socket meanwhile. CloseClaim waits up to
// Timeouts.Close for the claim's leases.

const (
	// leaseDirName is the directory in the plugin data directory that
	// holds the lease claims' socket directories.
	leaseDirName = "leases"
	// leaseSocketName is the socket in a lease claim's directory.
	leaseSocketName = "cxl.sock"
	// leaseSocketTmpDirName is the directory in the plugin data directory
	// where the broker creates the sockets before it renames them into the
	// claims' directories. No container has this directory.
	leaseSocketTmpDirName = ".lease-sockets"
	// leaseFsDirName is the directory in the plugin data directory that
	// holds the lease claims' lease-fs directories. Only the plugin writes
	// them, and containers have them read-only.
	leaseFsDirName = "lease-fs"
	// leaseFsMountPoint is the mount point of api.FSDir in a lease claim's
	// socket directory. It is the directory that runc would create.
	leaseFsMountPoint = "fs"
	// leaseContainerDir is the container directory where the lease claim's
	// directory is mounted. It is the directory of api.DefaultSocket.
	leaseContainerDir = "/run/cxl"
	// leaseCLIContainerPath is the container path where the CLI is
	// mounted.
	leaseCLIContainerPath = "/usr/local/bin/cxl-request"
	// selinuxContainerFileLabel lets container processes use the socket
	// directory on SELinux hosts. The broker sets it on a best-effort basis
	// and other hosts ignore it.
	selinuxContainerFileLabel = "system_u:object_r:container_file_t:s0"
)

// leaseDir returns the lease claim's host directory.
func (b *Broker) leaseDir(claimUID string) string {
	return filepath.Join(b.opts.DataDir, leaseDirName, claimUID)
}

// LeaseFsRoot returns the directory in the plugin data directory dataDir
// that holds the lease claims' lease-fs directories.
func LeaseFsRoot(dataDir string) string {
	return filepath.Join(dataDir, leaseFsDirName)
}

// leaseFsDir returns the host directory for the mounts of the lease
// claim's fs leases.
func (b *Broker) leaseFsDir(claimUID string) string {
	return filepath.Join(LeaseFsRoot(b.opts.DataDir), claimUID)
}

// hasPod tells whether the pod with the uid is one of the lease claim's
// pods.
func hasPod(c *state.LeaseClaim, uid string) bool {
	return slices.ContainsFunc(c.Pods, func(p state.PodRef) bool { return p.UID == uid })
}

// reservedPods returns the pods in the claim's reservedFor.
func reservedPods(claim *resourcev1.ResourceClaim) []state.PodRef {
	var pods []state.PodRef
	for _, c := range claim.Status.ReservedFor {
		if c.Resource == "pods" && c.APIGroup == "" {
			pods = append(pods, state.PodRef{Namespace: claim.Namespace, Name: c.Name, UID: string(c.UID)})
		}
	}
	return pods
}

// OpenClaim records a claim on the lease device and starts its socket. If
// the claim is already open, OpenClaim updates its pods from the claim's
// reservedFor.
func (b *Broker) OpenClaim(claim *resourcev1.ResourceClaim) error {
	uid := string(claim.UID)
	var lc state.LeaseClaim
	err := b.commit(func(r *state.Records) error {
		cur := r.LeaseClaim(uid)
		if cur == nil {
			r.LeaseClaims = append(r.LeaseClaims, state.LeaseClaim{UID: uid, State: state.LeaseClaimNone})
			cur = &r.LeaseClaims[len(r.LeaseClaims)-1]
		}
		was := cur.State
		cur.Namespace, cur.Name, cur.Pods = claim.Namespace, claim.Name, reservedPods(claim)
		if !applyClaim(cur, state.LeaseClaimOpen, state.TriggerPrepare) {
			return fmt.Errorf("lease claim %s is %s", uid, was)
		}
		lc = cur.Clone()
		return nil
	})
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.listen(uid); err != nil {
		return err
	}
	klog.Infof("lease broker: claim %s/%s (%s): lease socket %s for pods %v",
		claim.Namespace, claim.Name, uid, filepath.Join(b.leaseDir(uid), leaseSocketName), lc.Pods)
	return nil
}

// recoverClaims starts the sockets of the stored lease claims at the
// start. It listens on an OPEN claim and on a CLOSING claim whose close a
// stop cut. It logs a failed listen, and an open claim then stays
// OPEN_NO_LISTENER until kubelet prepares it again. A CLOSING claim stays
// CLOSING, so it takes no new leases, and waits for kubelet's Unprepare
// retry.
func (b *Broker) recoverClaims() {
	r := b.records()
	to := map[string]state.LeaseClaimState{}
	b.mu.Lock()
	for i := range r.LeaseClaims {
		lc := &r.LeaseClaims[i]
		to[lc.UID] = state.LeaseClaimOpen
		if lc.State == state.LeaseClaimClosing {
			to[lc.UID] = state.LeaseClaimClosing
		}
		if err := b.listen(lc.UID); err != nil {
			klog.Errorf("lease broker: lease claim %s: %v", lc.UID, err)
			if to[lc.UID] != state.LeaseClaimClosing {
				to[lc.UID] = state.LeaseClaimOpenNoListener
			}
		}
	}
	b.mu.Unlock()
	if len(to) == 0 {
		return
	}
	b.change(func(r *state.Records) {
		for uid, next := range to {
			if lc := r.LeaseClaim(uid); lc != nil {
				applyClaim(lc, next, state.TriggerRecover)
			}
		}
	})
}

// CloseClaim releases every lease of a lease claim. It waits up to
// Timeouts.Close until the leases' NUMA nodes are revoked and the deletion
// of their companions is requested. Then it stops the socket and removes
// the claim and its directories. It removes a lease-fs directory that has
// a mount in it later. The broker removes the leases when their companions
// are gone. A timeout is an error, and kubelet retries the Unprepare. An
// unknown claim is not an error.
func (b *Broker) CloseClaim(ctx context.Context, uid string) error {
	if b.records().LeaseClaim(uid) == nil {
		// a socket left by a removal committed after its wait ended
		b.mu.Lock()
		b.stopListening(uid)
		b.mu.Unlock()
		return nil
	}
	var ns, name string
	err := b.commit(func(r *state.Records) error {
		if lc := r.LeaseClaim(uid); lc != nil {
			ns, name = lc.Namespace, lc.Name
			applyClaim(lc, state.LeaseClaimClosing, state.TriggerUnprepare)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var ids []string
	for _, l := range leasesOf(b.records(), uid) {
		ids = append(ids, l.ID)
	}
	for _, id := range ids {
		b.startRelease(id, "lease claim unprepared (pod done)", state.TriggerUnprepare)
	}
	ctx, cancel := context.WithTimeout(ctx, b.t.Close)
	defer cancel()
	remaining := func() int {
		n := 0
		for _, l := range leasesOf(b.records(), uid) {
			if !l.DeletionRequested {
				n++
			}
		}
		return n
	}
	if err := b.waitFor(ctx, func() bool { return remaining() == 0 }); err != nil {
		return fmt.Errorf("claim %s/%s: still releasing %d leases, retry", ns, name, remaining())
	}
	switch closed, err := b.closed(uid); {
	case err != nil:
		return err
	case !closed:
		return fmt.Errorf("claim %s/%s: prepared again while it was closed, retry", ns, name)
	}
	sock := filepath.Join(b.leaseDir(uid), leaseSocketName)
	err = os.Remove(sock)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if left := b.removeClaimDirs(uid, state.TriggerUnprepare); len(left) > 0 {
		klog.Infof("lease broker: claim %s/%s (%s): left %v, removed later", ns, name, uid, left)
	}
	klog.Infof("lease broker: claim %s/%s (%s): lease socket closed", ns, name, uid)
	return err
}

// closed removes the record of a closing lease claim and then stops its
// socket. It reports whether the claim is closed. The answer is false if
// someone opened the claim again meanwhile, or if the commit failed. It
// also returns the commit's error.
func (b *Broker) closed(uid string) (bool, error) {
	closed := true
	err := b.commit(func(r *state.Records) error {
		lc := r.LeaseClaim(uid)
		switch {
		case lc == nil:
		case !applyClaim(lc, state.LeaseClaimClosed, state.TriggerUnprepare):
			closed = false
		default:
			r.LeaseClaims = slices.DeleteFunc(r.LeaseClaims, func(c state.LeaseClaim) bool { return c.UID == uid })
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !closed || b.records().LeaseClaim(uid) != nil {
		return false, nil
	}
	b.stopListening(uid)
	return true, nil
}

// stopListening stops the lease claim's socket. It closes the listener, so
// the socket accepts no new connection, and the open connections
// (closeConnsLocked), so their requests end. It drops the claim's request
// bucket and warning counts. The caller must hold b.mu.
func (b *Broker) stopListening(uid string) {
	if l := b.listeners[uid]; l != nil {
		_ = l.Close()
		delete(b.listeners, uid)
	}
	b.closeConnsLocked(uid)
	delete(b.requests, uid)
	delete(b.warnings, uid)
}

// removeClaimDirs removes the directories of a lease claim that is not in
// the store, and it returns the paths that are left. It removes
// lease-fs/<uid> first (removeFsDir, with os.Remove only). When that
// directory is gone, it removes the entries of leases/<uid> by name, and
// then the directory. The entries can include whatever a container wrote
// into its /run/cxl before the read-only mount. The removal never follows
// a symlink. While a bind is in lease-fs/<uid>, leases/<uid> stays with
// the mount point of api.FSDir in it, because an rmdir of that mount point
// would detach the bind lazily in a container that is still running.
// Nothing is mounted below leases/<uid> in the driver's mount namespace.
// The caller must not hold b.mu, because removing what a container wrote
// may take long. The claim's socket does not start meanwhile (listen). If
// another removal of the claim's directories is in progress, it waits for
// it and then decides again.
func (b *Broker) removeClaimDirs(uid string, trigger state.Trigger) []string {
	b.mu.Lock()
	for {
		if b.records().LeaseClaim(uid) != nil {
			b.mu.Unlock()
			return nil
		}
		busy, ok := b.removing[uid]
		if !ok {
			break
		}
		b.mu.Unlock()
		<-busy
		b.mu.Lock()
	}
	done := make(chan struct{})
	b.removing[uid] = done
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.removing, uid)
		close(done)
		b.mu.Unlock()
	}()
	if !b.removeFsDir(uid) {
		return []string{b.leaseFsDir(uid)}
	}
	gone := &state.LeaseClaim{UID: uid, State: state.LeaseClaimClosed}
	applyClaim(gone, state.LeaseClaimRemoving, trigger)
	dir := b.leaseDir(uid)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		applyClaim(gone, state.LeaseClaimNone, trigger)
		return nil
	}
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for _, e := range entries {
		// RemoveAll removes a symlink itself, never its target
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	if err := errors.Join(errs...); err == nil {
		err = os.Remove(dir)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			applyClaim(gone, state.LeaseClaimNone, trigger)
			return nil
		}
		errs = append(errs, err)
	}
	klog.Warningf("lease broker: removing %s: %v", dir, errors.Join(errs...))
	return []string{dir}
}

// removeFsDir removes the lease claim's lease-fs directory and its
// entries. It keeps the entries that are mount points or have mounts below
// them, and then it keeps the directory too. It reports whether the
// directory is gone and logs errors.
func (b *Broker) removeFsDir(uid string) bool {
	dir := b.leaseFsDir(uid)
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return true
	case err != nil:
		klog.Errorf("lease broker: %v", err)
		return false
	}
	mounts, err := b.opts.MountPoints()
	if err != nil {
		klog.Errorf("lease broker: not removing %s: %v", dir, err)
		return false
	}
	left := 0
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if mountedAtOrBelow(mounts, p) {
			klog.V(3).Infof("lease broker: %s is mounted, keeping it and %s", p, dir)
			left++
			continue
		}
		// os.Remove only: RemoveAll could descend into a mount
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Warningf("lease broker: removing %s: %v", p, err)
			left++
		}
	}
	if left > 0 {
		return false
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		klog.Warningf("lease broker: removing %s: %v", dir, err)
		return false
	}
	klog.V(3).Infof("lease broker: removed %s", dir)
	return true
}

// mountedAtOrBelow tells whether p or a path below p is one of the mount
// points.
func mountedAtOrBelow(mounts []string, p string) bool {
	for _, t := range mounts {
		if t == p || strings.HasPrefix(t, p+"/") {
			return true
		}
	}
	return false
}

// sweepFsDirs removes the lease-fs and socket directories of lease claims
// that are not in the store (removeClaimDirs). If the store is lost, the
// node's lease claims are unknown, so it removes nothing. The caller must
// not hold b.mu.
func (b *Broker) sweepFsDirs(trigger state.Trigger) {
	if b.st.Lost() != nil {
		klog.V(3).Infof("lease broker: the lease table was not decoded, keeping the directories of lease claims")
		return
	}
	r := b.records()
	var uids []string
	seen := map[string]bool{}
	for _, root := range []string{LeaseFsRoot(b.opts.DataDir), filepath.Join(b.opts.DataDir, leaseDirName)} {
		entries, err := os.ReadDir(root)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			klog.Errorf("lease broker: %v", err)
		}
		for _, e := range entries {
			uid := e.Name()
			if !e.IsDir() || seen[uid] || r.LeaseClaim(uid) != nil {
				continue
			}
			seen[uid] = true
			uids = append(uids, uid)
		}
	}
	for _, uid := range uids {
		b.removeClaimDirs(uid, trigger)
	}
}

// listen starts the lease claim's socket if it is not running, and it
// creates the directories of the claim's fs leases. It fails if the broker
// is stopping. The caller must hold b.mu.
func (b *Broker) listen(uid string) error {
	switch {
	case b.listeners[uid] != nil:
		return nil
	case b.ctx.Err() != nil:
		return errors.New("the lease broker is stopping")
	}
	if _, ok := b.removing[uid]; ok {
		return fmt.Errorf("the directories of lease claim %s are being removed, retry", uid)
	}
	dir := b.leaseDir(uid)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0755); err != nil {
		return err
	}
	if err := b.makeFsDirs(uid); err != nil {
		return err
	}
	// The broker makes the socket and sets its mode where no container
	// can replace it with a symlink. Then it renames the socket into the
	// claim's directory, which containers could write before the
	// read-only mount. The rename replaces whatever is at the path and
	// follows nothing.
	tmpDir := filepath.Join(b.opts.DataDir, leaseSocketTmpDirName)
	if err := os.MkdirAll(tmpDir, 0700); err != nil {
		return err
	}
	tmp := filepath.Join(tmpDir, uid+".sock")
	_ = os.Remove(tmp)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: tmp, Net: "unix"})
	if err != nil {
		return fmt.Errorf("listening on %s: %w", tmp, err)
	}
	// CloseClaim removes the socket explicitly, because a driver that
	// stops must leave the path to the next instance.
	l.SetUnlinkOnClose(false)
	sock := filepath.Join(dir, leaseSocketName)
	if err := os.Chmod(tmp, 0666); err != nil {
		_ = l.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, sock); err != nil {
		_ = l.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("placing the lease socket %s: %w", sock, err)
	}
	SELinuxLabel(dir, sock)
	b.listeners[uid] = l
	b.wg.Add(1)
	go b.accept(uid, l)
	return nil
}

// makeFsDirs creates the mount point of api.FSDir in the socket directory
// of the lease claim uid, and the claim's lease-fs directory.
func (b *Broker) makeFsDirs(uid string) error {
	fsDir := b.leaseFsDir(uid)
	mp := filepath.Join(b.leaseDir(uid), leaseFsMountPoint)
	if err := mkdirNoFollow(mp); err != nil {
		return err
	}
	if err := os.MkdirAll(fsDir, 0755); err != nil {
		return err
	}
	if err := os.Chmod(fsDir, 0755); err != nil {
		return err
	}
	SELinuxLabel(mp, fsDir)
	return nil
}

// mkdirNoFollow makes p a directory of mode 0755 in a directory that a
// container may write. It first removes whatever else is at p, such as a
// symlink or a file, and it sets the mode on the directory opened without
// following a symlink.
func mkdirNoFollow(p string) error {
	if fi, err := os.Lstat(p); err == nil && !fi.IsDir() {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	if err := os.Mkdir(p, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("opening %s: %w", p, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fchmod(fd, 0755); err != nil {
		return fmt.Errorf("chmod %s: %w", p, err)
	}
	return nil
}

// SELinuxLabel labels the paths for containers if SELinux is enabled. It
// only logs errors.
func SELinuxLabel(paths ...string) {
	if _, err := os.Stat("/sys/fs/selinux/enforce"); err != nil {
		return
	}
	for _, p := range paths {
		if err := unix.Lsetxattr(p, "security.selinux", []byte(selinuxContainerFileLabel), 0); err != nil {
			klog.Warningf("lease broker: cannot label %s %s: %v", p, selinuxContainerFileLabel, err)
		}
	}
}

// CDIEdits returns the container edits of the CDI device of the lease
// claim claimUID. They mount the claim's socket directory, its lease-fs
// directory and the CLI.
func (b *Broker) CDIEdits(claimUID string) cdiSpecs.ContainerEdits {
	edits := cdiSpecs.ContainerEdits{
		Env: []string{api.SocketEnv + "=" + api.DefaultSocket},
		// read-only, because connect(2) needs write access to the socket
		// only and the containers never write the host directory
		Mounts: []*cdiSpecs.Mount{{
			HostPath:      b.leaseDir(claimUID),
			ContainerPath: leaseContainerDir,
			Type:          "bind",
			Options:       []string{"rbind", "ro"},
		}},
	}
	edits.Mounts = append(edits.Mounts, &cdiSpecs.Mount{
		HostPath:      b.leaseFsDir(claimUID),
		ContainerPath: api.FSDir,
		Type:          "bind",
		Options:       []string{"rbind", "ro", "rslave"},
	})
	// A missing bind mount source fails the container creation, so the
	// broker mounts the CLI only if it exists. The socket works without it.
	if b.opts.CLI != "" {
		if _, err := os.Stat(b.opts.CLI); err == nil {
			edits.Mounts = append(edits.Mounts, &cdiSpecs.Mount{
				HostPath:      b.opts.CLI,
				ContainerPath: leaseCLIContainerPath,
				Type:          "bind",
				Options:       []string{"bind", "ro"},
			})
		} else {
			klog.Warningf("lease broker: cxl-request CLI %s not mounted into containers: %v", b.opts.CLI, err)
		}
	}
	return edits
}
