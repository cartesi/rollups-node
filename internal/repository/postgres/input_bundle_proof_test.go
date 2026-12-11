// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
)

func seedBundleProofInput(t *testing.T, repo repository.Repository, consensus model.Consensus) *repotest.SeedResult {
	t.Helper()

	app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(t.Context(), t, repo)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app.Name, map[*model.Epoch][]*model.Input{epoch: {input}}, 10))
	return &repotest.SeedResult{App: app, Epoch: epoch, Input: input}
}

func TestPostgresFinalBundleProofInputUpdate(t *testing.T) {
	siblings := [model.Log2StateHashesPerEntry]common.Hash{
		{0: 1, 31: 7}, {0: 2, 31: 8}, {0: 3, 31: 9},
		{0: 4, 31: 10}, {0: 5, 31: 11}, {0: 6, 31: 12},
	}
	expected := [192]byte{0: 1, 31: 7, 32: 2, 63: 8, 64: 3, 95: 9, 96: 4, 127: 10, 128: 5, 159: 11, 160: 6, 191: 12}

	for _, status := range []model.InputCompletionStatus{
		model.InputCompletionStatus_Accepted,
		model.InputCompletionStatus_Rejected,
		model.InputCompletionStatus_Exception,
		model.InputCompletionStatus_MachineHalted,
		model.InputCompletionStatus_Overflow,
		model.InputCompletionStatus_UnexpectedYield,
	} {
		t.Run(status.String(), func(t *testing.T) {
			repo := newEpochPublicationRepository(t).(*PostgresRepository)
			seed := seedBundleProofInput(t, repo, model.Consensus_PRT)
			ctx := t.Context()
			proof := repotest.DummyStateProof()
			if status.IsTerminal() {
				proof.IflagsYDataBlock = common.Hash{}
			}
			var exceptionData []byte
			if status == model.InputCompletionStatus_Exception {
				exceptionData = []byte("fixture exception")
			}

			// The manager only supplies proofs without padding. Use a short padded
			// collection here to exercise the repository's proof write.
			result := &model.AdvanceResult{
				EpochIndex:               seed.Epoch.Index,
				InputIndex:               seed.Input.Index,
				Status:                   status,
				ExceptionData:            exceptionData,
				StateProof:               *proof,
				IsDaveConsensus:          true,
				PeriodicStateHashes:      [][32]byte{repotest.UniqueHash()},
				PaddingRepetitions:       model.InputHashCollectionCapacity - 1,
				FinalBundleSiblingHashes: &siblings,
			}
			require.NoError(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result))
			var stored []byte
			err := repo.db.QueryRow(ctx, `
				SELECT final_bundle_sibling_hashes FROM input WHERE epoch_application_id = $1 AND index = $2`,
				seed.App.ID, seed.Input.Index).Scan(&stored)
			require.NoError(t, err)
			require.Equal(t, expected[:], stored)
			repo.Close()

			endpoint, err := db.GetTestDatabaseEndpoint()
			require.NoError(t, err)
			freshRepo, err := NewPostgresRepository(ctx, endpoint, 1, 0)
			require.NoError(t, err)
			fresh := freshRepo.(*PostgresRepository)
			t.Cleanup(fresh.Close)
			input, err := fresh.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
			require.NoError(t, err)
			require.NotNil(t, input)
			require.Equal(t, result.Status, input.Status)
			require.Equal(t, &result.MachineHash, input.MachineHash)
			require.Equal(t, &siblings, input.FinalBundleSiblingHashes)
			_, err = fresh.db.Exec(ctx, `
				UPDATE input SET final_bundle_sibling_hashes = NULL WHERE epoch_application_id = $1 AND index = $2`,
				seed.App.ID, seed.Input.Index)
			require.ErrorContains(t, err, "completed input result is immutable")
		})
	}
}

func TestPostgresFinalBundleProofConstraint(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := seedBundleProofInput(t, repo, model.Consensus_PRT)
	for _, tc := range []struct {
		name   string
		status model.InputCompletionStatus
		length int
	}{
		{name: "too short", status: model.InputCompletionStatus_Accepted, length: 191},
		{name: "too long", status: model.InputCompletionStatus_Accepted, length: 193},
		{name: "incomplete input", status: model.InputCompletionStatus_None, length: 192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hash []byte
			if tc.status.IsCompleted() {
				hash = repotest.UniqueHash().Bytes()
			}
			_, err := repo.db.Exec(t.Context(), `
				UPDATE input SET status = $3, machine_hash = $4, tx_buffer_data_block = $4,
					final_bundle_sibling_hashes = $5
				WHERE epoch_application_id = $1 AND index = $2`,
				seed.App.ID, seed.Input.Index, tc.status.String(), hash, make([]byte, tc.length))
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "23514", pgErr.Code)
			require.Equal(t, "input_final_bundle_sibling_hashes_check", pgErr.ConstraintName)
		})
	}
}

func TestPostgresGetLastInputRejectsMalformedFinalBundleProof(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := seedBundleProofInput(t, repo, model.Consensus_PRT)
	ctx := t.Context()

	// Bypass the schema guard in this fixture to exercise the reader's error.
	_, err := repo.db.Exec(ctx, `ALTER TABLE input DROP CONSTRAINT input_final_bundle_sibling_hashes_check`)
	require.NoError(t, err)
	_, err = repo.db.Exec(ctx, `
		UPDATE input SET status = 'ACCEPTED', machine_hash = $3, tx_buffer_data_block = $3, final_bundle_sibling_hashes = $4
		WHERE epoch_application_id = $1 AND index = $2`,
		seed.App.ID, seed.Input.Index, repotest.UniqueHash().Bytes(), []byte{1, 2})
	require.NoError(t, err)

	input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
	require.ErrorContains(t, err, "invalid final bundle proof length")
	require.ErrorContains(t, err, seed.App.Name)
	require.Nil(t, input)
}

func TestPostgresStoreAdvanceResultRejectsProofForNonPrtInput(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := seedBundleProofInput(t, repo, model.Consensus_Authority)
	ctx := t.Context()
	result := &model.AdvanceResult{
		EpochIndex:               seed.Epoch.Index,
		InputIndex:               seed.Input.Index,
		Status:                   model.InputCompletionStatus_Accepted,
		StateProof:               *repotest.DummyStateProof(),
		FinalBundleSiblingHashes: new([model.Log2StateHashesPerEntry]common.Hash),
	}
	require.ErrorContains(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result), "unexpected final bundle proof for non-PRT input")
	input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
	require.NoError(t, err)
	require.NotNil(t, input)
	require.Equal(t, model.InputCompletionStatus_None, input.Status)
	require.Nil(t, input.FinalBundleSiblingHashes)

	result.FinalBundleSiblingHashes = nil
	require.NoError(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result))
	input, err = repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
	require.NoError(t, err)
	require.NotNil(t, input)
	require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
	require.Nil(t, input.FinalBundleSiblingHashes)
	_, err = repo.db.Exec(ctx, `
		UPDATE input SET final_bundle_sibling_hashes = $3 WHERE epoch_application_id = $1 AND index = $2`,
		seed.App.ID, seed.Input.Index, make([]byte, 192))
	require.ErrorContains(t, err, "completed input result is immutable")
}
