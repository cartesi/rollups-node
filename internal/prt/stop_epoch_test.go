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
					f.d.observedFacts = f.chainRef(100)
				}
				call, err := f.d.planAction(t.Context(), f.app, action, f.block, f.chainRef(100))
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

	facts := f.chainRef(100)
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
	expectMarkForeclosed(f.repo.prtRepositoryMock, f.app, facts.Number,
		repository.ForeclosureResult{Ready: true, Block: facts.Number, Changed: 1}, nil)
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
	facts := f.chainRef(100)
	f.block = facts
	view := resultTestSnapshot(f.epoch, true)
	foreign := common.HexToHash("0x991")
	view.stage.WinnerPostEpochMachineStateHash = foreign
	view.sealed.StagedPostEpochMachineStateHash = foreign
	view.accept.StagedPostEpochMachineStateHash = foreign
	view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
	f.snapshot(view)
	for range 2 {
		require.NoError(t, f.d.observeCurrentStage(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, facts,
			fixtureAdmission(f.app)))
		f.d.reportProtectionStops(t.Context(), f.app, nil, facts, deploymentCompatible, nil)
	}
	stage := prtIORRecords(t, &logs, "stop_epoch_result_differs")
	require.Len(t, stage, 1)
	require.EqualValues(t, 100, stage[0]["acceptance_observed_eligible_block"])

	txHash := common.HexToHash("0x992")
	f.epoch.AcceptedAtBlock = new(uint64(101))
	f.epoch.AcceptedTransactionHash = &txHash
	f.epoch.Status = model.EpochStatus_ClaimLost
	receipt := &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: txHash,
		BlockNumber: big.NewInt(101), BlockHash: f.chainRef(101).Hash}
	raw := types.Log{Address: f.app.IConsensusAddress, TxHash: txHash, BlockNumber: 101, BlockHash: receipt.BlockHash}
	receipt.Logs = []*types.Log{&raw}
	f.consensus.On("ParseEpochSealed", raw).Return(&idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber: new(big.Int).SetUint64(f.epoch.Index + 1), InitialMachineStateHash: foreign, Raw: raw,
	}, nil).Once()
	client := f.d.client.(*ethClientMock)
	client.On("TransactionReceipt", mock.Anything, txHash).Return(receipt, nil).Once()
	f.repo.On("StorePRTChosenResult", mock.Anything, *fixtureAdmission(f.app), f.epoch.Index,
		repository.EpochEvent{Block: 101, TransactionHash: txHash}, foreign, common.Hash{}).Return(nil).Once()
	for range 2 {
		deployment := deploymentSnapshot{Admission: fixtureAdmission(f.app)}
		require.NoError(t, f.d.compareObservedEpoch(t.Context(), f.app, f.epoch, f.consensus, deployment, 102, true))
		f.d.reportProtectionStops(t.Context(), f.app, nil, facts, deploymentCompatible, nil)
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
	facts := f.chainRef(100)
	epochs := []*model.Epoch{f.epoch}
	require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, epochs, facts))

	// An inconclusive deployment pass cannot compare results. An operator can
	// also pause and resume the same app without creating a new process.
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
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
	require.Empty(t, f.d.rivalJoinWarnings, "permanent settlement retires the root's warnings")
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
	require.NoError(t, f.d.warnRivalWithoutJoin(t.Context(), f.app, f.epoch, root, rival, facts))
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, repository.EpochFilter{HasTournament: new(true)},
		repository.Pagination{}, false).Return([]*model.Epoch{f.epoch}, uint64(1), nil).Once()
	expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)

	// The epoch and deployment reads succeed. This reaches the observer
	// branch following canCompare even though the status pauses comparison.
	require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
	f.d.reportDifferentJoin(f.app, f.epoch, root, rival, facts)
	require.NoError(t, f.d.warnRivalWithoutJoin(t.Context(), f.app, f.epoch, root, rival, facts))
	require.Len(t, prtIORRecords(t, &logs, "prt_different_final_state_joined"), 1)
	require.Len(t, prtIORRecords(t, &logs, "prt_rival_without_node_join"), 1)
	f.repo.AssertExpectations(t)
}

// Under FAILED the node sends no root join, so a node that sends transactions
// warns at the first observation of the rival, as a reader does. The text
// names the stored local result and does not say that a late join can land.
func TestRivalWarningUnderFailedComesAtFirstObservation(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.d.defaultBlock = model.DefaultBlock_Latest
	f.app.Status = model.ApplicationStatus_Failed
	f.d.deployments.publish(deploymentIdentity(f.app), deploymentSnapshot{State: deploymentCompatible,
		Evidence: DeploymentEvidence{Rows: []DeploymentParameters{{ResponseBudget: 5}}},
	})
	root := &model.Tournament{Address: *f.epoch.TournamentAddress, StartInstant: 70, Allowance: 40}
	root.Snapshot.Standing = model.TournamentStandingMatchesActive
	rival := &model.Commitment{Commitment: common.HexToHash("0xca")}

	require.NoError(t, f.d.warnRivalWithoutJoin(t.Context(), f.app, f.epoch, root, rival, observerFacts(100)))
	records := prtIORRecords(t, &logs, "prt_rival_without_node_join")
	require.Len(t, records, 1, "no response budget applies when the node cannot join")
	require.Equal(t, "WARN", records[0]["level"])
	require.EqualValues(t, 110, records[0]["join_close_block"])
	require.Contains(t, records[0]["msg"], "stored local result")
	require.Contains(t, records[0]["msg"], "FAILED")
	require.NotContains(t, records[0]["msg"], "late join")
	require.NotContains(t, records[0], "first_observed_latest_block")
}

// The observation pass reports a rival join of an epoch with a stored local
// result also while the application is FAILED. The report writes nothing.
func TestObservationUnderFailedReportsRivalJoins(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.app.Status = model.ApplicationStatus_Failed
	facts := f.chainRef(100)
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
	expectProtectionReadsWithStanding(t, &f.repo.Mock, f.factory, f.consensus, facts, true, f.epoch)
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
			// In sending mode the WARN waits one response budget after the first observation.
			f.d.defaultBlock = model.DefaultBlock_Latest
			f.d.deployments.publish(deploymentIdentity(f.app), deploymentSnapshot{State: deploymentCompatible,
				Evidence: DeploymentEvidence{Rows: []DeploymentParameters{{ResponseBudget: 5}}},
			})
			for _, block := range []uint64{100, 105} {
				require.NoError(t, f.d.warnRivalWithoutJoin(t.Context(), f.app, f.epoch, root, rival, observerFacts(block)))
			}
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

func TestEqualFinalStateRivalKeepsLocalJoinAndAlerts(t *testing.T) {
	f := newDeliveryFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimSubmitted
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	facts := f.chainRef(100)
	view := resultTestSnapshot(f.epoch, false)
	view.stage = CanStageTournamentResult{EpochNumber: view.sealed.EpochNumber}
	f.snapshot(view)
	deliveryJoinAdapter(f, f.epoch, 50)

	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
		StartInstant: f.epoch.LastBlock, Allowance: 100, Snapshot: model.TournamentSnapshot{
			AsOfBlock: facts.Number, Standing: model.TournamentStandingMatchesActive, AcceptsJoins: true,
		}}
	equal := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: *f.epoch.MachineHash,
		BlockNumber: 50, TxHash: common.HexToHash("0x52")}
	different := &model.Commitment{Commitment: common.HexToHash("0x53"), FinalStateHash: common.HexToHash("0x54"),
		BlockNumber: 51, TxHash: common.HexToHash("0x55")}
	f.repo.storedTournaments = []*model.Tournament{root}
	f.repo.On("ListMatches", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Match(nil), uint64(0), nil).Maybe()
	f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Commitment{equal, different}, uint64(2), nil).Twice()

	for range 2 {
		require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, facts))
	}
	equalRecords := prtIORRecords(t, &logs, "prt_equal_final_state_rival_joined")
	require.Len(t, equalRecords, 1)
	require.Equal(t, equal.Commitment.Hex(), equalRecords[0]["commitment"])
	require.Equal(t, "INFO", equalRecords[0]["level"])
	differentRecords := prtIORRecords(t, &logs, "prt_different_final_state_joined")
	require.Len(t, differentRecords, 1)
	require.Equal(t, different.Commitment.Hex(), differentRecords[0]["commitment"])

	call, err := f.d.planAction(t.Context(), f.app, joinTournament, f.block, facts)
	require.NoError(t, err)
	require.NotNil(t, call)
	require.Equal(t, joinTournament, call.Key.Kind)
	f.d.observedFacts = facts
	require.True(t, submitPRTAction(t, f, *call).Attempted)

	exact := *equal
	exact.Commitment = *f.epoch.Commitment
	exact.BlockNumber, exact.TxHash = 52, common.HexToHash("0x56")
	f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Commitment{equal, different, &exact}, uint64(3), nil).Once()
	require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, facts))
	require.Len(t, prtIORRecords(t, &logs, "prt_equal_final_state_rival_joined"), 1)
}

func TestLostEpochStageRepeatsAndReportsSentryEligibility(t *testing.T) {
	f := newDeliveryFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimLost
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.app.ClaimStagingPeriod = 60
	view := resultTestSnapshot(f.epoch, true)
	view.sealed.IsTournamentResultStaged = false
	facts := f.chainRef(100)
	key := protectionNoticeKey{kind: protectionLostEpochStage}
	for range 2 {
		f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	}
	require.Len(t, prtIORRecords(t, &logs, "prt_lost_epoch_waiting_for_stage"), 1)
	waiting := f.d.protectionNotices[f.app.ID][key]
	waiting.warnedAt = time.Now().Add(-31 * time.Second)
	f.d.protectionNotices[f.app.ID][key] = waiting
	f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	require.Len(t, prtIORRecords(t, &logs, "prt_lost_epoch_waiting_for_stage"), 2)

	view.sealed.IsTournamentResultStaged = true
	view.sealed.StagingBlockNumber = 98
	stageTx := common.HexToHash("0x789")
	view.stageEvent = &repository.EpochEvent{Block: 98, TransactionHash: stageTx}
	view.accept.DoAllSentriesAgreeWithStagedTournamentResult = false
	view.accept.IsClaimStagingPeriodOver = false

	for range 2 {
		f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	}
	records := prtIORRecords(t, &logs, "prt_lost_epoch_staged")
	require.Len(t, records, 1)
	require.Equal(t, "158", records[0]["acceptance_from_contract_block"])
	require.Equal(t, stageTx.Hex(), records[0]["staged_transaction_hash"])
	require.NotContains(t, records[0], "acceptance_observed_eligible_block")
	view.accept.DoAllSentriesAgreeWithStagedTournamentResult = true
	f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	notice := f.d.protectionNotices[f.app.ID][key]
	notice.warnedAt = time.Now().Add(-31 * time.Second)
	f.d.protectionNotices[f.app.ID][key] = notice
	f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	records = prtIORRecords(t, &logs, "prt_lost_epoch_staged")
	require.Len(t, records, 3)
	require.EqualValues(t, 100, records[2]["acceptance_observed_eligible_block"])
	f.epoch.AcceptedAtBlock = new(facts.Number)
	f.d.protectionNotices[f.app.ID][key] = notice
	f.d.reportLostEpochStage(f.app, f.epoch, view, facts)
	require.Len(t, prtIORRecords(t, &logs, "prt_lost_epoch_staged"), 3)
}

func TestDisputeLossRepeatsUntilRootDecision(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	loss := repository.PRTDisputeLoss{Root: *f.epoch.TournamentAddress, Tournament: common.HexToAddress("0x55"),
		Match: common.HexToHash("0x77"), Level: 1, Block: 98, Reason: model.MatchDeletionReason_TIMEOUT,
		EqualRootCompetes: true, RootStanding: model.TournamentStandingMatchesActive}
	facts := f.chainRef(100)
	key := protectionNoticeKey{root: loss.Tournament, kind: protectionCommitmentLoss, commitment: loss.Match}
	for range 2 {
		f.d.reportDisputeLoss(f.app, facts, key, loss)
	}
	require.Len(t, prtIORRecords(t, &logs, "prt_commitment_lost"), 1)
	require.NotContains(t, logs.String(), guardianForecloseBeforeAcceptance)

	loss.EqualRootCompetes = false
	f.d.reportDisputeLoss(f.app, facts, key, loss)
	notice := f.d.protectionNotices[f.app.ID][key]
	notice.warnedAt = time.Now().Add(-31 * time.Second)
	f.d.protectionNotices[f.app.ID][key] = notice
	f.d.reportDisputeLoss(f.app, facts, key, loss)
	records := prtIORRecords(t, &logs, "prt_commitment_lost")
	require.Len(t, records, 3)
	require.Equal(t, "timeout", records[2]["cause"])
	require.EqualValues(t, 98, records[2]["loss_block"])
	require.Contains(t, records[2]["msg"], guardianForecloseBeforeAcceptance)

	loss.RootStanding = model.TournamentStandingRootWinner
	f.d.protectionNotices[f.app.ID][key] = notice
	f.d.reportDisputeLoss(f.app, facts, key, loss)
	require.Len(t, prtIORRecords(t, &logs, "prt_commitment_lost"), 3)

	// The first observation can already include a final root failure.
	loss.Match = common.HexToHash("0x78")
	loss.Reason = model.MatchDeletionReason_STEP
	loss.RootStanding = model.TournamentStandingRootFailed
	key.commitment = loss.Match
	f.d.reportDisputeLoss(f.app, facts, key, loss)
	records = prtIORRecords(t, &logs, "prt_commitment_lost")
	require.Len(t, records, 4)
	require.Equal(t, "elimination", records[3]["cause"])
	require.Contains(t, records[3]["msg"], "finished without a winner")
	require.NotContains(t, records[3]["msg"], guardianForecloseBeforeAcceptance)
}

func TestObserverReportsOnlyConfirmedHistoricalLossesAtInfo(t *testing.T) {
	const infoLevel, errorLevel = "INFO", "ERROR"
	for _, tc := range []struct {
		name           string
		standing       model.TournamentStandingState
		accepted       bool
		forecloseBlock uint64
		level          string
		count          int
	}{
		{"accepted before startup", model.TournamentStandingRootWinner, true, 0, infoLevel, 1},
		{"foreclosed at the observed block", model.TournamentStandingMatchesActive, false, 100, infoLevel, 1},
		{"foreclosure ahead of the observation", model.TournamentStandingMatchesActive, false, 101, errorLevel, 2},
		{"different winner awaiting acceptance", model.TournamentStandingRootWinner, false, 0, errorLevel, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.app.ForecloseBlock = tc.forecloseBlock
			facts := f.chainRef(100)
			loss := repository.PRTDisputeLoss{Root: *f.epoch.TournamentAddress, Tournament: *f.epoch.TournamentAddress,
				Match: common.HexToHash("0x77"), Block: 98, Reason: model.MatchDeletionReason_TIMEOUT,
				Accepted: tc.accepted, RootStanding: tc.standing}
			f.repo.On("ListPRTDisputeLosses", mock.Anything, f.app.ID, facts.Number).
				Return([]repository.PRTDisputeLoss{loss}, nil).Twice()
			require.NoError(t, f.d.reportObservedDisputeLosses(t.Context(), f.app, facts))
			for key, notice := range f.d.protectionNotices[f.app.ID] {
				notice.warnedAt = time.Now().Add(-time.Minute)
				f.d.protectionNotices[f.app.ID][key] = notice
			}
			require.NoError(t, f.d.reportObservedDisputeLosses(t.Context(), f.app, facts))
			records := prtIORRecords(t, &logs, "prt_commitment_lost")
			require.Len(t, records, tc.count)
			for _, record := range records {
				require.Equal(t, tc.level, record["level"])
				require.Equal(t, tc.level == infoLevel, record["historical"])
			}
			if tc.level == infoLevel {
				require.NotContains(t, logs.String(), guardianForecloseBeforeAcceptance)
			} else {
				require.Contains(t, logs.String(), guardianForecloseBeforeAcceptance)
			}
		})
	}
}

func TestObserverReportsLossWhileFailedWithoutResettingCadence(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.submissionEnabled = false
	f.app.Status = model.ApplicationStatus_Failed
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	view := resultTestSnapshot(f.epoch, false)
	view.stage = CanStageTournamentResult{EpochNumber: view.sealed.EpochNumber}
	f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(view.sealed, nil).Maybe()
	f.consensus.On("CanStageTournamentResult", mock.Anything).Return(view.stage, nil).Maybe()
	f.consensus.On("CanAcceptStagedTournamentResult", mock.Anything).Return(view.accept, nil).Maybe()
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{f.epoch}, uint64(1), nil).Maybe()
	facts := f.chainRef(100)
	losses := []repository.PRTDisputeLoss{{
		Epoch: f.epoch.Index, Root: *f.epoch.TournamentAddress, Tournament: common.HexToAddress("0x55"),
		Match: common.HexToHash("0x77"), Level: 1, Block: 98, Reason: model.MatchDeletionReason_TIMEOUT,
		RootStanding: model.TournamentStandingMatchesActive,
	}}
	f.repo.On("ListPRTDisputeLosses", mock.Anything, f.app.ID, facts.Number).Return(losses, nil).Times(4)
	key := protectionNoticeKey{root: losses[0].Tournament, kind: protectionCommitmentLoss, commitment: losses[0].Match}
	for tick, count := range []int{1, 1, 2, 2} {
		if tick >= 2 {
			notice := f.d.protectionNotices[f.app.ID][key]
			notice.warnedAt = time.Now().Add(-31 * time.Second)
			f.d.protectionNotices[f.app.ID][key] = notice
		}
		if tick == 3 {
			losses[0].RootStanding = model.TournamentStandingRootWinner
		}
		expectProtectionReadsWithStanding(t, &f.repo.Mock, f.factory, f.consensus, facts, true, f.epoch)
		require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
		records := prtIORRecords(t, &logs, "prt_commitment_lost")
		require.Len(t, records, count)
		require.Contains(t, records[0]["msg"], guardianForecloseBeforeAcceptance)
		require.Equal(t, model.ApplicationStatus_Failed, f.app.Status)
	}
	f.repo.AssertNotCalled(t, "ReconcileEpochClaim", mock.Anything, mock.Anything)
}

func TestObserverRequiresVerifiedStageBeforeAdvancingEpoch(t *testing.T) {
	f := newDeliveryFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimWon
	facts := f.chainRef(100)
	view := resultTestSnapshot(f.epoch, true)
	view.stage.WinnerCommitment = common.HexToHash("0xa11")
	view.sealed.StagingBlockNumber = 98
	stage := repository.PRTEpochStage{Index: f.epoch.Index,
		Event:   repository.EpochEvent{Block: 98, TransactionHash: common.HexToHash("0x98")},
		Machine: *f.epoch.MachineHash, Outputs: *f.epoch.TxBufferDataBlock}
	f.epoch.StagedAtBlock, f.epoch.StagedTransactionHash = &stage.Event.Block, &stage.Event.TransactionHash
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	event := contract.Events["EpochStaged"]
	data, err := event.Inputs.NonIndexed().Pack(stage.Machine, stage.Outputs)
	require.NoError(t, err)
	block := f.chainRef(98)
	raw := &types.Log{Address: f.app.IConsensusAddress, TxHash: stage.Event.TransactionHash,
		BlockNumber: block.Number, BlockHash: block.Hash, Data: data,
		Topics: []common.Hash{event.ID, common.BigToHash(new(big.Int).SetUint64(stage.Index))}}
	receipt := &types.Receipt{TxHash: raw.TxHash, BlockHash: block.Hash,
		BlockNumber: new(big.Int).SetUint64(block.Number), Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{raw}}
	client, ok := f.d.client.(*ethClientMock)
	require.True(t, ok)
	wrongBranch := *receipt
	wrongBranch.BlockHash = common.HexToHash("0xbad")
	client.On("TransactionReceipt", mock.Anything, raw.TxHash).Return(&wrongBranch, nil).Once()
	client.On("TransactionReceipt", mock.Anything, raw.TxHash).Return(receipt, nil).Once()
	f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Return(view.sealed, nil).Maybe()
	f.consensus.On("CanStageTournamentResult", mock.Anything).Return(view.stage, nil).Maybe()
	f.consensus.On("CanAcceptStagedTournamentResult", mock.Anything).Return(view.accept, nil).Maybe()
	f.repo.On("ListEpochs", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{f.epoch}, uint64(1), nil).Maybe()
	expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, facts.Number,
		repository.EpochClaimResult{Status: model.EpochStatus_ClaimWon}, nil).Twice()
	for tick := range 2 {
		expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, facts, f.epoch)
		if tick == 0 {
			err := f.d.observeApplication(t.Context(), f.app, facts)
			require.ErrorIs(t, err, txsender.ErrInconclusive)
			require.Equal(t, model.EpochStatus_ClaimWon, f.epoch.Status)
			continue
		}
		f.repo.On("ReconcileEpochClaim", mock.Anything, mock.MatchedBy(func(req repository.EpochClaimRequest) bool {
			return req.ApplicationID == f.app.ID && req.ObservedBlock == facts.Number &&
				req.Index == f.epoch.Index && req.PRTStage != nil && *req.PRTStage == stage && req.PRTAcceptance == nil
		})).Return(repository.EpochClaimResult{Changed: true, Status: model.EpochStatus_ClaimStaged}, nil).Once()
		require.NoError(t, f.d.observeApplication(t.Context(), f.app, facts))
		require.Equal(t, model.EpochStatus_ClaimStaged, f.epoch.Status)
		require.Nil(t, f.epoch.SubmittedAtBlock)
	}
	client.AssertExpectations(t)
	f.repo.AssertExpectations(t)
}

func TestSendingRivalWarningUsesLatestAnchorAndCoveredObservation(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	f.d.submissionEnabled = true
	f.d.defaultBlock = model.DefaultBlock_Finalized
	client := &ethClientMock{}
	f.d.client = client
	publishBudget := func(s *Service) {
		s.deployments.publish(deploymentIdentity(f.app), deploymentSnapshot{State: deploymentCompatible,
			Evidence: DeploymentEvidence{Rows: []DeploymentParameters{{ResponseBudget: 5}}},
		})
	}
	publishBudget(f.d.Service)
	root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		Address: *f.epoch.TournamentAddress, StartInstant: f.epoch.LastBlock, Allowance: 150,
		Snapshot: model.TournamentSnapshot{Standing: model.TournamentStandingMatchesActive}}
	f.repo.storedTournaments = []*model.Tournament{root}
	rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"), BlockNumber: 105}
	reads := f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false)
	observe := func(s *Service, block uint64) error {
		t.Helper()
		root.Snapshot.AsOfBlock = block
		return s.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(block))
	}
	warnings := func() []map[string]any {
		t.Helper()
		return prtIORRecords(t, &logs, "prt_rival_without_node_join")
	}

	reads.Return([]*model.Commitment{}, uint64(0), nil)
	unavailable := errors.New("latest head unavailable")
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return((*types.Header)(nil), unavailable).Once()
	require.ErrorIs(t, observe(f.d.Service, 100), unavailable)
	require.Empty(t, f.d.rivalJoinWarnings, "a failed latest read cannot anchor the grace period")
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(&types.Header{Number: big.NewInt(110)}, nil).Once()
	require.NoError(t, observe(f.d.Service, 101))
	require.Empty(t, warnings())

	reads.Return([]*model.Commitment{rival}, uint64(1), nil)
	require.NoError(t, observe(f.d.Service, 114))
	require.Empty(t, warnings(), "A+G-1 still has a join opportunity")
	require.Len(t, prtIORRecords(t, &logs, "prt_different_final_state_joined"), 1, "INFO does not wait for the warning grace")
	require.NoError(t, observe(f.d.Service, 115))
	require.NoError(t, observe(f.d.Service, 116))
	records := warnings()
	require.Len(t, records, 1)
	require.EqualValues(t, 110, records[0]["first_observed_latest_block"])
	require.EqualValues(t, 5, records[0]["response_budget"])
	require.EqualValues(t, 115, records[0]["observation_block"])
	require.Contains(t, records[0]["msg"], "This warning is not final.")

	fresh := &Service{repository: f.repo, defaultBlock: model.DefaultBlock_Finalized, submissionEnabled: true, client: client}
	fresh.Logger = f.d.Logger
	publishBudget(fresh)
	client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(&types.Header{Number: big.NewInt(119)}, nil).Once()
	require.NoError(t, observe(fresh, 116))
	require.NoError(t, observe(fresh, 123))
	require.Len(t, warnings(), 1, "a restart uses the first observation of the new process")
	require.NoError(t, observe(fresh, 124))
	records = warnings()
	require.Len(t, records, 2)
	require.EqualValues(t, 119, records[1]["first_observed_latest_block"])
	require.EqualValues(t, 124, records[1]["observation_block"])
	client.AssertExpectations(t)
}

func TestSendingRivalWarningUsesOnlyCoveredJoins(t *testing.T) {
	for _, test := range []struct {
		name      string
		localJoin uint64
		wantWarn  bool
	}{
		{name: "another sender joins before grace ends", localJoin: 104},
		{name: "another sender joins at the decision block", localJoin: 105},
		{name: "join is beyond the observation", localJoin: 106, wantWarn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.submissionEnabled, f.d.defaultBlock = true, model.DefaultBlock_Latest
			f.d.deployments.publish(deploymentIdentity(f.app), deploymentSnapshot{State: deploymentCompatible,
				Evidence: DeploymentEvidence{Rows: []DeploymentParameters{{ResponseBudget: 5}}},
			})
			root := &model.Tournament{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
				Address: *f.epoch.TournamentAddress, StartInstant: f.epoch.LastBlock, Allowance: 150,
				Snapshot: model.TournamentSnapshot{AsOfBlock: 100, Standing: model.TournamentStandingMatchesActive}}
			f.repo.storedTournaments = []*model.Tournament{root}
			rival := &model.Commitment{Commitment: common.HexToHash("0x51"), FinalStateHash: common.HexToHash("0x52"), BlockNumber: 95}
			local := &model.Commitment{Commitment: *f.epoch.Commitment, FinalStateHash: *f.epoch.MachineHash,
				BlockNumber: test.localJoin, SubmitterAddress: common.HexToAddress("0xfed")}
			f.repo.On("ListCommitments", mock.Anything, f.app.Name, mock.Anything, repository.Pagination{}, false).
				Return([]*model.Commitment{rival, local}, uint64(2), nil)
			require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(100)))
			require.Empty(t, prtIORRecords(t, &logs, "prt_rival_without_node_join"))
			root.Snapshot.AsOfBlock = 104
			require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(105)))
			require.Empty(t, prtIORRecords(t, &logs, "prt_rival_without_node_join"), "an incomplete observation cannot prove absence")
			root.Snapshot.AsOfBlock = 105
			require.NoError(t, f.d.reportDifferentRootJoins(t.Context(), f.app, []*model.Epoch{f.epoch}, observerFacts(105)))
			require.Equal(t, test.wantWarn, len(prtIORRecords(t, &logs, "prt_rival_without_node_join")) == 1)
		})
	}
}
