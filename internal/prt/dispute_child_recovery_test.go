// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestChildPlannerRecoversBisectionWithDamagedChunks(t *testing.T) {
	for _, damage := range []string{"absent chunks", "corrupt"} {
		t.Run(damage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				retained, _ := f.repeatedOpening(t)
				f.store.saved = &repository.ChildCollection{Opening: retained}
				if damage == "corrupt" {
					chunks, err := encodeChildChunks(t.Context(), plannerReplayTree(f.end, f.end).periods, retained.Root)
					require.NoError(t, err)
					chunks[0].Periods[0] ^= 1
					f.store.saved.Chunks = chunks
				}
				f.bisecting(retained.Root, f.signer)
				f.replay.next = plannerReplayTree(f.wrong, f.end)

				require.Empty(t, f.pass(t, nil), "the stored chunks must verify before bisection")
				require.Equal(t, 1, f.store.loads)
				require.Zero(t, f.replay.attempts)
				require.Empty(t, f.pass(t, nil), "a different replay root must withhold bisection")
				require.Equal(t, 1, f.replay.attempts)
				require.Contains(t, f.logs.String(), "condition=prt_child_opening_conflict")
				require.Regexp(t, `prt_child_opening_conflict[^\n]*withheld_moves="bisection, seal"`, f.logs.String())
				require.NotRegexp(t, `prt_child_opening_replay_pending[^\n]*operator_action=`, f.logs.String())
				require.Contains(t, f.logs.String(), "retained_root="+retained.Root.Hex())
				require.Contains(t, f.logs.String(), "recalculated_root="+f.differentRoot().Hex())
				require.NotContains(t, f.logs.String(), "condition=prt_child_opening_confirmed")

				f.replay.next = plannerReplayTree(f.end, f.end)
				time.Sleep(time.Second - time.Millisecond)
				require.Empty(t, f.pass(t, nil), "the conflict must wait for the retry interval")
				require.Equal(t, 1, f.replay.attempts)
				time.Sleep(time.Millisecond)
				require.Empty(t, f.pass(t, nil), "the matching replay must finish first")
				require.Equal(t, 2, f.replay.attempts)
				require.Empty(t, f.pass(t, nil), "the planner must prepare the bisection")
				f.requireBisection(t, f.pass(t, nil), retained)
				require.Equal(t, 1, f.store.loads)
				require.Zero(t, f.store.writes)
				require.Equal(t, retained, f.store.saved.Opening)
				require.Contains(t, f.logs.String(), "condition=prt_child_opening_confirmed")
			})
		})
	}
}

func TestChildPlannerProvesSealedStepDuringChunkOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		retained, _ := f.repeatedOpening(t)
		f.store.saved = &repository.ChildCollection{Opening: retained}
		f.replay.next = plannerReplayTree(f.wrong, f.end)
		match := f.bisecting(retained.Root, f.signer)
		require.Empty(t, f.pass(t, nil))
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 1, f.replay.attempts)
		require.Contains(t, f.logs.String(), "condition=prt_child_opening_conflict")

		agree, one, two := common.Hash{0x31}, common.Hash{0x32}, common.Hash{0x33}
		match.Snapshot.Phase = model.MatchPhaseSealed
		match.Snapshot.Bisection = nil
		match.Snapshot.Sealed = &model.MatchSealedSnapshot{AgreeState: agree, FinalStateOne: one, FinalStateTwo: two}
		match.LeafSeal = &model.LeafMatchSeal{
			AgreeState: agree, FinalStateOne: one, FinalStateTwo: two,
			DeadlineOne: 160, DeadlineTwo: 170, EliminableAt: 170, BlockNumber: 105,
		}
		f.batch.Commitments[1].Snapshot = model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: 170, ClockAllowance: 60}
		require.Empty(t, f.pass(t, nil), "the planner must prepare the sealed step")
		calls := f.pass(t, nil)
		require.Len(t, calls, 1)
		require.Equal(t, proveDisputeLeaf, calls[0].Key.Move)
		require.EqualValues(t, 160, calls[0].Deadline)
		expected, err := packDisputeMove("winLeafMatch", itournament.MatchId{
			CommitmentOne: retained.Root, CommitmentTwo: f.peer,
		}, retained.Left, retained.Right, []byte{0xaa})
		require.NoError(t, err)
		require.Equal(t, expected, calls[0].Data)
		require.Equal(t, 1, f.replay.witnessCalls)
		require.Equal(t, 1, f.replay.attempts, "the sealed step must not require a matching replay")
		require.Equal(t, 1, f.store.loads)
		require.Zero(t, f.store.writes)
	})
}

func TestChildPlannerRetriesTheSameVerifiedCollection(t *testing.T) {
	for _, failure := range []struct {
		name  string
		cause error
	}{
		{"database error", errors.New("database unavailable")},
		{"lock timeout", repository.ErrLockTimeout},
	} {
		t.Run(failure.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, expectedProof := f.repeatedOpening(t)
				f.replay.next = plannerReplayTree(f.end, f.end)
				f.store.writeErr = failure.cause

				require.Empty(t, f.pass(t, nil), "calculate the candidate")
				state := f.d.childCollections[f.key]
				require.Equal(t, &opening, state.pending)
				require.Equal(t, expectedProof, state.proof)
				require.Zero(t, f.store.writes)
				require.Empty(t, f.pass(t, nil), "try to store the candidate")
				require.Equal(t, 1, f.store.writes)
				require.NotNil(t, f.store.lastWrite)
				firstWrite := *f.store.lastWrite
				require.NotEmpty(t, firstWrite.Chunks)
				require.Nil(t, f.store.saved)
				require.Contains(t, f.logs.String(), "condition=prt_child_collection_store_failed")
				require.Equal(t, &opening, state.pending)
				require.Equal(t, expectedProof, state.proof)

				f.store.writeErr = nil
				require.Empty(t, f.pass(t, nil), "wait for the retry delay")
				require.Equal(t, 1, f.store.writes)
				time.Sleep(time.Second)
				require.Empty(t, f.pass(t, nil), "the retry must finish before preparing a join")
				require.Equal(t, 2, f.store.writes)
				require.Equal(t, &firstWrite, f.store.saved)
				require.Nil(t, state.pending)
				require.Equal(t, expectedProof, state.proof)
				require.Equal(t, 1, f.replay.attempts)

				calls := f.pass(t, nil)
				require.Len(t, calls, 1)
				require.Equal(t, joinDisputeChild, calls[0].Key.Move)
				expected, err := packDisputeMove("joinTournament",
					f.end, hashSliceToByteSlice(expectedProof.Siblings), opening.Left, opening.Right)
				require.NoError(t, err)
				require.Equal(t, expected, calls[0].Data)
			})
		})
	}
}

func TestChildPlannerReusesLiveCollectionForAnotherChildAtSamePosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening, _ := f.repeatedOpening(t)
		f.replay.next = plannerReplayTree(f.end, f.end)
		chunks, err := encodeChildChunks(t.Context(), f.replay.next.periods, opening.Root)
		require.NoError(t, err)
		f.store.saved = &repository.ChildCollection{Opening: opening, Chunks: chunks}
		f.bisecting(opening.Root, f.signer)

		require.Empty(t, f.pass(t, nil), "load the first child's chunks")
		require.Empty(t, f.pass(t, nil), "prepare the first child's move")
		f.requireBisection(t, f.pass(t, nil), opening)
		require.Equal(t, 1, f.store.headers)
		require.Equal(t, 1, f.store.loads)

		otherParent := *f.parent
		otherParent.CommitmentTwo = common.Hash{0x23}
		otherParent.IDHash = crypto.Keccak256Hash(otherParent.CommitmentOne[:], otherParent.CommitmentTwo[:])
		f.parent = &otherParent
		otherChild := *f.batch.Tournament
		otherChild.Address = common.Address{0x23}
		otherChild.ParentMatchIDHash = &otherParent.IDHash
		f.batch = &repository.TournamentEventBatch{Tournament: &otherChild}
		f.bisecting(opening.Root, f.signer)

		require.Empty(t, f.pass(t, nil), "prepare a separate move for the second child")
		calls := f.pass(t, nil)
		f.requireBisection(t, calls, opening)
		require.Equal(t, otherChild.Address, calls[0].Key.Target)
		require.Equal(t, 1, f.store.headers)
		require.Equal(t, 1, f.store.loads)
		require.Equal(t, 1, f.replay.restores)
		require.Zero(t, f.replay.attempts)
		require.Zero(t, f.store.writes)
	})
}

func TestChildPlannerRejectsInvalidOpeningHalves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening, _ := f.repeatedOpening(t)
		opening.Left = f.wrong
		f.store.saved = &repository.ChildCollection{Opening: opening}
		f.bisecting(opening.Root, f.signer)

		require.Empty(t, f.pass(t, nil))
		require.Zero(t, f.store.loads)
		require.Zero(t, f.store.writes)
		require.Zero(t, f.replay.attempts)
		require.Contains(t, f.logs.String(), "condition=prt_child_opening_invalid")
	})
}

func TestChildPlannerRejectsOpeningFromDifferentBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*repository.ChildOpening)
	}{
		{"initial state", func(o *repository.ChildOpening) { o.InitialHash = common.Hash{0x99} }},
		{"final state", func(o *repository.ChildOpening) { o.FinalStateHash = common.Hash{0x99} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				opening, _ := f.repeatedOpening(t)
				tc.change(&opening)
				f.store.saved = &repository.ChildCollection{Opening: opening}
				f.bisecting(opening.Root, f.signer)

				require.Empty(t, f.pass(t, nil))
				require.Zero(t, f.store.loads)
				require.Zero(t, f.store.writes)
				require.Zero(t, f.replay.attempts)
				require.Contains(t, f.logs.String(), "condition=prt_child_computation_key_conflict")
			})
		})
	}
}

func TestChildPlannerFiltersMatchesAfterJoinCloses(t *testing.T) {
	for _, tc := range []struct {
		name             string
		possibleLocal    bool
		attemptsExpected int
	}{
		{name: "unrelated commitments"},
		{name: "possible copy of local commitment", possibleLocal: true, attemptsExpected: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				final := f.wrong
				if tc.possibleLocal {
					final = f.end
				}
				root := merkle.TreeLeaf(final).Iterated(childDisputeHeight).RootHash
				f.replay.next = plannerReplayTree(f.end, f.end)
				f.bisecting(root, common.Address{0x91})
				f.batch.Commitments[0].Snapshot.ClockDeadline = 205
				f.batch.Commitments[0].FinalStateHash = final
				f.moveHead(190)

				require.Empty(t, f.pass(t, nil))
				require.Equal(t, tc.attemptsExpected, f.replay.attempts)
			})
		})
	}
}

func TestChildPlannerReportsChainCheckRuntime(t *testing.T) {
	for _, owns := range []bool{false, true} {
		t.Run(fmt.Sprint(owns), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				submitter := common.Address{0x91}
				if owns {
					submitter = f.signer
				}
				f.batch.Commitments = []*model.Commitment{{
					Commitment: f.differentRoot(), SubmitterAddress: submitter, FinalStateHash: f.end,
				}}
				f.replay.err = &childChainCheckError{
					phase: "final", expected: f.end, actual: f.wrong,
					runtime: repository.ChildRuntimeEvidence{LibraryVersion: new(uint64(22000))},
				}

				require.Empty(t, f.pass(t, nil))
				log := f.logs.String()
				require.Contains(t, log, "condition=prt_child_chain_check_failed")
				require.Contains(t, log, "own_commitment_observed="+fmt.Sprint(owns))
				require.Contains(t, log, "join_close_block=190")
				require.Contains(t, log, "library_version=22000\n")
			})
		})
	}
}

func TestChildPlannerClassifiesCollectionRPCTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		f.replay.err = errors.Join(errChildCollectionRPCTimeout, machine.ErrDeadlineExceeded)

		require.Empty(t, f.pass(t, nil))
		require.Contains(t, f.logs.String(), "condition=prt_child_collection_rpc_timeout")
		require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")
	})
}

type childPlannerFixture struct {
	d                *delivery
	store            *childPlannerStore
	replay           *childPlannerReplay
	path             disputePath
	root             *model.Tournament
	parent           *model.Match
	batch            *repository.TournamentEventBatch
	key              repository.ChildOpeningKey
	end, wrong, peer common.Hash
	signer           common.Address
	logs             *bytes.Buffer
}

func newChildPlannerFixture() *childPlannerFixture {
	const block = 110
	head := txsender.BlockRef{Number: block, Hash: common.Hash{0x42}}
	f := &childPlannerFixture{
		end: common.Hash{0x11}, wrong: common.Hash{0x12}, peer: common.Hash{0x13}, signer: common.Address{0x15},
		root: &model.Tournament{Address: common.Address{0x11}},
		logs: new(bytes.Buffer), store: new(childPlannerStore), replay: new(childPlannerReplay),
	}
	parentRoot, peerRoot := common.Hash{0x21}, common.Hash{0x22}
	f.parent = &model.Match{
		IDHash: crypto.Keccak256Hash(parentRoot[:], peerRoot[:]), TournamentAddress: f.root.Address,
		CommitmentOne: parentRoot, CommitmentTwo: peerRoot,
		Snapshot: model.MatchSnapshot{AsOfBlock: block, Phase: model.MatchPhaseSealed},
	}
	child := &model.Tournament{
		Address: common.Address{0x12}, Level: 1, Height: childDisputeHeight, InitialHash: common.Hash{0x41},
		Kind: model.TournamentKindLeaf, ParentMatchIDHash: &f.parent.IDHash, ParentTournamentAddress: &f.root.Address,
		StartInstant: 100, Allowance: 90, ContestedFinalStateOne: &f.end, BondValue: model.Uint256{1},
		CreationEvent: &model.TournamentCreationEvent{BlockNumber: 100},
		Snapshot: model.TournamentSnapshot{AsOfBlock: block, Standing: model.TournamentStandingMatchesActive,
			InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentUnsettled}},
	}
	f.batch = &repository.TournamentEventBatch{Tournament: child}
	app := &model.Application{ID: 1, IApplicationAddress: common.Address{0x10}}
	f.path = disputePath{app: app, epoch: &model.Epoch{ApplicationID: app.ID, Index: 2}, head: head, policy: head}
	f.key = repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: f.path.epoch.Index, BaseCycle: child.BaseCycle}
	logger := slog.New(slog.NewTextHandler(f.logs, nil))
	f.d = &delivery{
		Service:       &Service{Logger: logger, txOptsFactory: ethutil.NewStaticTransactOptsFactory(&bind.TransactOpts{From: f.signer})},
		childOpenings: f.store, disputeReplay: f.replay,
		disputeWorker: &disputeWorker{logger: logger, head: head, ready: make(map[disputeWorkKey]preparedDisputeWork),
			retryDelay: time.Second},
	}
	return f
}

func (f *childPlannerFixture) pass(t *testing.T, expected *actionID) []plannedAction {
	t.Helper()
	worker := f.d.disputeWorker
	worker.beginPass()
	pass := &deliveryPass{delivery: f.d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
	f.d.disputePass = pass
	defer func() { f.d.disputePass = nil }()
	if ready := worker.handoff; ready != nil {
		pass.disputeDeliveries[ready.key] = ready.data
		worker.handoff = nil
	}
	calls, err := f.d.planDisputeChild(t.Context(), f.path, f.root, f.parent,
		recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, expected)
	require.NoError(t, err)
	worker.finishPass(t.Context())
	synctest.Wait()
	worker.receive()
	return calls
}

func (f *childPlannerFixture) moveHead(number uint64) {
	head := f.path.head
	head.Number = number
	head.Hash[0]++
	f.path.head, f.path.policy = head, head
	f.d.disputeWorker.observeHead(head)
	f.parent.Snapshot.AsOfBlock = number
	f.batch.Tournament.Snapshot.AsOfBlock = number
	for _, match := range f.batch.Matches {
		match.Snapshot.AsOfBlock = number
	}
}

func (f *childPlannerFixture) bisecting(local common.Hash, submitter common.Address) *model.Match {
	child := f.batch.Tournament
	match := &model.Match{
		IDHash: crypto.Keccak256Hash(local[:], f.peer[:]), TournamentAddress: child.Address,
		CommitmentOne: local, CommitmentTwo: f.peer,
		Snapshot: model.MatchSnapshot{AsOfBlock: f.path.head.Number, Phase: model.MatchPhaseBisecting,
			TimeoutOutcome: model.MatchTimeoutNone, Bisection: &model.MatchBisectionSnapshot{
				Responder: model.CommitmentSideOne, RevealingParent: local, WaitingLeft: f.wrong, WaitingRight: f.wrong,
				CurrentHeight: new(uint64(childDisputeHeight)),
			}},
	}
	f.batch.Matches = []*model.Match{match}
	f.batch.Commitments = append(f.batch.Commitments,
		&model.Commitment{Commitment: local, FinalStateHash: f.end, SubmitterAddress: submitter,
			Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: 160, ClockAllowance: 60}},
		&model.Commitment{Commitment: f.peer, FinalStateHash: f.wrong,
			Snapshot: model.CommitmentSnapshot{ClockAllowance: 20}})
	return match
}

func (f *childPlannerFixture) repeatedOpening(t *testing.T) (repository.ChildOpening, *merkle.Proof) {
	t.Helper()
	tree := merkle.TreeLeaf(f.end).Iterated(childDisputeHeight)
	left, right, err := tree.Subtrees.Children()
	require.NoError(t, err)
	proof := merkle.Leaf(f.end, new(big.Int).SetUint64((1<<childDisputeHeight)-1))
	for height := uint64(0); height < childDisputeHeight; height++ {
		proof.PushHash(merkle.TreeLeaf(f.end).Iterated(height).RootHash)
	}
	return repository.ChildOpening{
		Root: tree.RootHash, Left: left.RootHash, Right: right.RootHash,
		InitialHash: f.batch.Tournament.InitialHash, FinalStateHash: f.end,
	}, proof
}

func (f *childPlannerFixture) differentRoot() common.Hash {
	root := merkle.TreeLeaf(f.end).Iterated(disputePeriodHeight).RootHash
	for height := disputePeriodHeight; height < childDisputeHeight; height++ {
		left := merkle.TreeLeaf(f.wrong).Iterated(height).RootHash
		root = crypto.Keccak256Hash(left[:], root[:])
	}
	return root
}

func (f *childPlannerFixture) requireBisection(t *testing.T, calls []plannedAction, opening repository.ChildOpening) {
	t.Helper()
	require.Len(t, calls, 1)
	require.Equal(t, advanceDisputeMatch, calls[0].Key.Move)
	require.EqualValues(t, 160, calls[0].Deadline)
	revealed := merkle.TreeLeaf(f.end).Iterated(childDisputeHeight - 2).RootHash
	expected, err := packDisputeMove("advanceMatch", itournament.MatchId{
		CommitmentOne: opening.Root, CommitmentTwo: f.peer,
	}, opening.Left, opening.Right, revealed, revealed)
	require.NoError(t, err)
	require.Equal(t, expected, calls[0].Data)
}

type childPlannerStore struct {
	saved, lastWrite       *repository.ChildCollection
	headers, loads, writes int
	writeErr               error
}

func (s *childPlannerStore) GetChildOpening(context.Context, repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	s.headers++
	if s.saved == nil {
		return nil, nil
	}
	return &s.saved.Opening, nil
}

func (s *childPlannerStore) GetChildCollection(context.Context, repository.ChildOpeningKey) (*repository.ChildCollection, error) {
	s.loads++
	return s.saved, nil
}

func (s *childPlannerStore) StoreChildCollection(
	_ context.Context, _ repository.ChildOpeningKey, collection repository.ChildCollection,
) error {
	s.writes++
	s.lastWrite = &collection
	if s.writeErr != nil {
		return s.writeErr
	}
	s.saved = &collection
	return nil
}

type childPlannerReplay struct {
	disputeReplaySource
	next                             *childDisputeTree
	err                              error
	attempts, restores, witnessCalls int
}

func (r *childPlannerReplay) buildChildTree(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, common.Hash,
) (*childDisputeTree, error) {
	r.attempts++
	return r.next, r.err
}

func (r *childPlannerReplay) restoreChildTree(
	_ *model.Application, _ *model.Epoch, _ disputePosition, runs disputeHashRuns,
) *childDisputeTree {
	r.restores++
	return &childDisputeTree{periods: runs, open: r.next.open}
}

func (r *childPlannerReplay) buildLeafWitness(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, *model.Match, common.Hash,
) ([]byte, error) {
	r.witnessCalls++
	return []byte{0xaa}, nil
}

func plannerReplayTree(first, last common.Hash) *childDisputeTree {
	return &childDisputeTree{periods: disputeHashRuns{
		{hash: model.RepeatedStateHashRoot(first, disputePeriodHeight), end: disputePeriodsPerChild - 1},
		{hash: model.RepeatedStateHashRoot(last, disputePeriodHeight), end: disputePeriodsPerChild},
	}, open: func(_ context.Context, period uint64) (disputeHashRuns, error) {
		root := first
		if period == disputePeriodsPerChild-1 {
			root = last
		}
		return disputeHashRuns{{hash: root, end: 1 << disputePeriodHeight}}, nil
	}}
}
