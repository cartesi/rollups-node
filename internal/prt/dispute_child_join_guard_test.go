// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestChildPlannerDoesNotCloseCandidateAfterPriorOwnJoin(t *testing.T) {
	for _, copied := range []bool{false, true} {
		name := "unjoined"
		if copied {
			name = "copied"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, _ := f.repeatedOpening(t)
				f.replay.next = plannerReplayTree(f.end, f.end)
				f.observeOwnJoin()

				require.Empty(t, f.pass(t, nil))
				require.Equal(t, 1, f.replay.attempts)
				candidate := f.d.childCollections[f.key].pending
				require.NotNil(t, candidate)
				require.Equal(t, opening.Root, candidate.Root)
				require.Zero(t, f.store.writes)
				if copied {
					f.bisecting(opening.Root, common.Address{0x91})
				}
				require.Empty(t, f.pass(t, nil), "a different own commitment must prevent closing the new header")
				require.Zero(t, f.store.writes)
				require.Nil(t, f.store.saved)
				f.requireSecondJoinAlarm(t, opening.Root)
			})
		})
	}
}

func TestChildPlannerWarnsAboutUnstoredReplacementAfterJoinCloses(t *testing.T) {
	for _, tc := range []struct {
		name, wantDeadline string
		paused             bool
	}{
		{name: "running", wantDeadline: "205"},
		{name: "paused", wantDeadline: "233", paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, _ := f.repeatedOpening(t)
				f.replay.next = plannerReplayTree(f.end, f.end)
				match := f.bisecting(f.differentRoot(), f.signer)
				f.batch.Commitments[0].Snapshot.ClockDeadline = 205

				require.Empty(t, f.pass(t, nil))
				require.Equal(t, &opening, f.d.childCollections[f.key].pending)
				require.NotContains(t, f.logs.String(), "condition=prt_child_second_join_refused")

				f.batch.Tournament.Snapshot.AcceptsJoins = false
				f.moveHead(191)
				if tc.paused {
					// The signer has 23 blocks left when the peer's clock expires at block 210.
					f.batch.Commitments[0].Snapshot = model.CommitmentSnapshot{ClockAllowance: 23}
					f.batch.Commitments[1].Snapshot.ClockRunning = true
					f.batch.Commitments[1].Snapshot.ClockDeadline = 210
					match.Snapshot.Bisection.Responder = model.CommitmentSideTwo
					match.Snapshot.Bisection.RevealingParent = f.peer
				}
				require.Empty(t, f.pass(t, nil))
				require.Zero(t, f.store.writes)
				log := f.logs.String()
				require.Contains(t, log, "condition=prt_child_second_join_refused")
				require.Contains(t, log, "prior_commitment="+f.differentRoot().Hex())
				require.Contains(t, log, "computed_commitment="+opening.Root.Hex())
				require.Contains(t, log, "parent_match="+f.parent.IDHash.Hex())
				require.Contains(t, log, "join_close_block=190")
				require.Contains(t, log, "prior_clock_deadline_block="+tc.wantDeadline+" ")
				require.Contains(t, log, " deadline_block="+tc.wantDeadline+" ")
			})
		})
	}
}

func TestChildPlannerRefusesSecondJoinFromEveryTreeSource(t *testing.T) {
	for _, source := range []string{"warm", "loaded", "matching replay"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, proof := f.repeatedOpening(t)
				f.replay.next = plannerReplayTree(f.end, f.end)
				switch source {
				case "warm":
					f.cacheOpening(opening, proof)
				case "loaded":
					chunks, err := encodeChildChunks(t.Context(), f.replay.next.periods, opening.Root)
					require.NoError(t, err)
					f.store.saved = &repository.ChildCollection{Opening: opening, Chunks: chunks}
					require.Empty(t, f.pass(t, nil), "load the retained chunks")
					require.Equal(t, 1, f.store.loads)
					require.Equal(t, 1, f.replay.restores)
					require.Zero(t, f.replay.attempts)
					require.Empty(t, f.pass(t, nil), "prepare the join proof")
				case "matching replay":
					f.store.saved = &repository.ChildCollection{Opening: opening}
					require.Empty(t, f.pass(t, nil), "detect the missing chunks")
					require.Equal(t, 1, f.store.loads)
					require.Empty(t, f.pass(t, nil), "replay the retained opening")
					require.Equal(t, 1, f.replay.attempts)
					require.Zero(t, f.replay.restores)
					require.Empty(t, f.pass(t, nil), "prepare the join proof")
				}
				state := f.d.childCollections[f.key]
				require.NotNil(t, state.proof)
				require.Equal(t, opening.Root, state.proof.BuildRoot())

				f.observeOwnJoin()
				require.Empty(t, f.pass(t, nil), "a ready commitment must not replace the signer's observed commitment")
				require.Zero(t, f.store.writes)
				f.requireSecondJoinAlarm(t, opening.Root)
			})
		})
	}
}

func TestChildJoinGuardRechecksCommitmentAfterPlanning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		opening, proof := f.repeatedOpening(t)
		f.cacheOpening(opening, proof)
		calls := f.pass(t, nil)
		require.Len(t, calls, 1)
		require.Equal(t, joinDisputeChild, calls[0].Key.Move)
		require.EqualValues(t, 190, calls[0].Deadline)
		expected, err := packDisputeMove("joinTournament", f.end, hashSliceToByteSlice(proof.Siblings), opening.Left, opening.Right)
		require.NoError(t, err)
		require.Equal(t, expected, calls[0].Data)

		f.moveHead(f.path.head.Number + 1)
		f.observeOwnJoin()
		require.Empty(t, f.pass(t, &calls[0].Key), "the same prepared action is no longer eligible on the fresh view")
		path := f.path
		path.parentMatch = f.parent.IDHash
		rechecked, err := f.d.joinDisputeChild(t.Context(), path, f.batch, f.parent, opening.Root,
			disputeOpening{opening.Left, opening.Right}, proof.Siblings, f.end, 190)
		require.NoError(t, err)
		require.Empty(t, rechecked, "the common join helper must enforce the same guard")
		require.Zero(t, f.store.writes)
		f.requireSecondJoinAlarm(t, opening.Root)
	})
}

func TestChildPlannerWaitsForCreationInPolicyView(t *testing.T) {
	errPolicyRead := errors.New("policy read reached the Dave adapter")
	for _, tc := range []struct {
		name                 string
		blocksBeforeCreation uint64
		policyReads          int
		err                  error
	}{
		{"before_creation", 1, 0, nil},
		{"at_creation", 0, 1, errPolicyRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, proof := f.repeatedOpening(t)
				f.cacheOpening(opening, proof)
				f.setChildPolicyBlock(f.batch.Tournament.CreationEvent.BlockNumber - tc.blocksBeforeCreation)
				require.Less(t, f.path.policy.Number, f.path.head.Number)

				// A distinct error records entry to the policy read without serving a second chain view.
				factory := &adapterFactoryMock{}
				factory.On("CreateDaveConsensusAdapter", f.path.app.IConsensusAddress).Return(nil, errPolicyRead).Maybe()
				f.d.adapterFactory = factory
				f.d.disputeWorker.beginPass()
				calls, err := f.d.planDisputeChild(t.Context(), f.path, f.root, f.parent,
					recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, nil)
				f.d.disputeWorker.finishPass(t.Context())
				synctest.Wait()
				f.d.disputeWorker.receive()

				factory.AssertNumberOfCalls(t, "CreateDaveConsensusAdapter", tc.policyReads)
				require.ErrorIs(t, err, tc.err)
				require.Empty(t, calls)
			})
		})
	}
}

func TestPolicyChildJoinWaitsForSealedParent(t *testing.T) {
	f := newChildPlannerFixture()
	f.setChildPolicyBlock(f.batch.Tournament.CreationEvent.BlockNumber - 1)
	f.path.epoch.TournamentAddress = &f.root.Address
	parent := *f.parent
	parent.Snapshot = model.MatchSnapshot{AsOfBlock: f.path.policy.Number, Phase: model.MatchPhaseBisecting}
	key := recentDisputeRootKey{application: f.path.app.ID, epoch: f.path.epoch.Index, root: f.root.Address, head: f.path.policy}
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		key: {batch: &repository.TournamentEventBatch{Tournament: f.root, Matches: []*model.Match{&parent}}},
	}
	factory := &adapterFactoryMock{}
	factory.On("CreateDaveConsensusAdapter", f.path.app.IConsensusAddress).Return(&daveConsensusAdapterMock{}, nil).Once()
	f.d.adapterFactory = factory

	repo := &prtRepositoryMock{}
	errChildRead := errors.New("policy read reached the child repository")
	repo.On(getTournamentMethod, mock.Anything, f.path.app.IApplicationAddress.Hex(), f.batch.Tournament.Address.Hex()).
		Return(nil, errChildRead).Maybe()
	f.d.repository = repo

	child, err := f.d.policyChildJoin(t.Context(), f.path, f.batch.Tournament, f.parent.IDHash)
	repo.AssertNumberOfCalls(t, getTournamentMethod, 0)
	require.ErrorIs(t, err, errProtocolWait)
	require.Nil(t, child)
	factory.AssertExpectations(t)
}

func (f *childPlannerFixture) setChildPolicyBlock(number uint64) {
	policy := txsender.BlockRef{Number: number, Hash: common.Hash{0x43}}
	f.path.policy = policy
	// These endpoints were already proved in this pass. This test starts after that chain read.
	f.d.disputeBranches[0] = disputeBranch{
		head: f.path.head, tail: policy, recent: map[uint64]txsender.BlockRef{policy.Number: policy},
	}
}

func TestChildPlannerDefendsExactChildJoinFromAnotherSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		opening, proof := f.repeatedOpening(t)
		f.cacheOpening(opening, proof)
		f.observeOwnJoin()
		f.bisecting(opening.Root, common.Address{0x91})

		require.Empty(t, f.pass(t, nil), "the planner must prepare the exact commitment's bisection")
		f.requireBisection(t, f.pass(t, nil), opening)
		require.Zero(t, f.store.writes)
		require.NotContains(t, f.logs.String(), "condition=prt_child_second_join_refused")
	})
}

func (f *childPlannerFixture) cacheOpening(opening repository.ChildOpening, proof *merkle.Proof) {
	f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{
		f.key: {opening: &opening, tree: plannerReplayTree(f.end, f.end), proof: proof},
	}
}

func (f *childPlannerFixture) observeOwnJoin() {
	f.batch.Commitments = append(f.batch.Commitments, &model.Commitment{
		Commitment: f.differentRoot(), SubmitterAddress: f.signer, FinalStateHash: f.end,
		BlockNumber: f.path.head.Number, Snapshot: model.CommitmentSnapshot{ClockDeadline: 175},
	})
}

func (f *childPlannerFixture) requireSecondJoinAlarm(t *testing.T, computed common.Hash) {
	t.Helper()
	logs := f.logs.String()
	require.Contains(t, logs, "condition=prt_child_second_join_refused")
	require.Contains(t, logs, "prior_commitment="+f.differentRoot().Hex())
	require.Contains(t, logs, "computed_commitment="+computed.Hex())
	require.Contains(t, logs, "parent_match="+f.parent.IDHash.Hex())
	require.Contains(t, logs, "join_close_block=190")
	require.Contains(t, logs, "prior_clock_deadline_block=175")
}
