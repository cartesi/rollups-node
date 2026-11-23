// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"encoding/json"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

// DeploymentIdentity binds an assessment to the application configuration it read.
type DeploymentIdentity struct {
	ApplicationID      int64
	ApplicationAddress common.Address
	ConsensusAddress   common.Address
}

func NewDeploymentIdentity(app *model.Application) DeploymentIdentity {
	return DeploymentIdentity{
		ApplicationID: app.ID, ApplicationAddress: app.IApplicationAddress, ConsensusAddress: app.IConsensusAddress,
	}
}

type DeploymentAssessment struct {
	Identity        DeploymentIdentity
	MachineIdentity json.RawMessage
}

type DisputeDeploymentVerification struct {
	DeploymentAssessment
	Block  uint64
	Result model.VerificationResult
	Cause  *string
}

// DeploymentCompletionState contains one fresh, closed, read-only RR snapshot.
type DeploymentCompletionState struct {
	Completion      *EpochCompletionState
	MachineIdentity json.RawMessage
}

type DeploymentRepository interface {
	MarkAssessedPRTCorrupted(context.Context, DeploymentAssessment, string) error
	StoreDisputeDeploymentVerification(context.Context, DisputeDeploymentVerification) error
	GetDeploymentCompletionState(context.Context, DeploymentIdentity, uint64) (*DeploymentCompletionState, error)
}
