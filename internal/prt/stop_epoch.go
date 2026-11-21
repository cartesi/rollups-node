// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
)

const (
	localFinalStateField              = "local_final_state"
	observationBlockField             = "observation_block"
	guardianForecloseBeforeAcceptance = " The guardian must foreclose before acceptance."
	stopNoticeConditionField          = "condition"
	stopRootTournamentField           = "root_tournament"
	observationHashField              = "observation_hash"
	observationPolicyField            = "observation_policy"
)

func (s *Service) reportStopWinner(
	app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, observed txsender.BlockRef,
) {
	winner := snapshot.stage.WinnerCommitment
	key := protectionNoticeKey{root: snapshot.sealed.Tournament, kind: protectionStopWinner, commitment: winner}
	report := app.Enabled && epoch.MachineStopped && !epoch.Settles() && !app.IsForeclosed() && snapshot.stage.IsFinished &&
		!snapshot.stage.IsTournamentFailed && !snapshot.sealed.IsTournamentResultStaged && winner != (common.Hash{})
	for old := range s.protectionNotices[app.ID] {
		if old.kind == protectionStopWinner && (!report || old != key) {
			delete(s.protectionNotices[app.ID], old)
		}
	}
	if !report || !s.protectionNoticeDue(app.ID, key, protectionNoticeIdentity{epoch: epoch.Index}) {
		return
	}

	s.Logger.Error("The true terminal state won the root tournament. It cannot be accepted. The guardian must foreclose.",
		stopNoticeConditionField, "stop_epoch_won", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, key.root,
		"winner_commitment", winner,
		"winner_machine_hash", snapshot.stage.WinnerPostEpochMachineStateHash, "join_window_closed", true,
		"settlement_clock", "none", observationPolicyField, s.defaultBlock,
		observationBlockField, observed.Number, observationHashField, observed.Hash)
}

// An observed terminal epoch allows the observer to discard its root's
// notices. Keys can remain until shutdown if the app is removed or the
// observer stops comparing it. A temporary loss of evidence keeps the keys.
func (s *Service) reportDifferentRootJoins(
	ctx context.Context, app *model.Application, epochs []*model.Epoch, observed txsender.BlockRef,
) error {
	nonTerminal := model.NonTerminalEpochStatuses()
	var errs []error
	for _, epoch := range epochs {
		if epoch.TournamentAddress == nil || epoch.LastBlock > observed.Number {
			continue
		}
		address := *epoch.TournamentAddress
		if !slices.Contains(nonTerminal, epoch.Status) {
			key := rivalRoot{app.ID, address}
			delete(s.reportedRivalJoins, key)
			delete(s.warnedRivalWithoutJoin, key)
			continue
		}
		if epoch.Status != model.EpochStatus_ClaimComputed || epoch.MachineHash == nil ||
			epoch.Commitment == nil || epoch.CalculatedOutputsRoot == nil {
			continue
		}
		if err := s.reportRootJoinDifferences(ctx, app, epoch, address, observed); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reportRootJoinDifferences(
	ctx context.Context, app *model.Application, epoch *model.Epoch, address common.Address, observed txsender.BlockRef,
) error {
	root, err := s.repository.GetTournament(ctx, app.IApplicationAddress.Hex(), address.Hex())
	if err != nil {
		return fmt.Errorf("read root %s for joined results: %w", address, err)
	}
	if !s.rootObservationCovers(root, observed.Number) || root.ApplicationID != app.ID || root.EpochIndex != epoch.Index ||
		root.Address != address || !isRootTournament(root) || root.Snapshot.AsOfBlock < epoch.LastBlock {
		return nil
	}
	switch root.Snapshot.Standing {
	case model.TournamentStandingMatchesActive, model.TournamentStandingAwaitingClosure,
		model.TournamentStandingRootWinner, model.TournamentStandingRootFailed:
	case model.TournamentStandingInnerWinner, model.TournamentStandingInnerEliminableNoWinner,
		model.TournamentStandingInnerEliminableWinnerExpired:
		return nil
	default:
		return nil
	}
	commitments, _, err := s.repository.ListCommitments(ctx, app.Name, repository.CommitmentFilter{
		EpochIndex: &epoch.Index, TournamentAddress: new(address.Hex()),
	}, repository.Pagination{}, false)
	if err != nil {
		return fmt.Errorf("read joined results for root %s: %w", address, err)
	}
	// The published interval contains all joins through its snapshot.
	// Another sender can satisfy the local commitment by joining it first.
	var rival *model.Commitment
	ownJoined := false
	for _, commitment := range commitments {
		if commitment.BlockNumber > root.Snapshot.AsOfBlock {
			continue
		}
		if commitment.Commitment == *epoch.Commitment {
			ownJoined = true
		}
		if commitment.FinalStateHash != *epoch.MachineHash {
			s.reportDifferentJoin(app, epoch, root, commitment, observed)
			if rival == nil {
				rival = commitment
			}
		}
	}
	if rival != nil && !ownJoined {
		s.warnRivalWithoutJoin(app, epoch, root, rival)
	}
	return nil
}

type rivalRoot struct {
	applicationID int64
	address       common.Address
}

func (s *Service) reportDifferentJoin(
	app *model.Application, epoch *model.Epoch, root *model.Tournament, commitment *model.Commitment, observed txsender.BlockRef,
) {
	key := rivalRoot{app.ID, root.Address}
	reported := s.reportedRivalJoins[key]
	if _, seen := reported[commitment.Commitment]; seen {
		return
	}
	if reported == nil {
		reported = make(map[common.Hash]struct{})
		if s.reportedRivalJoins == nil {
			s.reportedRivalJoins = make(map[rivalRoot]map[common.Hash]struct{})
		}
		s.reportedRivalJoins[key] = reported
	}
	reported[commitment.Commitment] = struct{}{}

	s.Logger.Info("A PRT commitment with a different final state joined the root tournament",
		stopNoticeConditionField, "prt_different_final_state_joined", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, root.Address,
		"commitment", commitment.Commitment, localFinalStateField, epoch.MachineHash,
		"joined_final_state", commitment.FinalStateHash, "join_block", commitment.BlockNumber, "join_tx", commitment.TxHash,
		"join_log_index", commitment.LogIndex, observationPolicyField, s.defaultBlock,
		observationBlockField, observed.Number, observationHashField, observed.Hash)
}

func (s *Service) reportDifferentStoppedResult(
	app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, observed txsender.BlockRef,
) {
	if !epoch.MachineStopped || epoch.TournamentAddress == nil || *epoch.TournamentAddress != snapshot.sealed.Tournament {
		return
	}
	attrs := []any{stopNoticeConditionField, "stop_epoch_result_differs", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, snapshot.sealed.Tournament,
		"winner_commitment", snapshot.stage.WinnerCommitment, localFinalStateField, epoch.MachineHash,
		"winner_final_state", snapshot.stage.WinnerPostEpochMachineStateHash, observationBlockField, observed.Number,
		observationHashField, observed.Hash, observationPolicyField, s.defaultBlock, "join_window_closed", snapshot.stage.IsFinished}
	if snapshot.sealed.IsTournamentResultStaged {
		block := snapshot.sealed.StagingBlockNumber
		key := protectionNoticeKey{root: snapshot.sealed.Tournament, kind: protectionDifferentStopStage}
		identity := protectionNoticeIdentity{epoch: epoch.Index, close: block, cause: snapshot.stage.WinnerCommitment.Hex(),
			available: snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult}
		if previous, ok := s.protectionNotices[app.ID][key]; ok && previous.identity == identity {
			return
		}
		if !s.protectionNoticeDue(app.ID, key, identity) {
			return
		}
		from := new(big.Int).Add(new(big.Int).SetUint64(block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
		attrs = append(attrs, "staged_at_block", block, "staged_outputs_root", snapshot.sealed.StagedPostEpochOutputsMerkleRoot,
			"acceptance_from_contract_block", from.String(), "sentries_agree", snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult)
		if snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult || snapshot.accept.IsClaimStagingPeriodOver {
			attrs = append(attrs, "acceptance_observed_eligible_block", observed.Number)
		}
	}
	if app.MachineStop != nil {
		attrs = append(attrs, "stop_kind", app.MachineStop.Kind)
		if app.MachineStop.InputIndex != nil {
			attrs = append(attrs, "stop_input_index", *app.MachineStop.InputIndex)
		}
	}
	message := "A different PRT result was observed. The true terminal state cannot be accepted."
	if !app.IsForeclosed() {
		message += guardianForecloseBeforeAcceptance
	}
	s.Logger.Error(message, attrs...)
}

type currentDaveObservation struct {
	snapshot *daveConsensusSnapshot
	block    txsender.BlockRef
}

func (s *Service) reportDifferentStoppedWinner(
	ctx context.Context, app *model.Application, epoch *model.Epoch, root *model.Tournament,
	consensus DaveConsensusAdapter, head uint64, current *currentDaveObservation,
) {
	if !epoch.MachineStopped {
		return
	}
	// A covered winner is sufficient for divergence. If a successor seal is
	// already indexed, report the acceptance only after its independent check.
	if epoch.ClaimTransactionHash != nil {
		event, err := s.readEpochAcceptance(ctx, app, epoch, consensus, head)
		if err == nil && s.reportAcceptedDifferentStoppedResult(app, epoch, event) {
			return
		}
	}
	if current != nil && current.snapshot != nil {
		snapshot := *current.snapshot
		if snapshot.sealed.EpochNumber == epoch.Index && snapshot.sealed.Tournament == root.Address &&
			snapshot.stage.WinnerPostEpochMachineStateHash == *root.Snapshot.FinalStateHash {
			s.reportDifferentStoppedResult(app, epoch, snapshot, current.block)
			return
		}
	}
	message := "A different PRT root winner was observed. The true terminal state cannot be accepted."
	if !app.IsForeclosed() {
		message += guardianForecloseBeforeAcceptance
	}
	closeBlock, clockErr := prtprotection.ClosingBlock(root.StartInstant, root.Allowance)
	s.Logger.Error(message, stopNoticeConditionField, "stop_epoch_result_differs", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, root.Address,
		localFinalStateField, epoch.MachineHash, "winner_final_state", root.Snapshot.FinalStateHash,
		"winner_commitment", root.Snapshot.WinnerCommitment, "root_finished_block", root.Snapshot.FinishedAtBlock,
		"root_observed_block", root.Snapshot.AsOfBlock, observationPolicyField, s.defaultBlock,
		"join_close_block", closeBlock, "join_clock_error", clockErr, "settlement_clock", "stage_not_checked")
}

// Continue to read chain evidence after a different winner stops local work.
func (s *Service) observeDivergedStopResult(ctx context.Context, app *model.Application, epochs []*model.Epoch,
	consensus DaveConsensusAdapter, facts txsender.BlockRef,
) error {
	var errs []error
	var stageCandidate *model.Epoch
	for _, epoch := range epochs {
		if !epoch.MachineStopped || !pendingTournamentResult(epoch) || epoch.MachineHash == nil ||
			epoch.TxBufferDataBlock == nil || epoch.TournamentAddress == nil || epoch.LastBlock > facts.Number {
			continue
		}
		if epoch.ClaimTransactionHash == nil {
			if stageCandidate == nil && !app.IsForeclosed() {
				stageCandidate = epoch
			}
			continue
		}
		key := protectionNoticeKey{root: *epoch.TournamentAddress, kind: protectionDifferentStopAccept,
			commitment: *epoch.ClaimTransactionHash}
		if _, reported := s.protectionNotices[app.ID][key]; reported && !s.defaultBlock.Provisional() {
			continue
		}
		event, err := s.readEpochAcceptance(ctx, app, epoch, consensus, facts.Number)
		if err != nil {
			errs = append(errs, err)
		} else {
			s.reportAcceptedDifferentStoppedResult(app, epoch, event)
		}
	}
	if stageCandidate != nil {
		snapshot, err := readDaveConsensusSnapshot(withLiveBlock(ctx, facts.Number, facts.Hash), consensus, facts.Number)
		switch {
		case err != nil:
			errs = append(errs, err)
		case snapshot.sealed.EpochNumber == stageCandidate.Index &&
			snapshot.sealed.Tournament == *stageCandidate.TournamentAddress &&
			snapshot.sealed.InputIndexLowerBound == stageCandidate.InputIndexLowerBound &&
			snapshot.sealed.InputIndexUpperBound == stageCandidate.InputIndexUpperBound &&
			snapshot.sealed.IsTournamentResultStaged && matchConsensusSnapshotToEpoch(stageCandidate, snapshot) != nil:
			if err = s.validateObservationBlock(ctx, facts); err != nil {
				errs = append(errs, err)
			} else {
				s.reportDifferentStoppedResult(app, stageCandidate, snapshot, facts)
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reportAcceptedDifferentStoppedResult(app *model.Application, epoch *model.Epoch,
	event *idaveconsensus.IDaveConsensusEpochSealed,
) bool {
	if !epoch.MachineStopped || event == nil || epoch.TournamentAddress == nil ||
		epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil ||
		(*epoch.MachineHash == event.InitialMachineStateHash && *epoch.TxBufferDataBlock == event.OutputsMerkleRoot) {
		return false
	}
	key := protectionNoticeKey{root: *epoch.TournamentAddress, kind: protectionDifferentStopAccept, commitment: event.Raw.TxHash}
	identity := protectionNoticeIdentity{epoch: epoch.Index, close: event.Raw.BlockNumber, cause: event.Raw.BlockHash.Hex()}
	if prior, ok := s.protectionNotices[app.ID][key]; ok && prior.identity == identity {
		return true
	}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return true
	}
	attrs := []any{stopNoticeConditionField, "stop_epoch_false_result_accepted", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, epoch.TournamentAddress,
		localFinalStateField, epoch.MachineHash, "accepted_final_state", common.Hash(event.InitialMachineStateHash),
		"local_declared_outputs_root", epoch.TxBufferDataBlock, "accepted_outputs_root", common.Hash(event.OutputsMerkleRoot),
		"acceptance_block", event.Raw.BlockNumber, "acceptance_block_hash", event.Raw.BlockHash,
		"acceptance_tx", event.Raw.TxHash, observationPolicyField, s.defaultBlock}
	if app.MachineStop != nil {
		attrs = append(attrs, "stop_kind", app.MachineStop.Kind)
		if app.MachineStop.InputIndex != nil {
			attrs = append(attrs, "stop_input_index", *app.MachineStop.InputIndex)
		}
	}
	s.Logger.Error("A different result was accepted. The covered inputs are finalized and their refunds are unavailable.", attrs...)
	return true
}
