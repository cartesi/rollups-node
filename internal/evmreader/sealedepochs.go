// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/appstatus"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// A counter transition and its log page must describe the same chain view.
// A provider can return an inconsistent view during mining or a provisional
// reorg. Leave the cursor unchanged and retry on the next observation tick.
var errInconclusiveEpochView = errors.New("inconclusive sealed epoch view")

func (r *Service) initialSealedEpochSearchBlock(
	ctx context.Context,
	app appContracts,
	mostRecentBlockNumber uint64,
) (uint64, error) {
	r.Logger.Debug("Initializing application sealed epoch sync",
		"application", app.application.Name,
		"current_block", mostRecentBlockNumber,
	)
	deploymentBlock, err := ethutil.ReadDeploymentBlock(ctx, app.daveConsensus, mostRecentBlockNumber)
	if err != nil {
		if errors.Is(err, errContractNotDeployedAtBlock) {
			r.Logger.Debug("Skipping sealed epoch sync before consensus deployment",
				"application", app.application.Name,
				"address", app.application.IApplicationAddress,
				"consensus_address", app.application.IConsensusAddress,
				"block", mostRecentBlockNumber,
			)
		}
		return 0, fmt.Errorf("consensus %s: %w", app.application.IConsensusAddress, err)
	}

	// This is a local search floor, not evidence of a completed scan. Persisting
	// it before the constructor seal is stored could leave a cursor with no epoch.
	return deploymentBlock, nil
}

// epochZeroFirstBlock returns the first block of epoch 0, which is the scan
// start of the application. The admission step checked that the InputBox holds
// no input of the application before this block.
func (r *Service) epochZeroFirstBlock(
	ctx context.Context,
	app appContracts,
	consensusBlock uint64,
	mostRecentBlockNumber uint64,
) (uint64, error) {
	deploymentBlock, err := ethutil.ReadDeploymentBlock(ctx, app.applicationContract, mostRecentBlockNumber)
	if err != nil {
		if errors.Is(err, errContractNotDeployedAtBlock) {
			r.Logger.Debug("Skipping sealed epoch sync before application deployment",
				"application", app.application.Name,
				"address", app.application.IApplicationAddress,
				"block", mostRecentBlockNumber,
			)
		}
		return 0, fmt.Errorf("application %s: %w", app.application.IApplicationAddress, err)
	}
	start := ethutil.InputScanStart{
		InputBoxBlock:      app.application.IInputBoxBlock,
		ApplicationBlock:   deploymentBlock,
		DaveConsensusBlock: consensusBlock,
	}
	return start.Block(), nil
}

type sealConflictNotice struct {
	block  uint64
	reason string
}

func (r *Service) reportSealConflict(ctx context.Context, app *Application, block uint64, cause error) error {
	current, err := r.repository.GetApplication(ctx, app.IApplicationAddress.Hex())
	if err != nil {
		return errors.Join(cause, fmt.Errorf("confirming application %s after a rejected seal: %w", app.Name, err))
	}
	if current == nil || current.ID != app.ID || current.IApplicationAddress != app.IApplicationAddress || !current.Enabled {
		return fmt.Errorf("application %s changed after a rejected seal: %w", app.Name, repository.ErrNoUpdate)
	}
	app.Status, app.Reason = current.Status, current.Reason
	reason := fmt.Sprintf("Dave seal projection conflicts at block %d: %v", block, cause)
	result := fmt.Errorf("%w: Dave seal projection conflicts at block %d: %w", errApplicationStatusReported, block, cause)
	notice := sealConflictNotice{block: block, reason: cause.Error()}
	condition := "dave_seal_evidence_conflict"
	fields := []any{"observation_block", block}
	var acceptance *repository.SealAcceptanceConflict
	if errors.As(cause, &acceptance) {
		condition = "dave_seal_acceptance_conflict"
		fields = append(fields, "epoch_index", acceptance.EpochIndex, "acceptance_block", acceptance.Acceptance.Block,
			"acceptance_tx", acceptance.Acceptance.TransactionHash)
	}
	logger := r.Logger.With(append(fields, "condition", condition)...)
	if !app.Status.IsTerminal() || app.Status.IsExecutionTerminal() {
		if err := appstatus.RecordCorruption(ctx, logger, r.repository, app, reason); err != nil {
			return errors.Join(result, err)
		}
	} else if r.sealConflicts[app.ID] != notice {
		logger.Error("Dave seal projection conflicts with stored evidence", "application", app.Name,
			"address", app.IApplicationAddress, "application_status", app.Status, "error", cause)
	}
	if r.sealConflicts == nil {
		r.sealConflicts = make(map[int64]sealConflictNotice)
	}
	r.sealConflicts[app.ID] = notice
	return result
}

func (r *Service) scanDaveConsensusEpochsAndInputs(
	ctx context.Context,
	applications []appContracts,
	mostRecentBlockNumber uint64,
) bool {
	success := true
	if len(r.sealConflicts) > 0 {
		active := make(map[int64]bool, len(applications))
		for _, app := range applications {
			active[app.application.ID] = true
		}
		for id := range r.sealConflicts {
			if !active[id] {
				delete(r.sealConflicts, id)
			}
		}
	}
	r.Logger.Debug("Checking for new epochs and inputs", "apps", applications)

	// Process each application individually since each has its own DaveConsensus contract
	for _, app := range applications {
		if app.inputSource == nil {
			success = false
			r.Logger.Error("Cannot scan DaveConsensus epochs: InputBox adapter is missing",
				"application", app.application.Name,
				"address", app.application.IApplicationAddress,
				"input_box", app.application.IInputBoxAddress,
			)
			continue
		}
		r.Logger.Debug("Processing DaveConsensus application",
			"application", app.application.Name,
			"consensus_address", app.application.IConsensusAddress)

		observationEndBlock := foreclosureBoundedEndBlock(app.application, mostRecentBlockNumber)
		source, err := r.checkDaveInputSource(ctx, app, mostRecentBlockNumber)
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			if errors.Is(err, repository.ErrNoUpdate) {
				r.Logger.Warn("Dave registration changed before the mismatch could be recorded; retrying from the saved cursors",
					"application", app.application.Name, "address", app.application.IApplicationAddress,
					"block", mostRecentBlockNumber, "error", err)
			} else if !errors.Is(err, errContractNotDeployedAtBlock) {
				success = false
				r.Logger.Warn("Dave input source check deferred", "application", app.application.Name,
					"address", app.application.IApplicationAddress, "block", mostRecentBlockNumber, "error", err)
			}
			continue
		}
		if source == nil {
			continue // A confirmed registration mismatch was recorded and reported.
		}
		// The plan keeps a foreclosed application whose cursors cover its
		// foreclose block only for the link check above, which handles its
		// stored registration mismatch. Like an application with no record,
		// it gets no other read.
		if daveScansCoverForecloseBlock(app.application) {
			continue
		}
		app.checkedInputSource = source
		err = r.processApplicationSealedEpochs(ctx, app, observationEndBlock)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return false // shutting down
			}
			if errors.Is(err, repository.ErrApplicationDisabled) {
				// The operator disabled this application during the scan.
				continue
			}
			if errors.Is(err, errContractNotDeployedAtBlock) {
				// Registration can precede deployment visibility at the configured
				// block. Neither sealed nor open epochs can be observed yet.
				continue
			}
			if errors.Is(err, errApplicationStatusReported) {
				// Only a recorded integrity status makes this fault app-local.
				// A failed escalation from an execution terminal still fails the scan.
				if app.application.Status != ApplicationStatus_Corrupted && app.application.Status != ApplicationStatus_Diverged {
					success = false
				}
				continue
			}
			success = false
			if errors.Is(err, repository.ErrLockTimeout) && txsender.WaitOnly(err, repository.ErrLockTimeout) {
				r.Logger.Warn("Dave seal observation waits for a database lock; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress,
					"consensus_address", app.application.IConsensusAddress,
					"from_block", app.application.LastEpochCheckBlock, "to_block", observationEndBlock, "error", err)
				continue
			}
			if errors.Is(err, errInconclusiveEpochView) {
				r.Logger.Warn("Sealed epoch reads disagree; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress,
					"consensus_address", app.application.IConsensusAddress,
					"from_block", app.application.LastEpochCheckBlock, "to_block", observationEndBlock, "error", err)
				continue
			}
			if errors.Is(err, repository.ErrDaveInputSourceChanged) && txsender.WaitOnly(err, repository.ErrDaveInputSourceChanged) {
				r.Logger.Warn("Dave input source changed; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress, "error", err)
				continue
			}
			r.Logger.Error("Error processing application sealed epochs",
				"application", app.application.Name,
				"consensus_address", app.application.IConsensusAddress,
				"error", err)
			continue
		}

		if stageErr := r.observeDaveStages(ctx, app, observationEndBlock); stageErr != nil {
			if ctx.Err() != nil {
				return false
			}
			if errors.Is(stageErr, repository.ErrEpochEvidenceConflict) {
				err := r.setApplicationCorrupted(ctx, app.application, "Dave stage projection conflicts through block %d: %v",
					observationEndBlock, stageErr)
				if app.application.Status != ApplicationStatus_Corrupted {
					success = false
					r.Logger.Error("Cannot record Dave stage conflict", "application", app.application.Name, "error", err)
				}
				continue
			}
			// A stage locator can be retried independently of input and seal coverage.
			const stageWarningInterval = 30 * time.Second
			id := app.application.ID
			if time.Since(r.stageWarnings[id]) >= stageWarningInterval {
				if r.stageWarnings == nil {
					r.stageWarnings = make(map[int64]time.Time)
				}
				r.stageWarnings[id] = time.Now()
				message, condition := "Cannot verify Dave stage evidence", "dave_stage_evidence_incomplete"
				if errors.Is(stageErr, repository.ErrLockTimeout) && txsender.WaitOnly(stageErr, repository.ErrLockTimeout) {
					message, condition = "Dave stage projection waits for a database lock", "dave_stage_lock_timeout"
				}
				r.Logger.Warn(message, "condition", condition,
					"application", app.application.Name, "observation_block", observationEndBlock, "error", stageErr)
			}
		} else {
			delete(r.stageWarnings, app.application.ID)
		}

		delete(r.sealConflicts, app.application.ID)
		// Open-epoch input ingestion is L1 observation, not machine execution.
		// Keep it active for non-executing applications and bound it at the
		// foreclosure block just like the sealed-epoch scan above.
		err = r.processApplicationOpenEpoch(ctx, app, observationEndBlock)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return false // shutting down
			}
			if errors.Is(err, errApplicationStatusReported) {
				if app.application.Status != ApplicationStatus_Corrupted && app.application.Status != ApplicationStatus_Diverged {
					success = false
				}
				continue
			}
			success = false
			if errors.Is(err, repository.ErrLockTimeout) && txsender.WaitOnly(err, repository.ErrLockTimeout) {
				r.Logger.Warn("Open Dave epoch waits for a database lock; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress,
					"from_block", app.application.LastInputCheckBlock, "to_block", observationEndBlock, "error", err)
				continue
			}
			if errors.Is(err, errInconclusiveInputView) {
				r.Logger.Warn("Open epoch input reads disagree; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress,
					"consensus_address", app.application.IConsensusAddress,
					"from_block", app.application.LastInputCheckBlock, "to_block", observationEndBlock, "error", err)
				continue
			}
			if errors.Is(err, repository.ErrDaveInputSourceChanged) && txsender.WaitOnly(err, repository.ErrDaveInputSourceChanged) {
				r.Logger.Warn("Dave input source changed; retrying from the saved cursor",
					"application", app.application.Name, "address", app.application.IApplicationAddress, "error", err)
				continue
			}
			r.Logger.Error("Error processing application open epoch",
				"application", app.application.Name,
				"consensus_address", app.application.IConsensusAddress,
				"error", err)
			continue
		}
	}
	return success
}

func (r *Service) processApplicationSealedEpochs(
	ctx context.Context,
	app appContracts,
	mostRecentBlockNumber uint64,
) error {
	lastEpochCheckBlock := app.application.LastEpochCheckBlock
	initializing := lastEpochCheckBlock == 0
	// Epoch 0 is prepared only in a pass that starts with no stored seal.
	var epochZeroFirstBlock uint64
	if initializing {
		deploymentBlock, err := r.initialSealedEpochSearchBlock(ctx, app, mostRecentBlockNumber)
		if err != nil {
			return fmt.Errorf("failed to determine start block for epoch search: %w", err)
		}
		epochZeroFirstBlock, err = r.epochZeroFirstBlock(ctx, app, deploymentBlock, mostRecentBlockNumber)
		if err != nil {
			return fmt.Errorf("failed to determine first block of epoch 0: %w", err)
		}
		lastEpochCheckBlock = deploymentBlock - 1
	}

	if mostRecentBlockNumber < lastEpochCheckBlock {
		if app.application.ForecloseBlock != 0 && app.application.ForecloseBlock == mostRecentBlockNumber {
			r.Logger.Debug("Sealed epoch scan already covers foreclosure block",
				"application", app.application.Name, "foreclose_block", mostRecentBlockNumber,
				"last_epoch_check_block", lastEpochCheckBlock)
			return nil // The independent input cursor can still require a drain.
		}
		r.Logger.Warn(
			"Not reading sealed epochs: most recent block is lower than the last processed one",
			"application", app.application.Name, "address", app.application.IApplicationAddress,
			"last_epoch_check_block", app.application.LastEpochCheckBlock,
			"most_recent_block", mostRecentBlockNumber,
		)
		return nil
	} else if mostRecentBlockNumber == lastEpochCheckBlock {
		r.Logger.Debug("Not reading sealed epochs: already checked the most recent blocks",
			"application", app.application.Name, "address", app.application.IApplicationAddress,
			"last_epoch_check_block", app.application.LastEpochCheckBlock,
			"most_recent_block", mostRecentBlockNumber,
		)
		return nil
	}

	nextSearchBlock := lastEpochCheckBlock + 1
	r.Logger.Debug("Checking sealed epochs for application",
		"application", app.application.Name,
		"last_epoch_check_block", lastEpochCheckBlock,
		"next_search_block", nextSearchBlock,
		"most_recent_block", mostRecentBlockNumber,
	)

	head, err := r.observationBlockHash(ctx, mostRecentBlockNumber)
	if err != nil {
		return err
	}
	references := map[uint64]common.Hash{mostRecentBlockNumber: head}
	counts := make(map[uint64]*big.Int)
	oracle := func(ctx context.Context, block uint64) (*big.Int, error) {
		if value, ok := counts[block]; ok {
			return value, nil
		}
		hash, ok := references[block]
		if !ok {
			var err error
			hash, err = r.observationBlockHash(ctx, block)
			if err != nil {
				return nil, err
			}
			references[block] = hash
		}
		sealed, err := app.daveConsensus.GetCurrentSealedEpoch(blockCallOpts(ctx, block, hash))
		if err != nil {
			return nil, fmt.Errorf("reading sealed epoch at block %d: %w", block, err)
		}
		if sealed.EpochNumber == nil || !sealed.EpochNumber.IsUint64() {
			return nil, fmt.Errorf("%w: invalid sealed epoch number at block %d", errInconclusiveEpochView, block)
		}
		counts[block] = sealed.EpochNumber
		return sealed.EpochNumber, nil
	}

	previous := big.NewInt(-1)
	if !initializing {
		previous, err = oracle(ctx, lastEpochCheckBlock)
		if err != nil {
			return err
		}
	}
	cursor := app.application.LastEpochCheckBlock
	searchVerified := false
	publish := func(through uint64, seals []repository.SealedEpoch, inputReferences map[uint64]common.Hash) error {
		if !searchVerified {
			// FindTransitions finishes the search before invoking the hits.
			for block, hash := range references {
				if err := r.requireObservationBlock(ctx, block, hash); err != nil {
					return err
				}
			}
			searchVerified = true
		}
		for block, hash := range inputReferences {
			if err := r.requireObservationBlock(ctx, block, hash); err != nil {
				return err
			}
		}
		if err := r.requireObservationBlock(ctx, mostRecentBlockNumber, head); err != nil {
			return err
		}
		err := r.repository.StoreDaveSealedEpochs(ctx, *app.checkedInputSource, cursor, through, seals)
		if errors.Is(err, repository.ErrEpochEvidenceConflict) {
			return r.reportSealConflict(ctx, app.application, through, err)
		}
		if errors.Is(err, repository.ErrInputLogIdentityConflict) {
			return r.setApplicationCorrupted(ctx, app.application, "Dave seal projection conflicts through block %d: %v", through, err)
		}
		if err != nil {
			return fmt.Errorf("publishing Dave seals through block %d: %w", through, err)
		}
		cursor, app.application.LastEpochCheckBlock = through, through
		return nil
	}
	onHit := func(block uint64) error {
		inputReferences := map[uint64]common.Hash{block: references[block]}
		seals, next, err := r.prepareEpochTransition(ctx, app, block, previous, epochZeroFirstBlock, inputReferences)
		if errors.Is(err, repository.ErrEpochEvidenceConflict) {
			return r.reportSealConflict(ctx, app.application, block, err)
		}
		if err != nil {
			return err
		}
		if known, err := oracle(ctx, block); err != nil {
			return err
		} else if known.Cmp(next) != 0 {
			return fmt.Errorf("%w: seal count changed at block %d", errInconclusiveEpochView, block)
		}
		if err := publish(block, seals, inputReferences); err != nil {
			return err
		}
		previous = next
		return nil
	}
	if _, err := ethutil.FindTransitions(ctx, nextSearchBlock, mostRecentBlockNumber, previous, oracle, onHit); err != nil {
		return fmt.Errorf("failed to walk epoch transitions: %w", err)
	}
	if tip, err := oracle(ctx, mostRecentBlockNumber); err != nil {
		return err
	} else if tip.Cmp(previous) != 0 {
		return fmt.Errorf("%w: seal count at head differs from published seals", errInconclusiveEpochView)
	}
	if cursor < mostRecentBlockNumber {
		if err := publish(mostRecentBlockNumber, nil, nil); err != nil {
			return err
		}
	}
	if initializing {
		r.Logger.Info("Application sealed epoch sync initialized",
			"application", app.application.Name, "consensus_address", app.application.IConsensusAddress,
			"deployment_block", nextSearchBlock,
			"last_epoch_check_block", mostRecentBlockNumber)
	}

	r.Logger.Debug("Sealed epoch search completed", "application", app.application.Name, "most_recent_block", mostRecentBlockNumber)

	return nil
}

// prepareEpochTransition uses epochZeroFirstBlock only when previous is -1,
// that is, when the seals at block start with epoch 0.
func (r *Service) prepareEpochTransition(
	ctx context.Context, app appContracts, block uint64, previous *big.Int, epochZeroFirstBlock uint64,
	references map[uint64]common.Hash,
) ([]repository.SealedEpoch, *big.Int, error) {
	hash, ok := references[block]
	if !ok {
		var err error
		hash, err = r.observationBlockHash(ctx, block)
		if err != nil {
			return nil, nil, err
		}
		references[block] = hash
	}
	current, err := app.daveConsensus.GetCurrentSealedEpoch(blockCallOpts(ctx, block, hash))
	if err != nil {
		return nil, nil, fmt.Errorf("reading sealed epoch at transition block %d: %w", block, err)
	}
	events, err := app.daveConsensus.RetrieveSealedEpochs(&bind.FilterOpts{Context: ctx, Start: block, End: &block})
	if err != nil {
		return nil, nil, fmt.Errorf("reading sealed epoch events at block %d: %w", block, err)
	}
	if !validSealRange(app.application.IConsensusAddress, block, hash, previous, current, events) {
		return nil, nil, fmt.Errorf("%w: incomplete or inconsistent seal events at block %d", errInconclusiveEpochView, block)
	}

	firstBlock := epochZeroFirstBlock
	nextInput := uint64(0)
	if previous.Sign() >= 0 {
		prev, err := r.repository.GetEpoch(ctx, app.application.IApplicationAddress.Hex(), previous.Uint64())
		if err != nil {
			return nil, nil, err
		}
		if prev == nil {
			return nil, nil, fmt.Errorf("%w: missing predecessor epoch %s", repository.ErrEpochEvidenceConflict, previous)
		}
		firstBlock, nextInput = prev.LastBlock, prev.InputIndexUpperBound
	}
	seals := make([]repository.SealedEpoch, 0, len(events))
	for _, event := range events {
		lower, upper := event.InputIndexLowerBound.Uint64(), event.InputIndexUpperBound.Uint64()
		if firstBlock == 0 || firstBlock > block || lower != nextInput {
			return nil, nil, fmt.Errorf("%w: inconsistent input bounds for sealed epoch %s", errInconclusiveEpochView, event.EpochNumber)
		}
		epoch := &Epoch{Index: event.EpochNumber.Uint64(), FirstBlock: firstBlock, LastBlock: block,
			InputIndexLowerBound: lower, InputIndexUpperBound: upper, TournamentAddress: &event.Tournament, Status: EpochStatus_Closed}
		seal := repository.SealedEpoch{Epoch: epoch}
		if epoch.Index != 0 {
			seal.Acceptance = &repository.EpochEvent{Block: block, TransactionHash: event.Raw.TxHash}
			seal.AcceptedResult = &repository.PRTAcceptedResult{Machine: event.InitialMachineStateHash, Outputs: event.OutputsMerkleRoot}
		}
		if upper > lower {
			seal.Inputs, _, err = r.fetchInputsAt(ctx, app, firstBlock, block, new(big.Int).SetUint64(lower), lower, upper, references)
			if err != nil {
				return nil, nil, fmt.Errorf("fetching inputs for sealed epoch %d: %w", epoch.Index, err)
			}
			if uint64(len(seal.Inputs)) != upper-lower {
				return nil, nil, fmt.Errorf("%w: incomplete inputs for sealed epoch %d", errInconclusiveEpochView, epoch.Index)
			}
		}
		seals = append(seals, seal)
		firstBlock, nextInput = block, upper
	}
	if err := r.requireObservationBlock(ctx, block, hash); err != nil {
		return nil, nil, err
	}
	return seals, current.EpochNumber, nil
}

func validSealRange(address common.Address, block uint64, hash common.Hash, previous *big.Int,
	current DaveCurrentSealedEpoch, events []*idaveconsensus.IDaveConsensusEpochSealed,
) bool {
	if block == 0 || len(events) == 0 || current.EpochNumber == nil || !current.EpochNumber.IsUint64() ||
		current.InputIndexLowerBound == nil || current.InputIndexUpperBound == nil {
		return false
	}
	delta := new(big.Int).Sub(current.EpochNumber, previous)
	if !delta.IsUint64() || delta.Uint64() != uint64(len(events)) {
		return false
	}
	expected := new(big.Int).Set(previous)
	var prior *types.Log
	for _, event := range events {
		expected.Add(expected, common.Big1)
		if event == nil || event.EpochNumber == nil || event.EpochNumber.Cmp(expected) != 0 ||
			event.InputIndexLowerBound == nil || !event.InputIndexLowerBound.IsUint64() ||
			event.InputIndexUpperBound == nil || !event.InputIndexUpperBound.IsUint64() ||
			event.InputIndexUpperBound.Cmp(event.InputIndexLowerBound) < 0 || event.Tournament == (common.Address{}) {
			return false
		}
		raw := &event.Raw
		if raw.Address != address || raw.BlockNumber != block || raw.BlockHash != hash ||
			raw.Removed || raw.TxHash == (common.Hash{}) ||
			(prior != nil && (prior.Index >= raw.Index || prior.TxIndex > raw.TxIndex)) {
			return false
		}
		prior = raw
	}
	last := events[len(events)-1]
	return last.InputIndexLowerBound.Cmp(current.InputIndexLowerBound) == 0 &&
		last.InputIndexUpperBound.Cmp(current.InputIndexUpperBound) == 0 && last.Tournament == current.Tournament
}

func (r *Service) processApplicationOpenEpoch(
	ctx context.Context,
	app appContracts,
	mostRecentBlockNumber uint64,
) error {
	// The input cursor covers complete blocks. A sealed batch in this tick
	// can advance it only to the block before its seal.
	if mostRecentBlockNumber < app.application.LastInputCheckBlock {
		r.Logger.Warn(
			"Not checking for inputs on current open epoch: most recent block is lower than the last processed one",
			"application", app.application.Name, "address", app.application.IApplicationAddress,
			"last_input_check_block", app.application.LastInputCheckBlock,
			"most_recent_block", mostRecentBlockNumber,
		)
		return nil
	} else if mostRecentBlockNumber == app.application.LastInputCheckBlock {
		r.Logger.Debug("Not checking for inputs on current open epoch: already checked the most recent blocks",
			"application", app.application.Name, "address", app.application.IApplicationAddress,
			"last_input_check_block", app.application.LastInputCheckBlock,
			"most_recent_block", mostRecentBlockNumber,
		)
		return nil
	}

	r.Logger.Debug("Checking for inputs on current open epoch",
		"application", app.application.Name,
		"most_recent_block", mostRecentBlockNumber,
	)

	lastEpoch, err := r.repository.GetLastNonOpenEpoch(ctx, app.application.IApplicationAddress.String())
	if err != nil {
		return fmt.Errorf("failed to get last non open epoch: %w", err)
	}
	if lastEpoch == nil {
		return r.setApplicationCorrupted(ctx, app.application,
			"invalid state. no non open epochs found for application")
	}

	nextEpochNumber := lastEpoch.Index + 1
	openEpoch, err := r.repository.GetEpoch(ctx, app.application.IApplicationAddress.Hex(), nextEpochNumber)
	if err != nil {
		return fmt.Errorf("failed to fetch epoch %d: %w", nextEpochNumber, err)
	}
	if openEpoch == nil {
		// Create epoch from sealed event
		openEpoch = &Epoch{
			Index:                nextEpochNumber,
			FirstBlock:           lastEpoch.LastBlock,
			LastBlock:            mostRecentBlockNumber,
			InputIndexLowerBound: lastEpoch.InputIndexUpperBound,
			InputIndexUpperBound: lastEpoch.InputIndexUpperBound,
			Status:               EpochStatus_Open,
		}
	}

	lastInputCheckBlock, err := r.repository.GetEventLastCheckBlock(ctx, app.application.ID, MonitoredEvent_InputAdded)
	if err != nil {
		return fmt.Errorf("failed to get last input check block: %w", err)
	}
	if lastInputCheckBlock >= mostRecentBlockNumber {
		return nil
	}

	// Fetch inputs for this epoch from the InputBox
	inputCount, err := r.repository.GetNumberOfInputs(
		ctx, app.application.IApplicationAddress.String())
	if err != nil {
		return fmt.Errorf(
			"failed to get number of inputs from repository: %w", err)
	}
	prevValue := new(big.Int).SetUint64(inputCount)
	inputs, endCount, err := r.fetchInputs(ctx, app,
		lastInputCheckBlock+1, mostRecentBlockNumber,
		prevValue,
		openEpoch.InputIndexLowerBound, math.MaxUint64)
	if err != nil {
		return fmt.Errorf("failed to fetch inputs for epoch %d: %w", openEpoch.Index, err)
	}
	if endCount < inputCount || endCount-inputCount != uint64(len(inputs)) {
		return fmt.Errorf("%w: open epoch %d input count mismatch: stored %d, on-chain %d, got %d",
			errInconclusiveInputView, openEpoch.Index, inputCount, endCount, len(inputs))
	}

	// increase the upper bound according to the number of fetched inputs
	openEpoch.InputIndexUpperBound += uint64(len(inputs))
	openEpoch.LastBlock = mostRecentBlockNumber

	r.Logger.Debug("Storing open epoch",
		"application", app.application.Name,
		"epoch_number", openEpoch.Index,
		"new_inputs", len(inputs),
	)
	// Store epoch and inputs
	epochInputMap := map[*Epoch][]*Input{openEpoch: inputs}

	err = r.repository.CreateDaveOpenEpochInputs(ctx, *app.checkedInputSource, epochInputMap, mostRecentBlockNumber)

	if err != nil {
		if errors.Is(err, repository.ErrInputLogIdentityConflict) {
			return r.setApplicationCorrupted(ctx, app.application,
				"open epoch %d input L1 log identity conflicts with stored data; operator reset required: %v", openEpoch.Index, err)
		}
		return fmt.Errorf("failed to store epoch and inputs: %w", err)
	}

	r.Logger.Debug("Stored open epoch and inputs",
		"application", app.application.Name,
		"epoch_number", nextEpochNumber,
		"num_inputs", len(inputs),
		"block", mostRecentBlockNumber)

	return nil
}
