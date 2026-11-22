// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"log/slog"
	"strconv"
	"testing"
)

func TestInconsistentStageReadinessRetriesWithoutChangingEpochProgress(t *testing.T) {
	for _, test := range inconsistentConsensusViews() {
		t.Run(test.name, func(t *testing.T) {
			f, _ := tickFixture(t)
			var output bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&output, nil))
			f.epoch.HtifTohostDataBlock[16] = 31
			root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
				StartInstant: f.epoch.LastBlock, Snapshot: model.TournamentSnapshot{AsOfBlock: 105}}
			f.repo.storedTournaments = []*model.Tournament{root}
			f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
				Return([]*model.Epoch{f.epoch}, uint64(1), nil).Times(6)
			view := resultTestSnapshot(f.epoch, true)
			test.mutate(&view)
			f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(view.sealed, nil).Times(6)
			f.consensus.On("CanStageTournamentResult", mock.Anything).Return(view.stage, nil).Times(6)
			f.consensus.On("CanAcceptStagedTournamentResult", mock.Anything).Return(view.accept, nil).Times(6)
			ready := f.d.Ready()
			for _, head := range []uint64{101, 101, 102, 103, 104, 105} {
				expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(head), f.epoch)
				err := f.d.observeApplication(t.Context(), f.app, observerFacts(head))
				require.ErrorContains(t, err, test.want)
				require.Equal(t, ready, f.d.Ready())
				require.Empty(t, f.d.observationFailures, "readiness faults leave tournament interval health independent")
				require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
				require.Nil(t, f.epoch.StagedAtBlock)
			}
			require.Empty(t, prtIORRecords(t, &output, stagedIORCondition))
			require.Empty(t, f.repo.windows)
			require.Empty(t, f.backend.published)
			require.Equal(t, uint64(100), f.app.LastTournamentCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			f.repo.AssertExpectations(t)
			f.consensus.AssertExpectations(t)
		})
	}
}

func TestFinalizedPRTStageUsesCurrentPinnedClock(t *testing.T) {
	for _, block := range []uint64{9, 11} {
		t.Run(strconv.FormatUint(block, 10), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.d.defaultBlock = model.DefaultBlock_Finalized
			var output bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&output, nil))
			f.epoch.HtifTohostDataBlock[16] = 31
			view := resultTestSnapshot(f.epoch, true)
			view.sealed.StagingBlockNumber = block
			require.NoError(t, f.d.recordTournamentResult(t.Context(), f.app, f.epoch, view, resultTestObservation(f.epoch, view)))
			records := prtIORRecords(t, &output, stagedIORCondition)
			require.Len(t, records, 1)
			require.Equal(t, float64(block), records[0]["staged_at_block"])
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			require.Nil(t, f.epoch.StagedAtBlock)
		})
	}
}
