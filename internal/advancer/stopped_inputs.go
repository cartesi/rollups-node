// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

const (
	machineStopClockState   = "clock_state"
	machineStopClockTimeout = 500 * time.Millisecond
)

func (s *Service) stepStoppedApplications(ctx context.Context) (bool, error) {
	apps, _, err := s.repository.ListApplications(ctx, repository.ApplicationFilter{
		Enabled: new(true),
		Statuses: []model.ApplicationStatus{
			model.ApplicationStatus_GuestException, model.ApplicationStatus_MachineHalted,
			model.ApplicationStatus_McycleOverflow, model.ApplicationStatus_UnexpectedYield,
		},
	}, repository.Pagination{}, false)
	if err != nil {
		return false, fmt.Errorf("list stopped applications: %w", err)
	}

	var work bool
	var errs []error
	for _, app := range apps {
		if err := ctx.Err(); err != nil {
			return work, errors.Join(append(errs, err)...)
		}
		if _, reported := s.reportedMachineStops[app.ID]; !reported && app.MachineStop != nil {
			if err := s.reportPersistedMachineStop(ctx, app); err != nil {
				errs = append(errs, err)
			}
		}
		batch, err := s.repository.StoreStoppedInputs(ctx, app.ID, s.inputBatchSize)
		if err != nil {
			errs = append(errs, fmt.Errorf("continue stopped application %s: %w", app.Name, err))
			continue
		}
		work = work || batch.InputCount > 0 || batch.PublishedEpochs > 0
		if batch.WaitingForPredecessor != nil {
			s.Logger.Debug("Stopped epoch awaits its predecessor state proof",
				"application", app.Name, "address", app.IApplicationAddress, "epoch_index", *batch.WaitingForPredecessor)
		}
		if batch.InputCount > 0 {
			s.Logger.Warn("Inputs were not executed because the application stopped",
				"condition", "inputs_not_executed", "application", app.Name, "address", app.IApplicationAddress,
				"first_input_index", batch.FirstInput, "last_input_index", batch.FirstInput+batch.InputCount-1,
				"epoch_indexes", batch.Epochs, "stop_input_index", *batch.Stop.InputIndex,
				"stop_kind", batch.Stop.Kind, "stop_completion_status", batch.StopStatus)
		}
	}
	return work, errors.Join(errs...)
}

// Recover the notice after a restart or an unconfirmed response to the stop write.
func (s *Service) reportPersistedMachineStop(ctx context.Context, app *model.Application) error {
	stop := app.MachineStop
	if stop.InputIndex == nil {
		return fmt.Errorf("application %s has a stop without an input index", app.Name)
	}
	index := *stop.InputIndex
	inputs, _, err := s.repository.ListInputs(ctx, app.Name,
		repository.InputFilter{EpochIndex: &stop.EpochIndex, IndexRange: &repository.Range{Start: index, End: index}},
		repository.Pagination{Limit: 1}, false)
	if err != nil {
		return fmt.Errorf("read stopped input for %s: %w", app.Name, err)
	}
	if len(inputs) != 1 || inputs[0].MachineHash == nil {
		return fmt.Errorf("read stopped input %d for %s: %w", index, app.Name, repository.ErrInvalidStateProof)
	}
	input := inputs[0]
	status, terminal := input.Status.TerminalApplicationStatus()
	if !terminal || status != stop.Kind {
		return fmt.Errorf("stopped input %d for %s has inconsistent status %q", index, app.Name, input.Status)
	}
	s.reportMachineStop(ctx, app, stop.EpochIndex, index, input.Status, *input.MachineHash)
	return nil
}

func (s *Service) reportMachineStop(ctx context.Context, app *model.Application, epoch, input uint64,
	completion model.InputCompletionStatus, hash common.Hash,
) {
	status, _ := completion.TerminalApplicationStatus()
	attrs := []any{
		"condition", "application_machine_stopped", "application", app.Name, "address", app.IApplicationAddress,
		"epoch", epoch, "input", input, "completion_status", completion,
		"application_status", status, "machine_hash", hash,
	}
	if app.IsDaveConsensus() {
		attrs = append(attrs, s.machineStopClock(ctx, app, epoch)...)
	} else {
		attrs = append(attrs, machineStopClockState, "stage_not_checked")
	}
	message := "Application execution terminated. The true epoch result cannot be accepted. The guardian must foreclose."
	if app.IsForeclosed() {
		message = "Application execution terminated. The application is already foreclosed."
	}
	s.Logger.Error(message, attrs...)
	if s.reportedMachineStops == nil {
		s.reportedMachineStops = make(map[int64]struct{})
	}
	s.reportedMachineStops[app.ID] = struct{}{}
}

func (s *Service) machineStopClock(ctx context.Context, app *model.Application, epoch uint64) []any {
	// Deadline enrichment must not delay the stop notice behind a slow database.
	ctx, cancel := context.WithTimeout(ctx, machineStopClockTimeout)
	defer cancel()
	clock, err := prtprotection.StoredEpochClock(ctx, s.repository, app, epoch)
	switch {
	case err != nil:
		return []any{machineStopClockState, "unavailable", "clock_error", err}
	case clock == nil:
		return []any{machineStopClockState, "no_stored_root"}
	case clock.ClosingBlock == nil:
		return []any{machineStopClockState, "unavailable", "root_tournament", clock.Root, "clock_error", clock.Err}
	default:
		return []any{machineStopClockState, "join_window", "root_tournament", clock.Root,
			"join_close_block", *clock.ClosingBlock, "clock_source", clock.Source}
	}
}
