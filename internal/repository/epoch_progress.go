// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

var ErrEpochEvidenceConflict = errors.New("epoch observation conflicts with stored evidence")

type EpochEvent struct {
	Block           uint64
	TransactionHash common.Hash
}

// PRTStageWindow bounds the stage search of a Dave epoch that was accepted.
type PRTStageWindow struct {
	Index, From, Through uint64
	AcceptanceTx         common.Hash
}

// PRTEpochStage pairs the locator with the result in the verified stage event.
type PRTEpochStage struct {
	Index   uint64
	Event   EpochEvent
	Machine common.Hash
	Outputs common.Hash
}

// EpochSubmission identifies a missing locator that can be filled from a stored root join.
type EpochSubmission struct {
	Index uint64
	Event EpochEvent
}

// ClaimFact contains the result of a stage, an accept, or both in a counted A/Q range.
type ClaimFact struct {
	WindowEnd     uint64
	Machine       common.Hash
	Outputs       common.Hash
	Stage         *EpochEvent
	Acceptance    *EpochEvent
	ReplacedStage *EpochEvent
}

type CoveringClaimAcceptance struct {
	WindowEnd uint64
	EpochEvent
}

type PRTAcceptedResult struct {
	Machine common.Hash
	Outputs common.Hash
}

// SealedEpoch carries the inputs and acceptance evidence from the same Dave seal.
type SealedEpoch struct {
	Epoch          *model.Epoch
	Inputs         []*model.Input
	Acceptance     *EpochEvent
	AcceptedResult *PRTAcceptedResult
}

// SealAcceptanceConflict identifies the acceptance rejected by a Dave seal
// transaction. The caller can report it after the batch rolls back.
type SealAcceptanceConflict struct {
	EpochIndex uint64
	Acceptance EpochEvent
	Cause      error
}

func (c *SealAcceptanceConflict) Error() string {
	return fmt.Sprintf("accepting epoch %d in block %d (transaction %s): %v",
		c.EpochIndex, c.Acceptance.Block, c.Acceptance.TransactionHash, c.Cause)
}

func (c *SealAcceptanceConflict) Unwrap() error { return c.Cause }

type ForeclosureRequest struct {
	ApplicationID int64
	ObservedBlock uint64
	Deployment    *DeploymentAssessment
}

// ForeclosureWaitCause describes why the foreclosure statement skipped its update.
type ForeclosureWaitCause string

const (
	ForeclosureMissing             ForeclosureWaitCause = "foreclosure_missing"
	ForeclosureAheadOfObservation  ForeclosureWaitCause = "foreclosure_ahead_of_observation"
	ForeclosureApplicationDisabled ForeclosureWaitCause = "application_disabled"
	ForeclosureApplicationHealth   ForeclosureWaitCause = "application_health"
	ForeclosureObservationPolicy   ForeclosureWaitCause = "observation_policy"
	ForeclosureDeployment          ForeclosureWaitCause = "deployment_admission"
	ForeclosureInputCoverage       ForeclosureWaitCause = "input_coverage"
	ForeclosureConsensusCoverage   ForeclosureWaitCause = "consensus_coverage"
)

type ForeclosureResult struct {
	Ready             bool
	WaitCause         ForeclosureWaitCause
	ApplicationStatus model.ApplicationStatus
	Changed           int64
	Block             uint64
	TransactionHash   *common.Hash
	InputCoverage     uint64
	ConsensusCoverage uint64
}

type EpochClaimRequest struct {
	ApplicationID int64
	Index         uint64
	Reason        string
	ObservedBlock uint64
	Deployment    *DeploymentAssessment
	BackfillRoot  bool
	PRTStage      *PRTEpochStage
	PRTAcceptance *EpochEvent
}

type EpochClaimResult struct {
	Status              model.EpochStatus
	Changed             bool
	ApplicationDiverged bool
	Reason              string
}

type EpochProgressRepository interface {
	ListAcceptedPRTStageWindows(ctx context.Context, appID int64, head, fromIndex uint64) ([]PRTStageWindow, error)
	StorePRTEpochStage(ctx context.Context, appID int64, stage PRTEpochStage) error
	RefreshEpochStage(ctx context.Context, appID int64, index uint64, fact ClaimFact) error
	ReadCoveringClaimAcceptance(ctx context.Context, appID int64, from, head uint64) (*CoveringClaimAcceptance, error)
	StoreClaimFacts(ctx context.Context, applicationID int64, from, through uint64, facts []ClaimFact) error
	StoreEpochSubmission(ctx context.Context, appID int64, index uint64, event EpochEvent, deployment *DeploymentAssessment) error
	StorePRTChosenResult(ctx context.Context, deployment DeploymentAssessment,
		index uint64, acceptance EpochEvent, machine, outputs common.Hash) error
	FindRootJoinByCommitment(ctx context.Context, appID int64, index uint64, root common.Address,
		commitment, machine common.Hash, head uint64) (*EpochEvent, error)
	ListAcceptedPRTSubmissions(ctx context.Context, appID int64, head uint64) ([]EpochSubmission, error)
	ReconcileEpochClaim(ctx context.Context, request EpochClaimRequest) (EpochClaimResult, error)
	MarkForeclosedEpochs(ctx context.Context, request ForeclosureRequest) (ForeclosureResult, error)
}
