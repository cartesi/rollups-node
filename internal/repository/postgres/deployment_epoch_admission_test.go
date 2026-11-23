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

// Each refusal changes only one condition of the captured assessment.
func checkPRTEpochAdmissionRefusals(t *testing.T, r *PostgresRepository, admission repository.DeploymentAssessment,
	check func(*testing.T),
) {
	t.Helper()
	t.Run("recorded mismatch", func(t *testing.T) {
		ctx := t.Context()
		app, err := r.GetApplication(ctx, admission.Identity.ApplicationAddress.Hex())
		require.NoError(t, err)
		record := app.Verification.DisputeDeployment
		require.NotNil(t, record)
		verified := repository.DisputeDeploymentVerification{
			DeploymentAssessment: admission, Block: uint64(record.Block), Result: model.VerificationVerified,
		}
		mismatch := verified
		mismatch.Result, mismatch.Cause = model.VerificationMismatch, new("marchid")
		require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, mismatch))
		defer func() { require.NoError(t, r.StoreDisputeDeploymentVerification(ctx, verified)) }()

		check(t)
	})
	t.Run("stale measured identity", func(t *testing.T) {
		ctx := t.Context()
		current, _, err := repository.LoadAdvancerMachineIdentity(ctx, r)
		require.NoError(t, err)
		changed := current
		changed.Version++
		_, err = r.StoreAdvancerMachineIdentity(ctx, changed)
		require.NoError(t, err)
		defer func() {
			_, err := r.StoreAdvancerMachineIdentity(ctx, current)
			require.NoError(t, err)
		}()

		check(t)
	})
}

// recordConsensusMismatch stores a consensus_address REGISTRATION mismatch at
// the block of the deployment verification. The PRT service stores the derived
// results of the stored epochs as for any application.
func recordConsensusMismatch(t *testing.T, r *PostgresRepository, admission repository.DeploymentAssessment) {
	t.Helper()
	app, err := r.GetApplication(t.Context(), admission.Identity.ApplicationAddress.Hex())
	require.NoError(t, err)
	record := app.Verification.DisputeDeployment
	require.NotNil(t, record)
	require.Equal(t, model.VerificationVerified, record.Result)
	_, err = r.db.Exec(t.Context(), `INSERT INTO application_verification
		(application_id, kind, result, cause, block_number, node_version)
		VALUES ($1, 'REGISTRATION', 'MISMATCH', 'consensus_address', $2::text::uint64, 'test')`,
		app.ID, unsignedText(uint64(record.Block)))
	require.NoError(t, err)
}

func TestDaveSettlementWritesRequireCurrentDeployment(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	request := seedDaveForeclosure(t, r)
	id, admission := request.ApplicationID, *request.Deployment
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	computeProgressPRTEpoch(t, r, id, 0)
	computed := requireProgressEpoch(t, r, 0)
	acceptance := *seal.Acceptance
	chainMachine, chainOutputs := *computed.MachineHash, *computed.TxBufferDataBlock
	recordConsensusMismatch(t, r, admission)

	t.Run("chosen result", func(t *testing.T) {
		checkPRTEpochAdmissionRefusals(t, r, admission, func(t *testing.T) {
			err := r.StorePRTChosenResult(t.Context(), admission, 0, acceptance, chainMachine, chainOutputs)
			require.ErrorIs(t, err, repository.ErrNoUpdate)
			stored := requireProgressEpoch(t, r, 0)
			require.Nil(t, stored.ChainMachineHash)
			require.Nil(t, stored.ChainOutputsRoot)
			require.Equal(t, &acceptance.TransactionHash, stored.AcceptedTransactionHash)
		})
	})
	require.NoError(t, r.StorePRTChosenResult(ctx, admission, 0, acceptance, chainMachine, chainOutputs))
	chosen := requireProgressEpoch(t, r, 0)
	require.Equal(t, &chainMachine, chosen.ChainMachineHash)
	require.Equal(t, &chainOutputs, chosen.ChainOutputsRoot)

	reconcile := repository.EpochClaimRequest{
		ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock, Deployment: &admission,
	}
	t.Run("reconciliation", func(t *testing.T) {
		checkPRTEpochAdmissionRefusals(t, r, admission, func(t *testing.T) {
			_, err := r.ReconcileEpochClaim(t.Context(), reconcile)
			require.ErrorIs(t, err, repository.ErrNoUpdate)
			require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)
		})
	})
	result, err := r.ReconcileEpochClaim(ctx, reconcile)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.Equal(t, model.EpochStatus_ClaimAccepted, requireProgressEpoch(t, r, 0).Status)

	t.Run("submission", func(t *testing.T) {
		event := repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}
		checkPRTEpochAdmissionRefusals(t, r, admission, func(t *testing.T) {
			err := r.StoreEpochSubmission(t.Context(), id, 0, event, &admission)
			require.ErrorIs(t, err, repository.ErrNoUpdate)
			stored := requireProgressEpoch(t, r, 0)
			require.Nil(t, stored.SubmittedAtBlock)
			require.Nil(t, stored.SubmittedTransactionHash)
		})
		require.NoError(t, r.StoreEpochSubmission(t.Context(), id, 0, event, &admission))
		stored := requireProgressEpoch(t, r, 0)
		require.Equal(t, &event.Block, stored.SubmittedAtBlock)
		require.Equal(t, &event.TransactionHash, stored.SubmittedTransactionHash)
		require.Equal(t, &acceptance.TransactionHash, stored.AcceptedTransactionHash)
	})
}

func TestDaveRootObservationContinuesWhileDeploymentBlocksTheResult(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	request := seedDaveForeclosure(t, r)
	id, admission := request.ApplicationID, *request.Deployment
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r), nil, sealForeclosureBlock))
	recordConsensusMismatch(t, r, admission)
	t.Run("foreclosure classification", func(t *testing.T) {
		// The classification waits while the deployment is not current: an
		// assessment for other links, then each refusal of the stored verification.
		requireDeploymentWait := func(t *testing.T, request repository.ForeclosureRequest) {
			t.Helper()
			waiting, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, repository.ForeclosureDeployment, waiting.WaitCause)
			require.False(t, waiting.Ready)
			require.Zero(t, waiting.Changed)
			require.False(t, requireProgressEpoch(t, r, 1).Foreclosed)
		}
		otherLinks := admission
		otherLinks.Identity.ConsensusAddress = repotest.UniqueAddress()
		requireDeploymentWait(t, repository.ForeclosureRequest{
			ApplicationID: id, ObservedBlock: request.ObservedBlock, Deployment: &otherLinks,
		})
		checkPRTEpochAdmissionRefusals(t, r, admission, func(t *testing.T) { requireDeploymentWait(t, request) })
	})
	classification, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, classification.Changed)
	computeProgressPRTEpoch(t, r, id, 1)
	computed := requireProgressEpoch(t, r, 1)
	require.True(t, computed.Foreclosed)

	root := repotest.NewTournamentBuilder(id).WithEpochIndex(1).Build()
	root.Address, root.StartInstant = *computed.TournamentAddress, sealForeclosureBlock
	root.Snapshot.AsOfBlock, root.Snapshot.FinishedAtBlock = 30, 30
	root.Snapshot.Standing = model.TournamentStandingRootWinner
	root.Snapshot.AcceptsJoins = false
	root.Snapshot.WinnerCommitment = new(repotest.UniqueHash())
	root.Snapshot.Candidate = root.Snapshot.WinnerCommitment
	root.Snapshot.FinalStateHash = new(repotest.UniqueHash())
	root.Snapshot.BondRecovery.Disposition = model.BondDispositionRecovered
	require.NotEqual(t, computed.MachineHash, root.Snapshot.FinalStateHash)

	var previousBlock *uint64
	checkPRTEpochAdmissionRefusals(t, r, admission, func(t *testing.T) {
		ctx := t.Context()
		root.Snapshot.AsOfBlock++
		require.NoError(t, r.StoreTournamentInterval(ctx, id, previousBlock, []*repository.TournamentEventBatch{
			{Tournament: root, RootResultAdmission: &admission},
		}))
		previousBlock = new(root.Snapshot.AsOfBlock)
		stored, err := r.GetTournament(ctx, "progress", root.Address.Hex())
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.Equal(t, root.Snapshot.AsOfBlock, stored.Snapshot.AsOfBlock)
		require.Equal(t, root.Snapshot.FinalStateHash, stored.Snapshot.FinalStateHash)
		require.Nil(t, requireProgressEpoch(t, r, 1).ChainMachineHash)

		_, err = r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
			ApplicationID: id, Index: 1, ObservedBlock: *previousBlock, Deployment: &admission, BackfillRoot: true,
		})
		require.ErrorIs(t, err, repository.ErrNoUpdate)
		epoch := requireProgressEpoch(t, r, 1)
		require.Nil(t, epoch.ChainMachineHash)
		require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
	})

	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: id, Index: 1, ObservedBlock: *previousBlock, Deployment: &admission, BackfillRoot: true,
	})
	require.NoError(t, err)
	require.True(t, result.ApplicationDiverged)
	epoch := requireProgressEpoch(t, r, 1)
	require.Equal(t, root.Snapshot.FinalStateHash, epoch.ChainMachineHash)
	require.Nil(t, epoch.ChainOutputsRoot)
	require.Equal(t, model.EpochStatus_ClaimLost, epoch.Status)
}

func TestDaveConsensusMismatchKeepsTheCorruptionMark(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	admission := *seedDaveForeclosure(t, r).Deployment
	recordConsensusMismatch(t, r, admission)
	const reason = "contrary epoch result"
	require.NoError(t, r.MarkAssessedPRTCorrupted(ctx, admission, reason))
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Corrupted, app.Status)
	require.Equal(t, new(reason), app.Reason)
}

func TestDaveReconciliationChecksDeploymentAfterTheEpochLock(t *testing.T) {
	for _, change := range []struct {
		name             string
		sql              string
		useApplicationID bool
	}{
		{
			name: "measured identity changes",
			sql: `UPDATE node_config SET value=jsonb_set(value, '{emulator_version}',
			      to_jsonb((value->>'emulator_version')::bigint+1)) WHERE key=$1`,
		},
		{
			name: "verification becomes a mismatch",
			sql: `UPDATE application_verification SET result='MISMATCH', cause='marchid'
			      WHERE application_id=$1 AND kind='DISPUTE_DEPLOYMENT'`,
			useApplicationID: true,
		},
	} {
		t.Run(change.name, func(t *testing.T) {
			r := openEpochProgressRepository(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			request := seedDaveForeclosure(t, r)
			id, admission := request.ApplicationID, *request.Deployment
			seal := successorAtForeclosure(1, 10, 0, 0)
			require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
			computeProgressPRTEpoch(t, r, id, 0)
			computed := requireProgressEpoch(t, r, 0)
			require.NoError(t, r.StorePRTChosenResult(ctx, admission, 0,
				*seal.Acceptance, *computed.MachineHash, *computed.TxBufferDataBlock))
			reconcile := repository.EpochClaimRequest{
				ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock, Deployment: &admission,
			}

			control, err := r.db.Begin(ctx)
			require.NoError(t, err)
			defer rollbackDeliveryTx(control)
			_, err = control.Exec(ctx, "SELECT 1 FROM epoch WHERE application_id=$1 AND index=0 FOR UPDATE", id)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() {
				_, err := r.ReconcileEpochClaim(ctx, reconcile)
				done <- err
			}()
			require.Eventually(t, func() bool {
				// The observer may enter pg_stat_activity after the first poll.
				if _, err := control.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
					return false
				}
				var waiting bool
				err := control.QueryRow(ctx, `SELECT EXISTS (
					SELECT FROM pg_stat_activity WHERE datname=current_database()
					AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting)
				return err == nil && waiting
			}, time.Second, 10*time.Millisecond, "reconciliation waits on the epoch row")

			// Commit the changed evidence and release the epoch row together.
			arg := any(model.AdvancerMachineIdentityKey)
			if change.useApplicationID {
				arg = id
			}
			updated, err := control.Exec(ctx, change.sql, arg)
			require.NoError(t, err)
			require.EqualValues(t, 1, updated.RowsAffected())
			require.NoError(t, control.Commit(ctx))
			select {
			case err := <-done:
				require.ErrorIs(t, err, repository.ErrNoUpdate)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)

			app, err := r.GetApplication(ctx, "progress")
			require.NoError(t, err)
			reconcile.Deployment = repotest.VerifyDeploymentFixture(ctx, t, r, app, sealForeclosureBlock)
			result, err := r.ReconcileEpochClaim(ctx, reconcile)
			require.NoError(t, err)
			require.True(t, result.Changed)
			require.Equal(t, model.EpochStatus_ClaimAccepted, requireProgressEpoch(t, r, 0).Status)
		})
	}
}
