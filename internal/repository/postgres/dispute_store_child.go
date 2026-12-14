// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var _ repository.ChildArtifactRepository = (*PostgresRepository)(nil)

// Fetch the maximum ordinal from the heap. An index-only scan can see a
// lost tuple on a page that the visibility map still marks all-visible.
const childAttemptGuard = `
        WITH next AS MATERIALIZED (
            SELECT COALESCE(max(a.attempt) FILTER (WHERE a.xmin IS NOT NULL
                AND (a.application_id,a.epoch_index,a.base_cycle) = ($1,$2::text::uint64,$3::text::uint256)), 0) + 1 AS n
            FROM prt_child_attempt AS a
            WHERE (a.application_id,a.epoch_index,a.base_cycle) = ($1,$2::text::uint64,$3::text::uint256)
        ), orphans AS MATERIALIZED (
            SELECT c.attempt FROM prt_child_period_chunk c, next
            WHERE (c.application_id,c.epoch_index,c.base_cycle) = ($1,$2::text::uint64,$3::text::uint256) AND c.attempt >= n
            UNION
            SELECT s.attempt FROM prt_child_session s, next
            WHERE (s.application_id,s.epoch_index,s.base_cycle) = ($1,$2::text::uint64,$3::text::uint256) AND s.attempt >= n
        )`

func (r *PostgresRepository) CheckChildAttemptCreation(ctx context.Context, key repository.ChildOpeningKey) (err error) {
	defer classifyChildDatabaseError(ctx, &err)
	tx, err := r.beginChildRead(ctx)
	if err != nil {
		return err
	}
	defer tx.rollback()
	if err := requireLiveChildEpoch(tx.ctx, tx, key, false); err != nil {
		return err
	}
	var lost []int32
	if err := tx.QueryRow(tx.ctx, childAttemptGuard+`SELECT array_agg(attempt ORDER BY attempt) FROM orphans`,
		childScalarArgs(key)...).Scan(&lost); err != nil {
		return fmt.Errorf("check metadata before child attempt creation: %w", err)
	}
	if len(lost) != 0 {
		return &repository.ChildAttemptMetadataMissingError{Key: key, Attempts: lost}
	}
	return tx.Commit(tx.ctx)
}

// Keep xmin and the full identity in FILTER. PostgreSQL can simplify away
// the xmin test in WHERE. An index entry can also point to a reused heap slot.
const countChildAttemptHeap = `
        SELECT count(*) FILTER (WHERE a.xmin IS NOT NULL
            AND (a.application_id,a.epoch_index,a.base_cycle,a.attempt) = ($1,$2::text::uint64,$3::text::uint256,$4))
        FROM prt_child_attempt a
        WHERE (a.application_id,a.epoch_index,a.base_cycle,a.attempt) = ($1,$2::text::uint64,$3::text::uint256,$4)`

func (r *PostgresRepository) CheckPublishedChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening,
) (err error) {
	defer classifyChildDatabaseError(ctx, &err)
	tx, err := r.beginChildRead(ctx)
	if err != nil {
		return err
	}
	defer tx.rollback()
	if err := requireLiveChildEpoch(tx.ctx, tx, key, false); err != nil {
		return err
	}
	if err := requireSameChildPublication(tx.ctx, tx, key, opening); err != nil {
		return err
	}
	var count int64
	if err := tx.QueryRow(tx.ctx, countChildAttemptHeap, childScalarArgs(key, opening.Attempt)...).Scan(&count); err != nil {
		return fmt.Errorf("check published child attempt metadata: %w", err)
	}
	if count != 1 {
		return missingPublishedChildAttempt(key, opening.Attempt)
	}
	return tx.Commit(tx.ctx)
}

func missingPublishedChildAttempt(key repository.ChildOpeningKey, attempt int32) error {
	return &repository.ChildAttemptMetadataMissingError{Key: key, Attempts: []int32{attempt}}
}

func requireSameChildPublication(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, expected repository.ChildOpening) error {
	stored, err := getChildOpening(ctx, tx, key)
	if err != nil {
		return err
	}
	if stored == nil {
		return fmt.Errorf("published child opening is absent: %w", repository.ErrNotFound)
	}
	if stored.Attempt != expected.Attempt || stored.ProofSession != expected.ProofSession ||
		!stored.Valid() || !sameStoredChildOpening(*stored, expected) {
		return fmt.Errorf("published child opening changed: %w", repository.ErrChildOpeningConflict)
	}
	return nil
}

// This projection is also used by the guarded collection commands in the
// operator runbook. The two local settings fix its JSONB representation.
// Only the attempt branch checks the key in the stored row, as the other
// reads of prt_child_attempt do: a damaged index entry can point to a
// reused slot that holds an unrelated row.
const publishedChildCollectionDigest = `
        WITH k AS (
          SELECT $1::int4 AS application_id, $2::text::public.uint64 AS epoch_index,
                 $3::text::public.uint256 AS base_cycle, $4::int4 AS attempt
        ), dispute_collection_now AS (
          SELECT 1 AS kind_order, 0 AS chunk_order, NULL::uuid AS session_order, 'attempt'::text AS kind, pg_catalog.to_jsonb(a) AS data
          FROM public.prt_child_attempt a JOIN k USING (application_id,epoch_index,base_cycle,attempt)
          WHERE (a.application_id,a.epoch_index,a.base_cycle,a.attempt)
                IS NOT DISTINCT FROM ($1::int4,$2::text::public.uint64,$3::text::public.uint256,$4::int4)
          UNION ALL
          SELECT 2, 0, NULL::uuid, 'opening', pg_catalog.to_jsonb(o)
          FROM public.prt_child_opening o JOIN k USING (application_id,epoch_index,base_cycle,attempt)
          UNION ALL
          SELECT 3, 0, NULL::uuid, 'proof', pg_catalog.to_jsonb(p)
          FROM public.prt_child_join_proof p JOIN k USING (application_id,epoch_index,base_cycle)
          UNION ALL
          SELECT 4, c.chunk_index, NULL::uuid, 'chunk', pg_catalog.to_jsonb(c)
          FROM public.prt_child_period_chunk c JOIN k USING (application_id,epoch_index,base_cycle,attempt)
          UNION ALL
          SELECT 5, 0, s.session, 'session', pg_catalog.to_jsonb(s)
          FROM public.prt_child_session s JOIN k USING (application_id,epoch_index,base_cycle,attempt)
        )
        SELECT pg_catalog.sha256(pg_catalog.string_agg(
            pg_catalog.sha256(pg_catalog.convert_to(pg_catalog.jsonb_build_array(kind,data)::text,'UTF8')),
            ''::bytea ORDER BY kind_order,chunk_order,session_order))
        FROM dispute_collection_now`

func (r *PostgresRepository) GetPublishedChild(
	ctx context.Context, key repository.ChildOpeningKey, query repository.PublishedChildQuery,
) (_ *repository.PublishedChildSnapshot, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	parent := ctx
	defer func() {
		var isolated *repository.ChildChunkReadError
		if !errors.As(err, &isolated) {
			err = identifyDisputeRelation(parent, r.db, err)
		}
	}()
	tx, err := r.beginChildRead(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin published child read: %w", err)
	}
	defer tx.rollback()
	ctx = tx.ctx
	if err := requireLiveChildEpoch(ctx, tx, key, false); err != nil {
		return nil, err
	}
	opening, err := getChildOpening(ctx, tx, key)
	if err != nil || opening == nil {
		return nil, err
	}
	snapshot := &repository.PublishedChildSnapshot{Opening: *opening}
	if err := tx.extendIdleLimit(); err != nil {
		return nil, err
	}
	snapshot.Chunks, err = getChildChunks(ctx, tx, key, opening.Attempt)
	if err != nil {
		var server *pgconn.PgError
		if !errors.As(err, &server) || !isDisputeRelationReadError(server.Code) {
			return nil, err
		}
		tx.rollback()
		cause := identifyDisputeRelation(parent, r.db, err)
		return nil, r.diagnosePublishedChildChunkRead(parent, key, *opening, cause)
	}
	if query.JoinProof {
		const proof = `
			SELECT payload,CASE WHEN $4 THEN pg_catalog.sha256(payload) ELSE NULL END
			FROM prt_child_join_proof
			WHERE (application_id,epoch_index,base_cycle) = ($1,$2::text::uint64,$3::text::uint256)`
		err := tx.QueryRow(ctx, proof, append(childKeyArgs(key), query.JoinProofDigest)...).
			Scan(&snapshot.JoinProof, &snapshot.JoinProofDigest)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("read child join proof: %w", err)
		}
	}
	if query.Sessions {
		const sessions = `
            SELECT array_agg(session ORDER BY session) FROM prt_child_session
            WHERE (application_id,epoch_index,base_cycle,attempt) = ($1,$2::text::uint64,$3::text::uint256,$4)`
		var sessionIDs []pgtype.UUID
		if err := tx.QueryRow(ctx, sessions, append(childKeyArgs(key), opening.Attempt)...).Scan(&sessionIDs); err != nil {
			return nil, fmt.Errorf("read published child sessions: %w", err)
		}
		snapshot.Sessions = make([]uuid.UUID, 0, len(sessionIDs))
		for _, id := range sessionIDs {
			snapshot.Sessions = append(snapshot.Sessions, id.Bytes)
		}
	}
	if query.Inspect != nil {
		err := query.Inspect(snapshot, func(index uint64) ([]byte, error) {
			return getChildPeriodPayload(ctx, tx, key, index)
		})
		if err != nil {
			return nil, err
		}
	}
	if query.ChunkDigests != nil {
		if indices := query.ChunkDigests(); len(indices) != 0 {
			snapshot.ChunkDigests, snapshot.ChunkDigestError = readPublishedChildChunkDigests(ctx, tx, key, opening.Attempt, indices)
			if snapshot.ChunkDigestError != nil {
				tx.rollback()
				snapshot.ChunkDigestError = identifyDisputeRelation(parent, r.db, snapshot.ChunkDigestError)
				return snapshot, nil
			}
		}
	}
	if query.PeriodDigest != nil {
		if index := query.PeriodDigest(); index != nil {
			const digest = `
                SELECT pg_catalog.sha256(payload) FROM prt_opened_child_period
                WHERE (application_id,epoch_index,base_cycle,period_index) = ($1,$2::text::uint64,$3::text::uint256,$4::text::uint64)`
			err := tx.QueryRow(ctx, digest, append(childKeyArgs(key), unsignedText(*index))...).Scan(&snapshot.PeriodDigest)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				tx.rollback()
				snapshot.PeriodDigestError = identifyDisputeRelation(parent, r.db, fmt.Errorf("read opened child period digest: %w", err))
				return snapshot, nil
			}
		}
	}
	if query.NeedCollectionDigest != nil && query.NeedCollectionDigest(snapshot) {
		snapshot.CollectionDigest, snapshot.CollectionDigestError = readPublishedChildCollectionDigest(ctx, tx, key, opening.Attempt)
		if snapshot.CollectionDigestError != nil {
			return snapshot, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finish published child read: %w", err)
	}
	return snapshot, nil
}

func readPublishedChildChunkDigests(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, indices []int32,
) (map[int32][sha256.Size]byte, error) {
	const query = `
        SELECT chunk_index,pg_catalog.sha256(periods || span_root::bytea || end_state_hash::bytea || pg_catalog.uuid_send(session))
        FROM prt_child_period_chunk
        WHERE (application_id,epoch_index,base_cycle,attempt) = ($1,$2::text::uint64,$3::text::uint256,$4)
          AND chunk_index = ANY($5::int4[])`
	rows, err := tx.Query(ctx, query, append(childKeyArgs(key), attempt, indices)...)
	if err != nil {
		return nil, fmt.Errorf("read child chunk digests: %w", err)
	}
	defer rows.Close()
	digests := make(map[int32][sha256.Size]byte, len(indices))
	for rows.Next() {
		var index int32
		var digest []byte
		if err := rows.Scan(&index, &digest); err != nil {
			return nil, fmt.Errorf("scan child chunk digest: %w", err)
		}
		if len(digest) != sha256.Size {
			return nil, fmt.Errorf("invalid child chunk digest length %d", len(digest))
		}
		digests[index] = [sha256.Size]byte(digest)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish child chunk digest read: %w", err)
	}
	return digests, nil
}

func readPublishedChildCollectionDigest(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32,
) ([sha256.Size]byte, error) {
	const settings = `SELECT set_config('bytea_output','hex',true), set_config('TimeZone','UTC',true)`
	if _, err := tx.Exec(ctx, settings, pgx.QueryExecModeExec); err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("set collection digest representation: %w", err)
	}
	var digest []byte
	if err := tx.QueryRow(ctx, publishedChildCollectionDigest, childScalarArgs(key, attempt)...).Scan(&digest); err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("read published child collection digest: %w", err)
	}
	if len(digest) != sha256.Size {
		return [sha256.Size]byte{}, fmt.Errorf("invalid published child collection digest length %d", len(digest))
	}
	return [sha256.Size]byte(digest), nil
}

func getChildPeriodPayload(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, period uint64) ([]byte, error) {
	const query = `
        SELECT payload FROM prt_opened_child_period
        WHERE (application_id,epoch_index,base_cycle,period_index) = ($1,$2::text::uint64,$3::text::uint256,$4::text::uint64)`
	var payload []byte
	err := tx.QueryRow(ctx, query, append(childKeyArgs(key), unsignedText(period))...).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read opened child period: %w", err)
	}
	return payload, nil
}

func insertChildJoinProof(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, proof repository.ChildJoinProof) error {
	payload := make([]byte, 0, common.HashLength*len(proof))
	for _, sibling := range proof {
		payload = append(payload, sibling[:]...)
	}
	want := sha256.Sum256(payload)
	const write = `
        INSERT INTO prt_child_join_proof (application_id,epoch_index,base_cycle,payload)
        VALUES ($1,$2::text::uint64,$3::text::uint256,$4)
        RETURNING application_id,epoch_index::text,base_cycle::text,pg_catalog.sha256(payload)`
	var appID int64
	var epoch, base string
	var digest []byte
	if err := tx.QueryRow(ctx, write, childScalarArgs(key, payload)...).Scan(&appID, &epoch, &base, &digest); err != nil {
		return fmt.Errorf("insert child join proof: %w", err)
	}
	if !sameChildArtifactKey(key, appID, epoch, base) || !bytes.Equal(digest, want[:]) {
		return fmt.Errorf("insert child join proof: %w", repository.ErrChildArtifactTransport)
	}
	return nil
}

func sameChildArtifactKey(key repository.ChildOpeningKey, appID int64, epoch, base string) bool {
	return appID == key.ApplicationID && epoch == unsignedText(key.EpochIndex) && base == key.BaseCycle.ToBig().String()
}

const storeOpenedPeriodSQL = `
        WITH gate AS MATERIALIZED (
            SELECT e.status = ANY($4::text[]::"EpochStatus"[]) AS terminal
            FROM epoch e WHERE e.application_id=$1 AND e.index=$2::text::uint64
            FOR SHARE OF e
        ), publication AS MATERIALIZED (
            SELECT (o.attempt,o.proof_session,o.root,o.left_node,o.right_node,o.initial_hash,o.final_state_hash)
                   = ($5,$6::text::uuid,$7,$8,$9,$10,$11) AS matches
            FROM prt_child_opening o, gate
            WHERE NOT gate.terminal
              AND (o.application_id,o.epoch_index,o.base_cycle) = ($1,$2::text::uint64,$3::text::uint256)
        ), parent AS MATERIALIZED (
            SELECT count(*) FILTER (WHERE a.xmin IS NOT NULL
                AND (a.application_id,a.epoch_index,a.base_cycle,a.attempt) = ($1,$2::text::uint64,$3::text::uint256,$5)) AS n
            FROM prt_child_attempt a
            WHERE (a.application_id,a.epoch_index,a.base_cycle,a.attempt) = ($1,$2::text::uint64,$3::text::uint256,$5)
              AND (SELECT matches FROM publication)
        ), inserted AS (
            INSERT INTO prt_opened_child_period (application_id,epoch_index,base_cycle,period_index,payload)
            SELECT $1,$2::text::uint64,$3::text::uint256,$12::text::uint64,$13 FROM parent WHERE n=1
            RETURNING application_id,epoch_index::text AS epoch_index,base_cycle::text AS base_cycle,
                      period_index::text AS period_index,pg_catalog.sha256(payload) AS digest
        )
        SELECT (SELECT terminal FROM gate), (SELECT matches FROM publication), (SELECT n FROM parent),
               i.application_id,i.epoch_index,i.base_cycle,i.period_index,i.digest
        FROM (SELECT 1) AS result LEFT JOIN inserted i ON true`

func (r *PostgresRepository) StoreOpenedChildPeriod(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, index uint64, payload []byte,
) (_ repository.ChildPeriodReceipt, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	var empty repository.ChildPeriodReceipt
	const periodHeaderSize, maxPeriodPayload = 16, 32 * 1024 * 1024
	if !opening.Valid() || opening.Attempt <= 0 || opening.ProofSession == uuid.Nil ||
		len(payload) < periodHeaderSize || len(payload) > maxPeriodPayload+periodHeaderSize {
		return empty, &repository.ChildRequestError{Operation: "put opened child period", Reason: "invalid publication or payload size"}
	}
	want := sha256.Sum256(payload)
	tx, err := r.beginChildTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return empty, fmt.Errorf("begin opened child period write: %w", err)
	}
	defer tx.rollback()
	// Apply the transfer allowance before Bind. PostgreSQL receives the
	// entire payload before the statement takes a SHARE lock on the epoch.
	if err := tx.extendIdleLimit(); err != nil {
		return empty, err
	}
	ctx = tx.ctx
	var terminal *bool
	var sameOpening *bool
	var parentCount int64
	var appID *int64
	var epoch, base, period *string
	var digest []byte
	err = tx.QueryRow(ctx, storeOpenedPeriodSQL, append(childKeyArgs(key), terminalChildEpochStatuses, opening.Attempt,
		opening.ProofSession.String(), opening.Root[:], opening.Left[:], opening.Right[:], opening.InitialHash[:],
		opening.FinalStateHash[:], unsignedText(index), payload)...).Scan(
		&terminal, &sameOpening, &parentCount, &appID, &epoch, &base, &period, &digest)
	if err != nil {
		var conflict *pgconn.PgError
		if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "prt_opened_child_period_pkey" {
			return empty, repository.ErrDisputeArtifactOccupied
		}
		return empty, fmt.Errorf("insert opened child period %d: %w", index, err)
	}
	if terminal == nil {
		return empty, fmt.Errorf("epoch of opened child period %d is absent: %w", index, repository.ErrNotFound)
	}
	if *terminal {
		return empty, repository.ErrChildEpochTerminal
	}
	if sameOpening == nil {
		return empty, fmt.Errorf("publication of opened child period %d is absent: %w", index, repository.ErrNotFound)
	}
	if !*sameOpening {
		return empty, fmt.Errorf("publication of opened child period %d changed: %w", index, repository.ErrChildOpeningConflict)
	}
	if parentCount != 1 {
		return empty, missingPublishedChildAttempt(key, opening.Attempt)
	}
	if appID == nil || epoch == nil || base == nil || period == nil || !sameChildArtifactKey(key, *appID, *epoch, *base) ||
		*period != unsignedText(index) || !bytes.Equal(digest, want[:]) {
		return empty, fmt.Errorf("insert opened child period %d: %w", index, repository.ErrChildArtifactTransport)
	}
	receipt := repository.ChildPeriodReceipt{Index: index, Digest: want}
	return receipt, commitChildWrite(ctx, tx)
}

func (r *PostgresRepository) StorePublishedChildChunks(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening,
	chunks []repository.ChildPeriodChunk, sessions []repository.ChildSession,
) (_ []repository.ChildChunkReceipt, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	const operation = "fill published child chunks"
	if !opening.Valid() || opening.Attempt <= 0 || opening.ProofSession == uuid.Nil {
		return nil, &repository.ChildRequestError{Operation: operation, Reason: "invalid publication"}
	}
	producers := make(map[uuid.UUID]repository.ChildSession, len(sessions))
	for _, session := range sessions {
		if _, duplicate := producers[session.ID]; duplicate || session.ID == uuid.Nil {
			return nil, &repository.ChildRequestError{Operation: operation, Reason: "invalid or repeated producer session"}
		}
		producers[session.ID] = session
	}
	positions := make([]int32, 0, len(chunks))
	var previous int32 = -1
	for _, chunk := range chunks {
		if chunk.Index <= previous {
			return nil, &repository.ChildRequestError{Operation: operation, Reason: "unordered or repeated chunk index"}
		}
		if _, present := producers[chunk.Session]; !present {
			return nil, &repository.ChildRequestError{Operation: operation, Reason: "chunk has no producer session"}
		}
		positions = append(positions, chunk.Index)
		previous = chunk.Index
	}

	tx, err := r.beginChildWrite(ctx, key)
	if err != nil {
		return nil, err
	}
	defer tx.rollback()
	ctx = tx.ctx
	err = lockChildOpeningAttempt(ctx, tx, key, opening.Attempt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// Recheck the opening after the lock wait. Missing metadata matters
	// only if the same publication still refers to this attempt.
	if err := requireSameChildPublication(ctx, tx, key, opening); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, missingPublishedChildAttempt(key, opening.Attempt)
	}
	if err := tx.extendIdleLimit(); err != nil {
		return nil, err
	}
	occupied, err := getChildChunkPositions(ctx, tx, key, opening.Attempt, positions)
	if err != nil {
		return nil, err
	}
	missing := make([]repository.ChildPeriodChunk, 0, len(chunks))
	needed := make(map[uuid.UUID]bool)
	for _, chunk := range chunks {
		if winner, present := occupied[chunk.Index]; present {
			if winner.SpanRoot != chunk.SpanRoot || !bytes.Equal(winner.Periods, chunk.Periods) {
				return nil, fmt.Errorf("published child chunk %d: %w", chunk.Index, repository.ErrChildChunkConflict)
			}
			continue
		}
		missing = append(missing, chunk)
		needed[chunk.Session] = true
	}
	if len(missing) == 0 {
		return nil, nil
	}
	for _, session := range sessions {
		if needed[session.ID] {
			if err := insertNewChildSession(ctx, tx, key, opening.Attempt, session); err != nil {
				return nil, err
			}
		}
	}
	_, receipts, err := writeChildChunkRange(ctx, tx, key, opening.Attempt, 0, missing, uuid.Nil)
	if err != nil {
		return nil, err
	}
	return receipts, commitChildWrite(ctx, tx)
}

func getChildChunkPositions(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, indices []int32,
) (map[int32]repository.ChildPeriodChunk, error) {
	const query = `
        SELECT chunk_index,periods,span_root FROM prt_child_period_chunk
        WHERE (application_id,epoch_index,base_cycle,attempt) = ($1,$2::text::uint64,$3::text::uint256,$4)
          AND chunk_index = ANY($5::int4[])`
	rows, err := tx.Query(ctx, query, append(childKeyArgs(key), attempt, indices)...)
	if err != nil {
		return nil, fmt.Errorf("read occupied child chunk positions: %w", err)
	}
	defer rows.Close()
	chunks := make(map[int32]repository.ChildPeriodChunk)
	for rows.Next() {
		var chunk repository.ChildPeriodChunk
		if err := rows.Scan(&chunk.Index, &chunk.Periods, &chunk.SpanRoot); err != nil {
			return nil, fmt.Errorf("scan occupied child chunk positions: %w", err)
		}
		chunks[chunk.Index] = chunk
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish occupied child chunk read: %w", err)
	}
	return chunks, nil
}

func (r *PostgresRepository) diagnosePublishedChildChunkRead(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, cause error,
) error {
	const log2PeriodsPerChunk = 10
	const last = 1 << (model.Log2RootTournamentStride - model.Log2MaxUarchCyclesPerMCycle - log2PeriodsPerChunk)
	result := &repository.ChildChunkReadError{Cause: cause, Failed: make(map[int32]error)}
	var index int32
	defer func() {
		for ; index < last; index++ {
			result.Unchecked = append(result.Unchecked, index)
		}
	}()
	tx, err := r.beginChildRead(ctx)
	if err != nil {
		return result
	}
	defer tx.rollback()
	ctx = tx.ctx
	if err := requireSameChildPublication(ctx, tx, key, opening); err != nil {
		return result
	}
	for ; index < last; index++ {
		if ctx.Err() != nil {
			return result
		}
		row, err := tx.Begin(ctx)
		if err != nil {
			return result
		}
		var digest []byte
		err = row.QueryRow(ctx, `
			SELECT pg_catalog.sha256(periods || span_root::bytea || end_state_hash::bytea || pg_catalog.uuid_send(session))
			FROM prt_child_period_chunk
			WHERE (application_id,epoch_index,base_cycle,attempt,chunk_index)=($1,$2::text::uint64,$3::text::uint256,$4,$5)`,
			childScalarArgs(key, opening.Attempt, index)...).Scan(&digest)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			if rollbackErr := row.Rollback(ctx); rollbackErr != nil {
				return result
			}
			result.Failed[index] = identifyDisputeRelation(ctx, tx, err)
		} else if err := row.Commit(ctx); err != nil {
			return result
		}
	}
	return result
}
