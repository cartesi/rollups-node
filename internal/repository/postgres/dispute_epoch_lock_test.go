// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func childCloseParticipant(
	ctx context.Context, t *testing.T, r *PostgresRepository, tracer pgx.QueryTracer,
) (*PostgresRepository, int32) {
	t.Helper()
	config := r.db.Config()
	config.MaxConns, config.ConnConfig.Tracer = 1, tracer
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var pid int32
	require.NoError(t, pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	return &PostgresRepository{db: pool}, pid
}

// Pause the client before the selected SQL. This holds existing database locks
// without making the gate itself depend on the production lock_timeout.
type childWriteGate struct {
	query   string
	entered chan struct{}
	resume  chan struct{}
}

func gateChildCollectionWrite(query string) *childWriteGate {
	return &childWriteGate{query: query, entered: make(chan struct{}, 1), resume: make(chan struct{})}
}

func (g *childWriteGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	// pgx sends "commit" in Tx.Commit. A prefix match skips BEGIN with READ COMMITTED.
	if strings.HasPrefix(strings.TrimSpace(data.SQL), g.query) {
		g.entered <- struct{}{}
		select {
		case <-g.resume:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (*childWriteGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (g *childWriteGate) wait(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-ctx.Done():
		t.Fatalf("operation did not reach %q: %v", g.query, ctx.Err())
	}
}

func requireChildBackendBlocked(
	ctx context.Context, t *testing.T, r *PostgresRepository, blocked, blocker int32, expectedSQL string,
) {
	t.Helper()
	var statement string
	require.Eventually(t, func() bool {
		err := r.db.QueryRow(ctx, `SELECT query FROM pg_stat_activity WHERE pid=$2 AND $1=ANY(pg_blocking_pids(pid))`,
			blocker, blocked).Scan(&statement)
		return err == nil
	}, time.Second, 10*time.Millisecond, "backend %d must wait for backend %d before the 2-second row lock timeout", blocked, blocker)
	require.Contains(t, statement, expectedSQL, "the server must be waiting in the expected SQL statement")
}

func childWriteResult(ctx context.Context, t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return ctx.Err()
	}
}

func seedChildTerminalReconciliation(t *testing.T) (*PostgresRepository, repository.ChildOpeningKey, repository.EpochClaimRequest) {
	t.Helper()
	r := openEpochProgressRepository(t)
	base := seedDaveForeclosure(t, r)
	epoch := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(base.ApplicationID).WithEpochIndex(0).Build()
	root.Address, root.StartInstant = *epoch.TournamentAddress, epoch.LastBlock
	root.Snapshot = model.TournamentSnapshot{AsOfBlock: 18, FinishedAtBlock: 18, Standing: model.TournamentStandingRootFailed,
		BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionNoWinner}}
	require.NoError(t, r.StoreTournamentEvents(t.Context(), base.ApplicationID, []*repository.TournamentEventBatch{{Tournament: root}}, 18))
	computeProgressPRTEpoch(t, r, base.ApplicationID, 0)
	key := repository.ChildOpeningKey{ApplicationID: base.ApplicationID, EpochIndex: 0}
	return r, key, repository.EpochClaimRequest{ApplicationID: base.ApplicationID, Index: 0, ObservedBlock: 18,
		BackfillRoot: true, Deployment: base.Deployment}
}

func childChunkCount(ctx context.Context, t *testing.T, r *PostgresRepository, key repository.ChildOpeningKey) int {
	t.Helper()
	var chunks int
	require.NoError(t, r.db.QueryRow(ctx, `SELECT count(*) FROM prt_child_period_chunk
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256`,
		key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String()).Scan(&chunks))
	return chunks
}

func TestChildCollectionEpochLock(t *testing.T) {
	t.Run("closure first", func(t *testing.T) {
		r, key, settlement := seedChildTerminalReconciliation(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		gate := gateChildCollectionWrite("INSERT INTO prt_child_opening")
		closer, closerPID := childCloseParticipant(ctx, t, r, gate)
		writer, writerPID := childCloseParticipant(ctx, t, r, nil)
		collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
		closed, settled := make(chan error, 1), make(chan error, 1)
		go func() { closed <- storeTestChildCollection(ctx, closer, key, collection) }()
		gate.wait(ctx, t)
		_, err := r.db.Exec(ctx, "SELECT 1 FROM application WHERE id=$1 FOR UPDATE NOWAIT", key.ApplicationID)
		require.NoError(t, err, "an independent session can lock application while the closer holds epoch")
		go func() {
			_, err := writer.ReconcileEpochClaim(ctx, settlement)
			settled <- err
		}()
		requireChildBackendBlocked(ctx, t, r, writerPID, closerPID, "FROM epoch")
		_, err = r.db.Exec(ctx, "SELECT 1 FROM application WHERE id=$1 FOR NO KEY UPDATE NOWAIT", key.ApplicationID)
		requireDisputeSchemaError(t, err, "55P03", "") // Reconciliation already owns the application lock.

		close(gate.resume)
		require.NoError(t, childWriteResult(ctx, t, closed))
		require.NoError(t, childWriteResult(ctx, t, settled))
		require.Equal(t, model.EpochStatus_ClaimNoWinner, requireProgressEpoch(t, r, key.EpochIndex).Status)
		require.Equal(t, len(collection.Chunks), childChunkCount(ctx, t, r, key))
		deleted, err := r.SweepChildPeriodChunks(ctx)
		require.NoError(t, err)
		require.Equal(t, map[int64]int64{key.ApplicationID: int64(len(collection.Chunks)) + 1}, deleted)
		require.ErrorIs(t, storeTestChildCollection(ctx, r, key, collection), repository.ErrChildEpochTerminal)
		require.Zero(t, childChunkCount(ctx, t, r, key))
		opening, err := r.GetChildOpening(ctx, key)
		require.NoError(t, err)
		requireChildOpeningResult(t, collection.Opening, opening)
	})

	t.Run("settlement first", func(t *testing.T) {
		r, key, settlement := seedChildTerminalReconciliation(t)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
		require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
		fresh := key
		cycle, err := model.Uint256FromBig(big.NewInt(1))
		require.NoError(t, err)
		fresh.BaseCycle = cycle
		gate := gateChildCollectionWrite("commit")
		writer, writerPID := childCloseParticipant(ctx, t, r, gate)
		closer, closerPID := childCloseParticipant(ctx, t, r, nil)
		closed, settled := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := writer.ReconcileEpochClaim(ctx, settlement)
			settled <- err
		}()
		gate.wait(ctx, t)
		deleted, err := r.SweepChildPeriodChunks(ctx)
		require.NoError(t, err)
		require.Empty(t, deleted, "the sweep still sees the committed live status")
		require.Equal(t, len(collection.Chunks), childChunkCount(ctx, t, r, key))
		go func() { closed <- storeTestChildCollection(ctx, closer, fresh, collection) }()
		requireChildBackendBlocked(ctx, t, r, closerPID, writerPID, "FOR SHARE")

		close(gate.resume)
		require.NoError(t, childWriteResult(ctx, t, settled))
		require.ErrorIs(t, childWriteResult(ctx, t, closed), repository.ErrChildEpochTerminal)
		require.Equal(t, model.EpochStatus_ClaimNoWinner, requireProgressEpoch(t, r, key.EpochIndex).Status)
		deleted, err = r.SweepChildPeriodChunks(ctx)
		require.NoError(t, err)
		require.Equal(t, map[int64]int64{key.ApplicationID: int64(len(collection.Chunks)) + 1}, deleted)
		require.ErrorIs(t, storeTestChildCollection(ctx, r, key, collection), repository.ErrChildEpochTerminal)
		require.Zero(t, childChunkCount(ctx, t, r, key))
		require.Zero(t, childChunkCount(ctx, t, r, fresh))
		unpublished, err := r.GetChildOpening(ctx, fresh)
		require.NoError(t, err)
		require.Nil(t, unpublished)
	})
}

func TestChildCollectionConcurrentClose(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate := gateChildCollectionWrite("commit")
	first, firstPID := childCloseParticipant(ctx, t, r, gate)
	second, secondPID := childCloseParticipant(ctx, t, r, nil)
	want := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	other := newChildCollection(want.Opening.InitialHash, want.Opening.FinalStateHash)
	written, conflicting := make(chan error, 1), make(chan error, 1)
	go func() { written <- storeTestChildCollection(ctx, first, key, want) }()
	gate.wait(ctx, t)
	opening, err := r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Nil(t, opening, "the staged header is invisible before commit")
	require.Zero(t, childChunkCount(ctx, t, r, key))
	go func() { conflicting <- storeTestChildCollection(ctx, second, key, other) }()
	// The epoch SHARE locks coexist. The attempt insert resolves ownership before writing an opening.
	requireChildBackendBlocked(ctx, t, r, secondPID, firstPID, "INSERT INTO prt_child_attempt")

	close(gate.resume)
	require.NoError(t, childWriteResult(ctx, t, written))
	require.ErrorIs(t, childWriteResult(ctx, t, conflicting), repository.ErrChildOpeningConflict)
	stored, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	requireStoredChildCollection(t, want, stored)
	requireChildProgressRows(t, r, key, 1, 2, 1, 0, 1)
}

func TestChildCollectionLockTimeoutAndRetry(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	blocker, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(blocker)
	_, err = blocker.Exec(ctx, `SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE`,
		key.ApplicationID, unsignedText(key.EpochIndex))
	require.NoError(t, err)
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	err = storeTestChildCollection(ctx, r, key, collection)
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	requireDisputeSchemaError(t, err, "55P03", "")
	opening, err := r.GetChildOpening(ctx, key)
	require.NoError(t, err)
	require.Nil(t, opening)
	require.Zero(t, childChunkCount(ctx, t, r, key))

	require.NoError(t, blocker.Rollback(ctx))
	require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
	stored, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	requireStoredChildCollection(t, collection, stored)
}

func TestChildCollectionEpochLockSerializesStageLocator(t *testing.T) {
	r, key, _ := seedChildTerminalReconciliation(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate := gateChildCollectionWrite("commit")
	closer, closerPID := childCloseParticipant(ctx, t, r, gate)
	writer, writerPID := childCloseParticipant(ctx, t, r, nil)
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	epoch := requireProgressEpoch(t, r, key.EpochIndex)
	stage := repository.PRTEpochStage{Index: epoch.Index, Machine: *epoch.MachineHash, Outputs: *epoch.TxBufferDataBlock,
		Event: repository.EpochEvent{Block: 19, TransactionHash: repotest.UniqueHash()}}
	closed, staged := make(chan error, 1), make(chan error, 1)
	go func() { closed <- storeTestChildCollection(ctx, closer, key, collection) }()
	gate.wait(ctx, t)
	require.Nil(t, requireProgressEpoch(t, r, key.EpochIndex).StagedAtBlock)
	go func() { staged <- writer.StorePRTEpochStage(ctx, key.ApplicationID, stage) }()
	requireChildBackendBlocked(ctx, t, r, writerPID, closerPID, "FOR NO KEY UPDATE OF e")

	close(gate.resume)
	require.NoError(t, childWriteResult(ctx, t, closed))
	require.NoError(t, childWriteResult(ctx, t, staged))
	stored := requireProgressEpoch(t, r, key.EpochIndex)
	require.Equal(t, &stage.Event.Block, stored.StagedAtBlock)
	require.Equal(t, model.EpochStatus_ClaimComputed, stored.Status)
}
