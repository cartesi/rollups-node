// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
)

// acceptClaimsAndUpdateDatabase looks for ClaimAccepted events on chain and
// moves local epochs to CLAIM_ACCEPTED.
//
// Tick normally passes CLAIM_STAGED epochs here. Other reconciliation paths
// may move CLAIM_SUBMITTED or CLAIM_COMPUTED directly to CLAIM_ACCEPTED, and
// UpdateEpochWithAcceptedClaim accepts those source states.
//
// It returns the number of successful state changes and any errors.
func (s *Service) acceptClaimsAndUpdateDatabase(
	ctx context.Context,
	stagedEpochs map[int64]*model.Epoch,
	apps map[int64]*model.Application,
	defaultBlockNumber *big.Int,
) (int, error) {
	return s.observeClaims(ctx, stagedEpochs, apps, defaultBlockNumber, s.processAcceptedClaimEvent)
}

func (s *Service) processAcceptedClaimEvent(
	ctx context.Context,
	work claimWork,
	defaultBlockNumber *big.Int,
) (out claimStepResult) {
	app := work.app
	currEpoch := work.epoch

	if err := requireObservedStaging(currEpoch, defaultBlockNumber.Uint64()); err != nil {
		return claimRetryLater(err)
	}

	if err := s.checkConsensusForAddressChange(ctx, app, defaultBlockNumber); err != nil {
		return claimDropped(err)
	}

	if currEpoch.HasInvalidOutputsRoot() {
		// This pass also owns the retained IOR staging substep. Remove only
		// its temporary batch entry, so the outer loop does not repeat it.
		defer func() { out.drop = true }()
		var err error
		work, err = s.prepareIORObservation(ctx, work, claimAcceptPage, defaultBlockNumber.Uint64())
		if work.ior != nil {
			defer func() { out = s.completeIORObservation(ctx, work, out) }()
		}
		if err != nil {
			return s.fallbackStagedIORObservation(ctx, work, defaultBlockNumber, err)
		}
	}
	var currEvent, covering *iconsensus.IConsensusClaimAccepted
	if !work.scanCovered() {
		var err error
		_, currEvent, covering, err = s.blockchain.findClaimAcceptedEventAndSucc(
			ctx, app, currEpoch, work.scanFromBlock(), defaultBlockNumber.Uint64(),
		)
		if err != nil {
			return s.fallbackStagedIORObservation(ctx, work, defaultBlockNumber, err)
		}
	}

	if currEvent == nil || !claimAcceptedEventMatchesEpoch(app, currEpoch, currEvent) {
		if work.ior != nil {
			if covering != nil && (work.ior.readErr != nil || work.ior.claim.Status != claimStatusAccepted) {
				if err := s.validateIORPointReference(ctx, work); err != nil {
					return s.fallbackStagedIORObservation(ctx, work, defaultBlockNumber, err)
				}
				s.reportCoveredIOR(app, currEpoch, covering, defaultBlockNumber.Uint64())
			} else if covering == nil && s.defaultBlock.Provisional() {
				// A complete provisional replay can lose the previous acceptance.
				key := iorStageKey{app.ID, currEpoch.Index}
				if s.iorStages[key].finalized {
					delete(s.iorStages, key)
				}
			}
			return s.reconcileRetainedStagedIOR(ctx, work, defaultBlockNumber)
		}
		return claimNoProgress()
	}

	s.Logger.Debug("Found ClaimAccepted Event",
		"app", currEvent.AppContract,
		"outputs_merkle_root", fmt.Sprintf("%x", currEvent.OutputsMerkleRoot),
		"last_block", currEvent.LastProcessedBlockNumber.Uint64(),
	)
	matches, ok := claimAcceptedEventMatches(app, currEpoch, currEvent)
	if !ok {
		return claimDropped(s.markMatcherPrecondFailure(ctx, app, currEpoch, "acceptClaimsAndUpdateDatabase"))
	}
	if !matches {
		if work.ior != nil {
			if err := s.validateIORPointReference(ctx, work); err != nil {
				return s.fallbackStagedIORObservation(ctx, work, defaultBlockNumber, err)
			}
			s.reportCoveredIOR(app, currEpoch, currEvent, defaultBlockNumber.Uint64())
		}
		return claimDropped(s.markAcceptedDivergence(ctx, app, currEpoch, currEvent, "acceptClaimsAndUpdateDatabase"))
	}
	if s.defaultBlock.Provisional() {
		claim, err := s.observedStagedClaimStatus(ctx, work, defaultBlockNumber)
		if err != nil {
			return claimRetryLater(err)
		}
		if claim.Status != claimStatusAccepted || claim.StagedOutputsMerkleRoot != currEvent.OutputsMerkleRoot {
			return claimRetryLater(txsender.ErrInconclusive)
		}
		if err := s.refreshStagedClaim(ctx, app, currEpoch, claim, defaultBlockNumber.Uint64()); err != nil {
			return claimRetryLater(err)
		}
	}
	if work.ior != nil {
		if err := s.validateIORPointReference(ctx, work); err != nil {
			return claimRetryLater(err)
		}
	}
	s.Logger.Debug("Updating claim status to accepted",
		"app", app.IApplicationAddress,
		"outputs_merkle_root", hashToHex(currEpoch.TxBufferDataBlock),
		"last_block", currEpoch.LastBlock,
	)
	txHash := currEvent.Raw.TxHash
	err := s.repository.UpdateEpochWithAcceptedClaim(ctx, currEpoch.ApplicationID, currEpoch.Index, &txHash)
	if err != nil {
		return claimDropped(err)
	}
	s.reportAcceptedIOR(app, currEpoch, "claim_accepted_event", defaultBlockNumber.Uint64(),
		"event_block", currEvent.Raw.BlockNumber, "event_transaction", txHash)
	s.Logger.Info("Claim accepted",
		"app", currEvent.AppContract,
		"event_block_number", currEvent.Raw.BlockNumber,
		"outputs_merkle_root", fmt.Sprintf("%x", currEvent.OutputsMerkleRoot),
		"last_block", currEvent.LastProcessedBlockNumber.Uint64(),
		"tx", txHash,
	)
	return claimWorkCompleted(1)
}

// observeStagedClaims checks committed staging facts against the configured view.
// The publisher collects ready accept
// candidates. Reader mode observes without constructing publication work.
func (s *Service) observeStagedClaims(
	ctx context.Context,
	stagedEpochs map[int64]*model.Epoch,
	apps map[int64]*model.Application,
	defaultBlockNumber *big.Int,
) (int, error) {
	return s.observeClaims(ctx, stagedEpochs, apps, defaultBlockNumber, s.processStagedClaim)
}

func (s *Service) processStagedClaim(
	ctx context.Context,
	work claimWork,
	defaultBlockNumber *big.Int,
) claimStepResult {
	app := work.app
	currEpoch := work.epoch

	currentBlock, result, done := s.stagedClaimReadyForAccept(ctx, work, defaultBlockNumber)
	if done {
		return result
	}

	// Read the claim state before sending acceptClaim. Use the same block
	// number for all reads in this tick.
	claim, err := s.observedStagedClaimStatus(ctx, work, defaultBlockNumber)
	if err != nil {
		return claimRetryLater(fmt.Errorf("getClaim before acceptClaim (app=%v, epoch=%d): %w",
			app.IApplicationAddress, currEpoch.Index, err))
	}
	if work.ior != nil {
		if err := s.validateIORPointReference(ctx, work); err != nil {
			return claimRetryLater(err)
		}
	}
	// A foreclosed application has no remaining on-chain path for a claim that
	// is not already ACCEPTED, so terminalize it to CLAIM_FORECLOSED instead of
	// running the generic accept/divergence handling (which would otherwise mark
	// the app FAILED on an UNSTAGED reading and leave the drain behind a
	// re-enable loop).
	if app.ForecloseBlock != 0 && claim.Status != claimStatusAccepted {
		return s.terminalizeForeclosedStagedClaim(ctx, app, currEpoch, currentBlock)
	}
	if work.scanCovered() && claim.Status == claimStatusStaged {
		if claim.StagingBlockNumber == nil || !claim.StagingBlockNumber.IsUint64() ||
			currEpoch.StagedAtBlock == nil || claim.StagingBlockNumber.Uint64() != *currEpoch.StagedAtBlock {
			return claimRetryLater(txsender.ErrInconclusive)
		}
		return claimRetryLater(s.verifyClaimOutputsMatch(ctx, app, currEpoch, claim, "observeStagedClaims"))
	}
	if result, done := s.handlePreAcceptClaimStatus(ctx, app, currEpoch, claim, currentBlock); done {
		return result
	}
	return claimNoProgress()
}

func (s *Service) stagedClaimReadyForAccept(
	ctx context.Context,
	work claimWork,
	defaultBlockNumber *big.Int,
) (uint64, claimStepResult, bool) {
	app, currEpoch := work.app, work.epoch
	if err := s.checkConsensusForAddressChange(ctx, app, defaultBlockNumber); err != nil {
		return 0, claimRetryLater(err), true
	}

	if currEpoch.StagedAtBlock == nil {
		// Invariant: CLAIM_STAGED rows must have staged_at_block. The database
		// CHECK should stop this from happening.
		err := s.setApplicationCorrupted(ctx, app,
			"epoch %d (%d) is CLAIM_STAGED but staged_at_block is nil",
			currEpoch.Index, currEpoch.VirtualIndex)
		return 0, claimRetryLater(err), true
	}

	currentBlock := defaultBlockNumber.Uint64()
	if err := requireObservedStaging(currEpoch, currentBlock); err != nil {
		return currentBlock, claimRetryLater(err), true
	}
	s.reportStoredStageIOR(work, currentBlock)
	if app.ForecloseBlock != 0 {
		return currentBlock, claimNoProgress(), false
	}
	// The staging period has not passed yet. Try again in a later tick.
	if currentBlock-*currEpoch.StagedAtBlock < app.ClaimStagingPeriod {
		return currentBlock, claimNoProgress(), true
	}
	if !s.submissionEnabled {
		// Reader mode does not send transactions. Wait until another party
		// sends acceptClaim and we observe ClaimAccepted.
		return currentBlock, claimNoProgress(), true
	}
	return currentBlock, claimNoProgress(), false
}

func (s *Service) handlePreAcceptClaimStatus(
	ctx context.Context,
	app *model.Application,
	currEpoch *model.Epoch,
	claim iconsensus.IConsensusClaim,
	currentBlock uint64,
) (claimStepResult, bool) {
	switch claim.Status {
	case claimStatusAccepted: // Another party accepted first; update our DB.
		if s.defaultBlock.Provisional() {
			if err := s.verifyClaimOutputsMatch(ctx, app, currEpoch, claim, "observeStagedClaims"); err != nil {
				return claimRetryLater(err), true
			}
			if err := s.refreshStagedClaim(ctx, app, currEpoch, claim, currentBlock); err != nil {
				return claimRetryLater(err), true
			}
		}
		err := s.updateEpochAcceptedFromClaimStatus(ctx, app, currEpoch, claim, "observeStagedClaims", currentBlock)
		if err != nil {
			return claimRetryLater(err), true
		}
		s.Logger.Info("Claim accepted (front-run; observed via getClaim)",
			"app", app.IApplicationAddress,
			"outputs_merkle_root", hashToHex(currEpoch.TxBufferDataBlock),
			"last_block", currEpoch.LastBlock,
		)
		return claimWorkCompleted(1), true
	case claimStatusUnstaged:
		if s.defaultBlock.Provisional() {
			return claimRetryLater(fmt.Errorf("%w: epoch %d staging is absent at provisional block %d",
				txsender.ErrInconclusive, currEpoch.Index, currentBlock)), true
		}
		// A finalized view at or above the stored staging block contradicts
		// the persisted history. Under an execution/root stop, FAILED cannot
		// replace the terminal status; persist the integrity finding instead.
		reason := fmt.Sprintf(
			"getClaim returned UNSTAGED for epoch %d (%d) recorded as CLAIM_STAGED at block %d; "+
				"current block %d. Check the RPC endpoint and the registered chain's history; "+
				"rollback is unsupported.",
			currEpoch.Index, currEpoch.VirtualIndex, *currEpoch.StagedAtBlock, currentBlock)
		if app.Status.IsExecutionTerminal() || app.Status == model.ApplicationStatus_InvalidOutputsRoot {
			reason += " This integrity finding is terminal and stops claim work and foreclosure drain. " +
				"Rebuild and re-ingest into a fresh database after correcting the cause; re-enabling cannot clear CORRUPTED."
			return claimRetryLater(appstatus.SetCorrupted(ctx, s.Logger, s.repository, app, reason)), true
		}
		reason += " Restore a coherent endpoint for the registered chain before re-enabling the application. " +
			"If the persisted history no longer matches that chain, rebuild and re-ingest into a fresh database."
		if ferr := appstatus.SetFailed(ctx, s.Logger, s.repository, app, reason); ferr != nil {
			return claimRetryLater(fmt.Errorf("marking app FAILED on UNSTAGED pre-accept getClaim: %w", ferr)), true
		}
		return claimNoProgress(), true
	case claimStatusStaged:
		// Defense-in-depth invariant check. The chain says our claim is still
		// STAGED, so its outputs root must match our local epoch. If it does
		// not match, this node and the chain disagree about the claim data.
		if vErr := s.verifyClaimOutputsMatch(ctx, app, currEpoch, claim, "observeStagedClaims"); vErr != nil {
			return claimRetryLater(vErr), true
		}
		if s.defaultBlock.Provisional() {
			if err := s.refreshStagedClaim(ctx, app, currEpoch, claim, currentBlock); err != nil {
				return claimRetryLater(err), true
			}
		}
		return claimNoProgress(), false
	default:
		// getClaim returned a ClaimStatus this node does not model (the enum is
		// 0/1/2). This is not a transient hiccup: the value came from a typed
		// view call, so the IConsensus contract may be newer than this node.
		// SetFailed records a recoverable failure only while the application is
		// nonterminal; it preserves ET/IOR. The publisher independently refuses
		// this epoch with ErrUnsupported in either case.
		if ferr := appstatus.SetFailedf(ctx, s.Logger, s.repository, app,
			"getClaim returned unmodeled ClaimStatus %d for epoch %d (%d) — this node models "+
				"only 0/1/2. The IConsensus contract may be newer than this node supports; "+
				"upgrade the node or verify the contract before re-enabling.",
			claim.Status, currEpoch.Index, currEpoch.VirtualIndex); ferr != nil {
			return claimRetryLater(fmt.Errorf(
				"marking app FAILED on unmodeled ClaimStatus %d: %w", claim.Status, ferr)), true
		}
		return claimNoProgress(), true
	}
}

func (s *Service) terminalizeForeclosedStagedClaim(
	ctx context.Context,
	app *model.Application,
	currEpoch *model.Epoch,
	observedBlock uint64,
) claimStepResult {
	if ferr := s.forecloseClaim(ctx, app, currEpoch, observedBlock, "observeStagedClaims"); ferr != nil {
		return claimRetryLater(ferr)
	}
	return claimWorkCompleted(1)
}
