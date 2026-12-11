// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
)

func seedBundleProofInput(t *testing.T, repo repository.Repository, consensus model.Consensus, step uint64) *repotest.SeedResult {
	t.Helper()

	builder := repotest.NewApplicationBuilder().WithConsensus(consensus)
	if consensus == model.Consensus_PRT {
		builder.WithPRTRootLog2Step(step)
	}
	app := builder.Create(t.Context(), t, repo)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app, map[*model.Epoch][]*model.Input{epoch: {input}}, 10))
	return &repotest.SeedResult{App: app, Epoch: epoch, Input: input}
}

func TestPostgresFinalBundleProofInputUpdate(t *testing.T) {
	for _, test := range []struct {
		step   uint64
		height int
	}{{29, 15}, {30, 14}, {38, 6}} {
		t.Run(fmt.Sprint(test.step), func(t *testing.T) {
			var samples = [...]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
			siblings := make([]common.Hash, test.height)
			expected := make([]byte, test.height*common.HashLength)
			for i := range siblings {
				siblings[i] = common.Hash{0: samples[i], 31: samples[i+1]}
				expected[i*common.HashLength] = samples[i]
				expected[(i+1)*common.HashLength-1] = samples[i+1]
			}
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
					ctx := t.Context()
					seed := seedBundleProofInput(t, repo, model.Consensus_PRT, test.step)
					proof := repotest.DummyStateProof()
					if status.IsTerminal() {
						proof.IflagsYDataBlock = common.Hash{}
					}
					result := &model.AdvanceResult{
						EpochIndex: seed.Epoch.Index, InputIndex: seed.Input.Index, Status: status,
						StateProof: *proof, IsDaveConsensus: true,
						PeriodicStateHashes:      [][32]byte{repotest.UniqueHash()},
						PaddingRepetitions:       model.InputHashCollectionCapacity - 1,
						FinalBundleSiblingHashes: siblings,
						Reports:                  [][]byte{[]byte("a report")},
					}
					if status == model.InputCompletionStatus_Exception {
						result.ExceptionData = []byte("fixture exception")
					}
					if status == model.InputCompletionStatus_Accepted {
						bad := *result
						wrongHeight := 14
						if test.height == wrongHeight {
							wrongHeight = 15
						}
						bad.FinalBundleSiblingHashes = make([]common.Hash, wrongHeight)
						err := repo.StoreAdvanceResult(ctx, seed.App.ID, &bad)
						require.ErrorIs(t, err, repository.ErrInvalidFinalBundleProof)
						require.NotErrorIs(t, err, repository.ErrNotFound)
						require.ErrorContains(t, err, fmt.Sprintf("expected %d bytes, received %d",
							test.height*common.HashLength, wrongHeight*common.HashLength))
						input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
						require.NoError(t, err)
						require.Equal(t, model.InputCompletionStatus_None, input.Status)
						var leaked int
						const countEffects = "SELECT (SELECT count(*) FROM report) + (SELECT count(*) FROM state_hashes)"
						require.NoError(t, repo.db.QueryRow(ctx, countEffects).Scan(&leaked))
						require.Zero(t, leaked)
					}
					require.NoError(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result))
					var stored []byte
					require.NoError(t, repo.db.QueryRow(ctx,
						"SELECT final_bundle_sibling_hashes FROM input WHERE epoch_application_id=$1 AND index=$2",
						seed.App.ID, seed.Input.Index).Scan(&stored))
					require.Equal(t, expected, stored)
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
					require.Equal(t, siblings, input.FinalBundleSiblingHashes)
					_, err = fresh.db.Exec(ctx,
						"UPDATE input SET final_bundle_sibling_hashes=NULL WHERE epoch_application_id=$1 AND index=$2",
						seed.App.ID, seed.Input.Index)
					require.ErrorContains(t, err, "completed input result is immutable")
				})
			}
		})
	}
}

const writeFinalBundleProofFixture = "UPDATE input SET status=$3, machine_hash=$4, tx_buffer_data_block=$4, " +
	"final_bundle_sibling_hashes=$5 WHERE epoch_application_id=$1 AND index=$2"

func TestPostgresFinalBundleProofConstraint(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	minLayout, err := model.NewPRTLayout(model.MaxPRTRootLog2Step)
	require.NoError(t, err)
	maxLayout, err := model.NewPRTLayout(model.MinPRTRootLog2Step)
	require.NoError(t, err)
	minHashes, maxHashes := minLayout.BundleHeight(), maxLayout.BundleHeight()
	for _, test := range []struct {
		name   string
		status model.InputCompletionStatus
		proof  []byte
		valid  bool
	}{
		{"five hashes", model.InputCompletionStatus_Accepted, make([]byte, (minHashes-1)*common.HashLength), false},
		{"six hashes", model.InputCompletionStatus_Accepted, make([]byte, (minHashes)*common.HashLength), true},
		{"fourteen hashes", model.InputCompletionStatus_Accepted, make([]byte, 14*common.HashLength), true},
		{"fifteen hashes", model.InputCompletionStatus_Accepted, make([]byte, (maxHashes)*common.HashLength), true},
		{"sixteen hashes", model.InputCompletionStatus_Accepted, make([]byte, (maxHashes+1)*common.HashLength), false},
		{"incomplete hash", model.InputCompletionStatus_Accepted, make([]byte, (minHashes)*common.HashLength+1), false},
		{"no proof", model.InputCompletionStatus_Accepted, nil, true},
		{"incomplete input", model.InputCompletionStatus_None, make([]byte, (minHashes)*common.HashLength), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			seed := seedBundleProofInput(t, repo, model.Consensus_PRT, 38)
			var hash []byte
			if test.status.IsCompleted() {
				hash = repotest.UniqueHash().Bytes()
			}
			_, err := repo.db.Exec(t.Context(), writeFinalBundleProofFixture,
				seed.App.ID, seed.Input.Index, test.status.String(), hash, test.proof)
			if test.valid {
				require.NoError(t, err)
				return
			}
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "23514", pgErr.Code)
			require.Equal(t, "input_final_bundle_sibling_hashes_check", pgErr.ConstraintName)
		})
	}
}

func TestPostgresGetLastInputRejectsMalformedFinalBundleProof(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := seedBundleProofInput(t, repo, model.Consensus_PRT, 29)
	ctx := t.Context()

	// Fourteen hashes pass the shape CHECK, but this registration requires fifteen.
	_, err := repo.db.Exec(ctx, writeFinalBundleProofFixture, seed.App.ID, seed.Input.Index,
		model.InputCompletionStatus_Accepted.String(), repotest.UniqueHash().Bytes(), make([]byte, 14*common.HashLength))
	require.NoError(t, err)

	input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
	require.ErrorIs(t, err, repository.ErrInvalidFinalBundleProof)
	require.ErrorContains(t, err, "expected 480 bytes, received 448")
	require.ErrorContains(t, err, seed.App.Name)
	require.Nil(t, input)
}

func TestPostgresGetLastInputRejectsProofForAuthority(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	seed := seedBundleProofInput(t, repo, model.Consensus_Authority, 38)
	ctx := t.Context()
	_, err := repo.db.Exec(ctx, writeFinalBundleProofFixture, seed.App.ID, seed.Input.Index,
		model.InputCompletionStatus_Accepted.String(), repotest.UniqueHash().Bytes(), make([]byte, 6*common.HashLength))
	require.NoError(t, err)

	input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
	require.ErrorIs(t, err, repository.ErrInvalidFinalBundleProof)
	require.ErrorContains(t, err, "has no PRT root log2step")
	require.Nil(t, input)
}

func TestPostgresStoreAdvanceResultRejectsProofForNonPrtInput(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum, model.Consensus_PRT} {
		t.Run(consensus.String(), func(t *testing.T) {
			seed := seedBundleProofInput(t, repo, consensus, 38)
			isPRT := consensus == model.Consensus_PRT
			result := &model.AdvanceResult{
				EpochIndex: seed.Epoch.Index, InputIndex: seed.Input.Index,
				Status: model.InputCompletionStatus_Accepted, StateProof: *repotest.DummyStateProof(),
				IsDaveConsensus: !isPRT,
			}
			require.ErrorContains(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result), "advance consensus flag disagrees")
			result.IsDaveConsensus = isPRT
			if isPRT {
				result.PaddingRepetitions = model.InputHashCollectionCapacity
			} else {
				result.FinalBundleSiblingHashes = make([]common.Hash, repotest.CanonicalPRTBundleHeight)
				err := repo.StoreAdvanceResult(ctx, seed.App.ID, result)
				require.ErrorIs(t, err, repository.ErrInvalidFinalBundleProof)
				require.ErrorContains(t, err, "unexpected final bundle proof for non-PRT input")
			}
			input, err := repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
			require.NoError(t, err)
			require.Equal(t, model.InputCompletionStatus_None, input.Status)
			require.Nil(t, input.FinalBundleSiblingHashes)

			result.FinalBundleSiblingHashes = nil
			require.NoError(t, repo.StoreAdvanceResult(ctx, seed.App.ID, result))
			input, err = repo.GetLastInput(ctx, seed.App.Name, seed.Epoch.Index)
			require.NoError(t, err)
			require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
			require.Nil(t, input.FinalBundleSiblingHashes)
		})
	}
}
