// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func seedChildSweepEpochStatus(t *testing.T, r *PostgresRepository, app *model.Application, epoch *model.Epoch, status model.EpochStatus) {
	t.Helper()
	ctx := t.Context()
	switch status {
	case model.EpochStatus_Open, model.EpochStatus_Closed, model.EpochStatus_InputsProcessed,
		model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimAccepted:
		repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, status)
		return
	case model.EpochStatus_ClaimSubmitted, model.EpochStatus_ClaimWon, model.EpochStatus_ClaimStaged,
		model.EpochStatus_ClaimLost, model.EpochStatus_ClaimNoWinner:
		repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, model.EpochStatus_ClaimComputed)
	}
	// Give each verdict the evidence required by the real epoch constraints.
	_, err := r.db.Exec(ctx, `UPDATE epoch SET status=$2::text::"EpochStatus",
        submitted_at_block=CASE WHEN $2::text='CLAIM_SUBMITTED' THEN 10 END,
        submitted_transaction_hash=CASE WHEN $2::text='CLAIM_SUBMITTED' THEN $3::bytea END,
        staged_at_block=CASE WHEN $2::text='CLAIM_STAGED' THEN 10 END,
        staged_transaction_hash=CASE WHEN $2::text='CLAIM_STAGED' THEN $3::bytea END,
        chain_machine_hash=CASE WHEN $2::text='CLAIM_LOST' THEN $3::bytea
                                WHEN $2::text IN ('CLAIM_WON','CLAIM_STAGED') THEN machine_hash END,
        chain_outputs_root=CASE WHEN $2::text='CLAIM_STAGED' THEN tx_buffer_data_block END
        WHERE application_id=$1 AND index=0`, app.ID, status.String(), repotest.UniqueHash().Bytes())
	require.NoError(t, err, "seed status %s", status)
}

// Use the production transition trigger on a temporary copy without the table
// constraints. This separates the status graph from evidence on individual rows.
func childEpochStatusIsAbsorbing(t *testing.T, probe pgx.Tx, key repository.ChildOpeningKey, status model.EpochStatus) bool {
	t.Helper()
	ctx := t.Context()
	_, err := probe.Exec(ctx, "DELETE FROM child_epoch_status_probe")
	require.NoError(t, err)
	tag, err := probe.Exec(ctx, `INSERT INTO child_epoch_status_probe
        SELECT * FROM epoch WHERE application_id=$1 AND index=$2::text::uint64`, key.ApplicationID, unsignedText(key.EpochIndex))
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	// Supply claim evidence so the trigger tests transitions to CLAIM_COMPUTED.
	// Keep any existing evidence so the probe does not exercise its immutability rule.
	_, err = probe.Exec(ctx, `UPDATE child_epoch_status_probe
        SET commitment=COALESCE(commitment,decode(repeat('01',32),'hex')),
            commitment_proof=COALESCE(commitment_proof,ARRAY[decode(repeat('02',32),'hex')])`)
	require.NoError(t, err)
	for _, next := range model.EpochStatusAllValues {
		if next == status {
			continue
		}
		attempt, err := probe.Begin(ctx)
		require.NoError(t, err)
		_, err = attempt.Exec(ctx, "UPDATE child_epoch_status_probe SET status=$1", next.String())
		require.NoError(t, attempt.Rollback(ctx))
		if err == nil {
			return false
		}
		requireDisputeSchemaError(t, err, "P0001", "")
		require.ErrorContains(t, err, "invalid epoch status transition")
	}
	return true
}

func TestChildCollectionScopeAndTerminalStatuses(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	type storedChild struct {
		key     repository.ChildOpeningKey
		status  model.EpochStatus
		enabled bool
	}
	var stored []storedChild
	seed := func(status model.EpochStatus, enabled, foreclosed bool) repository.ChildOpeningKey {
		app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
		epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).Build()
		if status == model.EpochStatus_Open {
			epoch.Status = status
		}
		require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {}}, 100))
		key := repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: epoch.Index}
		require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
		seedChildSweepEpochStatus(t, r, app, epoch, status)
		if foreclosed {
			_, err := r.db.Exec(ctx, "UPDATE epoch SET foreclosed=true WHERE application_id=$1 AND index=0", app.ID)
			require.NoError(t, err)
		}
		if !enabled {
			require.NoError(t, r.UpdateApplicationEnabled(ctx, app.ID, false))
		}
		stored = append(stored, storedChild{key, status, enabled})
		return key
	}
	for _, status := range model.EpochStatusAllValues {
		key := seed(status, true, false)
		if status == model.EpochStatus_ClaimAccepted {
			// Put a live collection in the successor already created by the accepted
			// fixture. A sweep scoped only to application ID would delete it too.
			key.EpochIndex++
			require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
			stored = append(stored, storedChild{key, model.EpochStatus_Closed, true})
		}
	}
	seed(model.EpochStatus_ClaimStaged, true, true)
	disabled := seed(model.EpochStatus_ClaimNoWinner, false, false)

	probe, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(probe)
	_, err = probe.Exec(ctx, `CREATE TEMP TABLE child_epoch_status_probe ON COMMIT DROP AS SELECT * FROM epoch WITH NO DATA;
        CREATE TRIGGER probe_epoch_status BEFORE UPDATE OF status ON child_epoch_status_probe
        FOR EACH ROW EXECUTE FUNCTION enforce_epoch_status_transition()`)
	require.NoError(t, err)
	wantDeleted := make(map[repository.ChildOpeningKey]bool)
	wantCounts := make(map[int64]int64)
	for _, entry := range stored {
		absorbing := childEpochStatusIsAbsorbing(t, probe, entry.key, entry.status)
		got, err := r.GetPublishedChild(ctx, entry.key, repository.PublishedChildQuery{})
		if absorbing {
			require.ErrorIs(t, err, repository.ErrChildEpochTerminal, entry.status)
			require.Nil(t, got)
			require.ErrorIs(t, storeTestChildCollection(ctx, r, entry.key, collection), repository.ErrChildEpochTerminal, entry.status)
			if entry.enabled {
				wantDeleted[entry.key] = true
				wantCounts[entry.key.ApplicationID] += int64(len(collection.Chunks)) + 1 // The join proof also expires.
			}
		} else {
			require.NoError(t, err, entry.status)
			requireStoredChildCollection(t, collection, got)
			require.NoError(t, storeTestChildCollection(ctx, r, entry.key, collection), entry.status)
		}
	}
	require.NoError(t, probe.Commit(ctx))
	require.Len(t, wantDeleted, 3)
	deleted, err := r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	require.Equal(t, wantCounts, deleted)
	for _, entry := range stored {
		opening, err := r.GetChildOpening(ctx, entry.key)
		require.NoError(t, err)
		requireChildOpeningResult(t, collection.Opening, opening)
		count := childChunkCount(ctx, t, r, entry.key)
		if wantDeleted[entry.key] {
			require.Zero(t, count, entry.status)
		} else {
			require.Equal(t, len(collection.Chunks), count, entry.status)
		}
	}
	deleted, err = r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	require.Empty(t, deleted, "the disabled terminal application is ineligible")
	require.NoError(t, r.UpdateApplicationEnabled(ctx, disabled.ApplicationID, true))
	deleted, err = r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	require.Equal(t, map[int64]int64{disabled.ApplicationID: int64(len(collection.Chunks)) + 1}, deleted)
	require.Zero(t, childChunkCount(ctx, t, r, disabled))

	missing := disabled
	missing.EpochIndex = 100
	require.ErrorIs(t, storeTestChildCollection(ctx, r, missing, collection), repository.ErrNotFound)
	_, err = r.GetPublishedChild(ctx, missing, repository.PublishedChildQuery{})
	require.ErrorIs(t, err, repository.ErrNotFound)
}

func TestChildCollectionSweepBatch(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	type testEpoch struct {
		app   *model.Application
		epoch *model.Epoch
		key   repository.ChildOpeningKey
	}
	createEpoch := func() testEpoch {
		app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
		epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).Build()
		require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {}}, 100))
		return testEpoch{app, epoch, repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: epoch.Index}}
	}
	disabled, live, first, second := createEpoch(), createEpoch(), createEpoch(), createEpoch()
	laterKey := second.key
	cycle, err := model.Uint256FromBig(big.NewInt(1))
	require.NoError(t, err)
	laterKey.BaseCycle = cycle

	collection := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	store := func(key repository.ChildOpeningKey, count int32) {
		value := collection
		value.Chunks = make([]repository.ChildPeriodChunk, count)
		for i := range value.Chunks {
			value.Chunks[i] = collection.Chunks[0]
			value.Chunks[i].Index = int32(i)
		}
		require.NoError(t, storeTestChildCollection(ctx, r, key, value))
	}
	// Insert in reverse key order so the batch cannot rely on heap order.
	store(laterKey, 48)
	store(second.key, 24)
	store(first.key, 96)
	store(live.key, 2)
	store(disabled.key, 2)
	for _, item := range []testEpoch{first, second, disabled} {
		seedChildSweepEpochStatus(t, r, item.app, item.epoch, model.EpochStatus_ClaimNoWinner)
	}
	require.NoError(t, r.UpdateApplicationEnabled(ctx, disabled.app.ID, false))

	removed, err := r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	// The limit takes 96 from the first app, then 24 and 8 at two positions
	// in the second app. The first remaining index at the later position is 8.
	require.Equal(t, map[int64]int64{first.app.ID: 96 + 1, second.app.ID: 32 + 2}, removed)
	require.Zero(t, childChunkCount(ctx, t, r, first.key))
	require.Zero(t, childChunkCount(ctx, t, r, second.key))
	require.Equal(t, 40, childChunkCount(ctx, t, r, laterKey))
	var firstRemaining int32
	require.NoError(t, r.db.QueryRow(ctx, `SELECT min(chunk_index) FROM prt_child_period_chunk
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256`,
		laterKey.ApplicationID, unsignedText(laterKey.EpochIndex), laterKey.BaseCycle.ToBig().String()).Scan(&firstRemaining))
	require.EqualValues(t, 8, firstRemaining)
	require.Equal(t, 2, childChunkCount(ctx, t, r, disabled.key))

	require.NoError(t, r.UpdateApplicationEnabled(ctx, disabled.app.ID, true))
	removed, err = r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	require.Equal(t, map[int64]int64{disabled.app.ID: 2 + 1, second.app.ID: 40}, removed)
	require.Zero(t, childChunkCount(ctx, t, r, laterKey))
	require.Zero(t, childChunkCount(ctx, t, r, disabled.key))
	require.Equal(t, 2, childChunkCount(ctx, t, r, live.key))
	for _, key := range []repository.ChildOpeningKey{disabled.key, live.key, first.key, second.key, laterKey} {
		opening, err := r.GetChildOpening(ctx, key)
		require.NoError(t, err)
		requireChildOpeningResult(t, collection.Opening, opening)
	}
	removed, err = r.SweepChildPeriodChunks(ctx)
	require.NoError(t, err)
	require.Empty(t, removed)
}
