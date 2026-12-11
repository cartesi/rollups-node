// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestStoppedInputUsesRootLayout(t *testing.T) {
	for _, test := range []struct {
		name         string
		consensus    model.Consensus
		step, height uint64
	}{
		{name: "Authority", consensus: model.Consensus_Authority},
		{name: "Quorum", consensus: model.Consensus_Quorum},
		{name: "PRT/29", consensus: model.Consensus_PRT, step: 29, height: 15},
		{name: "PRT/30", consensus: model.Consensus_PRT, step: 30, height: 14},
		{name: "PRT/38", consensus: model.Consensus_PRT, step: 38, height: 6},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newEpochPublicationRepository(t).(*PostgresRepository)
			ctx := t.Context()
			builder := repotest.NewApplicationBuilder().WithConsensus(test.consensus).WithEpochLength(10)
			if test.consensus == model.Consensus_PRT {
				builder.WithPRTRootLog2Step(test.step)
			}
			app := builder.Create(ctx, t, r)
			stop := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).
				WithBlocks(0, 9).WithInputBounds(0, 2).Build()
			next := repotest.NewEpochBuilder(app.ID).WithIndex(2).WithStatus(model.EpochStatus_Closed).
				WithBlocks(20, 29).WithInputBounds(2, 4).Build()
			input := func(index, block uint64) *model.Input {
				return repotest.NewInputBuilder().WithIndex(index).WithBlockNumber(block).Build()
			}
			epochs := map[*model.Epoch][]*model.Input{stop: {input(0, 6), input(1, 9)}, next: {input(2, 24), input(3, 28)}}
			if app.IsDaveConsensus() {
				empty := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Closed).
					WithBlocks(9, 20).WithInputBounds(2, 2).Build()
				epochs[empty] = nil
			}
			require.NoError(t, r.CreateEpochsAndInputs(ctx, app, epochs, 29))

			proof := repotest.DummyTerminalStateProof()
			require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
				InputIndex: 0, EpochIndex: stop.Index, Status: model.InputCompletionStatus_MachineHalted,
				StateProof: *proof, IsDaveConsensus: app.IsDaveConsensus(), PaddingRepetitions: model.InputHashCollectionCapacity,
			}))
			stored, err := r.GetEpoch(ctx, app.Name, stop.Index)
			require.NoError(t, err)
			require.True(t, stored.MachineStopped)
			require.Equal(t, model.EpochStatus_Closed, stored.Status)
			require.ErrorIs(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
				InputIndex: 1, EpochIndex: stop.Index, Status: model.InputCompletionStatus_Accepted, StateProof: *proof,
			}), repository.ErrAdvanceAfterTerminal)

			batch, err := r.StoreStoppedInputs(ctx, app.ID, 1)
			require.NoError(t, err)
			require.Equal(t, uint64(1), batch.FirstInput)
			require.Equal(t, uint64(1), batch.InputCount)
			require.Equal(t, []uint64{0}, batch.Epochs)
			require.Equal(t, model.InputCompletionStatus_MachineHalted, batch.StopStatus)
			if app.IsDaveConsensus() {
				require.Equal(t, uint64(2), batch.PublishedEpochs)
			} else {
				require.Equal(t, uint64(1), batch.PublishedEpochs)
			}

			batch, err = r.StoreStoppedInputs(ctx, app.ID, 5)
			require.NoError(t, err)
			require.Equal(t, uint64(2), batch.InputCount)
			require.Equal(t, uint64(1), batch.PublishedEpochs)
			batch, err = r.StoreStoppedInputs(ctx, app.ID, 5)
			require.NoError(t, err)
			require.Zero(t, batch.InputCount)
			require.Zero(t, batch.PublishedEpochs)

			for i := uint64(1); i < 4; i++ {
				got, err := r.GetInput(ctx, app.Name, i)
				require.NoError(t, err)
				require.Equal(t, model.InputCompletionStatus_NotExecuted, got.Status)
				require.Equal(t, &proof.MachineHash, got.MachineHash)
				require.Equal(t, &proof.TxBufferDataBlock, got.TxBufferDataBlock)
				require.Nil(t, got.ExceptionData)
				require.Nil(t, got.SnapshotURI)
			}

			for row := range epochs {
				current, err := r.GetEpoch(ctx, app.Name, row.Index)
				require.NoError(t, err)
				require.True(t, current.MachineStopped)
				require.False(t, current.Settles())
				require.Equal(t, model.EpochStatus_InputsProcessed, current.Status)
				savedProof, err := current.StateProof()
				require.NoError(t, err)
				require.Equal(t, *proof, savedProof)
				if app.IsDaveConsensus() {
					hashes, err := r.ListEpochStateHashes(ctx, app.ID, row.Index, nil, 4)
					require.NoError(t, err)
					require.Equal(t, row.InputIndexUpperBound-row.InputIndexLowerBound, uint64(len(hashes)))
					expected := proof.MachineHash
					for range test.height {
						expected = crypto.Keccak256Hash(expected[:], expected[:])
					}
					for i, hash := range hashes {
						require.Equal(t, uint64(i), hash.Index)
						require.Equal(t, row.InputIndexLowerBound+uint64(i), hash.InputIndex)
						require.Equal(t, common.Hash(expected), hash.MachineHash)
						require.Equal(t, model.InputHashCollectionCapacity, hash.Repetitions)
					}
				}
			}
			current, err := r.GetApplication(ctx, app.Name)
			require.NoError(t, err)
			require.Equal(t, uint64(4), current.ProcessedInputs)
			require.Equal(t, &model.ApplicationProblem{
				EpochIndex: 0, Kind: model.ApplicationStatus_MachineHalted, InputIndex: new(uint64(0)),
			}, current.MachineStop)
			listed, _, err := r.ListApplications(ctx, repository.ApplicationFilter{Statuses: []model.ApplicationStatus{
				model.ApplicationStatus_MachineHalted,
			}}, repository.Pagination{}, false)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, current.MachineStop, listed[0].MachineStop)
			replay, err := r.ReplaySummary(ctx, app.IApplicationAddress, repository.ReplayVerificationFull)
			require.NoError(t, err)
			require.Equal(t, uint64(1), replay.ProcessedInputs)
			records, err := r.ReplayPage(ctx, repository.ReplayPageRequest{ApplicationID: app.ID, ToInputExclusive: 1,
				Limit: 2, Verification: repository.ReplayVerificationCanonical})
			require.NoError(t, err)
			require.Len(t, records, 1)
			require.Equal(t, model.InputCompletionStatus_MachineHalted, records[0].Input.Status)
			_, err = r.db.Exec(ctx, `UPDATE epoch SET machine_stopped=false WHERE application_id=$1 AND index=0`, app.ID)
			require.ErrorContains(t, err, "cannot clear machine_stopped")
		})
	}
}

func TestStoppedBatchRollsBackProofCursorAndHashesTogether(t *testing.T) {
	r, app, epoch, res := prtInputStopFixture(t, model.InputCompletionStatus_MachineHalted)
	ctx := t.Context()
	_, err := r.db.Exec(ctx, `ALTER TABLE application ADD CONSTRAINT refuse_stopped_cursor CHECK (processed_inputs < 2) NOT VALID`)
	require.NoError(t, err)
	_, err = r.StoreStoppedInputs(ctx, app.ID, 1)
	require.ErrorContains(t, err, "refuse_stopped_cursor")

	current, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, uint64(1), current.ProcessedInputs)
	before, err := r.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, before.Status)
	require.True(t, before.MachineStopped)
	input, err := r.GetInput(ctx, app.Name, 1)
	require.NoError(t, err)
	require.Equal(t, model.InputCompletionStatus_None, input.Status)
	count, err := r.CountEpochStateHashes(ctx, app.ID, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, uint64(1), count)

	_, err = r.db.Exec(ctx, `ALTER TABLE application DROP CONSTRAINT refuse_stopped_cursor`)
	require.NoError(t, err)
	batch, err := r.StoreStoppedInputs(ctx, app.ID, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), batch.InputCount)
	after, err := r.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, after.Status)
	proof, err := after.StateProof()
	require.NoError(t, err)
	require.Equal(t, res.StateProof, proof)
}

func TestStoppedRootForeclosurePreservesConcurrentValidatorEvidence(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("foreclosure_before_claim=%t", early), func(t *testing.T) {
			r, app, epoch, _ := prtInputStopFixture(t, model.InputCompletionStatus_MachineHalted)
			ctx := t.Context()
			endpoint, err := db.GetTestDatabaseEndpoint()
			require.NoError(t, err)
			other, err := NewPostgresRepository(ctx, endpoint, 1, 0)
			require.NoError(t, err)
			defer other.Close()

			batch, err := r.StoreStoppedInputs(ctx, app.ID, 1)
			require.NoError(t, err)
			require.Equal(t, uint64(1), batch.PublishedEpochs)
			calculated, err := r.GetEpoch(ctx, app.Name, epoch.Index)
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_InputsProcessed, calculated.Status)
			calculated.CalculatedOutputsRoot = calculated.TxBufferDataBlock
			calculated.Commitment = new(repotest.UniqueHash())
			calculated.CommitmentProof = make([]common.Hash, repotest.CanonicalPRTRootHeight)
			request := prepareForeclosureFixture(t, r, app, prtForeclosureHead)
			if early {
				result, err := other.MarkForeclosedEpochs(ctx, request)
				require.NoError(t, err)
				require.EqualValues(t, 1, result.Changed)
			}
			require.NoError(t, r.StoreClaimAndProofs(ctx, calculated, nil))
			result, err := other.MarkForeclosedEpochs(ctx, request)
			require.NoError(t, err)
			if early {
				require.Zero(t, result.Changed)
			} else {
				require.EqualValues(t, 1, result.Changed)
			}
			retired, err := r.GetEpoch(ctx, app.Name, epoch.Index)
			require.NoError(t, err)
			require.True(t, retired.MachineStopped)
			require.True(t, retired.Foreclosed)
			require.Equal(t, model.EpochStatus_ClaimComputed, retired.Status)
			require.Equal(t, calculated.Commitment, retired.Commitment)
			require.Equal(t, calculated.CalculatedOutputsRoot, retired.CalculatedOutputsRoot)
			require.True(t, retired.HasCompleteStateProof())
		})
	}
}

func TestStoppedBatchDistinguishesClosedGapFromOpenWait(t *testing.T) {
	r, app, epoch, _ := prtInputStopFixture(t, model.InputCompletionStatus_MachineHalted)
	ctx := t.Context()
	_, err := r.db.Exec(ctx, `DELETE FROM input WHERE epoch_application_id=$1 AND index=1`, app.ID)
	require.NoError(t, err)
	_, err = r.StoreStoppedInputs(ctx, app.ID, 100)
	require.ErrorIs(t, err, repository.ErrAdvanceCursorMismatch)
	after, err := r.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, after.Status)
	current, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.EqualValues(t, 1, current.ProcessedInputs)

	openApp := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	open := repotest.NewEpochBuilder(openApp.ID).WithStatus(model.EpochStatus_Open).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, r.CreateEpochsAndInputs(ctx, openApp, map[*model.Epoch][]*model.Input{open: {input}}, 10))
	require.NoError(t, r.StoreAdvanceResult(ctx, openApp.ID, &model.AdvanceResult{
		EpochIndex: open.Index, InputIndex: 0, Status: model.InputCompletionStatus_MachineHalted,
		StateProof: *repotest.DummyTerminalStateProof(), IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity,
	}))
	batch, err := r.StoreStoppedInputs(ctx, openApp.ID, 100)
	require.NoError(t, err)
	require.Zero(t, batch.InputCount)
	require.Zero(t, batch.PublishedEpochs)
}

func TestStoppedBatchPublishesPreviouslyReadyEpochAndSuccessor(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_Authority).WithEpochLength(10).Create(ctx, t, r)
	stop := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	next := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Closed).
		WithBlocks(10, 19).WithInputBounds(1, 2).Build()
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{
		stop: {repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()},
		next: {repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(15).Build()},
	}, 19))
	require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
		EpochIndex: stop.Index, InputIndex: 0, Status: model.InputCompletionStatus_MachineHalted,
		StateProof: *repotest.DummyTerminalStateProof(),
	}))
	batch, err := r.StoreStoppedInputs(ctx, app.ID, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, batch.InputCount)
	require.EqualValues(t, 2, batch.PublishedEpochs)
	stored, err := r.GetEpoch(ctx, app.Name, next.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
	require.True(t, stored.MachineStopped)
}

func TestStoppedBatchDrainsEmptySealsBeforeCompletingLaterInput(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	stop := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	next := repotest.NewEpochBuilder(app.ID).WithIndex(3).WithStatus(model.EpochStatus_Closed).
		WithBlocks(20, 29).WithInputBounds(1, 2).Build()
	epochs := map[*model.Epoch][]*model.Input{
		stop: {repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()},
		next: {repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(25).Build()},
	}
	for _, index := range []uint64{1, 2} {
		empty := repotest.NewEpochBuilder(app.ID).WithIndex(index).WithStatus(model.EpochStatus_Closed).
			WithBlocks(9, 20).WithInputBounds(1, 1).Build()
		epochs[empty] = nil
	}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app, epochs, 29))
	require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
		EpochIndex: stop.Index, InputIndex: 0, Status: model.InputCompletionStatus_MachineHalted,
		StateProof: *repotest.DummyTerminalStateProof(), IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity,
	}))
	batch, err := r.StoreStoppedInputs(ctx, app.ID, 1)
	require.NoError(t, err)
	require.Zero(t, batch.InputCount)
	require.EqualValues(t, 2, batch.PublishedEpochs)
	input, err := r.GetInput(ctx, app.Name, 1)
	require.NoError(t, err)
	require.Equal(t, model.InputCompletionStatus_None, input.Status)

	batch, err = r.StoreStoppedInputs(ctx, app.ID, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, batch.InputCount)
	require.EqualValues(t, 2, batch.PublishedEpochs)
	stored, err := r.GetEpoch(ctx, app.Name, next.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
	require.True(t, stored.MachineStopped)
}
