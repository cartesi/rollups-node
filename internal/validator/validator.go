// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Package validator provides components to create epoch claims and update
// rollups outputs with their proofs.
package validator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/merkle"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/service"
)

type Service struct {
	service.TickServiceTemplate

	repository ValidatorRepository

	// cached constants
	pristineRootHash    common.Hash
	pristinePostContext []common.Hash

	// Tick owns this volatile state. A new service starts without retries.
	recoveredIOR   map[int64]bool
	claimRetries   map[claimRetryKey]claimRetry
	claimRetryBase time.Duration
	now            func() time.Time
}

type CreateInfo struct {
	Config     config.ValidatorConfig
	Logger     *slog.Logger
	Repository repository.Repository
}

func Create(ctx context.Context, c *CreateInfo) (service.SupervisedService, error) {
	var err error
	if err = ctx.Err(); err != nil {
		return nil, err // This returns context.Canceled or context.DeadlineExceeded.
	}

	s := &Service{}
	tickCfg := &service.TickServiceConfigs{
		BaseConfigs: service.BaseConfigs{
			Name:     config.ServiceValidator,
			Logger:   c.Logger,
			LogLevel: c.Config.LogLevel,
			LogColor: c.Config.LogColor,
		},
		PollInterval: c.Config.ValidatorPollingInterval,
	}
	err = service.InitTickServiceTemplate(&s.TickServiceTemplate, tickCfg, s)
	if err != nil {
		return nil, err
	}

	s.claimRetryBase = min(tickCfg.PollInterval, maxClaimRetryDelay)
	s.repository = c.Repository
	if s.repository == nil {
		return nil, fmt.Errorf("repository on validator service Create is nil")
	}

	s.pristinePostContext = merkle.CreatePostContext()
	s.pristineRootHash = s.pristinePostContext[merkle.TREE_DEPTH]

	s.Logger.Info("Created", "config", c.Config)

	return s, nil
}

// Tick executes the Validator main logic of producing claims and/or proofs
// for processed epochs of all applications with a valid epoch prefix.
func (s *Service) Tick(ctx context.Context) (reschedule bool, err error) {
	defer func() {
		if errors.Is(ctx.Err(), context.Canceled) && errutil.IsOnlyCancellation(err) {
			s.Logger.Debug("Tick interrupted by shutdown", "error", err)
			err = nil
		}
	}()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	apps, _, err := getEnabledApplications(ctx, s.repository)
	if err != nil {
		return false, fmt.Errorf("failed to get enabled applications. %w", err)
	}

	// validate each application
	errs := []error{}
	for idx := range apps {
		if err := ctx.Err(); err != nil {
			return false, errors.Join(append(errs, err)...)
		}
		s.recoverWithheldSettlements(ctx, apps[idx])
		if err := ctx.Err(); err != nil {
			return false, errors.Join(append(errs, err)...)
		}
		status := apps[idx].Status
		if status != ApplicationStatus_OK && !status.IsExecutionTerminal() {
			continue
		}
		if err := s.validateApplication(ctx, apps[idx]); err != nil {
			errs = append(errs, err)
		}
	}
	return false, errors.Join(errs...)
}

type ValidatorRepository interface {
	prtprotection.Repository
	ListApplications(
		ctx context.Context, f repository.ApplicationFilter, p repository.Pagination, descending bool,
	) ([]*Application, uint64, error)
	UpdateApplicationStatus(ctx context.Context, appID int64, status ApplicationStatus, reason *string) error
	GetEpochOutputRange(ctx context.Context, appID int64, epochIndex uint64) (repository.EpochOutputRange, error)
	ScanOutputs(ctx context.Context, appID int64, first, last uint64, fn repository.OutputScanFunc) error
	GetOutput(ctx context.Context, nameOrAddress string, outputIndex uint64) (*Output, error)
	ListEpochs(
		ctx context.Context, nameOrAddress string, f repository.EpochFilter, p repository.Pagination, descending bool,
	) ([]*Epoch, uint64, error)
	GetLastInput(ctx context.Context, appAddress string, epochIndex uint64) (*Input, error) // FIXME migrate to list
	GetEpochByVirtualIndex(ctx context.Context, nameOrAddress string, index uint64) (*Epoch, error)
	GetEpochCompletionState(ctx context.Context, nameOrAddress string, index uint64) (*repository.EpochCompletionState, error)
	StoreClaimAndProofs(ctx context.Context, epoch *Epoch, write repository.ClaimProofWriteFunc) error
	CountEpochStateHashes(ctx context.Context, appID int64, epochIndex uint64) (uint64, error)
	ListEpochStateHashes(ctx context.Context, appID int64, epochIndex uint64, afterIndex *uint64, limit uint64) ([]EpochStateHash, error)
}

func getEnabledApplications(ctx context.Context, er ValidatorRepository) ([]*Application, uint64, error) {
	return er.ListApplications(ctx, enabledApplicationsFilter(), repository.Pagination{}, false)
}

func enabledApplicationsFilter() repository.ApplicationFilter {
	return repository.ApplicationFilter{Enabled: new(true)}
}

func getProcessedEpochs(ctx context.Context, er ValidatorRepository, address string) ([]*Epoch, uint64, error) {
	f := repository.EpochFilter{Status: []EpochStatus{EpochStatus_InputsProcessed}}
	return er.ListEpochs(ctx, address, f, repository.Pagination{}, false)
}

func (s *Service) setApplicationCorrupted(ctx context.Context, app *Application, reasonFmt string, args ...any) error {
	reason := fmt.Sprintf(reasonFmt, args...)
	before := app.Status
	err := appstatus.SetCorrupted(ctx, s.Logger, s.repository, app, reason)
	if app.Status != before { // appstatus changes app only after the write succeeds.
		err = &claimStatusRecorded{err}
	}
	prtprotection.ReportStop(ctx, s.Logger, s.repository, app, 0, errors.New(reason))
	return err
}

// validateApplication calculates, validates and stores the claim and/or proofs
// for each processed epoch of the application.
// Epochs are iterated in ascending virtual-index order as returned by getProcessedEpochs.
func (s *Service) validateApplication(ctx context.Context, app *Application) (err error) {
	var retryKey *claimRetryKey // The epoch in progress, unless it is cooling.
	defer func() {
		if err != nil && retryKey != nil {
			err = s.failedClaim(*retryKey, app.IApplicationAddress.String(), err)
		}
	}()
	s.Logger.Debug("Starting validation", "application", app.Name)
	appAddress := app.IApplicationAddress.String()
	processedEpochs, _, err := getProcessedEpochs(ctx, s.repository, appAddress)
	if err != nil {
		return fmt.Errorf(
			"failed to get processed epochs of application %v. %w",
			app.IApplicationAddress, err,
		)
	}

	for _, epoch := range processedEpochs {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := claimRetryKey{applicationID: app.ID, epochIndex: epoch.Index}
		// A cooling epoch still reloads its state, so a failed read stays
		// visible, but that read does not extend the cooldown.
		waiting := s.claimWaiting(key)
		retryKey = nil
		if !waiting {
			retryKey = &key
		}
		// The application list and epoch list are discovery only. Reload the
		// application, epoch and stop boundary together before computing work.
		state, err := s.repository.GetEpochCompletionState(ctx, appAddress, epoch.Index)
		if err != nil {
			return fmt.Errorf("failed to read validation state for application %s epoch %d: %w", appAddress, epoch.Index, err)
		}
		if state == nil || state.Application == nil || state.Application.ID != app.ID || !state.Application.Enabled {
			return nil
		}
		allowed, err := state.AllowsEpochComputation()
		if err != nil {
			return fmt.Errorf("inconclusive validation state for application %s epoch %d: %w", appAddress, epoch.Index, err)
		}
		if !allowed {
			return nil
		}
		app, epoch = state.Application, state.Epoch
		if epoch.Status != EpochStatus_InputsProcessed {
			continue
		}
		if app.ForecloseBlock != 0 &&
			(app.ConsensusType != Consensus_PRT && epoch.LastBlock >= app.ForecloseBlock ||
				app.ConsensusType == Consensus_PRT && (epoch.TournamentAddress == nil || epoch.FirstBlock > app.ForecloseBlock)) {
			s.Logger.Info("Skipping foreclosed epoch that cannot be accepted",
				"application", appAddress,
				"epoch_index", epoch.Index,
				"last_block", epoch.LastBlock,
				"foreclose_block", app.ForecloseBlock,
			)
			continue
		}
		if s.claimWaiting(key) {
			return nil
		}
		retryKey = &key
		s.Logger.Debug("Started calculating outputs merkle root",
			"application", appAddress,
			"epoch_index", epoch.Index,
			"last_block", epoch.LastBlock,
		)

		if epoch.MachineHash == nil {
			return s.setApplicationCorrupted(ctx, app,
				"epoch %v (%v) has no machine hash", epoch.Index, epoch.VirtualIndex)
		}
		if epoch.TxBufferDataBlock == nil {
			return s.setApplicationCorrupted(ctx, app,
				"epoch %v (%v) has no outputs merkle root", epoch.Index, epoch.VirtualIndex)
		}

		merkleRoot, write, err := s.computeMerkleTreeAndProofs(ctx, app, epoch)
		if err != nil {
			// Tick owns operational error reporting. The returned error already
			// identifies the failed operation, application, and epoch.
			return err
		}

		input, err := s.repository.GetLastInput(ctx, appAddress, epoch.Index)
		if errors.Is(err, repository.ErrInvalidFinalBundleProof) && ctx.Err() == nil {
			return s.setApplicationCorrupted(ctx, app, "invalid last input proof for epoch %d: %v", epoch.Index, err)
		}
		if err != nil {
			return fmt.Errorf(
				"failed to get the last Input for epoch %v of application %v. %w",
				epoch.Index, appAddress, err,
			)
		}

		if input != nil {
			if input.TxBufferDataBlock == nil {
				return s.setApplicationCorrupted(ctx, app,
					"inconsistent state: epoch %v last input (%v) outputs merkle root is not defined",
					epoch.Index, input.Index)
			}

			// These are two stored views of the same post-input state. Check
			// their identity before classifying the outputs-root rule below.
			if *epoch.TxBufferDataBlock != *input.TxBufferDataBlock {
				return s.setApplicationCorrupted(ctx, app,
					"epoch %v outputs merkle root does not match last input %v merkle root. Expected: %v, Got %v",
					epoch.Index, input.Index, *input.TxBufferDataBlock, *epoch.TxBufferDataBlock)
			}

			if input.MachineHash == nil {
				return s.setApplicationCorrupted(ctx, app,
					"inconsistent state: epoch %v last input (%v) machine hash is not defined",
					epoch.Index, input.Index)
			}
			if *epoch.MachineHash != *input.MachineHash {
				return s.setApplicationCorrupted(ctx, app,
					"epoch %v machine hash does not match epoch last input (%v) machine hash. Expected: %v, Got %v",
					epoch.Index, input.Index, *input.MachineHash, *epoch.MachineHash)
			}
		} else { // empty epochs
			// DaveConsensus can have empty epochs. Authority and Quorum can't.
			if !app.IsDaveConsensus() {
				return s.setApplicationCorrupted(ctx, app,
					"epoch %v (%v) has no inputs while not DaveConsensus", epoch.Index, epoch.VirtualIndex)
			}

			if epoch.VirtualIndex > 0 {
				previousEpoch, err := s.repository.GetEpochByVirtualIndex(ctx, appAddress, epoch.VirtualIndex-1)
				if err != nil {
					return fmt.Errorf(
						"failed to get previous epoch for epoch %v (%v) of application %v. %w",
						epoch.Index, epoch.VirtualIndex, appAddress, err,
					)
				}

				// nil is a valid result from GetEpochByVirtualIndex.
				// However it indicates some kind of corruption when combined with the epoch.VirtualIndex > 0 check.
				if previousEpoch == nil {
					return s.setApplicationCorrupted(ctx, app,
						"epoch %v (%v) has no previous epoch", epoch.Index, epoch.VirtualIndex)
				}
				if previousEpoch.MachineHash == nil {
					return s.setApplicationCorrupted(ctx, app,
						"previous epoch %v (%v) machine hash is not defined", previousEpoch.Index, previousEpoch.VirtualIndex)
				}
				if *epoch.MachineHash != *previousEpoch.MachineHash {
					return s.setApplicationCorrupted(ctx, app,
						"epoch %v machine hash does not match previous epoch %v machine hash. Expected: %v, Got %v",
						epoch.Index, previousEpoch.Index, *previousEpoch.MachineHash, *epoch.MachineHash)
				}
				if previousEpoch.TxBufferDataBlock == nil {
					return s.setApplicationCorrupted(ctx, app,
						"previous epoch %v (%v) outputs merkle root is not defined", previousEpoch.Index, previousEpoch.VirtualIndex)
				}
				if *epoch.TxBufferDataBlock != *previousEpoch.TxBufferDataBlock {
					return s.setApplicationCorrupted(ctx, app,
						"epoch %v outputs merkle root does not match previous epoch %v one. Expected: %v, Got %v",
						epoch.Index, previousEpoch.Index, *previousEpoch.TxBufferDataBlock, *epoch.TxBufferDataBlock)
				}
			} else { // first epoch
				if *epoch.MachineHash != app.TemplateHash {
					return s.setApplicationCorrupted(ctx, app,
						"epoch %v machine hash does not match for application template hash. Expected: %v, Got %v",
						epoch.Index, app.TemplateHash, *epoch.MachineHash)
				}
			}
		}

		// The machine state remains the execution result even when its declared
		// root differs from the root calculated from local output bytes.
		epoch.CalculatedOutputsRoot = merkleRoot
		if app.IsDaveConsensus() {
			commitment, proof, err := s.buildCommitment(ctx, app, epoch, input)
			if err != nil {
				return fmt.Errorf("failed to compute commitment for epoch %v (%v) of application %v. %w",
					epoch.Index, epoch.VirtualIndex, appAddress, err,
				)
			}
			epoch.Commitment = commitment
			epoch.CommitmentProof = proof.Siblings
		}

		epoch.Status = EpochStatus_ClaimComputed

		// Store each proof batch after its scan closes, on the same connection.
		transactionStart := time.Now()
		err = s.repository.StoreClaimAndProofs(ctx, epoch, write)
		if err != nil {
			if errors.Is(err, repository.ErrApplicationNotRunnable) {
				s.Logger.Info("Claim publication admission ended before proofs were stored",
					"application", appAddress, "epoch_index", epoch.Index)
				continue
			}
			return fmt.Errorf(
				"failed to store claim and proofs for epoch %v of application %v. %w",
				epoch.Index, appAddress, err,
			)
		}
		delete(s.claimRetries, key)
		retryKey = nil
		if epoch.HasInvalidOutputsRoot() {
			s.reportWithheldSettlement(app, epoch, "join_state", "not_checked", "tournament_standing", "not_checked")
		}
		s.Logger.Info("Claim and output proofs stored", "application", appAddress, "epoch_index", epoch.Index,
			"transaction_elapsed", time.Since(transactionStart))

	}

	if len(processedEpochs) == 0 {
		s.Logger.Debug("no processed epochs to validate",
			"app", app.IApplicationAddress,
		)
	}

	return nil
}

func (s *Service) buildCommitment(
	ctx context.Context, app *Application, epoch *Epoch, lastInput *Input,
) (*common.Hash, *merkle.Proof, error) {
	if app == nil || epoch == nil {
		return nil, nil, fmt.Errorf("application or epoch is nil")
	}
	if !app.IsDaveConsensus() {
		return nil, nil, nil
	}
	started := time.Now()
	s.Logger.Debug("DaveConsensus: Building commitment for epoch",
		"application", app.Name,
		"epoch", epoch.Index)

	if epoch.InputIndexLowerBound > epoch.InputIndexUpperBound {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"invalid epoch %v (%v): lower bound (%v) > upper bound (%v)",
			epoch.Index, epoch.VirtualIndex, epoch.InputIndexLowerBound, epoch.InputIndexUpperBound)
	}
	if epoch.MachineHash == nil {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"epoch %v (%v) machine hash is not defined", epoch.Index, epoch.VirtualIndex)
	}
	inputCount := epoch.InputIndexUpperBound - epoch.InputIndexLowerBound
	if inputCount > MaxAdvanceStatesPerEpoch {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"input count is too large for epoch %v of application %v: max %v, got %v",
			epoch.Index, app.Name, MaxAdvanceStatesPerEpoch, inputCount)
	}

	layout, err := app.PRTLayout()
	if err != nil {
		return nil, nil, err
	}
	builder := newEntryBuilder(*epoch.MachineHash, uint32(layout.BundleHeight())) //nolint:gosec // A checked bundle has at most 15 levels.
	var rowsRead uint64
	if inputCount > 0 {
		total, err := s.repository.CountEpochStateHashes(ctx, app.ID, epoch.Index)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to count state hashes for epoch %d of application %s: %w", epoch.Index, app.Name, err)
		}
		if total < inputCount {
			return nil, nil, s.setApplicationCorrupted(ctx, app,
				"not enough state hashes for epoch %d of application %s: expected at least %d, got %d",
				epoch.Index, app.Name, inputCount, total)
		}
		rowsRead, err = s.appendEpochStateHashes(ctx, app, epoch, builder, total)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list state hashes for epoch %d of application %s: %w", epoch.Index, app.Name, err)
		}
		if rowsRead != total {
			if err := s.recheckStateHashRead(ctx, app, epoch, total); err != nil {
				return nil, nil, err
			}
			return nil, nil, s.setApplicationCorrupted(ctx, app,
				"inconsistent number of state hashes for epoch %d of application %s: expected %d, got %d",
				epoch.Index, app.Name, total, rowsRead)
		}
	}

	commitment, proof, err := s.finishCommitment(ctx, app, epoch, lastInput, builder, inputCount)
	if err != nil {
		return nil, nil, err
	}
	s.Logger.Info("DaveConsensus epoch commitment built",
		"application", app.Name, "epoch", epoch.Index, "commitment", commitment.String(),
		"state_hash_rows", rowsRead, "elapsed", time.Since(started))
	return commitment, proof, nil
}

func (s *Service) finishCommitment(
	ctx context.Context, app *Application, epoch *Epoch, lastInput *Input, builder *entryBuilder, inputCount uint64,
) (*common.Hash, *merkle.Proof, error) {
	// Epoch padding already opens the last leaf of a non-full epoch.
	if builder.appendErr == nil && inputCount == MaxAdvanceStatesPerEpoch &&
		builder.lastRow.MachineHash != builder.finalEntry.RootHash {
		if err := s.openLastBundle(ctx, app, epoch, lastInput, builder); err != nil {
			return nil, nil, err
		}
	}
	tree, err := builder.finish(inputCount)
	if err != nil {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"failed to build commitment for epoch %d of application %s with error: %v", epoch.Index, app.Name, err)
	}
	return s.proveCommitment(ctx, app, epoch, tree)
}

func (s *Service) openLastBundle(
	ctx context.Context, app *Application, epoch *Epoch, lastInput *Input, builder *entryBuilder,
) error {
	row := builder.lastRow
	location := fmt.Sprintf("application %s epoch %d input %d state hash row %d", app.Name, epoch.Index, row.InputIndex, row.Index)
	if row.Repetitions != 1 {
		return s.setApplicationCorrupted(ctx, app, "%s: opaque final bundle has %d repetitions, expected 1", location, row.Repetitions)
	}
	if lastInput == nil || lastInput.FinalBundleSiblingHashes == nil {
		return s.setApplicationCorrupted(ctx, app, "%s: missing final bundle proof", location)
	}
	if got, want := len(lastInput.FinalBundleSiblingHashes), int(builder.finalEntry.Height); got != want {
		return s.setApplicationCorrupted(ctx, app, "%s: final bundle proof has %d siblings, expected %d", location, got, want)
	}

	// The target leaf is the right child at each level. Keep only that
	// branch open, and use the stored siblings as the left subtree roots.
	bundle := merkle.TreeLeaf(*epoch.MachineHash)
	for _, sibling := range lastInput.FinalBundleSiblingHashes {
		bundle = merkle.OpaqueTree(sibling, bundle.Height).Join(bundle)
	}
	if bundle.RootHash != row.MachineHash {
		return s.setApplicationCorrupted(ctx, app, "%s: final bundle proof does not open stored root %v", location, row.MachineHash)
	}
	if err := builder.builder.ReplaceLast(bundle); err != nil {
		return s.failCommitmentProof(ctx, app, fmt.Errorf("%s: failed to open final bundle: %w", location, err))
	}
	return nil
}

const stateHashPageSize uint64 = 10000

func (s *Service) appendEpochStateHashes(
	ctx context.Context, app *Application, epoch *Epoch, builder *entryBuilder, total uint64,
) (uint64, error) {
	var read uint64
	var after *uint64
	for {
		if err := ctx.Err(); err != nil {
			return read, err
		}
		page, err := s.repository.ListEpochStateHashes(ctx, app.ID, epoch.Index, after, stateHashPageSize)
		if err != nil {
			return read, err
		}
		if uint64(len(page)) > stateHashPageSize {
			return read, fmt.Errorf("state hash page has %d rows, above limit %d", len(page), stateHashPageSize)
		}
		read += uint64(len(page))
		if read > total {
			return read, nil
		}
		var last uint64
		hasPrevious := after != nil
		if hasPrevious {
			last = *after
		}
		for _, row := range page {
			if hasPrevious && row.Index <= last {
				return read, fmt.Errorf("state hash page is not strictly increasing: index %d follows %d", row.Index, last)
			}
			last = row.Index
			hasPrevious = true
			builder.appendRow(row)
		}
		if uint64(len(page)) < stateHashPageSize {
			return read, nil
		}
		// Copy the cursor value, so no row keeps its page alive.
		cursor := last
		after = &cursor
	}
}

func (s *Service) recheckStateHashRead(ctx context.Context, app *Application, epoch *Epoch, expected uint64) error {
	count, err := s.repository.CountEpochStateHashes(ctx, app.ID, epoch.Index)
	if err != nil {
		return fmt.Errorf("failed to recheck state hash count for epoch %d of application %s: %w", epoch.Index, app.Name, err)
	}
	state, err := s.repository.GetEpochCompletionState(ctx, app.IApplicationAddress.Hex(), epoch.Index)
	if err != nil {
		return fmt.Errorf("failed to recheck epoch %d of application %s after state hash read: %w", epoch.Index, app.Name, err)
	}
	if count != expected {
		return fmt.Errorf("state hash count changed for epoch %d of application %s during read: expected %d, got %d",
			epoch.Index, app.Name, expected, count)
	}
	if state == nil || state.Application == nil || state.Application.ID != app.ID {
		return fmt.Errorf("application %s disappeared or changed identity during state hash read for epoch %d", app.Name, epoch.Index)
	}
	if state.Epoch == nil || state.Epoch.ApplicationID != app.ID || state.Epoch.Index != epoch.Index ||
		state.Epoch.Status != EpochStatus_InputsProcessed {
		return fmt.Errorf("epoch %d of application %s disappeared or changed during state hash read", epoch.Index, app.Name)
	}
	return nil
}

// proveCommitment checks the completed tree and proves its final machine state.
// Invalid stored dimensions or hashes are corruption. A broken internal tree
// invariant is a computation failure, not evidence that persisted data is wrong.
func (s *Service) proveCommitment(
	ctx context.Context,
	app *Application,
	epoch *Epoch,
	epochCommitmentTree *merkle.Tree,
) (*common.Hash, *merkle.Proof, error) {
	layout, err := app.PRTLayout()
	if err != nil {
		return nil, nil, err
	}
	expectedHeight := layout.RootHeight()
	if uint64(epochCommitmentTree.Height) != expectedHeight {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"epoch %v commitment tree height %v, expected %v — state hash repetitions are inconsistent",
			epoch.Index, epochCommitmentTree.Height, expectedHeight)
	}

	commitment := epochCommitmentTree.GetRootHash()
	proof, err := epochCommitmentTree.ProveLast()
	if err != nil {
		// ProveLast derives its own valid index. Any traversal failure in this
		// newly built tree is an internal error, even an out-of-range child index.
		failure := fmt.Errorf("failed to retrieve commitment proof for epoch %d of application %s: %w", epoch.Index, app.Name, err)
		return nil, nil, s.failCommitmentProof(ctx, app, failure)
	}
	// PRT reconstructs the root children from (epoch.MachineHash, proof).
	// The tree's last leaf must therefore be the epoch's final machine hash.
	if proof.Node != *epoch.MachineHash {
		return nil, nil, s.setApplicationCorrupted(ctx, app,
			"epoch %v commitment last leaf %v does not match machine hash %v",
			epoch.Index, proof.Node, *epoch.MachineHash)
	}
	lastPosition := (uint64(1) << expectedHeight) - 1
	if !proof.Pos.IsUint64() || proof.Pos.Uint64() != lastPosition || !proof.VerifyRoot(commitment) {
		failure := fmt.Errorf("invalid final commitment proof for epoch %d of application %s", epoch.Index, app.Name)
		return nil, nil, s.failCommitmentProof(ctx, app, failure)
	}
	return &commitment, proof, nil
}

func (s *Service) failCommitmentProof(ctx context.Context, app *Application, failure error) error {
	before := app.Status
	statusErr := appstatus.SetFailed(ctx, s.Logger, s.repository, app, failure.Error())
	prtprotection.ReportFailedStop(ctx, s.Logger, s.repository, app, failure)
	if app.Status != before { // appstatus changes app only after the write succeeds.
		return &claimStatusRecorded{failure}
	}
	return errors.Join(failure, statusErr)
}
