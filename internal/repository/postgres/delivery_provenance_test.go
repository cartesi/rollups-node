// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestDeliveryProvenanceAndRegistrationDoNotWaitForApplicationLock(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	signer := repotest.UniqueAddress()
	registerDeliveryTest(t, r, signer)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).
		WithEnabled(false).Create(t.Context(), t, r)
	gate, err := r.db.Begin(t.Context())
	require.NoError(t, err)
	defer rollbackDeliveryTx(gate)
	stmt := table.Application.SELECT(table.Application.ID).WHERE(table.Application.ID.EQ(postgres.Int64(app.ID))).FOR(postgres.UPDATE())
	query, args := stmt.Sql()
	_, err = gate.Exec(t.Context(), query, args...)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	require.NoError(t, r.CheckSubmitterProvenance(ctx, deliveryPRTKey))
	_, err = r.RegisterSubmitter(ctx, deliveryPRTKey, config.PersistentSubmitterConfig{
		DefaultBlock: model.DefaultBlock_Finalized, ChainID: 1,
		ClaimSubmissionEnabled: true, ResolvedSignerAddress: signer,
	})
	require.NoError(t, err, "startup registration must no longer share application-deletion locks")
}

func TestDeliveryClaimEvidenceRequiresExistingProvenance(t *testing.T) {
	for _, name := range []string{"lost result", "uncomputed stage", "covered empty range", "foreclosed epoch"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r := newEpochPublicationRepository(t).(*PostgresRepository)
			_, err := r.RegisterObserver(ctx, deliveryObserverKey, config.PersistentChainConfig{
				DefaultBlock: model.DefaultBlock_Finalized, ChainID: 1,
			})
			require.NoError(t, err)
			app := repotest.NewApplicationBuilder().Create(ctx, t, r)
			epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).Build()
			require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {}}, 10))
			switch name {
			case "lost result":
				repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, model.EpochStatus_ClaimLost)
			case "uncomputed stage":
				stage := repository.EpochEvent{Block: 10, TransactionHash: repotest.UniqueHash()}
				require.NoError(t, r.StoreClaimFacts(ctx, app.ID, 0, 10, []repository.ClaimFact{
					{WindowEnd: 9, Machine: repotest.UniqueHash(), Outputs: repotest.UniqueHash(), Stage: &stage},
				}))
				stored, err := r.GetEpoch(ctx, app.Name, epoch.Index)
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_Closed, stored.Status)
				require.Equal(t, &stage.TransactionHash, stored.StagedTransactionHash)
			case "covered empty range":
				require.NoError(t, r.StoreClaimFacts(ctx, app.ID, 0, 10, nil))
			case "foreclosed epoch":
				// Model a restored database whose claim role record is missing.
				_, err := r.db.Exec(ctx, "UPDATE epoch SET foreclosed=true WHERE application_id=$1 AND index=$2", app.ID, epoch.Index)
				require.NoError(t, err)
			}
			_, err = r.RegisterSubmitter(ctx, deliveryClaimerKey, config.PersistentSubmitterConfig{
				DefaultBlock: model.DefaultBlock_Finalized, ChainID: 1,
				ClaimSubmissionEnabled: true, ResolvedSignerAddress: repotest.UniqueAddress(),
			})
			require.ErrorContains(t, err, "provenance is absent")
		})
	}
}

func TestDeliveryDeletionBoundsLockWaitWithoutLeakingSetting(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithEnabled(false).Create(t.Context(), t, r)
	var defaultTimeout string
	require.NoError(t, r.db.QueryRow(t.Context(), "SHOW lock_timeout").Scan(&defaultTimeout))
	locker, err := r.db.Begin(t.Context())
	require.NoError(t, err)
	defer rollbackDeliveryTx(locker)
	stmt := table.Application.SELECT(table.Application.ID).WHERE(table.Application.ID.EQ(postgres.Int64(app.ID))).
		FOR(postgres.UPDATE())
	query, args := stmt.Sql()
	_, err = locker.Exec(t.Context(), query, args...)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err = r.DeleteApplication(ctx, app.ID)
	var pgError *pgconn.PgError
	require.ErrorAs(t, err, &pgError)
	require.Equal(t, "55P03", pgError.Code)
	require.NoError(t, ctx.Err(), "server lock timeout must precede the caller deadline")
	var afterTimeout string
	require.NoError(t, r.db.QueryRow(t.Context(), "SHOW lock_timeout").Scan(&afterTimeout))
	require.Equal(t, defaultTimeout, afterTimeout, "SET LOCAL must not alter subsequent pool users")
	require.NoError(t, locker.Rollback(t.Context()))
	require.NoError(t, r.DeleteApplication(t.Context(), app.ID))
}
