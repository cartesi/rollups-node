// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type testBoundaryLoader func() (machine.Machine, uint64, error)

func (f testBoundaryLoader) LoadNearest(context.Context, *model.Application, string, uint64, uint64) (machine.Machine, uint64, error) {
	return f()
}

func TestManagerWaitsForCatalogBeforeLoadingNewerBoundary(t *testing.T) {
	app := &model.Application{ID: 3, Name: "later-boundary", Status: model.ApplicationStatus_OK,
		ExecutionParameters: model.ExecutionParameters{MaxConcurrentInspects: 1}, ProcessedInputs: 1}
	r := &MockMachineRepository{}
	r.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
		Return([]*model.Application{app}, uint64(1), nil).Times(4)
	prepare := false
	factory := &MockMachineInstanceFactory{}
	m := NewMachineManager(r, slog.New(slog.NewTextHandler(io.Discard, nil)), false, 2, WithInstanceFactory(factory),
		WithBoundaryLoader(testBoundaryLoader(func() (machine.Machine, uint64, error) {
			require.True(t, prepare)
			return &MockRollupsMachine{}, 2, nil
		})), withReplayRun(func(
			_ context.Context, _ repository.ReplayRepository, _ replay.Executor, options replay.Options,
		) (replay.Result, error) {
			require.True(t, options.ToHead)
			require.Equal(t, uint64(2), options.FromInput)
			return replay.Result{}, nil
		}))
	defer m.Close()

	require.NoError(t, m.UpdateMachines(t.Context(), func(context.Context, *model.Application) error {
		return errors.New("catalog unavailable")
	}))
	require.False(t, m.HasMachine(app.ID))
	require.Zero(t, factory.TemplateCalls)

	require.NoError(t, m.UpdateMachines(t.Context(), func(context.Context, *model.Application) error {
		prepare = true
		return nil
	}))
	instance, ok := m.GetMachine(app.ID)
	require.True(t, ok)
	require.Equal(t, uint64(2), instance.ProcessedInputs())
	require.Zero(t, factory.TemplateCalls)
}

func TestManagerDistinguishesSnapshotLoadFailures(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		err      error
		template bool
		corrupt  bool
	}{
		{name: "empty catalog", err: snapshot.ErrNoBoundary, template: true},
		{name: "unknown catalog", err: errors.New("catalog query unavailable")},
		{name: "corruption", err: &machine.SnapshotRootMismatch{Expected: machine.Hash{1}, Observed: machine.Hash{2}}, corrupt: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			app := &model.Application{ID: 5, Name: "snapshot-load", Status: model.ApplicationStatus_OK}
			r := &MockMachineRepository{}
			r.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
				Return([]*model.Application{app}, uint64(1), nil).Twice()
			if scenario.corrupt {
				r.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Corrupted, mock.AnythingOfType("*string")).
					Return(nil).Once()
			}
			factory := &MockMachineInstanceFactory{Instance: &DummyMachineInstanceMock{application: app}}
			m := newTestMachineManager(r, slog.New(slog.NewTextHandler(io.Discard, nil)), false, 2,
				WithInstanceFactory(factory), WithBoundaryLoader(testBoundaryLoader(func() (machine.Machine, uint64, error) {
					return nil, 0, scenario.err
				})))
			defer m.Close()
			require.NoError(t, m.UpdateMachines(t.Context(), nil))
			require.Equal(t, scenario.template, m.HasMachine(app.ID))
			if scenario.corrupt {
				require.Equal(t, model.ApplicationStatus_Corrupted, app.Status)
			} else {
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
			}
			r.AssertExpectations(t)
		})
	}
}
