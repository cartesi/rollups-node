// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cartesi/rollups-node/internal/manager/pmutex"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/semaphore"
)

const (
	truncatedAutomaticYieldCondition = "automatic_yield_payload_truncated"
	truncatedExceptionCondition      = "cmio_exception_truncated"
)

var (
	ErrMachineClosed          = errors.New("machine is closed")
	ErrInvalidInputIndex      = errors.New("invalid input index")
	ErrIncompleteAdvance      = errors.New("machine advance returned no completed result")
	ErrIncompleteInspect      = errors.New("machine inspect returned no completed result")
	ErrInvalidSnapshotPoint   = errors.New("invalid snapshot point")
	ErrInvalidApplication     = errors.New("application must not be nil")
	ErrInvalidAdvanceTimeout  = errors.New("advance timeout must not be negative")
	ErrInvalidInspectTimeout  = errors.New("inspect timeout must not be negative")
	ErrInvalidConcurrentLimit = errors.New("maximum concurrent inspects must not be zero")
	ErrInspectAtCapacity      = errors.New("application inspect at capacity")
)

// MachineInstanceImpl represents a running Cartesi machine for an application.
//
// Concurrency protocol:
//   - runtime:          Protected by PMutex. Written under HLock, read under LLock.
//   - processedInputs:  atomic.Uint64. Written under HLock (together with runtime swap,
//     so writers see a consistent pair). Read lock-free via Load() —
//     this is safe because only one advance runs at a time (advanceMutex)
//     and the atomic store is visible to all goroutines immediately.
//   - advanceMutex:     Serializes all Advance calls. Only one input is processed at a time.
//   - mutex (PMutex):   HLock for advance/snapshot/hash/proof (may destroy runtime on error).
//     LLock for inspect (read-only fork). HLock starves LLock by design.
//   - inspectSemaphore: Bounds concurrent inspect operations.
type MachineInstanceImpl struct {
	application *model.Application
	runtime     machine.Machine

	// How many inputs were processed by the machine.
	// Written under HLock (together with runtime swap — the two MUST be updated
	// atomically from the perspective of readers). Read without locks via Load().
	processedInputs atomic.Uint64

	// The processed-input count of the loaded snapshot or template. It does
	// not change.
	loadedInputs uint64

	// Timeout for inspect operations
	inspectTimeout time.Duration

	// Concurrency control
	maxConcurrentInspects uint32
	mutex                 *pmutex.PMutex
	advanceMutex          sync.Mutex
	inspectSemaphore      *semaphore.Weighted

	// Timeout for draining in-flight inspects during Close
	closeTimeout time.Duration

	// Factory for creating machine runtimes
	runtimeFactory MachineRuntimeFactory

	// Logger
	logger *slog.Logger
}

// LoadedIdentity reads the measurement of an unexposed candidate.
func (m *MachineInstanceImpl) LoadedIdentity() (model.AdvancerMachineIdentity, error) {
	return machine.LoadedIdentity(m.runtime)
}

var (
	ErrInvalidLogger = errors.New("logger must not be nil")
)

// NewMachineInstance creates a new machine instance for an application
func NewMachineInstance(
	ctx context.Context,
	app *model.Application,
	logger *slog.Logger,
) (MachineInstance, error) {
	factory := &DefaultMachineRuntimeFactory{}
	return NewMachineInstanceWithFactory(ctx, app, 0, logger, factory)
}

// NewMachineInstanceWithFactory creates a new machine instance with a custom factory
func NewMachineInstanceWithFactory(
	ctx context.Context,
	app *model.Application,
	processedInputs uint64,
	logger *slog.Logger,
	factory MachineRuntimeFactory,
) (MachineInstance, error) {
	// Validate parameters
	if app == nil {
		return nil, ErrInvalidApplication
	}
	if logger == nil {
		return nil, ErrInvalidLogger
	}
	if factory == nil {
		return nil, errors.New("factory must not be nil")
	}

	// Validate timeouts and limits
	if app.ExecutionParameters.AdvanceMaxDeadline < 0 {
		return nil, ErrInvalidAdvanceTimeout
	}
	if app.ExecutionParameters.InspectMaxDeadline < 0 {
		return nil, ErrInvalidInspectTimeout
	}
	if app.ExecutionParameters.MaxConcurrentInspects == 0 {
		return nil, ErrInvalidConcurrentLimit
	}

	// Create the machine server and runtime
	runtime, err := factory.CreateMachineRuntime(ctx, app, logger)
	if err != nil {
		if runtime != nil {
			err = errors.Join(err, runtime.Close())
		}
		// The load error is the only cause: a load that a stop canceled must
		// stay a cancellation for the caller.
		return nil, fmt.Errorf("failed to create machine: %w", err)
	}
	if runtime == nil {
		return nil, fmt.Errorf("%w: runtime factory returned nil runtime", ErrMachineCreation)
	}

	// Create the machine instance
	instance := &MachineInstanceImpl{
		application:           app,
		runtime:               runtime,
		inspectTimeout:        app.ExecutionParameters.InspectMaxDeadline,
		maxConcurrentInspects: app.ExecutionParameters.MaxConcurrentInspects,
		mutex:                 pmutex.New(),
		inspectSemaphore:      semaphore.NewWeighted(int64(app.ExecutionParameters.MaxConcurrentInspects)),
		closeTimeout:          defaultCloseTimeout,
		runtimeFactory:        factory,
		logger:                logger.With("application", app.Name, "address", app.IApplicationAddress),
	}
	instance.processedInputs.Store(processedInputs)
	instance.loadedInputs = processedInputs

	return instance, nil
}

func (m *MachineInstanceImpl) Application() *model.Application {
	return m.application
}

func (m *MachineInstanceImpl) ProcessedInputs() uint64 {
	return m.processedInputs.Load()
}

func (m *MachineInstanceImpl) LoadedInputs() uint64 {
	return m.loadedInputs
}

// forkForAdvance creates a copy of the machine for advance operations
// It verifies the input index and returns a forked machine
func (m *MachineInstanceImpl) forkForAdvance(ctx context.Context, index uint64) (machine.Machine, error) {
	m.mutex.HLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return nil, ErrMachineClosed
	}
	// Verify input index
	current := m.processedInputs.Load()
	if current != index {
		return nil, fmt.Errorf("%w: processed inputs is %d and index is %d",
			ErrInvalidInputIndex, current, index)
	}

	// Fork the machine
	return m.runtime.Fork(ctx)
}

// Advance treats a machine fork as the execution transaction for one input.
// It executes on the fork, selects the canonical root from the typed completion
// status, and advances processedInputs exactly once for every completed input.
// Accepted completions adopt the post-run fork, rejected inputs keep the
// predecessor runtime, and terminal completions dispose both runtimes after
// collecting the post-run proof. Incomplete execution returns an error and
// adopts neither the fork nor a canonical result. Disposing a terminal runtime
// here prevents inspect from observing it before the durable application status
// is committed by the advancer.
func (m *MachineInstanceImpl) Advance(
	ctx context.Context,
	input []byte,
	epochIndex uint64,
	index uint64,
	layout *model.PRTLayout,
) (*model.AdvanceResult, error) {
	// Only one advance can be active at a time
	m.advanceMutex.Lock()
	defer m.advanceMutex.Unlock()

	var fork machine.Machine
	var err error

	// Fork the machine
	fork, err = m.forkForAdvance(ctx, index)
	if err != nil {
		return nil, err
	}

	// Every input starts from the accepted state that can receive it. Keep its
	// proof as the canonical result if the input rejects and the fork is
	// discarded.
	prevMachineProof, err := fork.StateProof(ctx)
	if err != nil {
		return nil, errors.Join(err, fork.Close())
	}
	if err := machine.ValidateAcceptedState(prevMachineProof); err != nil {
		return nil, errors.Join(err, fork.Close())
	}
	prevProof, err := stateProofFromMachine(prevMachineProof)
	if err != nil {
		return nil, errors.Join(err, fork.Close())
	}

	advanceResp, err := func() (*machine.AdvanceResponse, error) {
		stopWatch := m.watchAdvance(ctx, epochIndex, index, advanceProgressInterval)
		defer stopWatch()
		return fork.Advance(ctx, input, prevProof.MachineHash, layout)
	}()
	if err != nil {
		return nil, errors.Join(err, fork.Close())
	}
	if advanceResp == nil {
		return nil, errors.Join(ErrIncompleteAdvance, fork.Close())
	}
	if err := validateCompletionExceptionData(advanceResp.Status, advanceResp.ExceptionData); err != nil {
		return nil, errors.Join(ErrIncompleteAdvance, err, fork.Close())
	}
	status, err := toInputStatus(advanceResp.Status)
	if err != nil {
		return nil, errors.Join(err, fork.Close())
	}

	if len(advanceResp.IgnoredAutomaticYields) > 0 {
		m.logger.Warn("Ignored unknown automatic yields",
			"request", "advance", "epoch_index", epochIndex, "input_index", index,
			ignoredAutomaticYieldAttr(advanceResp.IgnoredAutomaticYields))
	}
	m.warnTruncatedAutomaticYields(ctx, advanceResp.TruncatedAutomaticYields,
		slog.String("request", "advance"), slog.Uint64("epoch_index", epochIndex), slog.Uint64("input_index", index))

	if advanceResp.ExceptionDataDeclaredLength > uint64(len(advanceResp.ExceptionData)) {
		m.logger.Warn("CMIO exception data was truncated",
			"condition", truncatedExceptionCondition, "request", "advance",
			"epoch_index", epochIndex, "input_index", index,
			"declared_length", advanceResp.ExceptionDataDeclaredLength, "limit", len(advanceResp.ExceptionData))
	}

	// Create the result
	result := &model.AdvanceResult{
		EpochIndex:          epochIndex,
		InputIndex:          index,
		Status:              status,
		Reports:             advanceResp.Reports,
		ExceptionData:       advanceResp.ExceptionData,
		PeriodicStateHashes: advanceResp.PeriodicStateHashes,
		PaddingRepetitions:  advanceResp.PaddingRepetitions,
		IsDaveConsensus:     layout != nil,
	}

	// Resolve the canonical result and fork disposition once. Validation below
	// must succeed before the selected disposition mutates the live instance.
	adoptFork := false
	terminalCompletion := false
	switch result.Status {
	case model.InputCompletionStatus_Accepted:
		postMachineProof, proofErr := fork.StateProof(ctx)
		if proofErr != nil {
			return nil, errors.Join(proofErr, fork.Close())
		}
		if proofErr := machine.ValidateAcceptedState(postMachineProof); proofErr != nil {
			return nil, errors.Join(proofErr, fork.Close())
		}
		postProof, proofErr := stateProofFromMachine(postMachineProof)
		if proofErr != nil {
			return nil, errors.Join(proofErr, fork.Close())
		}
		result.StateProof = *postProof
		result.Outputs = advanceResp.Outputs
		adoptFork = true
	case model.InputCompletionStatus_Rejected:
		// Rejection keeps the predecessor state and discards outputs. Reports
		// remain available as diagnostics from the completed execution.
		result.StateProof = *prevProof
	case model.InputCompletionStatus_Exception,
		model.InputCompletionStatus_MachineHalted,
		model.InputCompletionStatus_Overflow,
		model.InputCompletionStatus_UnexpectedYield:
		// Terminal execution preserves and proves the actual post-run state.
		postMachineProof, proofErr := fork.StateProof(ctx)
		if proofErr != nil {
			return nil, errors.Join(proofErr, fork.Close())
		}
		postProof, proofErr := stateProofFromMachine(postMachineProof)
		if proofErr != nil {
			return nil, errors.Join(proofErr, fork.Close())
		}
		if postProof.Settles() {
			proofErr := fmt.Errorf("%w: terminal input status %s has a settling state proof: %w",
				machine.ErrMachineInternal, result.Status, machine.ErrInvalidMachineProof)
			return nil, errors.Join(proofErr, fork.Close())
		}
		result.StateProof = *postProof
		terminalCompletion = true
	case model.InputCompletionStatus_None, model.InputCompletionStatus_NotExecuted:
		return nil, errors.Join(
			fmt.Errorf("cannot resolve advance result for status %q", result.Status),
			fork.Close(),
		)
	default:
		return nil, errors.Join(
			fmt.Errorf("cannot resolve advance result for unknown status %q", result.Status),
			fork.Close(),
		)
	}

	if layout != nil {
		err = validateInputHashCollection(
			common.Hash(advanceResp.FinalStateEntry), result.MachineHash, layout.BundleHeight(),
		)
		if err != nil {
			return nil, errors.Join(err, fork.Close())
		}
		// A collection that fills the input span retains a mixed last bundle.
		// The cycle limit is one cycle short of a complete span of periodic
		// samples, so the fixed-point proof targets that last retained entry.
		if result.PaddingRepetitions == 0 {
			result.FinalBundleSiblingHashes, err = validateFinalBundleProof(
				advanceResp.FinalBundleSiblingHashes, result.PeriodicStateHashes, result.MachineHash, layout.BundleHeight(),
			)
			if err != nil {
				failure := fmt.Errorf(
					"application %s epoch %d input %d: invalid final bundle proof from emulator: %w "+
						"(re-enabling repeats the input and this deterministic failure)",
					m.application.Name, epochIndex, index, err,
				)
				return nil, errors.Join(failure, fork.Close())
			}
		}
	}

	switch {
	case terminalCompletion:
		// A completed terminal input has no runnable successor. Make the
		// runtime unavailable before returning so concurrent inspect requests
		// cannot fork the terminal state while its database transaction is
		// waiting to commit. The complete post-run proof above remains in the
		// returned result; if persistence fails, the advancer shuts down and a
		// restart reconstructs execution from persisted state.
		m.mutex.HLock()
		oldRuntime := m.runtime
		m.runtime = nil
		m.processedInputs.Add(1)
		m.mutex.Unlock()

		if err := oldRuntime.Close(); err != nil {
			m.logger.Warn("Failed to close predecessor machine runtime after terminal completion", "error", err)
		}
		if err := fork.Close(); err != nil {
			m.logger.Warn("Failed to close terminal machine runtime", "error", err)
		}
	case adoptFork:
		// Replace the current machine with the fork
		m.mutex.HLock()
		oldRuntime := m.runtime
		m.runtime = fork
		m.processedInputs.Add(1)
		m.mutex.Unlock()

		if err := oldRuntime.Close(); err != nil {
			m.logger.Warn("Failed to close old machine runtime", "error", err)
		}
	default:

		// Close the fork since we're not using it
		if err := fork.Close(); err != nil {
			m.logger.Warn("Failed to close fork machine runtime", "error", err)
		}

		// Update the processed inputs counter
		m.mutex.HLock()
		m.processedInputs.Add(1)
		m.mutex.Unlock()
	}

	return result, nil
}

func validateInputHashCollection(
	finalEntry, machineHash common.Hash, height uint64,
) error {
	expected := model.FinalStateEntry(machineHash, height)
	if finalEntry != expected {
		return fmt.Errorf("collector final-state entry %s differs from proof entry %s; "+
			"mismatch is deterministic and points to the emulator; re-enabling repeats the input and failure",
			finalEntry.Hex(), expected.Hex())
	}
	return nil
}

// validateFinalBundleProof authenticates the last retained entry of a collection
// without a separate padding entry.
func validateFinalBundleProof(
	data json.RawMessage, hashes [][32]byte, leaf common.Hash, height uint64,
) ([]common.Hash, error) {
	siblings, err := machine.DecodeFinalBundleSiblingHashes(data, height)
	if err != nil {
		return nil, err
	}
	if len(hashes) == 0 {
		return nil, errors.New("missing final sampled entry")
	}
	root := model.FinalBundleRoot(leaf, siblings)
	if expected := common.Hash(hashes[len(hashes)-1]); root != expected {
		return nil, fmt.Errorf("final bundle siblings reconstruct %s, expected %s", root.Hex(), expected.Hex())
	}
	return siblings, nil
}

func ignoredAutomaticYieldAttr(yields []machine.IgnoredAutomaticYield) slog.Attr {
	reasons := make([]uint16, len(yields))
	counts := make([]uint64, len(yields))
	for i, ignored := range yields {
		reasons[i], counts[i] = ignored.Reason, ignored.Count
	}
	return slog.Group("ignored_automatic_yields", slog.Any("reasons", reasons), slog.Any("counts", counts))
}

func (m *MachineInstanceImpl) warnTruncatedAutomaticYields(
	ctx context.Context, truncation machine.AutomaticYieldTruncation, identity ...slog.Attr,
) {
	if truncation.MaxDeclaredLength <= machine.TxBufferSize {
		return
	}
	m.logger.LogAttrs(ctx, slog.LevelWarn, "CMIO automatic yield data was truncated", append(identity,
		slog.String("condition", truncatedAutomaticYieldCondition),
		slog.Uint64("declared_length", truncation.MaxDeclaredLength), slog.Uint64("limit", machine.TxBufferSize),
		slog.Uint64("output_count", truncation.OutputCount), slog.Uint64("report_count", truncation.ReportCount))...)
}

// forkForInspect creates a copy of the machine for inspect operations
// It returns the forked machine and the current processed inputs count
func (m *MachineInstanceImpl) forkForInspect(ctx context.Context) (machine.Machine, uint64, error) {
	m.mutex.LLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return nil, 0, ErrMachineClosed
	}

	// Fork the machine
	fork, err := m.runtime.Fork(ctx)
	if err != nil {
		return nil, 0, err
	}

	return fork, m.processedInputs.Load(), nil
}

// Inspect queries the machine state without modifying it
func (m *MachineInstanceImpl) Inspect(ctx context.Context, query []byte) (*InspectResult, error) {
	// Limit concurrent inspects. TryAcquire is non-blocking so that a
	// saturated application fails fast and releases its HTTP admission
	// permit, preventing one app from starving others on the same node.
	if !m.inspectSemaphore.TryAcquire(1) {
		return nil, ErrInspectAtCapacity
	}
	defer m.inspectSemaphore.Release(1)

	// Fork the machine (without index validation)
	fork, processedInputs, err := m.forkForInspect(ctx)
	if err != nil {
		return nil, err
	}

	// Create a timeout context for the inspect operation
	inspectCtx, cancel := context.WithTimeout(ctx, m.inspectTimeout)
	defer cancel()

	// Process the query
	inspectResponse, inspectErr := fork.Inspect(inspectCtx, query)
	if inspectResponse != nil && len(inspectResponse.IgnoredAutomaticYields) > 0 {
		m.logger.Warn("Ignored unknown automatic yields",
			"request", "inspect", "processed_inputs", processedInputs,
			ignoredAutomaticYieldAttr(inspectResponse.IgnoredAutomaticYields))
	}

	// Create the result
	result := &InspectResult{
		ProcessedInputs: processedInputs,
	}
	if inspectResponse != nil {
		m.warnTruncatedAutomaticYields(ctx, inspectResponse.TruncatedAutomaticYields,
			slog.String("request", "inspect"), slog.Uint64("processed_inputs", processedInputs),
			slog.String("request_id", service.RequestIDFromContext(ctx)))
		if inspectResponse.ExceptionDataDeclaredLength > uint64(len(inspectResponse.ExceptionData)) {
			m.logger.Warn("CMIO exception data was truncated",
				"condition", truncatedExceptionCondition, "request", "inspect",
				"processed_inputs", processedInputs, "request_id", service.RequestIDFromContext(ctx),
				"declared_length", inspectResponse.ExceptionDataDeclaredLength, "limit", len(inspectResponse.ExceptionData))
		}
		result.Status = inspectResponse.Status
		result.ExceptionData = inspectResponse.ExceptionData
		result.Reports = inspectResponse.Reports
	}

	// An execution error takes precedence over any status supplied by a Machine
	// implementation. Inspection did not complete, but reports emitted before
	// the failure remain useful to the caller.
	if inspectErr != nil {
		result.Status = machine.CompletionStatusUnknown
		result.Error = inspectErr
	} else if inspectResponse == nil || !result.Status.IsCompleted() {
		result.Status = machine.CompletionStatusUnknown
		result.Error = errors.Join(ErrIncompleteInspect, machine.ErrMachineInternal)
	} else if err := validateCompletionExceptionData(result.Status, result.ExceptionData); err != nil {
		result.Status = machine.CompletionStatusUnknown
		result.Error = errors.Join(ErrIncompleteInspect, err)
	}

	// Close the fork
	closeErr := fork.Close()

	// If there was an error closing the fork, return it directly
	// as it's more serious than an inspection error
	if closeErr != nil {
		return nil, closeErr
	}

	// Return the result without an error, since the inspection error
	// is already included in the result
	return result, nil
}

// CreateSnapshot creates a snapshot of the machine's current state
func (m *MachineInstanceImpl) CreateSnapshot(ctx context.Context, processedInputs uint64, path string) error {
	// Acquire the advance mutex to ensure no advance operations are in progress
	m.advanceMutex.Lock()
	defer m.advanceMutex.Unlock()

	// Acquire HLock since this operation may destroy the runtime on failure.
	m.mutex.HLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return ErrMachineClosed
	}

	// Verify processed inputs
	current := m.processedInputs.Load()
	if current != processedInputs {
		return fmt.Errorf("%w: machine processed inputs is %d and expected is %d",
			ErrInvalidSnapshotPoint, current, processedInputs)
	}

	m.logger.Debug("Creating machine snapshot", "path", path, "processed_inputs", current)

	// Create a context with a timeout for the store operation
	storeCtx, cancel := context.WithTimeout(ctx, m.application.ExecutionParameters.StoreDeadline)
	defer cancel()

	// Store the machine state to the specified path.
	// A Store failure on a local child process indicates an unrecoverable
	// condition (disk full, process crash, etc.) — destroy the runtime.
	err := m.runtime.Store(storeCtx, path)
	if err != nil {
		m.logger.Error("Failed to create snapshot, destroying runtime", "path", path, "error", err)
		return m.destroyRuntime(fmt.Errorf("failed to create snapshot: %w", err))
	}

	m.logger.Debug("Snapshot created successfully", "path", path)
	return nil
}

func (m *MachineInstanceImpl) Hash(ctx context.Context) ([32]byte, error) {
	// Acquire the advance mutex to ensure no advance operations are in progress
	m.advanceMutex.Lock()
	defer m.advanceMutex.Unlock()

	// Acquire HLock since this operation may destroy the runtime on failure.
	m.mutex.HLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return [32]byte{}, ErrMachineClosed
	}

	m.logger.Debug("Retrieving machine root hash")

	storeCtx, cancel := context.WithTimeout(ctx, m.application.ExecutionParameters.LoadDeadline)
	defer cancel()

	hash, err := m.runtime.Hash(storeCtx)
	if err != nil {
		m.logger.Error("Failed to retrieve machine root hash, destroying runtime", "error", err)
		return [32]byte{}, m.destroyRuntime(fmt.Errorf("failed to retrieve machine root hash: %w", err))
	}

	m.logger.Debug("Machine root hash retrieved successfully", "hash", "0x"+hex.EncodeToString(hash[:]))
	return hash, nil
}

func (m *MachineInstanceImpl) StateProof(ctx context.Context) (*model.StateProof, error) {
	// Acquire the advance mutex to ensure no advance operations are in progress
	m.advanceMutex.Lock()
	defer m.advanceMutex.Unlock()

	// Acquire HLock since this operation may destroy the runtime on failure.
	m.mutex.HLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return nil, ErrMachineClosed
	}

	m.logger.Debug("Retrieving accepted machine state proof")

	proofCtx, cancel := context.WithTimeout(ctx, m.application.ExecutionParameters.LoadDeadline)
	defer cancel()

	// The runtime is a local child process — errors here indicate the process
	// crashed, ran out of resources, or is otherwise unrecoverable.
	// Close the runtime to avoid leaving a broken process alive.
	machineProof, err := m.runtime.StateProof(proofCtx)
	if err != nil {
		return nil, m.destroyRuntime(fmt.Errorf("failed to get machine state proof: %w", err))
	}
	if err := machine.ValidateAcceptedState(machineProof); err != nil {
		return nil, m.destroyRuntime(fmt.Errorf("machine is not at an accepted state: %w", err))
	}
	proof, err := stateProofFromMachine(machineProof)
	if err != nil {
		return nil, m.destroyRuntime(err)
	}

	m.logger.Debug("Accepted machine state proof retrieved successfully",
		"hash", "0x"+hex.EncodeToString(proof.MachineHash[:]))
	return proof, nil
}

func stateProofFromMachine(machineProof *machine.StateProof) (*model.StateProof, error) {
	if machineProof == nil {
		return nil, fmt.Errorf(
			"machine returned no state proof: %w", machine.ErrInvalidMachineProof,
		)
	}
	proof := &model.StateProof{
		MachineHash:         machineProof.MachineHash,
		TxBufferDataBlock:   machineProof.TxBufferProof.DataBlock,
		TxBufferProof:       machineProof.TxBufferProof.Siblings,
		IflagsYDataBlock:    machineProof.IflagsYProof.DataBlock,
		IflagsYProof:        machineProof.IflagsYProof.Siblings,
		HtifTohostDataBlock: machineProof.HtifTohostProof.DataBlock,
		HtifTohostProof:     machineProof.HtifTohostProof.Siblings,
	}
	if !proof.IsComplete() {
		return nil, fmt.Errorf(
			"machine returned an incomplete state proof: %w",
			machine.ErrInvalidMachineProof,
		)
	}
	return proof, nil
}

// defaultCloseTimeout is how long Close waits for in-flight inspects to drain
// before forcibly closing the runtime.
const defaultCloseTimeout = 30 * time.Second

// Close shuts down the machine instance
func (m *MachineInstanceImpl) Close() error {
	// Acquire all locks to ensure no operations are in progress
	m.advanceMutex.Lock()
	defer m.advanceMutex.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), m.closeTimeout)
	defer cancel()

	acquired := 0
	for range int(m.maxConcurrentInspects) {
		if err := m.inspectSemaphore.Acquire(ctx, 1); err != nil {
			m.logger.Warn("Timed out waiting for in-flight inspects to drain; closing anyway",
				"still_in_flight", int(m.maxConcurrentInspects)-acquired,
				"drained", acquired)
			break
		}
		acquired++
	}
	defer m.inspectSemaphore.Release(int64(acquired))

	// Close the runtime
	m.mutex.HLock()
	defer m.mutex.Unlock()

	if m.runtime == nil {
		return nil
	}

	err := m.runtime.Close()
	m.runtime = nil
	return err
}

// destroyRuntime closes the runtime and nils it out so that subsequent calls
// fail fast with ErrMachineClosed instead of talking to a broken process.
// Must be called while holding the appropriate locks.
func (m *MachineInstanceImpl) destroyRuntime(cause error) error {
	// Cancellation is checked before backend calls and does not imply that the
	// child process is unhealthy. Preserve it for graceful shutdown/retry.
	if errors.Is(cause, machine.ErrCanceled) {
		return cause
	}
	if m.runtime == nil {
		return errors.Join(ErrMachineClosed, cause)
	}
	closeErr := m.runtime.Close()
	m.runtime = nil
	return errors.Join(ErrMachineClosed, cause, closeErr)
}

// MachineRuntimeFactory defines an interface for creating machine runtimes
type MachineRuntimeFactory interface {
	CreateMachineRuntime(
		ctx context.Context,
		app *model.Application,
		logger *slog.Logger,
	) (machine.Machine, error)
}

type machineLoader func(
	ctx context.Context,
	logger *slog.Logger,
	config *machine.MachineConfig,
) (machine.Machine, error)

// DefaultMachineRuntimeFactory is the standard template implementation of
// MachineRuntimeFactory.
type DefaultMachineRuntimeFactory struct {
	loader machineLoader
}

func (f *DefaultMachineRuntimeFactory) CreateMachineRuntime(
	ctx context.Context, app *model.Application, logger *slog.Logger,
) (machine.Machine, error) {
	if logger == nil {
		return nil, ErrInvalidLogger
	}

	appAddress := app.IApplicationAddress.String()

	// Load the machine
	logger.Info("Loading machine runtime from template",
		"application", app.Name,
		"address", appAddress,
		"path", app.TemplateURI)

	// Create machine configuration
	config := machine.DefaultConfig(app.TemplateURI)
	if err := config.ConfigureApplication(app); err != nil {
		return nil, err
	}
	// The loader compares the loaded root with the registered hash before it
	// reads the yield, so a yield error belongs to the registered template.
	// This compares the loaded root without verifying stored bytes against the
	// hash tree. Emulator 0.23 documents cm_verify_hash_tree for internal tests.
	config.ExpectedTemplateRoot = new(machine.Hash(app.TemplateHash))

	// Create the machine
	loader := f.loader
	if loader == nil {
		loader = machine.Load
	}
	m, err := loader(ctx, logger, config)
	var mismatch *machine.TemplateRootMismatch
	if errors.As(err, &mismatch) {
		logger.Error("Machine hash mismatch",
			"application", app.Name,
			"address", appAddress,
			"machine-hash", common.Hash(mismatch.Observed).Hex(),
			"expected-hash", common.Hash(mismatch.Expected).Hex())
	}
	if err != nil {
		// Preserve a partially created runtime so the caller can close it.
		return m, err
	}
	if m == nil {
		return nil, errors.New("machine loader returned nil runtime without an error")
	}

	logger.Debug("Machine loaded from template",
		"application", app.Name,
		"address", appAddress,
		"remote-machine", m.Address(),
		"path", app.TemplateURI)

	return m, nil
}

// toInputStatus converts only completed, deterministic machine statuses to
// canonical input statuses. Infrastructure interruptions never reach here.
func toInputStatus(status machine.CompletionStatus) (model.InputCompletionStatus, error) {
	switch status {
	case machine.CompletionStatusAccepted:
		return model.InputCompletionStatus_Accepted, nil
	case machine.CompletionStatusRejected:
		return model.InputCompletionStatus_Rejected, nil
	case machine.CompletionStatusException:
		return model.InputCompletionStatus_Exception, nil
	case machine.CompletionStatusHalted:
		return model.InputCompletionStatus_MachineHalted, nil
	case machine.CompletionStatusOverflow:
		return model.InputCompletionStatus_Overflow, nil
	case machine.CompletionStatusUnexpectedYield:
		return model.InputCompletionStatus_UnexpectedYield, nil
	case machine.CompletionStatusUnknown:
		// Intentionally empty.
	}
	return model.InputCompletionStatus_None, fmt.Errorf(
		"unknown completed machine status %d: %w",
		status,
		ErrIncompleteAdvance,
	)
}

func validateCompletionExceptionData(status machine.CompletionStatus, data []byte) error {
	switch {
	case status == machine.CompletionStatusException && data == nil:
		return fmt.Errorf("completed exception has no exception data: %w", machine.ErrMachineInternal)
	case status != machine.CompletionStatusException && data != nil:
		return fmt.Errorf(
			"completion status %d unexpectedly has exception data: %w",
			status,
			machine.ErrMachineInternal,
		)
	default:
		return nil
	}
}
