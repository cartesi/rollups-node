// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// The EVM Reader lists the applications, reads the chain and then writes with
// the application object that it listed. In that time the operator can remove
// application A and register application B at the same address. These tests
// check that the two reader writers reach only the row of the listed object.
// Each expected value is what the test itself stored, read back with raw SQL
// by application ID.

// readerRows is the part of one application that the two reader writers can
// change, read with raw SQL by application ID.
type readerRows struct {
	Application     bool // the application row exists
	Epochs          int
	Inputs          int
	Outputs         int
	ExecutedOutputs int    // outputs with an execution transaction hash
	InputCursor     uint64 // last_input_check_block; 0 when the row is absent
	OutputCursor    uint64 // last_output_check_block; 0 when the row is absent
}

func readReaderRows(t *testing.T, pool *pgxpool.Pool, appID int64) readerRows {
	t.Helper()
	var rows readerRows
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT
		EXISTS (SELECT FROM application WHERE id = $1),
		(SELECT count(*) FROM epoch WHERE application_id = $1),
		(SELECT count(*) FROM input WHERE epoch_application_id = $1),
		(SELECT count(*) FROM output WHERE input_epoch_application_id = $1),
		(SELECT count(*) FROM output WHERE input_epoch_application_id = $1 AND execution_transaction_hash IS NOT NULL),
		COALESCE((SELECT last_input_check_block::bigint FROM application WHERE id = $1), 0),
		COALESCE((SELECT last_output_check_block::bigint FROM application WHERE id = $1), 0)`, appID).
		Scan(&rows.Application, &rows.Epochs, &rows.Inputs, &rows.Outputs, &rows.ExecutedOutputs,
			&rows.InputCursor, &rows.OutputCursor))
	return rows
}

// seedReaderInputs stores inputs 0 to count-1 of app in its open epoch 0
// (blocks 0 to 49), at blocks 5, 15, 25 and so on, and moves the input cursor
// of app to cursor.
func seedReaderInputs(t *testing.T, repo *PostgresRepository, app *model.Application, count, cursor uint64) {
	t.Helper()
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Open).
		WithBlocks(0, 49).WithInputBounds(0, count).Build()
	inputs := make([]*model.Input, 0, count)
	for index := range count {
		inputs = append(inputs, repotest.NewInputBuilder().WithIndex(index).WithBlockNumber(5+10*index).Build())
	}
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app,
		map[*model.Epoch][]*model.Input{epoch: inputs}, cursor))
}

// nextInputPass is the next input pass of an application that has inputs 0
// to 2: input 3 at block 41 in the open epoch 0. The pass moves the input
// cursor to nextInputPassBlock.
func nextInputPass(appID int64) map[*model.Epoch][]*model.Input {
	epoch := repotest.NewEpochBuilder(appID).WithStatus(model.EpochStatus_Open).
		WithBlocks(0, 49).WithInputBounds(0, 4).Build()
	input := repotest.NewInputBuilder().WithIndex(3).WithBlockNumber(41).Build()
	return map[*model.Epoch][]*model.Input{epoch: {input}}
}

const nextInputPassBlock = 41

// seedReaderOutput stores input 0 of app in the closed epoch 0 with the
// input cursor at block 10, and an accepted result with output 0, not
// executed. It returns output 0 with an execution transaction hash, as the
// output scan gives it to the writer.
func seedReaderOutput(t *testing.T, repo *PostgresRepository, app *model.Application) *model.Output {
	t.Helper()
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app, map[*model.Epoch][]*model.Input{epoch: {input}}, 10))
	require.NoError(t, repo.StoreAdvanceResult(t.Context(), app.ID, &model.AdvanceResult{
		EpochIndex: 0, InputIndex: 0, Status: model.InputCompletionStatus_Accepted,
		StateProof: *repotest.DummyStateProof(), Outputs: [][]byte{[]byte("output zero")},
	}))
	output, err := repo.GetOutput(t.Context(), app.Name, 0)
	require.NoError(t, err)
	require.NotNil(t, output)
	output.ExecutionTransactionHash = new(repotest.UniqueHash())
	output.ExecutionBlock = new(uint64(outputPassBlock))
	return output
}

// outputPassBlock is the output cursor of each output pass in these tests.
const outputPassBlock = 50

// outputBatch is one batch of an output pass: output 0 executed, or no output
// (the pass only moves the output cursor).
type outputBatch struct {
	name     string
	executed bool
}

var outputBatches = []outputBatch{{name: "output zero", executed: true}, {name: "empty batch", executed: false}}

func (b outputBatch) outputs(executed *model.Output) []*model.Output {
	if b.executed {
		return []*model.Output{executed}
	}
	return nil
}

// waitForLockWait polls pg_blocking_pids until the backend that runs a
// statement that contains fragment waits for a lock of the backend holderPID.
// It returns the PID of the waiting backend.
func waitForLockWait(t *testing.T, pool *pgxpool.Pool, fragment string, holderPID uint32) uint32 {
	t.Helper()
	var waiter uint32
	require.Eventually(t, func() bool {
		err := pool.QueryRow(t.Context(), `
			SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND strpos(query, $1) > 0
			  AND $2 = ANY(pg_blocking_pids(pid))`, fragment, holderPID).Scan(&waiter)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "a statement with %q must wait for backend %d", fragment, holderPID)
	return waiter
}

// The statement texts that the lock tests look for in pg_stat_activity.
const (
	scannedApplicationLockStatement = "FOR NO KEY UPDATE"     // lockScannedApplication
	removalLockStatement            = `"application.enabled"` // the row lock of DeleteApplication
)

// The operator disables and removes A and registers B at A's address while a
// pass of A runs. The pass then writes A's next input with the object that it
// listed. The lock statement detects this (P-1): it needs A's ID, and B has
// another ID. Before the change the writer selected the row by address, and B
// received input 3 and the input cursor 41.
func TestCreateEpochsAndInputsOfRemovedApplicationDoesNotReachItsSuccessor(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	seedReaderInputs(t, repo, a, 3, 39)
	require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
	require.NoError(t, repo.DeleteApplication(ctx, a.ID))
	b := repotest.NewApplicationBuilder().WithAddress(a.IApplicationAddress).Create(ctx, t, repo)
	require.NotEqual(t, a.ID, b.ID, "a new registration gets a new application ID")

	err := repo.CreateEpochsAndInputs(ctx, a, nextInputPass(a.ID), nextInputPassBlock)
	require.ErrorIs(t, err, repository.ErrNotFound)
	// The test registered B with no epoch, no input and the input cursor 0.
	require.Equal(t, readerRows{Application: true, Epochs: 0, Inputs: 0, InputCursor: 0}, readReaderRows(t, repo.db, b.ID))
}

// A caller gives A's ID with B's address. No row has both, so the write stores
// nothing in A or in B.
func TestCreateEpochsAndInputsRefusesTheIDAndAddressOfTwoApplications(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	seedReaderInputs(t, repo, a, 3, 39)
	b := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	seedReaderInputs(t, repo, b, 1, 9)
	mixed := &model.Application{ID: a.ID, Name: a.Name, IApplicationAddress: b.IApplicationAddress}

	err := repo.CreateEpochsAndInputs(ctx, mixed, nextInputPass(a.ID), nextInputPassBlock)
	require.ErrorIs(t, err, repository.ErrNotFound)
	require.Equal(t, readerRows{Application: true, Epochs: 1, Inputs: 3, InputCursor: 39}, readReaderRows(t, repo.db, a.ID))
	require.Equal(t, readerRows{Application: true, Epochs: 1, Inputs: 1, InputCursor: 9}, readReaderRows(t, repo.db, b.ID))
}

// The input write and the removal take the same application row lock, and the
// write takes it before it touches a child row. This test proves that order
// only; it does not detect P-1, because the writer before the change also
// locked the row first (by address).
func TestCreateEpochsAndInputsAndRemovalWaitForEachOther(t *testing.T) {
	t.Run("removal first", func(t *testing.T) {
		repo := newEpochPublicationRepository(t).(*PostgresRepository)
		ctx := t.Context()
		a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
		seedReaderInputs(t, repo, a, 3, 39)
		require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
		// A removal in the form of DeleteApplication (row lock FOR UPDATE,
		// then DELETE), held open between its two statements.
		removal, err := repo.db.Begin(ctx)
		require.NoError(t, err)
		defer removal.Rollback(ctx) //nolint:errcheck
		_, err = removal.Exec(ctx, `SELECT id FROM application WHERE id = $1 FOR UPDATE`, a.ID)
		require.NoError(t, err)

		written := make(chan error, 1)
		go func() { written <- repo.CreateEpochsAndInputs(ctx, a, nextInputPass(a.ID), nextInputPassBlock) }()
		waitForLockWait(t, repo.db, scannedApplicationLockStatement, removal.Conn().PgConn().PID())
		_, err = removal.Exec(ctx, `DELETE FROM application WHERE id = $1`, a.ID)
		require.NoError(t, err)
		require.NoError(t, removal.Commit(ctx))

		require.ErrorIs(t, <-written, repository.ErrNotFound)
		require.Equal(t, readerRows{}, readReaderRows(t, repo.db, a.ID))
	})
	t.Run("write first", func(t *testing.T) {
		repo := newEpochPublicationRepository(t).(*PostgresRepository)
		ctx := t.Context()
		a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
		seedReaderInputs(t, repo, a, 3, 39)
		require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
		// A third session holds A's epoch 0, so the write stops at its epoch
		// upsert, after its application lock.
		child, err := repo.db.Begin(ctx)
		require.NoError(t, err)
		defer child.Rollback(ctx) //nolint:errcheck
		_, err = child.Exec(ctx, `SELECT index FROM epoch WHERE application_id = $1 AND index = 0 FOR UPDATE`, a.ID)
		require.NoError(t, err)

		written := make(chan error, 1)
		go func() { written <- repo.CreateEpochsAndInputs(ctx, a, nextInputPass(a.ID), nextInputPassBlock) }()
		writer := waitForLockWait(t, repo.db, "INSERT INTO public.epoch", child.Conn().PgConn().PID())
		removed := make(chan error, 1)
		go func() { removed <- repo.DeleteApplication(ctx, a.ID) }()
		waitForLockWait(t, repo.db, removalLockStatement, writer)
		require.NoError(t, child.Rollback(ctx))

		require.NoError(t, <-written, "the write holds the application row, so the removal cannot reach it")
		require.NoError(t, <-removed, "the removal continues after the write commits")
		require.Equal(t, readerRows{}, readReaderRows(t, repo.db, a.ID))
	})
}

// The output pass of A writes after the operator removed A and registered B
// at A's address. B has its own output 0, not executed. The lock statement
// detects this (P-2), for an executed output and for a batch with no output.
// Before the change the writer selected B by address: the first batch marked
// B's output 0 as executed and moved B's output cursor to 50; the empty batch
// moved B's output cursor to 50 and returned nil.
func TestUpdateOutputsExecutionOfRemovedApplicationDoesNotReachItsSuccessor(t *testing.T) {
	for _, test := range outputBatches {
		t.Run(test.name, func(t *testing.T) {
			repo := newEpochPublicationRepository(t).(*PostgresRepository)
			ctx := t.Context()
			a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			batch := test.outputs(seedReaderOutput(t, repo, a))
			require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
			require.NoError(t, repo.DeleteApplication(ctx, a.ID))
			b := repotest.NewApplicationBuilder().WithAddress(a.IApplicationAddress).Create(ctx, t, repo)
			require.NotEqual(t, a.ID, b.ID, "a new registration gets a new application ID")
			seedReaderOutput(t, repo, b)

			err := repo.UpdateOutputsExecution(ctx, a, batch, outputPassBlock)
			require.ErrorIs(t, err, repository.ErrNotFound)
			// B has the seed: one epoch, input 0, output 0 not executed, the
			// input cursor 10, and the output cursor 0 of its registration.
			require.Equal(t, readerRows{Application: true, Epochs: 1, Inputs: 1, Outputs: 1, ExecutedOutputs: 0,
				InputCursor: 10, OutputCursor: 0}, readReaderRows(t, repo.db, b.ID))
		})
	}
}

// A caller gives A's ID with B's address to the output writer. No row has
// both, so the write changes neither A nor B.
func TestUpdateOutputsExecutionRefusesTheIDAndAddressOfTwoApplications(t *testing.T) {
	for _, test := range outputBatches {
		t.Run(test.name, func(t *testing.T) {
			repo := newEpochPublicationRepository(t).(*PostgresRepository)
			ctx := t.Context()
			a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			batch := test.outputs(seedReaderOutput(t, repo, a))
			b := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			seedReaderOutput(t, repo, b)
			mixed := &model.Application{ID: a.ID, Name: a.Name, IApplicationAddress: b.IApplicationAddress}

			err := repo.UpdateOutputsExecution(ctx, mixed, batch, outputPassBlock)
			require.ErrorIs(t, err, repository.ErrNotFound)
			seeded := readerRows{Application: true, Epochs: 1, Inputs: 1, Outputs: 1, ExecutedOutputs: 0,
				InputCursor: 10, OutputCursor: 0}
			require.Equal(t, seeded, readReaderRows(t, repo.db, a.ID))
			require.Equal(t, seeded, readReaderRows(t, repo.db, b.ID))
		})
	}
}

// The output write and the removal take the same application row lock, and
// the write takes it before it touches an output row. This test proves that
// order only; the tests above detect P-2. Before the change the output writer
// took no application lock before its output updates.
func TestUpdateOutputsExecutionAndRemovalWaitForEachOther(t *testing.T) {
	for _, test := range outputBatches {
		t.Run("removal first/"+test.name, func(t *testing.T) {
			repo := newEpochPublicationRepository(t).(*PostgresRepository)
			ctx := t.Context()
			a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			batch := test.outputs(seedReaderOutput(t, repo, a))
			require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
			// A removal in the form of DeleteApplication (row lock FOR
			// UPDATE, then DELETE), held open between its two statements.
			removal, err := repo.db.Begin(ctx)
			require.NoError(t, err)
			defer removal.Rollback(ctx) //nolint:errcheck
			_, err = removal.Exec(ctx, `SELECT id FROM application WHERE id = $1 FOR UPDATE`, a.ID)
			require.NoError(t, err)

			written := make(chan error, 1)
			go func() { written <- repo.UpdateOutputsExecution(ctx, a, batch, outputPassBlock) }()
			waitForLockWait(t, repo.db, scannedApplicationLockStatement, removal.Conn().PgConn().PID())
			_, err = removal.Exec(ctx, `DELETE FROM application WHERE id = $1`, a.ID)
			require.NoError(t, err)
			require.NoError(t, removal.Commit(ctx))

			require.ErrorIs(t, <-written, repository.ErrNotFound)
			require.Equal(t, readerRows{}, readReaderRows(t, repo.db, a.ID))
		})
	}
	// With an empty batch the write has no statement between its application
	// lock and its commit that another session can hold, so this case uses
	// output 0 only.
	t.Run("write first", func(t *testing.T) {
		repo := newEpochPublicationRepository(t).(*PostgresRepository)
		ctx := t.Context()
		a := repotest.NewApplicationBuilder().Create(ctx, t, repo)
		executed := seedReaderOutput(t, repo, a)
		require.NoError(t, repo.UpdateApplicationEnabled(ctx, a.ID, false))
		// A third session holds A's output 0, so the write stops at its output
		// update, after its application lock.
		child, err := repo.db.Begin(ctx)
		require.NoError(t, err)
		defer child.Rollback(ctx) //nolint:errcheck
		_, err = child.Exec(ctx, `SELECT index FROM output WHERE input_epoch_application_id = $1 AND index = 0 FOR UPDATE`, a.ID)
		require.NoError(t, err)

		written := make(chan error, 1)
		go func() { written <- repo.UpdateOutputsExecution(ctx, a, []*model.Output{executed}, outputPassBlock) }()
		writer := waitForLockWait(t, repo.db, "UPDATE public.output", child.Conn().PgConn().PID())
		removed := make(chan error, 1)
		go func() { removed <- repo.DeleteApplication(ctx, a.ID) }()
		waitForLockWait(t, repo.db, removalLockStatement, writer)
		require.NoError(t, child.Rollback(ctx))

		require.NoError(t, <-written, "the write holds the application row, so the removal cannot reach it")
		require.NoError(t, <-removed, "the removal continues after the write commits")
		require.Equal(t, readerRows{}, readReaderRows(t, repo.db, a.ID))
	})
}
