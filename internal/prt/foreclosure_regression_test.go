// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTFactsAtForeclosureDoNotHideLocalVerdict(t *testing.T) {
	for _, status := range []model.ApplicationStatus{model.ApplicationStatus_OK, model.ApplicationStatus_Diverged} {
		t.Run(status.String(), func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			f.service.defaultBlock = model.DefaultBlock_Finalized
			f.app.Status, f.app.ForecloseBlock = status, 100
			f.expectReceipt()
			f.expectAcceptance()
			expectMarkForeclosed(f.repo, f.app, 100, repository.ForeclosureResult{Ready: true, Block: 100}, nil)
			require.NoError(t, f.service.markForeclosedEpochs(t.Context(), f.app, 100, fixtureAdmission(f.app)))
			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
			require.Equal(t, status, f.app.Status)
		})
	}
}

func TestPRTForeclosedEpochCanStillRecordRootLoss(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.AcceptedAtBlock = nil
	f.epoch.AcceptedTransactionHash = nil
	f.epoch.ChainMachineHash = new(common.HexToHash("0xbad"))
	f.epoch.Foreclosed = true
	f.app.ForecloseBlock, f.app.Status = 100, model.ApplicationStatus_Diverged
	f.repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
		return req.Index == f.epoch.Index && req.ApplicationID == f.app.ID
	})).Return(repository.EpochClaimResult{Changed: true, Status: model.EpochStatus_ClaimLost}, nil).Once()

	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 101, false)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
	require.True(t, f.epoch.Foreclosed)
	require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
	f.client.AssertNotCalled(t, "TransactionReceipt", mock.Anything, mock.Anything)
}

func TestPRTCertifiedSiblingRootVerdictSurvivesSealAndReceiptFailures(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.defaultBlock = model.DefaultBlock_Finalized
	f.app.ForecloseBlock = 100
	earlier, later := checkpointEpoch(0, "0x100"), checkpointEpoch(1, "0x101")
	earlier.AcceptedAtBlock = new(uint64(99))
	earlier.AcceptedTransactionHash = new(common.HexToHash("0xabc"))
	later.ChainMachineHash = new(common.HexToHash("0xbad"))
	for _, epoch := range []*model.Epoch{earlier, later} {
		f.repo.storedTournaments = append(f.repo.storedTournaments, &model.Tournament{
			ApplicationID: f.app.ID, EpochIndex: epoch.Index, Address: *epoch.TournamentAddress,
			StartInstant: epoch.LastBlock, Allowance: 300,
			Snapshot: model.TournamentSnapshot{AsOfBlock: 100},
		})
	}
	f.epochs(earlier, later)
	facts := observerFacts(100)
	sealErr := errors.New("current sealed epoch unavailable")
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, earlier, later).
		Return(CurrentSealedEpoch{}, sealErr)
	expectMarkForeclosed(f.repo, f.app, facts.Number, repository.ForeclosureResult{Ready: true, Block: 100}, nil)
	f.repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
		return req.Index == earlier.Index && req.ObservedBlock == facts.Number && !req.BackfillRoot
	})).Return(repository.EpochClaimResult{}, nil).Once()
	f.client.On("TransactionReceipt", mock.Anything, *earlier.AcceptedTransactionHash).Return(nil, ethereum.NotFound).Once()
	f.repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
		return req.Index == later.Index && req.ObservedBlock == facts.Number && !req.BackfillRoot
	})).Return(repository.EpochClaimResult{
		Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true,
	}, nil).Once()
	expectStoredProtection(t, f.repo, f.app)

	err := f.s.observeApplication(t.Context(), f.app, facts)
	require.ErrorIs(t, err, sealErr)
	require.ErrorIs(t, err, ethereum.NotFound)
	require.Equal(t, model.EpochStatus_ClaimComputed, earlier.Status)
	require.Equal(t, model.EpochStatus_ClaimLost, later.Status)
	require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
	require.Nil(t, earlier.ChainOutputsRoot)
	require.Equal(t, uint64(99), *earlier.AcceptedAtBlock)
	f.consensus.AssertNotCalled(t, "CanStageTournamentResult", mock.Anything)
}
