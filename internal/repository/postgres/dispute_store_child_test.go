// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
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

func publishChildForArtifactTest(t *testing.T, r *PostgresRepository, key repository.ChildOpeningKey) repository.ChildOpening {
	t.Helper()
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	collection.JoinProof[1] = repotest.UniqueHash()
	require.NoError(t, storeTestChildCollection(t.Context(), r, key, collection))
	opening, err := r.GetChildOpening(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, opening)
	return *opening
}

// Only the fixture bypasses FK triggers to represent loss of the parent.
// Production code executes after the transaction restores the session role.
func removeChildAttemptInFixture(t *testing.T, r *PostgresRepository, key repository.ChildOpeningKey, attempt int32) {
	t.Helper()
	ctx := t.Context()
	tx, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(tx)
	_, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica")
	require.NoError(t, err)
	const remove = `DELETE FROM prt_child_attempt
        WHERE (application_id,epoch_index,base_cycle,attempt)=($1,$2::text::uint64,$3::text::uint256,$4)`
	tag, err := tx.Exec(ctx, remove, childScalarArgs(key, attempt)...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	require.NoError(t, tx.Commit(ctx))
}

func requireChildMetadataMissing(t *testing.T, err error, key repository.ChildOpeningKey, attempts ...int32) {
	t.Helper()
	require.ErrorIs(t, err, repository.ErrChildAttemptMetadataMissing)
	require.NotErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	var metadata *repository.ChildAttemptMetadataMissingError
	require.ErrorAs(t, err, &metadata)
	require.Equal(t, key, metadata.Key)
	require.Equal(t, attempts, metadata.Attempts)
}

func TestInsertChildAttemptWithholdsOnOrphanedOrdinal(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	for i := range 3 {
		facts, session := progressFacts(), progressSession()
		attempt, err := r.StoreChildProgress(ctx, key, facts, 0, session, progressChunks(session, 1), 2)
		require.NoError(t, err)
		require.EqualValues(t, i+1, attempt)
		if i == 1 {
			conflict := progressChunks(session, 1)
			_, err = r.StoreChildProgress(ctx, key, facts, attempt, session, conflict, 2)
			require.ErrorIs(t, err, repository.ErrChildChunkConflict)
		}
	}
	require.NoError(t, r.CheckChildAttemptCreation(ctx, key))
	// Keep a chunk of ordinal 2 without its producing session. Keep only
	// the session of ordinal 3. Ordinal 1 remains valid and below the gate.
	tx, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(tx)
	_, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "DELETE FROM prt_child_session WHERE application_id=$1 AND attempt=2", key.ApplicationID)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "DELETE FROM prt_child_period_chunk WHERE application_id=$1 AND attempt=3", key.ApplicationID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	removeChildAttemptInFixture(t, r, key, 2)
	removeChildAttemptInFixture(t, r, key, 3)

	requireChildMetadataMissing(t, r.CheckChildAttemptCreation(ctx, key), key, 2, 3)
	facts, session := progressFacts(), progressSession()
	_, err = r.StoreChildProgress(ctx, key, facts, 0, session, progressChunks(session, 1), 2)
	requireChildMetadataMissing(t, err, key, 2, 3)
	collection := newChildCollection(facts.InitialHash, facts.FinalStateHash)
	requireChildMetadataMissing(t, storeTestChildCollection(ctx, r, key, collection), key, 2, 3)

	requireChildProgressRows(t, r, key, 1, 2, 0, 0, 0)
	neighbor := key
	neighbor.BaseCycle = model.Uint256{}
	require.NoError(t, r.CheckChildAttemptCreation(ctx, neighbor))
	_, err = r.StoreChildProgress(ctx, neighbor, facts, 0, session, progressChunks(session, 1), 2)
	require.NoError(t, err)
}

func TestInsertChildAttemptCreationRaceIsNotMetadataLoss(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	winner, winnerPID := childCloseParticipant(ctx, t, r, nil)
	loser, loserPID := childCloseParticipant(ctx, t, r, nil)
	first, err := winner.beginChildWrite(ctx, key)
	require.NoError(t, err)
	defer first.rollback()
	second, err := loser.beginChildWrite(ctx, key)
	require.NoError(t, err)
	defer second.rollback()

	facts, session := progressFacts(), progressSession()
	n, _, err := insertChildAttempt(first.ctx, first, key, facts, "INCREMENTAL")
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.NoError(t, insertNewChildSession(first.ctx, first, key, n, session))
	_, _, err = writeChildChunkRange(first.ctx, first, key, n, 0, progressChunks(session, 1), session.ID)
	require.NoError(t, err)

	otherFacts := progressFacts()
	result := make(chan error, 1)
	go func() {
		n, _, err := insertChildAttempt(second.ctx, second, key, otherFacts, "INCREMENTAL")
		if err == nil && n != 0 {
			err = fmt.Errorf("conflicting INSERT returned %d, want zero", n)
		}
		result <- err
	}()
	requireChildBackendBlocked(ctx, t, r, loserPID, winnerPID, "INSERT INTO prt_child_attempt")
	require.NoError(t, first.Commit(first.ctx))
	require.NoError(t, childWriteResult(ctx, t, result))
	n, _, err = insertChildAttempt(second.ctx, second, key, otherFacts, "INCREMENTAL")
	require.NoError(t, err)
	require.EqualValues(t, 2, n, "a fresh READ COMMITTED snapshot sees the winner's attempt and children together")
}

// A trigger that skips each new attempt row gives an INSERT conflict with no
// winner, as an index entry whose row is gone does. A second conflict at the
// same ordinal ends both creation loops before the deadline. The error names
// that ordinal: attempt 1 is stored, so both paths try attempt 2.
func TestInsertChildAttemptRepeatedConflictIsMetadataLoss(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := progressSession()
	attempt, err := r.StoreChildProgress(ctx, key, progressFacts(), 0, first, progressChunks(first, 1), 2)
	require.NoError(t, err)
	require.EqualValues(t, 1, attempt)
	testChildInsertTrigger(t, r, "prt_child_attempt", "RETURN NULL;")

	facts, session := progressFacts(), progressSession()
	_, err = r.StoreChildProgress(ctx, key, facts, 0, session, progressChunks(session, 1), 2)
	requireChildMetadataMissing(t, err, key, 2)
	require.NoError(t, ctx.Err(), "the incremental path must not wait for the deadline")

	collection := newChildCollection(facts.InitialHash, facts.FinalStateHash)
	producer := progressSession()
	collection.Sessions, collection.Chunks = []repository.ChildSession{producer}, progressChunks(producer, 2)
	_, err = r.StoreChildContinuousCollection(ctx, key, collection)
	requireChildMetadataMissing(t, err, key, 2)
	require.NoError(t, ctx.Err(), "the continuous path must not wait for the deadline")
	requireChildProgressRows(t, r, key, 1, 1, 0, 0)
}

func TestPublishedChildWritersWithholdOnMissingAttempt(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	opening := publishChildForArtifactTest(t, r, key)
	require.NoError(t, r.CheckPublishedChildAttempt(ctx, key, opening))
	index := uint64(9)
	producer := progressSession()
	chunks := progressChunks(producer, 3)[2:]

	removeChildAttemptInFixture(t, r, key, opening.Attempt)
	snapshot, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{JoinProof: true})
	require.NoError(t, err)
	require.Equal(t, opening, snapshot.Opening)
	require.Len(t, snapshot.Chunks, 2)
	require.Len(t, snapshot.JoinProof, 640)
	requireChildMetadataMissing(t, r.CheckPublishedChildAttempt(ctx, key, opening), key, opening.Attempt)
	_, err = r.StorePublishedChildChunks(ctx, key, opening, chunks, []repository.ChildSession{producer})
	requireChildMetadataMissing(t, err, key, opening.Attempt)
	_, err = r.StoreOpenedChildPeriod(ctx, key, opening, index, make([]byte, 32))
	requireChildMetadataMissing(t, err, key, opening.Attempt)
	requireChildProgressRows(t, r, key, 0, 2, 1, 0, 1)

	wrong := opening
	wrong.ProofSession = progressSession().ID
	require.ErrorIs(t, r.CheckPublishedChildAttempt(ctx, key, wrong), repository.ErrChildOpeningConflict)
	_, err = r.StorePublishedChildChunks(ctx, key, wrong, chunks, []repository.ChildSession{producer})
	require.ErrorIs(t, err, repository.ErrChildOpeningConflict)
	_, err = r.StoreOpenedChildPeriod(ctx, key, wrong, index, make([]byte, 32))
	require.ErrorIs(t, err, repository.ErrChildOpeningConflict)
}

func TestPublishedChildAttemptQueriesReadHeapIdentity(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	opening := publishChildForArtifactTest(t, r, key)
	tx, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(tx)
	_, err = tx.Exec(ctx, "SET LOCAL enable_seqscan = off; SET LOCAL enable_bitmapscan = off")
	require.NoError(t, err)
	const (
		// The heap identity must be in the filter itself, not only the index condition.
		nextFilter       = `FILTER \(WHERE [^\n]*xmin IS NOT NULL[^\n]*application_id[^\n]*epoch_index[^\n]*base_cycle`
		parentFilter     = nextFilter + `[^\n]*attempt`
		heapFilterPrefix = `Filter: [^\n]*\b(a|prt_child_attempt)\.`
		distinctTuple    = `(\)::(numeric|bytea))? IS DISTINCT FROM`
		attemptFilter    = heapFilterPrefix + "attempt" + distinctTuple
	)
	baseFilters := []string{
		heapFilterPrefix + "application_id" + distinctTuple,
		heapFilterPrefix + "epoch_index" + distinctTuple,
		heapFilterPrefix + "base_cycle" + distinctTuple,
	}
	numberFilters := slices.Concat(baseFilters, []string{attemptFilter})
	factFilters := slices.Concat(baseFilters, []string{
		heapFilterPrefix + "initial_hash" + distinctTuple, heapFilterPrefix + "final_state_hash" + distinctTuple,
		heapFilterPrefix + "mode" + distinctTuple})
	// The runbook statements take psql variables. Give each one a literal.
	digest := "'" + strings.Repeat("0", 64) + "'"
	literals := strings.NewReplacer(":'app_id'", fmt.Sprintf("'%d'", key.ApplicationID),
		":'epoch_index'", "'"+unsignedText(key.EpochIndex)+"'", ":'base_cycle'", "'"+key.BaseCycle.ToBig().String()+"'",
		":'attempt'", fmt.Sprintf("'%d'", opening.Attempt), ":'observed_sha256'", digest, ":'observed_collection_sha256'", digest)
	runbook := func(heading, first, end string) string {
		t.Helper()
		_, statement, ok := strings.Cut(disputeOperatorBlock(t, "## "+heading), "\n"+first)
		require.True(t, ok, "%s: %s", heading, first)
		statement, _, ok = strings.Cut(first+statement, end)
		require.True(t, ok, "%s: end of %s", heading, first)
		statement = literals.Replace(statement)
		require.NotContains(t, statement, ":'", "%s: each psql variable needs a literal", heading)
		return statement
	}
	const (
		siblingsBlock   = "Incorrect siblings before join"
		collectionBlock = "Invalid opening, invalid collection root, or missing proof"
		lockStatement   = "SELECT true AS locked_publication"
		viewStatement   = "CREATE TEMP VIEW dispute_collection_now AS"
		deleteStatement = "DELETE FROM public.prt_child_attempt a"
		gset            = "\n\\gset"
		readView        = "SELECT * FROM pg_temp.dispute_collection_now"
	)
	for _, test := range []struct {
		name, sql string
		filters   []string
		args      []any
		view      string
	}{
		{"next ordinal", childAttemptGuard + " SELECT n FROM next", []string{nextFilter}, childScalarArgs(key), ""},
		{"published parent", countChildAttemptHeap, []string{parentFilter}, childScalarArgs(key, opening.Attempt), ""},
		{"published parent lock", lockChildOpeningAttemptSQL, numberFilters, childScalarArgs(key, opening.Attempt), ""},
		{"published collection digest", publishedChildCollectionDigest, numberFilters, childScalarArgs(key, opening.Attempt), ""},
		{"incremental attempt lookup by facts", childAttemptLookupSQL(0, false), factFilters,
			childScalarArgs(key, opening.InitialHash[:], opening.FinalStateHash[:]), ""},
		{"incremental attempt lock by facts", childAttemptLookupSQL(0, true), factFilters,
			childScalarArgs(key, opening.InitialHash[:], opening.FinalStateHash[:]), ""},
		{"incremental attempt lock by number", childAttemptLookupSQL(opening.Attempt, true),
			slices.Concat(factFilters, []string{attemptFilter}),
			childScalarArgs(key, opening.InitialHash[:], opening.FinalStateHash[:], opening.Attempt), ""},
		{"incremental attempt mark", markChildAttemptSQL, numberFilters,
			append(childKeyArgs(key), opening.Attempt, string(repository.ChildCheckInvalidPrefix), nil), ""},
		{"period writer parent", storeOpenedPeriodSQL, []string{parentFilter},
			childScalarArgs(key, terminalChildEpochStatuses, opening.Attempt, opening.ProofSession.String(),
				opening.Root[:], opening.Left[:], opening.Right[:], opening.InitialHash[:], opening.FinalStateHash[:],
				unsignedText(12), make([]byte, 32)), ""},
		{"continuous orphan check", continuousChildOrphanSQL, factFilters,
			childScalarArgs(key, opening.InitialHash[:], opening.FinalStateHash[:]), ""},
		{"runbook opened period lock", runbook("Incorrect opened period", lockStatement, gset), numberFilters, nil, ""},
		{"runbook published chunk lock", runbook("Incorrect published chunk", lockStatement, gset), numberFilters, nil, ""},
		{"runbook siblings lock", runbook(siblingsBlock, lockStatement, gset), numberFilters, nil, ""},
		{"runbook siblings view", readView, numberFilters, nil, runbook(siblingsBlock, viewStatement, ";")},
		{"runbook siblings delete", runbook(siblingsBlock, deleteStatement, gset), numberFilters, nil,
			runbook(siblingsBlock, viewStatement, ";")},
		{"runbook collection lock", runbook(collectionBlock, lockStatement, gset), numberFilters, nil, ""},
		{"runbook collection view", readView, numberFilters, nil, runbook(collectionBlock, viewStatement, ";")},
		{"runbook collection delete", runbook(collectionBlock, deleteStatement, gset), numberFilters, nil,
			runbook(collectionBlock, viewStatement, ";")},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.view != "" {
				_, err := tx.Exec(ctx, test.view)
				require.NoError(t, err)
				defer func() {
					_, err := tx.Exec(ctx, "DROP VIEW pg_temp.dispute_collection_now")
					require.NoError(t, err)
				}()
			}
			rows, err := tx.Query(ctx, "EXPLAIN (VERBOSE, COSTS OFF) "+test.sql, test.args...)
			require.NoError(t, err)
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			plan := strings.Join(lines, "\n")
			require.Regexp(t, `Index Scan [^\n]+ on public\.prt_child_attempt\b`, plan)
			require.NotRegexp(t, `Index Only Scan [^\n]+ on public\.prt_child_attempt\b`, plan)
			for _, filter := range test.filters {
				require.Regexp(t, filter, plan)
			}
			t.Log(plan)
		})
	}
}

func TestPublishedChildFillPreservesOccupiedChunksAndTheirSessions(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	firstWriter, _ := childCloseParticipant(ctx, t, r, nil)
	secondWriter, _ := childCloseParticipant(ctx, t, r, nil)
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	original := progressSession()
	collection.Sessions, collection.Chunks = []repository.ChildSession{original}, progressChunks(original, 6)
	opening, err := r.StoreChildContinuousCollection(ctx, key, collection)
	require.NoError(t, err)
	_, err = r.db.Exec(ctx, "DELETE FROM prt_child_period_chunk WHERE application_id=$1 AND chunk_index IN (0,1,4,5)", key.ApplicationID)
	require.NoError(t, err)
	wider, err := secondWriter.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.Equal(t, []int32{2, 3}, []int32{wider.Chunks[0].Index, wider.Chunks[1].Index})

	// The two producers see different sets of missing positions. The first
	// fills one whole group of the second and the new hole.
	_, err = r.db.Exec(ctx, "DELETE FROM prt_child_period_chunk WHERE application_id=$1 AND chunk_index=3", key.ApplicationID)
	require.NoError(t, err)
	plan, err := firstWriter.GetPublishedChild(ctx, key, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.Equal(t, collection.Chunks[2:3], plan.Chunks)
	producerA, producerB0, producerB1 := progressSession(), progressSession(), progressSession()
	copyForProducer := func(index int, producer repository.ChildSession) repository.ChildPeriodChunk {
		chunk := collection.Chunks[index]
		chunk.Session, chunk.EndStateHash = producer.ID, repotest.UniqueHash()
		return chunk
	}
	first := []repository.ChildPeriodChunk{
		copyForProducer(0, producerA), copyForProducer(1, producerA), copyForProducer(3, producerA),
	}
	receipts, err := firstWriter.StorePublishedChildChunks(ctx, key, opening, first, []repository.ChildSession{producerA})
	require.NoError(t, err)
	require.Len(t, receipts, 3)

	submitted := []repository.ChildPeriodChunk{
		copyForProducer(0, producerB0), copyForProducer(1, producerB0), copyForProducer(4, producerB1), copyForProducer(5, producerB1),
	}
	sessions := []repository.ChildSession{producerB0, producerB1}
	wrong := append([]repository.ChildPeriodChunk(nil), submitted...)
	wrong[0].Periods = repotest.UniqueHash().Bytes()
	_, err = secondWriter.StorePublishedChildChunks(ctx, key, opening, wrong, sessions)
	require.ErrorIs(t, err, repository.ErrChildChunkConflict)
	requireChildProgressRows(t, r, key, 1, 3, 1, 0, 1, 2, 3)

	receipts, err = secondWriter.StorePublishedChildChunks(ctx, key, opening, submitted, sessions)
	require.NoError(t, err)
	require.Equal(t, []repository.ChildChunkReceipt{
		{Index: 4, Session: producerB1.ID, Digest: repository.ChildChunkDigest(submitted[2])},
		{Index: 5, Session: producerB1.ID, Digest: repository.ChildChunkDigest(submitted[3])},
	}, receipts)
	snapshot, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{Sessions: true})
	require.NoError(t, err)
	require.Equal(t, []repository.ChildPeriodChunk{
		first[0], first[1], collection.Chunks[2], first[2], submitted[2], submitted[3],
	}, snapshot.Chunks)
	require.ElementsMatch(t, []any{original.ID, collection.ProofSession.ID, producerA.ID, producerB1.ID}, snapshot.Sessions)
	receipts, err = secondWriter.StorePublishedChildChunks(ctx, key, opening, submitted, sessions)
	require.NoError(t, err)
	require.Empty(t, receipts, "all the positions are equal and there are no new rows")

	// A session that exists but has no chunks is still not a new producer.
	_, err = r.db.Exec(ctx, "DELETE FROM prt_child_period_chunk WHERE application_id=$1 AND chunk_index=4", key.ApplicationID)
	require.NoError(t, err)
	for _, duplicate := range []repository.ChildSession{collection.ProofSession, producerB1} {
		chunk := copyForProducer(4, duplicate)
		_, err = secondWriter.StorePublishedChildChunks(ctx, key, opening, []repository.ChildPeriodChunk{chunk},
			[]repository.ChildSession{duplicate})
		requireDisputeSchemaError(t, err, "23505", "prt_child_session_pkey")
		requireChildProgressRows(t, r, key, 1, 4, 1, 0, 1, 2, 3, 5)
	}
}

func TestChildOpeningAndProofCommitTogether(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	facts := progressFacts()
	collection := newChildCollection(facts.InitialHash, facts.FinalStateHash)
	tx, err := r.beginChildWrite(ctx, key)
	require.NoError(t, err)
	defer tx.rollback()
	attempt, _, err := insertChildAttempt(tx.ctx, tx, key, facts, "CONTINUOUS")
	require.NoError(t, err)
	require.NoError(t, insertNewChildSession(tx.ctx, tx, key, attempt, collection.ProofSession))
	opening := collection.Opening
	opening.Attempt, opening.ProofSession = attempt, collection.ProofSession.ID
	inserted, err := insertChildOpening(tx.ctx, tx, key, opening)
	require.NoError(t, err)
	require.True(t, inserted, "the check is deferred until the transaction ends")
	err = tx.Commit(tx.ctx)
	requireDisputeSchemaError(t, err, "23514", "prt_child_opening_requires_proof")
	requireChildProgressRows(t, r, key, 0, 0, 0)

	producer := progressSession()
	chunks := progressChunks(producer, 1)
	attempt, err = r.StoreChildProgress(ctx, key, facts, 0, producer, chunks, 1)
	require.NoError(t, err)
	session := progressSession()
	var proof repository.ChildJoinProof
	proof[3] = repotest.UniqueHash()
	opening, err = r.CloseChildAttempt(ctx, key, repository.ChildOpening{
		Attempt: attempt, InitialHash: facts.InitialHash, FinalStateHash: facts.FinalStateHash,
		Root: opening.Root, Left: opening.Left, Right: opening.Right,
	}, 1, proof, session)
	require.NoError(t, err)
	snapshot, err := r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{JoinProof: true, Sessions: true})
	require.NoError(t, err)
	require.Equal(t, session.ID, opening.ProofSession)
	require.Contains(t, snapshot.Sessions, session.ID)
	require.Equal(t, proof[3].Bytes(), snapshot.JoinProof[3*32:4*32])
	_, err = r.db.Exec(ctx, "DELETE FROM prt_child_join_proof WHERE application_id=$1", key.ApplicationID)
	requireDisputeSchemaError(t, err, "23514", "prt_child_opening_requires_proof")
}

func TestDisputeArtifactStoreRejectsBeforeCommit(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())

	// The trigger changes the value PostgreSQL received. RETURNING must
	// detect this before COMMIT, after the opening and its sessions exist.
	testChildInsertTrigger(t, r, "prt_child_join_proof", "NEW.payload := set_byte(NEW.payload,0,1); RETURN NEW;")
	require.ErrorIs(t, storeTestChildCollection(ctx, r, key, collection), repository.ErrChildArtifactTransport)
	requireChildProgressRows(t, r, key, 0, 0, 0)
	_, err := r.db.Exec(ctx, "DROP TRIGGER test_child_transport ON prt_child_join_proof")
	require.NoError(t, err)

	opening := publishChildForArtifactTest(t, r, key)
	producer := progressSession()
	chunks := progressChunks(producer, 4)[2:]
	for _, body := range []string{
		"NEW.periods := set_byte(NEW.periods,0,255-get_byte(NEW.periods,0)); RETURN NEW;",
		"NEW.chunk_index := NEW.chunk_index + 2; RETURN NEW;",
		"IF NEW.chunk_index=2 THEN RETURN NULL; END IF; RETURN NEW;",
		"RETURN NULL;",
	} {
		testChildInsertTrigger(t, r, "prt_child_period_chunk", body)
		receipts, err := r.StorePublishedChildChunks(ctx, key, opening, chunks, []repository.ChildSession{producer})
		require.ErrorIs(t, err, repository.ErrChildArtifactTransport)
		require.Empty(t, receipts)
		requireChildProgressRows(t, r, key, 1, 2, 1, 0, 1)
		_, err = r.db.Exec(ctx, "DROP TRIGGER test_child_transport ON prt_child_period_chunk")
		require.NoError(t, err)
	}

	testChildInsertTrigger(t, r, "prt_opened_child_period", "NEW.payload := set_byte(NEW.payload,0,1); RETURN NEW;")
	payload := make([]byte, 32)
	index := uint64(11)
	_, err = r.StoreOpenedChildPeriod(ctx, key, opening, index, payload)
	require.ErrorIs(t, err, repository.ErrChildArtifactTransport)
	snapshot, period, err := getPublishedChildPeriod(ctx, r, key, index, repository.PublishedChildQuery{})
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Nil(t, period)
	_, err = r.db.Exec(ctx, "DROP TRIGGER test_child_transport ON prt_opened_child_period")
	require.NoError(t, err)
	receipt, err := r.StoreOpenedChildPeriod(ctx, key, opening, index, payload)
	require.NoError(t, err)
	require.Equal(t, repository.ChildPeriodReceipt{Index: index, Digest: sha256.Sum256(payload)}, receipt)
	other := make([]byte, len(payload))
	other[0] = 1
	refused, err := r.StoreOpenedChildPeriod(ctx, key, opening, index, other)
	require.ErrorIs(t, err, repository.ErrDisputeArtifactOccupied)
	require.Empty(t, refused)
	snapshot, period, err = getPublishedChildPeriod(ctx, r, key, index, repository.PublishedChildQuery{
		PeriodDigest: func() *uint64 { return &index },
	})
	require.NoError(t, err)
	require.NoError(t, snapshot.PeriodDigestError)
	require.Equal(t, payload, period)
	require.Equal(t, receipt.Digest[:], snapshot.PeriodDigest)
}

// getPublishedChildPeriod runs query with an Inspect that reads the opened
// period at index through its fetch, which is the path a defense uses.
func getPublishedChildPeriod(
	ctx context.Context, r *PostgresRepository, key repository.ChildOpeningKey, index uint64, query repository.PublishedChildQuery,
) (*repository.PublishedChildSnapshot, []byte, error) {
	var period []byte
	query.Inspect = func(_ *repository.PublishedChildSnapshot, fetch func(uint64) ([]byte, error)) (err error) {
		period, err = fetch(index)
		return err
	}
	snapshot, err := r.GetPublishedChild(ctx, key, query)
	return snapshot, period, err
}

func testChildInsertTrigger(t *testing.T, r *PostgresRepository, table, body string) {
	t.Helper()
	_, err := r.db.Exec(t.Context(), "CREATE OR REPLACE FUNCTION test_child_transport() RETURNS trigger LANGUAGE plpgsql AS $$ "+
		"BEGIN "+body+" END; $$; CREATE TRIGGER test_child_transport BEFORE INSERT ON "+table+
		" FOR EACH ROW EXECUTE FUNCTION test_child_transport()")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := r.db.Exec(context.Background(), "DROP FUNCTION IF EXISTS test_child_transport() CASCADE")
		require.NoError(t, err)
	})
}

func TestDisputeArtifactReadFailureIsolatesKeys(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	ctx := t.Context()
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	producer := progressSession()
	collection.Sessions, collection.Chunks = []repository.ChildSession{producer}, progressChunks(producer, 4)
	opening, err := r.StoreChildContinuousCollection(ctx, key, collection)
	require.NoError(t, err)
	const toast = `SELECT pg_relation_filepath(reltoastrelid) FROM pg_class WHERE oid='prt_child_period_chunk'::regclass`
	var path string
	require.NoError(t, r.db.QueryRow(ctx, toast).Scan(&path))

	// A temporary view gives the private reader a directed error at two
	// positions. The stored rows and the ordinary writer remain untouched.
	cfg := r.db.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, fmt.Sprintf(`
			CREATE TEMP TABLE prt_fault_path (path text);
			CREATE FUNCTION pg_temp.prt_checked_payload(item_index int, payload bytea) RETURNS bytea
			LANGUAGE plpgsql VOLATILE AS $$
			BEGIN
				IF item_index = 1 THEN
					RAISE EXCEPTION USING ERRCODE='XX001', MESSAGE='could not read block 4 in file "%s"';
				END IF;
				IF item_index = 3 THEN
					RAISE EXCEPTION USING ERRCODE='58030', MESSAGE='fixture read I/O failure';
				END IF;
				RETURN payload;
			END $$;
			CREATE TEMP VIEW prt_child_period_chunk AS
				SELECT application_id,epoch_index,base_cycle,attempt,chunk_index,span_root,end_state_hash,session,
				       pg_temp.prt_checked_payload(chunk_index,periods) AS periods
				FROM public.prt_child_period_chunk
		`, path))
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	faulted := &PostgresRepository{db: pool}
	query := repository.PublishedChildQuery{
		ChunkCount: 4,
		Inspect: func(*repository.PublishedChildSnapshot, func(uint64) ([]byte, error)) error {
			t.Error("a partial snapshot cannot reach assembly")
			return nil
		},
	}
	got, err := faulted.GetPublishedChild(ctx, key, query)
	require.Nil(t, got)
	var isolated *repository.ChildChunkReadError
	require.ErrorAs(t, err, &isolated)
	require.Len(t, isolated.Failed, 2)
	require.Empty(t, isolated.Unchecked)
	var relation *repository.DisputeRelationReadError
	require.ErrorAs(t, isolated.Failed[1], &relation)
	require.Equal(t, "t", relation.Kind)
	require.Equal(t, "public.prt_child_period_chunk", relation.Owner)
	var server *pgconn.PgError
	require.ErrorAs(t, isolated.Failed[3], &server)
	require.Equal(t, "58030", server.Code)

	// The extra fault is outside the checked layout of a two-chunk child.
	query.ChunkCount = 2
	got, err = faulted.GetPublishedChild(ctx, key, query)
	require.Nil(t, got)
	require.ErrorAs(t, err, &isolated)
	require.Len(t, isolated.Failed, 1)
	require.Contains(t, isolated.Failed, int32(1))
	require.Empty(t, isolated.Unchecked)

	got, err = r.GetPublishedChild(ctx, key, repository.PublishedChildQuery{
		ChunkDigests: func() []int32 { return []int32{1, 3} },
	})
	require.NoError(t, err)
	require.NoError(t, got.ChunkDigestError)
	require.Equal(t, opening, got.Opening)
	require.Equal(t, collection.Chunks, got.Chunks)
	require.Equal(t, map[int32][sha256.Size]byte{
		1: repository.ChildChunkDigest(collection.Chunks[1]),
		3: repository.ChildChunkDigest(collection.Chunks[3]),
	}, got.ChunkDigests)
}
