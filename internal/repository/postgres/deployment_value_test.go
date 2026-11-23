// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

func TestAssessedCorruptionRequiresExactCurrentRuntime(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, repo)
	admitted := repotest.VerifyDeploymentFixture(ctx, t, repo, app, 11)
	actual, _, err := repository.LoadAdvancerMachineIdentity(ctx, repo)
	require.NoError(t, err)
	actual.MarchID++
	_, err = repo.StoreAdvancerMachineIdentity(ctx, actual)
	require.NoError(t, err)
	require.ErrorIs(t, repo.MarkAssessedPRTCorrupted(ctx, *admitted, "contrary epoch result"), repository.ErrNoUpdate)
	unchanged, err := repo.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, unchanged.Status)

	admitted = repotest.VerifyDeploymentFixture(ctx, t, repo, app, 12)
	require.NoError(t, repo.StoreDisputeDeploymentVerification(ctx, repository.DisputeDeploymentVerification{
		DeploymentAssessment: *admitted, Result: model.VerificationMismatch, Cause: new("marchid"), Block: 13,
	}))
	require.ErrorIs(t, repo.MarkAssessedPRTCorrupted(ctx, *admitted, "contrary epoch result"), repository.ErrNoUpdate)
	unchanged, err = repo.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, unchanged.Status)
	admitted = repotest.VerifyDeploymentFixture(ctx, t, repo, app, 14)
	require.NoError(t, repo.MarkAssessedPRTCorrupted(ctx, *admitted, "contrary epoch result"))
	changed, err := repo.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Corrupted, changed.Status)
	require.Equal(t, new("contrary epoch result"), changed.Reason)
}
