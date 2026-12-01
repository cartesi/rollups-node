// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func progressFacts() repository.ChildFacts {
	return repository.ChildFacts{InitialHash: repotest.UniqueHash(), FinalStateHash: repotest.UniqueHash()}
}

func progressSession() repository.ChildSession {
	return repository.ChildSession{ID: uuid.New(), Runtime: repository.ChildRuntimeEvidence{LibraryVersion: new(uint64(23000))}}
}

func progressChunks(session repository.ChildSession, count int32) []repository.ChildPeriodChunk {
	chunks := make([]repository.ChildPeriodChunk, count)
	for i := int32(0); i < count; i++ {
		span := repotest.UniqueHash()
		chunks[i] = repository.ChildPeriodChunk{
			Index: i, Periods: span.Bytes(), SpanRoot: span, EndStateHash: repotest.UniqueHash(), Session: session.ID,
		}
	}
	return chunks
}

// Read the tables directly so a defect in the repository reader cannot hide
// chunks or diagnostic rows left by a failed write.
func requireChildProgressRows(
	t *testing.T, r *PostgresRepository, key repository.ChildOpeningKey, attempts, sessions, openings int, indices ...int32,
) {
	t.Helper()
	const match = " WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256"
	var gotAttempts, gotSessions, gotOpenings int
	var got []int32
	err := r.db.QueryRow(t.Context(), "SELECT "+
		"(SELECT count(*) FROM prt_child_attempt"+match+"),"+
		"(SELECT count(*) FROM prt_child_session"+match+"),"+
		"(SELECT count(*) FROM prt_child_opening"+match+"),"+
		"(SELECT array_agg(chunk_index ORDER BY chunk_index) FROM prt_child_period_chunk"+match+")",
		key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String(),
	).Scan(&gotAttempts, &gotSessions, &gotOpenings, &got)
	require.NoError(t, err)
	require.Equal(t, attempts, gotAttempts, "attempts")
	require.Equal(t, sessions, gotSessions, "sessions")
	require.Equal(t, openings, gotOpenings, "openings")
	require.Equal(t, indices, got, "durable chunk indices")
}

func TestStoreChildProgressRequiresDensePrefix(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, session := progressFacts(), progressSession()
	const total int32 = 6
	chunks := progressChunks(session, total)
	_, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[1:2], total)
	requireChildRequestError(t, err)
	requireChildProgressRows(t, r, key, 0, 0, 0)

	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[:2], total)
	require.NoError(t, err)
	require.NotZero(t, attempt)
	for name, invalid := range map[string][]repository.ChildPeriodChunk{
		"missing next index":      chunks[3:5],
		"hole in submitted range": {chunks[2], chunks[4]},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.StoreChildProgress(t.Context(), key, facts, attempt, session, invalid, total)
			requireChildRequestError(t, err)
			requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1)
		})
	}
	resolved, err := r.StoreChildProgress(ctx, key, facts, attempt, session, chunks[1:4], total)
	require.NoError(t, err)
	require.Equal(t, attempt, resolved)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1, 2, 3)
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, chunks[:4], view.Attempt.Chunks)

	// The SQL schema can prevent negative and duplicate indices, but it does
	// not prove that the stored range is dense. Simulate a pre-existing hole.
	_, err = r.db.Exec(ctx, `
		INSERT INTO prt_child_period_chunk
			(application_id, epoch_index, base_cycle, attempt, chunk_index, periods, span_root, session, end_state_hash)
		SELECT application_id, epoch_index, base_cycle, attempt, 5, periods, span_root, session, end_state_hash
		FROM prt_child_period_chunk WHERE application_id=$1 AND attempt=$2 AND chunk_index=3`, key.ApplicationID, attempt)
	require.NoError(t, err)
	view, err = r.GetChildAttempt(ctx, key, facts)
	require.ErrorIs(t, err, repository.ErrChildInvalidPrefix)
	require.NotNil(t, view.Attempt)
	require.Equal(t, attempt, view.Attempt.Number)
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, session, chunks[4:5], total)
	require.ErrorIs(t, err, repository.ErrChildInvalidPrefix)
	opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
	opening.Attempt = attempt
	_, err = r.CloseChildAttempt(ctx, key, opening, 5, repository.ChildJoinProof{}, progressSession())
	require.ErrorIs(t, err, repository.ErrChildInvalidPrefix, "a count of five does not prove a dense range of five indices")
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1, 2, 3, 5)
}

type childProgressResult struct {
	attempt int32
	err     error
}

func waitForChildProgress(ctx context.Context, t *testing.T, done <-chan childProgressResult) childProgressResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return childProgressResult{}
	}
}

func TestStoreChildProgressCompetingFirstWriterCannotExtendAnotherSession(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	gate := gateChildCollectionWrite("commit")
	first, firstPID := childCloseParticipant(ctx, t, r, gate)
	competing, competingPID := childCloseParticipant(ctx, t, r, nil)

	facts, owner, other := progressFacts(), progressSession(), progressSession()
	const total int32 = 4
	chunks := progressChunks(owner, total)
	replayed := append([]repository.ChildPeriodChunk(nil), chunks[:2]...)
	for i := range replayed {
		replayed[i].Session = other.ID
	}
	initial, rejected := make(chan childProgressResult, 1), make(chan childProgressResult, 1)
	go func() {
		number, err := first.StoreChildProgress(ctx, key, facts, 0, owner, chunks[:1], total)
		initial <- childProgressResult{number, err}
	}()
	gate.wait(ctx, t)
	requireChildProgressRows(t, r, key, 0, 0, 0)
	_, _, err := r.MarkChildAttemptFailed(ctx, key, facts, 0, &owner, repository.ChildCheckFinal, total, 0)
	require.ErrorIs(t, err, repository.ErrChildAttemptUnconfirmed, "an in-flight first write does not prove absence")
	go func() {
		number, err := competing.StoreChildProgress(ctx, key, facts, 0, other, replayed, total)
		rejected <- childProgressResult{number, err}
	}()
	requireChildBackendBlocked(ctx, t, r, competingPID, firstPID, "INSERT INTO prt_child_attempt")
	close(gate.resume)
	stored := waitForChildProgress(ctx, t, initial)
	require.NoError(t, stored.err)
	require.NotZero(t, stored.attempt)
	require.ErrorIs(t, waitForChildProgress(ctx, t, rejected).err, repository.ErrChildAttemptOutdated)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)

	resolved, err := r.StoreChildProgress(ctx, key, facts, 0, owner, chunks[:2], total)
	require.NoError(t, err, "the original session can reconcile its own unconfirmed attempt")
	require.Equal(t, stored.attempt, resolved)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1)
}

func TestStoreChildProgressRollsBackCatchUpAndRepeatedTail(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts := progressFacts()
	original, resumed := progressSession(), progressSession()
	const total int32 = 5
	prior := progressChunks(original, 1)
	pending := progressChunks(resumed, total)[1:]
	// Index 1 is an active chunk that missed its first write. The remaining
	// three chunks form a fixed tail and must commit with the active chunk.
	for i := 2; i < len(pending); i++ {
		index := pending[i].Index
		pending[i] = pending[1]
		pending[i].Index = index
	}
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, original, prior, total)
	require.NoError(t, err)
	_, err = r.db.Exec(ctx, `ALTER TABLE prt_child_period_chunk
		ADD CONSTRAINT reject_middle_of_tail CHECK (chunk_index <> 3)`)
	require.NoError(t, err)

	_, err = r.StoreChildProgress(ctx, key, facts, attempt, resumed, pending, total)
	requireDisputeSchemaError(t, err, "23514", "reject_middle_of_tail")
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, prior, view.Attempt.Chunks)

	_, err = r.db.Exec(ctx, "ALTER TABLE prt_child_period_chunk DROP CONSTRAINT reject_middle_of_tail")
	require.NoError(t, err)
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, resumed, pending, total)
	require.NoError(t, err)
	requireChildProgressRows(t, r, key, 1, 2, 0, 0, 1, 2, 3, 4)
	view, err = r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.Equal(t, append(prior, pending...), view.Attempt.Chunks)
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, resumed, pending, total)
	require.NoError(t, err, "a lost acknowledgement does not append or create a session again")
	requireChildProgressRows(t, r, key, 1, 2, 0, 0, 1, 2, 3, 4)
}

func TestStoreChildProgressConflictingEndHashMarksWithoutAppending(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, first, second := progressFacts(), progressSession(), progressSession()
	const total int32 = 4
	chunks := progressChunks(first, total)
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, first, chunks[:2], total)
	require.NoError(t, err)
	conflict := append([]repository.ChildPeriodChunk(nil), chunks[1:]...)
	for i := range conflict {
		conflict[i].Session = second.ID
	}
	conflict[0].EndStateHash = repotest.UniqueHash()
	number, err := r.StoreChildProgress(ctx, key, facts, attempt, second, conflict, total)
	require.ErrorIs(t, err, repository.ErrChildChunkConflict)
	require.Equal(t, attempt, number, "a reported conflict identifies the durably marked attempt")

	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, repository.ChildCheckChunkConflict, view.Attempt.FailedCheck)
	require.Equal(t, second.ID, view.Attempt.FailedSession)
	require.Empty(t, view.Attempt.Chunks, "a marked attempt returns only metadata")
	var retained []byte
	require.NoError(t, r.db.QueryRow(ctx, `SELECT end_state_hash FROM prt_child_period_chunk
		WHERE application_id=$1 AND attempt=$2 AND chunk_index=1`, key.ApplicationID, attempt).Scan(&retained))
	require.Equal(t, chunks[1].EndStateHash.Bytes(), retained)
	requireChildProgressRows(t, r, key, 1, 2, 0, 0, 1)
}

func TestChildAttemptReadsMarkOrOpeningAfterAttemptWait(t *testing.T) {
	for _, closeAttempt := range []bool{false, true} {
		t.Run(fmt.Sprintf("close=%t", closeAttempt), func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gate := gateChildCollectionWrite("commit")
			terminalWriter, terminalPID := childCloseParticipant(ctx, t, r, gate)
			progress, progressPID := childCloseParticipant(ctx, t, r, nil)
			facts, first, second := progressFacts(), progressSession(), progressSession()
			const total int32 = 3
			chunks := progressChunks(first, total)
			var persisted []repository.ChildPeriodChunk
			if closeAttempt {
				persisted = chunks
			} else {
				persisted = chunks[:1]
			}
			attempt, err := r.StoreChildProgress(ctx, key, facts, 0, first, persisted, total)
			require.NoError(t, err)
			settled, writer := make(chan error, 1), make(chan error, 1)
			go func() {
				if closeAttempt {
					opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
					opening.Attempt = attempt
					_, err := terminalWriter.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, progressSession())
					settled <- err
					return
				}
				_, _, err := terminalWriter.MarkChildAttemptFailed(ctx, key, facts, attempt, &first, repository.ChildCheckSplice, total, 0)
				settled <- err
			}()
			gate.wait(ctx, t)
			go func() {
				var pending []repository.ChildPeriodChunk
				if !closeAttempt {
					next := chunks[1]
					next.Session = second.ID
					pending = []repository.ChildPeriodChunk{next}
				}
				// An empty range still attempts to register a new session. On
				// a full prefix this isolates the opening check from density.
				_, err := progress.StoreChildProgress(ctx, key, facts, attempt, second, pending, total)
				writer <- err
			}()
			requireChildBackendBlocked(ctx, t, r, progressPID, terminalPID, "FOR UPDATE")
			close(gate.resume)
			require.NoError(t, childWriteResult(ctx, t, settled))
			err = childWriteResult(ctx, t, writer)
			if closeAttempt {
				require.ErrorIs(t, err, repository.ErrChildOpeningConflict)
				requireChildProgressRows(t, r, key, 1, 2, 1, 0, 1, 2)
			} else {
				require.ErrorIs(t, err, repository.ErrChildAttemptMarked)
				number, firstFailure, err := r.MarkChildAttemptFailed(
					ctx, key, facts, attempt, &second, repository.ChildCheckPosition, total, 0)
				require.NoError(t, err)
				require.Equal(t, attempt, number)
				require.Equal(t, repository.ChildCheckSplice, firstFailure)
				view, err := r.GetChildAttempt(ctx, key, facts)
				require.NoError(t, err)
				require.NotNil(t, view.Attempt)
				require.Equal(t, repository.ChildCheckSplice, view.Attempt.FailedCheck)
				require.Equal(t, first.ID, view.Attempt.FailedSession)
				requireChildProgressRows(t, r, key, 1, 1, 0, 0)
			}
		})
	}
}

func TestDeleteApplicationSerializesWithChildProgress(t *testing.T) {
	for _, deleteFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleteFirst=%t", deleteFirst), func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, r.UpdateApplicationEnabled(ctx, key.ApplicationID, false))
			facts, session := progressFacts(), progressSession()
			const total int32 = 3
			chunks := progressChunks(session, total)
			attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], total)
			require.NoError(t, err)
			gate := gateChildCollectionWrite("commit")
			first, firstPID := childCloseParticipant(ctx, t, r, gate)
			second, secondPID := childCloseParticipant(ctx, t, r, nil)
			write := func(repo *PostgresRepository) error {
				_, err := repo.StoreChildProgress(ctx, key, facts, attempt, session, chunks[1:2], total)
				return err
			}
			remove := func(repo *PostgresRepository) error { return repo.DeleteApplication(ctx, key.ApplicationID) }
			firstOperation, secondOperation, blockedSQL := write, remove, "DELETE"
			if deleteFirst {
				firstOperation, secondOperation, blockedSQL = remove, write, "FOR SHARE"
			}
			doneFirst, doneSecond := make(chan error, 1), make(chan error, 1)
			go func() { doneFirst <- firstOperation(first) }()
			gate.wait(ctx, t)
			go func() { doneSecond <- secondOperation(second) }()
			requireChildBackendBlocked(ctx, t, r, secondPID, firstPID, blockedSQL)
			close(gate.resume)
			require.NoError(t, childWriteResult(ctx, t, doneFirst))
			err = childWriteResult(ctx, t, doneSecond)
			if deleteFirst {
				require.True(t, errors.Is(err, repository.ErrNotFound) || errors.Is(err, repository.ErrChildEpochTerminal), "%v", err)
			} else {
				require.NoError(t, err)
			}
			requireChildProgressRows(t, r, key, 0, 0, 0)
		})
	}
}

func TestMarkChildAttemptFailedRefusesCompleteFinalPrefix(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, session := progressFacts(), progressSession()
	const total int32 = 2
	chunks := progressChunks(session, total)
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks, total)
	require.NoError(t, err)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, &session, repository.ChildCheckFinal, total, 0)
	require.ErrorIs(t, err, repository.ErrChildAttemptOutdated, "a late result cannot leave the FINAL mark on a complete prefix")
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, repository.ChildCheckNone, view.Attempt.FailedCheck)
	require.Equal(t, chunks, view.Attempt.Chunks)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1)
}

func TestContinuousOpeningReadsOnlyTheAcceptedAttempt(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts := progressFacts()
	first, second := progressSession(), progressSession()
	const total int32 = 2
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, first, progressChunks(first, total)[:1], total)
	require.NoError(t, err)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, &first, repository.ChildCheckFinal, total, 0)
	require.NoError(t, err)

	proved := newChildCollection(facts.InitialHash, facts.FinalStateHash)
	proved.Opening.Runtime = second.Runtime
	proved.Sessions = []repository.ChildSession{second}
	for i := range proved.Chunks {
		proved.Chunks[i].Session = second.ID
		proved.Chunks[i].EndStateHash = repotest.UniqueHash()
	}
	opening, err := r.StoreChildContinuousCollection(ctx, key, proved)
	require.NoError(t, err)
	require.Greater(t, opening.Attempt, attempt)
	require.Equal(t, second.Runtime, opening.Runtime)
	otherRuntime := progressSession()
	otherRuntime.Runtime.LibraryVersion = new(uint64(23001))
	retry := proved
	retry.Opening.Runtime = otherRuntime.Runtime
	retry.Sessions = []repository.ChildSession{otherRuntime}
	retry.Chunks = append([]repository.ChildPeriodChunk(nil), proved.Chunks...)
	for i := range retry.Chunks {
		retry.Chunks[i].Session = otherRuntime.ID
	}
	confirmed, err := r.StoreChildContinuousCollection(ctx, key, retry)
	require.NoError(t, err)
	require.Equal(t, opening, confirmed)
	collection, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.NotNil(t, collection)
	require.Equal(t, opening, collection.Opening)
	require.Equal(t, proved.Chunks, collection.Chunks, "the marked prefix is still stored but is not part of the opening")
	requireChildProgressRows(t, r, key, 2, 3, 1, 0, 0, 1)
}

func requireChildRequestError(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, repository.ErrChildInvalidRequest)
	require.NotErrorIs(t, err, repository.ErrChildInvalidPrefix)
	var request *repository.ChildRequestError
	require.ErrorAs(t, err, &request)
	require.NotEmpty(t, request.Operation)
	require.NotEmpty(t, request.Reason)
}

func TestChildAttemptWrongRequestCannotMarkHealthyPrefix(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, session := progressFacts(), progressSession()
	const total int32 = 3
	chunks := progressChunks(session, total)
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[:2], total)
	require.NoError(t, err)

	short := chunks[2]
	short.Periods = short.Periods[:31]
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, session, []repository.ChildPeriodChunk{short}, total)
	requireChildRequestError(t, err)
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, session, chunks[2:], total-1)
	requireChildRequestError(t, err)
	opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
	opening.Attempt = attempt
	_, err = r.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, progressSession())
	requireChildRequestError(t, err)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, nil, repository.ChildCheckInvalidPrefix, total, 3)
	requireChildRequestError(t, err)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, nil, repository.ChildCheckInvalidPrefix, 1, 1)
	requireChildRequestError(t, err)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, nil, repository.ChildCheckInvalidPrefix, total, 1)
	require.ErrorIs(t, err, repository.ErrChildAttemptOutdated, "rechecking the stored prefix must refute the false verdict")
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.Equal(t, repository.ChildCheckNone, view.Attempt.FailedCheck)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0, 1)
}

func TestMarkChildAttemptFailedChecksStoredWidthAndSpan(t *testing.T) {
	for _, corruption := range []struct {
		name   string
		values string
	}{
		{"wrong width", "periods||periods,span_root"},
		{"wrong span", "periods,end_state_hash"},
	} {
		t.Run(corruption.name, func(t *testing.T) {
			r, _, _, key := childCollectionFixture(t)
			ctx := t.Context()
			facts, session := progressFacts(), progressSession()
			chunks := progressChunks(session, 2)
			attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, chunks[:1], 2)
			require.NoError(t, err)
			// Replace the immutable row to simulate corruption without
			// changing the schema or disabling its guards.
			const replace = `WITH removed AS (
				DELETE FROM prt_child_period_chunk WHERE application_id=$1 RETURNING *
			) INSERT INTO prt_child_period_chunk (
				application_id,epoch_index,base_cycle,attempt,chunk_index,session,end_state_hash,periods,span_root
			) SELECT application_id,epoch_index,base_cycle,attempt,chunk_index,session,end_state_hash,`
			_, err = r.db.Exec(ctx, replace+corruption.values+" FROM removed", key.ApplicationID)
			require.NoError(t, err)
			marked, check, err := r.MarkChildAttemptFailed(ctx, key, facts, attempt, nil, repository.ChildCheckInvalidPrefix, 2, 1)
			require.NoError(t, err)
			require.Equal(t, attempt, marked)
			require.Equal(t, repository.ChildCheckInvalidPrefix, check)
			view, err := r.GetChildAttempt(ctx, key, facts)
			require.NoError(t, err)
			require.Equal(t, repository.ChildCheckInvalidPrefix, view.Attempt.FailedCheck)
			require.Equal(t, uuid.Nil, view.Attempt.FailedSession)
			requireChildProgressRows(t, r, key, 1, 1, 0, 0)
		})
	}
}

func TestChildAttemptMarkResolvesZeroOnlyForTheOwner(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, owner, other := progressFacts(), progressSession(), progressSession()
	const total int32 = 3
	chunks := progressChunks(owner, total)
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, owner, chunks[:1], total)
	require.NoError(t, err)

	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, 0, &other, repository.ChildCheckPosition, total, 0)
	require.ErrorIs(t, err, repository.ErrChildAttemptOutdated)
	number, check, err := r.MarkChildAttemptFailed(ctx, key, facts, 0, &owner, repository.ChildCheckSplice, total, 0)
	require.NoError(t, err)
	require.Equal(t, attempt, number)
	require.Equal(t, repository.ChildCheckSplice, check)
	number, err = r.StoreChildProgress(ctx, key, facts, 0, owner, chunks[:2], total)
	require.ErrorIs(t, err, repository.ErrChildAttemptMarked)
	require.Equal(t, attempt, number)
	opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
	opening.Attempt = attempt
	_, err = r.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, progressSession())
	require.ErrorIs(t, err, repository.ErrChildAttemptMarked)
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)
}

func TestCloseChildAttemptReturnsDurableOpeningOnRetry(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts, owner, last := progressFacts(), progressSession(), progressSession()
	last.Runtime.LibraryVersion = new(uint64(989))
	const total int32 = 2
	chunks := progressChunks(owner, total)
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, owner, chunks[:1], total)
	require.NoError(t, err)
	chunks[1].Session = last.ID
	_, err = r.StoreChildProgress(ctx, key, facts, attempt, last, chunks[1:], total)
	require.NoError(t, err)
	view, err := r.GetChildAttempt(ctx, key, facts)
	require.NoError(t, err)
	require.NotNil(t, view.Attempt)
	require.Equal(t, last.Runtime, view.Attempt.LastChunkRuntime)

	opening := newChildCollection(facts.InitialHash, facts.FinalStateHash).Opening
	opening.Attempt = attempt
	opening.Runtime = owner.Runtime
	// Simulate a retry whose client did not keep the first committed result.
	proofSession := progressSession()
	_, err = r.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, proofSession)
	require.NoError(t, err)
	actual, err := r.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, progressSession())
	require.NoError(t, err)
	opening.Runtime = last.Runtime
	opening.ProofSession = proofSession.ID
	require.Equal(t, opening, actual)
	_, _, err = r.MarkChildAttemptFailed(ctx, key, facts, attempt, &last, repository.ChildCheckLastLeaf, total, 0)
	require.ErrorIs(t, err, repository.ErrChildOpeningConflict)
	requireChildProgressRows(t, r, key, 1, 3, 1, 0, 1)
}

func TestContinuousCloseReturnsConcurrentIncrementalOpening(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	facts, owner := progressFacts(), progressSession()
	const total int32 = 2
	attempt, err := r.StoreChildProgress(ctx, key, facts, 0, owner, progressChunks(owner, total), total)
	require.NoError(t, err)

	continuous := newChildCollection(facts.InitialHash, facts.FinalStateHash)
	second := progressSession()
	continuous.Sessions = []repository.ChildSession{second}
	for i := range continuous.Chunks {
		continuous.Chunks[i].Session = second.ID
	}
	gate := gateChildCollectionWrite("INSERT INTO prt_child_opening")
	other, _ := childCloseParticipant(ctx, t, r, gate)
	settled := make(chan struct {
		opening repository.ChildOpening
		err     error
	}, 1)
	go func() {
		opening, err := other.StoreChildContinuousCollection(ctx, key, continuous)
		settled <- struct {
			opening repository.ChildOpening
			err     error
		}{opening, err}
	}()
	gate.wait(ctx, t)
	opening := continuous.Opening
	opening.Attempt = attempt
	durable, err := r.CloseChildAttempt(ctx, key, opening, total, repository.ChildJoinProof{}, progressSession())
	require.NoError(t, err)
	close(gate.resume)
	select {
	case result := <-settled:
		require.NoError(t, result.err)
		require.Equal(t, durable, result.opening)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	requireChildProgressRows(t, r, key, 1, 2, 1, 0, 1)
}
