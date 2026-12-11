// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPendingDefenseCompetesWithRootJoin(t *testing.T) {
	// The candidate's contract closes at block 150. The live head is 110.
	for _, tc := range []struct {
		name                                          string
		heldDeadline                                  uint64
		disabled, stale, reenableBeforeSend, replaces bool
		nearWarning                                   bool
	}{
		{name: "earlier join", heldDeadline: 151, replaces: true},
		{name: "equal join", heldDeadline: 150},
		{name: "later join", heldDeadline: 149, nearWarning: true},
		{name: "disabled yields to later join", heldDeadline: 149, disabled: true, replaces: true},
		{name: "old epoch yields to later join", heldDeadline: 149, stale: true, replaces: true},
		{name: "fresh held read blocks replacement", heldDeadline: 149, disabled: true, reenableBeforeSend: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, join, _ := preparePRTAction(t, joinTournament)
			require.EqualValues(t, 150, join.Deadline)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			if tc.nearWarning {
				f.d.disputeBudget.proofPublication = join.Deadline - f.block.Number
			}
			other := addSecondStageApplication(f)
			path := disputePath{app: other, epoch: f.epoch, head: f.block}
			id := itournament.MatchId{CommitmentOne: common.HexToHash("0x11"), CommitmentTwo: common.HexToHash("0x22")}
			match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
			data, err := packDisputeMove("winMatchByTimeout", id, common.Hash{}, common.Hash{})
			require.NoError(t, err)
			held := f.d.disputeCall(path, &model.Tournament{Address: common.HexToAddress("0x88")}, match,
				winDisputeByTimeout, data, new(big.Int), tc.heldDeadline)
			if tc.stale {
				// The consensus has already moved to the next epoch.
				held.Key.Epoch = f.epoch.Index - 1
			} else {
				f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Unset()
				f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Return(nil, txsender.ErrInconclusive)
			}
			original, err := f.d.sender.PublishNext(t.Context(), previouslyEligibleDispute{singleAction{f.d, *held}})
			require.NoError(t, err)
			f.d.recordLiveProgress(original, held, nil, err)
			require.True(t, original.Attempted)
			if tc.nearWarning {
				pending := prtIORRecords(t, &logs, "prt_defense_pending")
				require.Len(t, pending, 1)
				require.Equal(t, "WARN", pending[0]["level"])
				require.EqualValues(t, held.Deadline, pending[0]["deadline_block"])
			}

			other.Enabled = !tc.disabled
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			f.d.defensesScannedAt = f.block
			if tc.reenableBeforeSend {
				f.backend.onPreflight = func(context.Context, ethereum.CallMsg, txsender.BlockRef) error {
					other.Enabled = true
					return nil
				}
			}
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{join},
				planningPolicy: f.d.observedFacts}
			report, err := f.d.sender.PublishNext(t.Context(), pass)
			f.d.recordLiveProgress(report, pass.selected, pass.held, err)
			require.Equal(t, tc.replaces, report.Attempted)
			require.Equal(t, original.Nonce, report.Nonce)
			records := prtIORRecords(t, &logs, "prt_pending_priority_replaced")
			if !tc.replaces {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Equal(t, held.Key, report.Current.Action)
				require.Equal(t, tc.reenableBeforeSend, pass.priorityChanged)
				require.Len(t, f.backend.published, 1)
				require.Empty(t, records)
				if tc.nearWarning {
					wait := prtIORRecords(t, &logs, "prt_defense_waiting_for_nonce")
					require.Len(t, wait, 1)
					require.Equal(t, "WARN", wait[0]["level"])
					require.EqualValues(t, join.Deadline, wait[0]["deadline_block"])
					require.EqualValues(t, held.Deadline, wait[0]["pending_deadline_block"])
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, join.Key, report.Current.Action)
			require.Len(t, f.backend.published, 2)
			require.Equal(t, f.backend.published[0].Nonce(), f.backend.published[1].Nonce())
			require.Len(t, records, 1, "report both deadlines even well outside the warning margin")
			require.Equal(t, "WARN", records[0]["level"])
			require.EqualValues(t, join.Deadline, records[0]["deadline_block"])
			require.EqualValues(t, held.Deadline, records[0]["pending_deadline_block"])
			require.Equal(t, report.Hash.Hex(), records[0]["transaction"])
		})
	}
}

func TestPendingPriorityAdmitsTimedDefenseAfterLocalStop(t *testing.T) {
	f := newDeliveryFixture(t)
	f.app.Status = model.ApplicationStatus_Corrupted
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.defensesScannedAt = f.block
	held := actionID{ApplicationID: f.app.ID, Application: f.app.IApplicationAddress, Kind: defendDispute}
	f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held, f.block.Number+2
	later := plannedAction{Key: actionID{ApplicationID: 9, Kind: defendDispute, Move: winDisputeByTimeout},
		Deadline: f.block.Number + 10}
	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{later}}
	decision, err := pass.nextForTest(t.Context(), f.block, &txsender.Current[actionID]{Action: held})
	require.NoError(t, err)
	require.Equal(t, txsender.Publish(later.Key, later.Request), decision)
}

func TestPendingPriorityUsesFreshHeldDeadlineBeforeSend(t *testing.T) {
	f, held, _ := preparePRTAction(t, joinTournament)
	app := addDeliveryJoinCandidate(f, 9, 60)
	join, err := f.d.planAction(t.Context(), app, joinTournament, f.block, f.d.observedFacts)
	require.NoError(t, err)
	require.Greater(t, join.Deadline, held.Deadline)
	// The original deadline would let this candidate take the nonce.
	f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held.Key, join.Deadline+1
	f.d.heldAction, f.d.heldPolicy = held.Key, f.d.observedFacts
	pass := &deliveryPass{delivery: f.d, pending: &txsender.Current[actionID]{Action: held.Key},
		selected: join, selectedPolicy: f.d.observedFacts}
	got, err := pass.Recheck(t.Context(), f.block, join.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, got)
	require.True(t, pass.priorityChanged)
}

func TestPeerJoinCancelsPendingRootJoin(t *testing.T) {
	f := newJoinInclusionFixture(t)
	f.views(true)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	original := f.backend.published[0]

	updatePRTView(f.deliveryFixture, 111, daveConsensusSnapshotForJoin(f.epoch))
	f.emitJoin(common.HexToAddress("0x900"), common.HexToHash("0x901"), f.block.Number)
	f.views(true)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 2)
	cancel := f.backend.published[1]
	require.Equal(t, original.Nonce(), cancel.Nonce())
	require.Equal(t, f.d.txOptsFactory.From(), *cancel.To())
	require.Empty(t, cancel.Data())
	require.Zero(t, cancel.Value().Sign())
}

func TestPendingPriorityReceiptAndNonceRelease(t *testing.T) {
	for _, tc := range []struct {
		status uint64
		result string
	}{{types.ReceiptStatusSuccessful, "included"}, {types.ReceiptStatusFailed, "reverted"}} {
		t.Run(tc.result, func(t *testing.T) {
			f, join, _ := preparePRTAction(t, joinTournament)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.delivery = f.d
			f.d.disputeAttempts = make(chan knownDisputeAttempt, 1)
			report := submitPRTAction(t, f, join)
			f.d.recordLiveProgress(report, &join, nil, nil)
			f.d.recordDisputeAttempt(report)
			client := f.d.client.(*ethClientMock)
			receipt := &types.Receipt{TxHash: report.Hash, BlockNumber: new(big.Int).SetUint64(f.block.Number),
				BlockHash: f.block.Hash, Status: tc.status}
			client.On("TransactionReceipt", mock.Anything, report.Hash).Return(receipt, nil).Once()
			if tc.status == types.ReceiptStatusFailed {
				client.On("TransactionByHash", mock.Anything, report.Hash).Return(nil, false, ethereum.NotFound).Once()
			}
			f.d.diagnoseDisputeAttempts(t.Context())
			records := prtIORRecords(t, &logs, "prt_pending_priority_receipt")
			require.Len(t, records, 1)
			require.Equal(t, tc.result, records[0]["reason"])
			require.Equal(t, report.Hash.Hex(), records[0]["transaction"])
			require.EqualValues(t, join.Deadline, records[0]["deadline_block"])

			f.backend.nonce++
			pass := &deliveryPass{delivery: f.d, planned: true}
			next, err := f.d.sender.PublishNext(t.Context(), pass)
			require.NoError(t, err)
			require.Nil(t, next.Current)
			f.d.recordLiveProgress(next, nil, nil, nil)
			records = prtIORRecords(t, &logs, "prt_pending_priority_released")
			require.Len(t, records, 1)
			require.Equal(t, "nonce_mined", records[0]["reason"])
			require.EqualValues(t, report.Nonce, records[0]["nonce"])
			require.EqualValues(t, join.Deadline, records[0]["deadline_block"])
		})
	}
}

func TestPendingDisputeNeedsPreparedBytes(t *testing.T) {
	for name, move := range map[string]disputeMove{"advance": advanceDisputeMatch, "step": proveDisputeLeaf} {
		t.Run(name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
			f.d.rootSamples = &rootSampleTestRepository{}
			path := disputePath{app: f.app, epoch: f.epoch, head: f.block, layout: canonicalDisputeLayout(t),
				assessment: deploymentSnapshot{Evidence: compatibleDeploymentEvidence(f.block)}}
			tournament := &model.Tournament{Address: *f.epoch.TournamentAddress, Kind: model.TournamentKindNonLeaf}
			local, other := common.HexToHash("0x11"), common.HexToHash("0x22")
			match := &model.Match{CommitmentOne: local, CommitmentTwo: other, IDHash: crypto.Keccak256Hash(local[:], other[:]),
				Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseBisecting,
					TimeoutOutcome: model.MatchTimeoutNone,
					Bisection:      &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne}}}
			own := &model.Commitment{Commitment: local, Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: 130}}
			peer := &model.Commitment{Commitment: other, Snapshot: model.CommitmentSnapshot{ClockAllowance: 60}}
			if move == proveDisputeLeaf {
				tournament.Kind = model.TournamentKindLeaf
				match.Snapshot.Phase, match.Snapshot.Bisection = model.MatchPhaseSealed, nil
				match.Snapshot.Sealed = &model.MatchSealedSnapshot{}
				match.LeafSeal = &model.LeafMatchSeal{BlockNumber: 100, DeadlineOne: 130, DeadlineTwo: 135, EliminableAt: 135}
				peer.Snapshot.ClockRunning, peer.Snapshot.ClockDeadline = true, 135
			}
			batch := &repository.TournamentEventBatch{Tournament: tournament, Matches: []*model.Match{match},
				Commitments: []*model.Commitment{own, peer}}
			key, err := disputeMoveKey(path, tournament, match, local, move)
			require.NoError(t, err)
			data := []byte{1, 2, 3}
			if move == proveDisputeLeaf {
				f.d.disputeWorker.witnesses = map[disputeWorkKey]leafWitness{key: {data: data, expiresAt: 130}}
			} else {
				f.d.disputePass = &deliveryPass{disputeDeliveries: map[disputeWorkKey]disputePreparation{key: {data: data}}}
			}
			tree := &rootDisputeTree{}
			ready, err := f.d.planDisputeMatches(t.Context(), path, batch, tree, disputeOpening{}, local, nil)
			require.NoError(t, err)
			require.Len(t, ready, 1)
			require.Equal(t, move, ready[0].Key.Move)
			if move == proveDisputeLeaf {
				delete(f.d.disputeWorker.witnesses, key)
			} else {
				f.d.disputePass = nil
			}
			for _, source := range []disputeTree{tree, nil} {
				calls, err := f.d.planDisputeMatches(t.Context(), path, batch, source, disputeOpening{}, local, &ready[0].Key)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Empty(t, calls)
				calls, err = f.d.planDisputeMatches(t.Context(), path, batch, source, disputeOpening{}, local, nil)
				require.NoError(t, err, "fresh work discovery can continue while the bytes are prepared")
				require.Empty(t, calls)
			}
			if move == proveDisputeLeaf {
				// A new witness would take too long. The posted proof can still land
				// before the opponent's deadline even when fresh work reserves the timeout.
				match.LeafSeal.DeadlineOne, match.LeafSeal.DeadlineTwo = 135, 130
				own.Snapshot.ClockDeadline, peer.Snapshot.ClockDeadline = 135, 130
				path.head.Number, match.Snapshot.AsOfBlock = 128, 128
				calls, err := f.d.planDisputeMatches(t.Context(), path, batch, tree, disputeOpening{}, local, &ready[0].Key)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Empty(t, calls)

				match.LeafSeal.DeadlineOne, match.LeafSeal.DeadlineTwo = 130, 135
				own.Snapshot.ClockDeadline, peer.Snapshot.ClockDeadline = 130, 135
				path.head.Number, match.Snapshot.AsOfBlock = 129, 129 // no block remains before the proof deadline
				calls, err = f.d.planDisputeMatches(t.Context(), path, batch, tree, disputeOpening{}, local, &ready[0].Key)
				require.NoError(t, err)
				require.Empty(t, calls)
				records := prtIORRecords(t, &logs, "prt_dispute_budget_missed")
				require.Len(t, records, 1)
				require.Equal(t, "WARN", records[0]["level"])
				require.EqualValues(t, 130, records[0]["exclusive_expiry"])
			}
		})
	}
}

func TestLaggingAccountReadRetainsPendingDefensePriority(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lag, stage bool
	}{
		{name: "later join without lag"},
		{name: "later join after lag", lag: true},
		{name: "untimed stage after lag", lag: true, stage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, candidate, _ := preparePRTAction(t, joinTournament)
			if tc.stage {
				stageApp := addSecondStageApplication(f)
				stage, err := f.d.planAction(t.Context(), stageApp, stageTournament, f.block, f.chainRef(100))
				require.NoError(t, err)
				require.NotNil(t, stage)
				require.Zero(t, stage.Deadline)
				candidate = *stage
			}
			other := addDeliveryJoinCandidate(f, 9, 60)
			path := disputePath{app: other, epoch: f.epoch, head: f.block}
			id := itournament.MatchId{CommitmentOne: common.HexToHash("0x11"), CommitmentTwo: common.HexToHash("0x22")}
			match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
			data, err := packDisputeMove("winMatchByTimeout", id, common.Hash{}, common.Hash{})
			require.NoError(t, err)
			held := f.d.disputeCall(path, &model.Tournament{Address: common.HexToAddress("0x88")}, match,
				winDisputeByTimeout, data, new(big.Int), 149)
			if !tc.stage {
				require.Greater(t, candidate.Deadline, held.Deadline)
			}
			f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Unset()
			f.factory.On("CreateDaveConsensusAdapter", other.IConsensusAddress).Return(nil, txsender.ErrInconclusive)
			original, err := f.d.sender.PublishNext(t.Context(), previouslyEligibleDispute{singleAction{f.d, *held}})
			require.NoError(t, err)
			require.True(t, original.Attempted)
			require.NotNil(t, original.Current)
			require.Equal(t, held.Key, original.Current.Action)
			f.d.recordLiveProgress(original, held, nil, err)
			require.Equal(t, held.Deadline, f.d.diagnostics.pendingDeadline(held.Key))
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			f.d.defensesScannedAt = f.block

			if tc.lag {
				// The older canonical view precedes the inclusion of nonce N-1.
				previousBlock := f.block.Number - 1
				f.backend.advance(previousBlock)
				f.backend.nonce = original.Nonce - 1
				pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{candidate}}
				report, err := f.d.sender.PublishNext(t.Context(), pass)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Equal(t, f.chainRef(previousBlock), report.Block)
				require.Equal(t, original.Nonce-1, report.Nonce)
				require.False(t, report.Attempted)
				require.NotNil(t, report.Current)
				require.Equal(t, held.Key, report.Current.Action)
				f.d.recordLiveProgress(report, pass.selected, pass.held, err)
				f.backend.advance(f.block.Number)
				f.backend.nonce = original.Nonce
			}
			retainedNonce := f.d.diagnostics.nonce
			retainedDeadline := f.d.diagnostics.pendingDeadline(held.Key)
			pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, candidates: []plannedAction{candidate}}
			report, err := f.d.sender.PublishNext(t.Context(), pass)
			f.d.recordLiveProgress(report, pass.selected, pass.held, err)
			require.False(t, report.Attempted, "a later join or untimed stage must wait while the pending defense is inconclusive")
			require.NotNil(t, report.Current)
			require.Equal(t, held.Key, report.Current.Action)
			require.Len(t, f.backend.published, 1)
			require.Equal(t, original.Nonce, retainedNonce)
			require.Equal(t, held.Deadline, retainedDeadline)
		})
	}
}

// Assert with independently eligible root joins at equal and later deadlines so
// a refusal of either competitor can only come from the pending move's priority.
func requirePendingDisputeKeepsNonce(t *testing.T, f *deliveryFixture, held actionID, deadline uint64,
	deliveries map[disputeWorkKey]disputePreparation,
) {
	t.Helper()
	ctx := t.Context()
	const rootStart = uint64(100)
	competitors := make([]plannedAction, 0, 2)
	for i, allowance := range []uint64{deadline - rootStart, 150} {
		other := addDeliveryJoinCandidate(f, f.app.ID+int64(i+1), allowance)
		candidate, err := f.d.planAction(ctx, other, joinTournament, f.block, f.d.observedFacts)
		require.NoError(t, err)
		require.NotNil(t, candidate)
		if i == 0 {
			require.Equal(t, deadline, candidate.Deadline)
		} else {
			require.Greater(t, candidate.Deadline, deadline)
		}
		competitors = append(competitors, *candidate)
	}
	require.Equal(t, deadline, f.d.diagnostics.pendingDeadline(held))

	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block,
		planningPolicy: f.d.observedFacts,
		candidates:     competitors, disputeDeliveries: deliveries}
	f.d.disputePass, f.d.defensesScannedAt = pass, f.block
	defer func() {
		f.d.disputePass = nil
		f.d.defensesScannedAt = txsender.BlockRef{}
	}()

	call, eligibility, err := f.d.decide(ctx, f.block, held, f.d.observedFacts)
	require.Nil(t, call)
	require.Equal(t, txsender.ProtocolWait, eligibility)
	require.ErrorIs(t, err, errDisputeDataUnavailable)
	pass.pending = &txsender.Current[actionID]{Action: held}
	eligibility, err = pass.Recheck(ctx, f.block, held)
	require.Equal(t, txsender.ProtocolWait, eligibility)
	require.ErrorIs(t, err, errDisputeDataUnavailable)

	for _, candidate := range competitors {
		pass.selected, pass.selectedPolicy = &candidate, f.d.observedFacts
		pass.pending, pass.priorityChanged = nil, false
		eligibility, err = pass.Recheck(ctx, f.block, candidate.Key)
		require.NoError(t, err)
		require.Equal(t, txsender.Useful, eligibility, "the other action is independently eligible")
		pass.pending = &txsender.Current[actionID]{Action: held}
		eligibility, err = pass.Recheck(ctx, f.block, candidate.Key)
		require.NoError(t, err)
		require.Equal(t, txsender.ProtocolWait, eligibility)
		require.True(t, pass.priorityChanged, "the held move must also retain priority after signing")
	}

	before := len(f.backend.published)
	pass.selected = nil
	report, err := f.d.sender.PublishNext(ctx, pass)
	require.ErrorIs(t, err, errDisputeDataUnavailable)
	require.False(t, report.Attempted)
	require.False(t, report.Canceling)
	require.Equal(t, &txsender.Current[actionID]{Action: held}, report.Current)
	require.Len(t, f.backend.published, before)
	require.Equal(t, deadline, f.d.diagnostics.pendingDeadline(held))
}
