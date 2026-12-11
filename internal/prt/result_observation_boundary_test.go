// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"errors"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"log/slog"
	"math/big"
	"testing"
)

func TestResultWritesWaitForTournamentObservation(t *testing.T) {
	for _, staged := range []bool{false, true} {
		name := "false final state"
		if staged {
			name = "matching result is staged"
		}
		t.Run(name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.app.LastEpochCheckBlock = 99
			epoch := checkpointEpoch(0, "0x100")
			epoch.HtifTohostDataBlock[16] = 31
			var logs bytes.Buffer
			f.s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			winner := *epoch.Commitment
			if !staged {
				winner = common.HexToHash("0xbad")
			}
			tournament := resultBoundaryTournament(f, epoch, winner)
			snapshot := resultTestSnapshot(epoch, staged)
			snapshot.stage.WinnerCommitment = winner
			if !staged {
				snapshot.stage.WinnerPostEpochMachineStateHash = common.HexToHash("0xdead")
			}
			observed := resultTestSnapshot(epoch, false)
			observed.stage.IsFinished = false
			observed.stage.WinnerCommitment = common.Hash{}
			observed.stage.WinnerPostEpochMachineStateHash = common.Hash{}
			if staged {
				snapshot.sealed.StagingBlockNumber = 100
			}
			var writeCoverage []uint64
			for _, head := range []uint64{99, 99, 100} {
				verdict := repository.EpochClaimResult{}
				if head == 100 && !staged {
					verdict = repository.EpochClaimResult{Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true}
				}
				expectPRTVerdict(f.repo, f.app, epoch, head, verdict, nil).Run(func(mock.Arguments) {
					if verdict.Changed {
						require.Equal(t, snapshot.stage.WinnerPostEpochMachineStateHash, *tournament.Snapshot.FinalStateHash)
						writeCoverage = append(writeCoverage, f.app.LastTournamentCheckBlock)
					}
				})
			}
			f.expectResultBoundaryWindow(epoch, tournament, 99)
			f.expectResultBoundarySnapshot(epoch, observed, 99)

			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(99), epoch)
			require.NoError(t, f.s.delivery.observeApplication(t.Context(), f.app, observerFacts(99)))
			require.Equal(t, uint64(99), f.app.LastTournamentCheckBlock, "the older window must still publish successfully")
			require.Equal(t, uint64(99), tournament.Snapshot.AsOfBlock)
			require.Equal(t, model.TournamentStandingAwaitingClosure, tournament.Snapshot.Standing)
			require.Empty(t, writeCoverage, "a newer configured result must not change persistent local state")
			require.Empty(t, prtIORRecords(t, &logs, stagedIORCondition))
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
			require.Nil(t, epoch.StagedAtBlock)

			// No-work at the same observation boundary is not evidence that the
			// configured result has become durable.
			f.epochs(epoch)
			f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), tournament.Address.Hex()).
				Return(tournament, nil).Twice()
			f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
				Return([]*model.Commitment{{Commitment: winner, FinalStateHash: *epoch.MachineHash}}, uint64(1), nil).Once()
			f.expectResultBoundarySnapshot(epoch, observed, 99)
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(99), epoch)
			require.NoError(t, f.s.delivery.observeApplication(t.Context(), f.app, observerFacts(99)))
			require.Empty(t, writeCoverage)

			f.app.LastEpochCheckBlock = 100
			f.expectResultBoundaryWindowForState(epoch, tournament, 100, snapshot.stage.WinnerPostEpochMachineStateHash)
			f.expectResultBoundarySnapshot(epoch, snapshot, 100)
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(100), epoch)
			if !staged {
				expectStoredProtection(t, f.repo, f.app, epoch)
			}
			require.NoError(t, f.s.delivery.observeApplication(t.Context(), f.app, observerFacts(100)))
			require.Nil(t, epoch.StagedAtBlock)
			if staged {
				require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
				require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
				require.Empty(t, writeCoverage)
				require.Len(t, prtIORRecords(t, &logs, stagedIORCondition), 1)
			} else {
				require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
				require.Equal(t, model.EpochStatus_ClaimLost, epoch.Status)
				require.Equal(t, []uint64{100}, writeCoverage)
			}
			require.Equal(t, uint64(100), tournament.Snapshot.AsOfBlock)
			require.Equal(t, &winner, tournament.Snapshot.WinnerCommitment)
			require.Nil(t, f.s.delivery.sender, "observation never needs a publication owner")
			f.client.AssertNotCalled(t, "BlockNumber", mock.Anything)
		})
	}
}

func resultBoundaryTournament(f *observerCheckpointFixture, epoch *model.Epoch, winner common.Hash) *model.Tournament {
	return &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: epoch.Index, Address: *epoch.TournamentAddress,
		MaxLevel: 1, Height: 1, Kind: model.TournamentKindLeaf, StartInstant: epoch.LastBlock, Allowance: 90,
		Snapshot: model.TournamentSnapshot{AsOfBlock: f.app.LastTournamentCheckBlock,
			Standing: model.TournamentStandingAwaitingClosure, AcceptsJoins: true, Candidate: &winner,
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionTournamentRunning}},
	}
}

func (f *observerCheckpointFixture) expectResultBoundarySnapshot(epoch *model.Epoch, snapshot daveConsensusSnapshot, head uint64) {
	f.t.Helper()
	opts := mock.MatchedBy(resultCallOptsAtBlock(head))
	f.consensus.On("GetCurrentSealedEpoch", opts).Return(snapshot.sealed, nil).Once()
	f.consensus.On("CanStageTournamentResult", opts).Return(snapshot.stage, nil).Once()
	f.consensus.On("CanAcceptStagedTournamentResult", opts).Return(snapshot.accept, nil).Once()
	f.repo.On("GetEpoch", mock.Anything, f.app.IApplicationAddress.Hex(), epoch.Index).Return(epoch, nil).Once()
}

func (f *observerCheckpointFixture) expectResultBoundaryWindow(epoch *model.Epoch, tournament *model.Tournament, head uint64) {
	f.t.Helper()
	f.expectResultBoundaryWindowForState(epoch, tournament, head, *epoch.MachineHash)
}

func (f *observerCheckpointFixture) expectResultBoundaryWindowForState(
	epoch *model.Epoch, tournament *model.Tournament, head uint64, finalState common.Hash,
) {
	f.t.Helper()
	f.epochs(epoch)
	opts := mock.MatchedBy(resultCallOptsAtBlock(head))
	f.consensus.On("TournamentLevelCount", opts).Return(uint64(1), nil).Once()
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), tournament.Address.Hex()).
		Return(tournament, nil).Once()
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", tournament.Address).Return(adapter, nil).Once()
	adapter.On("Descriptor", opts).Return(TournamentDescriptor{BaseCycle: new(big.Int), Height: tournament.Height,
		Kind: tournament.Kind, StartInstant: tournament.StartInstant, Allowance: tournament.Allowance}, nil).Once()
	standing := TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true,
		HasCandidate: true, Candidate: *tournament.Snapshot.Candidate}
	if head >= 100 {
		standing.State, standing.AcceptsJoins = model.TournamentStandingRootWinner, false
		standing.FinalState, standing.FinishedAt = finalState, 100
	}
	adapter.On("Standing", opts).Return(standing, nil).Once()
	expectTournamentAuxiliaryReads(adapter, opts, RootLevel, standing.State)
	previous := f.app.LastTournamentCheckBlock
	adapter.On("RetrieveAllEvents", mock.Anything, mock.MatchedBy(func(opts TournamentEventQuery) bool {
		return opts.Start == previous+1 && opts.End == head
	})).Return(&TournamentEvents{}, nil).Once()
	counts := zeroStructuralEventCounts()
	counts.CommitmentJoined.SetUint64(1)
	f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{
		tournament.Address: {StandingChanged: 1, CommitmentJoined: 1},
	}
	adapter.On("StructuralEventCounts", opts).Return(counts, nil).Once()
	address := tournament.Address.Hex()
	commitment := &model.Commitment{ApplicationID: f.app.ID, EpochIndex: epoch.Index, TournamentAddress: tournament.Address,
		Commitment: standing.Candidate, FinalStateHash: finalState, BlockNumber: 20}
	commitmentReads := 1
	if epoch.Status == model.EpochStatus_ClaimComputed {
		commitmentReads++
	}
	f.repo.On("ListCommitments", mock.Anything, f.app.Name,
		repository.CommitmentFilter{EpochIndex: &epoch.Index, TournamentAddress: &address}, repository.Pagination{}, false).
		Return([]*model.Commitment{commitment}, uint64(1), nil).Times(commitmentReads)
	f.repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &epoch.Index, TournamentAddress: &address}, repository.Pagination{}, false).
		Return([]*model.Match{}, uint64(0), nil).Once()
	adapter.On("CommitmentStanding", opts, [32]byte(commitment.Commitment)).
		Return(CommitmentStanding{Joined: true, FinalState: commitment.FinalStateHash, ClockAllowance: 80}, nil).Once()
	statusBeforePublication := epoch.Status
	applicationStatusBeforePublication := f.app.Status
	f.repo.On("StoreTournamentInterval", mock.Anything, f.app.ID, mock.Anything, head).
		Run(func(args mock.Arguments) {
			batches := args.Get(2).([]*repository.TournamentEventBatch)
			require.Len(f.t, batches, 1)
			require.Equal(f.t, applicationStatusBeforePublication, f.app.Status)
			require.Equal(f.t, statusBeforePublication, epoch.Status)
			*tournament = *batches[0].Tournament
		}).Return(nil).Once()
	f.t.Cleanup(func() { adapter.AssertExpectations(f.t) })
}

func TestVerifiedAcceptanceWithSubmittedEvidenceContinuesBeforeTournamentCoverage(t *testing.T) {
	f := newAcceptanceReceiptFixture(t)
	f.app.LastTournamentCheckBlock = 99
	f.expectReceipt()
	f.expectAcceptance()

	err := f.service.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, f.epoch.Status)
	require.Equal(t, uint64(99), f.app.LastTournamentCheckBlock)
	require.Equal(t, *f.epoch.TxBufferDataBlock, *f.epoch.ChainOutputsRoot)
	f.repo.AssertNotCalled(t, "GetTournament", mock.Anything, mock.Anything, mock.Anything)
}

func TestResultWindowPublicationFailureCannotWriteProtocolResult(t *testing.T) {
	f := newDeliveryIntervalFixture(t)
	failure := errors.New("database connection lost during window publication")
	f.repo.windowError = failure
	view := resultTestSnapshot(f.epoch, false)
	opts := mock.MatchedBy(resultCallOptsAtBlock(100))
	f.consensus.On("GetCurrentSealedEpoch", opts).Return(view.sealed, nil).Once()
	f.consensus.On("CanStageTournamentResult", opts).Return(view.stage, nil).Once()
	f.consensus.On("CanAcceptStagedTournamentResult", opts).Return(view.accept, nil).Once()
	f.checkpoint.epochs(f.epoch)
	f.levels(1)
	f.checkpoint.tournament(f.epoch, *f.epoch.TournamentAddress, 0, 1, 90, 100, &TournamentEvents{}, nil)
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, f.facts, f.epoch)
	require.ErrorIs(t, f.d.observeApplication(t.Context(), f.app, f.facts), failure)
	require.Equal(t, uint64(50), f.app.LastTournamentCheckBlock)
	require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
	require.Nil(t, f.epoch.StagedAtBlock)

	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	f.consensus.AssertNumberOfCalls(t, "GetCurrentSealedEpoch", 2)
}
