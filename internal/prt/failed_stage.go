// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
)

type failedStageComparison uint8

const (
	failedStageNoLocalResult failedStageComparison = iota + 1
	failedStageDifferent
	failedStageEqualUnverified
	failedStageEqualVerified
	failedStageEqualIOR
)

// The completion gate remains closed while the machine is failed. The
// consensus view can still establish the guardian's deadline and its end.
func (s *Service) observeFailedStage(ctx context.Context, app *model.Application, epochs []*model.Epoch,
	consensus DaveConsensusAdapter, facts txsender.BlockRef,
) error {
	var withheld []*model.Epoch
	for _, epoch := range epochs {
		if epoch == nil || epoch.ApplicationID != app.ID || epoch.LastBlock > facts.Number || epoch.TournamentAddress == nil {
			continue
		}
		if pendingTournamentResult(epoch) || epoch.Status == model.EpochStatus_Closed ||
			epoch.Status == model.EpochStatus_InputsProcessed {
			withheld = append(withheld, epoch)
		}
	}
	if len(withheld) == 0 {
		return nil
	}
	view, err := readDaveConsensusSnapshot(withLiveBlock(ctx, facts.Number, facts.Hash), consensus, facts.Number)
	if err != nil {
		return err
	}
	if err := s.validateObservationBlock(ctx, facts); err != nil {
		return err
	}
	var reportErr error
	for _, epoch := range withheld {
		if err := s.reportFailedStage(ctx, app, epoch, consensus, view, facts); err != nil {
			reportErr = errors.Join(reportErr, fmt.Errorf("reporting withheld epoch %d: %w", epoch.Index, err))
			if errors.Is(err, txsender.ErrFinality) {
				break
			}
		}
	}
	return reportErr
}

func (s *Service) reportFailedStage(ctx context.Context, app *model.Application, epoch *model.Epoch,
	consensus DaveConsensusAdapter, view daveConsensusSnapshot, facts txsender.BlockRef,
) error {
	key := stagedResultKey{app.ID, epoch.Index}
	notice := s.stagedResults[key]
	if notice.finalized || notice.closedAt != (txsender.BlockRef{}) && !s.defaultBlock.Provisional() {
		return nil
	}
	if notice.closedAt != (txsender.BlockRef{}) {
		err := s.validateObservationBlock(ctx, notice.closedAt)
		if err == nil {
			return nil
		}
		if !errors.Is(err, txsender.ErrStale) {
			return err
		}
		delete(s.stagedResults, key)
		notice = stagedResultNotice{}
	}

	sealed := view.sealed
	if sealed.EpochNumber > epoch.Index && sealed.InputIndexLowerBound >= epoch.InputIndexUpperBound {
		if notice.comparison != 0 {
			s.reportFailedStageEnd(app, key, notice, facts, stageEndAccepted, "consensus_snapshot",
				"current_sealed_epoch_index", sealed.EpochNumber)
		} else if epoch.HasInvalidOutputsRoot() {
			s.logStageEnd(app, epoch.Index, "ior_inputs_finalized", stageEndAccepted, slog.LevelError,
				"current_sealed_epoch_index", sealed.EpochNumber, "observation_source", "consensus_snapshot",
				"observation_block", facts.Number, "observation_hash", facts.Hash)
			s.rememberStageClosure(key, facts)
		}
		return nil
	}
	if sealed.EpochNumber != epoch.Index || !sealed.IsTournamentResultStaged {
		return nil
	}
	if err := matchSealedEpochIdentity(epoch, sealed); err != nil {
		return fmt.Errorf("%w: %w", txsender.ErrInconclusive, err)
	}
	if !view.stage.IsFinished || view.stage.IsTournamentFailed {
		return fmt.Errorf("%w: staged result for epoch %d has no finished root winner", txsender.ErrInconclusive, epoch.Index)
	}

	comparison := compareFailedStage(epoch, sealed)
	var foreclosureErr error
	if app.IsForeclosed() {
		// The stored marker prompts a checked read. It cannot establish
		// foreclosure at this block by itself.
		var foreclosed bool
		foreclosed, foreclosureErr = consensus.IsApplicationForeclosed(ctx, app.IApplicationAddress, facts)
		if err := errors.Join(s.validateObservationBlock(ctx, facts), ctx.Err()); err != nil {
			return errors.Join(foreclosureErr, err)
		}
		if foreclosureErr == nil && foreclosed {
			if notice.comparison != 0 {
				s.reportFailedStageEnd(app, key, notice, facts, stageEndForeclosed, "application_state")
			} else {
				if comparison == failedStageEqualIOR {
					s.logIORForeclosure(app, epoch, facts.Number, "observation_source", "application_state", "observation_hash", facts.Hash)
				}
				s.rememberStageClosure(key, facts)
			}
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if comparison == failedStageEqualIOR {
		observedEpoch := *epoch
		observedEpoch.StagedAtBlock = &sealed.StagingBlockNumber
		s.logStagedIOR(app, &observedEpoch, view, facts, app.IsForeclosed())
	} else {
		s.logFailedStage(ctx, app, key, notice, comparison, view, facts, app.IsForeclosed())
	}
	return foreclosureErr
}

func compareFailedStage(epoch *model.Epoch, sealed CurrentSealedEpoch) failedStageComparison {
	switch {
	case epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil:
		return failedStageNoLocalResult
	case *epoch.MachineHash != sealed.StagedPostEpochMachineStateHash ||
		*epoch.TxBufferDataBlock != sealed.StagedPostEpochOutputsMerkleRoot:
		return failedStageDifferent
	case epoch.HasMatchingOutputsRoot():
		return failedStageEqualVerified
	case epoch.HasInvalidOutputsRoot():
		return failedStageEqualIOR
	default:
		return failedStageEqualUnverified
	}
}

func (s *Service) logFailedStage(ctx context.Context, app *model.Application, key stagedResultKey, notice stagedResultNotice,
	comparison failedStageComparison, view daveConsensusSnapshot, facts txsender.BlockRef, foreclosureUnconfirmed bool,
) {
	sealed := view.sealed
	identity := stagedResultIdentity{sealed.Tournament, sealed.StagingBlockNumber}
	if notice.identity != identity {
		notice = stagedResultNotice{identity: identity}
	}
	agrees := view.accept.DoAllSentriesAgreeWithStagedTournamentResult
	clock := s.stageAcceptanceFields(app, &notice, view, facts, foreclosureUnconfirmed)
	if s.stagedResults == nil {
		s.stagedResults = make(map[stagedResultKey]stagedResultNotice)
	}
	if notice.comparison == comparison && notice.sentriesAgree == agrees && !warningDue(notice.reportedAt) {
		s.stagedResults[key] = notice
		return
	}

	relation, detail := "equal", ""
	switch comparison {
	case failedStageNoLocalResult:
		relation = "no_local_result"
		detail = "This node has no local result for this epoch and did not check the staged result. " +
			"The staged result can be correct. Read the reason for FAILED before the guardian decides."
	case failedStageDifferent:
		relation = "different"
		detail = "The staged result is different from the local result of this node. Check this node first. " +
			"If the local result is correct, the guardian must foreclose before acceptance."
	case failedStageEqualUnverified:
		detail = "The staged result is equal to the stored result of this node. " +
			"This node did not verify the outputs root. Check the result before the guardian decides."
	case failedStageEqualVerified:
		detail = "The staged result is equal to the local result of this node. Foreclose only if the application is wrong."
	}
	attrs := []any{"condition", "prt_failed_result_staged", stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, key.epochIndex, "root_tournament", sealed.Tournament, "local_result", relation,
		"staged_machine_hash", sealed.StagedPostEpochMachineStateHash, "staged_outputs_root", sealed.StagedPostEpochOutputsMerkleRoot}
	attrs = append(attrs, clock...)
	if comparison == failedStageEqualUnverified {
		attrs = append(attrs, "outputs_root_verdict", "unknown")
	}
	s.Logger.Log(ctx, comparison.level(), "A PRT result is staged for an application in FAILED. "+detail, attrs...)
	notice.comparison, notice.sentriesAgree, notice.reportedAt = comparison, agrees, time.Now()
	s.stagedResults[key] = notice
}

func (comparison failedStageComparison) level() slog.Level {
	if comparison == failedStageEqualVerified {
		return slog.LevelWarn
	}
	return slog.LevelError
}

func (s *Service) reportFailedStageEnd(app *model.Application, key stagedResultKey, notice stagedResultNotice,
	facts txsender.BlockRef, outcome stageEnd, source string, evidence ...any,
) {
	attrs := []any{"outcome", outcome, "observation_source", source, "observation_block", facts.Number, "observation_hash", facts.Hash}
	s.logStageEnd(app, key.epochIndex, "prt_failed_stage_finished", outcome, notice.comparison.level(), append(attrs, evidence...)...)
	s.rememberStageClosure(key, facts)
}
