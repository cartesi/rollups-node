// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/manager"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrInvalidMachines   = errors.New("machines must not be nil")
	ErrInvalidRepository = errors.New("repository must not be nil")

	ErrNoApp    = errors.New("no machine for application")
	ErrNoInputs = errors.New("no inputs")
)

// endedPass ends one application's pass without an error when another writer
// changed or removed the application after the pass read it. The next pass
// reads the applications and their epochs again.
type endedPass struct{ error }

func (e endedPass) Unwrap() error { return e.error }

func isEndedPass(err error) bool { return errors.As(err, new(endedPass)) }

// AdvancerRepository defines the repository interface needed by the Advancer service
type AdvancerRepository interface {
	prtprotection.Repository
	SnapshotAtOrBefore(context.Context, int64, uint64, uint64) (*repository.SnapshotReference, error)
	SnapshotCadence(context.Context, int64, uint64) (repository.SnapshotCadence, error)
	ListEpochs(
		ctx context.Context, nameOrAddress string, f repository.EpochFilter, p repository.Pagination, descending bool,
	) ([]*Epoch, uint64, error)
	ListInputs(
		ctx context.Context, nameOrAddress string, f repository.InputFilter, p repository.Pagination, descending bool,
	) ([]*Input, uint64, error)
	StoreAdvanceResult(ctx context.Context, appID int64, ar *AdvanceResult) error
	UpdateEpochInputsProcessed(ctx context.Context, appID int64, nameOrAddress string, epochIndex uint64,
		proof *StateProof, boundary repository.SnapshotBoundary) error
	ListApplications(context.Context, repository.ApplicationFilter, repository.Pagination, bool) ([]*Application, uint64, error)
	StoreStoppedInputs(context.Context, int64, uint64) (repository.StoppedInputBatch, error)
	UpdateApplicationStatus(ctx context.Context, appID int64, status ApplicationStatus, reason *string) error
}

func getUnprocessedEpochs(ctx context.Context, er AdvancerRepository, address string) ([]*Epoch, uint64, error) {
	f := repository.EpochFilter{Status: []EpochStatus{EpochStatus_Open, EpochStatus_Closed}}
	return er.ListEpochs(ctx, address, f, repository.Pagination{}, false)
}

// getUnprocessedInputs retrieves inputs that haven't been processed yet with pagination support.
func getUnprocessedInputs(
	ctx context.Context,
	repo AdvancerRepository,
	appAddress string,
	epochIndex uint64,
	batchSize uint64,
) ([]*Input, uint64, error) {
	f := repository.InputFilter{Status: Pointer(InputCompletionStatus_None), EpochIndex: &epochIndex}
	return repo.ListInputs(ctx, appAddress, f, repository.Pagination{Limit: batchSize}, false)
}

// Step performs one processing cycle of the advancer.
// It updates machines, processes one batch of inputs per application in round-robin
// order, and returns whether any application had work remaining.
//
// Per-app errors are accumulated so that a failure in one application does not block
// processing of other healthy applications. Cancellation stops new application work
// and preserves errors already collected during the cycle.
//
// The returned boolean indicates whether any app successfully processed inputs and
// potentially has more work. Callers use this to decide whether to re-tick immediately
// (via the Reschedule channel) or wait for the next timer/event.
func (s *Service) Step(ctx context.Context) (bool, error) {
	// Check for context cancellation or shutdown in progress. This
	// prevents starting new work while the machine manager is being torn down.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	anyWork, stoppedErr := s.stepStoppedApplications(ctx)
	if err := ctx.Err(); err != nil {
		return false, errors.Join(stoppedErr, err)
	}

	// Update the machine manager with any new or disabled applications
	updateErr := s.machineManager.UpdateMachines(ctx, s.snapshots.Prepare)
	if updateErr != nil && !manager.IsOnlyApplicationFailurePersistenceErrors(updateErr) {
		return anyWork, errors.Join(stoppedErr, updateErr)
	}

	// Get all applications with active machines (returned sorted by ID).
	apps := s.machineManager.Applications()
	errs := []error{stoppedErr, updateErr}
	for _, app := range apps {
		if err := ctx.Err(); err != nil {
			return false, errors.Join(append(errs, err)...)
		}
		if err := s.prepareSnapshots(ctx, app); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.snapshots.Release(ctx, app); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				// Stop, but keep the retention error. Tick stays quiet only when
				// every cause is a cancellation.
				err = fmt.Errorf("retain snapshots of application %s: %w", app.Name, err)
				return false, errors.Join(append(errs, err)...)
			}
			s.Logger.Error("Snapshot retention deferred", "application", app.Name,
				"address", app.IApplicationAddress, "phase", "retention", "error", err)
			// Retention can invalidate preparation in this same tick. Resolve
			// an uncertain catalog or public rename before touching the machine.
			if err := s.prepareSnapshots(ctx, app); err != nil {
				errs = append(errs, err)
				continue
			}
		}

		hadWork, err := s.stepApp(ctx, app)
		if err != nil {
			errs = append(errs, err)
			// Context errors (cancellation or timeout) mean no further apps will
			// succeed. Stop now, but retain earlier application failures.
			if ctx.Err() != nil {
				return false, errors.Join(errs...)
			}
			continue
		}
		if hadWork {
			anyWork = true
		}
	}

	return anyWork, errors.Join(errs...)
}

// stepApp processes unprocessed epochs for a single application, returning
// whether more work may remain. It enforces a global per-app budget of
// inputBatchSize inputs across all epochs, so no single app can monopolize
// the tick even when it has many small epochs.
func (s *Service) stepApp(ctx context.Context, app *Application) (bool, error) {
	appAddress := app.IApplicationAddress.String()
	if !s.machineManager.HasMachine(app.ID) {
		return false, fmt.Errorf("%w: %d", ErrNoApp, app.ID)
	}

	epochs, _, err := getUnprocessedEpochs(ctx, s.repository, appAddress)
	if err != nil {
		return false, err
	}

	budgetRemaining := s.inputBatchSize
	for _, epoch := range epochs {
		moreInputs, processed, terminal, err := s.processEpochInputs(
			ctx, app, epoch.Index, budgetRemaining,
		)
		if isEndedPass(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		budgetRemaining -= processed
		if terminal {
			// The next tick can process the fixed-state suffix.
			return true, nil
		}

		// More inputs remain in this epoch — reschedule immediately.
		if moreInputs {
			return true, nil
		}

		// All inputs in this epoch processed. Finalize if closed.
		if epoch.Status == EpochStatus_Closed {
			if err := s.finalizeEpoch(ctx, app, epoch); err != nil {
				if isEndedPass(err) {
					return false, nil
				}
				return false, err
			}
		}

		// Budget exhausted — yield so other apps get a turn.
		if budgetRemaining == 0 {
			return true, nil
		}
	}

	return false, nil
}

// finalizeEpoch verifies all inputs are processed, handles snapshot/proof
// bookkeeping, and marks the epoch as inputs-processed in the database.
func (s *Service) finalizeEpoch(ctx context.Context, app *Application, epoch *Epoch) error {
	allProcessed, err := s.isAllEpochInputsProcessed(app, epoch)
	if err != nil {
		return err
	}
	if !allProcessed {
		return nil
	}

	proof, err := s.prepareEpochPublication(ctx, app, epoch)
	if err != nil {
		return fmt.Errorf("preparing state proof for application %s epoch %d: %w", app.Name, epoch.Index, err)
	}

	boundary, err := s.captureEpochBoundary(ctx, app, epoch, proof)
	if err != nil {
		return fmt.Errorf("preparing snapshot for application %s epoch %d: %w", app.Name, epoch.Index, err)
	}
	appAddress := app.IApplicationAddress.String()
	if err := s.repository.UpdateEpochInputsProcessed(ctx, app.ID, appAddress, epoch.Index, proof, boundary); err != nil {
		s.snapshots.Invalidate(app.ID)
		var mismatch *repository.SnapshotProofRootMismatch
		if errors.As(err, &mismatch) {
			machine, exists := s.machineManager.GetMachine(app.ID)
			if !exists {
				return err
			}
			return s.corruptSnapshot(ctx, app, machine, epoch.Index, boundary.Position, err)
		}
		switch {
		case errors.Is(err, repository.ErrApplicationRemoved):
			s.Logger.Info("Application was removed before state-proof publication; discarding obsolete publication",
				"application", app.Name, "epoch_index", epoch.Index)
			return endedPass{err}
		case errors.Is(err, repository.ErrApplicationNotRunnable):
			s.Logger.Info("Application status changed before state-proof publication; discarding obsolete publication",
				"application", app.Name, "epoch_index", epoch.Index, "cause", err)
			return endedPass{err}
		}
		return fmt.Errorf(
			"publishing state proof for application %s epoch %d: %w",
			app.Name,
			epoch.Index,
			err,
		)
	}

	if boundary.URI != "" {
		if machine, exists := s.machineManager.GetMachine(app.ID); exists {
			s.inputWindows.reset(app, machine)
		}
	}
	s.Logger.Info("Epoch updated to Inputs Processed",
		"application", app.Name, "epoch_index", epoch.Index)
	return nil
}

// processEpochInputs fetches and processes up to `budget` unprocessed inputs
// for an epoch. Returns whether more unprocessed inputs remain in this epoch
// and the number of inputs actually processed.
func (s *Service) processEpochInputs(
	ctx context.Context, app *Application, epochIndex uint64, budget uint64,
) (bool, uint64, bool, error) {
	appAddress := app.IApplicationAddress.String()
	inputs, total, err := getUnprocessedInputs(ctx, s.repository, appAddress, epochIndex, budget)
	if err != nil {
		return false, 0, false, err
	}
	if len(inputs) == 0 {
		return false, 0, false, nil
	}
	s.Logger.Debug("Processing inputs",
		"application", app.Name, "epoch_index", epochIndex,
		"count", len(inputs), "total", total)
	processed, terminal, err := s.processInputs(ctx, app, inputs)
	if err != nil {
		return false, processed, false, err
	}
	// More work remains if total exceeds what we just processed.
	return total > processed, processed, terminal, nil
}

func (s *Service) isAllEpochInputsProcessed(app *Application, epoch *Epoch) (bool, error) {
	// epoch has no inputs
	if epoch.InputIndexLowerBound == epoch.InputIndexUpperBound {
		return true, nil
	}
	machine, exists := s.machineManager.GetMachine(app.ID)
	if !exists {
		return false, fmt.Errorf("%w: %d", ErrNoApp, app.ID)
	}
	if machine.ProcessedInputs() == epoch.InputIndexUpperBound {
		return true, nil
	}
	return false, nil
}

// processInputs stores the completed prefix of inputs and stops immediately
// after a terminal completion. Rejected inputs are nonterminal and therefore
// do not truncate the batch.
func (s *Service) processInputs(
	ctx context.Context,
	app *Application,
	inputs []*Input,
) (uint64, bool, error) {
	// Skip if there are no inputs to process
	if len(inputs) == 0 {
		return 0, false, nil
	}

	// Get the machine instance for this application
	machine, exists := s.machineManager.GetMachine(app.ID)
	if !exists {
		return 0, false, fmt.Errorf("%w: %d", ErrNoApp, app.ID)
	}

	// The pass reads inputs by the application address. If the operator removed
	// this application and registered another one at its address after the pass
	// read the application, the inputs belong to the other one.
	if owner := inputs[0].EpochApplicationID; owner != app.ID {
		s.Logger.Info("Application was removed before its inputs were read; ending its pass",
			"application", app.Name, "address", app.IApplicationAddress, "input_application_id", owner)
		return 0, false, endedPass{fmt.Errorf("%w: inputs of application %d", repository.ErrApplicationRemoved, owner)}
	}

	var layout *PRTLayout
	if app.IsDaveConsensus() {
		prtLayout, err := app.PRTLayout()
		if err != nil {
			return 0, false, err
		}
		layout = &prtLayout
	}

	cadence, err := s.repository.SnapshotCadence(ctx, app.ID, inputs[0].EpochIndex)
	if errors.Is(err, repository.ErrApplicationRemoved) {
		s.Logger.Info("Application was removed before its snapshot cadence was read; ending its pass",
			"application", app.Name, "address", app.IApplicationAddress)
		return 0, false, endedPass{err}
	}
	if err != nil {
		return 0, false, fmt.Errorf("read epoch snapshot cadence: %w", err)
	}

	var processed uint64
	// Process each input sequentially
	for _, input := range inputs {
		// Check for context cancellation before processing each input
		if err := ctx.Err(); err != nil {
			return processed, false, err
		}

		s.Logger.Info("Processing input",
			"application", app.Name,
			"epoch", input.EpochIndex,
			"index", input.Index)

		// Advance the machine with this input
		endWatch := s.inputWindows.watch(s.Logger, app, machine, input.EpochIndex, input.Index, cadence.Gap)
		result, err := machine.Advance(ctx, input.RawData, input.EpochIndex, input.Index, layout)
		endWatch()
		input.RawData = nil // allow GC to collect payload while batch continues
		if err != nil {
			// Cancellation of this service context is the normal shutdown path,
			// so it does not change the application's status. A returned error
			// that happens to include context.Canceled is still a failure while
			// the service context remains active.
			if errors.Is(ctx.Err(), context.Canceled) {
				s.Logger.Debug("Advance stopped because the service is shutting down",
					"application", app.Name,
					"index", input.Index,
					"error", err)
				return processed, false, err
			}

			// Store the limit and recovery advice so the PRT observer can
			// report it later with the validated root clock.
			reason := err.Error()
			fields := []any{
				"application", app.Name, "address", app.IApplicationAddress, "epoch", input.EpochIndex, "index", input.Index, "error", err,
			}
			if limitReason := manager.AdvanceLimitFailureReason(app, err); limitReason != "" {
				reason = fmt.Sprintf("epoch %d input %d: %s", input.EpochIndex, input.Index, limitReason)
				fields = append(fields, "reason", reason)
			}
			s.Logger.Error("Error executing advance", fields...)

			s.markApplicationFailed(ctx, app, reason)

			// Eagerly close the machine to release the child process.
			// The app has failed, so no further operations will succeed.
			// Skip if the runtime was already destroyed inside the manager.
			if !errors.Is(err, manager.ErrMachineClosed) {
				if closeErr := machine.Close(); closeErr != nil {
					s.Logger.Warn("Failed to close machine after advance error",
						"application", app.Name,
						"error", closeErr)
				}
			}

			return processed, false, err
		}
		// log advance result hashes
		s.Logger.Info("Processing input finished",
			"application", app.Name,
			"epoch", result.EpochIndex,
			"index", result.InputIndex,
			"status", result.Status,
			"outputs", len(result.Outputs),
			"reports", len(result.Reports),
			"periodic_state_hashes", len(result.PeriodicStateHashes),
			"padding_repetitions", result.PaddingRepetitions,
		)

		if !cadence.Frozen && input.Index == cadence.EpochStart {
			result.SnapshotGapInputs = &cadence.Gap
		}
		if !result.Status.IsTerminal() && cadence.Due(input.Index) {
			uri, err := s.publishSnapshot(ctx, app, machine, input.EpochIndex, input.Index+1, result.MachineHash)
			if err != nil {
				return processed, false, err
			}
			result.SnapshotURI = &uri
		}

		// Store the result in the database
		err = s.repository.StoreAdvanceResult(ctx, app.ID, result)
		if err != nil {
			s.snapshots.Invalidate(app.ID)
			stopLogger := s.Logger.With("origin_application", app.Name, "origin_address", app.IApplicationAddress,
				"origin_epoch", input.EpochIndex)
			var errCause string
			// The application changed or went away after this pass read it.
			// The writer of that change reports it, so the pass ends without an
			// error.
			staleApplication := false
			switch {
			case errors.Is(ctx.Err(), context.Canceled) && errutil.IsOnlyCancellation(err):
				errCause = "canceled advance result persistence"
				// Shutdown interrupted persistence after the machine advanced.
				// Discard that runtime; restart must recover from persisted state.
				s.Logger.Debug("Advance result persistence canceled during shutdown; closing machine",
					"application", app.Name, "index", input.Index, "error", err)
			case errors.Is(err, repository.ErrApplicationRemoved):
				errCause = "application removal"
				staleApplication = true
				// The operator removed the application after this pass read it.
				// No row is left to receive the result.
				s.Logger.Info("Application was removed before its advance result was stored; "+
					"discarding the result and closing the machine",
					"application", app.Name,
					"epoch", input.EpochIndex,
					"index", input.Index)
			case errors.Is(err, repository.ErrApplicationNotRunnable):
				errCause = "application status race"
				staleApplication = true
				// Another service durably fenced this application after the
				// machine began its advance. Discard only this stale runtime; the
				// database already contains the authoritative app-local outcome.
				s.Logger.Warn("Advance result lost an application status race; closing stale machine",
					"application", app.Name,
					"epoch", input.EpochIndex,
					"index", input.Index,
					"error", err)
			default:
				errCause = "its advance result was not confirmed saved; service shutdown is still required"
				// Advance has already changed the live machine, but the transaction
				// did not confirm that its result was saved. The database may still
				// show this input as pending. Reusing this machine could then execute
				// the input again from the wrong state, so StoreAdvanceResult is not
				// retried against this live machine.
				s.Logger.Error(
					"Could not confirm that the advance result was saved; "+
						"the live machine has already advanced, so services will stop; "+
						"after the node is restarted, execution will use persisted state",
					"application", app.Name,
					"epoch", input.EpochIndex,
					"index", input.Index,
					"error", err)
				if app.IsDaveConsensus() {
					prtprotection.ReportUnavailable(s.Logger.With("epoch_index", input.EpochIndex), app, err)
				}
				persistenceFailure := fmt.Errorf("unconfirmed advance result for %s: %w", app.Name, err)
				prtprotection.ReportGlobalUnavailable(stopLogger, persistenceFailure)
				s.supervisor.Fatal(persistenceFailure)
			}

			// Try to close the machine now so the already-advanced runtime cannot
			// be used again. Cancel services even if Close fails. After the node
			// is restarted, the machine is rebuilt from persisted state, and the
			// database decides whether this input is still pending and needs a
			// safe retry.
			closeErr := machine.Close()
			if closeErr != nil {
				s.Logger.Error("Could not close the machine after "+errCause,
					"application", app.Name,
					"error", closeErr)
				closeFailure := fmt.Errorf("close machine for %s after %s: %w", app.Name, errCause, closeErr)
				prtprotection.ReportGlobalUnavailable(stopLogger, closeFailure)
				s.supervisor.Fatal(closeFailure)
			}
			if staleApplication && closeErr == nil {
				return processed, false, endedPass{err}
			}
			return processed, false, errors.Join(err, closeErr)
		}
		if result.SnapshotURI != nil {
			s.inputWindows.reset(app, machine)
		}
		if result.Status == InputCompletionStatus_Accepted {
			length := result.DeclaredOutputsRootLength()
			if length != common.HashLength {
				s.Logger.Warn("Accepted input declared an outputs root with the wrong length",
					"condition", "outputs_root_length", "application", app.Name, "address", app.IApplicationAddress,
					"epoch_index", input.EpochIndex, "input_index", input.Index,
					"declared_length", length, "expected_length", common.HashLength)
			}
		}
		processed++
		if result.Status.IsTerminal() {
			s.reportMachineStop(ctx, app, result.EpochIndex, result.InputIndex, result.Status, result.MachineHash)
			return processed, true, nil
		}

	}

	return processed, false, nil
}

// markApplicationFailed persists FAILED or installs a local fence when the
// status write cannot be confirmed. Keeping those operations together prevents
// a failed application from being handed more work while durability is retried.
func (s *Service) markApplicationFailed(ctx context.Context, app *Application, reason string) {
	if err := appstatus.SetFailed(ctx, s.Logger, s.repository, app, reason); err != nil {
		s.machineManager.FenceApplicationFailure(app, reason)
		s.Logger.Error(
			"Could not persist FAILED application status; the application remains fenced until the write is retried",
			"application", app.Name,
			"db_error", err,
		)
	}
	prtprotection.ReportFailedStop(ctx, s.Logger, s.repository, app, errors.New(reason))
}

// prepareEpochPublication acquires a fresh proof from the resident accepted
// machine state for every epoch, including empty and rejection-only epochs.
func (s *Service) prepareEpochPublication(
	ctx context.Context,
	app *Application,
	epoch *Epoch,
) (*StateProof, error) {
	machine, exists := s.machineManager.GetMachine(app.ID)
	if !exists {
		return nil, fmt.Errorf("%w: %d", ErrNoApp, app.ID)
	}

	proof, err := machine.StateProof(ctx)
	if err != nil {
		// If the runtime was destroyed (e.g., child process crashed), mark the
		// app as failed to avoid an infinite retry loop.
		if errors.Is(err, manager.ErrMachineClosed) {
			s.markApplicationFailed(ctx, app, err.Error())
		}
		return nil, fmt.Errorf("failed to get final state proof from machine: %w", err)
	}
	if !proof.IsComplete() {
		return nil, fmt.Errorf(
			"machine returned an incomplete final state proof for epoch %d: %w",
			epoch.Index,
			repository.ErrInvalidStateProof,
		)
	}

	return proof, nil
}
