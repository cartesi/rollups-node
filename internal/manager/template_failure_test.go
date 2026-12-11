// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestTemplateHashMismatchPersistsFailure(t *testing.T) {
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
	repo, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	require.NoError(t, err)
	defer repo.Close()

	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	// A raw hash may contain byte sequences that PostgreSQL cannot store as UTF-8 text.
	loadedHash := common.BytesToHash(bytes.Repeat([]byte{0xff}, common.HashLength))
	runtimeFactory := &DefaultMachineRuntimeFactory{
		CheckTemplateHash: true,
		// Report the loaded root as machine.Load reports a root that differs from the expected one.
		loader: func(_ context.Context, _ *slog.Logger, config *machine.MachineConfig) (machine.Machine, error) {
			require.NotNil(t, config.ExpectedTemplateRoot)
			return nil, &machine.TemplateRootMismatch{Expected: *config.ExpectedTemplateRoot, Observed: machine.Hash(loadedHash)}
		},
	}
	instanceFactory := &realMachineInstanceFactory{runtimeFactory: runtimeFactory}
	manager := NewMachineManager(repo, slog.New(slog.DiscardHandler), true, 10, WithInstanceFactory(instanceFactory))
	defer manager.Close()

	updateErr := manager.UpdateMachines(ctx, nil)
	persisted, err := repo.GetApplication(ctx, app.IApplicationAddress.Hex())
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Failed, persisted.Status, "refresh machines: %v", updateErr)
	require.NoError(t, updateErr)
	require.NotNil(t, persisted.Reason)
	require.Contains(t, *persisted.Reason, "machine hash mismatch: expected "+app.TemplateHash.Hex()+", got "+loadedHash.Hex())
	require.False(t, manager.HasPendingApplicationFailures())
}

func TestTemplateFailurePersistsWithRetryAndSibling(t *testing.T) {
	app := &model.Application{
		ID: 1, Name: "failed-template", IApplicationAddress: common.HexToAddress("0x123"),
		Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_PRT,
	}
	sibling := &model.Application{
		ID: 2, Name: "healthy-template", IApplicationAddress: common.HexToAddress("0x456"),
		Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
	}
	repo := &MockMachineRepository{}
	repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
		Return([]*model.Application{app, sibling}, uint64(2), nil).Twice()
	repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
		Return([]*model.Application{}, uint64(0), nil).Twice()
	root := common.HexToAddress("0x789")
	epoch := &model.Epoch{
		ApplicationID: app.ID, Index: 3, LastBlock: 100,
		TournamentAddress: &root, Status: model.EpochStatus_Closed,
	}
	repo.On("ListEpochs", mock.Anything, app.IApplicationAddress.Hex(), repository.EpochFilter{
		HasTournament: new(true), Status: model.NonTerminalEpochStatuses(),
	}, repository.Pagination{}, false).Return([]*model.Epoch{epoch}, uint64(1), nil).Once()
	repo.On("GetTournament", mock.Anything, app.IApplicationAddress.Hex(), root.Hex()).Return(&model.Tournament{
		ApplicationID: app.ID, EpochIndex: epoch.Index, Address: root, StartInstant: 100, Allowance: 50,
	}, nil).Once()

	factoryErr := errors.New("template configuration is incompatible")
	writeErr, readErr := errors.New("status write unavailable"), errors.New("status read unavailable")
	partial := &DummyMachineInstanceMock{application: app, closeError: errors.New("partial close failed")}
	healthy := &DummyMachineInstanceMock{application: sibling}
	factory := &MockMachineInstanceFactory{TemplateFn: func(current *model.Application) (MachineInstance, error) {
		if current.ID == app.ID {
			return partial, factoryErr
		}
		return healthy, nil
	}}
	var output bytes.Buffer
	manager := newTestMachineManager(repo, captureLogger(&output), false, 10, WithInstanceFactory(factory))
	t.Cleanup(manager.Close)
	wantReason := "failed to create machine instance: template configuration is incompatible"
	statusWrite := func() *mock.Call {
		return repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed,
			mock.MatchedBy(func(reason *string) bool { return reason != nil && *reason == wantReason })).
			Run(func(mock.Arguments) {
				require.Equal(t, 1, partial.closeCalls)
				require.True(t, manager.HasPendingApplicationFailures())
			})
	}
	statusWrite().Return(writeErr).Once()
	repo.On("GetApplication", mock.Anything, app.IApplicationAddress.Hex()).Return(nil, readErr).Once()
	statusWrite().Return(nil).Once()

	err := manager.UpdateMachines(t.Context(), nil)
	require.ErrorIs(t, err, ErrApplicationFailureNotDurable)
	require.ErrorIs(t, err, writeErr)
	require.ErrorIs(t, err, readErr)
	require.True(t, manager.HasPendingApplicationFailures())
	require.False(t, manager.HasMachine(app.ID))
	require.True(t, manager.HasMachine(sibling.ID))
	require.Equal(t, 1, partial.closeCalls)
	require.Zero(t, partial.replayCalls)
	require.Equal(t, 1, healthy.replayCalls)
	require.Equal(t, 2, factory.TemplateCalls)
	require.Contains(t, output.String(), "level=ERROR")
	require.Contains(t, output.String(), "application=failed-template")
	require.Contains(t, output.String(), app.IApplicationAddress.Hex())
	require.Contains(t, output.String(), factoryErr.Error())
	require.Contains(t, output.String(), "join_close_block=150")
	require.Contains(t, output.String(), "epoch_index=3")

	require.NoError(t, manager.UpdateMachines(t.Context(), nil))
	require.False(t, manager.HasPendingApplicationFailures())
	require.Equal(t, model.ApplicationStatus_Failed, app.Status)
	require.NotNil(t, app.Reason)
	require.Equal(t, wantReason, *app.Reason)
	require.False(t, manager.HasMachine(app.ID))
	require.True(t, manager.HasMachine(sibling.ID))
	require.Equal(t, 2, factory.TemplateCalls)
	require.Equal(t, 1, partial.closeCalls)
	repo.AssertExpectations(t)
}

func TestTemplateFailureCancellation(t *testing.T) {
	dependencyErr := errors.New("template read failed")
	for _, tc := range []struct {
		name     string
		shutdown bool
		cause    error
		quiet    bool
	}{
		{"active cancellation", false, context.Canceled, false},
		{"shutdown cancellation", true, fmt.Errorf("load: %w", context.Canceled), true},
		{"shutdown joined cancellations", true, errors.Join(context.Canceled, context.Canceled), true},
		{"shutdown independent failure", true, errors.Join(context.Canceled, dependencyErr), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			app := &model.Application{
				ID: 5, Name: "cancellation-template", IApplicationAddress: common.HexToAddress("0x555"),
				Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
			}
			repo := &MockMachineRepository{}
			repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
				Return([]*model.Application{app}, uint64(1), nil).Once()
			repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
				Return([]*model.Application{}, uint64(0), nil).Once()

			partial := &DummyMachineInstanceMock{application: app}
			factory := &MockMachineInstanceFactory{TemplateFn: func(*model.Application) (MachineInstance, error) {
				if tc.shutdown {
					cancel()
				}
				return partial, tc.cause
			}}
			if !tc.quiet {
				write := repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed,
					mock.MatchedBy(func(reason *string) bool {
						return reason != nil && *reason == "failed to create machine instance: "+tc.cause.Error()
					}))
				if tc.shutdown {
					write.Return(context.Canceled).Once()
					repo.On("GetApplication", mock.Anything, app.IApplicationAddress.Hex()).Return(nil, context.Canceled).Once()
				} else {
					write.Return(nil).Once()
				}
			}
			var output bytes.Buffer
			manager := newTestMachineManager(repo, captureLogger(&output), false, 10, WithInstanceFactory(factory))
			t.Cleanup(manager.Close)
			err := manager.UpdateMachines(ctx, nil)
			if tc.shutdown {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				require.Equal(t, model.ApplicationStatus_Failed, app.Status)
			}
			require.Equal(t, 1, partial.closeCalls)
			require.Zero(t, partial.replayCalls)
			require.Equal(t, 1, factory.TemplateCalls)
			require.False(t, manager.HasMachine(app.ID))
			if tc.quiet {
				require.NotContains(t, output.String(), "level=ERROR")
				require.Equal(t, model.ApplicationStatus_OK, app.Status)
				require.False(t, manager.HasPendingApplicationFailures())
				repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			} else {
				require.Contains(t, output.String(), "level=ERROR")
				require.Contains(t, output.String(), context.Canceled.Error())
				if errors.Is(tc.cause, dependencyErr) {
					require.Contains(t, output.String(), dependencyErr.Error())
				}
				if tc.shutdown {
					require.True(t, manager.HasPendingApplicationFailures())
					require.ErrorIs(t, err, ErrApplicationFailureNotDurable)
				}
			}
			repo.AssertExpectations(t)
		})
	}
}

// A stop during a template load cancels the load. The real instance wrap keeps
// the load error as its only cause, so the manager sees only a cancellation: one
// DEBUG line, no ERROR and no FAILED write. A failed close of the partial
// runtime and a deadline are real failures: an ERROR and a FAILED write.
func TestTemplateLoadCanceledAtShutdownThroughInstanceWrap(t *testing.T) {
	closeErr := errors.New("partial runtime close failed")
	for _, tc := range []struct {
		name    string
		load    error
		failure error // nil when the load error is only a cancellation
	}{
		{"canceled load", errors.Join(machine.ErrCanceled, nil), nil},
		{"canceled load with a failed close", errors.Join(machine.ErrCanceled, closeErr), closeErr},
		{"deadline during the stop", errors.Join(machine.ErrDeadlineExceeded, nil), machine.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			app := &model.Application{
				ID: 6, Name: "canceled-template", IApplicationAddress: common.HexToAddress("0x666"),
				Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
				ExecutionParameters: model.ExecutionParameters{MaxConcurrentInspects: 1},
			}
			repo := &MockMachineRepository{}
			repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
				Return([]*model.Application{app}, uint64(1), nil).Once()
			repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
				Return([]*model.Application{}, uint64(0), nil).Once()
			if tc.failure != nil {
				repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed, mock.Anything).
					Return(context.Canceled).Once()
				repo.On("GetApplication", mock.Anything, app.IApplicationAddress.Hex()).Return(nil, context.Canceled).Once()
			}
			runtimeFactory := &DefaultMachineRuntimeFactory{
				loader: func(context.Context, *slog.Logger, *machine.MachineConfig) (machine.Machine, error) {
					cancel() // The stop arrives during the load.
					return nil, tc.load
				},
			}
			var output bytes.Buffer
			manager := newTestMachineManager(repo, captureLogger(&output), false, 10,
				WithInstanceFactory(&realMachineInstanceFactory{runtimeFactory: runtimeFactory}))
			t.Cleanup(manager.Close)

			err := manager.UpdateMachines(ctx, nil)

			if tc.failure == nil {
				require.True(t, errutil.IsOnlyCancellation(err), "update error: %v", err)
				require.Contains(t, output.String(), `level=DEBUG msg="NewFromTemplate canceled during shutdown"`)
				require.NotContains(t, output.String(), "level=ERROR")
				require.False(t, manager.HasPendingApplicationFailures())
			} else {
				require.Contains(t, output.String(), `level=ERROR msg="Failed to create machine instance"`)
				require.Contains(t, output.String(), tc.failure.Error())
			}
			repo.AssertExpectations(t)
		})
	}
}

// A stop during the startup replay cancels the input that the machine runs.
// The replay labels the cancellation as an execution error, which the failure
// classifier does not know: one DEBUG line, no ERROR, no FAILED write, and the
// candidate is closed. A known replay failure at a stop and an unknown failure
// without a stop keep their ERROR.
func TestReplayCanceledAtShutdownStaysQuiet(t *testing.T) {
	executionFailure := func(cause error) error {
		return fmt.Errorf("%w: epoch 0 input 0: %w", replay.ErrExecution, cause)
	}
	for _, tc := range []struct {
		name    string
		failure error // the replay result; nil runs the real replay until the stop
		stop    bool
		log     string
		fence   bool
	}{
		{"stop during an input", nil, true, `level=DEBUG msg="Machine replay canceled during shutdown"`, false},
		{"deadline during the stop", executionFailure(machine.ErrDeadlineExceeded), true,
			`level=ERROR msg="Machine replay exceeded its execution deadline; marking application failed"`, true},
		{"unknown failure without a stop", executionFailure(errors.New("could not read automatic yield")), false,
			`level=ERROR msg="Failed to replay machine"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			app := &model.Application{
				ID: 7, Name: "replay-stop", IApplicationAddress: common.HexToAddress("0x777"),
				Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority, ProcessedInputs: 1,
				ExecutionParameters: model.ExecutionParameters{MaxConcurrentInspects: 1},
			}
			repo := &MockMachineRepository{replayApplicationID: app.ID, replayConsensus: app.ConsensusType, replayCount: 1,
				replayRecords: []*model.ReplayRecord{{Input: model.ReplayInput{ApplicationID: app.ID, RawData: []byte("input")}}}}
			repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
				Return([]*model.Application{app}, uint64(1), nil).Once()
			repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
				Return([]*model.Application{}, uint64(0), nil).Once()
			if tc.fence {
				repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed, mock.Anything).
					Return(context.Canceled).Once()
				repo.On("GetApplication", mock.Anything, app.IApplicationAddress.Hex()).Return(nil, context.Canceled).Once()
			}
			var output bytes.Buffer
			logger := captureLogger(&output)
			// The guest loops when the replay resumes it, so only the stop ends the input.
			runtime, err := machine.Load(t.Context(), logger, machine.DefaultConfig(storeFinalBundleGuest(t, 0, 0)))
			require.NoError(t, err)
			instance, err := NewMachineInstanceWithFactory(t.Context(), app, 0, logger,
				&MockMachineRuntimeFactory{RuntimeToReturn: runtime})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, instance.Close()) })
			factory := &MockMachineInstanceFactory{TemplateFn: func(*model.Application) (MachineInstance, error) {
				if tc.failure == nil {
					time.AfterFunc(100*time.Millisecond, cancel) // The stop arrives while the guest runs.
				}
				return instance, nil
			}}
			run := replay.Run
			if tc.failure != nil {
				run = func(context.Context, repository.ReplayRepository, replay.Executor, replay.Options) (replay.Result, error) {
					if tc.stop {
						cancel()
					}
					return replay.Result{}, tc.failure
				}
			}
			manager := NewMachineManager(repo, logger, false, 1, WithInstanceFactory(factory), withReplayRun(run))
			t.Cleanup(manager.Close)

			err = manager.UpdateMachines(ctx, nil)

			require.Contains(t, output.String(), tc.log)
			if tc.stop {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			if tc.stop && !tc.fence {
				require.NotContains(t, output.String(), "level=ERROR")
			}
			require.Equal(t, tc.fence, manager.HasPendingApplicationFailures())
			require.False(t, manager.HasMachine(app.ID))
			_, err = instance.Hash(t.Context())
			require.ErrorIs(t, err, ErrMachineClosed, "the manager must close the candidate")
			repo.AssertExpectations(t)
		})
	}
}

func TestTemplateBoundaryFailureExplainsGuardianAction(t *testing.T) {
	for _, boundary := range []error{
		machine.ErrNotAtManualYield, machine.ErrRejected, machine.ErrException, machine.ErrUnexpectedYield,
	} {
		t.Run(boundary.Error(), func(t *testing.T) {
			app := &model.Application{
				ID: 1, Name: "bad-boundary", IApplicationAddress: common.HexToAddress("0x123"),
				Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: model.Consensus_Authority,
			}
			repo := &MockMachineRepository{}
			repo.On("ListApplications", mock.Anything, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false).
				Return([]*model.Application{app}, uint64(1), nil).Once()
			repo.On("ListApplications", mock.Anything, foreclosedMachineDrainFilter(), repository.Pagination{}, false).
				Return([]*model.Application{}, uint64(0), nil).Once()

			var reason *string
			repo.On("UpdateApplicationStatus", mock.Anything, app.ID, model.ApplicationStatus_Failed, mock.Anything).
				Run(func(args mock.Arguments) { reason = args.Get(3).(*string) }).Return(nil).Once()
			factory := &MockMachineInstanceFactory{Err: fmt.Errorf("load template: %w", boundary)}
			var output bytes.Buffer
			manager := newTestMachineManager(repo, captureLogger(&output), true, 10, WithInstanceFactory(factory))
			t.Cleanup(manager.Close)

			require.NoError(t, manager.UpdateMachines(t.Context(), nil))
			require.False(t, manager.HasMachine(app.ID))
			require.Equal(t, model.ApplicationStatus_Failed, app.Status)
			require.NotNil(t, reason)
			require.Equal(t, reason, app.Reason)
			require.Contains(t, output.String(), "level=ERROR")
			for _, message := range []string{
				"template must wait at a manual RX_ACCEPTED yield",
				"No true epoch result can be accepted",
				"The guardian must foreclose before a false result is accepted",
				boundary.Error(),
			} {
				require.Contains(t, *reason, message)
				require.Contains(t, output.String(), message)
			}
			repo.AssertExpectations(t)
		})
	}
}
