// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestSentryCompletionProvesOnlyExactStop(t *testing.T) {
	r, app, stop, result := prtInputStopFixture(t, model.InputCompletionStatus_MachineHalted)
	ctx := t.Context()
	suffix := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Closed).
		WithBlocks(9, 19).WithInputBounds(2, 3).Build()
	input := repotest.NewInputBuilder().WithIndex(2).WithBlockNumber(15).Build()
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{suffix: {input}}, 19))
	verification := repotest.VerifyDeploymentFixture(ctx, t, r, app, prtForeclosureHead)
	key := verification.Identity

	// The writer already has proof at the stop, before it can publish a computed claim.
	view, err := r.GetSentryCompletionState(ctx, key, stop.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, view.Completion.Epoch.Status)
	require.True(t, view.StopProofVerified)
	require.Equal(t, &result.MachineHash, view.Completion.Epoch.MachineHash)
	require.Equal(t, &model.ApplicationProblem{
		EpochIndex: stop.Index, InputIndex: &result.InputIndex, Kind: model.ApplicationStatus_MachineHalted,
	}, view.Completion.Problem)
	require.JSONEq(t, string(verification.MachineIdentity), string(view.MachineIdentity))

	batch, err := r.StoreStoppedInputs(ctx, app.ID, 2)
	require.NoError(t, err)
	require.EqualValues(t, 2, batch.PublishedEpochs)
	for _, index := range []uint64{stop.Index, suffix.Index} {
		epoch, err := r.GetEpoch(ctx, app.Name, index)
		require.NoError(t, err)
		require.True(t, epoch.MachineStopped)
		epoch.CalculatedOutputsRoot = epoch.TxBufferDataBlock
		epoch.Commitment = new(repotest.UniqueHash())
		epoch.CommitmentProof = make([]common.Hash, model.Log2EpochComputationHashLeafCount)
		require.NoError(t, r.StoreClaimAndProofs(ctx, epoch, nil))
		view, err := r.GetSentryCompletionState(ctx, key, index)
		require.NoError(t, err)
		require.Equal(t, model.EpochStatus_ClaimComputed, view.Completion.Epoch.Status)
		require.Equal(t, &result.MachineHash, view.Completion.Epoch.MachineHash)
		require.Equal(t, index == stop.Index, view.StopProofVerified)
	}
	key.ConsensusAddress = repotest.UniqueAddress()
	_, err = r.GetSentryCompletionState(ctx, key, stop.Index)
	require.ErrorIs(t, err, repository.ErrNoUpdate)
}

func TestSentryCompletionRejectsInconsistentStopInput(t *testing.T) {
	r, app, stop, result := prtInputStopFixture(t, model.InputCompletionStatus_MachineHalted)
	ctx := t.Context()
	key := repository.NewDeploymentIdentity(app)
	view, err := r.GetSentryCompletionState(ctx, key, stop.Index)
	require.NoError(t, err)
	require.True(t, view.StopProofVerified)

	for _, test := range []struct {
		name     string
		status   model.InputCompletionStatus
		machine  common.Hash
		declared common.Hash
	}{
		{"wrong completion status", model.InputCompletionStatus_Overflow, result.MachineHash, result.TxBufferDataBlock},
		{"wrong machine hash", result.Status, repotest.UniqueHash(), result.TxBufferDataBlock},
		{"wrong declared root", result.Status, result.MachineHash, repotest.UniqueHash()},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Seed a legacy inconsistent result with the normal write guard restored before reading.
			tx, err := r.db.Begin(t.Context())
			require.NoError(t, err)
			defer rollbackDeliveryTx(tx)
			_, err = tx.Exec(t.Context(), `ALTER TABLE input DISABLE TRIGGER input_completion_immutability_check`)
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), `UPDATE input SET status=$2, machine_hash=$3, tx_buffer_data_block=$4
				WHERE epoch_application_id=$1 AND index=0`, app.ID, test.status, test.machine[:], test.declared[:])
			require.NoError(t, err)
			_, err = tx.Exec(t.Context(), `ALTER TABLE input ENABLE TRIGGER input_completion_immutability_check`)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(t.Context()))

			_, err = r.GetSentryCompletionState(t.Context(), key, stop.Index)
			require.ErrorIs(t, err, repository.ErrInvalidStateProof)
			_, err = r.StoreStoppedInputs(t.Context(), app.ID, 1)
			require.ErrorIs(t, err, repository.ErrInvalidStateProof)
			ordinary, err := r.GetDeploymentCompletionState(t.Context(), key, stop.Index)
			require.NoError(t, err)
			require.False(t, ordinary.StopProofVerified)
		})
	}
}
