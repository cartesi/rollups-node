// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// StoreAdvanceResult reads the application status under its row lock. Another
// writer holds the row, the store waits for the lock, and then the writer
// commits a new status or removes the application. The store sees the
// committed change and refuses with the error of that change.
func TestAdvanceResultReadsApplicationRowUnderItsLock(t *testing.T) {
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
			repo := newEpochPublicationRepository(t).(*PostgresRepository)
			seed := repotest.Seed(t.Context(), t, repo)

			holder, err := repo.db.Begin(t.Context())
			require.NoError(t, err)
			defer holder.Rollback(t.Context()) //nolint:errcheck
			_, err = holder.Exec(t.Context(), `SELECT id FROM application WHERE id = $1 FOR UPDATE`, seed.App.ID)
			require.NoError(t, err)

			stored := make(chan error, 1)
			go func() { stored <- repo.StoreAdvanceResult(t.Context(), seed.App.ID, acceptedSeedResult(seed)) }()
			requireBlockedBy(t, repo.db, "processed_inputs", holder)

			_, err = holder.Exec(t.Context(), test.change, seed.App.ID)
			require.NoError(t, err)
			require.NoError(t, holder.Commit(t.Context()))

			err = <-stored
			require.ErrorIs(t, err, test.want)
			require.NotErrorIs(t, err, repository.ErrNotFound)
			if test.want != repository.ErrApplicationNotRunnable {
				return
			}
			input, err := repo.GetInput(t.Context(), seed.App.Name, seed.Input.Index)
			require.NoError(t, err)
			require.Equal(t, model.InputCompletionStatus_None, input.Status)
			outputs, _, err := repo.ListOutputs(t.Context(), seed.App.Name, repository.OutputFilter{}, repository.Pagination{}, false)
			require.NoError(t, err)
			require.Empty(t, outputs)
			reports, _, err := repo.ListReports(t.Context(), seed.App.Name, repository.ReportFilter{}, repository.Pagination{}, false)
			require.NoError(t, err)
			require.Empty(t, reports)
			cursor, err := repo.GetProcessedInputCount(t.Context(), seed.App.Name)
			require.NoError(t, err)
			require.Zero(t, cursor)
		})
	}
}

// A lock wait that ends with an error is not a removal: the application row
// still exists. The store returns the error of the wait, because the Advancer
// ends its pass with an INFO for ErrApplicationRemoved.
func TestAdvanceResultLockWaitFailureIsNotRemoval(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := repotest.Seed(t.Context(), t, repo)
	holder, err := repo.db.Begin(t.Context())
	require.NoError(t, err)
	defer holder.Rollback(t.Context()) //nolint:errcheck
	_, err = holder.Exec(t.Context(), `SELECT id FROM application WHERE id = $1 FOR UPDATE`, seed.App.ID)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stored := make(chan error, 1)
	go func() { stored <- repo.StoreAdvanceResult(ctx, seed.App.ID, acceptedSeedResult(seed)) }()
	requireBlockedBy(t, repo.db, "processed_inputs", holder)
	cancel()

	err = <-stored
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, repository.ErrApplicationRemoved)
}

// The operator removes application A and registers B at its address while a
// pass of A runs. A store keyed by A's ID meets no row of A and does not write
// into B, also for an input index that B has.
func TestAdvanceResultOfRemovedApplicationDoesNotReachItsSuccessor(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
	require.NoError(t, repo.DeleteApplication(ctx, a.ID))
	b := repotest.NewApplicationBuilder().WithAddress(a.IApplicationAddress).Create(ctx, t, repo)
	require.NotEqual(t, a.ID, b.ID, "a new registration gets a new application ID")
	epoch := repotest.NewEpochBuilder(b.ID).WithIndex(0).WithStatus(model.EpochStatus_Open).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, b.IApplicationAddress.String(),
		map[*model.Epoch][]*model.Input{epoch: {input}}, 6))

	err := repo.StoreAdvanceResult(ctx, a.ID, &model.AdvanceResult{EpochIndex: 0, InputIndex: 0,
		Status: model.InputCompletionStatus_Accepted, StateProof: *repotest.DummyStateProof()})
	require.ErrorIs(t, err, repository.ErrApplicationRemoved)
	stored, err := repo.GetInput(ctx, b.Name, 0)
	require.NoError(t, err)
	require.Equal(t, model.InputCompletionStatus_None, stored.Status)
	cursor, err := repo.GetProcessedInputCount(ctx, b.Name)
	require.NoError(t, err)
	require.Zero(t, cursor)
}

// Once StoreAdvanceResult holds its application row lock, a status write
// waits until the store ends. Another transaction keeps the input row, so the
// store pauses at its input lock, after its application lock.
func TestAdvanceResultBlocksStatusWriteUntilCommit(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := repotest.Seed(t.Context(), t, repo)

	holder, err := repo.db.Begin(t.Context())
	require.NoError(t, err)
	defer holder.Rollback(t.Context()) //nolint:errcheck
	_, err = holder.Exec(t.Context(), `SELECT index FROM input WHERE epoch_application_id = $1 FOR SHARE`, seed.App.ID)
	require.NoError(t, err)

	stored := make(chan error, 1)
	go func() { stored <- repo.StoreAdvanceResult(t.Context(), seed.App.ID, acceptedSeedResult(seed)) }()
	requireBlockedBy(t, repo.db, "input.epoch_index", holder)
	requireStatusWriteWaits(t, repo.db, seed.App.ID)
	require.NoError(t, holder.Rollback(t.Context()))

	require.NoError(t, <-stored)
	input, err := repo.GetInput(t.Context(), seed.App.Name, seed.Input.Index)
	require.NoError(t, err)
	require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
}

func acceptedSeedResult(seed *repotest.SeedResult) *model.AdvanceResult {
	return &model.AdvanceResult{
		EpochIndex: seed.Epoch.Index, InputIndex: seed.Input.Index,
		Status: model.InputCompletionStatus_Accepted, StateProof: *repotest.DummyStateProof(),
		Outputs: [][]byte{[]byte("output")}, Reports: [][]byte{[]byte("report")},
	}
}

// requireBlockedBy waits until the backend that runs a statement that
// contains fragment waits for a lock that the holder's backend holds.
func requireBlockedBy(t *testing.T, pool *pgxpool.Pool, fragment string, holder pgx.Tx) {
	t.Helper()
	holderPID := holder.Conn().PgConn().PID()
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(t.Context(), `
			SELECT EXISTS (SELECT FROM pg_stat_activity
			WHERE datname = current_database() AND strpos(query, $1) > 0
			  AND $2 = ANY(pg_blocking_pids(pid)))`, fragment, holderPID).Scan(&blocked)
		return err == nil && blocked
	}, 10*time.Second, 10*time.Millisecond, "a statement with %q must wait for backend %d", fragment, holderPID)
}

// requireStatusWriteWaits checks that a status write to the application row
// waits for the row lock of another open transaction.
func requireStatusWriteWaits(t *testing.T, pool *pgxpool.Pool, appID int64) {
	t.Helper()
	writer, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer writer.Rollback(t.Context()) //nolint:errcheck
	_, err = writer.Exec(t.Context(), `SET LOCAL lock_timeout = '200ms'`)
	require.NoError(t, err)
	_, err = writer.Exec(t.Context(), `UPDATE application SET status = 'DIVERGED', reason = 'other writer' WHERE id = $1`, appID)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the status write must wait for the application row lock")
	require.Equal(t, "55P03", pgErr.Code)
}
