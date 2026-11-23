// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTForeclosureDoesNotWaitForRootEvidence(t *testing.T) {
	s, repo := newPRTServiceMock()
	s.defaultBlock = model.DefaultBlock_Finalized
	app := prtForeclosedApp(1, 100)
	expectMarkForeclosed(repo, app, 100, repository.ForeclosureResult{Ready: true, Block: 100, Changed: 1}, nil)
	require.NoError(t, s.markForeclosedEpochs(t.Context(), app, 100, fixtureAdmission(app)))
	repo.AssertNotCalled(t, "ListEpochs", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	repo.AssertNotCalled(t, "GetTournament", mock.Anything, mock.Anything, mock.Anything)
	repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}

func TestRootLossCommitsBeforeUnavailableAcceptanceReceipt(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.epoch.ChainMachineHash = new(common.HexToHash("0xdead"))
	f.repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
		return req.ApplicationID == f.app.ID && req.Index == f.epoch.Index && req.ObservedBlock == 100
	})).Return(repository.EpochClaimResult{
		Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true,
	}, nil).Once()
	f.repo.On("ListEpochs", mock.Anything, f.app.IApplicationAddress.Hex(), mock.Anything, mock.Anything, false).
		Return([]*model.Epoch(nil), uint64(0), nil).Maybe()
	f.client.On("TransactionReceipt", mock.Anything, *f.epoch.AcceptedTransactionHash).Run(func(mock.Arguments) {
		require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
		require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
	}).Return(nil, ethereum.NotFound).Once()

	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.ErrorIs(t, err, ethereum.NotFound)
	require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
	require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
	require.Nil(t, f.epoch.ChainOutputsRoot)
	require.Equal(t, uint64(100), *f.epoch.AcceptedAtBlock)
}
