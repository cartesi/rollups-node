// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// The migration refuses an input whose index is above the next index of its
// application (trigger input_index_contiguity_check). The expected error is
// the one that the rule declares: SQLSTATE check_violation with the
// constraint input_index_contiguous. The other expected values are what each
// test stored, read back with raw SQL by application ID.

const (
	inputIndexContiguityCode       = "23514" // check_violation
	inputIndexContiguityConstraint = "input_index_contiguous"
)

func requireInputIndexContiguityViolation(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, inputIndexContiguityCode, pgErr.Code)
	require.Equal(t, inputIndexContiguityConstraint, pgErr.ConstraintName)
}

// storedInputs reads the input rows of an application: their number and the
// highest index (-1 when there is no row).
func storedInputs(t *testing.T, pool *pgxpool.Pool, appID int64) (count, maxIndex int64) {
	t.Helper()
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*), COALESCE(MAX(index)::bigint, -1) FROM input WHERE epoch_application_id = $1`, appID).
		Scan(&count, &maxIndex))
	return count, maxIndex
}

func storedEpochCount(t *testing.T, pool *pgxpool.Pool, appID int64) int64 {
	t.Helper()
	var count int64
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM epoch WHERE application_id = $1`, appID).Scan(&count))
	return count
}

// Input 3 of an application with no input: the reader writer stores nothing,
// also not the epoch and the input cursor of the same transaction. Without
// the rule the row is stored.
func TestInputIndexContiguityRefusesAGapThroughTheWriter(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	const storedCursor = 30
	_, err := repo.db.Exec(ctx, `UPDATE application SET last_input_check_block = $2 WHERE id = $1`, app.ID, storedCursor)
	require.NoError(t, err)
	epoch := repotest.NewEpochBuilder(app.ID).WithIndex(4).WithStatus(model.EpochStatus_Open).
		WithBlocks(40, 49).WithInputBounds(3, 4).Build()
	input := repotest.NewInputBuilder().WithIndex(3).WithBlockNumber(41).Build()

	err = repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {input}}, 41)
	requireInputIndexContiguityViolation(t, err)
	count, _ := storedInputs(t, repo.db, app.ID)
	require.Zero(t, count)
	require.Zero(t, storedEpochCount(t, repo.db, app.ID))
	var cursor int64
	require.NoError(t, repo.db.QueryRow(ctx, `SELECT last_input_check_block::bigint FROM application WHERE id = $1`, app.ID).
		Scan(&cursor))
	require.Equal(t, int64(storedCursor), cursor)
}

// Input 1 of an application with no input, by a raw INSERT: the rule is in
// the database, not in the writer, and it refuses the smallest gap. The next
// index of an application with no input is 0. A rule that gives 1 there, or
// that checks only the indexes above 1, stores this row. The test stores
// epoch 1 first, so the row has its epoch and only the rule can refuse it.
func TestInputIndexContiguityRefusesAGapInRawSQL(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	_, err := repo.db.Exec(ctx, `INSERT INTO epoch (application_id, index, first_block, last_block,
		input_index_lower_bound, input_index_upper_bound, status, virtual_index)
		VALUES ($1, 1, 10, 19, 1, 2, 'OPEN', 0)`, app.ID)
	require.NoError(t, err)

	_, err = repo.db.Exec(ctx, `INSERT INTO input (epoch_application_id, epoch_index, index, block_number,
		raw_data, status, transaction_hash, log_index) VALUES ($1, 1, 1, 11, '\x00'::bytea, 'NONE', $2, 0)`,
		app.ID, repotest.UniqueHash().Bytes())
	requireInputIndexContiguityViolation(t, err)
	count, _ := storedInputs(t, repo.db, app.ID)
	require.Zero(t, count)
	require.Equal(t, int64(1), storedEpochCount(t, repo.db, app.ID), "the epoch that the test stored stays")
}

// inputsInOrder is two reader passes of one application: inputs 0 to 2 in
// the closed epoch 0, then input 3 in the open epoch 1.
func inputsInOrder(appID int64) (first, second map[*model.Epoch][]*model.Input) {
	epoch0 := repotest.NewEpochBuilder(appID).WithIndex(0).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 3).Build()
	epoch1 := repotest.NewEpochBuilder(appID).WithIndex(1).WithStatus(model.EpochStatus_Open).
		WithBlocks(10, 19).WithInputBounds(3, 4).Build()
	first = map[*model.Epoch][]*model.Input{epoch0: {
		repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(2).Build(),
		repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(4).Build(),
		repotest.NewInputBuilder().WithIndex(2).WithBlockNumber(6).Build(),
	}}
	second = map[*model.Epoch][]*model.Input{epoch1: {repotest.NewInputBuilder().WithIndex(3).WithBlockNumber(12).Build()}}
	return first, second
}

// Control: inputs 0 to 2 in one call and then input 3 pass the rule. The test
// stored 4 inputs with the highest index 3.
func TestInputIndexContiguityAcceptsTheNextIndex(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	first, second := inputsInOrder(app.ID)

	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, first, 9))
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, second, 12))
	count, maxIndex := storedInputs(t, repo.db, app.ID)
	require.Equal(t, int64(4), count)
	require.Equal(t, int64(3), maxIndex)
}

// The boundary of the rule after stored inputs: with inputs 0 to 2 stored,
// the next index is 3, so input 4 is refused and the 3 stored rows stay. A
// rule that takes MAX(index) + 2 as the next index passes the other tests and
// fails this one.
func TestInputIndexContiguityRefusesTheIndexAfterTheNext(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	first, _ := inputsInOrder(app.ID)
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, first, 9))
	epoch1 := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Open).
		WithBlocks(10, 19).WithInputBounds(3, 5).Build()
	input4 := repotest.NewInputBuilder().WithIndex(4).WithBlockNumber(12).Build()

	err := repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch1: {input4}}, 12)
	requireInputIndexContiguityViolation(t, err)
	count, maxIndex := storedInputs(t, repo.db, app.ID)
	require.Equal(t, int64(3), count)
	require.Equal(t, int64(2), maxIndex)
}

// Control: a replay of stored inputs passes. The BEFORE INSERT trigger runs
// before the ON CONFLICT DO NOTHING of the writer, and each stored index is
// below the next index. The rows stay the 4 rows of the first two calls.
func TestInputIndexContiguityAcceptsAReplay(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	first, second := inputsInOrder(app.ID)
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, first, 9))
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, second, 12))

	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, first, 9))
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, second, 12))
	count, maxIndex := storedInputs(t, repo.db, app.ID)
	require.Equal(t, int64(4), count)
	require.Equal(t, int64(3), maxIndex)
}

// Control: the removal of an application with inputs in two epochs deletes
// all its rows; the rule is for INSERT only.
func TestInputIndexContiguityAllowsTheRemovalCascade(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	first, second := inputsInOrder(app.ID)
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, first, 9))
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, second, 12))
	require.NoError(t, repo.UpdateApplicationEnabled(ctx, app.ID, false))

	require.NoError(t, repo.DeleteApplication(ctx, app.ID))
	count, _ := storedInputs(t, repo.db, app.ID)
	require.Zero(t, count)
	require.Zero(t, storedEpochCount(t, repo.db, app.ID))
}
