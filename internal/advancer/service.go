// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/manager"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
)

// Service is the main advancer service that processes inputs through Cartesi machines
type Service struct {
	service.TickServiceTemplate
	supervisor           service.Supervisor
	inputBatchSize       uint64
	snapshots            snapshotWriter
	repository           AdvancerRepository
	machineManager       manager.MachineProvider
	reportedMachineStops map[int64]struct{}
	versionWriter        repository.AdvancerIdentityWriter
	startupVersion       model.EmulatorVersion
	inputWindows         *inputWindows
}

// CreateInfo contains the configuration for creating an advancer service
type CreateInfo struct {
	Config     config.AdvancerConfig
	Logger     *slog.Logger
	Repository repository.Repository
	Machines   manager.MachineProvider
	Supervisor service.Supervisor
	Snapshots  *snapshot.Writer
}

// Create initializes a new advancer service
func Create(ctx context.Context, c *CreateInfo) (service.SupervisedService, error) {
	err := ctx.Err()
	if err != nil {
		return nil, err // This returns context.Canceled or context.DeadlineExceeded.
	}
	// This is a process-wide compatibility invariant, not an application
	// failure. Refuse advancer startup instead of retrying every application on
	// every tick while reporting a misleading healthy service.
	if err = machine.ValidateEmulatorComputationHashLimits(); err != nil {
		return nil, fmt.Errorf("invalid machine execution constants: %w", err)
	}
	if err = machine.ValidateEmulatorMarchID(); err != nil {
		return nil, fmt.Errorf("could not validate emulator architecture: %w", err)
	}

	if c.Supervisor == nil {
		return nil, fmt.Errorf("supervisor on advancer service Create is nil")
	}

	s := &Service{
		supervisor: c.Supervisor,
	}

	s.repository = c.Repository
	if s.repository == nil {
		return nil, fmt.Errorf("repository on advancer service Create is nil")
	}

	s.machineManager = c.Machines
	if s.machineManager == nil {
		return nil, fmt.Errorf("machine manager on advancer service Create is nil")
	}

	s.inputBatchSize = c.Config.AdvancerInputBatchSize
	if s.inputBatchSize == 0 {
		return nil, fmt.Errorf("advancer input batch size must be greater than 0")
	}
	limit, err := inputWindowLimit()
	if err != nil {
		return nil, err
	}
	s.inputWindows = newInputWindows(limit)

	if c.Snapshots == nil {
		return nil, fmt.Errorf("snapshot writer on advancer service Create is nil")
	}

	tickCfg := &service.TickServiceConfigs{
		BaseConfigs: service.BaseConfigs{
			Name:     config.ServiceAdvancer,
			Logger:   c.Logger,
			LogLevel: c.Config.LogLevel,
			LogColor: c.Config.LogColor,
		},
		PollInterval: c.Config.AdvancerPollingInterval,
	}
	err = service.InitTickServiceTemplate(&s.TickServiceTemplate, tickCfg, s)
	if err != nil {
		return nil, err
	}

	s.snapshots = c.Snapshots

	identity, identityErr := machine.LinkedEmulatorIdentity()
	version := model.EmulatorVersion(emulator.GetVersion())
	s.versionWriter = c.Repository
	s.startupVersion = version
	attrs := []any{
		"config", c.Config,
		"version", version.String(),
		"marchid", identity.RuntimeMarchID,
		"uarch_pristine_state_hash", identity.UarchPristineStateHash.Hex(),
	}
	if identityErr != nil {
		attrs = append(attrs, "identity_error", identityErr)
	}
	s.Logger.Info("Created", attrs...)

	return s, nil
}

// Service interface implementation
func (s *Service) Ready() bool {
	// This is a local fail-closed signal while application-failure durability
	// is unresolved. It cannot atomically revoke work already selected by a
	// separate process before that durable status becomes visible.
	return s.machineManager != nil && !s.machineManager.HasPendingApplicationFailures()
}

func (s *Service) Tick(ctx context.Context) (bool, error) {
	if s.versionWriter != nil {
		err := s.versionWriter.StoreAdvancerEmulatorVersion(ctx, s.startupVersion)
		switch {
		case err == nil:
			s.versionWriter = nil
		case errors.Is(ctx.Err(), context.Canceled):
			return false, nil
		case errors.Is(err, repository.ErrLockTimeout):
			s.Logger.Warn("Advancer startup version write deferred", "cause", "database_lock_timeout", "error", err)
		default:
			s.Logger.Error("Advancer startup version write deferred", "error", err)
		}
	}

	// Signal reschedule whenever work was done, even if some apps errored.
	// Failed apps are marked Failed and removed by the machine manager,
	// so they won't cause amplified retries on the next tick.
	// Without this, one failing app delays all healthy apps by a full poll interval.
	hadWork, err := s.Step(ctx)

	if ctx.Err() != nil {
		hadWork = false
		// Only cancellation caused by service shutdown is quiet. Preserve
		// independent failures, including those joined with cancellation.
		if errors.Is(ctx.Err(), context.Canceled) && errutil.IsOnlyCancellation(err) {
			s.Logger.Debug("Tick canceled during shutdown", "error", err)
			err = nil
		}
	}
	return hadWork, err
}
