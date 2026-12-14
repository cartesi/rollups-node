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

const (
	terminalDrainDisabledCase  = "disabled"
	terminalDrainDivergedCase  = "diverged"
	terminalDrainCorruptedCase = "corrupted"
	terminalDrainFailedCase    = "failed"
)

// The advancer reaches the terminal input in P=2 before E=0/1 are validated.
// A later NONE input lies in the foreclosure block itself.
func terminalDrainFixture(t *testing.T, consensus model.Consensus) (*PostgresRepository, *model.Application) {
	t.Helper()
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(t.Context(), t, r)
	rows := make(map[*model.Epoch][]*model.Input)
	for i := range uint64(4) {
		epoch := repotest.NewEpochBuilder(app.ID).WithIndex(i).WithStatus(model.EpochStatus_Closed).
			WithBlocks(i*10, i*10+9).WithInputBounds(i, i+1).Build()
		rows[epoch] = []*model.Input{repotest.NewInputBuilder().WithIndex(i).WithBlockNumber(i*10 + 5).Build()}
	}
	require.NoError(t, r.CreateEpochsAndInputs(t.Context(), app, rows, 40))
	for i := range uint64(2) {
		proof := repotest.DummyStateProof()
		require.NoError(t, r.StoreAdvanceResult(t.Context(), app.ID, &model.AdvanceResult{
			EpochIndex: i, InputIndex: i, Status: model.InputCompletionStatus_Accepted, StateProof: *proof,
			IsDaveConsensus: app.IsDaveConsensus(), PaddingRepetitions: model.InputHashCollectionCapacity,
		}))
		require.NoError(t, r.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, i, proof,
			repotest.SnapshotBoundary(i+1)))
	}
	require.NoError(t, r.StoreAdvanceResult(t.Context(), app.ID, &model.AdvanceResult{
		EpochIndex: 2, InputIndex: 2, Status: model.InputCompletionStatus_MachineHalted,
		StateProof:      *repotest.DummyTerminalStateProof(),
		IsDaveConsensus: app.IsDaveConsensus(), PaddingRepetitions: model.InputHashCollectionCapacity,
	}))
	return r, app
}

func TestTerminalInputDrainCountsPendingStoppedSuffixAfterEarlierIOR(t *testing.T) {
	for _, consensus := range model.ConsensusAllValues {
		t.Run(consensus.String(), func(t *testing.T) {
			r, app := terminalDrainFixture(t, consensus)
			_ = prepareForeclosureFixture(t, r, app, 35)
			pending, err := r.HasUndrainedEpochsBeforeBlock(t.Context(), app.ID, 35)
			require.NoError(t, err)
			require.True(t, pending, "the same-block input still needs a fixed-state result")
			storeTestIORClaim(t, r, app, 1)
			state, err := r.GetEpochCompletionState(t.Context(), app.Name, 0)
			require.NoError(t, err)
			require.Equal(t, uint64(2), state.Problem.EpochIndex)
			require.Equal(t, uint64(3), state.Application.ProcessedInputs)
			pending, err = r.HasUndrainedEpochsBeforeBlock(t.Context(), app.ID, 35)
			require.NoError(t, err)
			require.True(t, pending)
			// A cut is not a substitute for execution progress. Detect an
			// inconsistent NONE below the actual cursor, even outside the
			// earlier completed prefix.
			_, err = r.db.Exec(t.Context(), `UPDATE application SET processed_inputs=4 WHERE id=$1`, app.ID)
			require.NoError(t, err)
			pending, err = r.HasUndrainedEpochsBeforeBlock(t.Context(), app.ID, 35)
			require.NoError(t, err)
			require.True(t, pending)
			_, err = r.db.Exec(t.Context(), `UPDATE application SET processed_inputs=3 WHERE id=$1`, app.ID)
			require.NoError(t, err)
			require.NoError(t, r.UpdateApplicationStatus(t.Context(), app.ID, model.ApplicationStatus_Corrupted, new("integrity failure")))
			pending, err = r.HasUndrainedEpochsBeforeBlock(t.Context(), app.ID, 35)
			require.NoError(t, err)
			require.True(t, pending, "DC does not grant terminal-suffix drain permission")
		})
	}
}

func TestTerminalForeclosureFlagsSuffixAndPreservesAcceptance(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			r, app := terminalDrainFixture(t, consensus)
			storeTestIORClaim(t, r, app, 1)
			accepted, err := r.GetEpoch(t.Context(), app.Name, 1)
			require.NoError(t, err)
			repotest.AdvanceEpochStatus(t.Context(), t, r, app.Name, accepted, model.EpochStatus_ClaimAccepted)
			request := prepareForeclosureFixture(t, r, app, 35)
			result, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.EqualValues(t, 3, result.Changed)
			for index := range uint64(4) {
				epoch, err := r.GetEpoch(t.Context(), app.Name, index)
				require.NoError(t, err)
				require.Equal(t, index != 1, epoch.Foreclosed)
				require.Equal(t, index == 2, epoch.MachineStopped)
				if index == 1 {
					require.Equal(t, accepted, epoch)
				}
				if index >= 2 {
					require.Equal(t, model.EpochStatus_Closed, epoch.Status)
					require.Nil(t, epoch.CalculatedOutputsRoot)
				}
			}
			batch, err := r.StoreStoppedInputs(t.Context(), app.ID, 2)
			require.NoError(t, err)
			require.EqualValues(t, 1, batch.InputCount)
			require.EqualValues(t, 2, batch.PublishedEpochs)
			stop, err := r.GetEpoch(t.Context(), app.Name, 2)
			require.NoError(t, err)
			require.True(t, stop.MachineStopped)
			require.True(t, stop.Foreclosed)
			stop.CalculatedOutputsRoot = stop.TxBufferDataBlock
			require.NoError(t, r.StoreClaimAndProofs(t.Context(), stop, nil))
			suffix, err := r.GetEpoch(t.Context(), app.Name, 3)
			require.NoError(t, err)
			require.True(t, suffix.MachineStopped)
			require.True(t, suffix.Foreclosed)
			suffix.CalculatedOutputsRoot = suffix.TxBufferDataBlock
			require.ErrorIs(t, r.StoreClaimAndProofs(t.Context(), suffix, nil), repository.ErrApplicationNotRunnable)
			result, err = r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.Zero(t, result.Changed)
		})
	}
}

func TestTerminalForeclosureRetainsHealthAndEnableState(t *testing.T) {
	for _, stop := range []string{
		terminalDrainDisabledCase, terminalDrainDivergedCase, terminalDrainCorruptedCase, terminalDrainFailedCase,
	} {
		t.Run(stop, func(t *testing.T) {
			var r *PostgresRepository
			var app *model.Application
			if stop == terminalDrainFailedCase {
				r = newEpochPublicationRepository(t).(*PostgresRepository)
				app, _ = seedProblemEpochs(t, r)
			} else {
				r, app = terminalDrainFixture(t, model.Consensus_Authority)
			}
			request := prepareForeclosureFixture(t, r, app, 35)
			switch stop {
			case terminalDrainDisabledCase:
				require.NoError(t, r.UpdateApplicationEnabled(t.Context(), app.ID, false))
			case terminalDrainDivergedCase:
				require.NoError(t, r.UpdateApplicationStatus(t.Context(), app.ID, model.ApplicationStatus_Diverged, new("diverged")))
			case terminalDrainCorruptedCase:
				require.NoError(t, r.UpdateApplicationStatus(t.Context(), app.ID,
					model.ApplicationStatus_Corrupted, new("integrity failure")))
			case terminalDrainFailedCase:
				require.NoError(t, r.UpdateApplicationStatus(t.Context(), app.ID, model.ApplicationStatus_Failed, new("runtime failure")))
			}
			before, err := r.GetApplication(t.Context(), app.Name)
			require.NoError(t, err)
			result, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, stop == terminalDrainDivergedCase, result.Ready)
			if result.Ready {
				require.EqualValues(t, 4, result.Changed)
			} else {
				require.Zero(t, result.Changed)
			}
			after, err := r.GetApplication(t.Context(), app.Name)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestStoppedSuffixRefusesAdvancerAndValidatorAfterLoss(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		for _, loss := range []bool{false, true} {
			label := "before loss"
			if loss {
				label = "after loss"
			}
			t.Run(consensus.String()+"/"+label, func(t *testing.T) {
				ctx := t.Context()
				r := newEpochPublicationRepository(t).(*PostgresRepository)
				app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(ctx, t, r)
				stopped := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).
					WithBlocks(0, 9).WithInputBounds(0, 2).Build()
				suffix := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Closed).
					WithBlocks(10, 19).WithInputBounds(2, 3).Build()
				pendingEpoch := repotest.NewEpochBuilder(app.ID).WithIndex(2).WithStatus(model.EpochStatus_Closed).
					WithBlocks(20, 29).WithInputBounds(3, 4).Build()
				row := func(index, block uint64) *model.Input {
					return repotest.NewInputBuilder().WithIndex(index).WithBlockNumber(block).Build()
				}
				require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{
					stopped: {row(0, 4), row(1, 5)}, suffix: {row(2, 12)}, pendingEpoch: {row(3, 22)},
				}, 35))
				proof := repotest.DummyTerminalStateProof()
				require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
					EpochIndex: stopped.Index, InputIndex: 0, Status: model.InputCompletionStatus_MachineHalted, StateProof: *proof,
				}))
				batch, err := r.StoreStoppedInputs(ctx, app.ID, 2)
				require.NoError(t, err)
				require.EqualValues(t, 2, batch.InputCount)
				require.EqualValues(t, 2, batch.PublishedEpochs)
				computed, err := r.GetEpoch(ctx, app.Name, stopped.Index)
				require.NoError(t, err)
				require.True(t, computed.MachineStopped)
				computed.CalculatedOutputsRoot = &proof.TxBufferDataBlock
				require.NoError(t, r.StoreClaimAndProofs(ctx, computed, nil))

				foreign := repotest.UniqueHash()
				stage := repository.EpochEvent{Block: 14, TransactionHash: repotest.UniqueHash()}
				require.NoError(t, r.StoreClaimFacts(ctx, app.ID, 0, 35, []repository.ClaimFact{{
					WindowEnd: stopped.LastBlock, Machine: foreign, Outputs: proof.TxBufferDataBlock, Stage: &stage,
				}}))
				flag, err := r.MarkForeclosedEpochs(ctx, prepareForeclosureFixture(t, r, app, 35))
				require.NoError(t, err)
				require.True(t, flag.Ready)
				require.EqualValues(t, 3, flag.Changed)
				before, err := r.GetApplication(ctx, app.Name)
				require.NoError(t, err)
				require.Equal(t, model.ApplicationStatus_MachineHalted, before.Status)

				prepared, err := r.GetEpoch(ctx, app.Name, suffix.Index)
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_InputsProcessed, prepared.Status)
				prepared.CalculatedOutputsRoot = &proof.TxBufferDataBlock
				if !loss {
					require.NoError(t, r.StoreClaimAndProofs(ctx, prepared, nil))
					published, err := r.GetEpoch(ctx, app.Name, suffix.Index)
					require.NoError(t, err)
					require.Equal(t, model.EpochStatus_ClaimComputed, published.Status)
					require.Equal(t, prepared.CalculatedOutputsRoot, published.CalculatedOutputsRoot)
					require.True(t, published.Foreclosed)
					return
				}
				verdict, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
					ApplicationID: app.ID, Index: stopped.Index, ObservedBlock: 35, Reason: "a different stopped epoch result",
				})
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_ClaimLost, verdict.Status)
				require.True(t, verdict.ApplicationDiverged)
				require.ErrorIs(t, r.StoreClaimAndProofs(ctx, prepared, nil), repository.ErrApplicationNotRunnable)
				refused, err := r.StoreStoppedInputs(ctx, app.ID, 1)
				require.NoError(t, err)
				require.Zero(t, refused.InputCount)
				require.Zero(t, refused.PublishedEpochs)

				after, err := r.GetApplication(ctx, app.Name)
				require.NoError(t, err)
				require.Equal(t, model.ApplicationStatus_Diverged, after.Status)
				require.Equal(t, before.MachineStop, after.MachineStop)
				require.EqualValues(t, 3, after.ProcessedInputs)
				final, err := r.GetEpoch(ctx, app.Name, stopped.Index)
				require.NoError(t, err)
				require.True(t, final.Foreclosed)
				require.True(t, final.MachineStopped)
				require.Equal(t, model.EpochStatus_ClaimLost, final.Status)
				require.Equal(t, &stage.TransactionHash, final.StagedTransactionHash)
				require.Equal(t, &foreign, final.ChainMachineHash)
				require.Nil(t, final.AcceptedAtBlock)
				finalProof, err := final.StateProof()
				require.NoError(t, err)
				require.Equal(t, *proof, finalProof)

				fixed, err := r.GetInput(ctx, app.Name, 1)
				require.NoError(t, err)
				require.Equal(t, model.InputCompletionStatus_NotExecuted, fixed.Status)
				require.Equal(t, &proof.MachineHash, fixed.MachineHash)
				fixedSuffix, err := r.GetInput(ctx, app.Name, 2)
				require.NoError(t, err)
				require.Equal(t, model.InputCompletionStatus_NotExecuted, fixedSuffix.Status)
				require.Equal(t, &proof.MachineHash, fixedSuffix.MachineHash)
				unvalidated, err := r.GetEpoch(ctx, app.Name, suffix.Index)
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_InputsProcessed, unvalidated.Status)
				require.True(t, unvalidated.MachineStopped)
				require.True(t, unvalidated.Foreclosed)
				require.Nil(t, unvalidated.CalculatedOutputsRoot)
				suffixProof, err := unvalidated.StateProof()
				require.NoError(t, err)
				require.Equal(t, *proof, suffixProof)
				pending, err := r.GetInput(ctx, app.Name, 3)
				require.NoError(t, err)
				require.Equal(t, model.InputCompletionStatus_None, pending.Status)
				blocked, err := r.GetEpoch(ctx, app.Name, pendingEpoch.Index)
				require.NoError(t, err)
				require.True(t, blocked.Foreclosed)
				require.False(t, blocked.MachineStopped)
				require.Equal(t, model.EpochStatus_Closed, blocked.Status)
			})
		}
	}
}
