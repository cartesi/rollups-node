// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var _ repository.ChildAttemptRepository = (*PostgresRepository)(nil)

func (r *PostgresRepository) GetChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, facts repository.ChildFacts,
) (_ repository.ChildAttemptSnapshot, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	var snapshot repository.ChildAttemptSnapshot
	tx, err := r.beginChildRead(ctx)
	if err != nil {
		return snapshot, fmt.Errorf("begin child attempt read: %w", err)
	}
	defer tx.rollback()
	ctx = tx.ctx
	if err := requireLiveChildEpoch(ctx, tx, key, false); err != nil {
		return snapshot, err
	}
	snapshot.Opening, err = getChildOpening(ctx, tx, key)
	if err != nil {
		return snapshot, err
	}
	if snapshot.Opening == nil {
		attempt, err := findChildAttempt(ctx, tx, key, facts, 0, false)
		if err != nil {
			return snapshot, err
		}
		snapshot.Attempt = attempt
		if attempt != nil && attempt.FailedCheck == repository.ChildCheckNone {
			if err := tx.extendIdleLimit(); err != nil {
				return repository.ChildAttemptSnapshot{}, err
			}
			attempt.Chunks, err = getChildChunks(ctx, tx, key, attempt.Number)
			if err != nil {
				return repository.ChildAttemptSnapshot{}, err
			}
			if len(attempt.Chunks) == 0 || attempt.Chunks[0].Index != 0 {
				return snapshot, fmt.Errorf("attempt %d has no durable chunk zero: %w", attempt.Number, repository.ErrChildInvalidPrefix)
			}
			if issue := childChunkRangeIssue(attempt.Chunks); issue != "" {
				return snapshot, fmt.Errorf("durable attempt %d: %s: %w", attempt.Number, issue, repository.ErrChildInvalidPrefix)
			}
			last := attempt.Chunks[len(attempt.Chunks)-1].Index
			attempt.LastChunkRuntime, err = childAttemptRuntime(ctx, tx, key, attempt.Number, last)
			if err != nil {
				return repository.ChildAttemptSnapshot{}, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return repository.ChildAttemptSnapshot{}, fmt.Errorf("finish child attempt read: %w", err)
	}
	return snapshot, nil
}

const (
	findChildAttemptSQL = `
        SELECT attempt,failed_check::text,failed_session
        FROM prt_child_attempt
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256
          AND initial_hash=$4 AND final_state_hash=$5 AND mode='INCREMENTAL'`
	findChildAttemptNumberSQL = ` AND attempt=$6`

	// Keep the equality conditions for the index and check the identity from
	// the heap before returning or locking. A damaged index entry can point to
	// a reused slot that holds an unrelated row.
	childAttemptFactsHeapFilterSQL = `
          AND (application_id,epoch_index,base_cycle,initial_hash,final_state_hash,mode)
              IS NOT DISTINCT FROM ($1,$2::text::uint64,$3::text::uint256,$4,$5,'INCREMENTAL'::"PRTChildAttemptMode")`
	childAttemptNumberHeapFilterSQL = `
          AND (application_id,epoch_index,base_cycle,initial_hash,final_state_hash,mode,attempt)
              IS NOT DISTINCT FROM ($1,$2::text::uint64,$3::text::uint256,$4,$5,'INCREMENTAL'::"PRTChildAttemptMode",$6)`
)

func childAttemptLookupSQL(attempt int32, lock bool) string {
	if !lock {
		// The unlocked read selects by the facts only.
		return findChildAttemptSQL + childAttemptFactsHeapFilterSQL
	}
	if attempt == 0 {
		return findChildAttemptSQL + childAttemptFactsHeapFilterSQL + "\n        FOR UPDATE"
	}
	return findChildAttemptSQL + findChildAttemptNumberSQL + childAttemptNumberHeapFilterSQL + "\n        FOR UPDATE"
}

// Find the selected row even if its mark changed while we waited for FOR UPDATE.
// Checking failed_check in the filter would hide a newly marked attempt. Attempt zero
// selects the incremental row by facts; writes still check session ownership.
func findChildAttempt(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, facts repository.ChildFacts, attempt int32, lock bool,
) (*repository.ChildAttempt, error) {
	args := childScalarArgs(key, facts.InitialHash[:], facts.FinalStateHash[:])
	if attempt != 0 && lock {
		args = append(args, attempt)
	}
	var found repository.ChildAttempt
	var failedSession pgtype.UUID
	err := tx.QueryRow(ctx, childAttemptLookupSQL(attempt, lock), args...).Scan(&found.Number, &found.FailedCheck, &failedSession)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read child attempt: %w", err)
	}
	found.FailedSession = failedSession.Bytes
	return &found, nil
}

// Insert without a conflict target because both the attempt number and the
// facts/mode key can race. The caller reads again on a new statement. On a
// conflict, tried is the ordinal of the INSERT.
func insertChildAttempt(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, facts repository.ChildFacts, mode string,
) (created, tried int32, err error) {
	var lost []int32
	const insert = `, inserted AS (
        INSERT INTO prt_child_attempt
            (application_id,epoch_index,base_cycle,attempt,initial_hash,final_state_hash,mode)
        SELECT $1,$2::text::uint64,$3::text::uint256,n,$4,$5,$6::text::"PRTChildAttemptMode" FROM next
        WHERE NOT EXISTS (SELECT 1 FROM orphans)
        ON CONFLICT DO NOTHING RETURNING attempt
    ) SELECT COALESCE((SELECT attempt FROM inserted),0), (SELECT n FROM next),
        (SELECT array_agg(attempt ORDER BY attempt) FROM orphans)`
	err = tx.QueryRow(ctx, childAttemptGuard+insert, childScalarArgs(key, facts.InitialHash[:], facts.FinalStateHash[:], mode)...).
		Scan(&created, &tried, &lost)
	if err != nil {
		return 0, 0, fmt.Errorf("insert child attempt: %w", err)
	}
	if len(lost) != 0 {
		return 0, 0, &repository.ChildAttemptMetadataMissingError{Key: key, Attempts: lost}
	}
	return created, tried, nil
}

func verifyChildSession(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, session uuid.UUID,
) error {
	var registered bool
	err := tx.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM prt_child_session
            WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256
              AND attempt=$4 AND session=$5::text::uuid)`, childScalarArgs(key, attempt, session.String())...).
		Scan(&registered)
	if err != nil {
		return fmt.Errorf("read child attempt session: %w", err)
	}
	if !registered {
		return fmt.Errorf("attempt %d does not contain the caller's first session: %w", attempt, repository.ErrChildAttemptOutdated)
	}
	return nil
}

const insertChildSessionSQL = `
        INSERT INTO prt_child_session (application_id,epoch_index,base_cycle,attempt,session,server_sha256,pristine_hash,library_version)
        VALUES ($1,$2::text::uint64,$3::text::uint256,$4,$5::text::uuid,$6,$7,$8)`

func insertChildSession(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, session repository.ChildSession,
) error {
	return execChildSessionInsert(ctx, tx, key, attempt, session, insertChildSessionSQL+" ON CONFLICT DO NOTHING")
}

func insertNewChildSession(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, session repository.ChildSession,
) error {
	return execChildSessionInsert(ctx, tx, key, attempt, session, insertChildSessionSQL)
}

func execChildSessionInsert(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32, session repository.ChildSession, statement string,
) error {
	runtime := session.Runtime
	if _, err := tx.Exec(ctx, statement, append(childKeyArgs(key), attempt, session.ID.String(),
		hashToBytes(runtime.ServerSHA256), hashToBytes(runtime.PristineHash), runtime.LibraryVersion)...); err != nil {
		return fmt.Errorf("insert child attempt session %s: %w", session.ID, err)
	}
	return nil
}

func childPrefixLength(ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32) (int64, error) {
	var count, last int64
	err := tx.QueryRow(ctx, `
        SELECT count(*),COALESCE(max(chunk_index),-1) FROM prt_child_period_chunk
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256 AND attempt=$4`,
		childScalarArgs(key, attempt)...).Scan(&count, &last)
	if err != nil {
		return 0, fmt.Errorf("read child prefix length: %w", err)
	}
	// The primary key makes the indices distinct and the table forbids negatives.
	if count != last+1 {
		return 0, fmt.Errorf("attempt %d has %d chunks through index %d: %w", attempt, count, last, repository.ErrChildInvalidPrefix)
	}
	return count, nil
}

func childChunkRangeIssue(chunks []repository.ChildPeriodChunk) string {
	for i, chunk := range chunks {
		if chunk.Index < 0 || (i > 0 && int64(chunk.Index) != int64(chunks[i-1].Index)+1) ||
			len(chunk.Periods) == 0 || len(chunk.Periods)%common.HashLength != 0 {
			return fmt.Sprintf("invalid chunk index or payload at offset %d", i)
		}
	}
	return ""
}

func (r *PostgresRepository) StoreChildProgress(
	ctx context.Context, key repository.ChildOpeningKey, facts repository.ChildFacts, attempt int32,
	session repository.ChildSession, chunks []repository.ChildPeriodChunk, expectedChunks int32,
) (_ int32, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	const operation = "store child progress"
	if session.ID == uuid.Nil || attempt < 0 || expectedChunks <= 0 {
		return 0, &repository.ChildRequestError{Operation: operation, Reason: "invalid session, attempt or chunk count"}
	}
	if issue := childChunkRangeIssue(chunks); issue != "" {
		return 0, &repository.ChildRequestError{Operation: operation, Reason: issue}
	}
	if attempt == 0 && (len(chunks) == 0 || chunks[0].Index != 0) {
		return 0, &repository.ChildRequestError{Operation: operation, Reason: "first range must start at chunk zero"}
	}
	if len(chunks) > 0 && chunks[len(chunks)-1].Index >= expectedChunks {
		return 0, &repository.ChildRequestError{Operation: operation, Reason: "range exceeds the expected chunk count"}
	}
	for _, chunk := range chunks {
		if chunk.Session != uuid.Nil && chunk.Session != session.ID {
			return 0, &repository.ChildRequestError{Operation: operation, Reason: "range includes a different producer session"}
		}
	}

	tx, err := r.beginChildWrite(ctx, key)
	if err != nil {
		return 0, err
	}
	defer tx.rollback()
	ctx = tx.ctx
	number, err := lockOrCreateChildAttempt(ctx, tx, key, facts, attempt, session.ID)
	if err != nil {
		return number, err
	}
	count, err := childPrefixLength(ctx, tx, key, number)
	if err != nil {
		return 0, err
	}
	if count > int64(expectedChunks) {
		return 0, &repository.ChildRequestError{Operation: operation, Reason: "expected chunk count is below the dense prefix length"}
	}
	if len(chunks) != 0 && int64(chunks[0].Index) > count {
		return 0, &repository.ChildRequestError{
			Operation: operation, Reason: fmt.Sprintf("range starts at %d after first missing index %d", chunks[0].Index, count),
		}
	}
	if err := insertChildSession(ctx, tx, key, number, session); err != nil {
		return 0, err
	}
	if len(chunks) > 0 {
		if err := tx.extendIdleLimit(); err != nil {
			return 0, err
		}
		conflict, _, err := writeChildChunkRange(ctx, tx, key, number, count, chunks, session.ID)
		if err != nil {
			return 0, err
		}
		if conflict != nil {
			if err := markChildAttempt(ctx, tx, key, number, &session, repository.ChildCheckChunkConflict); err != nil {
				return 0, err
			}
			if err := commitChildWrite(ctx, tx); err != nil {
				return 0, err
			}
			return number, fmt.Errorf("child attempt %d chunk %d: %w", number, *conflict, repository.ErrChildChunkConflict)
		}
	}
	if err := commitChildWrite(ctx, tx); err != nil {
		return 0, err
	}
	return number, nil
}

func lockOrCreateChildAttempt(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, facts repository.ChildFacts, attempt int32, session uuid.UUID,
) (int32, error) {
	var conflicted int32
	for {
		found, err := findChildAttempt(ctx, tx, key, facts, attempt, true)
		if err != nil {
			return 0, err
		}
		// Read the opening on a new snapshot after a possible attempt lock wait.
		opening, err := getChildOpening(ctx, tx, key)
		if err != nil {
			return 0, err
		}
		if opening != nil {
			return 0, repository.ErrChildOpeningConflict
		}
		if found != nil {
			if attempt == 0 {
				if err := verifyChildSession(ctx, tx, key, found.Number, session); err != nil {
					return 0, err
				}
			}
			if found.FailedCheck != repository.ChildCheckNone {
				return found.Number, fmt.Errorf("attempt %d: %w", found.Number, repository.ErrChildAttemptMarked)
			}
			return found.Number, nil
		}
		if attempt != 0 {
			return 0, fmt.Errorf("attempt %d is absent for the selected facts: %w", attempt, repository.ErrChildAttemptOutdated)
		}
		created, tried, err := insertChildAttempt(ctx, tx, key, facts, "INCREMENTAL")
		if err != nil || created != 0 {
			return created, err
		}
		if err := repeatedChildAttemptConflict(key, tried, &conflicted); err != nil {
			return 0, err
		}
	}
}

// A committed winner is visible to the next statement. A second conflict at
// the same ordinal comes from an index entry whose row is gone.
func repeatedChildAttemptConflict(key repository.ChildOpeningKey, tried int32, conflicted *int32) error {
	if tried == *conflicted {
		return &repository.ChildAttemptMetadataMissingError{Key: key, Attempts: []int32{tried}}
	}
	*conflicted = tried
	return nil
}

func (r *PostgresRepository) MarkChildAttemptFailed(
	ctx context.Context, key repository.ChildOpeningKey, facts repository.ChildFacts, attempt int32,
	session *repository.ChildSession, check repository.ChildAttemptCheck, expectedChunks int32, periodsPerChunk int,
) (_ int32, _ repository.ChildAttemptCheck, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	const operation = "mark child attempt"
	if attempt < 0 || expectedChunks <= 0 {
		return 0, repository.ChildCheckNone, &repository.ChildRequestError{Operation: operation, Reason: "invalid attempt or chunk count"}
	}
	switch check {
	case repository.ChildCheckInvalidPrefix:
		if session != nil || attempt == 0 || periodsPerChunk <= 0 || periodsPerChunk&(periodsPerChunk-1) != 0 {
			return 0, repository.ChildCheckNone, &repository.ChildRequestError{
				Operation: operation, Reason: "invalid prefix requires a known attempt and chunk width without a machine session",
			}
		}
	case repository.ChildCheckInitial, repository.ChildCheckPosition, repository.ChildCheckSplice,
		repository.ChildCheckFinal, repository.ChildCheckLastPeriodRoot, repository.ChildCheckLastLeaf:
		if session == nil || session.ID == uuid.Nil {
			return 0, repository.ChildCheckNone, &repository.ChildRequestError{Operation: operation, Reason: "missing failure session"}
		}
	case repository.ChildCheckNone, repository.ChildCheckChunkConflict:
		// Only the range comparison transaction can establish CHUNK_CONFLICT.
		fallthrough
	default:
		return 0, repository.ChildCheckNone, &repository.ChildRequestError{Operation: operation, Reason: "invalid failure check"}
	}
	tx, err := r.beginChildWrite(ctx, key)
	if err != nil {
		return 0, repository.ChildCheckNone, err
	}
	defer tx.rollback()
	ctx = tx.ctx
	found, err := findChildAttempt(ctx, tx, key, facts, attempt, true)
	if err != nil {
		return 0, repository.ChildCheckNone, err
	}
	opening, err := getChildOpening(ctx, tx, key)
	if err != nil {
		return 0, repository.ChildCheckNone, err
	}
	if opening != nil {
		return 0, repository.ChildCheckNone, repository.ErrChildOpeningConflict
	}
	if found == nil {
		if attempt == 0 {
			// A client that abandoned its first commit may have read before
			// that commit became visible. Do not treat absence as a verdict.
			return 0, repository.ChildCheckNone, repository.ErrChildAttemptUnconfirmed
		}
		return 0, repository.ChildCheckNone,
			fmt.Errorf("attempt %d is absent for the selected facts: %w", attempt, repository.ErrChildAttemptOutdated)
	}
	if attempt == 0 {
		if err := verifyChildSession(ctx, tx, key, found.Number, session.ID); err != nil {
			return 0, repository.ChildCheckNone, err
		}
	}
	if found.FailedCheck != repository.ChildCheckNone {
		return found.Number, found.FailedCheck, nil
	}
	if check == repository.ChildCheckFinal {
		count, err := childPrefixLength(ctx, tx, key, found.Number)
		if err != nil {
			return 0, repository.ChildCheckNone, err
		}
		if count >= int64(expectedChunks) {
			return 0, repository.ChildCheckNone,
				fmt.Errorf("attempt %d already has its final chunk: %w", found.Number, repository.ErrChildAttemptOutdated)
		}
	}
	if check == repository.ChildCheckInvalidPrefix {
		if err := tx.extendIdleLimit(); err != nil {
			return 0, repository.ChildCheckNone, err
		}
		chunks, err := getChildChunks(ctx, tx, key, found.Number)
		if err != nil {
			return 0, repository.ChildCheckNone, err
		}
		if len(chunks) > int(expectedChunks) {
			return 0, repository.ChildCheckNone, &repository.ChildRequestError{
				Operation: operation, Reason: "expected chunk count is below the durable prefix length",
			}
		}
		err = repository.ValidateChildPrefix(ctx, chunks, expectedChunks, periodsPerChunk)
		if err == nil {
			return 0, repository.ChildCheckNone,
				fmt.Errorf("attempt %d still has a valid prefix: %w", found.Number, repository.ErrChildAttemptOutdated)
		}
		if !errors.Is(err, repository.ErrChildInvalidPrefix) {
			return 0, repository.ChildCheckNone, err
		}
	}
	if session != nil {
		if err := insertChildSession(ctx, tx, key, found.Number, *session); err != nil {
			return 0, repository.ChildCheckNone, err
		}
	}
	if err := markChildAttempt(ctx, tx, key, found.Number, session, check); err != nil {
		return 0, repository.ChildCheckNone, err
	}
	if err := commitChildWrite(ctx, tx); err != nil {
		return 0, repository.ChildCheckNone, err
	}
	return found.Number, check, nil
}

const markChildAttemptSQL = `
        UPDATE prt_child_attempt SET failed_check=$5::text::"PRTChildAttemptCheck", failed_session=$6::text::uuid
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256 AND attempt=$4
          AND (application_id,epoch_index,base_cycle,attempt)
              IS NOT DISTINCT FROM ($1,$2::text::uint64,$3::text::uint256,$4)
          AND failed_check='NONE'`

func markChildAttempt(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt int32,
	session *repository.ChildSession, check repository.ChildAttemptCheck,
) error {
	var failedSession any
	if session != nil {
		failedSession = session.ID.String()
	}
	tag, err := tx.Exec(ctx, markChildAttemptSQL, append(childKeyArgs(key), attempt, string(check), failedSession)...)
	if err != nil {
		return fmt.Errorf("mark child attempt: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("attempt %d no longer accepts its first failure check: %w", attempt, repository.ErrChildAttemptOutdated)
	}
	return nil
}

func (r *PostgresRepository) CloseChildAttempt(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening, expectedChunks int32,
	proof repository.ChildJoinProof, proofSession repository.ChildSession,
) (_ repository.ChildOpening, err error) {
	defer classifyChildDatabaseError(ctx, &err)
	const operation = "close child attempt"
	empty := repository.ChildOpening{}
	if !opening.Valid() || opening.Attempt <= 0 || expectedChunks <= 0 || proofSession.ID == uuid.Nil {
		return empty, &repository.ChildRequestError{Operation: operation, Reason: "invalid opening, attempt, chunk count, or proof session"}
	}
	tx, err := r.beginChildWrite(ctx, key)
	if err != nil {
		return empty, err
	}
	defer tx.rollback()
	ctx = tx.ctx
	facts := repository.ChildFacts{InitialHash: opening.InitialHash, FinalStateHash: opening.FinalStateHash}
	found, err := findChildAttempt(ctx, tx, key, facts, opening.Attempt, true)
	if err != nil {
		return empty, err
	}
	if found == nil {
		return empty, fmt.Errorf("attempt %d is absent for the selected facts: %w", opening.Attempt, repository.ErrChildAttemptOutdated)
	}
	stored, err := getChildOpening(ctx, tx, key)
	if err != nil {
		return empty, err
	}
	if stored != nil {
		if stored.Attempt != opening.Attempt || !sameStoredChildOpening(*stored, opening) {
			return empty, repository.ErrChildOpeningConflict
		}
		return *stored, nil
	}
	if found.FailedCheck != repository.ChildCheckNone {
		return empty, fmt.Errorf("attempt %d: %w", found.Number, repository.ErrChildAttemptMarked)
	}
	count, err := childPrefixLength(ctx, tx, key, opening.Attempt)
	if err != nil {
		return empty, err
	}
	if count == 0 {
		return empty, fmt.Errorf("attempt %d has no durable chunk zero: %w", opening.Attempt, repository.ErrChildInvalidPrefix)
	}
	if count != int64(expectedChunks) {
		return empty, &repository.ChildRequestError{
			Operation: operation, Reason: fmt.Sprintf("opening needs %d chunks and the dense prefix has %d", expectedChunks, count),
		}
	}
	runtime, err := childAttemptRuntime(ctx, tx, key, opening.Attempt, expectedChunks-1)
	if err != nil {
		return empty, err
	}
	opening.Runtime, opening.ProofSession = runtime, proofSession.ID
	if err := insertNewChildSession(ctx, tx, key, opening.Attempt, proofSession); err != nil {
		return empty, err
	}
	inserted, err := insertChildOpening(ctx, tx, key, opening)
	if err != nil {
		return empty, err
	}
	if !inserted {
		return empty, repository.ErrChildOpeningConflict
	}
	if err := insertChildJoinProof(ctx, tx, key, proof); err != nil {
		return empty, err
	}
	if err := commitChildWrite(ctx, tx); err != nil {
		return empty, err
	}
	return opening, nil
}

func childAttemptRuntime(
	ctx context.Context, tx pgx.Tx, key repository.ChildOpeningKey, attempt, last int32,
) (repository.ChildRuntimeEvidence, error) {
	var runtime repository.ChildRuntimeEvidence
	err := tx.QueryRow(ctx, `
        SELECT s.server_sha256,s.pristine_hash,s.library_version
        FROM prt_child_period_chunk c JOIN prt_child_session s USING (application_id,epoch_index,base_cycle,attempt,session)
        WHERE c.application_id=$1 AND c.epoch_index=$2::text::uint64 AND c.base_cycle=$3::text::uint256
          AND c.attempt=$4 AND c.chunk_index=$5`, childScalarArgs(key, attempt, last)...).
		Scan(&runtime.ServerSHA256, &runtime.PristineHash, &runtime.LibraryVersion)
	if err != nil {
		return runtime, fmt.Errorf("read last child chunk runtime: %w", err)
	}
	return runtime, nil
}
