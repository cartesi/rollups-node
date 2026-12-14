// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestStoppedEpochJoinsButCannotSettle(t *testing.T) {
	for _, action := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		for _, suffix := range []bool{false, true} {
			name := actionName(action) + "/stop"
			if suffix {
				name = actionName(action) + "/suffix"
			}
			t.Run(name, func(t *testing.T) {
				f := newDeliveryFixture(t)
				f.epoch.MachineStopped = true
				f.epoch.IflagsYDataBlock = new(common.Hash{})
				f.epoch.CalculatedOutputsRoot = f.epoch.TxBufferDataBlock
				f.app.Status = model.ApplicationStatus_MachineHalted
				stop := f.epoch.Index
				if suffix {
					require.Positive(t, stop)
					stop--
				}
				f.repo.problems = map[int64]*model.ApplicationProblem{f.app.ID: {
					EpochIndex: stop, Kind: f.app.Status, InputIndex: new(uint64(1)),
				}}
				view := resultTestSnapshot(f.epoch, action == acceptTournament)
				view.stage.IsFinished = action != joinTournament
				view.accept.IsClaimStagingPeriodOver = true
				f.snapshot(view)
				if action == joinTournament && !suffix {
					deliveryJoinAdapter(f, f.epoch, 50)
				}
				call, err := f.d.planAction(t.Context(), f.app, action, f.block, observerFacts(100))
				if action == joinTournament && !suffix {
					require.NoError(t, err)
					require.NotNil(t, call)
					require.Equal(t, joinTournament, call.Key.Kind)
					submitted := submitPRTAction(t, f, *call)
					require.True(t, submitted.Attempted)
				} else {
					require.ErrorIs(t, err, txsender.ErrIneligible)
					require.Nil(t, call)
					require.Empty(t, f.backend.published)
				}
			})
		}
	}
}

func TestEqualTerminalWinnerRepeatsUntilForeclosure(t *testing.T) {
	f := newDeliveryFixture(t)
	f.epoch.MachineStopped = true
	f.epoch.IflagsYDataBlock = new(common.Hash{})
	f.app.Status = model.ApplicationStatus_MachineHalted
	f.app.MachineStop = prtTestProblem(f.app.Status, f.epoch.Index)
	f.repo.problems = map[int64]*model.ApplicationProblem{f.app.ID: f.app.MachineStop}
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	view := resultTestSnapshot(f.epoch, false)
	view.stage.WinnerCommitment = common.HexToHash("0x777")
	require.NotEqual(t, *f.epoch.Commitment, view.stage.WinnerCommitment)

	facts := observerFacts(100)
	f.block = facts
	f.snapshot(view)
	f.app.LastEpochCheckBlock, f.app.LastInputCheckBlock = facts.Number, facts.Number
	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: view.sealed.Tournament,
		StartInstant: f.epoch.LastBlock, Allowance: 80, Snapshot: model.TournamentSnapshot{
			AsOfBlock: facts.Number, FinishedAtBlock: 80, Standing: model.TournamentStandingRootWinner,
			Candidate: &view.stage.WinnerCommitment, WinnerCommitment: &view.stage.WinnerCommitment,
			FinalStateHash: f.epoch.MachineHash,
			BondRecovery:   model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered},
		}}
	f.repo.storedTournaments = []*model.Tournament{root}
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Times(4)
	f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Commitment{}, uint64(0), nil).Times(4)

	for range 2 {
		require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	}
	require.Len(t, prtIORRecords(t, &logs, "stop_epoch_won"), 1)
	key := protectionNoticeKey{root: view.sealed.Tournament, kind: protectionStopWinner, commitment: view.stage.WinnerCommitment}
	notice := f.d.protectionNotices[f.app.ID][key]
	notice.warnedAt = time.Now().Add(-time.Minute)
	f.d.protectionNotices[f.app.ID][key] = notice
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	require.Len(t, prtIORRecords(t, &logs, "stop_epoch_won"), 2)

	notice = f.d.protectionNotices[f.app.ID][key]
	notice.warnedAt = time.Now().Add(-time.Minute)
	f.d.protectionNotices[f.app.ID][key] = notice
	f.app.ForecloseBlock = facts.Number
	f.repo.On("HasUndrainedEpochsBeforeBlock", mock.Anything, f.app.ID, facts.Number).Return(false, nil).Once()
	f.repo.On("HasUnreconciledClaimsBeforeBlock", mock.Anything, f.app.ID, facts.Number).Return(true, nil).Once()
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{Status: model.NonTerminalEpochStatuses()},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	f.repo.On("ForeclosePRTEpoch", mock.Anything, f.app.ID, f.epoch.Index, facts.Number).Return(nil).Once()
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	require.Len(t, prtIORRecords(t, &logs, "stop_epoch_won"), 2)
	require.NotContains(t, f.d.protectionNotices[f.app.ID], key)
	f.repo.AssertExpectations(t)
}

func TestDivergedStopObserverReportsLaterStageAndAcceptance(t *testing.T) {
	f := newDeliveryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	f.app.MachineStop = &model.ApplicationProblem{EpochIndex: f.epoch.Index, Kind: model.ApplicationStatus_MachineHalted,
		InputIndex: new(uint64(4))}
	f.epoch.MachineStopped = true
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	facts := observerFacts(100)
	f.block = facts
	view := resultTestSnapshot(f.epoch, true)
	foreign := common.HexToHash("0x991")
	view.stage.WinnerPostEpochMachineStateHash = foreign
	view.sealed.StagedPostEpochMachineStateHash = foreign
	view.accept.StagedPostEpochMachineStateHash = foreign
	view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
	f.snapshot(view)
	for range 2 {
		require.NoError(t, f.d.observeDivergedStopResult(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts))
		f.d.reportProtectionStops(t.Context(), f.app, nil, facts, deploymentCompatible, 0, nil)
	}
	stage := prtIORRecords(t, &logs, "stop_epoch_result_differs")
	require.Len(t, stage, 1)
	require.EqualValues(t, 100, stage[0]["acceptance_observed_eligible_block"])

	txHash := common.HexToHash("0x992")
	f.epoch.ClaimTransactionHash = &txHash
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: txHash,
		BlockNumber: big.NewInt(101), BlockHash: observerFacts(101).Hash}
	raw := types.Log{Address: f.app.IConsensusAddress, TxHash: txHash, BlockNumber: 101, BlockHash: receipt.BlockHash}
	receipt.Logs = []*types.Log{&raw}
	f.consensus.On("ParseEpochSealed", raw).Return(&idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber: new(big.Int).SetUint64(f.epoch.Index + 1), InitialMachineStateHash: foreign, Raw: raw,
	}, nil).Once()
	client := f.d.client.(*ethClientMock)
	client.On("TransactionReceipt", mock.Anything, txHash).Return(receipt, nil).Once()
	for range 2 {
		require.NoError(t, f.d.observeDivergedStopResult(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, observerFacts(102)))
		f.d.reportProtectionStops(t.Context(), f.app, nil, facts, deploymentCompatible, 0, nil)
	}
	accept := prtIORRecords(t, &logs, "stop_epoch_false_result_accepted")
	require.Len(t, accept, 1)
	require.EqualValues(t, 101, accept[0]["acceptance_block"])
	require.Equal(t, txHash.Hex(), accept[0]["acceptance_tx"])
}

func TestDifferentRootJoinReportsOncePerProcess(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
		StartInstant: 5, Allowance: 100, Snapshot: model.TournamentSnapshot{
			AsOfBlock: 100, Standing: model.TournamentStandingMatchesActive, AcceptsJoins: true,
		}}
	rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"),
		BlockNumber: 50, TxHash: common.HexToHash("0x53")}
	otherRival := &model.Commitment{Commitment: common.HexToHash("0x50"), FinalStateHash: rival.FinalStateHash, BlockNumber: 55}
	sameState := &model.Commitment{Commitment: common.HexToHash("0x55"), FinalStateHash: *f.epoch.MachineHash, BlockNumber: 56}
	f.repo.storedTournaments = []*model.Tournament{root}
	reads := f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false)
	reads.Return([]*model.Commitment{rival}, uint64(1), nil)
	facts := observerFacts(100)
	epochs := []*model.Epoch{f.epoch}
	require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, epochs, facts))

	// An inconclusive deployment pass cannot compare results. An operator can
	// also pause and resume the same app without creating a new process.
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, 0, deploymentNone, nil)
	unavailable := errors.New("temporary consensus adapter read failure")
	f.factory.ExpectedCalls = nil
	f.factory.On("CreateDaveConsensusAdapter", f.app.IConsensusAddress).Return(nil, unavailable).Once()
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return(nil, uint64(0), nil).Once()
	require.ErrorIs(t, f.d.observeApplication(t.Context(), f.app, facts), unavailable)
	f.app.Enabled = false
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	f.app.Enabled = true
	f.d.submissionEnabled = true
	// The new rival sorts before the first one but it belongs to the same root.
	reads.Return([]*model.Commitment{otherRival, rival, sameState}, uint64(3), nil)
	for range 2 {
		require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, epochs, facts))
	}
	const condition = "prt_different_final_state_joined"
	records := prtIORRecords(t, &logs, condition)
	require.Len(t, records, 2)
	require.Equal(t, rival.Commitment.Hex(), records[0]["commitment"])
	require.Equal(t, otherRival.Commitment.Hex(), records[1]["commitment"])
	for _, record := range records {
		require.Equal(t, "INFO", record["level"])
	}
	require.Equal(t, records[0]["msg"], records[1]["msg"])
	const warnCondition = "prt_rival_without_node_join"
	require.Len(t, prtIORRecords(t, &logs, warnCondition), 1, "the second rival does not warn again for the same root")

	fresh := &Service{repository: f.repo, defaultBlock: f.d.defaultBlock}
	fresh.Logger = f.d.Logger
	require.NoError(t, fresh.reportDifferentRootJoins(t.Context(), f.app, epochs, facts))
	records = prtIORRecords(t, &logs, condition)
	require.Len(t, records, 4, "a restarted process reports each still-present rival once")
	require.Equal(t, records[1]["commitment"], records[2]["commitment"])
	require.Equal(t, records[0]["commitment"], records[3]["commitment"])
	require.Len(t, prtIORRecords(t, &logs, warnCondition), 2, "a restarted process warns once for the still-present root")

	f.epoch.Status = model.EpochStatus_ClaimAccepted
	require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, epochs, facts))
	require.Empty(t, f.d.reportedRivalJoins, "permanent settlement retires the root's notices")
	require.Empty(t, f.d.warnedRivalWithoutJoin, "permanent settlement retires the root's warnings")
}

func TestFailedRootReportsRivalJoinWithoutDeadlineWarning(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	root := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
		StartInstant: 5, Allowance: 80, Snapshot: model.TournamentSnapshot{
			AsOfBlock: 100, FinishedAtBlock: 85, Standing: model.TournamentStandingRootFailed,
		},
	}
	rival := &model.Commitment{
		Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"), BlockNumber: 50,
	}
	f.repo.storedTournaments = []*model.Tournament{root}
	f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Commitment{rival}, uint64(1), nil).Once()

	require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(100)))
	require.Len(t, prtIORRecords(t, &logs, "prt_different_final_state_joined"), 1)
	require.Empty(t, prtIORRecords(t, &logs, "prt_rival_without_node_join"))
	f.repo.AssertExpectations(t)
}

func TestRivalNoticeSurvivesContinuingComparisonPause(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.Status = model.ApplicationStatus_Corrupted
	facts := observerFacts(100)
	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		Address: *f.epoch.TournamentAddress, Snapshot: model.TournamentSnapshot{
			AsOfBlock: facts.Number, Standing: model.TournamentStandingAwaitingClosure,
		}}
	f.repo.storedTournaments = []*model.Tournament{root}
	rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52")}
	f.d.reportDifferentJoin(f.app, f.epoch, root, rival, facts)
	f.d.warnRivalWithoutJoin(f.app, f.epoch, root, rival)
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)

	// The epoch and deployment reads succeed. This reaches the observer
	// branch following canCompare even though the status pauses comparison.
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	f.d.reportDifferentJoin(f.app, f.epoch, root, rival, facts)
	f.d.warnRivalWithoutJoin(f.app, f.epoch, root, rival)
	require.Len(t, prtIORRecords(t, &logs, "prt_different_final_state_joined"), 1)
	require.Len(t, prtIORRecords(t, &logs, "prt_rival_without_node_join"), 1)
	f.repo.AssertExpectations(t)
}

// Under FAILED the node sends no root join. The WARN compares the rival with
// the stored local result and does not tell that the node can still join.
func TestRivalWarningUnderFailedComesAtFirstObservation(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.app.Status = model.ApplicationStatus_Failed
	root := &model.Tournament{Address: *f.epoch.TournamentAddress, StartInstant: 70, Allowance: 40}
	root.Snapshot.Standing = model.TournamentStandingMatchesActive
	rival := &model.Commitment{Commitment: common.HexToHash("0xca")}

	f.d.warnRivalWithoutJoin(f.app, f.epoch, root, rival)
	records := prtIORRecords(t, &logs, "prt_rival_without_node_join")
	require.Len(t, records, 1)
	require.Equal(t, "WARN", records[0]["level"])
	require.EqualValues(t, 110, records[0]["join_close_block"])
	require.Contains(t, records[0]["msg"], "stored local result")
	require.Contains(t, records[0]["msg"], "FAILED")
	require.NotContains(t, records[0]["msg"], "if the node does not join")
}

// The observation pass reports a rival join of an epoch with a stored local
// result also while the application is FAILED. The report writes nothing.
func TestObservationUnderFailedReportsRivalJoins(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.app.Status = model.ApplicationStatus_Failed
	facts := observerFacts(100)
	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		Address: *f.epoch.TournamentAddress, StartInstant: 70, Allowance: 40, Snapshot: model.TournamentSnapshot{
			AsOfBlock: facts.Number, Standing: model.TournamentStandingMatchesActive,
		}}
	f.repo.storedTournaments = []*model.Tournament{root}
	rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"), BlockNumber: 90}
	f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Commitment{rival}, uint64(1), nil)
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)
	expectFailedStageView(f, facts, resultTestSnapshot(f.epoch, false), 1)
	status := f.epoch.Status

	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	info := prtIORRecords(t, &logs, "prt_different_final_state_joined")
	require.Len(t, info, 1)
	require.Equal(t, "INFO", info[0]["level"])
	require.Equal(t, rival.Commitment.Hex(), info[0]["commitment"])
	require.Equal(t, f.epoch.MachineHash.Hex(), info[0]["local_final_state"], "the INFO compares with the stored result")
	require.Equal(t, rival.FinalStateHash.Hex(), info[0]["joined_final_state"])
	warn := prtIORRecords(t, &logs, "prt_rival_without_node_join")
	require.Len(t, warn, 1)
	require.EqualValues(t, 110, warn[0]["join_close_block"])
	require.Equal(t, model.ApplicationStatus_Failed, f.app.Status)
	require.Equal(t, status, f.epoch.Status)
}

// A root won by the local final state needs no foreclosure, in reader or sending mode.
func TestRivalWarningOmitsRootWithLocalWinningFinalState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		submission bool
		localWins  bool
	}{
		{name: "reader mode, local final state wins", localWins: true},
		{name: "reader mode, other final state wins"},
		{name: "sending mode, local final state wins", submission: true, localWins: true},
		{name: "sending mode, other final state wins", submission: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.submissionEnabled = tc.submission
			root := &model.Tournament{Address: *f.epoch.TournamentAddress, StartInstant: 70, Allowance: 40}
			root.Snapshot.Standing = model.TournamentStandingRootWinner
			root.Snapshot.FinalStateHash = new(common.HexToHash("0xeb"))
			if tc.localWins {
				root.Snapshot.FinalStateHash = f.epoch.MachineHash
			}
			rival := &model.Commitment{Commitment: common.HexToHash("0xca")}
			f.d.warnRivalWithoutJoin(f.app, f.epoch, root, rival)
			require.Equal(t, !tc.localWins, len(prtIORRecords(t, &logs, "prt_rival_without_node_join")) == 1)
		})
	}
}

func TestWarnRivalWithoutLocalJoinOncePerRoot(t *testing.T) {
	for _, tc := range []struct {
		name              string
		localJoinBlock    uint64
		otherCommitment   bool
		foreclosed        bool
		rivalHasSameState bool
		wantWarn          bool
	}{
		{name: "rival alone before a match", wantWarn: true},
		{name: "another sender joined our commitment", localJoinBlock: 90},
		{name: "our join is at the snapshot block", localJoinBlock: 100},
		{name: "our join is outside the observed interval", localJoinBlock: 101, wantWarn: true},
		{name: "another commitment has our final state", localJoinBlock: 90, otherCommitment: true, wantWarn: true},
		{name: "no different final state", rivalHasSameState: true},
		{name: "the application is foreclosed", foreclosed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
				StartInstant: 5, Allowance: 100, Snapshot: model.TournamentSnapshot{
					AsOfBlock: 100, Standing: model.TournamentStandingAwaitingClosure, AcceptsJoins: true,
				}}
			rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"), BlockNumber: 80}
			if tc.foreclosed {
				f.app.ForecloseBlock = 85
			}
			if tc.rivalHasSameState {
				rival.FinalStateHash = *f.epoch.MachineHash
			}
			joined := []*model.Commitment{rival}
			if tc.localJoinBlock != 0 {
				local := &model.Commitment{Commitment: *f.epoch.Commitment,
					FinalStateHash: *f.epoch.MachineHash, BlockNumber: tc.localJoinBlock}
				if tc.otherCommitment {
					local.Commitment = common.HexToHash("0x61")
				}
				joined = append(joined, local)
			}
			f.repo.storedTournaments = []*model.Tournament{root}
			f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
				Return(joined, uint64(len(joined)), nil)
			for range 2 {
				require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(100)))
			}
			infos := prtIORRecords(t, &logs, "prt_different_final_state_joined")
			if tc.rivalHasSameState {
				require.Empty(t, infos)
			} else {
				require.Len(t, infos, 1)
			}
			records := prtIORRecords(t, &logs, "prt_rival_without_node_join")
			if !tc.wantWarn {
				require.Empty(t, records)
				return
			}
			require.Len(t, records, 1)
			require.Equal(t, "WARN", records[0]["level"])
			require.EqualValues(t, 105, records[0]["join_close_block"])
			require.Equal(t, rival.Commitment.Hex(), records[0]["commitment"])
			require.Equal(t, f.app.Name, records[0]["application"])
			require.Equal(t, f.app.IApplicationAddress.Hex(), records[0]["address"])
			require.EqualValues(t, f.epoch.Index, records[0]["epoch_index"])
			require.Equal(t, root.Address.Hex(), records[0]["root_tournament"])
			require.Contains(t, records[0]["msg"], "The guardian must foreclose before the accept if the node does not join.")
		})
	}
}
