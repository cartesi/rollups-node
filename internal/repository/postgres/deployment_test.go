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
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestDeploymentVerificationConditionalWriteAndProjection(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	admission := repotest.VerifyDeploymentFixture(ctx, t, r, app, 9)
	mismatch := repository.DisputeDeploymentVerification{
		DeploymentAssessment: *admission, Block: 11, Result: model.VerificationMismatch, Cause: new("marchid"),
	}
	wrong := mismatch
	wrong.Identity.ApplicationAddress = repotest.UniqueAddress()
	require.ErrorIs(t, r.StoreDisputeDeploymentVerification(ctx, wrong), repository.ErrNoUpdate)
	wrong = mismatch
	wrong.MachineIdentity = []byte(`{"marchid":42}`)
	require.ErrorIs(t, r.StoreDisputeDeploymentVerification(ctx, wrong), repository.ErrNoUpdate)
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, mismatch))
	require.NoError(t, r.UpdateApplicationEnabled(ctx, app.ID, false))
	_, err := r.db.Exec(ctx, `INSERT INTO application_verification (application_id, kind, result, cause, block_number, node_version)
		VALUES ($1, 'REGISTRATION', 'MISMATCH', 'input_box', 12, 'test')`, app.ID)
	require.NoError(t, err)

	got, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.Equal(t, model.ApplicationStatus_OK, got.Status)
	want := model.ApplicationVerifications{
		Registration: &model.ApplicationVerification{
			Result: model.VerificationMismatch, Cause: new("input_box"), Block: hexutil.Uint64(12),
		},
		DisputeDeployment: &model.ApplicationVerification{
			Result: model.VerificationMismatch, Cause: new("marchid"), Block: hexutil.Uint64(11),
		},
	}
	require.Equal(t, want, got.Verification)
	page, count, err := r.ListApplications(ctx, repository.ApplicationFilter{}, repository.Pagination{Limit: 1}, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, page, 1)
	require.Equal(t, want, page[0].Verification)
}

func TestVerificationConstraintAndDeletion(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	admission := repotest.VerifyDeploymentFixture(ctx, t, r, app, 9)
	req := repository.DisputeDeploymentVerification{
		DeploymentAssessment: *admission, Block: 11, Result: model.VerificationMismatch,
	}
	for _, cause := range []*string{nil, new(" ")} {
		req.Cause = cause
		var pgErr *pgconn.PgError
		require.ErrorAs(t, r.StoreDisputeDeploymentVerification(ctx, req), &pgErr)
		require.Equal(t, "application_verification_cause_check", pgErr.ConstraintName)
	}
	_, err := r.db.Exec(ctx, "DELETE FROM application WHERE id=$1", app.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, r.db.QueryRow(ctx, "SELECT count(*) FROM application_verification WHERE application_id=$1", app.ID).Scan(&count))
	require.Zero(t, count)
}

func TestVerificationWriterLockTimeoutAndCallerCancellation(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	admission := repotest.VerifyDeploymentFixture(ctx, t, r, app, 9)
	lock, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(lock)
	_, err = lock.Exec(ctx, "SELECT 1 FROM application_verification WHERE application_id=$1 FOR UPDATE", app.ID)
	require.NoError(t, err)
	req := repository.DisputeDeploymentVerification{DeploymentAssessment: *admission, Block: 11, Result: model.VerificationVerified}
	shortCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, r.StoreDisputeDeploymentVerification(shortCtx, req), context.DeadlineExceeded)
	err = r.StoreDisputeDeploymentVerification(ctx, req)
	var pgErr *pgconn.PgError
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "55P03", pgErr.Code)
	require.NoError(t, lock.Rollback(ctx))
	got, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.EqualValues(t, 9, got.Verification.DisputeDeployment.Block)
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, req))
}
