// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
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

func TestEpochSettlementWritesClassifyLockTimeouts(t *testing.T) {
	repo, prt, batches := newTournamentInterval(t)
	aq := repotest.Seed(t.Context(), t, repo)
	foreclosure := seedDaveForeclosure(t, repo)
	require.NoError(t, repo.StoreSealedEpochs(t.Context(), foreclosure.ApplicationID, sealForeclosureBlock-1, sealForeclosureBlock, nil))
	require.NoError(t, repo.UpdateEventLastCheckBlock(
		t.Context(), []int64{foreclosure.ApplicationID}, model.MonitoredEvent_InputAdded, sealForeclosureBlock))
	batches[0].RootResultAdmission = &repository.DeploymentAssessment{Identity: repository.DeploymentIdentity{
		ApplicationID: prt.ID, ApplicationAddress: prt.IApplicationAddress, ConsensusAddress: prt.IConsensusAddress,
	}}
	replace := repository.ClaimFact{
		WindowEnd:     aq.Epoch.LastBlock,
		Stage:         &repository.EpochEvent{Block: aq.Epoch.LastBlock + 2, TransactionHash: repotest.UniqueHash()},
		ReplacedStage: &repository.EpochEvent{Block: aq.Epoch.LastBlock + 1, TransactionHash: repotest.UniqueHash()},
	}
	dsn, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	control, err := pgx.Connect(t.Context(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close(context.Background()) })

	const (
		applicationLock = "SELECT id FROM application WHERE id=$1 FOR NO KEY UPDATE"
		epochLock       = "SELECT index FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE"
	)
	for _, test := range []struct {
		name, lock string
		args       []any
		write      func(context.Context) error
	}{
		{"claim facts", applicationLock, []any{aq.App.ID}, func(ctx context.Context) error {
			return repo.StoreClaimFacts(ctx, aq.App.ID, 0, aq.App.LastInputCheckBlock, nil)
		}},
		{"replacement stage", epochLock, []any{aq.App.ID, unsignedText(aq.Epoch.Index)}, func(ctx context.Context) error {
			return repo.RefreshEpochStage(ctx, aq.App.ID, aq.Epoch.Index, replace)
		}},
		{"epoch verdict", applicationLock, []any{aq.App.ID}, func(ctx context.Context) error {
			_, err := repo.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{ApplicationID: aq.App.ID, Index: aq.Epoch.Index})
			return err
		}},
		{"Dave seals", applicationLock, []any{prt.ID}, func(ctx context.Context) error {
			return repo.StoreSealedEpochs(ctx, prt.ID, 0, observerCheckpoint, nil)
		}},
		{"root result interval", applicationLock, []any{prt.ID}, func(ctx context.Context) error {
			return repo.StoreTournamentInterval(ctx, prt.ID, nil, batches)
		}},
		{"foreclosure", epochLock, []any{foreclosure.ApplicationID, unsignedText(0)}, func(ctx context.Context) error {
			_, err := repo.MarkForeclosedEpochs(ctx, foreclosure)
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			lock, err := control.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = lock.Rollback(context.Background()) }()
			command, err := lock.Exec(ctx, test.lock, test.args...)
			require.NoError(t, err)
			require.EqualValues(t, 1, command.RowsAffected())

			err = test.write(ctx)
			require.ErrorIs(t, err, repository.ErrLockTimeout)
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, sqlStateLockNotAvailable, pgErr.SQLState())
			require.Equal(t, repository.ErrLockTimeout, errors.Unwrap(err))
		})
	}
	root := batches[0].Tournament
	stored, err := repo.GetTournament(t.Context(), prt.Name, root.Address.Hex())
	require.NoError(t, err)
	require.Nil(t, stored, "the timed-out transaction cannot publish an interval")
	require.NoError(t, repo.StoreTournamentInterval(t.Context(), prt.ID, nil, batches))
	stored, err = repo.GetTournament(t.Context(), prt.Name, root.Address.Hex())
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, root.Snapshot.AsOfBlock, stored.Snapshot.AsOfBlock)
}

func TestDaveEvidenceSerializesWithDeploymentReset(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	foreclosure := seedDaveForeclosure(t, r)
	id, identity := foreclosure.ApplicationID, *foreclosure.Deployment
	generation := foreclosure.ResetGeneration
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	join := repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}
	writeSubmission := func(generation int64) error {
		return r.StoreEpochSubmission(ctx, id, 0, join, &repository.DeploymentAssessment{
			Identity: identity, ResetGeneration: generation,
		})
	}
	writeResult := func(generation int64) error {
		return r.StorePRTChosenResult(ctx, identity, generation, 0, *seal.Acceptance, *local.MachineHash, *local.TxBufferDataBlock)
	}

	reset, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(reset)
	_, err = reset.Exec(ctx, "UPDATE deployment_admission_state SET reset_generation=reset_generation+1 WHERE application_id=$1", id)
	require.NoError(t, err)
	require.ErrorIs(t, writeSubmission(generation), repository.ErrLockTimeout)
	require.ErrorIs(t, writeResult(generation), repository.ErrLockTimeout)
	require.NoError(t, reset.Commit(ctx))

	require.ErrorIs(t, writeSubmission(generation), repository.ErrNoUpdate)
	require.ErrorIs(t, writeResult(generation), repository.ErrNoUpdate)
	require.NoError(t, writeSubmission(generation+1))
	require.NoError(t, writeResult(generation+1))
}
