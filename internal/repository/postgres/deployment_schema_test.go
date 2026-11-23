// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestSchemaSeparatesVerificationKindsAndRejectsDuplicates(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(t.Context(), t, repo)
	const insert = `INSERT INTO application_verification
		(application_id, kind, result, cause, block_number, node_version) VALUES ($1, $2, 'MISMATCH', 'link', 7, 'test')`
	for _, kind := range []string{"REGISTRATION", "DISPUTE_DEPLOYMENT"} {
		_, err := repo.db.Exec(t.Context(), insert, app.ID, kind)
		require.NoError(t, err)
		_, err = repo.db.Exec(t.Context(), insert, app.ID, kind)
		var duplicate *pgconn.PgError
		require.ErrorAs(t, err, &duplicate)
		require.Equal(t, "application_verification_pkey", duplicate.ConstraintName)
	}
	_, err := repo.db.Exec(t.Context(), insert, app.ID, "UNKNOWN")
	var invalid *pgconn.PgError
	require.ErrorAs(t, err, &invalid)
	require.Equal(t, "22P02", invalid.Code)
}
