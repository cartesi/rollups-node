// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"errors"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRetiredRootDoesNotHideLaterStaging(t *testing.T) {
	for _, mode := range []string{testRecoveredRootMode, testReaderRootMode, testForeignRootMode} {
		for _, invalid := range []bool{false, true} {
			name := mode + "/healthy"
			if invalid {
				name = mode + "/IOR"
			}
			t.Run(name, func(t *testing.T) {
				f := newObserverCheckpointFixture(t)
				var logs bytes.Buffer
				f.s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
				f.app.LastTournamentCheckBlock = 90
				epoch := checkpointEpoch(0, "0x100")
				if invalid {
					epoch.CalculatedOutputsRoot = new(common.HexToHash("0xdecaf"))
				}
				f.epochs(epoch)
				root := resultBoundaryTournament(f, epoch, *epoch.Commitment)
				root.Snapshot.AsOfBlock = 90
				root.Snapshot.FinishedAtBlock = 80
				root.Allowance = 70
				root.Snapshot.Standing = model.TournamentStandingRootWinner
				root.Snapshot.AcceptsJoins = false
				root.Snapshot.WinnerCommitment = epoch.Commitment
				root.CreationEvent = &model.TournamentCreationEvent{BlockNumber: 10}
				root.Snapshot.BondRecovery.Disposition = model.BondDispositionRecovered
				setCompletedRootTestMode(f.s, root, mode)
				if f.s.submissionEnabled {
					f.client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).
						Return(&types.Header{Number: big.NewInt(100)}, nil).Once()
				}
				require.True(t, f.s.tournamentObservationComplete(root, 90, 100))
				if f.s.submissionEnabled {
					f.factory.On("CreateTournamentAdapter", root.Address).
						Return(nil, errors.New("closure descriptor unavailable")).Maybe()
				}
				f.repo.storedTournaments = []*model.Tournament{root}
				f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), root.Address.Hex()).Return(root, nil)
				f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything,
					repository.Pagination{}, false).Return([]*model.Commitment{}, uint64(0), nil).Once()
				snapshot := resultTestSnapshot(epoch, true)
				snapshot.sealed.StagingBlockNumber = 100
				f.expectResultBoundarySnapshot(epoch, snapshot, 100)
				f.consensus.On("GetCurrentSealedEpoch", protectionOpts(observerFacts(100))).Return(snapshot.sealed, nil).Once()

				require.NoError(t, f.s.observeApplication(t.Context(), f.app, observerFacts(100)))
				if !f.s.submissionEnabled {
					f.factory.AssertNotCalled(t, "CreateTournamentAdapter", root.Address)
				}
				require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
				require.Nil(t, epoch.StagedAtBlock)
				require.Equal(t, uint64(90), root.Snapshot.AsOfBlock, "an immutable root needs no new tournament scan")
				records := prtIORRecords(t, &logs, stagedIORCondition)
				if invalid {
					require.Len(t, records, 1, "a retired tournament cannot hide external staging of a computed IOR epoch")
					require.Equal(t, "ERROR", records[0]["level"])
					require.Equal(t, epoch.TxBufferDataBlock.Hex(), records[0]["declared_outputs_root"])
					require.Equal(t, epoch.CalculatedOutputsRoot.Hex(), records[0]["calculated_outputs_root"])
				} else {
					require.Empty(t, records)
				}
				require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			})
		}
	}
}

func TestRetiredRootDoesNotHideLaterAcceptance(t *testing.T) {
	for _, mode := range []string{testRecoveredRootMode, testReaderRootMode, testForeignRootMode} {
		t.Run(mode, func(t *testing.T) {
			f := newAcceptanceReceiptFixture(t)
			root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
				StartInstant: f.epoch.LastBlock, Allowance: 70,
				Snapshot: model.TournamentSnapshot{AsOfBlock: 90, FinishedAtBlock: 80,
					Standing: model.TournamentStandingRootWinner, WinnerCommitment: f.epoch.Commitment}}
			root.CreationEvent = &model.TournamentCreationEvent{BlockNumber: 10}
			root.Snapshot.BondRecovery.Disposition = model.BondDispositionRecovered
			setCompletedRootTestMode(f.service, root, mode)
			require.True(t, f.service.tournamentObservationComplete(root, 90, 100))
			f.expectReceipt()
			f.expectAcceptance()

			err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
			require.NoError(t, err)

			require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
			require.Equal(t, uint64(90), root.Snapshot.AsOfBlock)

		})
	}
}
