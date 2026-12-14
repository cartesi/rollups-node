// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"log/slog"
	"math/big"
	"testing"
)

func TestProvisionalStagingClockRefreshKeepsMatchingPRTResult(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe} {
		for _, replacement := range []uint64{9, 11} {
			t.Run(policy.String()+new(big.Int).SetUint64(replacement).String(), func(t *testing.T) {
				f := newDeliveryFixture(t)
				f.d.defaultBlock = policy
				f.epoch.HtifTohostDataBlock[16] = 31
				var logs bytes.Buffer
				f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				view := resultTestSnapshot(f.epoch, true)
				view.sealed.StagingBlockNumber = replacement

				require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, resultTestObservation(f.epoch, view)))
				require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
				require.Nil(t, f.epoch.StagedAtBlock)
				records := prtIORRecords(t, &logs, stagedIORCondition)
				require.Len(t, records, 1)
				require.Equal(t, float64(replacement), records[0]["staged_at_block"])
				f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				f.repo.AssertExpectations(t)
			})
		}
	}
}

func TestInconsistentConsensusSnapshotDoesNotPublishObservation(t *testing.T) {
	f := newDeliveryFixture(t)
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	view := resultTestSnapshot(f.epoch, false)
	view.stage.EpochNumber++
	f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(view.sealed, nil).Once()
	f.consensus.On("CanStageTournamentResult", mock.Anything).Return(view.stage, nil).Once()
	f.consensus.On("CanAcceptStagedTournamentResult", mock.Anything).Return(view.accept, nil).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100), f.epoch)
	err := f.d.observeApplication(t.Context(), f.app, observerFacts(100))
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
	f.repo.AssertNotCalled(t, "StoreTournamentInterval", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
