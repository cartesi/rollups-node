// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/lmittmann/tint"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDaveSealFinalityStopsTournamentObservation(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "matching seal"
		if mismatch {
			name = "different seal bounds"
		}
		t.Run(name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.defaultBlock = model.DefaultBlock_Finalized
			epoch := checkpointEpoch(0, "0x100")
			facts := observerFacts(100)
			f.epochs(epoch)
			root := resultBoundaryTournament(f, epoch, *epoch.Commitment)
			f.repo.storedTournaments = []*model.Tournament{root}
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, epoch)
			if mismatch {
				// The mocked seal retains the original bound.
				epoch.InputIndexUpperBound++
			}

			header := &types.Header{Number: big.NewInt(100)}
			conflict := types.CopyHeader(header)
			conflict.Extra = []byte("different finalized hash")
			f.client = &ethClientMock{}
			f.s.client = f.client
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(conflict, nil).Once()
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Maybe().Run(func(mock.Arguments) {
				t.Fatal("the tournament scan rechecked the invalidated observation block")
			})

			err := f.s.observeApplication(t.Context(), f.app, facts)
			require.ErrorIs(t, err, txsender.ErrFinality)
			require.True(t, f.s.publicationStopped())
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
			require.Equal(t, uint64(50), root.Snapshot.AsOfBlock)
			f.repo.AssertNumberOfCalls(t, "UpdateApplicationStatus", 0)
			f.repo.AssertNumberOfCalls(t, "StoreTournamentInterval", 0)
		})
	}
}

func TestDaveLossFinalityContradictionStopsApplicationObservation(t *testing.T) {
	for _, acceptedResult := range []bool{false, true} {
		name := "root result"
		if acceptedResult {
			name = "accepted result"
		}
		t.Run(name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.defaultBlock = model.DefaultBlock_Finalized
			facts := observerFacts(100)
			f.s.observerFacts = facts
			var logs, textLogs bytes.Buffer
			f.s.Logger = slog.New(slog.NewMultiHandler(
				slog.NewJSONHandler(&logs, nil), tint.NewTextHandler(&textLogs, &tint.Options{NoColor: true}),
			))

			accepted := checkpointEpoch(0, "0x100")
			accepted.Status = model.EpochStatus_ClaimAccepted
			accepted.AcceptedAtBlock = new(uint64(90))
			accepted.AcceptedTransactionHash = new(common.HexToHash("0x90"))
			loss := checkpointEpoch(1, "0x200")
			machine := common.HexToHash("0xbad")
			loss.ChainMachineHash = &machine
			if acceptedResult {
				loss.AcceptedAtBlock = new(uint64(99))
				loss.AcceptedTransactionHash = new(common.HexToHash("0x99"))
				loss.ChainOutputsRoot = loss.TxBufferDataBlock
				loss.HtifTohostDataBlock[16] = 31
			}
			f.epochs(accepted, loss)
			for _, epoch := range []*model.Epoch{accepted, loss} {
				f.repo.storedTournaments = append(f.repo.storedTournaments, &model.Tournament{
					ApplicationID: f.app.ID, EpochIndex: epoch.Index, Address: *epoch.TournamentAddress,
					Snapshot: model.TournamentSnapshot{AsOfBlock: facts.Number},
				})
			}
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, accepted, loss)
			f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), loss.TournamentAddress.Hex()).
				Return(nil, nil).Once()
			view := resultTestSnapshot(loss, false)
			view.stage.WinnerPostEpochMachineStateHash = machine
			f.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil).Once()
			f.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Once()
			f.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Once()
			expectStoredProtection(t, f.repo, f.app)

			header := &types.Header{Number: big.NewInt(100)}
			conflict := types.CopyHeader(header)
			conflict.Extra = []byte("changed after the verdict")
			f.client = &ethClientMock{}
			f.s.client = f.client
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
			expectPRTVerdict(f.repo, f.app, loss, facts.Number, repository.EpochClaimResult{
				Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true,
				Reason: "the chain chose a different machine hash",
			}, nil).Run(func(mock.Arguments) {
				f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(conflict, nil).Once()
			})
			f.repo.On("FindRootJoinByCommitment", mock.Anything, f.app.ID, loss.Index, *loss.TournamentAddress,
				*loss.Commitment, *loss.MachineHash, facts.Number).Return(nil, nil).Maybe()
			f.repo.On("ListAcceptedPRTSubmissions", mock.Anything, f.app.ID, facts.Number).Return(nil, nil).Maybe()

			err := f.s.observeApplication(t.Context(), f.app, facts)
			require.ErrorIs(t, err, txsender.ErrFinality)
			require.True(t, f.s.publicationStopped())
			require.Equal(t, model.EpochStatus_ClaimLost, loss.Status)
			require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
			require.Contains(t, logs.String(), "epoch_claim_lost")
			if acceptedResult {
				require.Len(t, prtIORRecords(t, &logs, "ior_inputs_finalized"), 1)
				require.Contains(t, textLogs.String(), "accepted_at_block=99 accepted_transaction="+loss.AcceptedTransactionHash.Hex())
			} else {
				require.Contains(t, textLogs.String(), "accepted_at_block=<nil> accepted_transaction=<nil>")
			}
			f.consensus.AssertNumberOfCalls(t, "GetCurrentSealedEpoch", 2)
			f.repo.AssertNumberOfCalls(t, "FindRootJoinByCommitment", 0)
			f.repo.AssertNumberOfCalls(t, "ListAcceptedPRTSubmissions", 0)
			f.repo.AssertNumberOfCalls(t, "StoreEpochSubmission", 0)
		})
	}
}

func TestProtectionReportsMidIntervalFinalityInSameObserverPass(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.defaultBlock = model.DefaultBlock_Finalized
	var output bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&output, nil))
	second := *f.app
	second.ID++
	second.Name = "second application"
	second.IApplicationAddress = common.HexToAddress("0x991")
	second.IConsensusAddress = common.HexToAddress("0x992")
	f.repo.deploymentRows[second.ID] = model.DeploymentAdmissionState{ApplicationID: second.ID}
	secondConsensus := newCompatibleDaveConsensusAdapterMock(second.IConsensusAddress)
	f.factory.On("CreateDaveConsensusAdapter", second.IConsensusAddress).Return(secondConsensus, nil).Once()

	header := &types.Header{Number: big.NewInt(100)}
	conflict := types.CopyHeader(header)
	conflict.Extra = []byte("changed after interval reads")
	client := &ethClientMock{}
	f.client, f.s.client = client, client
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).Return(header, nil).Once()
	checks := 0
	intervalRead := false
	client.On("HeaderByNumber", mock.Anything, big.NewInt(100)).Return(func(context.Context, *big.Int) *types.Header {
		checks++
		if !intervalRead {
			return header
		}
		return conflict
	}, nil)
	facts := txsender.BlockRef{Number: 100, Hash: header.Hash()}
	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
	f.repo.On("GetApplicationIDBoundary", mock.Anything, filter).Return(second.ID, nil).Once()
	f.repo.On("ListApplicationsByID", mock.Anything, filter, int64(0), second.ID, deliveryApplicationPageSize).
		Return([]*model.Application{f.app, &second}, nil).Maybe()

	firstEpoch, secondEpoch := checkpointEpoch(0, "0x111"), checkpointEpoch(1, "0x222")
	secondEpoch.ApplicationID = second.ID
	require.True(t, protectionLocallyReady(firstEpoch))
	require.True(t, protectionLocallyReady(secondEpoch))
	firstRoot := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: firstEpoch.Index,
		Address: *firstEpoch.TournamentAddress, StartInstant: firstEpoch.LastBlock, Allowance: 300,
		Snapshot: model.TournamentSnapshot{AsOfBlock: 100}}
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), firstRoot.Address.Hex()).Return(firstRoot, nil).Maybe()
	secondFixture := &observerCheckpointFixture{t: t, s: f.s, repo: f.repo, factory: f.factory,
		consensus: secondConsensus, client: client, app: &second}
	secondRoot := secondFixture.tournament(secondEpoch, *secondEpoch.TournamentAddress, 0, 1, 90, 100, &TournamentEvents{}, nil)
	for _, creation := range f.factory.ExpectedCalls {
		if creation.Method != "CreateTournamentAdapter" {
			continue
		}
		adapter := creation.ReturnArguments.Get(0).(*tournamentAdapterMock)
		for _, call := range adapter.ExpectedCalls {
			if call.Method == "RetrieveAllEvents" {
				call.Run(func(mock.Arguments) { intervalRead = true })
			}
		}
	}
	f.repo.On("GetTournament", mock.Anything, second.IApplicationAddress.Hex(), secondRoot.Address.Hex()).Return(secondRoot, nil).Maybe()

	for i, item := range []struct {
		app       *model.Application
		epoch     *model.Epoch
		root      *model.Tournament
		consensus *daveConsensusAdapterMock
	}{{f.app, firstEpoch, firstRoot, f.consensus}, {&second, secondEpoch, secondRoot, secondConsensus}} {
		f.repo.On("ListEpochs", mock.Anything, item.app.Name,
			repository.EpochFilter{HasTournament: new(true)}, repository.Pagination{}, false).
			Return([]*model.Epoch{item.epoch}, uint64(1), nil).Once()
		f.repo.On("ListTournaments", mock.Anything, item.app.Name, repository.TournamentFilter{}, repository.Pagination{}, false).
			Return([]*model.Tournament{item.root}, uint64(1), nil).Once()
		f.repo.On("GetEpoch", mock.Anything, item.app.IApplicationAddress.Hex(), item.epoch.Index).Return(item.epoch, nil).Maybe()
		view := resultTestSnapshot(item.epoch, false)
		if i == 0 {
			view.stage.IsFinished = false
			view.stage.WinnerCommitment, view.stage.WinnerPostEpochMachineStateHash = common.Hash{}, common.Hash{}
		}
		item.consensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(view.sealed, nil)
		if i == 0 {
			item.consensus.On("CanStageTournamentResult", protectionOpts(facts)).Return(view.stage, nil).Once()
			item.consensus.On("CanAcceptStagedTournamentResult", protectionOpts(facts)).Return(view.accept, nil).Once()
		}
		if i == 1 {
			item.consensus.On("TournamentLevelCount", protectionOpts(facts)).Return(uint64(1), nil).Once()
		}
		adapter := &tournamentAdapterMock{}
		call := f.factory.On("CreateTournamentAdapter", *item.epoch.TournamentAddress).Return(adapter, nil).Once()
		f.factory.ExpectedCalls = append([]*mock.Call{call}, f.factory.ExpectedCalls[:len(f.factory.ExpectedCalls)-1]...)
		adapter.On("Descriptor", protectionOpts(facts)).Return(TournamentDescriptor{
			StartInstant: item.epoch.LastBlock, Allowance: item.root.Allowance}, nil).Once()
		t.Cleanup(func() { adapter.AssertExpectations(t) })
		// Keep diagnostic reads optional so the alert assertions detect an omitted scan.
		f.repo.On("ListEpochs", mock.Anything, item.app.IApplicationAddress.Hex(), repository.EpochFilter{
			HasTournament: new(true), Status: model.NonTerminalEpochStatuses()}, repository.Pagination{}, false).
			Return([]*model.Epoch{item.epoch}, uint64(1), nil).Maybe()
	}

	require.True(t, f.s.Ready())
	err := f.s.observe(t.Context())
	require.ErrorIs(t, err, txsender.ErrFinality)
	require.True(t, f.s.publicationStopped())
	require.False(t, f.s.Ready())
	require.True(t, intervalRead, "contradiction must occur after interval reads")
	require.GreaterOrEqual(t, checks, 3)
	require.Empty(t, f.repo.committedTournaments)
	require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
	require.Equal(t, model.ApplicationStatus_OK, second.Status)
	require.Equal(t, uint64(50), f.app.LastTournamentCheckBlock)
	require.Equal(t, uint64(50), second.LastTournamentCheckBlock)
	require.NotContains(t, output.String(), "PRT sealed epoch is not locally ready")
	require.Equal(t, 2, strings.Count(output.String(), "PRT protection stopped"), "this observer call must report both ready apps")
	require.Contains(t, output.String(), "application=prt-app")
	require.Contains(t, output.String(), "root_tournament="+firstRoot.Address.Hex())
	require.Contains(t, output.String(), "root_tournament="+secondRoot.Address.Hex())
	require.Contains(t, output.String(), "join_close_block=310")
	require.Contains(t, output.String(), "join_close_block=10")
	secondConsensus.AssertExpectations(t)
}

func TestObserverFinalityStopsVisitingTournaments(t *testing.T) {
	ordinaryErr := errors.New("tournament header temporarily unavailable")
	header := &types.Header{Number: big.NewInt(100)}
	conflict := types.CopyHeader(header)
	conflict.Extra = []byte("contradiction during tournament recheck")
	for _, test := range []struct {
		name       string
		recheck    *types.Header
		recheckErr error
		wantErr    error
	}{
		{name: "finality contradiction", recheck: conflict, wantErr: txsender.ErrFinality},
		{name: "ordinary error", recheckErr: ordinaryErr, wantErr: ordinaryErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.defaultBlock = model.DefaultBlock_Finalized
			facts := observerFacts(100)
			first, second := checkpointEpoch(0, "0x100"), checkpointEpoch(1, "0x200")
			firstRoot := f.tournament(first, *first.TournamentAddress, 0, 1, 90, facts.Number, &TournamentEvents{}, nil)
			f.consensus.On("TournamentLevelCount", protectionOpts(facts)).Return(uint64(1), nil).Once()
			f.client = &ethClientMock{}
			f.s.client = f.client
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(test.recheck, test.recheckErr).Once()

			if errors.Is(test.wantErr, txsender.ErrFinality) {
				secondRoot := &model.Tournament{
					ApplicationID: f.app.ID, EpochIndex: second.Index, Address: *second.TournamentAddress, MaxLevel: 1,
					StartInstant: second.LastBlock, Kind: model.TournamentKindLeaf,
					Snapshot: model.TournamentSnapshot{AsOfBlock: firstRoot.Snapshot.AsOfBlock},
				}
				f.repo.storedTournaments = append(f.repo.storedTournaments, secondRoot)
				f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), secondRoot.Address.Hex()).
					Return(secondRoot, nil).Maybe().Run(func(mock.Arguments) {
					t.Fatal("the observer visited a second tournament after the finality contradiction")
				})
			} else {
				secondRoot := f.tournament(second, *second.TournamentAddress, 0, 1, 95, facts.Number, &TournamentEvents{}, nil)
				f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
				f.repo.On("StoreTournamentInterval", mock.Anything, f.app.ID,
					mock.MatchedBy(func(batches []*repository.TournamentEventBatch) bool {
						return len(batches) == 1 && batches[0].Tournament.Address == secondRoot.Address
					}), facts.Number).Return(nil).Once()
			}

			err := f.s.observeStoredTournaments(t.Context(), f.app, []*model.Epoch{first, second},
				f.consensus, facts, f.repo.storedTournaments, nil)
			require.ErrorIs(t, err, test.wantErr)
			require.NotContains(t, f.repo.committedTournaments, firstRoot.Address)
			if errors.Is(test.wantErr, txsender.ErrFinality) {
				require.True(t, f.s.publicationStopped())
				f.repo.AssertNotCalled(t, "GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), second.TournamentAddress.Hex())
				require.Empty(t, f.repo.committedTournaments)
			} else {
				require.False(t, f.s.publicationStopped())
				require.Contains(t, f.repo.committedTournaments, *second.TournamentAddress)
				require.Equal(t, facts.Number, f.repo.committedTournaments[*second.TournamentAddress].Snapshot.AsOfBlock)
			}
		})
	}
}

func TestObserverFinalityStopsVisitingApplications(t *testing.T) {
	ordinaryErr := errors.New("header temporarily unavailable")
	header := &types.Header{Number: big.NewInt(100)}
	conflict := types.CopyHeader(header)
	conflict.Extra = []byte("different finalized hash")
	for _, test := range []struct {
		name         string
		recheck      *types.Header
		recheckErr   error
		wantErr      error
		secondVisits int
	}{
		{name: "finality contradiction", recheck: conflict, wantErr: txsender.ErrFinality},
		{name: "ordinary error", recheckErr: ordinaryErr, wantErr: ordinaryErr, secondVisits: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.defaultBlock = model.DefaultBlock_Finalized
			facts := txsender.BlockRef{Number: 100, Hash: header.Hash()}
			f.client = &ethClientMock{}
			f.s.client = f.client
			f.client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).Return(header, nil).Once()
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(header, nil).Once()
			f.client.On("HeaderByNumber", mock.Anything, header.Number).Return(test.recheck, test.recheckErr).Once()

			second := prtRevertTestApp()
			second.ID++
			second.Name = "second application"
			second.IApplicationAddress = common.HexToAddress("0x991")
			second.IConsensusAddress = common.HexToAddress("0x992")
			filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
			f.repo.On("GetApplicationIDBoundary", mock.Anything, filter).Return(second.ID, nil).Once()
			f.repo.On("ListApplicationsByID", mock.Anything, filter, int64(0), second.ID, deliveryApplicationPageSize).
				Return([]*model.Application{f.app, second}, nil)

			epoch := checkpointEpoch(0, "0x100")
			epoch.Status = model.EpochStatus_ClaimAccepted
			epoch.AcceptedAtBlock = new(uint64(90))
			epoch.SubmittedAtBlock = new(uint64(80))
			f.epochs(epoch)
			f.repo.storedTournaments = []*model.Tournament{{
				ApplicationID: f.app.ID, EpochIndex: epoch.Index, Address: *epoch.TournamentAddress,
				Snapshot: model.TournamentSnapshot{AsOfBlock: facts.Number},
			}}
			expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, epoch)

			secondConsensus := newCompatibleDaveConsensusAdapterMock(second.IConsensusAddress)
			f.repo.On("ListEpochs", mock.Anything, second.Name, repository.EpochFilter{HasTournament: new(true)},
				repository.Pagination{}, false).Return(nil, uint64(0), nil).Maybe()
			f.factory.On("CreateDaveConsensusAdapter", second.IConsensusAddress).Return(secondConsensus, nil).Maybe()
			secondConsensus.On("GetCurrentSealedEpoch", protectionOpts(facts)).Return(CurrentSealedEpoch{}, bind.ErrNoCode).Maybe()
			if test.secondVisits == 0 {
				// The deferred alert may inventory both applications after observation stops.
				expectStoredProtection(t, f.repo, f.app)
				expectStoredProtection(t, f.repo, second)
			}

			err := f.s.observe(t.Context())
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, test.wantErr == txsender.ErrFinality, f.s.publicationStopped())
			f.factory.AssertNumberOfCalls(t, "CreateDaveConsensusAdapter", 1+test.secondVisits)
			secondConsensus.AssertNumberOfCalls(t, "GetCurrentSealedEpoch", test.secondVisits)
			f.client.AssertExpectations(t)
		})
	}
}
