// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type measuredCandidate struct {
	*DummyMachineInstanceMock
	identity model.AdvancerMachineIdentity
	closed   bool
}

func (c *measuredCandidate) LoadedIdentity() (model.AdvancerMachineIdentity, error) {
	return c.identity, nil
}

func (c *measuredCandidate) Close() error {
	c.closed = true
	return nil
}

func TestManagerIdentityWritePrecedesExposureAndRetriesThroughLoad(t *testing.T) {
	prt := &model.Application{ID: 1, Name: "measured-prt", ConsensusType: model.Consensus_PRT}
	authority := &model.Application{ID: 2, Name: "healthy-sibling", ConsensusType: model.Consensus_Authority}
	repo := &MockMachineRepository{}
	repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
		Return([]*model.Application{prt, authority}, uint64(2), nil).Twice()
	repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
		Return([]*model.Application(nil), uint64(0), nil).Twice()
	want := model.AdvancerMachineIdentity{MarchID: 22, PristineHash: model.UarchPristineStateHash(), Version: 22007}
	var candidates []*measuredCandidate
	factory := &MockMachineInstanceFactory{TemplateFn: func(app *model.Application) (MachineInstance, error) {
		candidate := &measuredCandidate{DummyMachineInstanceMock: &DummyMachineInstanceMock{application: app}, identity: want}
		if app == prt {
			candidates = append(candidates, candidate)
		}
		return candidate, nil
	}}
	var m *MachineManager
	var writes, replays int
	var logs bytes.Buffer
	m = NewMachineManager(repo, slog.New(slog.NewTextHandler(&logs, nil)), true, 1, WithInstanceFactory(factory),
		withReplayRun(func(
			_ context.Context, _ repository.ReplayRepository, _ replay.Executor, opts replay.Options,
		) (replay.Result, error) {
			if opts.Application.ID == prt.ID {
				replays++
			}
			return replay.Result{}, nil
		}),
		WithAdvancerIdentityWriter(func(_ context.Context, identity model.AdvancerMachineIdentity) (json.RawMessage, error) {
			writes++
			require.False(t, m.HasMachine(prt.ID))
			require.Equal(t, writes, replays)
			require.Equal(t, want, identity)
			if writes == 1 {
				return nil, repository.ErrLockTimeout
			}
			return nil, nil
		}))
	defer m.Close()

	require.NoError(t, m.UpdateMachines(t.Context(), nil))
	require.False(t, m.HasMachine(prt.ID))
	require.True(t, candidates[0].closed)
	require.True(t, m.HasMachine(authority.ID))
	require.Contains(t, logs.String(), `level=WARN msg="Advancer machine identity write deferred"`)
	require.Contains(t, logs.String(), "cause=database_lock_timeout")
	require.Contains(t, logs.String(), "emulator_version=0.22.7")
	require.NoError(t, m.UpdateMachines(t.Context(), nil))
	require.True(t, m.HasMachine(prt.ID))
	require.Len(t, candidates, 2)
	require.False(t, candidates[1].closed)
	require.Equal(t, 2, writes)
}

type runtimeIdentityLogCapture struct {
	records []slog.Record
}

func (h *runtimeIdentityLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *runtimeIdentityLogCapture) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record.Clone())
	return nil
}
func (h *runtimeIdentityLogCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *runtimeIdentityLogCapture) WithGroup(string) slog.Handler      { return h }

func TestCandidateIdentityWriteReportsPassChangeAndMalformedPredecessor(t *testing.T) {
	current := model.AdvancerMachineIdentity{MarchID: 22, PristineHash: common.Hash{1}, Version: 22007}
	old := model.AdvancerMachineIdentity{MarchID: 29, PristineHash: common.Hash{2}, Version: 21003}
	same, err := json.Marshal(current)
	require.NoError(t, err)
	previous, err := json.Marshal(old)
	require.NoError(t, err)
	for _, test := range []struct {
		name          string
		previous      json.RawMessage
		level         slog.Level
		message       string
		previousAttrs map[string]any
	}{
		{name: "pass", previous: same, level: slog.LevelInfo, message: "Recorded loaded Advancer machine identity"},
		{
			name: "changed", previous: previous, level: slog.LevelWarn, message: "Advancer machine identity changed",
			previousAttrs: map[string]any{
				"previous_marchid":                   old.MarchID,
				"previous_uarch_pristine_state_hash": old.PristineHash,
				"previous_emulator_version":          "0.21.3",
			},
		},
		{
			name: "malformed", previous: json.RawMessage(`{"marchid":29}`),
			level: slog.LevelWarn, message: "Replaced malformed Advancer machine identity",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := MachineManager{writeIdentity: func(_ context.Context, got model.AdvancerMachineIdentity) (json.RawMessage, error) {
				require.Equal(t, current, got)
				return test.previous, nil
			}}
			capture := &runtimeIdentityLogCapture{}
			candidate := &measuredCandidate{identity: current}
			require.NoError(t, manager.storeCandidateIdentity(t.Context(), candidate, slog.New(capture)))
			require.Len(t, capture.records, 1)
			record := capture.records[0]
			require.Equal(t, test.level, record.Level)
			require.Equal(t, test.message, record.Message)
			want := map[string]any{
				"marchid":                   current.MarchID,
				"uarch_pristine_state_hash": current.PristineHash,
				"emulator_version":          "0.22.7",
			}
			maps.Copy(want, test.previousAttrs)
			got := make(map[string]any, record.NumAttrs())
			record.Attrs(func(attr slog.Attr) bool {
				got[attr.Key] = attr.Value.Any()
				return true
			})
			require.Equal(t, len(want), record.NumAttrs())
			require.Equal(t, want, got)
		})
	}
}

func TestManagerRecordsIdentityAfterReplayFromSnapshot(t *testing.T) {
	app := &model.Application{ID: 2, Name: "snapshot-prt", ConsensusType: model.Consensus_PRT,
		ExecutionParameters: model.ExecutionParameters{MaxConcurrentInspects: 1}}
	runtime := managerNativeYieldGuest(t, emulator.ManualYieldReasonAccepted, true)
	repo := &MockMachineRepository{}
	repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
		Return([]*model.Application{app}, uint64(1), nil).Once()
	repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
		Return([]*model.Application(nil), uint64(0), nil).Once()
	factory := &MockMachineInstanceFactory{TemplateFn: func(*model.Application) (MachineInstance, error) {
		t.Fatal("registered snapshot must be used")
		return nil, nil
	}}
	var manager *MachineManager
	replayed := false
	writes := 0
	manager = NewMachineManager(repo, slog.New(slog.NewTextHandler(io.Discard, nil)), true, 1,
		WithInstanceFactory(factory),
		WithBoundaryLoader(testBoundaryLoader(func() (machine.Machine, uint64, error) {
			return runtime, 3, nil
		})),
		withReplayRun(func(_ context.Context, _ repository.ReplayRepository, _ replay.Executor,
			options replay.Options,
		) (replay.Result, error) {
			require.EqualValues(t, 3, options.FromInput)
			replayed = true
			return replay.Result{}, nil
		}),
		WithAdvancerIdentityWriter(func(_ context.Context, identity model.AdvancerMachineIdentity) (json.RawMessage, error) {
			require.True(t, replayed)
			require.False(t, manager.HasMachine(app.ID))
			require.Equal(t, model.AdvancerMachineIdentity{
				MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(),
				Version: model.EmulatorVersion(emulator.GetVersion()),
			}, identity)
			writes++
			return nil, nil
		}))
	defer manager.Close()

	require.NoError(t, manager.UpdateMachines(t.Context(), nil))
	require.Equal(t, 1, writes)
	require.True(t, manager.HasMachine(app.ID))
}

func TestCandidateIdentityWriteIsQuietOnlyOnShutdownCancellation(t *testing.T) {
	for _, shutdown := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		var logs bytes.Buffer
		writeErr := errors.New("database write interrupted")
		manager := MachineManager{writeIdentity: func(context.Context, model.AdvancerMachineIdentity) (json.RawMessage, error) {
			if shutdown {
				cancel()
			}
			return nil, writeErr
		}}
		candidate := &measuredCandidate{identity: model.AdvancerMachineIdentity{
			MarchID: model.CartesiMachineMarchID, PristineHash: model.UarchPristineStateHash(), Version: 22000,
		}}
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		want := writeErr
		if shutdown {
			want = context.Canceled
		}
		require.ErrorIs(t, manager.storeCandidateIdentity(ctx, candidate, logger), want)
		require.Equal(t, !shutdown, bytes.Contains(logs.Bytes(), []byte("level=ERROR")))
		cancel()
	}
}
