// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func childProgressParticipant(
	ctx context.Context, t *testing.T, r *PostgresRepository, configure func(*pgxpool.Config),
) (*PostgresRepository, int32) {
	t.Helper()
	config := r.db.Config()
	config.MaxConns = 1
	configure(config)
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var pid int32
	require.NoError(t, pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	return &PostgresRepository{db: pool}, pid
}

func TestStoreChildProgressAbandonedCommitCanBecomeDurable(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	facts, session := progressFacts(), progressSession()
	const total int32 = 4
	chunks := progressChunks(session, total)
	first, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], total)
	require.NoError(t, err)

	// A deferred trigger blocks COMMIT after the write has acquired both
	// row locks. This gives two observers a deterministic pre-commit view.
	_, err = r.db.Exec(ctx, `CREATE FUNCTION test_hold_child_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM set_config('lock_timeout', '0', true);
			PERFORM pg_advisory_xact_lock(17350241, 50);
			RETURN NULL;
		END
		$$;
		CREATE CONSTRAINT TRIGGER test_hold_child_commit AFTER INSERT ON prt_child_period_chunk
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.chunk_index = 1)
		EXECUTE FUNCTION test_hold_child_commit();`)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, err := r.db.Exec(cleanupCtx, `DROP TRIGGER test_hold_child_commit ON prt_child_period_chunk;
			DROP FUNCTION test_hold_child_commit()`)
		require.NoError(t, err)
	})
	holder, holderPID := childCloseParticipant(ctx, t, r, nil)
	latch, err := holder.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(latch)
	_, err = latch.Exec(ctx, "SELECT pg_advisory_xact_lock(17350241, 50)")
	require.NoError(t, err)

	var connected atomic.Bool
	writer, writerPID := childProgressParticipant(ctx, t, r, func(config *pgxpool.Config) {
		dial := config.ConnConfig.DialFunc
		config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			// After connecting, this client cannot open pgx's separate
			// cancellation connection. PostgreSQL may still process COMMIT.
			if !connected.CompareAndSwap(false, true) {
				return nil, errors.New("test partition blocks the cancel connection")
			}
			return dial(ctx, network, address)
		}
	})
	writeCtx, abandon := context.WithCancel(ctx)
	defer abandon()
	done := make(chan error, 1)
	go func() {
		_, err := writer.StoreChildProgress(writeCtx, key, facts, first, session, chunks[1:3], total)
		done <- err
	}()
	requireChildBackendBlocked(ctx, t, r, writerPID, holderPID, "commit")
	abandon()
	require.ErrorIs(t, childWriteResult(ctx, t, done), context.Canceled, "the client must stop awaiting COMMIT")

	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, chunks[:1], view.Attempt.Chunks, "a reader after abandonment can see the older prefix")
	require.NoError(t, latch.Commit(ctx))
	require.Eventually(t, func() bool {
		var count int
		err := r.db.QueryRow(ctx, "SELECT count(*) FROM prt_child_period_chunk WHERE application_id=$1",
			key.ApplicationID).Scan(&count)
		return err == nil && count == 3
	}, time.Second, 10*time.Millisecond, "the abandoned COMMIT must publish the entire range after the read")

	reconciled, err := r.StoreChildProgress(ctx, key, facts, first, session, chunks[1:], total)
	require.NoError(t, err)
	require.Equal(t, first, reconciled)
	view, err = r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, chunks, view.Attempt.Chunks)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1, 2, 3)
}

type childTestWire struct {
	net.Conn
	sent                  *atomic.Int64
	bytesPerSecond        int64
	receiveBytesPerSecond int64
	firstDataBlock        func()
	lastDataBlock         func()
}

func (w childTestWire) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if w.receiveBytesPerSecond != 0 {
		time.Sleep(time.Second * time.Duration(n) / time.Duration(w.receiveBytesPerSecond))
	}
	return n, err
}

func (w childTestWire) Write(p []byte) (int, error) {
	if w.bytesPerSecond == 0 {
		n, err := w.Conn.Write(p)
		w.sent.Add(int64(n))
		return n, err
	}

	// Send in bounded blocks so a slow transfer still lets PostgreSQL
	// receive the beginning of a command before all bytes are ready.
	written := 0
	for written < len(p) {
		end := min(written+32*1024, len(p))
		time.Sleep(time.Second * time.Duration(end-written) / time.Duration(w.bytesPerSecond))
		if end == len(p) && len(p) > 32*1024 && w.lastDataBlock != nil {
			w.lastDataBlock()
		}
		n, err := w.Conn.Write(p[written:end])
		if written == 0 && len(p) > 32*1024 && w.firstDataBlock != nil {
			w.firstDataBlock()
		}
		written += n
		w.sent.Add(int64(n))
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func childProgressWire(
	ctx context.Context, t *testing.T, r *PostgresRepository, bytesSentPerSecond, bytesReceivedPerSecond int64,
) (*PostgresRepository, *atomic.Int64) {
	t.Helper()
	sent := new(atomic.Int64)
	writer, _ := childProgressParticipant(ctx, t, r, func(config *pgxpool.Config) {
		dial := config.ConnConfig.DialFunc
		config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return childTestWire{
				Conn: conn, sent: sent, bytesPerSecond: bytesSentPerSecond, receiveBytesPerSecond: bytesReceivedPerSecond,
			}, nil
		}
	})
	return writer, sent
}

func TestStoreChildProgressWireBudget(t *testing.T) {
	const total int32 = 256
	const chunkSize = 32 * 1024

	t.Run("identical tail is sent once", func(t *testing.T) {
		r, _, _, key := childCollectionFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		writer, sent := childProgressWire(ctx, t, r, 0, 0)
		facts, session := progressFacts(), progressSession()
		chunks := progressChunks(session, total)
		chunks[0].Periods = make([]byte, chunkSize)
		chunks[0].Periods[0] = 1
		for i := 1; i < len(chunks); i++ {
			chunks[i] = chunks[0]
			chunks[i].Index = int32(i)
		}
		sent.Store(0)
		attempt, err := writer.StoreChildProgress(ctx, key, facts, 0, session, chunks, total)
		require.NoError(t, err)
		require.Less(t, sent.Load(), int64(128*1024), "the client must not send the repeated payload once per chunk")
		view, err := r.GetChildAttempt(ctx, key, facts)
		require.NoError(t, err)
		require.NotNil(t, view.Attempt)
		require.Equal(t, chunks, view.Attempt.Chunks)
		sent.Store(0)
		reconciled, err := writer.StoreChildProgress(ctx, key, facts, attempt, session, chunks, total)
		require.NoError(t, err)
		require.Equal(t, attempt, reconciled)
		require.Less(t, sent.Load(), int64(128*1024), "reconciling an identical tail stays compact")
	})

	t.Run("full distinct catch-up and snapshot over 10 Mbps", func(t *testing.T) {
		r, _, _, key := childCollectionFixture(t)
		// The upload and download share this test deadline. Leave time for database work.
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		writer, sent := childProgressWire(ctx, t, r, 1_250_000, 1_250_000)
		facts, session := progressFacts(), progressSession()
		chunks := progressChunks(session, total)
		for i := range chunks {
			chunks[i].Periods = make([]byte, chunkSize)
			chunks[i].Periods[0] = byte(i) // One distinct byte value per supported chunk.
		}
		sent.Store(0)
		started := time.Now()
		_, err := writer.StoreChildProgress(ctx, key, facts, 0, session, chunks, total)
		require.NoError(t, err, "the full backlog must fit in one transaction even over the slow link")
		require.GreaterOrEqual(t, sent.Load(), int64(total)*chunkSize)
		elapsed := time.Since(started)
		require.Greater(t, elapsed, 5*time.Second, "the upload must outlast the setup idle timer")
		t.Logf("8 MiB upload through a 10 Mbit/s link: %s", elapsed)
		started = time.Now()
		view, err := writer.GetChildAttempt(ctx, key, facts)
		require.NoError(t, err)
		elapsed = time.Since(started)
		require.Greater(t, elapsed, 3*time.Second, "the short setup limit does not truncate the full snapshot")
		t.Logf("8 MiB snapshot through a 10 Mbit/s link: %s", elapsed)
		require.NotNil(t, view.Attempt)
		require.Equal(t, chunks, view.Attempt.Chunks)
	})

	t.Run("continuous write over 10 Mbps", func(t *testing.T) {
		r, _, _, key := childCollectionFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 18*time.Second)
		defer cancel()
		writer, sent := childProgressWire(ctx, t, r, 1_250_000, 0)
		facts, session := progressFacts(), progressSession()
		collection := newChildCollection(facts.InitialHash, facts.FinalStateHash)
		collection.Chunks = childFullBacklog(session)
		collection.Sessions = []repository.ChildSession{session}
		sent.Store(0)
		started := time.Now()
		opening, err := writer.StoreChildContinuousCollection(ctx, key, collection)
		require.NoError(t, err, "the full continuous collection must fit in one transaction over the slow link")
		require.GreaterOrEqual(t, sent.Load(), int64(total)*chunkSize)
		elapsed := time.Since(started)
		require.Greater(t, elapsed, childIdleTimeout, "the upload must outlast the initial idle timer")
		t.Logf("8 MiB continuous upload through a 10 Mbit/s link: %s", elapsed)
		stored, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.Equal(t, opening, stored.Opening)
		require.Equal(t, collection.Chunks, stored.Chunks)
	})
}

func TestChildWriteSessionLimitsReleaseEpochAfterIdleClientDeadline(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	writer, pid := childCloseParticipant(ctx, t, r, nil)

	type settings struct {
		tcp                            bool
		synchronousCommit              string
		keepIdle, keepInterval, probes int
		idleTransactionMS              int
	}
	const read = `SELECT inet_client_addr() IS NOT NULL, current_setting('synchronous_commit'),
		(SELECT setting::int FROM pg_settings WHERE name='tcp_keepalives_idle'),
		(SELECT setting::int FROM pg_settings WHERE name='tcp_keepalives_interval'),
		(SELECT setting::int FROM pg_settings WHERE name='tcp_keepalives_count'),
		(SELECT setting::int FROM pg_settings WHERE name='idle_in_transaction_session_timeout')`
	readSettings := func(ctx context.Context, query interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) settings {
		var limits settings
		require.NoError(t, query.QueryRow(ctx, read).Scan(
			&limits.tcp, &limits.synchronousCommit, &limits.keepIdle,
			&limits.keepInterval, &limits.probes, &limits.idleTransactionMS))
		return limits
	}

	before := readSettings(ctx, writer.db)
	tx, err := writer.beginChildWrite(ctx, key)
	require.NoError(t, err)
	defer tx.rollback()
	writeCtx := tx.ctx
	limits := readSettings(writeCtx, tx)
	require.Equal(t, 5000, limits.idleTransactionMS)
	require.Equal(t, "on", limits.synchronousCommit)
	if limits.tcp {
		require.Equal(t, 15, limits.keepIdle)
		require.Equal(t, 5, limits.keepInterval)
		require.Equal(t, 3, limits.probes)
	}
	require.NoError(t, tx.Commit(writeCtx))
	require.Equal(t, before, readSettings(ctx, writer.db), "ordinary pool calls retain the original connection settings")
	var reusedPID int32
	require.NoError(t, writer.db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&reusedPID))
	require.Equal(t, pid, reusedPID, "read the original connection after COMMIT")

	snapshotTx, err := writer.beginChildRead(ctx)
	require.NoError(t, err)
	defer snapshotTx.rollback()
	require.Equal(t, limits, readSettings(snapshotTx.ctx, snapshotTx), "the snapshot has the same idle and keepalive protection")
	require.NoError(t, snapshotTx.Commit(snapshotTx.ctx))

	// Stop making requests but leave the connection in the open
	// transaction, as when a client deadline expires during a partition.
	idleCtx, idleCancel := context.WithTimeout(ctx, 3*time.Second)
	defer idleCancel()
	idleTx, err := writer.beginChildWrite(idleCtx, key)
	require.NoError(t, err)
	defer idleTx.rollback()
	writeCtx = idleTx.ctx
	require.EqualValues(t, pid, idleTx.Conn().PgConn().PID())
	var state string
	require.NoError(t, r.db.QueryRow(ctx, "SELECT state FROM pg_stat_activity WHERE pid=$1", pid).Scan(&state))
	require.Equal(t, "idle in transaction", state)
	const lockEpoch = `SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE NOWAIT`
	_, err = r.db.Exec(ctx, lockEpoch, key.ApplicationID, unsignedText(key.EpochIndex))
	requireDisputeSchemaError(t, err, "55P03", "")

	<-writeCtx.Done()
	require.ErrorIs(t, writeCtx.Err(), context.DeadlineExceeded)
	require.Eventually(t, func() bool {
		var exists bool
		err := r.db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid=$1)", pid).Scan(&exists)
		return err == nil && !exists
	}, 4*time.Second, 10*time.Millisecond, "the server's idle timeout must end the abandoned backend")
	_, err = r.db.Exec(ctx, lockEpoch, key.ApplicationID, unsignedText(key.EpochIndex))
	require.NoError(t, err, "the closed backend releases its epoch lock")
}

// The proxy has the same failure as a TCP blackhole: both sockets stay open
// while forwarding stops. A reset after the timed call opens a fresh route
// through the same proxy for the retry.
type childTrafficHole struct {
	address      string
	closed       atomic.Bool
	bytesToDrop  atomic.Int64
	bytesDropped atomic.Int64
	mu           sync.Mutex
	sockets      []net.Conn
}

func (h *childTrafficHole) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sock := range h.sockets {
		_ = sock.Close()
	}
	h.sockets = nil
	h.bytesToDrop.Store(0)
	h.closed.Store(false)
}

func startChildTrafficHole(t *testing.T, target string, oneWayLatency time.Duration) *childTrafficHole {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	hole := &childTrafficHole{address: listener.Addr().String()}
	stop, exited := make(chan struct{}), make(chan struct{})
	var pumps sync.WaitGroup
	relay := func(from, to net.Conn, upload bool) {
		// A healthy relay propagates EOF, including when PostgreSQL closes
		// a separate CancelRequest socket without sending a response.
		defer func() {
			_ = from.Close()
			_ = to.Close()
			pumps.Done()
		}()
		buf := make([]byte, 32*1024)
		for !hole.closed.Load() {
			n, err := from.Read(buf)
			if hole.closed.Load() {
				break
			}
			if n != 0 {
				forward := n
				if upload && hole.bytesToDrop.Load() > 0 {
					forward = min(n, int(hole.bytesToDrop.Load()))
				}
				time.Sleep(oneWayLatency)
				if _, err := to.Write(buf[:forward]); err != nil {
					return
				}
				if upload && hole.bytesToDrop.Load() > 0 && hole.bytesToDrop.Add(-int64(forward)) == 0 {
					hole.bytesDropped.Add(1)
					hole.closed.Store(true)
				}
			}
			if err != nil {
				return
			}
		}
		<-stop
	}
	go func() {
		defer close(exited)
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.DialTimeout("tcp", target, time.Second)
			if err != nil {
				_ = client.Close()
				continue
			}
			hole.mu.Lock()
			hole.sockets = append(hole.sockets, client, server)
			hole.mu.Unlock()
			pumps.Add(2)
			go relay(client, server, true)
			go relay(server, client, false)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		_ = listener.Close()
		<-exited
		hole.reset()
		pumps.Wait()
	})
	return hole
}

type childTrafficHoleTracer struct {
	hole       *childTrafficHole
	match      func(string) bool
	armed      atomic.Bool
	afterBytes int64
}

func (tr *childTrafficHoleTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if tr.armed.Load() && tr.match(strings.Join(strings.Fields(d.SQL), " ")) {
		if tr.afterBytes == 0 {
			tr.hole.closed.Store(true)
		} else {
			tr.hole.bytesToDrop.Store(tr.afterBytes)
		}
	}
	return ctx
}

func (*childTrafficHoleTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func childTrafficHolePool(
	t *testing.T, r *PostgresRepository, match func(string) bool, oneWayLatency time.Duration,
	options ...func(*pgxpool.Config),
) (*PostgresRepository, *childTrafficHoleTracer) {
	t.Helper()
	config := r.db.Config()
	target := net.JoinHostPort(config.ConnConfig.Host, strconv.Itoa(int(config.ConnConfig.Port)))
	hole := startChildTrafficHole(t, target, oneWayLatency)
	host, port, err := net.SplitHostPort(hole.address)
	require.NoError(t, err)
	p, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	config.ConnConfig.Host, config.ConnConfig.Port = host, uint16(p)
	config.ConnConfig.Fallbacks = nil
	config.MaxConns, config.MinConns = 1, 0
	tr := &childTrafficHoleTracer{hole: hole, match: match}
	config.ConnConfig.Tracer = tr
	for _, option := range options {
		option(config)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() {
		hole.reset()
		pool.Close()
	})
	return &PostgresRepository{db: pool}, tr
}

func childFullBacklog(session repository.ChildSession) []repository.ChildPeriodChunk {
	const chunkSize = 32 * 1024
	chunks := progressChunks(session, 256)
	for i := range chunks {
		chunks[i].Periods = make([]byte, chunkSize)
		chunks[i].Periods[0] = byte(i)
	}
	return chunks
}

func TestChildDatabaseDeadlineAppliesBeforeTransfer(t *testing.T) {
	const (
		coldConnection = "cold connection"
		idlePing       = "idle connection ping"
		begin          = "begin"
		epochLock      = "epoch lock"
		attemptLock    = "attempt lock"
		poolOccupied   = "pool occupied"
		freshSelection = "fresh selection"
	)
	for _, phase := range []string{
		coldConnection, idlePing, begin, epochLock, attemptLock, poolOccupied, freshSelection,
	} {
		t.Run(phase, func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			writer, tr := childTrafficHolePool(t, r, func(query string) bool {
				switch phase {
				case begin:
					return strings.HasPrefix(query, "begin")
				case epochLock:
					return strings.Contains(query, "FROM epoch") && strings.Contains(query, "FOR SHARE")
				case attemptLock:
					return strings.Contains(query, "FROM prt_child_attempt") && strings.Contains(query, "FOR UPDATE")
				case freshSelection:
					return strings.Contains(query, "FROM prt_child_attempt")
				default:
					return false
				}
			}, 0)
			facts, session := progressFacts(), progressSession()
			chunks := childFullBacklog(session)
			const count int32 = 256
			var attempt int32
			if phase != coldConnection {
				var err error
				attempt, err = writer.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], count)
				require.NoError(t, err)
			}
			if phase == idlePing {
				// The pgxpool default pings sockets idle for more than one second.
				time.Sleep(1100 * time.Millisecond)
			}
			callCtx, stop := context.WithTimeout(ctx, 3*time.Second)
			defer stop()
			switch phase {
			case poolOccupied:
				held, err := writer.db.Acquire(ctx)
				require.NoError(t, err)
				defer held.Release()
				started := time.Now()
				_, err = writer.StoreChildProgress(callCtx, key, facts, attempt, session, chunks, count)
				elapsed := time.Since(started)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
				t.Logf("full backlog with occupied pool: %s", elapsed)
				require.Less(t, elapsed, 5*time.Second)
				held.Release()
			default:
				switch phase {
				case idlePing, coldConnection:
					tr.hole.closed.Store(true)
				default:
					tr.armed.Store(true)
				}
				started := time.Now()
				var err error
				if phase == freshSelection {
					_, err = writer.GetChildAttempt(callCtx, key, facts)
				} else {
					_, err = writer.StoreChildProgress(callCtx, key, facts, attempt, session, chunks, count)
				}
				elapsed := time.Since(started)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
				t.Logf("blackhole before transfer with full backlog and 3 s deadline: %s", elapsed)
				require.Less(t, elapsed, 4*time.Second, "setup must leave enough time for the machine to continue")
				tr.armed.Store(false)
				tr.hole.reset()
			}

			if attempt == 0 {
				requireChildProgressRows(t, r, key, 0, 0, 0)
			} else {
				requireChildProgressRows(t, r, key, 1, 1, 0, 0)
			}
			durable, err := writer.StoreChildProgress(ctx, key, facts, attempt, session, chunks, count)
			require.NoError(t, err, "the restored link confirms the full backlog in one attempt")
			if attempt != 0 {
				require.Equal(t, attempt, durable)
			}
			view, err := r.GetChildAttempt(ctx, key, facts)
			require.NoError(t, err)
			require.NotNil(t, view.Attempt)
			require.Equal(t, chunks, view.Attempt.Chunks)
		})
	}
}

func TestChildDatabaseDeadlineAppliesDuringTransfer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		boundaries int
	}{
		{name: "mid upload", boundaries: 1},
		{name: "persistent partial outage", boundaries: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			writer, tr := childTrafficHolePool(t, r, func(query string) bool {
				return strings.HasPrefix(query, "WITH runs AS MATERIALIZED")
			}, 0)
			// Let the connection, locks and the first part of each payload
			// through. Drop the rest without closing the socket.
			tr.afterBytes = 16 * 1024
			facts, session := progressFacts(), progressSession()
			chunks := childFullBacklog(session)
			const count = 256
			attempt, err := writer.StoreChildProgress(t.Context(), key, facts, 0, session, chunks[:1], count)
			require.NoError(t, err)

			tr.armed.Store(true)
			var maxPause time.Duration
			for boundary := 1; boundary <= tc.boundaries; boundary++ {
				started := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				_, err := writer.StoreChildProgress(ctx, key, facts, attempt, session, chunks[1:boundary+1], count)
				cancel()
				pause := time.Since(started)
				maxPause = max(maxPause, pause)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
				require.Less(t, pause, 4*time.Second)
				require.EqualValues(t, boundary, tr.hole.bytesDropped.Load(), "each attempt sent part of the payload")
				tr.hole.reset()
				requireChildProgressRows(t, r, key, 1, 1, 0, 0)
			}
			t.Logf("maximum pause with 3 s deadline across %d failed uploads: %s", tc.boundaries, maxPause)
			tr.armed.Store(false)
			durable, err := writer.StoreChildProgress(t.Context(), key, facts, attempt, session, chunks[1:], count)
			require.NoError(t, err)
			require.Equal(t, attempt, durable)
			view, err := r.GetChildAttempt(t.Context(), key, facts)
			require.NoError(t, err)
			require.NotNil(t, view.Attempt)
			require.Equal(t, chunks, view.Attempt.Chunks, "the entire backlog becomes durable after recovery")
		})
	}
}

func TestChildProgressWaitsForSlowConnectionWithoutCollector(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	// Delay packets in both directions over a real connection. Even a single
	// chunk must have time to acquire the locks and commit without a collector.
	writer, _ := childTrafficHolePool(t, r, nil, 250*time.Millisecond)
	facts, session := progressFacts(), progressSession()
	chunks := progressChunks(session, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	started := time.Now()
	attempt, err := writer.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], 2)
	require.NoError(t, err)
	elapsed := time.Since(started)
	t.Logf("one chunk via cold connection with 500 ms round trip: %s", elapsed)
	require.Greater(t, elapsed, 3*time.Second)
	view, err := writer.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, attempt, view.Attempt.Number)
	require.Equal(t, chunks[:1], view.Attempt.Chunks)
}

func unresolvableChildConfig(t *testing.T) *pgxpool.Config {
	t.Helper()
	config, err := pgxpool.ParseConfig("postgres://postgres@database:5432/rollupsdb?sslmode=disable")
	require.NoError(t, err)
	config.ConnConfig.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return config
}

func TestChildDatabaseLookupFailureIsUnavailable(t *testing.T) {
	pool, err := pgxpool.NewWithConfig(t.Context(), unresolvableChildConfig(t))
	require.NoError(t, err)
	defer pool.Close()
	r := &PostgresRepository{db: pool}
	const count int32 = 4
	key := repository.ChildOpeningKey{ApplicationID: 1}
	facts, session := progressFacts(), progressSession()
	chunks := progressChunks(session, count)
	requireLookupFailure := func(err error) {
		t.Helper()
		var connect *pgconn.ConnectError
		require.ErrorAs(t, err, &connect)
		var dns *net.DNSError
		require.ErrorAs(t, err, &dns)
		require.True(t, dns.IsNotFound)
		require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	}
	_, err = r.StoreChildProgress(t.Context(), key, facts, 0, session, chunks[:1], count)
	requireLookupFailure(err)
	_, err = r.GetChildAttempt(t.Context(), key, facts)
	requireLookupFailure(err)
}

func TestChildDatabaseReadWriteTargetUnavailableWhileReadOnly(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	config := r.db.Config()
	// Apply these settings only to the connection under test. The fixture
	// uses the real target_session_attrs=read-write check against PostgreSQL.
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	config.ConnConfig.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	defer pool.Close()
	reader := &PostgresRepository{db: pool}

	_, err = reader.GetChildAttempt(t.Context(), key, progressFacts())
	require.ErrorIs(t, err, pgconn.ErrReadOnlyConnection)
	var connect *pgconn.ConnectError
	require.ErrorAs(t, err, &connect)
	var server *pgconn.PgError
	require.False(t, errors.As(err, &server), "the client rejected the target before returning a usable connection")
	var network net.Error
	require.False(t, errors.As(err, &network), "the server is reachable")
	require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
}

func TestChildDatabaseReusesConnectionAfterIdleSocketClosed(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	writer, tr := childTrafficHolePool(t, r, nil, 0, func(config *pgxpool.Config) {
		// Force BEGIN to see the failure even if scheduling delays the next
		// acquire past the pool's ordinary idle ping threshold.
		config.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	facts, session := progressFacts(), progressSession()
	const count int32 = 4
	chunks := progressChunks(session, count)
	attempt, err := writer.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], count)
	require.NoError(t, err)

	// Send FIN to the idle pooled socket. Leave its receive half open so
	// the next BEGIN can write, then pgx sees EOF while waiting for a reply.
	tr.hole.mu.Lock()
	sockets := append([]net.Conn(nil), tr.hole.sockets...)
	tr.hole.mu.Unlock()
	require.Len(t, sockets, 2)
	client, ok := sockets[0].(*net.TCPConn)
	require.True(t, ok)
	require.NoError(t, client.CloseWrite())

	_, err = writer.StoreChildProgress(ctx, key, facts, attempt, session, chunks[1:], count)
	require.ErrorIs(t, err, pgconn.ErrConnClosed)
	require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)

	confirmed, err := writer.StoreChildProgress(ctx, key, facts, attempt, session, chunks[1:], count)
	require.NoError(t, err, "the pool must discard the socket and reconnect")
	require.Equal(t, attempt, confirmed)
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, chunks, view.Attempt.Chunks)
}

func TestClassifyChildDatabaseError(t *testing.T) {
	config := unresolvableChildConfig(t)
	_, lookupErr := pgconn.ConnectConfig(t.Context(), &config.ConnConfig.Config)
	var connect *pgconn.ConnectError
	require.ErrorAs(t, lookupErr, &connect)

	for _, tc := range []struct {
		name        string
		cause       error
		unavailable bool
	}{
		{name: "context deadline", cause: context.DeadlineExceeded, unavailable: true},
		{name: "end of connection", cause: io.ErrUnexpectedEOF, unavailable: true},
		{name: "connection refused", cause: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, unavailable: true},
		{name: "connection failure", cause: &pgconn.PgError{Code: "08006"}, unavailable: true},
		{name: "driver DNS lookup", cause: lookupErr, unavailable: true},
		{name: "driver socket closed", cause: pgconn.ErrConnClosed, unavailable: true},
		{name: "read-only transaction", cause: &pgconn.PgError{Code: "25006"}, unavailable: true},
		{name: "statement canceled by server", cause: &pgconn.PgError{Code: "57014"}, unavailable: true},
		{name: "postgres serialization", cause: &pgconn.PgError{Code: "40001"}, unavailable: true},
		{name: "postgres deadlock", cause: &pgconn.PgError{Code: "40P01"}, unavailable: true},
		{name: "postgres lock", cause: &pgconn.PgError{Code: "55P03"}, unavailable: true},
		{name: "postgres overloaded", cause: &pgconn.PgError{Code: "53300"}, unavailable: true},
		{name: "postgres shutdown", cause: &pgconn.PgError{Code: "57P01"}, unavailable: true},
		{name: "postgres idle timeout", cause: &pgconn.PgError{Code: "57P05"}, unavailable: true},
		{name: "postgres idle transaction timeout", cause: &pgconn.PgError{Code: "25P03"}, unavailable: true},
		{name: "postgres protocol violation", cause: &pgconn.PgError{Code: "08P01"}},
		{name: "postgres schema error", cause: &pgconn.PgError{Code: "42P01"}},
		{name: "postgres constraint violation", cause: &pgconn.PgError{Code: "23503"}},
		{name: "postgres invalid credentials", cause: &pgconn.PgError{Code: "28P01"}},
		{name: "postgres unknown database", cause: &pgconn.PgError{Code: "3D000"}},
		{name: "closed transaction", cause: pgx.ErrTxClosed},
		{name: "scan error", cause: errors.New("scan value of incompatible type")},
		{name: "prefix", cause: repository.ErrChildInvalidPrefix},
		{name: "request", cause: &repository.ChildRequestError{Operation: "store", Reason: "invalid chunk count"}},
		{name: "canceled", cause: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cause
			classifyChildDatabaseError(t.Context(), &err)
			require.Equal(t, tc.unavailable, errors.Is(err, repository.ErrChildDatabaseUnavailable), "%v", err)
			var pgErr *pgconn.PgError
			if errors.As(tc.cause, &pgErr) {
				var actual *pgconn.PgError
				require.ErrorAs(t, err, &actual)
				require.Same(t, pgErr, actual)
			} else {
				require.ErrorIs(t, err, tc.cause)
			}
		})
	}
}

func TestClassifyChildDatabaseErrorKeepsDefinitiveResultAfterDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	for _, outcome := range []error{
		repository.ErrNotFound,
		repository.ErrChildEpochTerminal,
		repository.ErrChildOpeningConflict,
		repository.ErrChildAttemptMarked,
		repository.ErrChildAttemptOutdated,
		repository.ErrChildAttemptUnconfirmed,
		repository.ErrChildChunkConflict,
		repository.ErrChildInvalidPrefix,
		&repository.ChildRequestError{Operation: "store", Reason: "invalid chunk count"},
		&pgconn.PgError{Code: "42P01"},
	} {
		err := outcome
		classifyChildDatabaseError(ctx, &err)
		require.Equal(t, outcome, err)
		require.NotErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	}
}

type childWaitForDeadlineAfterCommit struct{}

func (childWaitForDeadlineAfterCommit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (childWaitForDeadlineAfterCommit) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if data.Err == nil && data.CommandTag.String() == "COMMIT" {
		// The server has confirmed COMMIT but the repository has not seen
		// the result yet. Let the caller's write window expire here.
		<-ctx.Done()
	}
}

func TestStoreChildProgressReportsCommittedConflictAfterDeadline(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	facts, session := progressFacts(), progressSession()
	const total int32 = 4
	chunks := progressChunks(session, total)
	attempt, err := r.StoreChildProgress(t.Context(), key, facts, 0, session, chunks[:1], total)
	require.NoError(t, err)
	writer, _ := childProgressParticipant(t.Context(), t, r, func(config *pgxpool.Config) {
		config.ConnConfig.Tracer = childWaitForDeadlineAfterCommit{}
	})
	conflict := chunks[0]
	conflict.EndStateHash[0] ^= 1
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	number, err := writer.StoreChildProgress(ctx, key, facts, attempt, session, []repository.ChildPeriodChunk{conflict}, total)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, err, repository.ErrChildChunkConflict)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	require.Equal(t, attempt, number)

	view, err := r.GetChildAttempt(t.Context(), key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, repository.ChildCheckChunkConflict, view.Attempt.FailedCheck)
	require.Equal(t, session.ID, view.Attempt.FailedSession)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)
}

func TestStoreChildProgressReportsParentCancellationDuringPayload(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	dataSent := make(chan struct{})
	var once sync.Once
	writer, pid := childProgressParticipant(ctx, t, r, func(config *pgxpool.Config) {
		dial := config.ConnConfig.DialFunc
		config.ConnConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return childTestWire{
				Conn: conn, sent: new(atomic.Int64), bytesPerSecond: 2_000_000,
				firstDataBlock: func() { once.Do(func() { close(dataSent) }) },
			}, nil
		}
	})
	facts, session := progressFacts(), progressSession()
	chunks := childFullBacklog(session)
	writeCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := writer.StoreChildProgress(writeCtx, key, facts, 0, session, chunks, 256)
		done <- err
	}()
	select {
	case <-dataSent:
		stop()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	err := childWriteResult(ctx, t, done)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	var transport *net.OpError
	require.ErrorAs(t, err, &transport, "keep the pgx socket error for diagnosis")

	// The write stopped inside its payload message. pgx sends Terminate and then
	// keeps the socket open for up to 15 s until the server closes it. PostgreSQL
	// reads Terminate as payload bytes and waits for the rest until the idle
	// limit, which the write extended to the client's deadline. End that backend
	// instead of waiting, then check that nothing committed.
	_, err = r.db.Exec(ctx, "SELECT pg_terminate_backend($1, 5000)", pid)
	require.NoError(t, err)
	var live int
	require.NoError(t, r.db.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE pid=$1", pid).Scan(&live))
	require.Zero(t, live, "the backend of the abandoned write has ended")
	requireChildProgressRows(t, r, key, 0, 0, 0)
}

func TestChildMetadataWritesAllowSlowCommitAfterAcquiringLocks(t *testing.T) {
	const (
		closeAttempt = "close"
		markAttempt  = "mark"
		register     = "register proof session"
	)
	for _, operation := range []string{closeAttempt, markAttempt, register} {
		t.Run(operation, func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			facts, session := progressFacts(), progressSession()
			chunks := progressChunks(session, 1)
			attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks, 1)
			require.NoError(t, err)
			_, err = r.db.Exec(ctx, `CREATE OR REPLACE FUNCTION test_slow_child_commit() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					PERFORM pg_sleep(4);
					RETURN NULL;
				END
				$$`)
			require.NoError(t, err)
			triggerEvent := "INSERT ON prt_child_opening"
			switch operation {
			case markAttempt:
				triggerEvent = "UPDATE ON prt_child_attempt"
			case register:
				triggerEvent = "INSERT ON prt_child_session"
			}
			_, err = r.db.Exec(ctx, "CREATE CONSTRAINT TRIGGER test_slow_commit AFTER "+triggerEvent+
				" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_slow_child_commit()")
			require.NoError(t, err)
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				_, err := r.db.Exec(cleanup, "DROP FUNCTION test_slow_child_commit() CASCADE")
				require.NoError(t, err)
			})

			started := time.Now()
			switch operation {
			case closeAttempt:
				opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
				opening.Attempt = attempt
				durable, err := r.CloseChildAttempt(ctx, key, opening, 1, repository.ChildJoinProof{}, progressSession())
				require.NoError(t, err)
				require.Equal(t, attempt, durable.Attempt)
			case markAttempt:
				number, check, err := r.MarkChildAttemptFailed(ctx, key, facts, attempt, &session, repository.ChildCheckSplice, 1, 0)
				require.NoError(t, err)
				require.Equal(t, attempt, number)
				require.Equal(t, repository.ChildCheckSplice, check)
			case register:
				proof := progressSession()
				number, err := r.StoreChildProgress(ctx, key, facts, attempt, proof, nil, 1)
				require.NoError(t, err)
				require.Equal(t, attempt, number)
				requireChildProgressRows(t, r, key, 1, 2, 0, 0)
			}
			elapsed := time.Since(started)
			t.Logf("%s committed after %s", operation, elapsed)
			require.Greater(t, elapsed, 3*time.Second, "the old shared 3 s deadline cannot confirm this write")
		})
	}
}
