// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const childMetadataCondition = "condition=prt_dispute_storage_metadata_missing"

func TestChildCreationMetadataHoldOnlyWithholdsItsOwnBase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		f.replay.next = plannerReplayTree(f.end, f.end)
		missing := &repository.ChildAttemptMetadataMissingError{Key: f.key, Attempts: []int32{1, 2}}
		var response error = missing
		var checks []repository.ChildOpeningKey
		f.store.metadataCheck = func(key repository.ChildOpeningKey) error {
			checks = append(checks, key)
			if key == f.key {
				return response
			}
			return nil
		}

		for range 3 {
			require.Empty(t, f.pass(t, nil), "a metadata hold is a local refusal, not a scan error")
		}
		require.Equal(t, []repository.ChildOpeningKey{f.key, f.key, f.key}, checks)
		require.Zero(t, f.replay.attempts)
		require.Empty(t, f.d.disputeWorker.failures)
		require.Contains(t, f.logs.String(), "deadline_block=190")
		require.Contains(t, f.logs.String(), `attempts="[1 2]"`)
		require.Contains(t, f.logs.String(), "of the affected table")
		require.Contains(t, f.logs.String(), "only if the database remains in use")
		require.Equal(t, 1, strings.Count(f.logs.String(), childMetadataCondition))

		response = errors.New("the next metadata read is incomplete")
		time.Sleep(publicationWarningInterval)
		held := &actionID{Kind: defendDispute, Target: f.batch.Tournament.Address, Match: f.parent.IDHash, Move: joinDisputeChild}
		calls, err := f.plan(t, held)
		require.Empty(t, calls)
		require.ErrorIs(t, err, errDisputeDataUnavailable)
		require.True(t, txsender.WaitOnly(err, errDisputeDataUnavailable))
		require.Same(t, missing, f.d.childMetadataHolds[f.key].cause)
		require.Equal(t, 2, strings.Count(f.logs.String(), childMetadataCondition))
		require.Zero(t, f.replay.attempts)

		other := *f
		child := *f.batch.Tournament
		child.Address = common.Address{0x27}
		child.BaseCycle = model.Uint256{1 << childDisputeHeight}
		other.batch = &repository.TournamentEventBatch{Tournament: &child}
		other.key.BaseCycle = child.BaseCycle
		require.Empty(t, other.pass(t, nil))
		require.Equal(t, 1, f.replay.attempts, "an independent base can take the same machine slot")
		require.NotNil(t, f.d.childCollections[other.key].pending)
		require.Same(t, missing, f.d.childMetadataHolds[f.key].cause)
		require.Zero(t, f.store.writes)

		response = nil
		require.Empty(t, f.pass(t, nil))
		require.Empty(t, f.d.childMetadataHolds)
		require.Equal(t, 2, f.replay.attempts, "the complete read releases the held base in this pass")
	})
}

func TestChildCloseMetadataHoldStopsWriterAcrossPasses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newChildPlannerFixture()
		f.batch.Tournament.Snapshot.AcceptsJoins = true
		candidate, _ := f.repeatedOpening(t)
		f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{f.key: {pending: &candidate}}
		missing := &repository.ChildAttemptMetadataMissingError{Key: f.key, Attempts: []int32{3}}
		f.store.writeErr = missing
		f.store.metadataCheck = func(repository.ChildOpeningKey) error { return missing }

		for range 4 {
			require.Empty(t, f.pass(t, nil))
		}
		require.Equal(t, 1, f.store.writes, "only the refusal that discovers the hold reaches the writer")
		require.Empty(t, f.d.storedDisputeWorker.failures)
		require.Same(t, &candidate, f.d.childCollections[f.key].pending)
		require.Equal(t, 1, strings.Count(f.logs.String(), childMetadataCondition))

		time.Sleep(publicationWarningInterval)
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 1, f.store.writes)
		require.Equal(t, 2, strings.Count(f.logs.String(), childMetadataCondition))

		f.store.metadataCheck = nil
		f.store.writeErr = nil
		require.Empty(t, f.pass(t, nil))
		require.Equal(t, 2, f.store.writes)
		require.Equal(t, candidate.Root, f.store.saved.Opening.Root)
		require.Zero(t, f.replay.attempts, "the read releases the original prepared candidate")
	})
}

func TestPrtPublishedChildFillWithholdsWhenAttemptMissing(t *testing.T) {
	const afterReplay = "after replay"
	for _, artifact := range []string{"chunk", "period"} {
		for _, loss := range []string{"before replay", afterReplay} {
			t.Run(artifact+"/"+loss, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newChildPlannerFixture()
					opening := f.seedPublishedChild(t)
					match := f.bisecting(opening.Root, f.signer)
					allChunks := f.store.saved.Chunks
					period := artifact == "period"
					var payload []byte
					if period {
						match.Snapshot.Bisection.CurrentHeight = new(uint64(2))
						match.Snapshot.Bisection.RevealingParent = model.RepeatedStateHashRoot(f.end, 2)
						f.replay.next = plannerReplayTree(f.end, f.end)
						var err error
						payload, err = encodeDisputePeriod(disputeHashRuns{{hash: f.end, end: 1 << disputePeriodHeight}})
						require.NoError(t, err)
					} else {
						f.store.saved.Chunks = allChunks[1:]
						f.replay.fill = allChunks[:1]
					}
					store := &childMetadataTestStore{childPlannerStore: f.store}
					f.d.childArtifacts = store
					missing := &repository.ChildAttemptMetadataMissingError{Key: f.key, Attempts: []int32{opening.Attempt}}
					if loss == afterReplay {
						require.Empty(t, f.pass(t, nil), "read the missing artifact")
						require.Empty(t, f.pass(t, nil), "prepare a checked candidate under a healthy read")
						require.NotNil(t, f.d.childArtifactWrites[f.key])
					}
					store.publishedErr, store.writeErr = missing, missing
					for range 4 {
						require.Empty(t, f.pass(t, nil))
					}
					require.Same(t, missing, f.d.childMetadataHolds[f.key].cause)
					var wantAttempts int
					if loss == afterReplay {
						wantAttempts = 1
					}
					require.Equal(t, wantAttempts, len(f.replay.filled)+len(f.replay.periods))
					require.Equal(t, wantAttempts, store.fillWrites)
					require.Empty(t, f.d.disputeWorker.failures)
					require.Equal(t, 1, strings.Count(f.logs.String(), childMetadataCondition))
					require.Contains(t, f.logs.String(), "deadline_block=160")

					store.publishedErr = errors.New("the metadata check did not finish")
					time.Sleep(publicationWarningInterval)
					held := &actionID{Kind: defendDispute, Target: f.batch.Tournament.Address, Match: match.IDHash,
						Move: advanceDisputeMatch, Identity: common.Hash{0x62}}
					calls, err := f.plan(t, held)
					require.Empty(t, calls)
					require.ErrorIs(t, err, errDisputeDataUnavailable)
					require.True(t, txsender.WaitOnly(err, errDisputeDataUnavailable))
					require.Equal(t, 2, strings.Count(f.logs.String(), childMetadataCondition))
					require.Equal(t, wantAttempts, store.fillWrites)

					if loss == afterReplay {
						store.publishedErr, store.writeErr = nil, nil
						require.Empty(t, f.pass(t, nil), "a complete metadata check releases the original candidate for writing")
						require.Empty(t, f.pass(t, nil), "the writer's result cannot supply the move")
						require.Equal(t, 2, store.fillWrites)
						require.Empty(t, f.d.childMetadataHolds)
					} else {
						store.publishedErr = missing
						// An independent writer supplied the missing row. A durable
						// move does not require the holder to restore the attempt.
						if period {
							f.store.periods[0] = payload
						} else {
							f.store.saved.Chunks = allChunks
						}
						require.Empty(t, f.pass(t, nil))
						require.Same(t, missing, f.d.childMetadataHolds[f.key].cause)
						require.Zero(t, store.fillWrites)
					}
					calls = f.pass(t, nil)
					if period {
						require.Len(t, calls, 1)
						abi, err := itournament.ITournamentMetaData.GetAbi()
						require.NoError(t, err)
						child := model.RepeatedStateHashRoot(f.end, 1)
						want, err := abi.Pack("advanceMatch", itournament.MatchId{CommitmentOne: opening.Root, CommitmentTwo: f.peer},
							child, child, f.end, f.end)
						require.NoError(t, err)
						require.Equal(t, want, calls[0].Data)
					} else {
						f.requireBisection(t, calls, opening)
					}
					require.Equal(t, wantAttempts, len(f.replay.filled)+len(f.replay.periods))
				})
			})
		}
	}
}

func TestChildFirstWriteMetadataHoldBypassesReplayFailureBackoff(t *testing.T) {
	f, _, owner := childIncrementalFixture(t)
	f.batch.Tournament.Snapshot.AcceptsJoins = true
	f.store.attempt = nil
	store := &childMetadataTestStore{childPlannerStore: f.store,
		progressErr: &repository.ChildAttemptMetadataMissingError{Key: f.key, Attempts: []int32{1}}}
	f.d.childArtifacts, f.d.childAttempts = store, store
	worker := f.d.disputeWorker
	worker.retryDelay = time.Millisecond
	t.Cleanup(func() { require.NoError(t, worker.stop()) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	plan := func(f *childPlannerFixture) {
		t.Helper()
		f.d.disputeWorker.beginPass()
		f.d.disputePass = &deliveryPass{delivery: f.d}
		defer func() { f.d.disputePass = nil }()
		path := f.path
		calls, err := f.d.planDisputeChild(ctx, path, f.root, f.parent,
			recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, nil)
		require.NoError(t, err)
		require.Empty(t, calls)
	}

	plan(f)
	worker.finishPass(ctx)
	require.NotNil(t, worker.active)
	// A new attempt registers its session with the first chunk. Only a
	// resumed attempt uses the separate, empty registration callback.
	done := worker.active.done
	select {
	case result := <-done:
		require.ErrorIs(t, result.err, repository.ErrChildAttemptMetadataMissing)
		done <- result
	case <-ctx.Done():
		t.Fatal("the child replay did not return from its first write")
	}
	require.True(t, owner.Available(), "the actual emulator exited before the worker releases its slot")
	worker.receive()
	require.Equal(t, 1, store.progressWrites)
	require.EqualValues(t, 0, store.firstProgressIndex)
	require.Same(t, store.progressErr, f.d.childMetadataHolds[f.key].cause)
	require.Empty(t, worker.failures)
	require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")

	time.Sleep(2 * worker.retryDelay)
	for range 3 {
		plan(f)
		require.Nil(t, worker.best, "another pass cannot offer a machine while the loss persists")
	}
	require.Equal(t, 1, strings.Count(f.logs.String(), childMetadataCondition))
	for k := range f.d.disputeArtifactWarnings {
		f.d.disputeArtifactWarnings[k] = time.Now().Add(-publicationWarningInterval)
	}
	plan(f)
	require.Nil(t, worker.best)
	require.Equal(t, 2, strings.Count(f.logs.String(), childMetadataCondition))

	cold := newChildPlannerFixture()
	cold.batch.Tournament.Snapshot.AcceptsJoins = true
	cold.d.childArtifacts, cold.d.childAttempts = store, store
	plan(cold)
	require.Nil(t, cold.d.disputeWorker.best, "a fresh worker checks the same damaged base before opening")
	require.Equal(t, 1, store.progressWrites)
	require.Contains(t, cold.logs.String(), childMetadataCondition)

	store.progressErr = nil
	plan(f)
	require.Empty(t, f.d.childMetadataHolds, "a complete healthy read releases the metadata hold")
	require.NotNil(t, worker.best, "the released base can offer replay work again")
}

func TestChildMetadataHoldDoesNotBlockOtherApplicationCancelOrPruning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDeliveryFixture(t)
		var logs bytes.Buffer
		f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
		f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, head: f.block}
		f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger, head: f.block}
		ctx := t.Context()

		// App A has a live child tournament whose base hits a missing-attempt hold.
		live := newLiveChildFixture(t, f, 30)
		root, parent, event, child, local, rival := live.root, live.parent, live.event, live.child, live.local, live.rival

		heldKey := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, BaseCycle: child.BaseCycle}
		missing := &repository.ChildAttemptMetadataMissingError{Key: heldKey, Attempts: []int32{1, 2}}
		store := &childPlannerStore{metadataCheck: func(key repository.ChildOpeningKey) error {
			if key == heldKey {
				return missing
			}
			return nil
		}}
		f.d.childOpenings, f.d.childArtifacts, f.d.childAttempts = store, store, store
		f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
			{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {
				generation: common.Hash{0x51}, children: []*itournament.ITournamentNewInnerTournament{event},
				batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
					Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: rival}}},
			},
		}

		// Seed a stale witness and an unused collection for App A. Both must
		// still be pruned when App A's scan completes under the metadata hold.
		staleWitness := disputeWorkKey{application: f.app.ID, address: f.app.IApplicationAddress, epoch: f.epoch.Index,
			tournament: child.Address, match: common.Hash{0x91}}
		f.d.disputeWorker.witnesses = map[disputeWorkKey]leafWitness{staleWitness: {data: []byte{1}, expiresAt: 160}}
		staleBase := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, BaseCycle: model.Uint256{99}}
		f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{staleBase: {}}

		// App B on the same signer has an obsolete pending stage action.
		appB := *f.app
		appB.ID, appB.Name = f.app.ID+1, "app-b"
		appB.IApplicationAddress = common.Address{0xbb, 0x01}
		appB.IConsensusAddress = common.Address{0xbb, 0x02}
		epochB := *f.epoch
		epochB.ApplicationID, epochB.TournamentAddress = appB.ID, new(common.Address{0xbb, 0x03})
		f.repo.apps = append(f.repo.apps, &appB)
		admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, &appB)
		f.backend.apps = f.repo.apps
		f.repo.On("GetEpoch", mock.Anything, appB.IApplicationAddress.Hex(), epochB.Index).Return(&epochB, nil)
		f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, appB.IApplicationAddress.Hex()).Return(new(epochB.Index), nil)
		f.repo.publishRoot(&appB, &epochB, appB.LastTournamentCheckBlock)
		consensusB := newCompatibleDaveConsensusAdapterMock()
		viewB := resultTestSnapshot(&epochB, true)
		viewB.stage.IsFinished = false
		consensusB.On("GetCurrentSealedEpoch", mock.Anything).Return(viewB.sealed, nil)
		consensusB.On("CanStageTournamentResult", mock.Anything).Return(viewB.stage, nil)
		consensusB.On("CanAcceptStagedTournamentResult", mock.Anything).Return(viewB.accept, nil)
		f.factory.On("CreateDaveConsensusAdapter", appB.IConsensusAddress).Return(consensusB, nil)
		rootBAdapter := &tournamentAdapterMock{}
		f.factory.On("CreateTournamentAdapter", *epochB.TournamentAddress).Return(rootBAdapter, nil)
		rootBAdapter.On("CommitmentStanding", mock.Anything, [32]byte(*epochB.Commitment)).
			Return(CommitmentStanding{Joined: true, FinalState: *epochB.MachineHash}, nil)
		f.d.recentDisputeRoots[recentDisputeRootKey{
			application: appB.ID, epoch: epochB.Index, root: *epochB.TournamentAddress, head: f.block,
		}] = recentTournament{
			generation: common.Hash{0x61},
			batch: &repository.TournamentEventBatch{Tournament: &model.Tournament{
				Address: *epochB.TournamentAddress, ApplicationID: appB.ID, EpochIndex: epochB.Index,
				MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: repotest.CanonicalPRTRootHeight,
				Log2Step: repotest.CanonicalPRTRootLog2Step, StartInstant: epochB.LastBlock,
			}},
		}
		obsolete := actionID{ApplicationID: appB.ID, Application: appB.IApplicationAddress, Epoch: epochB.Index,
			Kind: stageTournament, Target: appB.IConsensusAddress}

		pass := &deliveryPass{delivery: f.d, refused: make(map[actionID]struct{})}
		f.d.disputePass = pass
		defer func() { f.d.disputePass = nil }()
		decision, err := pass.nextForTest(ctx, f.block, &txsender.Current[actionID]{Action: obsolete})
		require.NoError(t, err)
		require.NoError(t, pass.planErr, "a metadata hold must not mark the signer inventory incomplete")
		require.Equal(t, txsender.Cancel[actionID]("current PRT action is no longer useful"), decision)
		require.Same(t, missing, f.d.childMetadataHolds[heldKey].cause)
		require.Nil(t, f.d.disputeWorker.best, "the held base must not open a machine")
		require.Empty(t, f.d.disputeWorker.witnesses, "App A's complete scan must still prune stale witnesses")
		require.NotContains(t, f.d.childCollections, staleBase, "App A's complete scan must still prune unused collections")
		require.Contains(t, logs.String(), childMetadataCondition)
		require.NotContains(t, logs.String(), "condition=prt_tournament_evidence_incomplete")
	})
}

type childMetadataTestStore struct {
	*childPlannerStore
	publishedErr, writeErr     error
	progressErr                error
	fillWrites, progressWrites int
	firstProgressIndex         int32
}

func (s *childMetadataTestStore) CheckPublishedChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening,
) error {
	if s.publishedErr != nil {
		return s.publishedErr
	}
	return s.childPlannerStore.CheckPublishedChildAttempt(ctx, key, opening)
}

func (s *childMetadataTestStore) StorePublishedChildChunks(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, chunks []repository.ChildPeriodChunk,
	sessions []repository.ChildSession,
) ([]repository.ChildChunkReceipt, error) {
	s.fillWrites++
	if s.writeErr != nil {
		return nil, s.writeErr
	}
	return s.childPlannerStore.StorePublishedChildChunks(ctx, key, opening, chunks, sessions)
}

func (s *childMetadataTestStore) StoreOpenedChildPeriod(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, index uint64, payload []byte,
) (repository.ChildPeriodReceipt, error) {
	s.fillWrites++
	if s.writeErr != nil {
		return repository.ChildPeriodReceipt{}, s.writeErr
	}
	return s.childPlannerStore.StoreOpenedChildPeriod(ctx, key, opening, index, payload)
}

func (s *childMetadataTestStore) StoreChildProgress(
	_ context.Context, key repository.ChildOpeningKey, _ repository.ChildFacts, _ int32, _ repository.ChildSession,
	chunks []repository.ChildPeriodChunk, _ int32,
) (int32, error) {
	s.progressWrites++
	s.firstProgressIndex = -1
	if len(chunks) != 0 {
		s.firstProgressIndex = chunks[0].Index
	}
	s.metadataCheck = func(k repository.ChildOpeningKey) error {
		if k == key {
			return s.progressErr
		}
		return nil
	}
	return 0, s.progressErr
}
