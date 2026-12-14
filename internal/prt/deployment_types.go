// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type deploymentState string

const (
	deploymentNone       deploymentState = "none"
	deploymentCompatible deploymentState = "compatible"
	deploymentGeneration deploymentState = "mismatch"
	deploymentTable      deploymentState = "noncanonical_table"
)

type deploymentCause string

const (
	deploymentCauseNone                    deploymentCause = "none"
	deploymentCauseStaticShape             deploymentCause = "static_shape"
	deploymentCauseMarchID                 deploymentCause = "marchid"
	deploymentCausePristine                deploymentCause = "pristine_hash"
	deploymentCauseCount                   deploymentCause = "level_count"
	deploymentCauseGeometry                deploymentCause = "geometry"
	deploymentCauseComplete                deploymentCause = "complete"
	deploymentCauseEmpty                   deploymentCause = "empty_return"
	deploymentCauseApplicationLinkMismatch deploymentCause = "application_link_mismatch"
	deploymentCauseIdentityInvalid         deploymentCause = "advancer_identity_invalid"
	deploymentCauseIdentityReadUnavailable deploymentCause = "advancer_identity_read_unavailable"
)

// DeploymentParameters retains every field in the factory's static alpha.6 tuple.
// The three budgets are EVM block counts, rather than wall-clock durations.
type DeploymentParameters struct {
	Levels           uint64
	Log2Step         uint64
	Height           uint64
	ResponseBudget   uint64
	CommitmentBudget uint64
	MaxAllowance     uint64
}

// DeploymentCallEvidence identifies a malformed response without retaining unbounded bytes.
type DeploymentCallEvidence struct {
	Target       common.Address
	Selector     [4]byte
	HasLevel     bool
	Level        uint64
	ReturnLength uint64
	ReturnHash   common.Hash
}

// DeploymentEvidence contains facts from one explicit block hash, including partial successful reads.
type DeploymentEvidence struct {
	Head      txsender.BlockRef
	Consensus common.Address

	FactoryKnown bool
	Factory      common.Address
	Alpha6Shape  bool
	Transition   common.Address
	MarchID      uint64
	Pristine     common.Hash
	Count        uint64
	Rows         []DeploymentParameters
	Malformed    *DeploymentCallEvidence
	Candidate    deploymentState
	Cause        deploymentCause
}

type deploymentSnapshot struct {
	// The profile is compatible and its block was validated before the write failed.
	CompatibleVerificationWritePending bool

	State      deploymentState
	Cause      deploymentCause
	Evidence   DeploymentEvidence
	Admission  *repository.DeploymentAssessment
	Measured   model.AdvancerMachineIdentity
	LastNotice time.Time
	Recheck    bool
}
