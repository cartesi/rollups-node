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
	wrong.Identity.PRTRootLog2Step = 29
	wrong.MachineIdentity = nil
	require.ErrorIs(t, r.StoreDisputeDeploymentVerification(ctx, wrong), repository.ErrNoUpdate)
	_, err := r.GetDeploymentCompletionState(ctx, wrong.Identity, 0)
	require.ErrorIs(t, err, repository.ErrNoUpdate)
	wrong = mismatch
	wrong.MachineIdentity = []byte(`{"marchid":42}`)
	require.ErrorIs(t, r.StoreDisputeDeploymentVerification(ctx, wrong), repository.ErrNoUpdate)
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, mismatch))
	mismatch.MachineIdentity = nil
	mismatch.Block = 12
	mismatch.Cause = new("unsupported_tournament_table")
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, mismatch))
	require.NoError(t, r.UpdateApplicationEnabled(ctx, app.ID, false))
	require.NoError(t, r.RecordRegistrationMismatch(ctx, repository.NewDaveInputSource(app), 12, "input_box"))

	got, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.False(t, got.Enabled)
	require.Equal(t, model.ApplicationStatus_OK, got.Status)
	want := model.ApplicationVerifications{
		Registration: &model.ApplicationVerification{
			Result: model.VerificationMismatch, Cause: new("input_box"), Block: hexutil.Uint64(12),
		},
		DisputeDeployment: &model.ApplicationVerification{
			Result: model.VerificationMismatch, Cause: mismatch.Cause, Block: hexutil.Uint64(mismatch.Block),
		},
	}
	require.Equal(t, want, got.Verification)
	page, count, err := r.ListApplications(ctx, repository.ApplicationFilter{}, repository.Pagination{Limit: 1}, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, page, 1)
	require.Equal(t, want, page[0].Verification)
}

// The reader records and deletes only the REGISTRATION mismatch record of the
// source that it checked. A source that differs in one field, a source of an
// application that is not PRT, or a missing record, gives ErrNoUpdate and
// changes no record of any application.
func TestRegistrationMismatchWritesRequireTheCheckedSource(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	other := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	admission := repotest.VerifyDeploymentFixture(ctx, t, r, app, 9)
	deployment := &model.ApplicationVerification{Result: model.VerificationMismatch, Cause: new("marchid"), Block: 11}
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, repository.DisputeDeploymentVerification{
		DeploymentAssessment: *admission, Block: 11, Result: deployment.Result, Cause: deployment.Cause,
	}))
	source := repository.NewDaveInputSource(app)
	// requireRecords compares the records of app, and the registration record of other.
	requireRecords := func(registration, otherRegistration *model.ApplicationVerification) {
		t.Helper()
		got, err := r.GetApplication(ctx, app.Name)
		require.NoError(t, err)
		require.Equal(t, model.ApplicationVerifications{Registration: registration, DisputeDeployment: deployment}, got.Verification)
		got, err = r.GetApplication(ctx, other.Name)
		require.NoError(t, err)
		require.Equal(t, otherRegistration, got.Verification.Registration)
	}

	require.ErrorIs(t, r.DeleteRegistrationMismatch(ctx, source), repository.ErrNoUpdate)
	requireRecords(nil, nil)
	require.NoError(t, r.RecordRegistrationMismatch(ctx, source, 12, "consensus_address"))
	require.NoError(t, r.RecordRegistrationMismatch(ctx, repository.NewDaveInputSource(other), 12, "consensus_address"))
	mismatch := &model.ApplicationVerification{Result: model.VerificationMismatch, Cause: new("consensus_address"), Block: 12}
	for _, field := range []struct {
		name   string
		change func(*repository.DaveInputSource)
	}{
		{"application ID", func(s *repository.DaveInputSource) { s.ApplicationID = other.ID }},
		{"application address", func(s *repository.DaveInputSource) { s.ApplicationAddress = repotest.UniqueAddress() }},
		{"Dave consensus address", func(s *repository.DaveInputSource) { s.ConsensusAddress = repotest.UniqueAddress() }},
		{"InputBox address", func(s *repository.DaveInputSource) { s.InputBox = repotest.UniqueAddress() }},
		{"scan floor", func(s *repository.DaveInputSource) { s.ScanFloor++ }},
	} {
		stale := source
		field.change(&stale)
		require.ErrorIs(t, r.RecordRegistrationMismatch(ctx, stale, 13, "input_box"), repository.ErrNoUpdate, field.name)
		require.ErrorIs(t, r.DeleteRegistrationMismatch(ctx, stale), repository.ErrNoUpdate, field.name)
		requireRecords(mismatch, mismatch)
	}
	authority := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_Authority).Create(ctx, t, r)
	require.ErrorIs(t, r.RecordRegistrationMismatch(ctx, repository.NewDaveInputSource(authority), 13, "input_box"),
		repository.ErrNoUpdate)
	got, err := r.GetApplication(ctx, authority.Name)
	require.NoError(t, err)
	require.Nil(t, got.Verification.Registration)
	require.NoError(t, r.DeleteRegistrationMismatch(ctx, source))
	requireRecords(nil, mismatch)
	require.ErrorIs(t, r.DeleteRegistrationMismatch(ctx, source), repository.ErrNoUpdate)

	// No writer stores a verified registration, but the schema permits it: it stays.
	_, err = r.db.Exec(ctx, `INSERT INTO application_verification (application_id, kind, result, block_number, node_version)
		VALUES ($1, 'REGISTRATION', 'VERIFIED', 13, 'test')`, app.ID)
	require.NoError(t, err)
	require.ErrorIs(t, r.DeleteRegistrationMismatch(ctx, source), repository.ErrNoUpdate)
	requireRecords(&model.ApplicationVerification{Result: model.VerificationVerified, Block: 13}, mismatch)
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
