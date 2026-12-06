// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"sort"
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
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestChildPlannerFillsMissingChunkOnlyAfterFold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		missing := f.store.saved.Chunks[0]
		f.store.saved.Chunks = f.store.saved.Chunks[1:]
		f.bisecting(opening.Root, f.signer)
		layout, err := childPeriodLayout(childDisputeHeight)
		require.NoError(t, err)
		wrongPeriod := model.RepeatedStateHashRoot(f.wrong, disputePeriodHeight)
		wrong, err := encodeChildChunk(t.Context(), disputeHashRuns{{hash: wrongPeriod, end: layout.width}}, 0, layout.width)
		require.NoError(t, err)
		f.replay.fill = []repository.ChildPeriodChunk{wrong}

		require.Empty(t, f.pass(t, nil), "read the missing position")
		require.Empty(t, f.pass(t, nil), "fill the missing position")
		require.Empty(t, f.pass(t, nil), "the replacement fails its collection fold")
		require.Empty(t, f.pass(t, nil), "the wrong bytes still cannot be used")
		require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_check_failed")
		require.Contains(t, f.logs.String(), "deadline_block=160")
		require.Zero(t, f.store.chunkWrites)

		f.replay.fill = []repository.ChildPeriodChunk{missing}
		require.Empty(t, f.pass(t, nil), "fill the same position from the correct runtime")
		require.Empty(t, f.pass(t, nil), "write the checked candidate")
		require.Equal(t, 1, f.store.chunkWrites)
		require.Empty(t, f.pass(t, nil), "read the stored replacement")
		f.requireBisection(t, f.pass(t, nil), opening)
		require.Equal(t, [][]int32{{0}, {0}}, f.replay.filled)
		require.Zero(t, f.replay.attempts, "a published collection does not need continuous collection")
	})
}

func TestChildPlannerProvesSealedStepDuringChunkOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		retained := f.seedPublishedChild(t)
		f.store.saved.Chunks[0].Periods[0] ^= 1
		match := f.bisecting(retained.Root, f.signer)
		require.Empty(t, f.pass(t, nil))
		require.Empty(t, f.pass(t, nil))
		require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_invalid")
		reads := len(f.store.publishedReads)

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
		require.Zero(t, f.replay.attempts, "the sealed step does not collect the child tree")
		require.Len(t, f.store.publishedReads, reads, "the sealed step does not read publication payloads")
		require.Zero(t, f.store.writes)
	})
}

func TestChildPlannerPreservesWrongChunkWithAnotherChunkMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		chunks := f.store.saved.Chunks
		chunks[0].Periods[0] ^= 1
		f.store.saved.Chunks = chunks[:len(chunks)-1]
		f.bisecting(opening.Root, f.signer)
		wrong := bytes.Clone(chunks[0].Periods)

		require.Empty(t, f.pass(t, nil))
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, []repository.ChildOpeningKey{f.key, f.key}, f.store.publishedReads)
		require.Equal(t, wrong, f.store.saved.Chunks[0].Periods)
		require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_invalid")
		require.Contains(t, f.logs.String(), fmt.Sprintf("observed_sha256=%x", repository.ChildChunkDigest(chunks[0])))
		require.Contains(t, f.logs.String(), "deadline_block=160")
		require.NotContains(t, f.logs.String(), "condition=prt_dispute_artifact_missing")
		require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")
		require.Nil(t, f.d.disputeWorker.active)
		require.Zero(t, f.replay.attempts)
		require.Empty(t, f.d.childArtifactWrites)
	})
}

func TestPendingChildJoinStaysInconclusiveUntilOpeningIsDurable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		opening, _ := f.repeatedOpening(t)
		f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: {pending: &opening}}
		f.store.writeErr = repository.ErrLockTimeout

		calls, err := f.plan(t, &actionID{Move: joinDisputeChild})
		require.Empty(t, calls)
		require.ErrorIs(t, err, errDisputeDataUnavailable)
		require.Equal(t, 1, f.store.writes, "the store job was admitted")
		require.Nil(t, f.store.saved, "a candidate alone does not make this held join conclusive")
	})
}

func TestChildPlannerRetriesTheSameVerifiedCollection(t *testing.T) {
	for _, failure := range []struct {
		name      string
		cause     error
		confirmed bool
	}{
		{"database error", errors.New("database unavailable"), true},
		{"lock timeout", repository.ErrLockTimeout, false},
		{"missing COMMIT response", repository.ErrChildCommitUncertain, false},
	} {
		t.Run(failure.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				opening, expectedProof := f.repeatedOpening(t)
				f.replay.next = plannerReplayTree(f.end, f.end)
				f.store.writeErr = failure.cause

				require.Empty(t, f.pass(t, nil), "calculate the candidate")
				require.Zero(t, f.store.writes)
				require.Empty(t, f.pass(t, nil), "try to store the candidate")
				require.Equal(t, 1, f.store.writes)
				require.NotNil(t, f.store.lastWrite)
				firstWrite := *f.store.lastWrite
				require.Equal(t, opening.Root, firstWrite.Opening.Root)
				require.NotEmpty(t, firstWrite.Chunks)
				require.NotEqual(t, firstWrite.Sessions[0].ID, firstWrite.ProofSession.ID)
				require.Equal(t, expectedProof.Siblings[:len(firstWrite.JoinProof)], firstWrite.JoinProof[:])
				require.Nil(t, f.store.saved)
				require.NotContains(t, f.logs.String(), "condition=prt_dispute_artifact_store_failed")
				require.Empty(t, f.pass(t, nil), "retry the same write without a new proof")
				require.Equal(t, &firstWrite, f.store.lastWrite)

				f.store.writeErr = nil
				require.Empty(t, f.pass(t, nil), "commit the verified candidate")
				require.Equal(t, 3, f.store.writes)
				require.Equal(t, &firstWrite, f.store.lastWrite)
				if failure.confirmed {
					require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_store_failed")
				} else {
					require.NotContains(t, f.logs.String(), "condition=prt_dispute_artifact_store_failed")
				}
				require.Equal(t, 1, f.replay.attempts)
				require.Len(t, f.replay.periods, 1, "the separate proof machine opens the period once")
				require.Empty(t, f.pass(t, nil), "read the new publication")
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

func TestChildPlannerWithholdsInvalidProofOfConfirmedClose(t *testing.T) {
	for _, state := range []string{"altered", "absent"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newChildPlannerFixture()
				f.batch.Tournament.Snapshot.AcceptsJoins = true
				f.replay.next = plannerReplayTree(f.end, f.end)

				require.Empty(t, f.pass(t, nil), "prepare the collection and proof")
				require.Empty(t, f.pass(t, nil), "write publication")
				require.NotNil(t, f.store.saved)
				saved := f.store.saved.JoinProof
				if state == "altered" {
					f.store.saved.JoinProof[0][0] ^= 1
				} else {
					f.store.saved.JoinProof = repository.ChildJoinProof{}
				}
				require.Empty(t, f.pass(t, nil), "SELECT and authenticate the proof")
				require.Empty(t, f.pass(t, nil), "the confirmed but invalid row cannot produce a join")
				require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_readback_invalid")
				require.NotContains(t, f.logs.String(), "save and remove")
				require.Equal(t, 1, f.replay.attempts, "a bad readback must not start another collection")
				require.Equal(t, 1, f.store.writes)

				f.store.saved.JoinProof = saved
				require.Empty(t, f.pass(t, nil), "read and authenticate restored proof")
				calls := f.pass(t, nil)
				require.Len(t, calls, 1)
				require.Equal(t, joinDisputeChild, calls[0].Key.Move)
				require.Empty(t, f.d.childArtifactWrites)
			})
		})
	}
}

func TestChildPlannerReusesLiveCollectionForAnotherChildAtSamePosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		f.bisecting(opening.Root, f.signer)

		require.Empty(t, f.pass(t, nil), "assemble the first child's move from storage")
		f.requireBisection(t, f.pass(t, nil), opening)
		require.Equal(t, []repository.ChildOpeningKey{f.key}, f.store.publishedReads)

		otherParent := *f.parent
		otherParent.CommitmentTwo = common.Hash{0x23}
		otherParent.IDHash = crypto.Keccak256Hash(otherParent.CommitmentOne[:], otherParent.CommitmentTwo[:])
		f.parent = &otherParent
		otherChild := *f.batch.Tournament
		otherChild.Address = common.Address{0x23}
		otherChild.ParentMatchIDHash = &otherParent.IDHash
		f.batch = &repository.TournamentEventBatch{Tournament: &otherChild}
		f.bisecting(opening.Root, f.signer)

		require.Empty(t, f.pass(t, nil), "assemble the sibling's move in a new snapshot")
		calls := f.pass(t, nil)
		f.requireBisection(t, calls, opening)
		require.Equal(t, otherChild.Address, calls[0].Key.Target)
		require.Equal(t, []repository.ChildOpeningKey{f.key, f.key}, f.store.publishedReads)
		require.Zero(t, f.replay.attempts)
		require.Zero(t, f.store.writes)
	})
}

func TestPublishedChildJoinHandoffStaysWithItsConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		first := *f.batch.Tournament
		first.Snapshot.AcceptsJoins = true
		secondParent := *f.parent
		secondParent.CommitmentTwo = common.Hash{0x23}
		secondParent.IDHash = crypto.Keccak256Hash(secondParent.CommitmentOne[:], secondParent.CommitmentTwo[:])
		second := first
		second.Address = common.Address{0x24}
		second.ParentMatchIDHash = &secondParent.IDHash
		second.Allowance = 75

		ctx := t.Context()
		worker := f.d.storedDisputeWorker
		beginPass := func() {
			worker.beginPass()
			pass := &deliveryPass{delivery: f.d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
			if ready := worker.handoff; ready != nil {
				pass.disputeDeliveries[ready.key] = ready.data
				worker.handoff = nil
			}
			f.d.disputePass = pass
		}
		defer func() { f.d.disputePass = nil }()
		join := func(child *model.Tournament, parent *model.Match) []plannedAction {
			path := f.path
			// Both children use the same computation and generation. Only their
			// tournament and sealed parent distinguish the join preparations.
			path.parentMatch, path.generation = parent.IDHash, common.Hash{0x45}
			closes := child.StartInstant + child.Allowance
			work := childCollectionWork{path: path, child: child, key: f.key, final: f.end, closes: closes, expires: closes}
			calls, err := f.d.preparePublishedChildJoin(ctx, work, &repository.TournamentEventBatch{Tournament: child}, parent, opening)
			require.NoError(t, err)
			return calls
		}
		_, last := f.repeatedOpening(t)
		proof := make([][32]byte, len(last.Siblings))
		for i, sibling := range last.Siblings {
			proof[i] = sibling
		}
		abi, err := itournament.ITournamentMetaData.GetAbi()
		require.NoError(t, err)
		want, err := abi.Pack("joinTournament", f.end, proof, opening.Left, opening.Right)
		require.NoError(t, err)
		requireJoin := func(calls []plannedAction, target common.Address, parent common.Hash, deadline uint64) {
			require.Len(t, calls, 1)
			require.Equal(t, joinDisputeChild, calls[0].Key.Move)
			require.Equal(t, target, calls[0].Key.Target)
			require.Equal(t, target, calls[0].To)
			require.Equal(t, parent, calls[0].Key.Match)
			require.Equal(t, deadline, calls[0].Deadline)
			require.Equal(t, big.NewInt(1), calls[0].Value)
			require.Equal(t, want, calls[0].Data)
		}

		release := make(chan struct{})
		defer func() {
			if release != nil {
				close(release)
			}
		}()
		firstRead := release
		f.store.beforePublishedRead = func(ctx context.Context) error {
			select {
			case <-firstRead:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		beginPass()
		require.Empty(t, join(&first, f.parent))
		worker.finishPass(ctx)
		synctest.Wait()
		require.Equal(t, []repository.ChildOpeningKey{f.key}, f.store.publishedReads)

		beginPass()
		require.NotNil(t, worker.active)
		require.Empty(t, join(&second, &secondParent), "the earlier join arrives while the first read is active")
		close(release)
		release = nil
		synctest.Wait()

		beginPass()
		require.Empty(t, join(&second, &secondParent), "the first handoff belongs to the first consumer")
		requireJoin(join(&first, f.parent), common.Address{0x12}, f.parent.IDHash, 190)
		worker.finishPass(ctx)
		synctest.Wait()

		beginPass()
		require.Empty(t, join(&first, f.parent), "the second handoff belongs to the second consumer")
		requireJoin(join(&second, &secondParent), common.Address{0x24}, secondParent.IDHash, 175)
		require.Equal(t, []repository.ChildOpeningKey{f.key, f.key}, f.store.publishedReads)
		require.Zero(t, f.store.writes)
		require.Nil(t, f.d.disputeWorker.best, "the stored join preparations do not use the machine slot")
	})
}

func TestChildPlannerWaitsForPendingPeriodWriteBeforeSending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		match := f.bisecting(opening.Root, f.signer)
		match.Snapshot.Bisection.CurrentHeight = new(uint64(2))
		match.Snapshot.Bisection.RevealingParent = model.RepeatedStateHashRoot(f.end, 2)
		f.replay.next = plannerReplayTree(f.end, f.end)
		raw, err := encodeDisputePeriod(disputeHashRuns{{hash: f.end, end: 1 << disputePeriodHeight}})
		require.NoError(t, err)
		f.store.periods[0] = raw
		require.Empty(t, f.pass(t, nil), "read a healthy publication")
		ready := f.pass(t, nil)
		require.Len(t, ready, 1)
		child := model.RepeatedStateHashRoot(f.end, 1)
		want, err := packDisputeMove("advanceMatch", itournament.MatchId{
			CommitmentOne: opening.Root, CommitmentTwo: f.peer,
		}, child, child, f.end, f.end)
		require.NoError(t, err)
		require.Equal(t, want, ready[0].Data)

		delete(f.store.periods, 0)
		f.store.writeErr = errors.New("database rejected period PUT")
		for _, phase := range []string{"read absent period", "replay missing period", "first PUT", "second PUT"} {
			calls, err := f.plan(t, &ready[0].Key)
			require.ErrorIs(t, err, errDisputeDataUnavailable, phase)
			require.Empty(t, calls, phase)
		}
		require.Equal(t, [][]byte{raw, raw}, f.store.periodWrites)
		require.Equal(t, []uint64{0}, f.replay.periods)
		require.Nil(t, f.store.periods[0])

		f.store.writeErr = nil
		calls, err := f.plan(t, &ready[0].Key)
		require.ErrorIs(t, err, errDisputeDataUnavailable, "committing the stored candidate does not deliver a move")
		require.Empty(t, calls)
		require.Equal(t, raw, f.store.periods[0])
		require.Equal(t, [][]byte{raw, raw, raw}, f.store.periodWrites)
		require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_store_failed")
		require.Contains(t, f.logs.String(), "deadline_block=160")

		calls, err = f.plan(t, &ready[0].Key)
		require.ErrorIs(t, err, errDisputeDataUnavailable, "an independent read must assemble the call")
		require.Empty(t, calls)
		calls = f.pass(t, &ready[0].Key)
		require.Len(t, calls, 1)
		require.Equal(t, ready[0].Key, calls[0].Key)
		require.Equal(t, want, calls[0].Data)
		require.Equal(t, []uint64{0}, f.replay.periods)
		require.Len(t, f.store.publishedReads, 6)
		require.Equal(t, []uint64{0, 0, 0, 0, 0, 0}, f.store.periodReads)
		require.Empty(t, f.d.childArtifactWrites)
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
		require.Empty(t, f.store.publishedReads)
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
				require.Empty(t, f.store.publishedReads)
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
		Address: common.Address{0x12}, Level: 1, MaxLevel: 2, Height: childDisputeHeight, InitialHash: common.Hash{0x41},
		Kind: model.TournamentKindLeaf, ParentMatchIDHash: &f.parent.IDHash, ParentTournamentAddress: &f.root.Address,
		StartInstant: 100, Allowance: 90, ContestedFinalStateOne: &f.end, BondValue: model.Uint256{1},
		CreationEvent: &model.TournamentCreationEvent{BlockNumber: 100},
		Snapshot: model.TournamentSnapshot{AsOfBlock: block, Standing: model.TournamentStandingMatchesActive,
			InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentUnsettled}},
	}
	f.batch = &repository.TournamentEventBatch{Tournament: child}
	app := &model.Application{ID: 1, IApplicationAddress: common.Address{0x10},
		ConsensusType: model.Consensus_PRT, PRTRootLog2Step: new(uint64(childDisputeHeight))}
	layout, _ := app.PRTLayout() // The fixture gives the canonical step above.
	f.path = disputePath{app: app, epoch: &model.Epoch{ApplicationID: app.ID, Index: 2}, head: head, policy: head,
		layout: layout, assessment: deploymentSnapshot{State: deploymentCompatible, Evidence: compatibleDeploymentEvidence(head)}}
	f.key = repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: f.path.epoch.Index, BaseCycle: child.BaseCycle}
	logger := slog.New(slog.NewTextHandler(f.logs, nil))
	f.d = &delivery{
		Service:       &Service{Logger: logger, txOptsFactory: ethutil.NewStaticTransactOptsFactory(&bind.TransactOpts{From: f.signer})},
		childOpenings: f.store, disputeReplay: f.replay,
		disputeWorker: &disputeWorker{logger: logger, head: head, retryDelay: time.Second},
	}
	// These planning fixtures exercise continuous fallback. Tests of a live
	// incremental attempt install their own repository and machine.
	f.store.attempt = &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckFinal}
	f.store.periods = make(map[uint64][]byte)
	f.d.childAttempts, f.d.childArtifacts = f.store, f.store
	f.d.storedDisputeWorker = &disputeWorker{logger: logger, head: head, retryDelay: time.Second}
	return f
}

func (f *childPlannerFixture) pass(t *testing.T, expected *actionID) []plannedAction {
	t.Helper()
	calls, err := f.plan(t, expected)
	require.NoError(t, err)
	return calls
}

func (f *childPlannerFixture) seedPublishedChild(t *testing.T) repository.ChildOpening {
	t.Helper()
	opening, proof := f.repeatedOpening(t)
	opening.Attempt = 1
	reference := plannerReplayTree(f.end, f.end)
	chunks, err := encodeChildChunks(t.Context(), reference.height, reference.periods, opening.Root)
	require.NoError(t, err)
	f.store.saved = &repository.ChildCollection{Opening: opening, Chunks: chunks}
	copy(f.store.saved.JoinProof[:], proof.Siblings)
	return opening
}

func (f *childPlannerFixture) plan(t *testing.T, expected *actionID) ([]plannedAction, error) {
	t.Helper()
	pass := &deliveryPass{delivery: f.d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
	f.d.disputePass = pass
	defer func() { f.d.disputePass = nil }()
	for _, worker := range f.d.disputeWorkers() {
		if worker == nil {
			continue
		}
		worker.beginPass()
		if ready := worker.handoff; ready != nil {
			pass.disputeDeliveries[ready.key] = ready.data
			worker.handoff = nil
		}
	}
	path := f.path
	calls, err := f.d.planDisputeChild(t.Context(), path, f.root, f.parent,
		recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, expected)
	for _, worker := range f.d.disputeWorkers() {
		if worker != nil {
			worker.finishPass(t.Context())
		}
	}
	synctest.Wait()
	// Expose the machine's write backlog to the fixture. A handoff still
	// becomes available to the planner only at the start of its next pass.
	f.d.disputeWorker.receive()
	return calls, err
}

func (f *childPlannerFixture) moveHead(number uint64) {
	head := f.path.head
	head.Number = number
	head.Hash[0]++
	f.path.head, f.path.policy = head, head
	for _, worker := range f.d.disputeWorkers() {
		if worker != nil {
			worker.observeHead(head)
		}
	}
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
	repository.ChildAttemptRepository // Incremental collection cases have their own repository fixture.
	saved, lastWrite                  *repository.ChildCollection
	headers, writes                   int
	writeErr                          error
	attempt                           *repository.ChildAttempt
	chunkWrites                       int
	publishedReads                    []repository.ChildOpeningKey
	periods                           map[uint64][]byte
	periodReads                       []uint64
	periodWrites                      [][]byte
	metadataCheck                     func(repository.ChildOpeningKey) error
	beforePublishedRead               func(context.Context) error
}

var _ repository.ChildArtifactRepository = (*childPlannerStore)(nil)
var _ repository.ChildAttemptRepository = (*childPlannerStore)(nil)

func (s *childPlannerStore) GetChildAttempt(
	_ context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts,
) (repository.ChildAttemptSnapshot, error) {
	if s.saved == nil {
		return repository.ChildAttemptSnapshot{Attempt: s.attempt}, nil
	}
	return repository.ChildAttemptSnapshot{Opening: new(s.saved.Opening)}, nil
}

func (s *childPlannerStore) StoreChildContinuousCollection(
	_ context.Context, _ repository.ChildOpeningKey, collection repository.ChildCollection,
) (repository.ChildOpening, error) {
	s.writes++
	s.lastWrite = new(collection)
	if s.writeErr != nil {
		return repository.ChildOpening{}, s.writeErr
	}
	collection.Opening.Attempt = 2
	collection.Opening.ProofSession = collection.ProofSession.ID
	s.saved = &collection
	return collection.Opening, nil
}

func (s *childPlannerStore) CheckChildAttemptCreation(_ context.Context, key repository.ChildOpeningKey) error {
	if s.metadataCheck != nil {
		return s.metadataCheck(key)
	}
	return nil
}

func (s *childPlannerStore) CheckPublishedChildAttempt(
	_ context.Context, _ repository.ChildOpeningKey, opening repository.ChildOpening,
) error {
	if s.saved == nil || s.saved.Opening != opening {
		return repository.ErrChildOpeningConflict
	}
	return nil
}

func (s *childPlannerStore) GetPublishedChild(
	ctx context.Context, key repository.ChildOpeningKey, query repository.PublishedChildQuery,
) (*repository.PublishedChildSnapshot, error) {
	s.publishedReads = append(s.publishedReads, key)
	if before := s.beforePublishedRead; before != nil {
		if err := before(ctx); err != nil {
			return nil, err
		}
	}
	if s.saved == nil {
		return nil, nil
	}
	view := &repository.PublishedChildSnapshot{Opening: s.saved.Opening, Chunks: slices.Clone(s.saved.Chunks)}
	for i, chunk := range view.Chunks {
		view.Chunks[i].Periods = bytes.Clone(chunk.Periods)
	}
	if query.JoinProof && s.saved.JoinProof != (repository.ChildJoinProof{}) {
		for _, sibling := range s.saved.JoinProof {
			view.JoinProof = append(view.JoinProof, sibling[:]...)
		}
	}
	if query.JoinProofDigest && view.JoinProof != nil {
		sum := sha256.Sum256(view.JoinProof)
		view.JoinProofDigest = sum[:]
	}
	if query.Sessions {
		for _, session := range s.saved.Sessions {
			view.Sessions = append(view.Sessions, session.ID)
		}
	}
	if query.Inspect != nil {
		err := query.Inspect(view, func(index uint64) ([]byte, error) {
			s.periodReads = append(s.periodReads, index)
			return bytes.Clone(s.periods[index]), nil
		})
		if err != nil {
			return nil, err
		}
	}
	if query.NeedCollectionDigest != nil && query.NeedCollectionDigest(view) {
		view.CollectionDigestError = errors.New("fixture does not compute PostgreSQL collection digests")
	}
	return view, nil
}

func (s *childPlannerStore) StorePublishedChildChunks(
	_ context.Context, _ repository.ChildOpeningKey, opening repository.ChildOpening, chunks []repository.ChildPeriodChunk,
	sessions []repository.ChildSession,
) ([]repository.ChildChunkReceipt, error) {
	s.chunkWrites++
	if s.saved == nil || s.saved.Opening != opening {
		return nil, repository.ErrChildOpeningConflict
	}
	var receipts []repository.ChildChunkReceipt
	for _, chunk := range chunks {
		s.saved.Chunks = append(s.saved.Chunks, chunk)
		receipts = append(receipts, repository.ChildChunkReceipt{Index: chunk.Index, Session: chunk.Session,
			Digest: repository.ChildChunkDigest(chunk)})
	}
	sort.Slice(s.saved.Chunks, func(i, j int) bool { return s.saved.Chunks[i].Index < s.saved.Chunks[j].Index })
	s.saved.Sessions = append(s.saved.Sessions, sessions...)
	return receipts, nil
}

func (s *childPlannerStore) StoreOpenedChildPeriod(
	_ context.Context, _ repository.ChildOpeningKey, opening repository.ChildOpening, index uint64, payload []byte,
) (repository.ChildPeriodReceipt, error) {
	s.periodWrites = append(s.periodWrites, bytes.Clone(payload))
	if s.writeErr != nil {
		return repository.ChildPeriodReceipt{}, s.writeErr
	}
	if s.saved == nil || s.saved.Opening != opening {
		return repository.ChildPeriodReceipt{}, repository.ErrChildOpeningConflict
	}
	if s.periods[index] != nil {
		return repository.ChildPeriodReceipt{}, errors.New("unexpected overwrite of a child period")
	}
	s.periods[index] = bytes.Clone(payload)
	return repository.ChildPeriodReceipt{Index: index, Digest: sha256.Sum256(payload)}, nil
}

func (s *childPlannerStore) GetChildOpening(context.Context, repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	s.headers++
	if s.saved == nil {
		return nil, nil
	}
	return &s.saved.Opening, nil
}

type childPlannerReplay struct {
	disputeReplaySource
	next                   *childDisputeTree
	err                    error
	attempts, witnessCalls int
	periods                []uint64
	fill                   []repository.ChildPeriodChunk
	filled                 [][]int32
}

func (r *childPlannerReplay) buildChildTree(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, common.Hash,
) (*childDisputeTree, error) {
	r.attempts++
	if r.err != nil {
		return nil, r.err
	}
	if r.next == nil {
		return nil, errors.New("unexpected continuous replay in child planner fixture")
	}
	return &childDisputeTree{height: r.next.height, periods: r.next.periods, runtime: r.next.runtime}, nil
}

func (r *childPlannerReplay) collectPublishedChildChunks(
	_ context.Context, _ childCollectionWork, _ childChunkLayout, missing []int32,
) ([]repository.ChildPeriodChunk, []repository.ChildSession, error) {
	r.filled = append(r.filled, slices.Clone(missing))
	if len(r.fill) == 0 {
		return nil, nil, errors.New("unexpected fill in child planner fixture")
	}
	producer := repository.ChildSession{ID: uuid.UUID{0xaa}}
	chunks := slices.Clone(r.fill)
	for i := range chunks {
		chunks[i].Session = producer.ID
	}
	return chunks, []repository.ChildSession{producer}, nil
}

func (r *childPlannerReplay) openChildPeriod(
	ctx context.Context, _ *model.Application, _ *model.Epoch, _ disputePosition, index uint64,
	_ func(repository.ChildRuntimeEvidence) error,
) (disputeHashRuns, repository.ChildRuntimeEvidence, error) {
	r.periods = append(r.periods, index)
	if r.next == nil {
		return nil, repository.ChildRuntimeEvidence{}, errors.New("unexpected replay of a child period")
	}
	runs, err := r.next.open(ctx, index)
	return runs, repository.ChildRuntimeEvidence{}, err
}

func (r *childPlannerReplay) buildLeafWitness(
	context.Context, *model.Application, *model.Epoch, *model.Tournament, *model.Match, common.Hash,
) ([]byte, error) {
	r.witnessCalls++
	return []byte{0xaa}, nil
}

func TestChildJoinWithDistinctFinalPeriodVerifiesLastPeriodAndLeaf(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		prior := common.Hash{0xaa}
		require.NotEqual(t, prior, f.end)
		f.replay.next = plannerReplayTree(prior, f.end)

		var builder merkle.StreamingBuilder
		priorPeriod := merkle.OpaqueTree(model.RepeatedStateHashRoot(prior, disputePeriodHeight), uint32(disputePeriodHeight))
		require.NoError(t, builder.AppendRepeated(priorPeriod, disputePeriodsPerChild-1))
		require.NoError(t, builder.Append(merkle.TreeLeaf(f.end).Iterated(disputePeriodHeight)))
		expectedTree, err := builder.Build()
		require.NoError(t, err)
		expectedLeft, expectedRight, err := expectedTree.Subtrees.Children()
		require.NoError(t, err)
		expectedProof, err := expectedTree.ProveLast()
		require.NoError(t, err)

		// Pass 1 replays the collection and verifies the join proof for the last leaf.
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 1, f.replay.attempts)
		require.NotNil(t, f.d.childCollections[f.key].pending)

		// Pass 2 stores the collection from the checked opening and proof.
		require.Empty(t, f.pass(t, nil))
		require.NotNil(t, f.store.saved)
		require.Equal(t, expectedTree.RootHash, f.store.saved.Opening.Root)
		require.Equal(t, expectedLeft.RootHash, f.store.saved.Opening.Left)
		require.Equal(t, expectedRight.RootHash, f.store.saved.Opening.Right)

		// Pass 3 schedules the stored join read and verifies the 20 siblings against the last period.
		require.Empty(t, f.pass(t, nil))

		// Pass 4 consumes the verified handoff and emits the join calldata.
		calls := f.pass(t, nil)
		require.Len(t, calls, 1)
		require.Equal(t, joinDisputeChild, calls[0].Key.Move)
		proof := make([][32]byte, len(expectedProof.Siblings))
		for i, sibling := range expectedProof.Siblings {
			proof[i] = sibling
		}
		abi, err := itournament.ITournamentMetaData.GetAbi()
		require.NoError(t, err)
		want, err := abi.Pack("joinTournament", f.end, proof, expectedLeft.RootHash, expectedRight.RootHash)
		require.NoError(t, err)
		require.Equal(t, want, calls[0].Data)
	})
}

func plannerReplayTree(first, last common.Hash) *childDisputeTree {
	return &childDisputeTree{height: childDisputeHeight, periods: disputeHashRuns{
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
