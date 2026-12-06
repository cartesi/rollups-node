// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestExistingChildActionsPublishTheirExactCall(t *testing.T) {
	for _, test := range []struct {
		name string
		move disputeMove
	}{
		{"child join", joinDisputeChild},
		{"return to parent", returnDisputeChild},
		{"expired child cleanup", eliminateDisputeChild},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertExistingChildAction(t, test.move, false, nil, nil, descriptorAgrees)
		})
	}
}

func TestChildJoinRecheckRefusesPriorSignerCommitment(t *testing.T) {
	assertExistingChildAction(t, joinDisputeChild, true, nil, nil, descriptorAgrees)
}

func TestPendingPublishedChildJoinOffersReadWithoutHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		f.seedPublishedChild(t)

		calls, err := f.plan(t, &actionID{Move: joinDisputeChild})
		require.Empty(t, calls)
		require.ErrorIs(t, err, errDisputeDataUnavailable)
		require.NotNil(t, f.d.storedDisputeWorker.active)
		require.EqualValues(t, 190, f.d.storedDisputeWorker.active.request.expiresAt)
		require.EqualValues(t, 190, f.d.storedDisputeWorker.active.request.joinClose)
		require.Nil(t, f.d.disputeWorker.active)
	})
}

func TestPendingPublishedChildJoinWithInvalidOpeningIsInconclusive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		opening, _ := f.repeatedOpening(t)
		opening.Left = f.wrong
		f.store.saved = &repository.ChildCollection{Opening: opening}
		held := actionID{Move: joinDisputeChild}
		f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held, 160

		calls, err := f.plan(t, &held)
		require.Empty(t, calls)
		require.ErrorIs(t, err, errDisputeDataUnavailable)
		require.Empty(t, f.store.publishedReads)
		require.Zero(t, f.store.writes)
	})
}

func TestPendingChildMoveWithInvalidOpeningKeepsNonceUntilExpiry(t *testing.T) {
	for _, tc := range []struct {
		name string
		move disputeMove
	}{
		{"join", joinDisputeChild},
		{"bisection", advanceDisputeMatch},
		{"timeout", winDisputeByTimeout},
		{"step", proveDisputeLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = tc.move == joinDisputeChild
				opening, _ := f.repeatedOpening(t)
				opening.Left = f.wrong
				f.store.saved = &repository.ChildCollection{Opening: opening}
				held := actionID{Move: tc.move}

				// A held move with no recorded deadline stays inconclusive.
				calls, err := f.plan(t, &held)
				require.Empty(t, calls)
				require.ErrorIs(t, err, errDisputeDataUnavailable)

				f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held, 160
				calls, err = f.plan(t, &held)
				require.Empty(t, calls)
				require.ErrorIs(t, err, errDisputeDataUnavailable)

				// Once the next block can no longer precede the pending deadline,
				// retention ends cleanly without reporting unavailable data.
				f.d.diagnostics.deadline = f.path.head.Number + 1
				calls, err = f.plan(t, &held)
				require.Empty(t, calls)
				require.NoError(t, err)
			})
		})
	}
}

// The calldata of a pending child move came from the stored opening. While
// the opening is absent, the pending move keeps its nonce until its deadline,
// as it does while the opening is invalid.
func TestPendingChildMoveWithAbsentOpeningKeepsNonce(t *testing.T) {
	for _, tc := range []struct {
		name string
		move disputeMove
	}{
		{"bisection", advanceDisputeMatch},
		{"timeout", winDisputeByTimeout},
		{"leaf proof", proveDisputeLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				opening, _ := f.repeatedOpening(t)
				f.bisecting(opening.Root, f.signer)
				require.Nil(t, f.store.saved, "the stored opening must be absent")
				held := actionID{Move: tc.move}

				// A held move with no recorded deadline stays inconclusive.
				calls, err := f.plan(t, &held)
				require.Empty(t, calls)
				require.ErrorIs(t, err, errDisputeDataUnavailable)

				f.d.diagnostics.deadlineAction, f.d.diagnostics.deadline = held, 160
				calls, err = f.plan(t, &held)
				require.Empty(t, calls)
				require.ErrorIs(t, err, errDisputeDataUnavailable)

				// Once the next block can no longer precede the pending deadline,
				// retention ends cleanly without reporting unavailable data.
				f.d.diagnostics.deadline = f.path.head.Number + 1
				calls, err = f.plan(t, &held)
				require.Empty(t, calls)
				require.NoError(t, err)
			})
		})
	}
}

type pendingChildArtifactCheck struct {
	damage             func(*testing.T, *childPlannerStore)
	expectedDiagnostic string
}

func TestPendingPublishedChildActionsKeepNonce(t *testing.T) {
	invalidOpening := pendingChildArtifactCheck{
		damage: func(_ *testing.T, storage *childPlannerStore) {
			storage.saved.Opening.Left[0] ^= 1
		},
		expectedDiagnostic: "condition=prt_child_opening_invalid",
	}
	badChunkFold := pendingChildArtifactCheck{
		damage: func(t *testing.T, storage *childPlannerStore) {
			t.Helper()
			// The last chunk lies outside the revealed frontier.
			// It still agrees with its own span root after the edit.
			last := len(storage.saved.Chunks) - 1
			original := storage.saved.Chunks[last]
			width := uint64(len(original.Periods) / common.HashLength)
			wrong := model.RepeatedStateHashRoot(common.Hash{0xff}, disputePeriodHeight)
			runs := disputeHashRuns{{hash: wrong, end: disputePeriodsPerChild}}
			chunk, err := encodeChildChunk(t.Context(), runs, disputePeriodsPerChild-width, disputePeriodsPerChild)
			require.NoError(t, err)
			original.Periods, original.SpanRoot = chunk.Periods, chunk.SpanRoot
			storage.saved.Chunks[last] = original
		},
		expectedDiagnostic: "child period chunks fold to",
	}
	for _, tc := range []struct {
		name  string
		move  disputeMove
		check pendingChildArtifactCheck
	}{
		{name: "join without handoff", move: joinDisputeChild},
		{name: "join with invalid opening", move: joinDisputeChild, check: invalidOpening},
		{name: "join with bad proof fold", move: joinDisputeChild, check: pendingChildArtifactCheck{
			damage: func(_ *testing.T, storage *childPlannerStore) {
				storage.saved.JoinProof[0][0] ^= 1
			},
			expectedDiagnostic: "child join proof does not match the last period",
		}},
		{name: "join with bad chunk fold", move: joinDisputeChild, check: badChunkFold},
		{name: "bisection without handoff", move: advanceDisputeMatch},
		{name: "bisection with invalid opening", move: advanceDisputeMatch, check: invalidOpening},
		{name: "bisection with bad chunk fold", move: advanceDisputeMatch, check: badChunkFold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertExistingChildAction(t, tc.move, false, &tc.check, nil, descriptorAgrees)
			})
		})
	}
}

type descriptorCase uint8

const (
	descriptorAgrees descriptorCase = iota
	descriptorDiffersInChild
	descriptorDiffersInRoot
	descriptorDiffersInUnstoredChild
)

func assertExistingChildAction(
	t *testing.T, move disputeMove, recheckPriorJoin bool, pending *pendingChildArtifactCheck, failed *deploymentState,
	conflict descriptorCase,
) {
	t.Helper()
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	f.d.pollInterval = time.Second
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.defensesScannedAt, f.d.observedFacts = f.block, f.block
	ctx := t.Context()

	rootTree := merkle.TreeLeaf(*f.epoch.MachineHash).Iterated(canonicalRootHeight)
	proof, err := rootTree.ProveLast()
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &rootTree.RootHash, proof.Siblings
	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: canonicalRootHeight,
		Log2Step: childDisputeHeight, StartInstant: f.epoch.LastBlock,
	}
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	local, rival := rootTree.RootHash, common.HexToHash("0x42")
	agreed, end, otherEnd := common.HexToHash("0x61"), common.HexToHash("0x62"), common.HexToHash("0x63")
	parent := &model.Match{IDHash: crypto.Keccak256Hash(local[:], rival[:]), TournamentAddress: root.Address,
		CommitmentOne: local, CommitmentTwo: rival,
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
			Sealed: &model.MatchSealedSnapshot{AgreeState: agreed, FinalStateOne: end, FinalStateTwo: otherEnd}}}
	origin := f.chainRef(105)
	event := &itournament.ITournamentNewInnerTournament{
		ChildTournament: common.HexToAddress("0x1234"), MatchIdHash: parent.IDHash, One: local, Two: rival,
		ContestedFinalStateOne: end, ContestedFinalStateTwo: otherEnd, BondValue: big.NewInt(23),
		Descriptor: itournament.ITournamentTournamentDescriptor{
			InitialHash: agreed, BaseCycle: new(big.Int), Height: childDisputeHeight, Level: 1,
			StartInstant: origin.Number, Allowance: 10,
		},
		Raw: types.Log{Address: root.Address, BlockNumber: origin.Number, BlockHash: origin.Hash, TxHash: common.HexToHash("0x99")},
	}
	if move != joinDisputeChild {
		event.Descriptor.Allowance = 4
	}
	switch conflict {
	case descriptorAgrees:
	case descriptorDiffersInChild, descriptorDiffersInUnstoredChild:
		event.Descriptor.Height--
	case descriptorDiffersInRoot:
		root.Height--
	}
	rootGeneration := common.HexToHash("0x51")
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {
			generation: rootGeneration, children: []*itournament.ITournamentNewInnerTournament{event},
			batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
				Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: rival}}},
		},
	}
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", event.ChildTournament).Return(adapter, nil)
	bond := event.BondValue
	creation, err := childTournamentCreation(root, parent, event)
	require.NoError(t, err)
	desc := creation.Descriptor
	child := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: creation.Address,
		ParentTournamentAddress: &root.Address, ParentMatchIDHash: &parent.IDHash, MaxLevel: root.MaxLevel,
		Level: desc.Level, Height: desc.Height, Kind: desc.Kind, InitialHash: desc.InitialHash, StartInstant: desc.StartInstant,
		Allowance: desc.Allowance, BondValue: creation.BondValue, CreationEvent: &creation.Event,
		ContestedFinalStateOne: creation.ContestedFinalStateOne, ContestedFinalStateTwo: creation.ContestedFinalStateTwo,
		Snapshot: model.TournamentSnapshot{AsOfBlock: f.block.Number,
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionTournamentRunning}},
	}
	storedChildren := []*model.Tournament{child}
	if conflict == descriptorDiffersInUnstoredChild {
		storedChildren = nil
	}
	f.repo.On("ListTournaments", mock.Anything, f.app.IApplicationAddress.Hex(),
		repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &root.Address},
		repository.Pagination{}, false).Return(storedChildren, uint64(len(storedChildren)), nil)
	address := child.Address.Hex()
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber == nil && opts.BlockHash == f.block.Hash && !opts.Pending
	})
	descriptorReads := 2
	if move == joinDisputeChild {
		descriptorReads++ // The first pass offers the proof read.
	}
	readDescriptor := adapter.On("Descriptor", opts).Return(desc, nil)
	if conflict == descriptorDiffersInUnstoredChild {
		adapter.On("BondValue", opts).Return(bond, nil)
		adapter.On("RetrieveAllEvents", mock.Anything, mock.Anything).Return(&TournamentEvents{}, nil)
	} else if pending == nil && conflict == descriptorAgrees {
		readDescriptor.Times(descriptorReads)
	}

	childTree := merkle.TreeLeaf(end).Iterated(childDisputeHeight)
	childProof, err := childTree.ProveLast()
	require.NoError(t, err)
	childLeft, childRight, err := childTree.Subtrees.Children()
	require.NoError(t, err)
	rootLeft, rootRight, err := rootTree.Subtrees.Children()
	require.NoError(t, err)
	target, value := root.Address, new(big.Int)
	var deadline uint64
	var calldata []byte
	var commitments []*model.Commitment
	var matches []*model.Match
	var counts repository.TournamentEventCounts
	var store *childPlannerStore
	finished := desc.StartInstant + desc.Allowance
	switch move { //nolint:exhaustive // These are the three child actions at this boundary.
	case joinDisputeChild, advanceDisputeMatch:
		target = child.Address
		opening := repository.ChildOpening{Attempt: 1, Root: childTree.RootHash, Left: childLeft.RootHash, Right: childRight.RootHash,
			InitialHash: desc.InitialHash, FinalStateHash: end}
		runs := plannerReplayTree(end, end).periods
		chunks, encodeErr := encodeChildChunks(ctx, childDisputeHeight, runs, opening.Root)
		require.NoError(t, encodeErr)
		store = &childPlannerStore{saved: &repository.ChildCollection{Opening: opening, Chunks: chunks}}
		copy(store.saved.JoinProof[:], childProof.Siblings)
		f.d.childOpenings, f.d.childArtifacts, f.d.childAttempts = store, store, store
		f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger, head: f.block}
		f.d.disputePass = &deliveryPass{delivery: f.d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentUnsettled}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionTournamentRunning, common.Address{}, 0), nil)
		if move == joinDisputeChild {
			value, deadline = bond, finished
			standing := TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true}
			adapter.On("Standing", opts).Return(standing, nil)
			calldata, err = packDisputeMove("joinTournament", end, hashSliceToByteSlice(childProof.Siblings),
				childLeft.RootHash, childRight.RootHash)
		} else {
			deadline = f.block.Number + 30
			match, players := expectPendingChildBisection(f, adapter, opts, child, opening, otherEnd, deadline)
			commitments, matches = players, []*model.Match{match}
			counts = repository.TournamentEventCounts{CommitmentJoined: 2, MatchCreated: 1, MatchAdvanced: 2, StandingChanged: 2}
			half := model.RepeatedStateHashRoot(end, pendingChildBisectionHeight-1)
			grandchild := model.RepeatedStateHashRoot(end, pendingChildBisectionHeight-2)
			calldata, err = packDisputeMove("advanceMatch", itournament.MatchId{
				CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo,
			}, half, half, grandchild, grandchild)
		}
	case returnDisputeChild:
		deadline = f.block.Number + 15
		stand := TournamentStanding{State: model.TournamentStandingInnerWinner, HasCandidate: true, Candidate: childTree.RootHash,
			FinishedAt: finished, FinalState: end, ParentCommitment: local, WinnerExpiresAt: deadline}
		adapter.On("Standing", opts).Return(stand, nil)
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentWinner, ParentCommitment: local,
			PausedAllowance: deadline - finished}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionRecoverable, f.repo.signer, bond.Int64()), nil)
		commitments = []*model.Commitment{{Commitment: childTree.RootHash, FinalStateHash: end, BlockNumber: origin.Number + 1}}
		counts = repository.TournamentEventCounts{CommitmentJoined: 1, StandingChanged: 1}
		adapter.On("CommitmentStanding", opts, [32]byte(childTree.RootHash)).
			Return(CommitmentStanding{Joined: true, FinalState: end, Claimer: f.repo.signer}, nil)
		calldata, err = packDisputeMove("winInnerTournament", child.Address, rootLeft.RootHash, rootRight.RootHash)
	case eliminateDisputeChild:
		stand := TournamentStanding{State: model.TournamentStandingInnerEliminableNoWinner, FinishedAt: finished}
		adapter.On("Standing", opts).Return(stand, nil)
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentEliminable}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionNoWinner, common.Address{}, 0), nil)
		calldata, err = packDisputeMove("eliminateInnerTournament", child.Address)
	}
	require.NoError(t, err)
	f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{child.Address: counts}
	countRead := adapter.On("StructuralEventCounts", opts).Return(structuralEventCounts(counts), nil)
	filter := repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address}
	f.repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
		repository.Pagination{}, false).Return(matches, uint64(len(matches)), nil)
	commitmentRead := f.repo.On("ListCommitments", mock.Anything, f.app.Name,
		filter, repository.Pagination{}, false).Return(commitments, uint64(len(commitments)), nil)

	backend := &childActionBackend{deliveryBackendFake: f.backend, target: target, calldata: calldata}
	f.d.deliveryBackend = backend
	f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)

	if failed != nil {
		f.app.Status = model.ApplicationStatus_Failed
		setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, *failed)
		if move == eliminateDisputeChild {
			f.epoch.Commitment, f.epoch.CommitmentProof = nil, nil
		}
	}
	actions, err := f.d.disputeCalls(ctx, f.app, f.block, f.block, nil)
	if failed != nil && *failed == deploymentMismatch {
		assertIncompatibleAction(t, err)
		require.Empty(t, actions)
		require.Empty(t, f.backend.published)
		return
	}
	if conflict != descriptorAgrees {
		reported := child.Address
		if conflict == descriptorDiffersInRoot {
			require.Equal(t, errProtocolWait, err)
			reported = root.Address
		} else {
			require.NoError(t, err, "one child wait must stay outside the scan error set")
		}
		require.Empty(t, actions)
		require.Empty(t, f.backend.published)
		require.Equal(t, 1, strings.Count(logs.String(), "condition="+descriptorMismatchCondition))
		require.Contains(t, logs.String(), "tournament="+reported.Hex())
		require.Contains(t, logs.String(), fmt.Sprintf("deadline_block=%d", deadline))
		require.Contains(t, logs.String(), "clock_available=true")
		if conflict != descriptorDiffersInUnstoredChild {
			return
		}
		assertPRTPlanDidNotWrite(t, f)
		require.Zero(t, store.writes)

		// On a new head the live child descriptor and its creation match.
		rootKey := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
		rootView := f.d.recentDisputeRoots[rootKey]
		f.backend.advance(f.block.Number + 1)
		f.block = f.chainRef(f.block.Number + 1)
		f.d.observedFacts, f.d.defensesScannedAt = f.block, f.block
		parent.Snapshot.AsOfBlock = f.block.Number
		event.Descriptor.Height++
		desc.Height++
		readDescriptor.Return(desc, nil)
		rootKey.head = f.block
		f.d.recentDisputeRoots[rootKey] = rootView
		actions, err = f.d.disputeCalls(ctx, f.app, f.block, f.block, nil)
	}
	require.NoError(t, err)
	if store != nil {
		require.Empty(t, actions)
		request := f.d.storedDisputeWorker.best
		require.NotNil(t, request)
		result, err := request.prepare(ctx)
		require.NoError(t, err)
		f.d.disputePass.disputeDeliveries[request.key] = result
		actions, err = f.d.disputeCalls(ctx, f.app, f.block, f.block, nil)
		require.NoError(t, err)
	}
	require.Len(t, actions, 1)
	require.Equal(t, defendDispute, actions[0].Key.Kind)
	require.Equal(t, move, actions[0].Key.Move)
	wantMatch := parent.IDHash
	if move == advanceDisputeMatch {
		wantMatch = matches[0].IDHash
	}
	require.Equal(t, wantMatch, actions[0].Key.Match)
	require.Equal(t, deadline, actions[0].Deadline)
	require.Equal(t, target, actions[0].To)
	require.Equal(t, calldata, actions[0].Data)
	if recheckPriorJoin {
		rootKey := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
		rootView := f.d.recentDisputeRoots[rootKey]
		f.backend.advance(f.block.Number + 1)
		f.block = f.chainRef(f.block.Number + 1)
		parent.Snapshot.AsOfBlock, child.Snapshot.AsOfBlock = f.block.Number, f.block.Number
		rootKey.head = f.block
		f.d.recentDisputeRoots[rootKey] = rootView

		prior := &model.Commitment{Commitment: common.HexToHash("0x44aa"), FinalStateHash: end,
			BlockNumber: f.block.Number, SubmitterAddress: f.repo.signer}
		counts = repository.TournamentEventCounts{CommitmentJoined: 1, StandingChanged: 1}
		f.repo.eventCounts[child.Address] = counts
		countRead.Return(structuralEventCounts(counts), nil)
		adapter.On("CommitmentStanding", opts, [32]byte(prior.Commitment)).
			Return(CommitmentStanding{Joined: true, FinalState: end, Claimer: f.repo.signer}, nil)
		commitmentRead.Return([]*model.Commitment{prior}, uint64(1), nil)
		eligibility, err := f.d.Recheck(ctx, f.block, actions[0].Key)
		require.NoError(t, err)
		require.Equal(t, txsender.ProtocolWait, eligibility)
		require.Empty(t, f.backend.published)
		adapter.AssertExpectations(t)
		return
	}
	submitPRTAction(t, f, actions[0])
	require.GreaterOrEqual(t, backend.actionChecks, 2)
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, &target, tx.To())
	require.Equal(t, calldata, tx.Data())
	require.Equal(t, value, tx.Value())
	if pending != nil {
		checkPendingChildArtifact(t, f, actions[0], store, backend, pending)
		require.NotContains(t, logs.String(), "condition=prt_tournament_evidence_incomplete")
		if pending.damage != nil {
			require.Contains(t, logs.String(), pending.expectedDiagnostic)
		}
	}
	adapter.AssertExpectations(t)
}

const pendingChildBisectionHeight = childDisputeHeight - 2

func expectPendingChildBisection(f *deliveryFixture, adapter *tournamentAdapterMock, opts any, child *model.Tournament,
	opening repository.ChildOpening, rivalFinal common.Hash, deadline uint64,
) (*model.Match, []*model.Commitment) {
	rival := common.Hash{0xd1}
	local := opening.Root
	players := []*model.Commitment{
		{Commitment: local, FinalStateHash: opening.FinalStateHash, BlockNumber: child.StartInstant + 1, SubmitterAddress: f.repo.signer},
		{Commitment: rival, FinalStateHash: rivalFinal, BlockNumber: child.StartInstant + 1},
	}
	match := &model.Match{IDHash: crypto.Keccak256Hash(local[:], rival[:]), TournamentAddress: child.Address,
		CommitmentOne: local, CommitmentTwo: rival, BlockNumber: child.StartInstant + 2}
	adapter.On("Standing", opts).Return(TournamentStanding{State: model.TournamentStandingMatchesActive}, nil)
	adapter.On("CommitmentStanding", opts, [32]byte(local)).Return(CommitmentStanding{
		Joined: true, FinalState: opening.FinalStateHash, Claimer: f.repo.signer,
		ClockRunning: true, ClockDeadline: deadline, ClockAllowance: 60,
	}, nil)
	adapter.On("CommitmentStanding", opts, [32]byte(rival)).Return(CommitmentStanding{
		Joined: true, FinalState: rivalFinal, ClockAllowance: 20,
	}, nil)
	adapter.On("MatchSnapshot", opts, [32]byte(local), [32]byte(rival)).Return(ObservedMatchSnapshot{
		Phase: model.MatchPhaseBisecting, TimeoutOutcome: model.MatchTimeoutNone,
		Bisecting: &BisectingMatch{Responder: model.CommitmentSideOne, CurrentHeight: pendingChildBisectionHeight,
			RevealingParent:      model.RepeatedStateHashRoot(opening.FinalStateHash, pendingChildBisectionHeight),
			SegmentStartPosition: new(big.Int), SegmentStartCycle: new(big.Int)},
	}, nil)
	return match, players
}

func checkPendingChildArtifact(t *testing.T, f *deliveryFixture, held plannedAction, storage *childPlannerStore,
	backend *childActionBackend, check *pendingChildArtifactCheck,
) {
	t.Helper()
	ctx := t.Context()
	if check.damage != nil {
		check.damage(t, storage)
	}
	// The old pass had valid bytes and posted a transaction. Even at the
	// same head the next pass must check the current durable rows.
	f.d.disputePass = nil
	f.d.storedDisputeWorker.beginPass()
	beforeChecks := backend.actionChecks
	if !storage.saved.Opening.Valid() {
		requirePendingDisputeKeepsNonce(t, f, held.Key, held.Deadline, nil)
		require.Equal(t, beforeChecks, backend.actionChecks)
		require.Nil(t, f.d.storedDisputeWorker.best, "an invalid opening must not start a payload read")
		require.Len(t, storage.publishedReads, 1)
		require.Nil(t, f.d.disputeWorker.best)
		return
	}
	if check.damage == nil {
		requirePendingDisputeKeepsNonce(t, f, held.Key, held.Deadline, nil)
		require.Equal(t, beforeChecks, backend.actionChecks)
	} else {
		// Admit one read of the damaged rows before verifying the
		// sender against the completed, rejected assembly.
		call, eligibility, err := f.d.decide(ctx, f.block, held.Key, f.d.observedFacts)
		require.Nil(t, call)
		require.Equal(t, txsender.ProtocolWait, eligibility)
		require.ErrorIs(t, err, errDisputeDataUnavailable)
	}
	request := f.d.storedDisputeWorker.best
	require.NotNil(t, request)
	require.Equal(t, held.Deadline, request.expiresAt)
	require.Equal(t, held.Key.Target, request.key.tournament)

	result, err := request.prepare(ctx)
	require.NoError(t, err)
	request.complete(result)
	require.Len(t, storage.publishedReads, 2, "the whole durable collection is read again")
	deliveries := map[disputeWorkKey]disputePreparation{request.key: result}
	if check.damage != nil {
		require.Empty(t, result.data)
		require.NotNil(t, result.childArtifact)
		require.Empty(t, result.childArtifact.siblings)
		require.NotEmpty(t, result.childArtifact.notices)
		requirePendingDisputeKeepsNonce(t, f, held.Key, held.Deadline, deliveries)
		require.Equal(t, beforeChecks, backend.actionChecks)
		require.Nil(t, f.d.disputeWorker.best)
		require.Zero(t, storage.writes)
		require.Zero(t, storage.chunkWrites)
		return
	}

	pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: f.block, disputeDeliveries: deliveries}
	f.d.disputePass, f.d.defensesScannedAt = pass, f.block
	defer func() { f.d.disputePass = nil }()
	report, err := f.d.sender.PublishNext(ctx, pass)
	require.NoError(t, err)
	require.True(t, report.Attempted, "a fresh valid delivery allows the pending join again")
	require.Equal(t, &txsender.Current[actionID]{Action: held.Key}, report.Current)
	require.Len(t, f.backend.published, 2)
	require.Len(t, f.backend.raw, 2)
	require.Equal(t, f.backend.raw[0], f.backend.raw[1], "same request, nonce and fees are retransmitted")
	require.Nil(t, f.d.disputeWorker.best)
}

type childActionBackend struct {
	*deliveryBackendFake
	target       common.Address
	calldata     []byte
	actionChecks int
}

func (b *childActionBackend) Call(ctx context.Context, msg ethereum.CallMsg, block txsender.BlockRef) ([]byte, error) {
	if msg.To != nil && *msg.To == b.target && bytes.Equal(msg.Data, b.calldata) {
		b.actionChecks++
		return nil, nil
	}
	return b.deliveryBackendFake.Call(ctx, msg, block)
}

// liveChildFixture is a sealed root match of the local root with one live
// child tournament. The child accepts joins and has no commitment or match.
type liveChildFixture struct {
	root, child         *model.Tournament
	parent              *model.Match
	event               *itournament.ITournamentNewInnerTournament
	desc                TournamentDescriptor
	view                daveConsensusSnapshot
	local, rival, end   common.Hash
	standing            *mock.Call
	policyDuringRecheck txsender.BlockRef
	heldPolicy          txsender.BlockRef
	policyHistoryReads  int
}

func newLiveChildFixture(t *testing.T, f *deliveryFixture, allowance uint64) *liveChildFixture {
	t.Helper()
	rootTree := merkle.TreeLeaf(*f.epoch.MachineHash).Iterated(canonicalRootHeight)
	proof, err := rootTree.ProveLast()
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &rootTree.RootHash, proof.Siblings
	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: canonicalRootHeight,
		Log2Step: childDisputeHeight, StartInstant: f.epoch.LastBlock,
	}
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	local, rival := rootTree.RootHash, common.HexToHash("0x42")
	agreed, end, otherEnd := common.HexToHash("0x61"), common.HexToHash("0x62"), common.HexToHash("0x63")
	parent := &model.Match{IDHash: crypto.Keccak256Hash(local[:], rival[:]), TournamentAddress: root.Address,
		CommitmentOne: local, CommitmentTwo: rival,
		Snapshot: model.MatchSnapshot{
			AsOfBlock: f.block.Number, Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
			Sealed: &model.MatchSealedSnapshot{AgreeState: agreed, FinalStateOne: end, FinalStateTwo: otherEnd},
		}}
	origin := f.chainRef(105)
	event := &itournament.ITournamentNewInnerTournament{
		ChildTournament: common.HexToAddress("0x1234"), MatchIdHash: parent.IDHash, One: local, Two: rival,
		ContestedFinalStateOne: end, ContestedFinalStateTwo: otherEnd, BondValue: big.NewInt(23),
		Descriptor: itournament.ITournamentTournamentDescriptor{
			InitialHash: agreed, BaseCycle: new(big.Int), Height: childDisputeHeight, Level: 1,
			StartInstant: origin.Number, Allowance: allowance,
		},
		Raw: types.Log{Address: root.Address, BlockNumber: origin.Number, BlockHash: origin.Hash, TxHash: common.HexToHash("0x99")},
	}
	creation, err := childTournamentCreation(root, parent, event)
	require.NoError(t, err)
	desc := creation.Descriptor
	child := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: creation.Address,
		ParentTournamentAddress: &root.Address, ParentMatchIDHash: &parent.IDHash, MaxLevel: root.MaxLevel,
		Level: desc.Level, Height: desc.Height, Kind: desc.Kind, InitialHash: desc.InitialHash, StartInstant: desc.StartInstant,
		Allowance: desc.Allowance, BondValue: creation.BondValue, CreationEvent: &creation.Event,
		ContestedFinalStateOne: creation.ContestedFinalStateOne, ContestedFinalStateTwo: creation.ContestedFinalStateTwo,
		Snapshot: model.TournamentSnapshot{AsOfBlock: f.block.Number,
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionTournamentRunning}},
	}
	rootAdapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
	rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil)
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", child.Address).Return(adapter, nil)
	live := &liveChildFixture{root: root, child: child, parent: parent, event: event, desc: desc, view: view,
		local: local, rival: rival, end: end}
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber == nil && !opts.Pending &&
			(opts.BlockHash == f.block.Hash || opts.BlockHash == live.heldPolicy.Hash || opts.BlockHash == live.policyDuringRecheck.Hash)
	})
	adapter.On("Descriptor", opts).Return(desc, nil)
	adapter.On("BondValue", opts).Return(event.BondValue, nil).Maybe()
	adapter.On("RetrieveAllEvents", mock.Anything, mock.MatchedBy(func(query TournamentEventQuery) bool {
		return query.Start == origin.Number && (query.End == live.heldPolicy.Number || query.End == live.policyDuringRecheck.Number)
	})).Return(&TournamentEvents{}, nil).Run(func(args mock.Arguments) {
		if args.Get(1).(TournamentEventQuery).End == live.heldPolicy.Number {
			live.policyHistoryReads++
		}
	}).Maybe()
	adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentUnsettled}, nil)
	adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionTournamentRunning, common.Address{}, 0), nil)
	live.standing = adapter.On("Standing", opts).Return(TournamentStanding{
		State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true,
	}, nil)
	adapter.On("StructuralEventCounts", opts).Return(structuralEventCounts(repository.TournamentEventCounts{}), nil)
	address := child.Address.Hex()
	f.repo.On("ListTournaments", mock.Anything, f.app.IApplicationAddress.Hex(),
		repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &root.Address},
		repository.Pagination{}, false).Return([]*model.Tournament{child}, uint64(1), nil)
	f.repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
		repository.Pagination{}, false).Return(([]*model.Match)(nil), uint64(0), nil)
	f.repo.On("ListCommitments", mock.Anything, f.app.Name,
		repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
		repository.Pagination{}, false).Return(([]*model.Commitment)(nil), uint64(0), nil)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return(new(f.epoch.Index), nil)
	return live
}

func TestChildJoinRechecksAtNewerHeadReplacesFeesAndRejectsStaleInputs(t *testing.T) {
	t.Run("replaces fees across H to H+1 with fresh read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newDeliveryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
			f.d.pollInterval = time.Second
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger, head: f.block}
			f.d.defaultBlock = model.DefaultBlock_Latest
			latestClient := &ethClientMock{}
			expectDeliveryHeaders(latestClient, f.backend)
			latestClient.On("HeaderByNumber", mock.Anything, mock.MatchedBy(func(number *big.Int) bool {
				return number == nil || number.Sign() < 0
			})).Return(func(context.Context, *big.Int) *types.Header {
				return f.backend.headers[f.backend.latest]
			}, nil).Maybe()
			f.d.client = latestClient
			f.d.observedFacts = f.block
			ctx := t.Context()

			live := newLiveChildFixture(t, f, 15)
			root, parent, event, child, desc := live.root, live.parent, live.event, live.child, live.desc
			local, rival, end, view, standingCall := live.local, live.rival, live.end, live.view, live.standing

			childTree := merkle.TreeLeaf(end).Iterated(childDisputeHeight)
			childProof, err := childTree.ProveLast()
			require.NoError(t, err)
			childLeft, childRight, err := childTree.Subtrees.Children()
			require.NoError(t, err)
			opening := repository.ChildOpening{Attempt: 1, Root: childTree.RootHash, Left: childLeft.RootHash, Right: childRight.RootHash,
				InitialHash: desc.InitialHash, FinalStateHash: end}
			chunks, err := encodeChildChunks(ctx, childDisputeHeight, plannerReplayTree(end, end).periods, opening.Root)
			require.NoError(t, err)
			store := &childPlannerStore{saved: &repository.ChildCollection{Opening: opening, Chunks: chunks}}
			copy(store.saved.JoinProof[:], childProof.Siblings)
			f.d.childOpenings, f.d.childArtifacts, f.d.childAttempts = store, store, store
			calldata, err := packDisputeMove("joinTournament", end, hashSliceToByteSlice(childProof.Siblings),
				childLeft.RootHash, childRight.RootHash)
			require.NoError(t, err)

			rootGeneration := common.HexToHash("0x51")
			originalPolicy := f.block
			live.heldPolicy = originalPolicy
			seedRoot := func() {
				if f.d.recentDisputeRoots == nil {
					f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
				}
				child.Snapshot.AsOfBlock = f.block.Number
				for _, ref := range []txsender.BlockRef{originalPolicy, f.block} {
					p := *parent
					p.Snapshot.AsOfBlock = ref.Number
					f.d.recentDisputeRoots[recentDisputeRootKey{
						application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: ref,
					}] = recentTournament{
						generation: rootGeneration, children: []*itournament.ITournamentNewInnerTournament{event},
						batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{&p},
							Commitments: []*model.Commitment{
								{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: rival},
							}},
					}
				}
			}
			seedRoot()
			f.backend.onHeader = func(context.Context) error {
				seedRoot()
				return nil
			}
			backend := &childActionBackend{deliveryBackendFake: f.backend, target: child.Address, calldata: calldata}
			f.d.deliveryBackend = backend
			advanceDuringSign := false
			signing := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
				if !advanceDuringSign {
					return
				}
				advanceDuringSign = false
				live.policyDuringRecheck = f.block
				next := f.block.Number + 1
				f.backend.advance(next)
				f.backend.headers[next].BaseFee = big.NewInt(10)
				updatePRTView(f, next, view)
				f.d.observedFacts = f.block
				seedRoot()
			}}
			f.d.sender, err = txsender.New[actionID](backend, signing, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
			require.NoError(t, err)

			// First pass reads the proof; second pass posts the join at head H.
			require.NoError(t, f.d.tick(ctx))
			synctest.Wait()
			require.Empty(t, f.backend.published)
			require.NoError(t, f.d.tick(ctx))
			require.Len(t, f.backend.published, 1)
			firstTx := f.backend.published[0]
			require.Equal(t, &child.Address, firstTx.To())
			require.Equal(t, calldata, firstTx.Data())
			require.Equal(t, event.BondValue, firstTx.Value())
			held := f.d.diagnostics.deadlineAction
			require.Equal(t, joinDisputeChild, held.Move)

			// Next pass without handoff schedules a fresh read and does not post.
			require.ErrorIs(t, f.d.tick(ctx), errDisputeDataUnavailable)
			synctest.Wait()
			require.Len(t, f.backend.published, 1)

			// Advance to H+1 with a higher base fee, and advance to H+2 during signing
			// so Recheck revalidates at the newer head before posting the fee replacement.
			next := f.block.Number + 1
			f.backend.advance(next)
			f.backend.headers[next].BaseFee = big.NewInt(10)
			updatePRTView(f, next, view)
			f.d.observedFacts = f.block
			advanceDuringSign = true
			require.NoError(t, f.d.tick(ctx))
			require.Equal(t, next+1, f.block.Number, "signing moves the head to H+2 before Recheck")
			require.Positive(t, live.policyHistoryReads, "the fresh action keeps the policy fixed before signing")
			require.Len(t, f.backend.published, 2)
			replacement := f.backend.published[1]
			require.Equal(t, firstTx.Nonce(), replacement.Nonce())
			require.Equal(t, *firstTx.To(), *replacement.To())
			require.Equal(t, firstTx.Data(), replacement.Data())
			require.Equal(t, firstTx.Value(), replacement.Value())
			require.Positive(t, replacement.GasFeeCap().Cmp(firstTx.GasFeeCap()))
			require.Positive(t, replacement.GasTipCap().Cmp(firstTx.GasTipCap()))
			require.Nil(t, f.d.disputeWorker.active)
			require.NotContains(t, logs.String(), "level=WARN")

			// A different child generation rejects a stale-generation handoff and a stale held join.
			require.ErrorIs(t, f.d.tick(ctx), errDisputeDataUnavailable)
			synctest.Wait()
			f.d.storedDisputeWorker.beginPass()
			staleHandoff := f.d.storedDisputeWorker.handoff
			require.NotNil(t, staleHandoff)
			event.Raw.TxHash = common.HexToHash("0x9a")
			child.CreationEvent.TxHash = event.Raw.TxHash
			seedRoot()
			pass := &deliveryPass{delivery: f.d, pending: &txsender.Current[actionID]{Action: held},
				disputeDeliveries: map[disputeWorkKey]disputePreparation{
					staleHandoff.key: staleHandoff.data,
				}}
			f.d.disputePass, f.d.defensesScannedAt = pass, f.block
			defer func() {
				f.d.disputePass = nil
				f.d.defensesScannedAt = txsender.BlockRef{}
			}()
			call, eligibility, err := f.d.decide(ctx, f.block, held, f.d.observedFacts)
			require.Nil(t, call)
			require.Equal(t, txsender.ProtocolWait, eligibility)
			require.ErrorIs(t, err, errDisputeDataUnavailable, "a handoff from the old child generation must not be reused")
			newKey := f.d.storedDisputeWorker.best.key
			require.NotEqual(t, staleHandoff.key, newKey)
			pass.disputeDeliveries[newKey] = staleHandoff.data
			eligibility, err = pass.Recheck(ctx, f.block, held)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, eligibility, "a held join from the old child generation must be rejected")

			// Closing the join window ends retention conclusively without errDisputeDataUnavailable.
			event.Raw.TxHash = common.HexToHash("0x99")
			child.CreationEvent.TxHash = event.Raw.TxHash
			standingCall.Return(TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: false}, nil)
			closes := desc.StartInstant + desc.Allowance
			updatePRTView(f, closes-1, view)
			f.d.observedFacts = f.block
			seedRoot()
			call, eligibility, err = f.d.decide(ctx, f.block, held, f.d.observedFacts)
			require.NoError(t, err)
			require.Nil(t, call)
			require.Equal(t, txsender.ProtocolWait, eligibility)
		})
	})

	t.Run("policy bond mismatch rejects join call", func(t *testing.T) {
		f := newChildPlannerFixture()
		opening, proof := f.repeatedOpening(t)
		latestChild := *f.batch.Tournament
		policyChild := *f.batch.Tournament
		policyChild.BondValue = model.Uint256{99}
		calls, err := f.d.childJoinCall(f.path, &latestChild, &policyChild, f.parent.IDHash,
			disputeOpening{opening.Left, opening.Right}, proof.Siblings, f.end, 190)
		require.Nil(t, calls)
		require.ErrorContains(t, err, "contradicts its policy creation")
	})
}
