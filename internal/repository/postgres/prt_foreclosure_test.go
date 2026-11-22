// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

const prtForeclosureHead = uint64(20)

func TestPRTForeclosureKeepsLocalComputationAndRootDuty(t *testing.T) {
	for _, computed := range []bool{false, true} {
		status := model.EpochStatus_Closed
		if computed {
			status = model.EpochStatus_ClaimComputed
		}
		t.Run(status.String(), func(t *testing.T) {
			r, app, epoch, request := deploymentDrainFixture(t, computed)
			require.Equal(t, status, epoch.Status)
			result, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.True(t, result.Ready, "a root winner and bond recovery are independent of the flag")
			require.EqualValues(t, 1, result.Changed)
			after, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
			require.NoError(t, err)
			expected := *epoch
			expected.Foreclosed, expected.UpdatedAt = true, after.UpdatedAt
			require.Equal(t, expected, *after)
			retained, err := r.HasUnpublishedEpochBeforeBlock(t.Context(), app.ID, prtForeclosureHead)
			require.NoError(t, err)
			require.Equal(t, !computed, retained, "the flag preserves the machine's duties")
			replay, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.True(t, replay.Ready)
			require.Zero(t, replay.Changed)
		})
	}
}

func prtInputStopFixture(t *testing.T, status model.InputCompletionStatus) (
	*PostgresRepository, *model.Application, *model.Epoch, *model.AdvanceResult,
) {
	t.Helper()
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(t.Context(), t, r)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).WithInputBounds(0, 2).Build()
	epoch.TournamentAddress = new(repotest.UniqueAddress())
	first := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	second := repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(6).Build()
	require.NoError(t, r.CreateEpochsAndInputs(t.Context(), app,
		map[*model.Epoch][]*model.Input{epoch: {first, second}}, prtForeclosureHead))
	result := &model.AdvanceResult{EpochIndex: epoch.Index, InputIndex: 0, Status: status,
		StateProof: *repotest.DummyTerminalStateProof(), IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity}
	if status == model.InputCompletionStatus_Exception {
		result.ExceptionData = []byte("terminal witness")
	}
	require.NoError(t, r.StoreAdvanceResult(t.Context(), app.ID, result))
	state, err := r.GetEpochCompletionState(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.NotNil(t, state.Problem)
	require.EqualValues(t, 0, state.Problem.EpochIndex)
	require.NotNil(t, state.Problem.InputIndex)
	require.EqualValues(t, 0, *state.Problem.InputIndex)
	require.Equal(t, state.Application.Status, state.Problem.Kind)
	_, err = r.db.Exec(t.Context(), `UPDATE application SET last_epoch_check_block=$2,last_input_check_block=$2 WHERE id=$1`,
		app.ID, prtForeclosureHead)
	require.NoError(t, err)
	epoch, err = r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	return r, app, epoch, result
}

func TestPRTForeclosurePreservesExecutionStopAndPendingInputs(t *testing.T) {
	for _, completion := range []model.InputCompletionStatus{
		model.InputCompletionStatus_Exception, model.InputCompletionStatus_MachineHalted,
	} {
		t.Run(completion.String(), func(t *testing.T) {
			r, app, epoch, _ := prtInputStopFixture(t, completion)
			before, err := r.GetEpochCompletionState(t.Context(), app.Name, epoch.Index)
			require.NoError(t, err)
			request := prepareForeclosureFixture(t, r, app, prtForeclosureHead)
			result, err := r.MarkForeclosedEpochs(t.Context(), request)
			require.NoError(t, err)
			require.EqualValues(t, 1, result.Changed)
			after, err := r.GetEpochCompletionState(t.Context(), app.Name, epoch.Index)
			require.NoError(t, err)
			require.Equal(t, before.Problem, after.Problem)
			state, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
			require.NoError(t, err)
			require.True(t, state.Foreclosed)
			require.True(t, state.MachineStopped)
			require.Equal(t, epoch.Status, state.Status)
			require.Nil(t, state.CalculatedOutputsRoot)
			var inputStatus string
			require.NoError(t, r.db.QueryRow(t.Context(),
				"SELECT status::text FROM input WHERE epoch_application_id=$1 AND index=1", app.ID).Scan(&inputStatus))
			require.Equal(t, model.InputCompletionStatus_None.String(), inputStatus)
		})
	}
}

func TestPRTMachinePublicationGateWaitsForEveryClosedDuty(t *testing.T) {
	r, app, first, request := deploymentDrainFixture(t, false)
	second := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithStatus(model.EpochStatus_Closed).
		WithBlocks(9, 9).WithInputBounds(1, 1).Build()
	second.TournamentAddress = new(repotest.UniqueAddress())
	require.NoError(t, r.CreateEpochsAndInputs(t.Context(), app,
		map[*model.Epoch][]*model.Input{second: {}}, prtForeclosureHead))
	result, err := r.MarkForeclosedEpochs(t.Context(), request)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Changed)
	firstProof := repotest.SnapshotStateProof(t.Context(), t, r, app.Name, first.InputIndexUpperBound)
	require.NoError(t, r.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, first.Index, firstProof,
		repotest.SnapshotBoundary(first.InputIndexUpperBound)))
	retained, err := r.HasUnpublishedEpochBeforeBlock(t.Context(), app.ID, prtForeclosureHead)
	require.NoError(t, err)
	require.True(t, retained, "a finalized target must not hide a sibling's finalization duty")
	secondProof := repotest.SnapshotStateProof(t.Context(), t, r, app.Name, second.InputIndexUpperBound)
	require.NoError(t, r.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, second.Index, secondProof,
		repotest.SnapshotBoundary(second.InputIndexUpperBound)))
	retained, err = r.HasUnpublishedEpochBeforeBlock(t.Context(), app.ID, prtForeclosureHead)
	require.NoError(t, err)
	require.False(t, retained, "validation and root comparison alone do not need a machine")
}
