// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

type startupVersionWriter struct {
	repository.Repository
	store func(context.Context, model.EmulatorVersion) error
}

func (w startupVersionWriter) StoreAdvancerEmulatorVersion(ctx context.Context, version model.EmulatorVersion) error {
	return w.store(ctx, version)
}

func (w startupVersionWriter) ListApplications(context.Context, repository.ApplicationFilter, repository.Pagination,
	bool,
) ([]*model.Application, uint64, error) {
	return nil, 0, nil
}

func TestAdvancerWritesStartupVersionWithoutApplications(t *testing.T) {
	logs := &advancerLogCapture{}
	writes := 0
	writer := startupVersionWriter{store: func(_ context.Context, got model.EmulatorVersion) error {
		require.Equal(t, model.EmulatorVersion(emulator.GetVersion()), got)
		writes++
		if writes == 1 {
			return repository.ErrLockTimeout
		}
		return nil
	}}
	created, err := Create(t.Context(), &CreateInfo{
		Config: config.AdvancerConfig{AdvancerInputBatchSize: 1, AdvancerPollingInterval: time.Second},
		Logger: slog.New(logs), Repository: writer, Machines: newMockMachineManager(), Supervisor: newMockSupervisor(),
		Snapshots: &snapshot.Writer{},
	})
	require.NoError(t, err)
	service, ok := created.(*Service)
	require.True(t, ok)
	for range 3 {
		work, err := service.Tick(t.Context())
		require.NoError(t, err)
		require.False(t, work)
	}
	require.Equal(t, 2, writes, "retry the lock timeout and stop writing after success")
	require.True(t, logs.contains(slog.LevelWarn, "Advancer startup version write deferred"))
	require.False(t, logs.contains(slog.LevelError, "Advancer startup version write deferred"))
}

func TestAdvancerStartupVersionWriteQuietOnShutdown(t *testing.T) {
	service, err := newMockAdvancerService(newMockMachineManager(), &MockRepository{})
	require.NoError(t, err)
	logs := &advancerLogCapture{}
	service.Logger = slog.New(logs)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	service.versionWriter = startupVersionWriter{store: func(context.Context, model.EmulatorVersion) error {
		cancel()
		return errors.New("database write interrupted")
	}}
	work, err := service.Tick(ctx)
	require.NoError(t, err)
	require.False(t, work)
	require.False(t, logs.contains(slog.LevelError, "Advancer startup version write deferred"))
}
