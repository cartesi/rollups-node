// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

type daveConsensusSnapshot struct {
	sealed     CurrentSealedEpoch
	stage      CanStageTournamentResult
	accept     CanAcceptStagedTournamentResult
	stageEvent *repository.EpochEvent
}

func readDaveConsensusSnapshot(
	ctx context.Context,
	consensus DaveConsensusAdapter,
	mostRecentBlock uint64,
) (daveConsensusSnapshot, error) {
	callOpts := pinnedCallOpts(ctx, mostRecentBlock)
	sealed, err := consensus.GetCurrentSealedEpoch(callOpts)
	if err != nil {
		return daveConsensusSnapshot{}, fmt.Errorf("reading current sealed epoch: %w", err)
	}
	stage, err := consensus.CanStageTournamentResult(callOpts)
	if err != nil {
		return daveConsensusSnapshot{}, fmt.Errorf("reading tournament stage readiness: %w", err)
	}
	accept, err := consensus.CanAcceptStagedTournamentResult(callOpts)
	if err != nil {
		return daveConsensusSnapshot{}, fmt.Errorf("reading tournament accept readiness: %w", err)
	}
	snapshot := daveConsensusSnapshot{sealed: sealed, stage: stage, accept: accept}
	if err := validateDaveConsensusSnapshot(snapshot, mostRecentBlock); err != nil {
		return daveConsensusSnapshot{}, err
	}
	return snapshot, nil
}

func validateDaveConsensusSnapshot(snapshot daveConsensusSnapshot, mostRecentBlock uint64) error {
	sealed := snapshot.sealed
	stage := snapshot.stage
	accept := snapshot.accept
	if sealed.EpochNumber != stage.EpochNumber || sealed.EpochNumber != accept.EpochNumber {
		return fmt.Errorf("%w: inconsistent DaveConsensus epoch numbers: sealed=%d stage=%d accept=%d",
			txsender.ErrInconclusive, sealed.EpochNumber, stage.EpochNumber, accept.EpochNumber)
	}
	if sealed.IsTournamentResultStaged != stage.IsTournamentResultStaged ||
		sealed.IsTournamentResultStaged != accept.IsTournamentResultStaged {
		return fmt.Errorf("%w: inconsistent DaveConsensus staged flags: sealed=%t stage=%t accept=%t",
			txsender.ErrInconclusive, sealed.IsTournamentResultStaged,
			stage.IsTournamentResultStaged,
			accept.IsTournamentResultStaged)
	}
	if sealed.InputIndexLowerBound > sealed.InputIndexUpperBound {
		return fmt.Errorf("sealed epoch %d has input lower bound %d above upper bound %d",
			sealed.EpochNumber, sealed.InputIndexLowerBound, sealed.InputIndexUpperBound)
	}
	if sealed.Tournament == (common.Address{}) {
		return fmt.Errorf("sealed epoch %d has zero tournament address", sealed.EpochNumber)
	}

	if sealed.IsTournamentResultStaged {
		if sealed.StagingBlockNumber == 0 || sealed.StagingBlockNumber > mostRecentBlock {
			return fmt.Errorf("sealed epoch %d has invalid staging block %d at observed block %d",
				sealed.EpochNumber, sealed.StagingBlockNumber, mostRecentBlock)
		}
		if sealed.StagedPostEpochMachineStateHash != accept.StagedPostEpochMachineStateHash {
			return fmt.Errorf("%w: staged machine state differs between sealed and accept views", txsender.ErrInconclusive)
		}
		if sealed.StagedPostEpochOutputsMerkleRoot != accept.StagedPostEpochOutputsMerkleRoot {
			return fmt.Errorf("%w: staged outputs root differs between sealed and accept views", txsender.ErrInconclusive)
		}
		if stage.WinnerPostEpochMachineStateHash != sealed.StagedPostEpochMachineStateHash {
			return fmt.Errorf("%w: staged machine state differs from the tournament winner", txsender.ErrInconclusive)
		}
	}
	return nil
}

func pendingTournamentResult(epoch *model.Epoch) bool {
	return epoch != nil && (epoch.Status == model.EpochStatus_ClaimComputed || epoch.Status == model.EpochStatus_ClaimSubmitted ||
		epoch.Status == model.EpochStatus_ClaimWon || epoch.Status == model.EpochStatus_ClaimStaged)
}

func (s *Service) observeCurrentStage(
	ctx context.Context, app *model.Application, epochs []*model.Epoch, consensus DaveConsensusAdapter,
	at txsender.BlockRef, admission *repository.DeploymentAssessment,
) error {
	for _, epoch := range epochs {
		if epoch.CalculatedOutputsRoot != nil && epoch.AcceptedAtBlock == nil && epoch.LastBlock <= at.Number {
			view, err := readDaveConsensusSnapshot(withLiveBlock(ctx, at.Number, at.Hash), consensus, at.Number)
			if err != nil {
				return err
			}
			if err := s.validateObservationBlock(ctx, at); err != nil {
				return err
			}
			current, err := s.repository.GetEpoch(ctx, app.IApplicationAddress.Hex(), view.sealed.EpochNumber)
			if err != nil || current == nil || current.CalculatedOutputsRoot == nil {
				return err
			}
			if current.HasInvalidOutputsRoot() && app.IsForeclosed() && view.sealed.IsTournamentResultStaged {
				foreclosed, err := consensus.IsApplicationForeclosed(ctx, app.IApplicationAddress, at)
				if err != nil {
					return err
				}
				if !foreclosed {
					return nil
				}
			}
			var compareErr error
			if view.sealed.IsTournamentResultStaged && matchesCurrentSeal(current, view.sealed) {
				view.stageEvent, compareErr = s.compareCurrentStage(ctx, app, current, consensus, view, at, admission)
				if errors.Is(compareErr, repository.ErrEpochEvidenceConflict) {
					return errors.Join(compareErr,
						s.setAssessedApplicationCorrupted(ctx, app, admission,
							"epoch %d stage evidence conflicts: %v", current.Index, compareErr))
				}
				if errors.Is(compareErr, txsender.ErrFinality) || ctx.Err() != nil {
					return errors.Join(compareErr, ctx.Err())
				}
				if invalidObservation(compareErr) {
					// A receipt failure does not invalidate the protected stage
					// view. Recheck its head before reporting without a locator.
					if err := s.validateObservationBlock(ctx, at); err != nil {
						return errors.Join(compareErr, err)
					}
				}
			}
			return errors.Join(compareErr, s.recordTournamentResult(ctx, app, current, view, at))
		}
	}
	return nil
}

func matchesCurrentSeal(epoch *model.Epoch, sealed CurrentSealedEpoch) bool {
	return epoch.TournamentAddress != nil && *epoch.TournamentAddress == sealed.Tournament &&
		epoch.Index == sealed.EpochNumber && epoch.InputIndexLowerBound == sealed.InputIndexLowerBound &&
		epoch.InputIndexUpperBound == sealed.InputIndexUpperBound
}

// Use the protected Dave seal to report the stage and acceptance clock.
func (s *Service) recordTournamentResult(
	ctx context.Context, app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, at txsender.BlockRef,
) error {
	sealed := snapshot.sealed
	if !matchesCurrentSeal(epoch, sealed) {
		admission := s.deployments.capture(deploymentIdentity(app)).snapshot.Admission
		return s.setAssessedApplicationCorrupted(ctx, app, admission,
			"epoch %d has inconsistent Dave root identity or input bounds", epoch.Index)
	}
	if snapshot.stage.IsTournamentFailed {
		return nil
	}
	if err := matchConsensusSnapshotToEpoch(epoch, snapshot); err != nil {
		s.reportDifferentStoppedResult(app, epoch, snapshot, at)
		s.reportLostEpochStage(app, epoch, snapshot, at)
		return nil
	}
	s.reportStopWinner(app, epoch, snapshot, at)
	s.reportSettlementWait(app, epoch, snapshot, at)
	if !sealed.IsTournamentResultStaged {
		s.reportUnstagedIORWinner(app, epoch, snapshot, at)
		return nil
	}
	delete(s.iorWinners, app.ID)
	staged := *epoch
	staged.StagedAtBlock = &sealed.StagingBlockNumber
	if app.IsForeclosed() {
		key := stagedResultKey{app.ID, epoch.Index}
		notice := s.stagedResults[key]
		if staged.HasInvalidOutputsRoot() && notice.closedAt == (txsender.BlockRef{}) && !notice.finalized {
			s.logIORForeclosure(app, &staged, at.Number, "staged_at_block", sealed.StagingBlockNumber,
				"foreclose_block", app.ForecloseBlock, "foreclose_transaction", app.ForecloseTransaction)
			s.rememberStageClosure(key, at)
		}
		return nil
	}
	s.reportStagedIOR(app, &staged, snapshot, at)
	return nil
}

func matchSealedEpochIdentity(epoch *model.Epoch, sealed CurrentSealedEpoch) error {
	if epoch.InputIndexLowerBound != sealed.InputIndexLowerBound ||
		epoch.InputIndexUpperBound != sealed.InputIndexUpperBound {
		return fmt.Errorf(
			"epoch %d has input bounds inconsistent with DaveConsensus: local=[%d,%d] on-chain=[%d,%d]",
			epoch.Index,
			epoch.InputIndexLowerBound,
			epoch.InputIndexUpperBound,
			sealed.InputIndexLowerBound,
			sealed.InputIndexUpperBound)
	}
	if *epoch.TournamentAddress != sealed.Tournament {
		return fmt.Errorf(
			"epoch %d has inconsistent root tournament between off-chain (%s) and on-chain (%s)",
			epoch.Index, epoch.TournamentAddress, sealed.Tournament)
	}
	return nil
}

func matchConsensusSnapshotToEpoch(epoch *model.Epoch, snapshot daveConsensusSnapshot) error {
	if err := matchSealedEpochIdentity(epoch, snapshot.sealed); err != nil {
		return err
	}
	if snapshot.stage.IsTournamentFailed {
		return nil
	}
	if !snapshot.stage.IsFinished {
		return nil
	}
	if *epoch.MachineHash != snapshot.stage.WinnerPostEpochMachineStateHash {
		err := fmt.Errorf("epoch %d has inconsistent machine hash between off-chain (%s) and on-chain (%s)",
			epoch.Index, epoch.MachineHash, snapshot.stage.WinnerPostEpochMachineStateHash)
		if matchesCurrentSeal(epoch, snapshot.sealed) {
			return &differentRootWinner{err: err}
		}
		return err
	}
	if snapshot.sealed.IsTournamentResultStaged {
		if *epoch.MachineHash != snapshot.sealed.StagedPostEpochMachineStateHash {
			return fmt.Errorf(
				"epoch %d has inconsistent staged machine hash between off-chain (%s) and on-chain (%s)",
				epoch.Index, epoch.MachineHash, snapshot.sealed.StagedPostEpochMachineStateHash)
		}
		if *epoch.TxBufferDataBlock != snapshot.sealed.StagedPostEpochOutputsMerkleRoot {
			return fmt.Errorf(
				"epoch %d has inconsistent staged outputs root between off-chain (%s) and on-chain (%s)",
				epoch.Index, epoch.TxBufferDataBlock, snapshot.sealed.StagedPostEpochOutputsMerkleRoot)
		}
	}
	return nil
}

// differentRootWinner preserves the ordinary error and identifies only the
// verified current seal for the optional signer-idle decision.
type differentRootWinner struct{ err error }

func (e *differentRootWinner) Error() string { return e.err.Error() }
func (e *differentRootWinner) Unwrap() error { return e.err }
