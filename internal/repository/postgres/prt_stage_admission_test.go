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
	"github.com/stretchr/testify/require"
)

func TestDaveStageAdmissionAfterEpochLockPreservesLocator(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	stage := repository.PRTEpochStage{Event: repository.EpochEvent{
		Block: sealForeclosureBlock - 1, TransactionHash: repotest.UniqueHash(),
	}, Machine: *local.MachineHash, Outputs: *local.TxBufferDataBlock}
	require.NoError(t, r.StorePRTEpochStage(ctx, id, stage))
	before := requireProgressEpoch(t, r, 0)
	require.Equal(t, &stage.Event.Block, before.StagedAtBlock)
	require.Equal(t, &stage.Event.TransactionHash, before.StagedTransactionHash)
	require.Nil(t, before.ChainMachineHash)
	require.Nil(t, before.ChainOutputsRoot)
	require.Equal(t, model.EpochStatus_ClaimComputed, before.Status)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)

	request := repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: sealForeclosureBlock,
		Deployment: base.Deployment, PRTStage: &stage}
	blocker, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(blocker)
	_, err = blocker.Exec(ctx, "SELECT 1 FROM epoch WHERE application_id=$1 AND index=0 FOR UPDATE", id)
	require.NoError(t, err)
	result := make(chan error, 1)
	go func() {
		_, err := r.ReconcileEpochClaim(ctx, request)
		result <- err
	}()
	require.Eventually(t, func() bool {
		if _, err := blocker.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			return false
		}
		var waiting bool
		err := blocker.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM pg_stat_activity WHERE datname=current_database()
			AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting)
		return err == nil && waiting
	}, time.Second, 10*time.Millisecond, "stage reconciliation waits on the epoch row")

	// Publish a deployment mismatch before the blocked stage comparison can proceed.
	require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, repository.DisputeDeploymentVerification{
		DeploymentAssessment: *base.Deployment, Block: sealForeclosureBlock, Result: model.VerificationMismatch,
		Cause: new("marchid"),
	}))
	require.NoError(t, blocker.Commit(ctx))
	select {
	case err := <-result:
		require.ErrorIs(t, err, repository.ErrNoUpdate)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	refused := requireProgressEpoch(t, r, 0)
	require.Equal(t, before.StagedAtBlock, refused.StagedAtBlock)
	require.Equal(t, before.StagedTransactionHash, refused.StagedTransactionHash)
	require.Nil(t, refused.ChainMachineHash)
	require.Nil(t, refused.ChainOutputsRoot)
	require.Equal(t, before.Status, refused.Status)
	after, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, app.Status, after.Status)
	require.Equal(t, app.Reason, after.Reason)

	// After the deployment is verified again, reuse the same locator without another raw write.
	request.ObservedBlock++
	request.Deployment = repotest.VerifyDeploymentFixture(ctx, t, r, after, request.ObservedBlock)
	verdict, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.True(t, verdict.Changed)
	require.Equal(t, model.EpochStatus_ClaimStaged, verdict.Status)
	stored := requireProgressEpoch(t, r, 0)
	require.Equal(t, before.StagedAtBlock, stored.StagedAtBlock)
	require.Equal(t, before.StagedTransactionHash, stored.StagedTransactionHash)
	require.Equal(t, &stage.Machine, stored.ChainMachineHash)
	require.Equal(t, &stage.Outputs, stored.ChainOutputsRoot)
	require.Equal(t, model.EpochStatus_ClaimStaged, stored.Status)
}
