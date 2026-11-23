// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestAdvancerRuntimeWritesAreIdempotentAndRecordPatchChanges(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	initial := model.AdvancerMachineIdentity{
		MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(), Version: 22000,
	}
	previous, err := repo.StoreAdvancerMachineIdentity(ctx, initial)
	require.NoError(t, err)
	require.Empty(t, previous)
	_, _, beforeRetry, err := repo.LoadNodeConfigRaw(ctx, model.AdvancerMachineIdentityKey)
	require.NoError(t, err)

	previous, err = repo.StoreAdvancerMachineIdentity(ctx, initial)
	require.NoError(t, err)
	decoded, err := repository.DecodeAdvancerMachineIdentity(previous)
	require.NoError(t, err)
	require.Equal(t, initial, decoded)
	_, _, afterRetry, err := repo.LoadNodeConfigRaw(ctx, model.AdvancerMachineIdentityKey)
	require.NoError(t, err)
	require.Equal(t, beforeRetry, afterRetry)

	patch := initial
	patch.Version = 22004
	previous, err = repo.StoreAdvancerMachineIdentity(ctx, patch)
	require.NoError(t, err)
	decoded, err = repository.DecodeAdvancerMachineIdentity(previous)
	require.NoError(t, err)
	require.Equal(t, initial, decoded)
	actual, _, err := repository.LoadAdvancerMachineIdentity(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, patch, actual)

	require.NoError(t, repo.StoreAdvancerEmulatorVersion(ctx, initial.Version))
	_, _, versionBeforeRetry, err := repo.LoadNodeConfigRaw(ctx, model.AdvancerEmulatorVersionKey)
	require.NoError(t, err)
	require.NoError(t, repo.StoreAdvancerEmulatorVersion(ctx, initial.Version))
	_, _, versionAfterRetry, err := repo.LoadNodeConfigRaw(ctx, model.AdvancerEmulatorVersionKey)
	require.NoError(t, err)
	require.Equal(t, versionBeforeRetry, versionAfterRetry)
	require.NoError(t, repo.StoreAdvancerEmulatorVersion(ctx, patch.Version))
	version, err := repository.LoadAdvancerEmulatorVersion(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, patch.Version, version)
}

func TestAdvancerRuntimeIdentityReturnsTheCommittedPredecessor(t *testing.T) {
	for _, test := range []struct {
		name     string
		existing bool
	}{
		{name: "first insert"},
		{name: "existing row", existing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := openEpochProgressRepository(t)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			base := model.AdvancerMachineIdentity{
				MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(), Version: 22000,
			}
			if test.existing {
				_, err := repo.StoreAdvancerMachineIdentity(ctx, base)
				require.NoError(t, err)
			}
			predecessor := base
			predecessor.Version++
			raw, err := json.Marshal(predecessor)
			require.NoError(t, err)
			first, err := repo.db.Begin(ctx)
			require.NoError(t, err)
			defer rollbackDeliveryTx(first)
			_, err = first.Exec(ctx, `
				INSERT INTO node_config (key, value) VALUES ($1, $2::jsonb)
				ON CONFLICT (key) DO UPDATE SET value=excluded.value`, model.AdvancerMachineIdentityKey, raw)
			require.NoError(t, err)

			next := predecessor
			next.Version++
			type outcome struct {
				previous json.RawMessage
				err      error
			}
			done := make(chan outcome, 1)
			go func() {
				previous, err := repo.StoreAdvancerMachineIdentity(ctx, next)
				done <- outcome{previous, err}
			}()
			waitDeploymentEpochBlocker(t, repo, first.Conn().PgConn().PID())
			require.NoError(t, first.Commit(ctx))

			select {
			case result := <-done:
				require.NoError(t, result.err)
				previous, err := repository.DecodeAdvancerMachineIdentity(result.previous)
				require.NoError(t, err)
				require.Equal(t, predecessor, previous)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			current, _, err := repository.LoadAdvancerMachineIdentity(ctx, repo)
			require.NoError(t, err)
			require.Equal(t, next, current)
		})
	}
}

func TestAdvancerRuntimeIdentityLockTimeoutPreservesTheRow(t *testing.T) {
	repo := openEpochProgressRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	initial := model.AdvancerMachineIdentity{
		MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(), Version: 22000,
	}
	_, err := repo.StoreAdvancerMachineIdentity(ctx, initial)
	require.NoError(t, err)
	blocker, err := repo.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(blocker)
	_, err = blocker.Exec(ctx, "SELECT 1 FROM node_config WHERE key=$1 FOR NO KEY UPDATE", model.AdvancerMachineIdentityKey)
	require.NoError(t, err)

	change := initial
	change.Version++
	previous, err := repo.StoreAdvancerMachineIdentity(ctx, change)
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	require.Empty(t, previous)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, sqlStateLockNotAvailable, pgErr.Code)
	current, _, err := repository.LoadAdvancerMachineIdentity(ctx, repo)
	require.NoError(t, err)
	require.Equal(t, initial, current)
}
