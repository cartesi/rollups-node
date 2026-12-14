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

func stagedClaimFixture(t *testing.T, r *PostgresRepository, consensus model.Consensus) (*model.Application, *model.Epoch) {
	t.Helper()
	app := repotest.NewApplicationBuilder().WithConsensus(consensus).WithEpochLength(10).Create(t.Context(), t, r)
	return app, seedClaimPageEpochs(t, r, app, model.EpochStatus_ClaimStaged)[0]
}

func replaceStageFixture(epoch *model.Epoch, block uint64) repository.ClaimFact {
	return repository.ClaimFact{WindowEnd: epoch.LastBlock, Machine: *epoch.MachineHash, Outputs: *epoch.TxBufferDataBlock,
		ReplacedStage: &repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash},
		Stage:         &repository.EpochEvent{Block: block, TransactionHash: repotest.UniqueHash()}}
}

func TestEpochStageRefreshUsesFullLocatorCAS(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			r := newEpochPublicationRepository(t).(*PostgresRepository)
			app, before := stagedClaimFixture(t, r, consensus)
			replacement := replaceStageFixture(before, *before.StagedAtBlock)
			require.NoError(t, r.SaveNodeConfigRaw(t.Context(), "claimer", []byte("{\"DefaultBlock\":\"FINALIZED\"}")))
			require.ErrorIs(t, r.RefreshEpochStage(t.Context(), app.ID, before.Index, replacement), repository.ErrEpochEvidenceConflict)
			require.NoError(t, r.SaveNodeConfigRaw(t.Context(), "claimer", []byte("{\"DefaultBlock\":\"SAFE\"}")))
			invalid := replacement
			invalid.ReplacedStage = &repository.EpochEvent{Block: *before.StagedAtBlock, TransactionHash: repotest.UniqueHash()}
			require.ErrorIs(t, r.RefreshEpochStage(t.Context(), app.ID, before.Index, invalid), repository.ErrEpochEvidenceConflict)
			require.NoError(t, r.RefreshEpochStage(t.Context(), app.ID, before.Index, replacement))
			require.NoError(t, r.RefreshEpochStage(t.Context(), app.ID, before.Index, replacement), "same full locator is idempotent")
			require.ErrorIs(t, r.RefreshEpochStage(t.Context(), app.ID, before.Index,
				replaceStageFixture(before, replacement.Stage.Block+1)), repository.ErrEpochEvidenceConflict)
			after, err := r.GetEpoch(t.Context(), app.Name, before.Index)
			require.NoError(t, err)
			want := *before
			want.StagedTransactionHash, want.UpdatedAt = &replacement.Stage.TransactionHash, after.UpdatedAt
			require.Equal(t, want, *after)
			repotest.AdvanceEpochStatus(t.Context(), t, r, app.Name, after, model.EpochStatus_ClaimAccepted)
			err = r.RefreshEpochStage(t.Context(), app.ID, after.Index, replaceStageFixture(after, 100))
			require.ErrorIs(t, err, repository.ErrNoUpdate)
		})
	}
}

func TestEpochStageRefreshConcurrentWritersHaveOneWinner(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app, epoch := stagedClaimFixture(t, r, model.Consensus_Quorum)
	require.NoError(t, r.SaveNodeConfigRaw(t.Context(), "claimer", []byte("{\"DefaultBlock\":\"LATEST\"}")))
	first, second := replaceStageFixture(epoch, 12), replaceStageFixture(epoch, 13)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, replacement := range []repository.ClaimFact{first, second} {
		go func() {
			<-start
			errs <- r.RefreshEpochStage(t.Context(), app.ID, epoch.Index, replacement)
		}()
	}
	close(start)
	a, b := <-errs, <-errs
	if a == nil {
		a, b = b, a
	}
	require.ErrorIs(t, a, repository.ErrEpochEvidenceConflict)
	require.NoError(t, b)
	stored, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.Contains(t, []repository.EpochEvent{*first.Stage, *second.Stage},
		repository.EpochEvent{Block: *stored.StagedAtBlock, TransactionHash: *stored.StagedTransactionHash})
}
