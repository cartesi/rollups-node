// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// The shared Authority/Quorum writer must preserve the durable IP prefix,
// including when publication commits while the foreclosure write waits.
func TestClaimerForeclosureDrainPreservesConcurrentPublication(t *testing.T) {
	for _, wait := range []bool{false, true} {
		name := "publication before drain"
		if wait {
			name = "publication while drain waits"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			r := newEpochPublicationRepository(t).(*PostgresRepository)
			app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_Authority).Create(ctx, t, r)
			selected := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
				WithBlocks(0, 9).WithInputBounds(0, 1).Build()
			input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
			require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{selected: {input}}, 10))
			require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
				EpochIndex: selected.Index, InputIndex: input.Index, Status: model.InputCompletionStatus_Accepted,
				StateProof: *repotest.DummyStateProof(), Outputs: [][]byte{[]byte("output")},
			}))
			require.Equal(t, model.EpochStatus_Closed, selected.Status)
			request := prepareForeclosureFixture(t, r, app, 20)
			proof := repotest.SnapshotStateProof(ctx, t, r, app.Name, selected.InputIndexUpperBound)
			if wait {
				publishWhileDrainWaits(ctx, t, r, app, selected, proof, request)
			} else {
				require.NoError(t, r.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, selected.Index, proof,
					repotest.SnapshotBoundary(selected.InputIndexUpperBound)))
				result, err := r.MarkForeclosedEpochs(ctx, request)
				require.NoError(t, err)
				require.EqualValues(t, 1, result.Changed)
			}
			stored, err := r.GetEpoch(ctx, app.Name, selected.Index)
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
			require.True(t, stored.Foreclosed)
			require.NotNil(t, stored.MachineHash)
			require.Equal(t, proof.MachineHash, *stored.MachineHash)
			current, err := r.GetApplication(ctx, app.Name)
			require.NoError(t, err)
			require.True(t, current.Enabled, "flagging preserves the operator enable state")
			require.Equal(t, model.ApplicationStatus_OK, current.Status)

		})
	}
}

func publishWhileDrainWaits(
	ctx context.Context, t *testing.T, r *PostgresRepository, app *model.Application, epoch *model.Epoch, proof *model.StateProof,
	request repository.ForeclosureRequest,
) {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	control, err := pgx.Connect(ctx, endpoint)
	require.NoError(t, err)
	defer func() { _ = control.Close(context.Background()) }()
	tx, err := control.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(tx)
	var appID int64
	require.NoError(t, tx.QueryRow(ctx, "SELECT id FROM application WHERE id=$1 FOR NO KEY UPDATE", app.ID).Scan(&appID))
	var locked uint64
	require.NoError(t, tx.QueryRow(ctx, "SELECT index FROM epoch WHERE application_id=$1 AND index=$2 FOR UPDATE",
		app.ID, epoch.Index).Scan(&locked))
	result := make(chan error, 1)
	go func() { _, err := r.MarkForeclosedEpochs(ctx, request); result <- err }()
	require.Eventually(t, func() bool {
		var waiting bool
		queryErr := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
 WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, control.PgConn().PID()).Scan(&waiting)
		return queryErr == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	// Execute the production publication's atomic status/proof write inside the
	// held transaction. The drain began on CLOSED and must preserve the published evidence after IP commits.
	_, err = tx.Exec(ctx, `UPDATE epoch SET status='INPUTS_PROCESSED',machine_hash=$3,
 tx_buffer_data_block=$4,tx_buffer_proof=$5,iflags_y_data_block=$6,iflags_y_proof=$7,
 htif_tohost_data_block=$8,htif_tohost_proof=$9 WHERE application_id=$1 AND index=$2`, app.ID, epoch.Index,
		proof.MachineHash[:], proof.TxBufferDataBlock[:], encodeSiblings(proof.TxBufferProof), proof.IflagsYDataBlock[:],
		encodeSiblings(proof.IflagsYProof), proof.HtifTohostDataBlock[:], encodeSiblings(proof.HtifTohostProof))
	require.NoError(t, err)
	boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
	require.NoError(t, registerSnapshot(ctx, tx, app.ID, boundary.Position, boundary.URI, proof.MachineHash))
	require.NoError(t, tx.Commit(ctx))
	select {
	case err = <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("drain did not return after publication committed:", ctx.Err())
	}
}
