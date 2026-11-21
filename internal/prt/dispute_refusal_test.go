// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestInconclusiveDeploymentRefusalWaitsInScanAndHeldAction(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	// The registered deployment changed between the observer's assessment and this read.
	f.repo.deploymentCompletion = func(context.Context, repository.DeploymentIdentity, uint64) (
		*repository.DeploymentCompletionState, error) {
		return nil, repository.ErrNoUpdate
	}

	// Fresh scan path.
	_, scanErr := f.d.scanDisputeCandidates(t.Context(), f.block, f.chainRef(100), []*model.Application{f.app})
	scanLogs := logs.String()

	// Held-action path for a defense of the same application.
	held := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Kind: defendDispute,
		Epoch: f.epoch.Index, Target: *f.epoch.TournamentAddress}
	_, eligibility, decideErr := f.d.decide(t.Context(), f.block, held, f.d.observedFacts)
	require.Equal(t, txsender.ProtocolWait, eligibility)
	require.ErrorIs(t, decideErr, errProtocolWait)
	// One translation: the scan must classify the same refusal as a wait, too.
	require.NoError(t, scanErr)
	require.NotContains(t, scanLogs, "prt_tournament_evidence_incomplete")
}

func TestConclusiveDeploymentRefusalReleasesLeafReservation(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentGeneration)
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)

	_, scanErr := f.d.scanDisputeCandidates(t.Context(), f.block, f.chainRef(100), []*model.Application{f.app})

	scope := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Epoch: f.epoch.Index,
		Kind: defendDispute, Target: *f.epoch.TournamentAddress, Match: common.HexToHash("0x99")}
	f.d.disputeReservations = map[actionID]disputeReservation{scope: {
		from: 0, opensAt: f.block.Number, exclusive: f.block.Number + 40, sendBlocks: 1}}
	reserved, err := f.d.disputeReserves(t.Context(), f.block, actionID{}, 0, func(actionID) bool { return false })

	require.NoError(t, scanErr)
	require.False(t, reserved, "a conclusive refusal releases the signer for untimed work")
	require.NoError(t, err)
	require.Empty(t, f.d.disputeReservations)
}
