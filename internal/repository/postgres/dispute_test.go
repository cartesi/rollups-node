// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestChildOpeningSurvivesAnotherReadAndRejectsConflict(t *testing.T) {
	r := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	epoch := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).Build()
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {}}, 100))
	key := repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: epoch.Index,
		Tournament: repotest.UniqueAddress(), Generation: repotest.UniqueHash()}
	opening := func() repository.ChildOpening {
		left, right := repotest.UniqueHash(), repotest.UniqueHash()
		return repository.ChildOpening{Root: crypto.Keccak256Hash(left[:], right[:]), Left: left, Right: right}
	}
	got, err := r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Nil(t, got)
	want := opening()
	require.NoError(t, r.StoreChildOpening(ctx, key, want))
	require.NoError(t, r.StoreChildOpening(ctx, key, want))
	got, err = r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Equal(t, &want, got)
	require.ErrorIs(t, r.StoreChildOpening(ctx, key, opening()), repository.ErrChildOpeningConflict)
	got, err = r.GetChildOpening(ctx, key)
	require.ErrorIs(t, err, repository.ErrChildOpeningConflict)
	require.Equal(t, &want, got)
	require.ErrorIs(t, r.StoreChildOpening(ctx, key, want), repository.ErrChildOpeningConflict)

	other := key
	other.Generation = repotest.UniqueHash()
	got, err = r.GetChildOpening(ctx, other)
	require.NoError(t, err)
	require.Nil(t, got)
	invalid := want
	invalid.Left = repotest.UniqueHash()
	require.ErrorContains(t, r.StoreChildOpening(ctx, other, invalid), "does not match")

	require.NoError(t, r.UpdateApplicationEnabled(ctx, app.ID, false))
	require.NoError(t, r.DeleteApplication(ctx, app.ID))
	got, err = r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Nil(t, got, "an application deletion also removes the local opening")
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
