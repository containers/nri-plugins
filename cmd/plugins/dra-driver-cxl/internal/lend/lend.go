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

// Package lend has the types that the DRA drivers and the lease broker
// exchange about the companion claims of leases and the claims on the
// lease device.
package lend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	resourcev1 "k8s.io/api/resource/v1"
	cdiSpecs "tags.cncf.io/container-device-interface/specs-go"

	"github.com/containers/nri-plugins/cmd/plugins/dra-driver-cxl/internal/state"
)

// Companion is the lend of a companion claim: the lease and its requester,
// the NUMA nodes lent and the lease binds, as the results of the claim give
// them.
type Companion struct {
	Lease     string
	Pod       state.PodRef
	Container string
	NUMANodes []int // lent NUMA nodes
	// FSDir is the host directory of the mounts of the fs leases of the
	// lease claim, "" for other leases.
	FSDir string
	// Name is the mount point of an fs lease in FSDir.
	Name string
	// Mounts are the host paths of the binds of the node mounts of the fs
	// devices in FSDir.
	Mounts []string
}

// LeaseHooks is what a driver tells the lease broker about companion
// claims. The driver calls the hooks in a Prepare or an Unprepare, so they
// must not call back into the driver.
type LeaseHooks interface {
	// OnLending checks that the claim is the companion of the lease,
	// marks the lease Lending and returns the lend of the lease's
	// container (without nodes). An error fails the Prepare.
	OnLending(id string, claim *resourcev1.ResourceClaim) (*Companion, error)
	// OnPrepared marks the lease Ready with the prepared memdevs of the
	// companion claim, of the source.
	OnPrepared(id string, source state.Source, devs []state.DeviceInfo)
	// OnLendFailed records a lend error (kubelet retries the Prepare).
	OnLendFailed(id string, err error)
	// OnReleasing is called when the companion claim is unprepared.
	OnReleasing(id string)
}

// SpecHasher is the part of the hooks that returns the spec hash of a
// lease's companion claim, as the hooks recorded it when they made the
// claim. The hash is "" for none, and then nothing is compared. first tells
// whether the lease waits for its first Prepare (CREATING or PENDING).
type SpecHasher interface {
	CompanionSpecHash(lease string) (hash string, first bool)
}

// PreparedStepper is the part of the hooks that gives OnPrepared as a change
// of the records. The driver commits that change together with the PREPARED
// state of the companion claim's preparation.
type PreparedStepper interface {
	// PreparedStep returns the change of the records that OnPrepared makes
	// for the lease, and a function to run after its commit.
	PreparedStep(id string, source state.Source, devs []state.DeviceInfo) (step func(r *state.Records), after func())
}

// LeaseClaims is what cxl.nri.io needs from the lease broker for claims on
// the lease device.
type LeaseClaims interface {
	// OpenClaim records the claim and starts its socket. Idempotent.
	OpenClaim(claim *resourcev1.ResourceClaim) error
	// CloseClaim releases every lease of the claim, waits (bounded) until
	// their nodes are revoked and the deletion of their companions is
	// requested, then stops the socket and removes the directories.
	// Unknown claims are not an error.
	CloseClaim(ctx context.Context, uid string) error
	// CDIEdits returns the container edits of the CDI device of the
	// claim: its socket directory, its lease-fs directory and the CLI.
	CDIEdits(uid string) cdiSpecs.ContainerEdits
}

// ErrLendingUnavailable is the error of a lend without NRI.
var ErrLendingUnavailable = errors.New("lending unavailable: NRI not connected")

// SpecHash returns the hash of the spec of a claim: the SHA-256 of its
// JSON.
func SpecHash(spec *resourcev1.ResourceClaimSpec) string {
	data, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
