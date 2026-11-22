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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func prepareForeclosureFixture(t *testing.T, r *PostgresRepository, app *model.Application, head uint64) repository.ForeclosureRequest {
	t.Helper()
	ctx := t.Context()
	request := repository.ForeclosureRequest{ApplicationID: app.ID, ObservedBlock: head}
	role := deliveryClaimerKey
	if app.ConsensusType == model.Consensus_PRT {
		role = deliveryPRTKey
		identity := deploymentKey(app)
		state, err := r.GetDeploymentAdmissionState(ctx, identity)
		require.NoError(t, err)
		require.NotNil(t, state)
		request.Deployment, request.ResetGeneration = &identity, state.ResetGeneration
		_, err = r.db.Exec(ctx, "UPDATE application SET last_epoch_check_block=$2,last_input_check_block=$2 WHERE id=$1", app.ID, head)
		require.NoError(t, err)
	} else {
		coverage, err := r.GetEventLastCheckBlock(ctx, app.ID, model.MonitoredEvent_ClaimFacts)
		require.NoError(t, err)
		require.NoError(t, r.CreateEpochsAndInputs(ctx, app, nil, head))
		if coverage < head {
			require.NoError(t, r.StoreClaimFacts(ctx, app.ID, coverage, head, nil))
		}
	}
	for _, key := range []string{deliveryObserverKey, role} {
		require.NoError(t, r.SaveNodeConfigRaw(ctx, key, []byte("{\"DefaultBlock\":\"FINALIZED\"}")))
	}
	require.NoError(t, r.UpdateApplicationForeclosure(ctx, app.ID, head, repotest.UniqueHash(), head))
	return request
}

func deploymentDrainFixture(t *testing.T, computed bool) (
	*PostgresRepository, *model.Application, *model.Epoch, repository.ForeclosureRequest,
) {
	t.Helper()
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app, epoch := seedEpochPublication(t, r)
	_, err := r.db.Exec(t.Context(), "UPDATE epoch SET tournament_address=$3 WHERE application_id=$1 AND index=$2",
		app.ID, epoch.Index, repotest.UniqueAddress().Bytes())
	require.NoError(t, err)
	if computed {
		repotest.AdvanceEpochStatus(t.Context(), t, r, app.Name, epoch, model.EpochStatus_ClaimComputed)
	}
	request := prepareForeclosureFixture(t, r, app, 20)
	stored, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	return r, app, stored, request
}

// Each term of the deployment_admission cause stops the classification: another
// application address, another consensus address, a stale reset generation and
// a confirmed incompatible tier.
func TestForeclosureRejectsIncompatibleOrStaleDeployment(t *testing.T) {
	r, app, epoch, request := deploymentDrainFixture(t, true)
	requireDeploymentWait := func(inadmissible repository.ForeclosureRequest) {
		t.Helper()
		result, err := r.MarkForeclosedEpochs(t.Context(), inadmissible)
		require.NoError(t, err)
		require.Equal(t, repository.ForeclosureDeployment, result.WaitCause)
		require.Zero(t, result.Changed)
	}
	key := *request.Deployment
	otherApplication, otherConsensus, stale := request, request, request
	otherApplication.Deployment = &repository.DeploymentIdentity{ApplicationID: app.ID,
		ApplicationAddress: repotest.UniqueAddress(), ConsensusAddress: app.IConsensusAddress}
	otherConsensus.Deployment = &repository.DeploymentIdentity{ApplicationID: app.ID,
		ApplicationAddress: app.IApplicationAddress, ConsensusAddress: repotest.UniqueAddress()}
	stale.ResetGeneration++
	for _, inadmissible := range []repository.ForeclosureRequest{otherApplication, otherConsensus, stale} {
		requireDeploymentWait(inadmissible)
	}
	deploymentRestrict(t, r, key, request.ResetGeneration, model.DeploymentTierGeneration, "confirmed incompatible")
	requireDeploymentWait(request)
	after, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, epoch, after)
}

func waitDeploymentEpochBlocker(t *testing.T, r *PostgresRepository, pid uint32) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := r.db.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting)
		return err == nil && waiting
	}, time.Second, 10*time.Millisecond)
}

func TestForeclosureEpochWaitIsBoundedAndRetainsPGCause(t *testing.T) {
	r, app, epoch, request := deploymentDrainFixture(t, true)
	lock, err := r.db.Begin(t.Context())
	require.NoError(t, err)
	defer rollbackDeliveryTx(lock)
	_, err = lock.Exec(t.Context(), `SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2 FOR UPDATE`, app.ID, epoch.Index)
	require.NoError(t, err)
	started := time.Now()
	_, err = r.MarkForeclosedEpochs(t.Context(), request)
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	var pgError *pgconn.PgError
	require.ErrorAs(t, err, &pgError)
	require.Equal(t, "55P03", pgError.Code)
	require.Less(t, time.Since(started), 5*time.Second)
	require.NoError(t, lock.Rollback(t.Context()))
	result, err := r.MarkForeclosedEpochs(t.Context(), request)
	require.NoError(t, err, "a bounded failed acquisition must release its transaction")
	require.EqualValues(t, 1, result.Changed)
}

func TestForeclosureDeferredCommitFailurePreservesEpoch(t *testing.T) {
	r, app, epoch, request := deploymentDrainFixture(t, true)
	_, err := r.db.Exec(t.Context(), `CREATE FUNCTION reject_deployment_drain_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.foreclosed THEN RAISE EXCEPTION 'test drain commit rejection'; END IF;
			RETURN NEW;
		END $$;
		CREATE CONSTRAINT TRIGGER reject_deployment_drain_commit AFTER UPDATE ON epoch
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_deployment_drain_commit()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := r.db.Exec(context.Background(), `DROP TRIGGER IF EXISTS reject_deployment_drain_commit ON epoch;
			DROP FUNCTION IF EXISTS reject_deployment_drain_commit()`)
		require.NoError(t, err)
	})
	result, err := r.MarkForeclosedEpochs(t.Context(), request)
	require.Empty(t, result)
	require.ErrorContains(t, err, "test drain commit rejection")
	require.NotErrorIs(t, err, repository.ErrNoUpdate)
	current, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, epoch, current)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, r.EnableApplicationAndResetDeployment(ctx, app.ID, false))
}

func TestForeclosureSnapshotDoesNotBlockDeploymentReset(t *testing.T) {
	r, app, epoch, request := deploymentDrainFixture(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	endpoint, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	control, err := pgx.Connect(ctx, endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, control.Close(context.Background())) })
	lock, err := control.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(lock)
	_, err = lock.Exec(ctx, "SELECT 1 FROM epoch WHERE application_id=$1 AND index=$2 FOR UPDATE", app.ID, epoch.Index)
	require.NoError(t, err)

	type outcome struct {
		result repository.ForeclosureResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := r.MarkForeclosedEpochs(ctx, request)
		done <- outcome{result, err}
	}()
	waitDeploymentEpochBlocker(t, r, control.PgConn().PID())
	resetCtx, stopReset := context.WithTimeout(ctx, time.Second)
	defer stopReset()
	require.NoError(t, r.EnableApplicationAndResetDeployment(resetCtx, app.ID, false),
		"waiting on the epoch acquires neither application nor deployment-control lock")
	require.NoError(t, lock.Commit(ctx))
	first := <-done
	require.NoError(t, first.err)
	require.True(t, first.result.Ready, "the started statement keeps its prior coherent observation")
	require.EqualValues(t, 1, first.result.Changed)
	after, err := r.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.True(t, after.Foreclosed)

	retry, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.False(t, retry.Ready, "a new statement observes the reset and disable")
	require.Zero(t, retry.Changed)
}
