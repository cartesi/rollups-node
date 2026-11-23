// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"github.com/cartesi/rollups-node/internal/repository"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestApplicationCreationHasNoVerification(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum, model.Consensus_PRT} {
		app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(t.Context(), t, r)
		stored, err := r.GetApplication(t.Context(), app.Name)
		require.NoError(t, err)
		require.Empty(t, stored.Verification)
	}
}

func TestApplicationCreationRollsBackWhenExecutionParametersFail(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	_, err := r.db.Exec(t.Context(), `ALTER TABLE execution_parameters
		ADD CONSTRAINT params_creation_rejected CHECK (application_id < 0)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := r.db.Exec(context.Background(), `ALTER TABLE execution_parameters DROP CONSTRAINT params_creation_rejected`)
		require.NoError(t, err)
	})
	app := repotest.NewApplicationBuilder().Build()
	_, err = r.CreateApplication(t.Context(), app, repository.ApplicationCreateOptions{})
	var failure *pgconn.PgError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "params_creation_rejected", failure.ConstraintName)
	const applicationTableName = "application"
	for _, table := range []string{applicationTableName, "execution_parameters", "application_verification"} {
		var count uint64
		require.NoError(t, r.db.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count, "control failure must roll back %s", table)
	}
}
