// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

// DeploymentIdentity binds an assessment to the application configuration it read.
type DeploymentIdentity struct {
	ApplicationID      int64
	ApplicationAddress common.Address
	ConsensusAddress   common.Address
	// An application with no registered step gives zero. The conditional
	// writers reject that identity when it differs from the immutable registration column.
	PRTRootLog2Step uint64
}

func NewDeploymentIdentity(app *model.Application) DeploymentIdentity {
	key := DeploymentIdentity{
		ApplicationID: app.ID, ApplicationAddress: app.IApplicationAddress, ConsensusAddress: app.IConsensusAddress,
	}
	if app.PRTRootLog2Step != nil {
		key.PRTRootLog2Step = *app.PRTRootLog2Step
	}
	return key
}

var ErrDaveInputSourceChanged = errors.New("registered input source changed")

// DaveInputSource contains the registration fields used by both PRT input scans.
type DaveInputSource struct {
	DeploymentIdentity
	InputBox  common.Address
	ScanFloor uint64
}

func NewDaveInputSource(app *model.Application) DaveInputSource {
	return DaveInputSource{DeploymentIdentity: NewDeploymentIdentity(app), InputBox: app.IInputBoxAddress, ScanFloor: app.IInputBoxBlock}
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
	// GetSentryCompletionState verifies this proof only for the exact stop epoch.
	StopProofVerified bool
}

type DeploymentRepository interface {
	MarkAssessedPRTCorrupted(context.Context, DeploymentAssessment, string) error
	StoreDisputeDeploymentVerification(context.Context, DisputeDeploymentVerification) error
	RecordRegistrationMismatch(context.Context, DaveInputSource, uint64, string) error
	DeleteRegistrationMismatch(context.Context, DaveInputSource) error
	GetDeploymentCompletionState(context.Context, DeploymentIdentity, uint64) (*DeploymentCompletionState, error)
	GetSentryCompletionState(context.Context, DeploymentIdentity, uint64) (*DeploymentCompletionState, error)
}
