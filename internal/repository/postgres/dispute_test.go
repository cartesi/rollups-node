// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func childCollectionFixture(t *testing.T) (*PostgresRepository, *model.Application, *model.Epoch, repository.ChildOpeningKey) {
	t.Helper()
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(t.Context(), t, repo)
	epoch := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app, map[*model.Epoch][]*model.Input{epoch: {}}, 100))
	baseCycle, err := model.Uint256FromBig(new(big.Int).Lsh(big.NewInt(1), 70))
	require.NoError(t, err)
	return repo, app, epoch, repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: epoch.Index, BaseCycle: baseCycle}
}

func newChildCollection(initial, final common.Hash) repository.ChildCollection {
	left, right := repotest.UniqueHash(), repotest.UniqueHash()
	return repository.ChildCollection{
		Opening: repository.ChildOpening{
			Root: crypto.Keccak256Hash(left[:], right[:]), Left: left, Right: right, InitialHash: initial, FinalStateHash: final,
		},
		ProofSession: progressSession(),
		Chunks: []repository.ChildPeriodChunk{
			{Index: 0, Periods: left.Bytes(), SpanRoot: left},
			{Index: 1, Periods: right.Bytes(), SpanRoot: right},
		},
	}
}

func storeTestChildCollection(
	ctx context.Context, repo *PostgresRepository, key repository.ChildOpeningKey, collection repository.ChildCollection,
) error {
	collector := progressSession()
	collector.Runtime = collection.Opening.Runtime
	collection.Sessions = []repository.ChildSession{collector}
	collection.Chunks = slices.Clone(collection.Chunks)
	for i := range collection.Chunks {
		collection.Chunks[i].Session = collector.ID
	}
	_, err := repo.StoreChildContinuousCollection(ctx, key, collection)
	return err
}

func requireChildOpeningResult(t *testing.T, want repository.ChildOpening, got *repository.ChildOpening) {
	t.Helper()
	require.NotNil(t, got)
	require.Positive(t, got.Attempt)
	withoutAttempt := *got
	withoutAttempt.Attempt, withoutAttempt.ProofSession = want.Attempt, want.ProofSession
	require.Equal(t, want, withoutAttempt)
}

func requireStoredChildCollection(t *testing.T, want repository.ChildCollection, got *repository.PublishedChildSnapshot) {
	t.Helper()
	require.NotNil(t, got)
	requireChildOpeningResult(t, want.Opening, &got.Opening)
	require.Len(t, got.Chunks, len(want.Chunks))
	for i, chunk := range want.Chunks {
		require.Equal(t, chunk.Index, got.Chunks[i].Index)
		require.Equal(t, chunk.Periods, got.Chunks[i].Periods)
		require.Equal(t, chunk.SpanRoot, got.Chunks[i].SpanRoot)
	}
}

func TestChildCollectionStoresAndRetainsFirstResult(t *testing.T) {
	r, app, _, key := childCollectionFixture(t)
	ctx := t.Context()
	got, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.Nil(t, got)

	want := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	want.Opening.Runtime = repository.ChildRuntimeEvidence{
		ServerSHA256: new(repotest.UniqueHash()), LibraryVersion: new(uint64(22000)),
	}
	require.NoError(t, storeTestChildCollection(ctx, r, key, want))
	retry := want
	retry.Opening.Runtime = repository.ChildRuntimeEvidence{PristineHash: new(repotest.UniqueHash())}
	require.NoError(t, storeTestChildCollection(ctx, r, key, retry))

	other := newChildCollection(want.Opening.InitialHash, want.Opening.FinalStateHash)
	require.ErrorIs(t, storeTestChildCollection(ctx, r, key, other), repository.ErrChildOpeningConflict)
	other = want
	other.Opening.FinalStateHash = repotest.UniqueHash()
	require.ErrorIs(t, storeTestChildCollection(ctx, r, key, other), repository.ErrChildOpeningConflict)
	other = want
	other.Opening.InitialHash = repotest.UniqueHash()
	require.ErrorIs(t, storeTestChildCollection(ctx, r, key, other), repository.ErrChildOpeningConflict)
	got, err = r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	requireStoredChildCollection(t, want, got)

	opening, err := r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	requireChildOpeningResult(t, want.Opening, opening)
	for _, statement := range []string{
		"UPDATE prt_child_opening SET root=root WHERE application_id=$1",
		"UPDATE prt_child_period_chunk SET periods=periods WHERE application_id=$1",
	} {
		_, err := r.db.Exec(ctx, statement, app.ID)
		requireDisputeSchemaError(t, err, "23001", "")
	}

	_, err = r.db.Exec(ctx, "DELETE FROM prt_child_period_chunk WHERE application_id=$1 AND chunk_index=1", app.ID)
	require.NoError(t, err)
	require.NoError(t, storeTestChildCollection(ctx, r, key, retry))
	got, err = r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	want.Chunks = want.Chunks[:1]
	requireStoredChildCollection(t, want, got) // A closure retry does not repair retained chunks.

	require.NoError(t, r.UpdateApplicationEnabled(ctx, app.ID, false))
	require.NoError(t, r.DeleteApplication(ctx, app.ID))
	opening, err = r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Nil(t, opening)
	var chunks int
	require.NoError(t, r.db.QueryRow(ctx, "SELECT count(*) FROM prt_child_period_chunk WHERE application_id=$1", app.ID).Scan(&chunks))
	require.Zero(t, chunks, "application removal cascades through the attempt to its chunks")
}

func TestChildCollectionRollsBackHeaderAndChunksOnWriteFailure(t *testing.T) {
	for _, fault := range []struct {
		name  string
		index int
	}{{"middle chunk", 1}, {"last chunk", 2}} {
		t.Run(fault.name, func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx := t.Context()
			_, err := r.db.Exec(ctx, fmt.Sprintf(`ALTER TABLE prt_child_period_chunk
				ADD CONSTRAINT reject_test_chunk CHECK (chunk_index <> %d)`, fault.index))
			require.NoError(t, err)
			want := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
			last := want.Chunks[1]
			last.Index = 2
			want.Chunks = append(want.Chunks, last)
			err = storeTestChildCollection(ctx, r, key, want)
			requireDisputeSchemaError(t, err, "23514", "reject_test_chunk")

			opening, err := r.GetChildOpening(ctx, key)
			require.NoError(t, err)
			require.Nil(t, opening)
			requireChildProgressRows(t, r, key, 0, 0, 0)
			_, err = r.db.Exec(ctx, "ALTER TABLE prt_child_period_chunk DROP CONSTRAINT reject_test_chunk")
			require.NoError(t, err)
			require.NoError(t, storeTestChildCollection(ctx, r, key, want))
			got, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
			require.NoError(t, err)
			requireStoredChildCollection(t, want, got)
		})
	}
}

func TestChildCollectionTerminalEpochKeepsOpeningReadable(t *testing.T) {
	for _, status := range []model.EpochStatus{
		model.EpochStatus_ClaimAccepted, model.EpochStatus_ClaimLost, model.EpochStatus_ClaimNoWinner,
	} {
		t.Run(status.String(), func(t *testing.T) {
			r, app, epoch, key := childCollectionFixture(t)
			ctx := t.Context()
			want := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
			require.NoError(t, storeTestChildCollection(ctx, r, key, want))
			if status == model.EpochStatus_ClaimAccepted {
				repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, status)
			} else {
				// These reads depend only on the stored verdict. Seed the terminal
				// evidence without driving another tournament.
				repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, model.EpochStatus_ClaimComputed)
				var chainMachineHash []byte
				if status == model.EpochStatus_ClaimLost {
					chainMachineHash = repotest.UniqueHash().Bytes()
				}
				_, err := r.db.Exec(ctx, `
					UPDATE epoch SET status=$1, chain_machine_hash=$2
					WHERE application_id=$3 AND index=0`, status, chainMachineHash, app.ID)
				require.NoError(t, err)
			}
			got, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
			require.ErrorIs(t, err, repository.ErrChildEpochTerminal)
			require.Nil(t, got)
			opening, err := r.GetChildOpening(ctx, key)
			require.NoError(t, err)
			requireChildOpeningResult(t, want.Opening, opening)
		})
	}
}

func TestDisputeFilterFindsLocallyComputedUnresolvedRoots(t *testing.T) {
	r := newEpochPublicationRepository(t)
	ctx := t.Context()
	add := func(status model.EpochStatus) int64 {
		app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
		epoch := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).Build()
		epoch.TournamentAddress = new(repotest.UniqueAddress())
		require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {}}, 100))
		if status != model.EpochStatus_Closed {
			repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, status)
		}
		return app.ID
	}
	add(model.EpochStatus_Closed)
	open := add(model.EpochStatus_ClaimComputed)
	add(model.EpochStatus_ClaimAccepted)

	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true), HasDisputeCommitment: true}
	end, err := r.GetApplicationIDBoundary(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, open, end)
	apps, err := r.ListApplicationsByID(ctx, filter, 0, end, 8)
	require.NoError(t, err)
	require.Len(t, apps, 1)
	require.Equal(t, open, apps[0].ID)
}
