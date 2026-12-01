// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"crypto/sha256"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestDisputeOpenedPeriodTransportBudget(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	opening := publishChildForArtifactTest(t, r, key)
	index := uint64(14)
	payload := make([]byte, (32<<20)+16)
	payload[0], payload[len(payload)-1] = 1, 2
	first, last := make(chan time.Time, 1), make(chan time.Time, 1)
	sent := new(atomic.Int64)
	writer, pid := childProgressParticipant(ctx, t, r, func(config *pgxpool.Config) {
		dial := config.ConnConfig.DialFunc
		config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return childTestWire{
				Conn: conn, sent: sent, bytesPerSecond: 4 << 20,
				firstDataBlock: func() { first <- time.Now() },
				lastDataBlock:  func() { last <- time.Now() },
			}, nil
		}
	})
	// Warm the statement on the same physical connection. The larger Bind
	// must survive even when pgx can omit a new prepare exchange.
	_, err := writer.StoreOpenedChildPeriod(ctx, key, opening, 0, make([]byte, 16))
	require.NoError(t, err)
	const readLimits = "SELECT pg_backend_pid(),current_setting('idle_in_transaction_session_timeout')"
	var seenPID int32
	var initialIdle string
	require.NoError(t, writer.db.QueryRow(ctx, readLimits).Scan(&seenPID, &initialIdle))
	require.Equal(t, pid, seenPID)

	type putResult struct {
		receipt repository.ChildPeriodReceipt
		end     time.Time
		err     error
	}
	done := make(chan putResult, 1)
	go func() {
		receipt, err := writer.StoreOpenedChildPeriod(ctx, key, opening, index, payload)
		done <- putResult{receipt, time.Now(), err}
	}()
	var firstBlock time.Time
	select {
	case firstBlock = <-first:
	case <-ctx.Done():
		t.Fatal("the upload never started")
	}
	// The gate follows Bind. A writer already holding SHARE would make
	// this independent settlement lock fail immediately.
	const settle = "SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE NOWAIT"
	var exists int
	require.NoError(t, r.db.QueryRow(ctx, settle, key.ApplicationID, unsignedText(key.EpochIndex)).Scan(&exists))
	require.Equal(t, 1, exists)
	var written putResult
	select {
	case written = <-done:
	case <-ctx.Done():
		t.Fatal("the period put did not complete")
	}
	require.NoError(t, written.err)
	require.Equal(t, repository.ChildPeriodReceipt{Index: index, Digest: sha256.Sum256(payload)}, written.receipt)
	select {
	case lastBlock := <-last:
		wire := lastBlock.Sub(firstBlock)
		// The server must receive the final block before acquiring SHARE,
		// so this interval bounds live lock retention on this connection.
		afterWire := written.end.Sub(lastBlock)
		require.Greater(t, wire, 5*time.Second)
		t.Logf("payload=%d B wire=%s final write through COMMIT=%s", len(payload), wire, afterWire)
	case <-ctx.Done():
		t.Fatal("the upload did not reach its last block")
	}

	var finalIdle string
	require.NoError(t, writer.db.QueryRow(ctx, readLimits).Scan(&seenPID, &finalIdle))
	require.Equal(t, pid, seenPID)
	require.Equal(t, initialIdle, finalIdle)
	_, period, err := getPublishedChildPeriod(ctx, r, key, index, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.Equal(t, payload, period)

	// When settlement holds the epoch first, the writer still sends the
	// full parameter. PostgreSQL then times out waiting for SHARE.
	blocker, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(blocker)
	require.NoError(t, blocker.QueryRow(ctx, settle, key.ApplicationID, unsignedText(key.EpochIndex)).Scan(&exists))
	require.Equal(t, 1, exists)

	const contendedIndex uint64 = 15
	beforeSend := sent.Load()
	receipt, err := writer.StoreOpenedChildPeriod(ctx, key, opening, contendedIndex, payload)
	timedOut := time.Now()
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	requireDisputeSchemaError(t, err, "55P03", "")
	require.Empty(t, receipt)
	require.GreaterOrEqual(t, sent.Load()-beforeSend, int64(len(payload)))
	require.Len(t, first, 1)
	require.Len(t, last, 1)
	wireStart, wireEnd := <-first, <-last
	require.Greater(t, wireEnd.Sub(wireStart), 5*time.Second)
	require.GreaterOrEqual(t, timedOut.Sub(wireEnd), 2*time.Second)
	t.Logf("contended payload=%d B wire=%s final write through 55P03=%s", len(payload), wireEnd.Sub(wireStart), timedOut.Sub(wireEnd))

	const readPeriod = `
		SELECT payload FROM prt_opened_child_period
		WHERE (application_id,epoch_index,base_cycle,period_index) = ($1,$2::text::uint64,$3::text::uint256,$4::text::uint64)`
	args := childScalarArgs(key, unsignedText(contendedIndex))
	var stored []byte
	require.ErrorIs(t, r.db.QueryRow(ctx, readPeriod, args...).Scan(&stored), pgx.ErrNoRows)

	require.NoError(t, blocker.Rollback(ctx))
	beforeSend = sent.Load()
	receipt, err = writer.StoreOpenedChildPeriod(ctx, key, opening, contendedIndex, payload)
	require.NoError(t, err)
	require.Equal(t, repository.ChildPeriodReceipt{Index: contendedIndex, Digest: sha256.Sum256(payload)}, receipt)
	require.GreaterOrEqual(t, sent.Load()-beforeSend, int64(len(payload)), "retry must transmit the entire payload")
	require.NoError(t, r.db.QueryRow(ctx, readPeriod, args...).Scan(&stored))
	require.Equal(t, payload, stored)
}
