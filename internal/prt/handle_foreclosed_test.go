// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func prtForeclosedApp(id int64, block uint64) *model.Application {
	txHash := common.HexToHash("0xcafe")
	return &model.Application{
		ID: id, Name: "prt-app", IApplicationAddress: common.BigToAddress(common.Big1),
		ConsensusType: model.Consensus_PRT, Enabled: true, Status: model.ApplicationStatus_OK,
		ForecloseBlock: block, ForecloseTransaction: &txHash, LastEpochCheckBlock: block, LastInputCheckBlock: block,
	}
}

func expectMarkForeclosed(repo *prtRepositoryMock, app *model.Application, head uint64, generation int64,
	result repository.ForeclosureResult, err error,
) *mock.Call {
	identity := deploymentIdentity(app)
	return repo.On("MarkForeclosedEpochs", mock.Anything, repository.ForeclosureRequest{
		ApplicationID: app.ID, ObservedBlock: head, Deployment: &identity, ResetGeneration: generation,
	}).Return(result, err).Once()
}

func TestOrdinaryApplicationObservationDoesNotClassifyEpochsAsForeclosed(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.defaultBlock = model.DefaultBlock_Finalized
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, mock.Anything, false).
		Return([]*model.Epoch{}, uint64(0), nil).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100))
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, observerFacts(100)))
	f.repo.AssertNotCalled(t, "MarkForeclosedEpochs", mock.Anything, mock.Anything)
	f.repo.AssertExpectations(t)
}

func TestObserveRetainsTerminalApplicationStatus(t *testing.T) {
	for _, status := range []model.ApplicationStatus{
		model.ApplicationStatus_Failed, model.ApplicationStatus_Diverged, model.ApplicationStatus_Corrupted,
	} {
		t.Run(status.String(), func(t *testing.T) {
			f, client := tickFixture(t)
			f.app.Status = status
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, mock.Anything, false).
				Return([]*model.Epoch{}, uint64(0), nil)
			f.repo.publishedRoots = nil
			tickHead(client, 110)
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(110))
			require.NoError(t, f.d.observe(t.Context()))
			require.Equal(t, uint64(100), f.app.LastTournamentCheckBlock)
			require.Equal(t, status, f.app.Status)
			require.Empty(t, f.repo.windows)
			require.Empty(t, f.backend.published)
		})
	}
}

func TestMarkForeclosedEpochsWaitsForObservationCoverage(t *testing.T) {
	for _, tc := range []struct {
		name              string
		input, seal, head uint64
	}{
		{"newer saved foreclosure", 100, 100, 99},
		{"input backfill incomplete", 99, 100, 100},
		{"seal backfill incomplete", 100, 99, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo := newPRTServiceMock()
			s.defaultBlock = model.DefaultBlock_Finalized
			app := prtForeclosedApp(1, 100)
			app.LastInputCheckBlock, app.LastEpochCheckBlock = tc.input, tc.seal
			var logs bytes.Buffer
			s.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			expectMarkForeclosed(repo, app, tc.head, 1, repository.ForeclosureResult{
				Block: 100, InputCoverage: tc.input, ConsensusCoverage: tc.seal,
			}, nil)
			require.NoError(t, s.markForeclosedEpochs(t.Context(), app, tc.head, 1))
			require.Contains(t, logs.String(), "Waiting to classify foreclosed epochs")
			require.NotContains(t, logs.String(), "Marked unaccepted epochs foreclosed")
			repo.AssertExpectations(t)
		})
	}
}

func TestMarkForeclosedEpochsPropagatesStorageErrors(t *testing.T) {
	for _, fault := range []error{errors.New("classification failed"), repository.ErrLockTimeout, repository.ErrNotFound} {
		t.Run(fault.Error(), func(t *testing.T) {
			s, repo := newPRTServiceMock()
			s.defaultBlock = model.DefaultBlock_Finalized
			app := prtForeclosedApp(1, 100)
			expectMarkForeclosed(repo, app, 120, 1, repository.ForeclosureResult{}, fault)
			require.ErrorIs(t, s.markForeclosedEpochs(t.Context(), app, 120, 1), fault)
			require.Equal(t, model.ApplicationStatus_OK, app.Status)
			repo.AssertExpectations(t)
		})
	}
}
