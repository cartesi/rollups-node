// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

// The epoch publication reads the application status under its row lock.
// Another writer holds the row, the publication waits for the lock, and then
// the writer commits a new status or removes the application. The publication
// sees the committed change and refuses with its own error, not ErrNoUpdate.
func TestEpochPublicationReadsApplicationStatusUnderItsLock(t *testing.T) {
	for _, test := range []struct {
		name   string
		change string
		want   error
	}{
		{name: "status", want: repository.ErrApplicationNotRunnable,
			change: `UPDATE application SET status = 'DIVERGED', reason = 'other writer' WHERE id = $1`},
		{name: "removal", want: repository.ErrApplicationRemoved,
			change: `DELETE FROM application WHERE id = $1`},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newEpochPublicationRepository(t)
			pool := repo.(*PostgresRepository).db
			app, epoch := seedEpochPublication(t, repo)
			boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
			proof := repotest.SnapshotStateProof(t.Context(), t, repo, app.Name, boundary.Position)

			writer, err := pool.Begin(t.Context())
			require.NoError(t, err)
			defer writer.Rollback(t.Context()) //nolint:errcheck
			_, err = writer.Exec(t.Context(), `SELECT id FROM application WHERE id = $1 FOR UPDATE`, app.ID)
			require.NoError(t, err)

			published := make(chan error, 1)
			go func() {
				published <- repo.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, epoch.Index, proof, boundary)
			}()
			requireBlockedBy(t, pool, "template_hash", writer)

			_, err = writer.Exec(t.Context(), test.change, app.ID)
			require.NoError(t, err)
			require.NoError(t, writer.Commit(t.Context()))

			err = <-published
			require.ErrorIs(t, err, test.want)
			require.NotErrorIs(t, err, repository.ErrNoUpdate)
			if test.want == repository.ErrApplicationNotRunnable {
				stored, err := repo.GetEpoch(t.Context(), app.Name, epoch.Index)
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_Closed, stored.Status)
			}
		})
	}
}

// A lock wait that ends with an error is not a removal: the application row
// still exists. The publication returns the error of the wait.
func TestEpochPublicationLockWaitFailureIsNotRemoval(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	pool := repo.(*PostgresRepository).db
	app, epoch := seedEpochPublication(t, repo)
	boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
	proof := repotest.SnapshotStateProof(t.Context(), t, repo, app.Name, boundary.Position)
	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer holder.Rollback(t.Context()) //nolint:errcheck
	_, err = holder.Exec(t.Context(), `SELECT id FROM application WHERE id = $1 FOR UPDATE`, app.ID)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	published := make(chan error, 1)
	go func() {
		published <- repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof, boundary)
	}()
	requireBlockedBy(t, pool, "template_hash", holder)
	cancel()

	err = <-published
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, repository.ErrApplicationRemoved)
}

// Once the epoch publication holds its application row lock, a status write
// waits until the publication ends. Another transaction keeps the epoch row,
// so the publication pauses at its epoch update, after its application lock.
func TestEpochPublicationBlocksStatusWriteUntilCommit(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	pool := repo.(*PostgresRepository).db
	app, epoch := seedEpochPublication(t, repo)
	boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
	proof := repotest.SnapshotStateProof(t.Context(), t, repo, app.Name, boundary.Position)

	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer holder.Rollback(t.Context()) //nolint:errcheck
	_, err = holder.Exec(t.Context(), `SELECT index FROM epoch WHERE application_id = $1 FOR SHARE`, app.ID)
	require.NoError(t, err)

	published := make(chan error, 1)
	go func() {
		published <- repo.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, epoch.Index, proof, boundary)
	}()
	requireBlockedBy(t, pool, "UPDATE public.epoch", holder)
	requireStatusWriteWaits(t, pool, app.ID)
	require.NoError(t, holder.Rollback(t.Context()))

	require.NoError(t, <-published)
	stored, err := repo.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
}
