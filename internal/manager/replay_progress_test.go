// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/stretchr/testify/require"
)

func TestManagerReplaysInputsCommittedDuringLoad(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		checkManagerReplayDuringLoad(t, model.InputCompletionStatus_Accepted)
	})
	t.Run("terminal", func(t *testing.T) {
		checkManagerReplayDuringLoad(t, model.InputCompletionStatus_MachineHalted)
	})
}

func checkManagerReplayDuringLoad(t *testing.T, status model.InputCompletionStatus) {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skipf("Skipping: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	releaseDatabase, err := db.LockTestPostgres(ctx, endpoint)
	require.NoError(t, err)
	defer releaseDatabase()
	require.NoError(t, db.SetupTestPostgres(endpoint))
	reader, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	require.NoError(t, err)
	defer reader.Close()
	writer, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	require.NoError(t, err)
	defer writer.Close()

	app := repotest.NewApplicationBuilder().Create(ctx, t, reader)
	inputs := []*model.Input{
		repotest.NewInputBuilder().WithRawData([]byte("first")).Build(),
		repotest.NewInputBuilder().WithIndex(1).WithRawData([]byte("second")).Build(),
	}
	if status.IsTerminal() {
		inputs = append(inputs, repotest.NewInputBuilder().WithIndex(2).WithRawData([]byte("after stop")).Build())
	}
	epoch := repotest.NewEpochBuilder(app.ID).WithInputBounds(0, uint64(len(inputs))).Build()
	require.NoError(t, writer.CreateEpochsAndInputs(
		ctx, app, map[*model.Epoch][]*model.Input{epoch: inputs}, 2,
	))

	results := []model.AdvanceResult{
		{InputIndex: 0, Status: model.InputCompletionStatus_Accepted, StateProof: *repotest.DummyStateProof()},
		{InputIndex: 1, Status: status, StateProof: *repotest.DummyStateProof()},
	}
	if status.IsTerminal() {
		results[1].StateProof = *repotest.DummyTerminalStateProof()
	}
	require.NoError(t, writer.StoreAdvanceResult(ctx, app.ID, &results[0]))
	instance := &replayProgressInstance{results: results, inputs: inputs}
	loadStarted := make(chan *model.Application, 1)
	continueLoad := make(chan struct{})
	instanceFactory := &MockMachineInstanceFactory{TemplateFn: func(listed *model.Application) (MachineInstance, error) {
		loadStarted <- listed
		select {
		case <-continueLoad:
			return instance, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	m := NewMachineManager(reader, slog.New(slog.NewTextHandler(io.Discard, nil)), 1, WithInstanceFactory(instanceFactory))
	defer m.Close()
	updating := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		updating <- m.UpdateMachines(ctx, nil)
	}()
	defer func() {
		cancel()
		<-done
	}()

	var listed *model.Application
	select {
	case listed = <-loadStarted:
		require.Equal(t, uint64(1), listed.ProcessedInputs)
	case err := <-updating:
		t.Fatalf("manager finished before loading the template: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.NoError(t, writer.StoreAdvanceResult(ctx, app.ID, &results[1]))
	if status.IsTerminal() {
		batch, err := writer.StoreStoppedInputs(ctx, app.ID, 1)
		require.NoError(t, err)
		require.EqualValues(t, 1, batch.InputCount)
	}
	close(continueLoad)
	select {
	case err := <-updating:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	persisted, err := reader.GetApplication(ctx, app.IApplicationAddress.Hex())
	require.NoError(t, err)
	require.False(t, m.HasPendingApplicationFailures())
	require.Equal(t, uint64(len(inputs)), persisted.ProcessedInputs)
	require.Equal(t, uint64(len(results)), instance.ProcessedInputs())
	installed, ok := m.GetMachine(app.ID)
	if status.IsTerminal() {
		require.Equal(t, model.ApplicationStatus_MachineHalted, persisted.Status)
		skipped, err := reader.GetInput(ctx, app.Name, 2)
		require.NoError(t, err)
		require.Equal(t, model.InputCompletionStatus_NotExecuted, skipped.Status)
		require.False(t, ok, "an application stopped by a durable terminal input must not have an active runtime")
		require.Equal(t, 1, instance.closeCalls)
	} else {
		require.Equal(t, model.ApplicationStatus_OK, persisted.Status)
		require.Nil(t, persisted.Reason)
		require.True(t, ok)
		require.Same(t, instance, installed)
	}

	// A bounded reader using the same older application row can still replay
	// just the original prefix, even though PostgreSQL now contains two inputs.
	bounded := &replayProgressInstance{results: results[:1], inputs: inputs[:1]}
	result, err := replay.Run(ctx, reader, bounded, replay.Options{
		Application: listed, ToInputExclusive: 1, BatchSize: 1,
		Verification: repository.ReplayVerificationCanonical,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), result.ReplayedInputs)
	require.Equal(t, uint64(1), bounded.ProcessedInputs())
}

type replayProgressInstance struct {
	DummyMachineInstanceMock
	results []model.AdvanceResult
	inputs  []*model.Input
}

func (m *replayProgressInstance) Advance(
	_ context.Context, input []byte, epochIndex uint64, inputIndex uint64, _ *model.PRTLayout,
) (*model.AdvanceResult, error) {
	if inputIndex >= uint64(len(m.results)) || inputIndex != m.processedInputs ||
		epochIndex != 0 || string(input) != string(m.inputs[inputIndex].RawData) {
		return nil, fmt.Errorf("unexpected replay of epoch %d input %d with data %q", epochIndex, inputIndex, input)
	}
	m.processedInputs++
	result := m.results[inputIndex]
	return &result, nil
}
