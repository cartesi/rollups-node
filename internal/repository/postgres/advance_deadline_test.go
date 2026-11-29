// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestAdvanceMaximumDeadlineRejectsNegativeInPostgres(t *testing.T) {
	const constraint = "execution_parameters_advance_max_deadline_check"
	ctx := t.Context()
	repo := newEpochPublicationRepository(t)
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	params, err := repo.GetExecutionParameters(ctx, app.ID)
	require.NoError(t, err)
	require.NotNil(t, params)
	original := params.AdvanceMaxDeadline
	params.AdvanceMaxDeadline = -time.Nanosecond

	err = repo.UpdateExecutionParameters(ctx, params)
	var violation *pgconn.PgError
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "23514", violation.Code)
	require.Equal(t, constraint, violation.ConstraintName)

	stored, err := repo.GetExecutionParameters(ctx, app.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, original, stored.AdvanceMaxDeadline)

	rejected := repotest.NewApplicationBuilder().WithExecutionParameters(*params).Build()
	_, err = repo.CreateApplication(ctx, rejected, repository.ApplicationCreateOptions{WithExecutionParameters: true})
	require.ErrorAs(t, err, &violation)
	require.Equal(t, "23514", violation.Code)
	require.Equal(t, constraint, violation.ConstraintName)

	registered, err := repo.GetApplication(ctx, rejected.Name)
	require.NoError(t, err)
	require.Nil(t, registered, "the invalid parameters must roll back registration")
}
