// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
)

const AddressSize = 20
const HashSize = 32

// Common type aliases
type (
	Cycle   = uint64
	Output  = []byte
	Report  = []byte
	Address = [AddressSize]byte
	Hash    = [HashSize]byte
)

// CompletionStatus identifies how a guest-machine request completed. Advance
// and Inspect share the execution outcomes. Callers decide how completion affects canonical state.
// If execution does not complete, the operation returns CompletionStatusUnknown
// with an error.
type CompletionStatus uint8

const (
	// CompletionStatusUnknown is the zero-value sentinel. A successful request
	// never returns it.
	CompletionStatusUnknown CompletionStatus = iota
	CompletionStatusAccepted
	CompletionStatusRejected
	CompletionStatusException
	CompletionStatusHalted
	CompletionStatusOverflow
	CompletionStatusUnexpectedYield
)

// IsCompleted reports whether the status is a completed guest-machine outcome.
func (s CompletionStatus) IsCompleted() bool {
	switch s {
	case CompletionStatusAccepted,
		CompletionStatusRejected,
		CompletionStatusException,
		CompletionStatusHalted,
		CompletionStatusOverflow,
		CompletionStatusUnexpectedYield:
		return true
	case CompletionStatusUnknown:
		return false
	default:
		return false
	}
}

// LeafProof proves a 32-byte data block at a known machine-memory address.
// Its shape matches the proof consumed by the released v3 contracts.
type LeafProof struct {
	DataBlock Hash
	Siblings  []Hash
}

// StateProof binds the three state leaves used by the released v3 contracts to
// one machine root. The proof is intentionally outcome-neutral: accepted and
// terminal post-run states have the same Merkle shape, while callers that need
// an accepted post-epoch state must additionally call ValidateAcceptedState.
type StateProof struct {
	MachineHash     Hash
	IflagsYProof    LeafProof
	HtifTohostProof LeafProof
	TxBufferProof   LeafProof
}

// IgnoredAutomaticYield counts an unknown automatic yield reason in one request.
// Diagnostics keep first-occurrence order and contain at most 65,533 entries:
// the 16-bit reason domain excludes the three known automatic reasons.
type IgnoredAutomaticYield struct {
	Reason uint16
	Count  uint64
}

// AutomaticYieldTruncation summarizes oversized output and report payloads in one request.
type AutomaticYieldTruncation struct {
	MaxDeclaredLength uint64
	OutputCount       uint64
	ReportCount       uint64
}

// AdvanceResponse contains the result of a completed advance operation.
type AdvanceResponse struct {
	IgnoredAutomaticYields   []IgnoredAutomaticYield
	TruncatedAutomaticYields AutomaticYieldTruncation
	Status                   CompletionStatus
	Outputs                  []Output
	Reports                  []Report
	// ExceptionData contains the exception payload, limited to the CMIO TX
	// buffer capacity. It is nil for other statuses. An empty exception
	// has a non-nil empty slice.
	ExceptionData []byte
	// ExceptionDataDeclaredLength is the number of bytes declared by the guest.
	ExceptionDataDeclaredLength uint64
	PeriodicStateHashes         []Hash
	PaddingRepetitions          uint64
	// FinalStateEntry is the collector's entry of repeated final-state roots.
	// It is zero when collection is disabled.
	FinalStateEntry Hash
	// FinalBundleSiblingHashes is the raw proof from the final collection
	// response. Its target is the entry before the raw padding entry.
	FinalBundleSiblingHashes json.RawMessage
}

// InspectResponse contains the result of an inspect operation. On incomplete
// execution, the response contains the reports and diagnostics collected before
// the failure. Status is CompletionStatusUnknown, and Inspect returns an error.
type InspectResponse struct {
	IgnoredAutomaticYields   []IgnoredAutomaticYield
	TruncatedAutomaticYields AutomaticYieldTruncation
	Status                   CompletionStatus
	// ExceptionData has the same status-dependent meaning as
	// AdvanceResponse.ExceptionData.
	ExceptionData []byte
	// ExceptionDataDeclaredLength has the same meaning as in AdvanceResponse.
	ExceptionDataDeclaredLength uint64
	Reports                     []Report
}

// Common errors
var (
	ErrMachineInternal            = errors.New("machine internal error")
	ErrUnsupportedHashFunction    = errors.New("unsupported machine hash function")
	ErrDeadlineExceeded           = fmt.Errorf("machine operation deadline exceeded: %w", context.DeadlineExceeded)
	ErrCanceled                   = fmt.Errorf("machine operation canceled: %w", context.Canceled)
	ErrOrphanServer               = errors.New("machine server was left orphan")
	ErrNotAtManualYield           = errors.New("not at manual yield")
	ErrException                  = errors.New("last request yielded an exception")
	ErrRejected                   = errors.New("last request yielded as rejected")
	ErrUnexpectedYield            = errors.New("last request yielded with an unsupported reason")
	ErrHalted                     = errors.New("machine halted")
	ErrOutputsLimitExceeded       = errors.New("outputs limit exceeded")
	ErrReportsLimitExceeded       = errors.New("reports limit exceeded")
	ErrPayloadLengthLimitExceeded = errors.New("payload length limit exceeded")
	ErrReachedLimitMcycle         = errors.New("machine reached limit mcycle")
	ErrInvalidMachineProof        = errors.New("invalid machine validity proof")

	// ErrMcycleOverflow preserves the emulator-reported fact that the machine
	// itself reached imcyclemax, rather than a node target. Canonical overflow
	// eligibility depends on that stop origin. It wraps ErrReachedLimitMcycle so
	// existing execution-limit classification remains unchanged.
	ErrMcycleOverflow = fmt.Errorf("machine reached imcyclemax: %w", ErrReachedLimitMcycle)
)

// IsExecutionLimitError reports whether err is an incomplete execution caused
// by a local payload, response-count, or cycle ceiling.
func IsExecutionLimitError(err error) bool {
	return errors.Is(err, ErrPayloadLengthLimitExceeded) ||
		errors.Is(err, ErrOutputsLimitExceeded) ||
		errors.Is(err, ErrReportsLimitExceeded) ||
		errors.Is(err, ErrReachedLimitMcycle)
}

// The Machine interface covers the core rollups-oriented functionalities of a cartesi
// machine: forking, getting the merkle tree's root hash, sending advance-state requests,
// sending inspect-state requests, and storing machine state.
type Machine interface {
	// Fork forks the machine.
	Fork(ctx context.Context) (Machine, error)
	// Hash returns the machine's merkle tree root hash.
	Hash(ctx context.Context) (Hash, error)
	// StateProof returns a complete, locally verified proof of the current
	// machine root and the three state leaves used by the rollups contracts.
	StateProof(ctx context.Context) (*StateProof, error)

	// GetProof returns a Merkle proof for the memory span starting at address
	// with log2TargetSize, rooted at the machine memory tree of log2RootSize.
	GetProof(ctx context.Context, address uint64, log2TargetSize, log2RootSize int32) (*MemoryProof, error)

	// Advance sends an input to the machine.
	// The checkpointHash is the machine's root hash before processing the input,
	// sent along with the request so the machine can revert to it if needed.
	// A non-nil response and nil error mean the machine completed with one of
	// the completed CompletionStatus values. Any incomplete execution—input
	// validation, an operational limit, deadline/cancellation, or infrastructure
	// failure—returns a nil response and a non-nil error. CompletionStatusUnknown
	// is never returned by a successful call. A non-nil layout collects PRT samples.
	Advance(ctx context.Context, input []byte, checkpointHash Hash, layout *model.PRTLayout) (*AdvanceResponse, error)

	// Inspect sends a query to the machine. A nil error means the guest completed
	// with one of the six non-unknown CompletionStatus values. On incomplete
	// execution, the response preserves reports and ignored-yield diagnostics
	// collected before the failure. The error identifies why inspection could
	// not complete.
	Inspect(ctx context.Context, query []byte) (*InspectResponse, error)

	// Store saves the machine state to the specified path.
	Store(ctx context.Context, path string) error

	// Close closes the inner cartesi machine.
	// It returns nil if the machine has already been closed.
	Close() error

	// Server information
	Address() string
}

// MachineConfig contains configuration for a machine instance
type MachineConfig struct { //nolint:revive // Keep the established public API name.
	Address                   string                    // Address to connect to the machine backend
	Path                      string                    // Path to the machine's directory
	ExecutionParameters       model.ExecutionParameters // Execution parameters for the machine
	RuntimeConfig             *string
	RequirePrtMachineIdentity bool
	ExpectedSnapshotRoot      *Hash          // Set only for a stored boundary that requires byte verification.
	ExpectedTemplateRoot      *Hash          // Compared with the loaded root before the yield is read; bytes are not verified.
	BackendFactoryFn          BackendFactory // Optional factory for custom backend creation
	advanceLayout             *model.PRTLayout
}

// ConfigureApplication applies the execution parameters and validated geometry
// of an application. The geometry limits each advance run even during a replay
// that does not collect hashes.
func (config *MachineConfig) ConfigureApplication(app *model.Application) error {
	var layout *model.PRTLayout
	if app.IsDaveConsensus() {
		value, err := app.PRTLayout()
		if err != nil {
			return err
		}
		layout = &value
	}
	config.ExecutionParameters = app.ExecutionParameters
	config.RequirePrtMachineIdentity = layout != nil
	config.advanceLayout = layout
	return nil
}

// DefaultConfig returns a default machine configuration
func DefaultConfig(path string) *MachineConfig {
	return &MachineConfig{
		Address: "127.0.0.1:0",
		Path:    path,
		ExecutionParameters: model.ExecutionParameters{
			AdvanceIncCycles:   1 << 22, //nolint:mnd
			AdvanceMaxCycles:   0,
			InspectIncCycles:   1 << 22, //nolint:mnd
			InspectMaxCycles:   0,
			AdvanceIncDeadline: time.Second * 10, //nolint:mnd
			AdvanceMaxDeadline: 0,
			InspectIncDeadline: time.Second * 10,  //nolint:mnd
			InspectMaxDeadline: time.Second * 180, //nolint:mnd
			LoadDeadline:       time.Second * 300, //nolint:mnd
			StoreDeadline:      time.Second * 180, //nolint:mnd
			FastDeadline:       time.Second * 5,   //nolint:mnd
		},
		BackendFactoryFn: DefaultBackendFactory, // Use the default backend factory
	}
}

func DefaultBackendFactory(address string, timeout time.Duration) (Backend, string, uint32, error) {
	return NewLibCartesiBackend(address, timeout)
}

// TemplateRootMismatch is the Load error for a loaded root that differs from
// MachineConfig.ExpectedTemplateRoot.
type TemplateRootMismatch struct {
	Expected Hash
	Observed Hash
}

func (e *TemplateRootMismatch) Error() string {
	return fmt.Sprintf("machine hash mismatch: expected %s, got %s", common.Hash(e.Expected).Hex(), common.Hash(e.Observed).Hex())
}

// Load loads a machine from a snapshot or template path.
// Direct callers using the default backend must first validate SDK architecture
// and computation-hash limits with the exported validators.
func Load(ctx context.Context, logger *slog.Logger, config *MachineConfig) (Machine, error) {
	if logger == nil {
		return nil, errors.New("logger must not be nil")
	}

	if config == nil {
		return nil, errors.New("MachineConfig must not be nil")
	}

	if err := checkContext(ctx); err != nil {
		return nil, err
	}

	// Use the backend factory from config, or default to emulator.SpawnServer
	backendFactory := config.BackendFactoryFn
	if backendFactory == nil {
		backendFactory = DefaultBackendFactory
	}

	backend, address, pid, err := backendFactory(config.Address, config.ExecutionParameters.FastDeadline)
	if err != nil {
		return nil, errors.Join(ErrMachineInternal, err)
	}

	machine := &machineImpl{
		backend:       backend,
		address:       address,
		pid:           pid,
		logger:        logger,
		params:        config.ExecutionParameters,
		advanceLayout: config.advanceLayout,
	}

	if config.RuntimeConfig == nil {
		runtimeConf, err := backend.NewMachineRuntimeConfig()
		if err != nil {
			err = fmt.Errorf("could not instantiate new machine runtime config: %w", err)
			return nil, errors.Join(ErrMachineInternal, err, machine.Close())
		}
		config.RuntimeConfig = &runtimeConf
	}

	if err := checkContext(ctx); err != nil {
		return nil, errors.Join(err, machine.Close())
	}

	// Loads the machine stored at path into the server.
	if config.ExpectedSnapshotRoot == nil {
		err = backend.Load(config.Path, *config.RuntimeConfig, machine.params.LoadDeadline)
	} else {
		err = loadVerifiedSnapshot(ctx, backend, config, *config.RuntimeConfig)
	}
	if err != nil {
		if errutil.IsOnlyCancellation(err) {
			// Only the caller's cancellation stops a verified load with this
			// error. Report it as the other context checks here do, not as a
			// machine fault.
			return nil, errors.Join(ErrCanceled, machine.Close())
		}
		err = fmt.Errorf("could not load the machine: %w", err)
		return nil, errors.Join(ErrMachineInternal, err, machine.Close())
	}

	if err := checkContext(ctx); err != nil {
		return nil, errors.Join(err, machine.Close())
	}
	hashFunction, err := machine.backend.HashFunction(machine.params.FastDeadline)
	if err != nil {
		err = fmt.Errorf("could not read machine hash function: %w", err)
		return nil, errors.Join(ErrMachineInternal, err, machine.Close())
	}
	if hashFunction != "keccak256" {
		err = fmt.Errorf("machine hash function %q, expected keccak256: %w", hashFunction, ErrUnsupportedHashFunction)
		return nil, errors.Join(err, machine.Close())
	}

	if config.RequirePrtMachineIdentity {
		if err := checkContext(ctx); err != nil {
			return nil, errors.Join(err, machine.Close())
		}
		identity, err := machine.backend.MachineIdentity(machine.params.FastDeadline)
		if err != nil {
			err = fmt.Errorf("could not read loaded machine identity: %w", err)
			return nil, errors.Join(ErrMachineInternal, err, machine.Close())
		}
		if err := checkContext(ctx); err != nil {
			return nil, errors.Join(err, machine.Close())
		}
		err = errors.Join(
			model.CheckMarchID("loaded machine", identity.MarchID),
			model.CheckUarchPristineStateHash("loaded machine uarch state", common.Hash(identity.UarchStateHash)),
			model.CheckUarchPristineStateHash("machine server", common.Hash(identity.UarchPristineStateHash)),
		)
		if err != nil {
			return nil, errors.Join(err, machine.Close())
		}
		machine.identity = model.AdvancerMachineIdentity{
			MarchID: identity.MarchID, PristineHash: common.Hash(identity.UarchPristineStateHash),
			Version: model.EmulatorVersion(emulator.GetVersion()),
		}
	}

	// Compare the root before the yield: a yield error describes the expected
	// template only when the loaded image is that template.
	if config.ExpectedTemplateRoot != nil {
		root, err := machine.Hash(ctx)
		if err != nil {
			return nil, errors.Join(err, machine.Close())
		}
		if root != *config.ExpectedTemplateRoot {
			mismatch := &TemplateRootMismatch{Expected: *config.ExpectedTemplateRoot, Observed: root}
			return nil, errors.Join(mismatch, machine.Close())
		}
	}

	// Require an accepted manual yield before the next request.
	manualResult, err := machine.readManualYieldHeader(ctx)
	if err != nil {
		return nil, errors.Join(err, machine.Close())
	}
	switch manualResult.status {
	case CompletionStatusAccepted:
		return machine, nil
	case CompletionStatusException:
		return nil, errors.Join(ErrException, machine.Close())
	case CompletionStatusRejected:
		return nil, errors.Join(ErrRejected, machine.Close())
	case CompletionStatusUnexpectedYield:
		return nil, errors.Join(ErrUnexpectedYield, machine.Close())
	case CompletionStatusUnknown, CompletionStatusHalted, CompletionStatusOverflow:
		return nil, errors.Join(fmt.Errorf(
			"invalid initial completion status %d: %w",
			manualResult.status,
			ErrMachineInternal,
		), machine.Close())
	default:
		return nil, errors.Join(fmt.Errorf(
			"unsupported initial completion status %d: %w",
			manualResult.status,
			ErrMachineInternal,
		), machine.Close())
	}
}

// LoadedIdentity returns the identity measured by Load for a PRT machine.
func LoadedIdentity(runtime Machine) (model.AdvancerMachineIdentity, error) {
	loaded, ok := runtime.(*machineImpl)
	if !ok {
		return model.AdvancerMachineIdentity{}, errors.New("loaded machine has no measured PRT identity")
	}
	return loaded.identity, loaded.identity.Validate()
}
