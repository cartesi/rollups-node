// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"sync"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/machine"
)

var (
	ErrApplicationNotFound = errors.New("application not found")
	ErrMachineCreation     = errors.New("failed to create machine")
)

// MachineRepository defines the repository interface needed by the MachineManager
type MachineRepository interface {
	prtprotection.Repository
	repository.ReplayRepository

	// ListApplications retrieves applications based on filter criteria
	ListApplications(
		ctx context.Context,
		f repository.ApplicationFilter,
		p repository.Pagination,
		descending bool,
	) ([]*model.Application, uint64, error)
	HasUndrainedEpochsBeforeBlock(ctx context.Context, appID int64, blockBound uint64) (bool, error)
	HasUnpublishedEpochBeforeBlock(ctx context.Context, appID int64, blockBound uint64) (bool, error)

	GetApplication(ctx context.Context, nameOrAddress string) (*model.Application, error)

	// UpdateApplicationStatus persists an application's health status.
	UpdateApplicationStatus(
		ctx context.Context,
		appID int64,
		status model.ApplicationStatus,
		reason *string,
	) error
}

// MachineInstanceFactory creates MachineInstance values from applications.
// It creates the starting instance when no recorded snapshot can be loaded.
type MachineInstanceFactory interface {
	NewFromTemplate(
		ctx context.Context,
		app *model.Application,
		logger *slog.Logger,
	) (MachineInstance, error)
}

// DefaultMachineInstanceFactory delegates to NewMachineInstance.
type DefaultMachineInstanceFactory struct{}

func (f *DefaultMachineInstanceFactory) NewFromTemplate(
	ctx context.Context, app *model.Application, logger *slog.Logger,
) (MachineInstance, error) {
	return NewMachineInstance(ctx, app, logger)
}

// MachineManager manages the lifecycle of machine instances for applications
type MachineManager struct {
	mutex                      sync.RWMutex
	machines                   map[int64]MachineInstance
	pendingApplicationFailures map[int64]*pendingApplicationFailure
	closed                     bool
	repository                 MachineRepository
	inputBatchSize             uint64
	logger                     *slog.Logger
	instanceFactory            MachineInstanceFactory
	boundaryLoader             BoundaryLoader
	writeIdentity              func(context.Context, model.AdvancerMachineIdentity) (json.RawMessage, error)
	replayRun                  func(context.Context, repository.ReplayRepository, replay.Executor, replay.Options) (replay.Result, error)
}

// pendingApplicationFailure fences an application after a FAILED status write
// cannot be confirmed. It is deliberately private: this is a short-lived retry
// queue, not process-local application health state.
type pendingApplicationFailure struct {
	application *model.Application
	status      model.ApplicationStatus
	reason      string
}

// Option configures a MachineManager.
type Option func(*MachineManager)

// WithInstanceFactory overrides the default MachineInstanceFactory.
func WithInstanceFactory(f MachineInstanceFactory) Option {
	return func(m *MachineManager) { m.instanceFactory = f }
}

// WithAdvancerIdentityWriter installs the Advancer's pre-publication writer.
func WithAdvancerIdentityWriter(write func(context.Context, model.AdvancerMachineIdentity) (json.RawMessage, error)) Option {
	return func(m *MachineManager) { m.writeIdentity = write }
}

type BoundaryLoader interface {
	LoadNearest(context.Context, *model.Application, string, uint64, uint64) (machine.Machine, uint64, error)
}

// WithBoundaryLoader enables the shared, independently verified catalog.
func WithBoundaryLoader(loader BoundaryLoader) Option {
	return func(m *MachineManager) { m.boundaryLoader = loader }
}

type openedSnapshot struct{ runtime machine.Machine }

func (s openedSnapshot) CreateMachineRuntime(context.Context, *model.Application, *slog.Logger) (machine.Machine, error) {
	return s.runtime, nil
}

func (m *MachineManager) openSavedBoundary(ctx context.Context, app *model.Application) (MachineInstance, error) {
	if m.boundaryLoader == nil {
		return nil, nil
	}
	runtime, position, err := m.boundaryLoader.LoadNearest(ctx, app, "advance", 0, math.MaxUint64)
	if errors.Is(err, snapshot.ErrNoBoundary) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	instance, err := NewMachineInstanceWithFactory(ctx, app, position, m.logger, openedSnapshot{runtime: runtime})
	if err != nil {
		return nil, errors.Join(err, runtime.Close())
	}
	return instance, nil
}

func closeMachineCandidate(
	logger *slog.Logger,
	candidate MachineInstance,
	failureMessage string,
) {
	if candidate == nil {
		return
	}
	if err := candidate.Close(); err != nil {
		logger.Warn(failureMessage, "error", err)
	}
}

func (m *MachineManager) tryLoadTemplateInstance(
	ctx context.Context,
	app *model.Application,
	logger *slog.Logger,
) (MachineInstance, error) {
	candidate, err := m.instanceFactory.NewFromTemplate(ctx, app, m.logger)
	if err != nil {
		closeMachineCandidate(logger, candidate, "Failed to close partial template machine")
		if ctx.Err() == context.Canceled && errutil.IsOnlyCancellation(err) {
			logger.Debug("NewFromTemplate canceled during shutdown", "error", err)
			return nil, nil
		}
		if errors.Is(err, machine.ErrNotAtManualYield) || errors.Is(err, machine.ErrRejected) ||
			errors.Is(err, machine.ErrException) || errors.Is(err, machine.ErrUnexpectedYield) {
			// The load compared the image root with the registered template
			// hash before it read this yield: the registered template is invalid.
			err = fmt.Errorf("template must wait at a manual RX_ACCEPTED yield. No true epoch result can be accepted. "+
				"The guardian must foreclose before a false result is accepted: %w", err)
		}
		logger.Error("Failed to create machine instance", "error", err)
		return nil, err
	}
	if candidate == nil {
		logger.Error("Template factory returned no machine instance")
		return nil, nil
	}
	return candidate, nil
}

func replayContradictionReason(err error) string {
	reason := replay.ErrContradiction.Error()
	var detail *replay.ContradictionError
	if errors.As(err, &detail) {
		// ContradictionError represents byte values only as lengths and
		// digests, so its text is safe to persist for operator diagnostics.
		reason = detail.Error()
	}
	return reason
}

func classifyReplayFailure(err error, prt bool) (reason, logMessage string, shouldFence bool) {
	switch {
	case errors.Is(err, replay.ErrContradiction):
		// A contradiction proves that this local reconstruction is incompatible
		// with the stored result, but not that the database itself is corrupt. A
		// repaired template or runtime may recover it, so fence it as FAILED. An
		// unresolved contradiction is detected and fenced again on re-enable.
		reason = replayContradictionReason(err)
		logMessage = "Machine replay contradicts stored input result; marking application failed"
		if prt {
			const disputeEffect = "The stored input result and the result of its re-execution differ. " +
				"Dispute moves that use stored rows can continue. A child join requires dispute replay to reproduce " +
				"the stored hash. Compare the stored result with an independent replay to identify which result is wrong."
			reason += ". " + disputeEffect
			logMessage += ". " + disputeEffect
		}
		return reason, logMessage, true
	case machine.IsExecutionLimitError(err):
		return fmt.Sprintf("machine replay reached execution limit: %v", err),
			"Machine replay reached an execution limit; marking application failed", true
	case errors.Is(err, machine.ErrDeadlineExceeded):
		return fmt.Sprintf("machine replay exceeded execution deadline: %v", err),
			"Machine replay exceeded its execution deadline; marking application failed", true
	case errors.Is(err, ErrIncompleteAdvance):
		return fmt.Sprintf("machine replay returned an incomplete advance result: %v", err),
			"Machine replay returned an incomplete advance result; marking application failed", true
	case errors.Is(err, machine.ErrMachineInternal):
		return fmt.Sprintf("machine replay failed internally: %v", err),
			"Machine replay failed internally; marking application failed", true
	default:
		return "", "Failed to replay machine", false
	}
}

// NewMachineManager creates a new machine manager.
func NewMachineManager(
	repo MachineRepository,
	logger *slog.Logger,
	inputBatchSize uint64,
	opts ...Option,
) *MachineManager {
	m := &MachineManager{
		machines:                   map[int64]MachineInstance{},
		pendingApplicationFailures: map[int64]*pendingApplicationFailure{},
		repository:                 repo,
		inputBatchSize:             inputBatchSize,
		logger:                     logger,
		instanceFactory:            &DefaultMachineInstanceFactory{},
		replayRun:                  replay.Run,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// UpdateMachines refreshes the list of machines based on applications that
// still need local machine work.
func (m *MachineManager) UpdateMachines(ctx context.Context, prepare func(context.Context, *model.Application) error) error {
	// Retry failed status writes before doing any more machine work. Every app
	// returned here remains fenced for this entire update, including when the
	// retry succeeds but a repository read observes a stale executable row.
	fenced, persistenceErr := m.persistPendingApplicationFailures(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Join(persistenceErr, ctxErr)
	}
	if persistenceErr != nil && !IsOnlyApplicationFailurePersistenceErrors(persistenceErr) {
		return persistenceErr
	}

	apps, err := getMachineApplications(ctx, m.repository)
	if err != nil {
		return errors.Join(persistenceErr, err)
	}

	// Create machines for new applications
	for _, app := range apps {
		if m.HasMachine(app.ID) {
			continue
		}
		if _, pending := fenced[app.ID]; pending {
			continue
		}

		appLogger := m.logger.With(
			"application", app.Name,
			"address", app.IApplicationAddress,
		)
		if prepare != nil {
			if err := prepare(ctx, app); err != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return errors.Join(persistenceErr, err)
				}
				appLogger.Error("Snapshot startup reconciliation deferred", "phase", "startup", "error", err)
				continue
			}
		}
		appLogger.Info("Creating new machine instance")

		instance, err := m.openSavedBoundary(ctx, app)
		if err != nil {
			var mismatch *machine.SnapshotRootMismatch
			if errors.As(err, &mismatch) {
				reason := fmt.Sprintf("%v; restore a verified snapshot or reconstruct from canonical inputs", err)
				m.FenceSnapshotCorruption(app, reason)
				m.ReportProtectionStop(ctx, app, err)
				fenced[app.ID] = struct{}{}
				persistenceErr = errors.Join(persistenceErr, m.persistApplicationFailure(ctx, app.ID))
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				return errors.Join(persistenceErr, ctx.Err())
			}
			appLogger.Error("Snapshot load deferred application startup", "error", err)
			continue
		}
		if instance == nil {
			instance, err = m.tryLoadTemplateInstance(ctx, app, appLogger)
			if err != nil {
				reason := fmt.Sprintf("failed to create machine instance: %v", err)
				m.FenceApplicationFailure(app, reason)
				prtprotection.ReportFailedStop(ctx, m.logger, m.repository, app, err)
				fenced[app.ID] = struct{}{}
				persistenceErr = errors.Join(persistenceErr, m.persistApplicationFailure(ctx, app.ID))
			}
		}
		if instance == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return errors.Join(persistenceErr, ctxErr)
			}
			continue
		}

		warnAdvanceLimits(appLogger, app)

		// Canonical verification is the normal reconstruction policy: replay all
		// completed inputs after the candidate's starting point and compare each
		// status, exception payload, machine root, and cumulative outputs root.
		replayed, err := m.replayRun(ctx, m.repository, instance, replay.Options{
			Application:  app,
			FromInput:    instance.ProcessedInputs(),
			ToHead:       true,
			BatchSize:    m.inputBatchSize,
			Verification: repository.ReplayVerificationCanonical,
		})
		if err != nil {
			var appPersistenceErr error
			reason, logMessage, shouldFence := classifyReplayFailure(err, app.IsDaveConsensus())
			if !shouldFence && errors.Is(ctx.Err(), context.Canceled) {
				// A stop cancels the input that the machine runs, and the replay
				// reports it as an execution error that the classifier does not
				// know. The next start replays again. A known failure keeps its
				// ERROR and its FAILED.
				appLogger.Debug("Machine replay canceled during shutdown", "error", err)
			} else {
				appLogger.Error(logMessage, "error", err)
			}
			if shouldFence {
				if limitReason := AdvanceLimitFailureReason(app, err); limitReason != "" {
					reason = limitReason + " Replay failure: " + reason
				}
				m.FenceApplicationFailure(app, reason)
				prtprotection.ReportFailedStop(ctx, m.logger, m.repository, app, errors.New(reason))
				fenced[app.ID] = struct{}{}
				appPersistenceErr = m.persistApplicationFailure(ctx, app.ID)
			}
			if err := instance.Close(); err != nil {
				appLogger.Warn("Failed to close machine after replay failure", "error", err)
			}
			if appPersistenceErr != nil {
				persistenceErr = errors.Join(persistenceErr, appPersistenceErr)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return errors.Join(persistenceErr, ctxErr)
			}
			continue
		}

		if replayed.Terminal {
			// The terminal input may have committed after the application list was read.
			closeMachineCandidate(appLogger, instance, "Failed to close machine after terminal replay")
			continue
		}

		if app.IsDaveConsensus() && m.writeIdentity != nil {
			if err := m.storeCandidateIdentity(ctx, instance, appLogger); err != nil {
				closeMachineCandidate(appLogger, instance, "Failed to close machine after identity write failure")
				if ctx.Err() != nil {
					return errors.Join(persistenceErr, ctx.Err())
				}
				continue
			}
		}

		// Add the machine to the manager; close if it fails
		if !m.addMachine(app.ID, instance) {
			if err := instance.Close(); err != nil {
				appLogger.Warn("Failed to close duplicate machine instance", "error", err)
			}
		}
	}

	// Remove machines for non-enabled applications (disabled, failed, etc.)
	m.removeMachines(excludeFencedApplications(apps, fenced))

	return persistenceErr
}

func (m *MachineManager) storeCandidateIdentity(ctx context.Context, candidate MachineInstance, logger *slog.Logger) error {
	identity, err := candidateIdentity(candidate)
	var previous json.RawMessage
	if err == nil {
		previous, err = m.writeIdentity(ctx, identity)
	}
	fields := []any{"marchid", identity.MarchID, "uarch_pristine_state_hash", identity.PristineHash,
		"emulator_version", identity.Version.String()}
	if err != nil {
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) {
			return ctxErr
		}
		fields = append(fields, "error", err)
		switch {
		case errors.Is(err, repository.ErrLockTimeout):
			logger.Warn("Advancer machine identity write deferred", append(fields, "cause", "database_lock_timeout")...)
		default:
			logger.Error("Advancer machine identity write deferred", fields...)
		}
		return err
	}
	prior, priorErr := repository.DecodeAdvancerMachineIdentity(previous)
	switch {
	case errors.Is(priorErr, repository.ErrInvalidAdvancerMachineIdentity):
		logger.Warn("Replaced malformed Advancer machine identity", fields...)
	case priorErr == nil && prior != identity:
		logger.Warn("Advancer machine identity changed", append(fields, "previous_marchid", prior.MarchID,
			"previous_uarch_pristine_state_hash", prior.PristineHash, "previous_emulator_version", prior.Version.String())...)
	default:
		logger.Info("Recorded loaded Advancer machine identity", fields...)
	}
	return nil
}

func candidateIdentity(candidate MachineInstance) (model.AdvancerMachineIdentity, error) {
	identified, ok := candidate.(interface {
		LoadedIdentity() (model.AdvancerMachineIdentity, error)
	})
	if !ok {
		return model.AdvancerMachineIdentity{}, errors.New("machine candidate has no measured PRT identity")
	}
	return identified.LoadedIdentity()
}

func excludeFencedApplications(
	apps []*model.Application,
	fenced map[int64]struct{},
) []*model.Application {
	if len(fenced) == 0 {
		return apps
	}
	active := make([]*model.Application, 0, len(apps))
	for _, app := range apps {
		if _, excluded := fenced[app.ID]; !excluded {
			active = append(active, app)
		}
	}
	return active
}

// FenceApplicationFailure immediately fences app and queues the exact
// normalized FAILED reason until durability is confirmed. This method does not
// write the repository itself.
func (m *MachineManager) FenceApplicationFailure(app *model.Application, reason string) {
	m.fenceApplication(app, model.ApplicationStatus_Failed, reason)
}

func (m *MachineManager) FenceSnapshotCorruption(app *model.Application, reason string) {
	m.fenceApplication(app, model.ApplicationStatus_Corrupted, reason)
}

func (m *MachineManager) fenceApplication(app *model.Application, status model.ApplicationStatus, reason string) {
	pending := &pendingApplicationFailure{
		application: app,
		status:      status,
		reason:      appstatus.NormalizeReason(reason),
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	old := m.pendingApplicationFailures[app.ID]
	if old == nil || (old.status == model.ApplicationStatus_Failed && status == model.ApplicationStatus_Corrupted) {
		m.pendingApplicationFailures[app.ID] = pending
	}
}

// persistPendingApplicationFailures retries every pending FAILED write and
// returns the application IDs that must remain fenced for this update.
func (m *MachineManager) persistPendingApplicationFailures(
	ctx context.Context,
) (map[int64]struct{}, error) {
	m.mutex.RLock()
	appIDs := make([]int64, 0, len(m.pendingApplicationFailures))
	for appID := range m.pendingApplicationFailures {
		appIDs = append(appIDs, appID)
	}
	m.mutex.RUnlock()
	sort.Slice(appIDs, func(i, j int) bool { return appIDs[i] < appIDs[j] })

	fenced := make(map[int64]struct{}, len(appIDs))
	var persistenceErrors []error
	for _, appID := range appIDs {
		fenced[appID] = struct{}{}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fenced, errors.Join(errors.Join(persistenceErrors...), ctxErr)
		}
		if err := m.persistApplicationFailure(ctx, appID); err != nil {
			persistenceErrors = append(persistenceErrors, err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fenced, errors.Join(errors.Join(persistenceErrors...), ctxErr)
		}
	}
	return fenced, errors.Join(persistenceErrors...)
}

func (m *MachineManager) persistApplicationFailure(ctx context.Context, appID int64) error {
	m.mutex.RLock()
	pending := m.pendingApplicationFailures[appID]
	m.mutex.RUnlock()
	if pending == nil {
		return nil
	}

	writeStatus := appstatus.SetFailed
	if pending.status == model.ApplicationStatus_Corrupted {
		writeStatus = appstatus.RecordCorruption
	}
	if writeErr := writeStatus(ctx, m.logger, m.repository, pending.application, pending.reason); writeErr != nil {
		if errors.Is(writeErr, repository.ErrNotFound) {
			m.deletePendingApplicationFailure(appID, pending)
			return nil
		}
		// Another process may have installed a stronger terminal status, or the
		// write may have committed even though its result was lost. Retire the
		// fence only when the durable row proves one of those outcomes. An
		// unrelated FAILED reason remains fenced: it does not prove that this
		// application failure was recorded. Unknown/read failures and OK
		// (including disabled+OK) also remain pending.
		current, readErr := m.repository.GetApplication(
			ctx, pending.application.IApplicationAddress.String(),
		)
		retire := errors.Is(readErr, repository.ErrNotFound)
		if readErr == nil {
			retire = current == nil ||
				current.ID != pending.application.ID ||
				applicationFailureAlreadyResolved(current, pending.status, pending.reason)
		}
		if retire {
			m.deletePendingApplicationFailure(appID, pending)
			return nil
		}
		return &ApplicationFailurePersistenceError{
			ApplicationID: appID,
			WriteErr:      writeErr,
			ReadErr:       readErr,
		}
	}

	m.deletePendingApplicationFailure(appID, pending)
	return nil
}

func applicationFailureAlreadyResolved(app *model.Application, status model.ApplicationStatus, reason string) bool {
	if app == nil {
		return false
	}
	if status == model.ApplicationStatus_Corrupted {
		return app.Status == model.ApplicationStatus_Corrupted || app.Status == model.ApplicationStatus_Diverged
	}
	if app.Status.IsTerminal() {
		return true
	}
	if app.Status == model.ApplicationStatus_Failed {
		return app.Reason != nil && *app.Reason == reason
	}
	return false
}

func (m *MachineManager) deletePendingApplicationFailure(
	appID int64,
	pending *pendingApplicationFailure,
) {
	m.mutex.Lock()
	// Remove only the pending record that this persistence attempt observed.
	if m.pendingApplicationFailures[appID] == pending {
		delete(m.pendingApplicationFailures, appID)
	}
	m.mutex.Unlock()
}

// GetMachine retrieves a machine instance for an application
func (m *MachineManager) GetMachine(appID int64) (MachineInstance, bool) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	machine, exists := m.machines[appID]
	return machine, exists
}

// HasMachine checks if a machine exists for an application
func (m *MachineManager) HasMachine(appID int64) bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	_, exists := m.machines[appID]
	return exists
}

// HasPendingApplicationFailures reports whether any local machine work is
// fenced while its durable application status remains unconfirmed.
func (m *MachineManager) HasPendingApplicationFailures() bool {
	m.mutex.RLock()
	defer m.mutex.RUnlock()
	return len(m.pendingApplicationFailures) != 0
}

// addMachine adds a machine to the manager.
// Returns false if the manager is closed or the appID already exists.
func (m *MachineManager) addMachine(appID int64, machine MachineInstance) bool {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if m.closed {
		return false
	}

	if _, exists := m.machines[appID]; exists {
		return false
	}

	m.machines[appID] = machine
	return true
}

// RemoveMachines removes machines for applications not in the provided list
func (m *MachineManager) removeMachines(apps []*model.Application) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	// Create a map of active application IDs
	activeApps := make(map[int64]struct{})
	for _, app := range apps {
		activeApps[app.ID] = struct{}{}
	}

	// Remove machines for applications not in the active list
	for id, machine := range m.machines {
		if _, present := activeApps[id]; !present {
			if m.logger != nil {
				m.logger.Info("Application is no longer executable, shutting down machine",
					"application", machine.Application().Name)
			}
			if err := machine.Close(); err != nil && m.logger != nil {
				m.logger.Warn("Failed to close machine for non-executable application",
					"application", machine.Application().Name, "error", err)
			}
			delete(m.machines, id)
		}
	}
}

// Applications returns the list of applications with active machines,
// sorted by ID for deterministic iteration order.
func (m *MachineManager) Applications() []*model.Application {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	apps := make([]*model.Application, 0, len(m.machines))
	for _, machine := range m.machines {
		apps = append(apps, machine.Application())
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	return apps
}

// Close shuts down all machine instances in parallel.
// After Close returns, no new machines can be added.
func (m *MachineManager) Close() {
	m.logger.Info("Closing machine manager")

	// Mark as closed and take ownership of the machines map under the lock,
	// then release it so readers (GetMachine, HasMachine, Applications)
	// aren't blocked during the potentially slow parallel shutdown.
	m.mutex.Lock()
	m.closed = true
	machines := m.machines
	m.machines = make(map[int64]MachineInstance)
	m.mutex.Unlock()

	type closeResult struct {
		id  int64
		err error
	}

	var wg sync.WaitGroup
	results := make(chan closeResult, len(machines))

	for id, machine := range machines {
		wg.Go(func() {
			results <- closeResult{id: id, err: machine.Close()}
		})
	}

	wg.Wait()
	close(results)

	for r := range results {
		if r.err != nil {
			m.logger.Error("failed to close machine for app", "app", r.id, "error", r.err)
		}
	}
}

func getMachineApplications(ctx context.Context, repo MachineRepository) ([]*model.Application, error) {
	apps, _, err := repo.ListApplications(ctx, repository.ExecutableApplicationsFilter(), repository.Pagination{}, false)
	if err != nil {
		return nil, err
	}

	foreclosedApps, _, err := repo.ListApplications(ctx, foreclosedMachineDrainFilter(), repository.Pagination{}, false)
	if err != nil {
		return nil, err
	}
	for _, app := range foreclosedApps {
		if app.ForecloseBlock == 0 {
			continue
		}
		// Bootstrap-readiness guard, shared with the claimer and PRT. Until the
		// historical L1 scan reaches foreclose_block the inputs/epochs table is
		// incomplete, so HasUndrainedEpochsBeforeBlock would return false on an
		// empty table and the machine would be torn down before the pre-
		// foreclosure inputs it still needs to advance are even ingested. Keep
		// the machine until the scan has caught up.
		if !app.ForeclosureScanCaughtUp() {
			apps = append(apps, app)
			continue
		}
		undrained, err := repo.HasUndrainedEpochsBeforeBlock(ctx, app.ID, app.ForecloseBlock)
		if err != nil {
			return nil, err
		}
		if undrained {
			apps = append(apps, app)
			continue
		}
		// All inputs can be durable while a healthy CLOSED epoch still needs
		// its runtime for finalization. IP and later stages need only the DB.
		unpublished, err := repo.HasUnpublishedEpochBeforeBlock(ctx, app.ID, app.ForecloseBlock)
		if err != nil {
			return nil, err
		}
		if unpublished {
			apps = append(apps, app)
		}
	}
	return apps, nil
}

func foreclosedMachineDrainFilter() repository.ApplicationFilter {
	return repository.ApplicationFilter{
		Enabled:             new(true),
		Status:              new(model.ApplicationStatus_OK),
		ForeclosureRecorded: new(true),
	}
}

// ReportProtectionStop reports open PRT obligations after a local failure fence.
// Callers must release the manager lock before reading repository metadata.
func (m *MachineManager) ReportProtectionStop(ctx context.Context, app *model.Application, cause error) {
	prtprotection.ReportStop(ctx, m.logger, m.repository, app, 0, cause)
}
