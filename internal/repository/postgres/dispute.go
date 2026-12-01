// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var terminalChildEpochStatuses = []string{
	model.EpochStatus_ClaimAccepted.String(),
	model.EpochStatus_ClaimLost.String(),
	model.EpochStatus_ClaimNoWinner.String(),
}

const selectChildEpochTerminal = `
        SELECT status = ANY($3::text[]::"EpochStatus"[])
        FROM epoch WHERE application_id=$1 AND index=$2::text::uint64`

func requireLiveChildEpoch(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, lockEpoch bool) error {
	query := selectChildEpochTerminal
	if lockEpoch {
		query += " FOR SHARE"
	}
	var terminal bool
	err := tx.QueryRow(ctx, query, pgx.QueryExecModeExec, key.ApplicationID, unsignedText(key.EpochIndex), terminalChildEpochStatuses).
		Scan(&terminal)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("child epoch %d for application %d: %w", key.EpochIndex, key.ApplicationID, repository.ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("read child epoch status: %w", err)
	}
	if terminal {
		return repository.ErrChildEpochTerminal
	}
	return nil
}

func childKeyArgs(key repository.ChildOpeningKey) []any {
	return []any{key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String()}
}

// Scalar statements in the short phase must also fit on a cold connection.
// Exec mode avoids the extra prepare trip. Bulk statements keep their
// existing codecs for the chunk payload.
func childScalarArgs(key repository.ChildOpeningKey, extra ...any) []any {
	args := append([]any{pgx.QueryExecModeExec}, childKeyArgs(key)...)
	return append(args, extra...)
}

func (r *PostgresRepository) GetChildOpening(ctx context.Context, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	return getChildOpening(ctx, r.db, key)
}

func getChildOpening(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	var opening repository.ChildOpening
	err := db.QueryRow(ctx, `
        SELECT root,left_node,right_node,initial_hash,final_state_hash,server_sha256,pristine_hash,library_version,attempt,proof_session
        FROM prt_child_opening
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256`, childScalarArgs(key)...).
		Scan(&opening.Root, &opening.Left, &opening.Right, &opening.InitialHash, &opening.FinalStateHash,
			&opening.Runtime.ServerSHA256, &opening.Runtime.PristineHash, &opening.Runtime.LibraryVersion,
			&opening.Attempt, &opening.ProofSession)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read child opening at cycle %s: %w", key.BaseCycle.ToBig(), err)
	}
	return &opening, nil
}

func getChildChunks(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32) ([]repository.ChildPeriodChunk, error) {
	rows, err := tx.Query(ctx, `
        SELECT chunk_index,periods,span_root,end_state_hash,session FROM prt_child_period_chunk
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256 AND attempt=$4
        ORDER BY chunk_index`, append(childKeyArgs(key), attempt)...)
	if err != nil {
		return nil, fmt.Errorf("read child period chunks: %w", err)
	}
	chunks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (repository.ChildPeriodChunk, error) {
		var chunk repository.ChildPeriodChunk
		var session pgtype.UUID
		err := row.Scan(&chunk.Index, &chunk.Periods, &chunk.SpanRoot, &chunk.EndStateHash, &session)
		chunk.Session = session.Bytes
		return chunk, err
	})
	if err != nil {
		return nil, fmt.Errorf("scan child period chunks: %w", err)
	}
	return chunks, nil
}

func (r *PostgresRepository) GetChildCollection(
	ctx context.Context, key repository.ChildOpeningKey,
) (*repository.ChildCollection, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := beginReadTx(ctx, r.db)
	if err != nil {
		return nil, fmt.Errorf("begin child collection read: %w", err)
	}
	defer rollbackDeliveryTx(tx)

	if err := requireLiveChildEpoch(ctx, tx, key, false); err != nil {
		return nil, err
	}
	opening, err := getChildOpening(ctx, tx, key)
	if err != nil || opening == nil {
		return nil, err
	}
	chunks, err := getChildChunks(ctx, tx, key, opening.Attempt)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finish child collection read: %w", err)
	}
	return &repository.ChildCollection{Opening: *opening, Chunks: chunks}, nil
}

const childIdleTimeout = 5 * time.Second

// Use one deadline from connection acquisition through commit. A running
// collector supplies a shorter parent deadline than a job with no machine.
type childTx struct {
	pgx.Tx
	ctx    context.Context
	cancel context.CancelFunc
}

func (r *PostgresRepository) beginChildTx(parent context.Context, options pgx.TxOptions) (*childTx, error) {
	ctx, cancel := beginDatabaseOperation(parent)
	tx, err := r.db.BeginTx(ctx, options)
	if err != nil {
		cancel()
		return nil, err
	}
	child := &childTx{Tx: tx, ctx: ctx, cancel: cancel}
	const connectionSettings = `
        SELECT set_config('lock_timeout', '2s', true),
               set_config('synchronous_commit', 'on', true),
               set_config('idle_in_transaction_session_timeout', $1, true),
               set_config('tcp_keepalives_idle', '15', true),
               set_config('tcp_keepalives_interval', '5', true),
               set_config('tcp_keepalives_count', '3', true)`
	idleMillis := strconv.FormatInt(childIdleTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, connectionSettings, pgx.QueryExecModeExec, idleMillis); err != nil {
		child.rollback()
		return nil, fmt.Errorf("set child computation session limits: %w", err)
	}
	return child, nil
}

func (r *PostgresRepository) beginChildWrite(ctx context.Context, key repository.ChildOpeningKey) (*childTx, error) {
	tx, err := r.beginChildTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin child computation write: %w", err)
	}
	// Keep the epoch lock through commit, including on retries. Do not take
	// an application lock here because epoch writers lock application first.
	if err := requireLiveChildEpoch(tx.ctx, tx, key, true); err != nil {
		tx.rollback()
		return nil, err
	}
	return tx, nil
}

func (r *PostgresRepository) beginChildRead(ctx context.Context) (*childTx, error) {
	return r.beginChildTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
}

// PostgreSQL waits for a complete protocol message before stopping the idle
// timer. After a large result, it starts the timer when the socket buffers
// accept the last bytes, while the client can still have megabytes to read.
// Allow a slow transfer in either direction without extending the client's
// original deadline.
func (w *childTx) extendIdleLimit() error {
	deadline, _ := w.ctx.Deadline()
	idle := time.Until(deadline)
	if idle <= childIdleTimeout {
		return nil
	}
	const setIdle = `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`
	if _, err := w.Exec(w.ctx, setIdle, pgx.QueryExecModeExec, strconv.FormatInt(idle.Milliseconds(), 10)); err != nil {
		return fmt.Errorf("set child computation transfer limit: %w", err)
	}
	return nil
}

func (w *childTx) rollback() {
	// pgx discards a connection when rollback cannot finish. Keep the same
	// deadline on rollback so a failed phase cannot block the caller again.
	_ = w.Rollback(w.ctx)
	w.cancel()
}

func classifyChildDatabaseError(parent context.Context, err *error) {
	if *err == nil {
		return
	}
	classifyLockTimeout(err)
	// Classify the original result before consulting the caller's context.
	// A transaction can confirm a conflict just before the deadline expires.
	if !childDatabaseUnavailable(*err) {
		return
	}
	// pgx can return a socket timeout for a canceled write. Preserve both
	// the parent cancellation and the database error for the caller.
	if cause := parent.Err(); cause != nil && !errors.Is(*err, cause) {
		*err = fmt.Errorf("%w: %w", cause, *err)
	}
	if !errors.Is(*err, context.Canceled) {
		*err = fmt.Errorf("%w: %w", repository.ErrChildDatabaseUnavailable, *err)
	}
}

func childDatabaseUnavailable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// A protocol violation indicates a faulty client, proxy or server.
		// Connection, resource and shutdown errors can clear on retry.
		switch pgErr.Code {
		case "08P01":
			return false
		case "25006", "25P03", "25P04", "40001", "40P01", sqlStateLockNotAvailable, "57014", "57P01", "57P02", "57P03", "57P05":
			return true
		default:
			return strings.HasPrefix(pgErr.Code, "08") || strings.HasPrefix(pgErr.Code, "53")
		}
	}
	// ConnectError covers losing access to the requested server role during
	// failover. Without a SQLSTATE it also covers configuration failures such
	// as a bad certificate, which the caller retries until configuration changes.
	var connect *pgconn.ConnectError
	var network net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pgconn.ErrConnClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &connect) || errors.As(err, &network)
}

func commitChildWrite(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		var server *pgconn.PgError
		if !errors.As(err, &server) && (childDatabaseUnavailable(err) || errors.Is(err, context.Canceled)) {
			return fmt.Errorf("%w: %w", repository.ErrChildCommitUncertain, err)
		}
		return fmt.Errorf("commit child computation: %w", err)
	}
	return nil
}

// Expand runs on the server so a repeated tail crosses the wire once. The
// statement compares exact bytes and both hashes before inserting any suffix.
// The attempt lock and dense-prefix check make every overlap index present.
// A nil session preserves each chunk's session in a continuous collection.
func writeChildChunkRange(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, count int64,
	chunks []repository.ChildPeriodChunk, session uuid.UUID,
) (*int32, []repository.ChildChunkReceipt, error) {
	var first, last []int32
	var periods, spans, ends [][]byte
	var sessions []string
	var previous repository.ChildPeriodChunk
	expected := make(map[int32]repository.ChildChunkReceipt)
	for index, chunk := range chunks {
		if session != uuid.Nil {
			chunk.Session = session
		}
		if int64(chunk.Index) >= count {
			expected[chunk.Index] = repository.ChildChunkReceipt{
				Index: chunk.Index, Session: chunk.Session, Digest: repository.ChildChunkDigest(chunk),
			}
		}
		if index > 0 && chunk.Index == previous.Index+1 && chunk.Session == previous.Session && chunk.SpanRoot == previous.SpanRoot &&
			chunk.EndStateHash == previous.EndStateHash && bytes.Equal(chunk.Periods, previous.Periods) {
			last[len(last)-1] = chunk.Index
		} else {
			first = append(first, chunk.Index)
			last = append(last, chunk.Index)
			periods = append(periods, chunk.Periods)
			spans = append(spans, chunk.SpanRoot[:])
			ends = append(ends, chunk.EndStateHash[:])
			sessions = append(sessions, chunk.Session.String())
		}
		previous = chunk
	}
	const write = `
        WITH runs AS MATERIALIZED (
            SELECT * FROM unnest($5::int4[],$6::int4[],$7::bytea[],$8::bytea[],$9::bytea[],$10::text[])
                AS run(first_index,last_index,periods,span_root,end_state_hash,session)
        ), conflicts AS (
            SELECT min(c.chunk_index) AS chunk_index
            FROM runs AS r
            JOIN prt_child_period_chunk AS c ON c.chunk_index BETWEEN r.first_index AND r.last_index
            WHERE c.application_id=$1 AND c.epoch_index=$2::text::uint64 AND c.base_cycle=$3::text::uint256 AND c.attempt=$4
              AND c.chunk_index < $11::int4
              AND (c.periods,c.span_root,c.end_state_hash) IS DISTINCT FROM (r.periods,r.span_root,r.end_state_hash)
        ), inserted AS (
            INSERT INTO prt_child_period_chunk
                (application_id,epoch_index,base_cycle,attempt,chunk_index,periods,span_root,end_state_hash,session)
            SELECT $1,$2::text::uint64,$3::text::uint256,$4,idx,r.periods,r.span_root,r.end_state_hash,r.session::uuid
            FROM runs AS r CROSS JOIN LATERAL generate_series(GREATEST(r.first_index,$11::int4),r.last_index) AS idx
            WHERE (SELECT chunk_index FROM conflicts) IS NULL
            ORDER BY idx
            RETURNING application_id,epoch_index::text AS epoch_index,base_cycle::text AS base_cycle,attempt,chunk_index,session,
                pg_catalog.sha256(periods || span_root::bytea || end_state_hash::bytea || pg_catalog.uuid_send(session)) AS digest
        )
        SELECT c.chunk_index,i.application_id,i.epoch_index,i.base_cycle,i.attempt,i.chunk_index,i.session,i.digest
        FROM conflicts c LEFT JOIN inserted i ON true ORDER BY i.chunk_index`
	args := append(childKeyArgs(key), attempt, first, last, periods, spans, ends, sessions, count)
	rows, err := tx.Query(ctx, write, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("write child period chunk range: %w", err)
	}
	defer rows.Close()
	var conflict *int32
	var receipts []repository.ChildChunkReceipt
	for rows.Next() {
		var appID *int64
		var epoch, base *string
		var number, index *int32
		var producer pgtype.UUID
		var digest []byte
		if err := rows.Scan(&conflict, &appID, &epoch, &base, &number, &index, &producer, &digest); err != nil {
			return nil, nil, fmt.Errorf("scan child chunk INSERT result: %w", err)
		}
		if index == nil {
			continue
		}
		want, present := expected[*index]
		if !present || appID == nil || epoch == nil || base == nil || number == nil ||
			!sameChildArtifactKey(key, *appID, *epoch, *base) || *number != attempt ||
			!producer.Valid || producer.Bytes != want.Session || !bytes.Equal(digest, want.Digest[:]) {
			return nil, nil, fmt.Errorf("child chunk %d: %w", *index, repository.ErrChildArtifactTransport)
		}
		receipts = append(receipts, want)
		delete(expected, *index)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("finish child chunk INSERT: %w", err)
	}
	if conflict == nil && len(expected) != 0 {
		return nil, nil, fmt.Errorf("child chunk INSERT did not return %d expected rows: %w",
			len(expected), repository.ErrChildArtifactTransport)
	}
	return conflict, receipts, nil
}

func insertChildOpening(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, opening repository.ChildOpening,
) (bool, error) {
	var inserted int
	err := tx.QueryRow(ctx, `
        INSERT INTO prt_child_opening
            (application_id,epoch_index,base_cycle,root,left_node,right_node,initial_hash,final_state_hash,
             server_sha256,pristine_hash,library_version,attempt,proof_session)
        VALUES ($1,$2::text::uint64,$3::text::uint256,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::text::uuid)
        ON CONFLICT DO NOTHING RETURNING 1`, append(childKeyArgs(key), opening.Root[:], opening.Left[:], opening.Right[:],
		opening.InitialHash[:], opening.FinalStateHash[:], hashToBytes(opening.Runtime.ServerSHA256),
		hashToBytes(opening.Runtime.PristineHash), opening.Runtime.LibraryVersion, opening.Attempt, opening.ProofSession.String())...).
		Scan(&inserted)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("insert child opening: %w", err)
	}
	return true, nil
}

func sameStoredChildOpening(a, b repository.ChildOpening) bool {
	// The first accepted attempt and its diagnostic provenance remain intact.
	a.Attempt, b.Attempt = 0, 0
	a.ProofSession, b.ProofSession = uuid.Nil, uuid.Nil
	a.Runtime, b.Runtime = repository.ChildRuntimeEvidence{}, repository.ChildRuntimeEvidence{}
	return a == b
}

// StoreChildCollection preserves the original all-at-once caller while replay
// adopts the incremental contract. A synthetic session belongs to a complete,
// accepted collection only. Such rows are never a resumable prefix.
func (r *PostgresRepository) StoreChildCollection(
	ctx context.Context, key repository.ChildOpeningKey, collection repository.ChildCollection,
) error {
	collection.Opening.Attempt = 0
	if len(collection.Sessions) == 0 {
		id, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("identify child collection session: %w", err)
		}
		collection.Sessions = []repository.ChildSession{{ID: id, Runtime: collection.Opening.Runtime}}
		collection.Chunks = append([]repository.ChildPeriodChunk(nil), collection.Chunks...)
		for index := range collection.Chunks {
			collection.Chunks[index].Session = id
		}
	}
	if collection.ProofSession.ID == uuid.Nil {
		id, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("identify child join proof session: %w", err)
		}
		collection.ProofSession = repository.ChildSession{ID: id, Runtime: collection.Opening.Runtime}
	}
	_, err := r.StoreChildContinuousCollection(ctx, key, collection)
	return err
}

func (r *PostgresRepository) StoreChildContinuousCollection(
	ctx context.Context, key repository.ChildOpeningKey, collection repository.ChildCollection,
) (_ repository.ChildOpening, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	const operation = "store continuous child collection"
	empty := repository.ChildOpening{}
	opening := collection.Opening
	if !opening.Valid() || opening.Attempt != 0 || collection.ProofSession.ID == uuid.Nil {
		return empty, &repository.ChildRequestError{Operation: operation, Reason: "invalid opening, attempt, or proof session"}
	}
	chunks := collection.Chunks
	if len(chunks) == 0 || chunks[0].Index != 0 {
		return empty, &repository.ChildRequestError{Operation: operation, Reason: "collection must start at chunk zero"}
	}
	if issue := childChunkRangeIssue(chunks); issue != "" {
		return empty, &repository.ChildRequestError{Operation: operation, Reason: issue}
	}
	runtimes := make(map[uuid.UUID]repository.ChildRuntimeEvidence, len(collection.Sessions))
	for _, session := range collection.Sessions {
		if _, duplicate := runtimes[session.ID]; duplicate || session.ID == uuid.Nil {
			return empty, &repository.ChildRequestError{Operation: operation, Reason: "invalid or repeated collection session"}
		}
		runtimes[session.ID] = session.Runtime
	}
	for _, chunk := range chunks {
		if _, present := runtimes[chunk.Session]; !present {
			return empty, &repository.ChildRequestError{Operation: operation, Reason: "chunk has no runtime session"}
		}
	}
	opening.Runtime = runtimes[chunks[len(chunks)-1].Session]

	tx, err := r.beginChildWrite(ctx, key)
	if err != nil {
		return empty, err
	}
	defer tx.rollback()
	ctx = tx.ctx
	facts := repository.ChildFacts{InitialHash: opening.InitialHash, FinalStateHash: opening.FinalStateHash}
	number, stored, err := newContinuousChildAttempt(ctx, tx, key, facts)
	if err != nil {
		return empty, err
	}
	if stored != nil {
		if !sameStoredChildOpening(*stored, opening) {
			return empty, repository.ErrChildOpeningConflict
		}
		return *stored, nil
	}
	opening.Attempt, opening.ProofSession = number, collection.ProofSession.ID
	for _, session := range collection.Sessions {
		if err := insertChildSession(ctx, tx, key, number, session); err != nil {
			return empty, err
		}
	}
	if err := insertNewChildSession(ctx, tx, key, number, collection.ProofSession); err != nil {
		return empty, err
	}
	inserted, err := insertChildOpening(ctx, tx, key, opening)
	if err != nil {
		return empty, err
	}
	if !inserted {
		// Roll back our new attempt and sessions even when a competing writer
		// installed an opening with the same result.
		stored, err := getChildOpening(ctx, tx, key)
		if err != nil {
			return empty, err
		}
		if stored == nil || !sameStoredChildOpening(*stored, opening) {
			return empty, repository.ErrChildOpeningConflict
		}
		return *stored, nil
	}
	if err := tx.extendIdleLimit(); err != nil {
		return empty, err
	}
	if _, _, err := writeChildChunkRange(ctx, tx, key, number, 0, chunks, uuid.Nil); err != nil {
		return empty, err
	}
	if err := insertChildJoinProof(ctx, tx, key, collection.JoinProof); err != nil {
		return empty, err
	}
	if err := commitChildWrite(ctx, tx); err != nil {
		return empty, err
	}
	return opening, nil
}

func newContinuousChildAttempt(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, facts repository.ChildFacts,
) (int32, *repository.ChildOpening, error) {
	var conflicted int32
	for {
		opening, err := getChildOpening(ctx, tx, key)
		if err != nil {
			return 0, nil, err
		}
		if opening != nil {
			err := lockChildOpeningAttempt(ctx, tx, key, opening.Attempt)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return 0, nil, err
			}
			if matchErr := requireSameChildPublication(ctx, tx, key, *opening); matchErr != nil {
				return 0, nil, matchErr
			}
			if err != nil {
				return 0, nil, missingPublishedChildAttempt(key, opening.Attempt)
			}
			return 0, opening, nil
		}
		attempt, tried, err := insertChildAttempt(ctx, tx, key, facts, "CONTINUOUS")
		if err != nil || attempt != 0 {
			return attempt, nil, err
		}
		// A collision on the attempt number with other facts permits a retry.
		// A row for these same facts without its opening is invalid.
		var orphan bool
		if err := tx.QueryRow(ctx, continuousChildOrphanSQL,
			childScalarArgs(key, facts.InitialHash[:], facts.FinalStateHash[:])...).Scan(&orphan); err != nil {
			return 0, nil, fmt.Errorf("reconcile continuous child attempt: %w", err)
		}
		if orphan {
			return 0, nil, fmt.Errorf("continuous attempt exists without its opening: %w", repository.ErrChildAttemptOutdated)
		}
		if err := repeatedChildAttemptConflict(key, tried, &conflicted); err != nil {
			return 0, nil, err
		}
	}
}

// Check the identity from the heap as in childAttemptLookupSQL. A damaged
// index entry can point to a reused slot that holds an unrelated row.
const continuousChildOrphanSQL = `
        SELECT EXISTS (
            SELECT 1 FROM prt_child_attempt a
            WHERE a.application_id=$1 AND a.epoch_index=$2::text::uint64 AND a.base_cycle=$3::text::uint256
              AND a.initial_hash=$4 AND a.final_state_hash=$5 AND a.mode='CONTINUOUS'
              AND (a.application_id,a.epoch_index,a.base_cycle,a.initial_hash,a.final_state_hash,a.mode)
                  IS NOT DISTINCT FROM ($1,$2::text::uint64,$3::text::uint256,$4,$5,'CONTINUOUS'::"PRTChildAttemptMode")
              AND NOT EXISTS (SELECT 1 FROM prt_child_opening o
                              WHERE (o.application_id,o.epoch_index,o.base_cycle,o.attempt)=
                                    (a.application_id,a.epoch_index,a.base_cycle,a.attempt)))`

// Preserve the explicit heap Filter in addition to the index condition.
// The index can still refer to a different tuple in a reused heap slot.
const lockChildOpeningAttemptSQL = `
        SELECT a.application_id,a.epoch_index::text,a.base_cycle::text,a.attempt
        FROM prt_child_attempt a
        WHERE (a.application_id,a.epoch_index,a.base_cycle,a.attempt) = ($1,$2::text::uint64,$3::text::uint256,$4)
          AND (a.application_id,a.epoch_index,a.base_cycle,a.attempt)
              IS NOT DISTINCT FROM ($1,$2::text::uint64,$3::text::uint256,$4)
        FOR UPDATE OF a`

func lockChildOpeningAttempt(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32) error {
	var appID int64
	var epoch, base string
	var number int32
	err := tx.QueryRow(ctx, lockChildOpeningAttemptSQL, childScalarArgs(key, attempt)...).Scan(&appID, &epoch, &base, &number)
	if err != nil {
		return fmt.Errorf("lock attempt of existing child opening: %w", err)
	}
	if !sameChildArtifactKey(key, appID, epoch, base) || number != attempt {
		return fmt.Errorf("lock attempt of existing child opening: %w", pgx.ErrNoRows)
	}
	return nil
}

const sweepChildPeriodChunkLimit = 128

const sweepChildPeriodChunksSQL = `
        WITH eligible AS MATERIALIZED (
            SELECT c.application_id,c.epoch_index,c.base_cycle,c.attempt,c.chunk_index
            FROM prt_child_period_chunk c
            JOIN epoch e ON e.application_id=c.application_id AND e.index=c.epoch_index
            JOIN application a ON a.id=e.application_id AND a.enabled
            WHERE e.status = ANY($1::text[]::"EpochStatus"[])
            ORDER BY c.application_id,c.epoch_index,c.base_cycle,c.attempt,c.chunk_index
            LIMIT $2
        ), removed AS (
            DELETE FROM prt_child_period_chunk c USING eligible e
            WHERE (c.application_id,c.epoch_index,c.base_cycle,c.attempt,c.chunk_index)=
                  (e.application_id,e.epoch_index,e.base_cycle,e.attempt,e.chunk_index)
            RETURNING c.application_id
        )
        SELECT application_id,count(*) FROM removed GROUP BY application_id`

const sweepOpenedChildPeriodsSQL = `
        WITH eligible AS MATERIALIZED (
            SELECT p.application_id,p.epoch_index,p.base_cycle,p.period_index
            FROM prt_opened_child_period p
            JOIN epoch e ON e.application_id=p.application_id AND e.index=p.epoch_index
            JOIN application a ON a.id=e.application_id AND a.enabled
            WHERE e.status = ANY($1::text[]::"EpochStatus"[])
            ORDER BY p.application_id,p.epoch_index,p.base_cycle,p.period_index
            LIMIT $2
        ), removed AS (
            DELETE FROM prt_opened_child_period p USING eligible e
            WHERE (p.application_id,p.epoch_index,p.base_cycle,p.period_index)=
                  (e.application_id,e.epoch_index,e.base_cycle,e.period_index)
            RETURNING p.application_id
        )
        SELECT application_id,count(*) FROM removed GROUP BY application_id`

const sweepChildJoinProofsSQL = `
        WITH eligible AS MATERIALIZED (
            SELECT p.application_id,p.epoch_index,p.base_cycle
            FROM prt_child_join_proof p
            JOIN epoch e ON e.application_id=p.application_id AND e.index=p.epoch_index
            JOIN application a ON a.id=e.application_id AND a.enabled
            WHERE e.status = ANY($1::text[]::"EpochStatus"[])
            ORDER BY p.application_id,p.epoch_index,p.base_cycle
            LIMIT $2
        ), removed AS (
            DELETE FROM prt_child_join_proof p USING eligible e
            WHERE (p.application_id,p.epoch_index,p.base_cycle)=
                  (e.application_id,e.epoch_index,e.base_cycle)
            RETURNING p.application_id
        )
        SELECT application_id,count(*) FROM removed GROUP BY application_id`

func (r *PostgresRepository) SweepChildPeriodChunks(ctx context.Context) (map[int64]int64, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	removed, err := r.sweepChildArtifactBatch(ctx, sweepChildPeriodChunksSQL, "child period chunks")
	if err != nil {
		return nil, err
	}
	for _, artifact := range []struct{ query, name string }{
		{sweepRootSamplesSQL, "root entry samples"},
		{sweepOpenedChildPeriodsSQL, "opened child periods"},
		{sweepChildJoinProofsSQL, "child join proofs"},
	} {
		counts, err := r.sweepChildArtifactBatch(ctx, artifact.query, artifact.name)
		if err != nil {
			return removed, err
		}
		for appID, count := range counts {
			removed[appID] += count
		}
	}
	return removed, nil
}

func (r *PostgresRepository) sweepChildArtifactBatch(ctx context.Context, query, artifact string) (map[int64]int64, error) {
	// One statement commits one bounded batch against its own enabled snapshot.
	rows, err := r.db.Query(ctx, query, terminalChildEpochStatuses, sweepChildPeriodChunkLimit)
	if err != nil {
		return nil, fmt.Errorf("delete terminal %s: %w", artifact, err)
	}
	removed := make(map[int64]int64)
	var applicationID, count int64
	_, err = pgx.ForEachRow(rows, []any{&applicationID, &count}, func() error {
		removed[applicationID] = count
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("delete terminal %s: %w", artifact, err)
	}
	return removed, nil
}
