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
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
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
			delete(s.rivalJoinWarnings, key)
			for notice := range s.protectionNotices[app.ID] {
				if notice.root == address && notice.kind == protectionEqualResultRivalJoin {
					delete(s.protectionNotices[app.ID], notice)
				}
			}
			continue
		}
		if !pendingTournamentResult(epoch) || epoch.MachineHash == nil ||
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
			continue
		}
		if commitment.FinalStateHash == *epoch.MachineHash {
			s.reportEqualResultRivalJoin(app, epoch, root, commitment, observed)
		} else {
			s.reportDifferentJoin(app, epoch, root, commitment, observed)
			if rival == nil {
				rival = commitment
			}
		}
	}
	if ownJoined {
		return nil
	}
	return s.warnRivalWithoutJoin(ctx, app, epoch, root, rival, observed)
}

func (s *Service) reportEqualResultRivalJoin(
	app *model.Application, epoch *model.Epoch, root *model.Tournament, commitment *model.Commitment, observed txsender.BlockRef,
) {
	key := protectionNoticeKey{root: root.Address, kind: protectionEqualResultRivalJoin, commitment: commitment.Commitment}
	identity := protectionNoticeIdentity{epoch: epoch.Index, cause: fmt.Sprintf("%s/%d", commitment.TxHash, commitment.LogIndex)}
	if previous, ok := s.protectionNotices[app.ID][key]; ok && previous.identity == identity {
		return
	}
	s.protectionNoticeDue(app.ID, key, identity)
	s.Logger.Info("A different PRT commitment joined with the local final state",
		stopNoticeConditionField, "prt_equal_final_state_rival_joined", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, root.Address,
		"local_commitment", epoch.Commitment, "commitment", commitment.Commitment,
		"final_state_hash", commitment.FinalStateHash, "join_block", commitment.BlockNumber, "join_tx", commitment.TxHash,
		"join_log_index", commitment.LogIndex, "observation_block", observed.Number, "observation_hash", observed.Hash)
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
	key := protectionNoticeKey{root: snapshot.sealed.Tournament, kind: protectionDifferentStopStage}
	identity := protectionNoticeIdentity{epoch: epoch.Index, cause: snapshot.stage.WinnerCommitment.Hex(),
		available: snapshot.sealed.IsTournamentResultStaged,
		closed:    snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult}
	if snapshot.sealed.IsTournamentResultStaged {
		identity.close = snapshot.sealed.StagingBlockNumber
	}
	if previous, ok := s.protectionNotices[app.ID][key]; ok && previous.identity == identity && app.IsForeclosed() {
		return
	}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	if snapshot.sealed.IsTournamentResultStaged {
		block := snapshot.sealed.StagingBlockNumber
		from := new(big.Int).Add(new(big.Int).SetUint64(block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
		attrs = append(attrs, "staged_at_block", block, "staged_outputs_root", snapshot.sealed.StagedPostEpochOutputsMerkleRoot,
			"acceptance_from_contract_block", from.String(), "sentries_agree", snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult)
		if snapshot.stageEvent != nil {
			attrs = append(attrs, "staged_transaction_hash", snapshot.stageEvent.TransactionHash)
		}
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

func (s *Service) reportAcceptedDifferentStoppedResult(app *model.Application, epoch *model.Epoch, head uint64, raw *types.Log) {
	if !epoch.MachineStopped || epoch.TournamentAddress == nil || epoch.AcceptedAtBlock == nil ||
		*epoch.AcceptedAtBlock > head || epoch.AcceptedTransactionHash == nil || epoch.MachineHash == nil ||
		epoch.TxBufferDataBlock == nil || epoch.ChainMachineHash == nil || epoch.ChainOutputsRoot == nil ||
		(*epoch.MachineHash == *epoch.ChainMachineHash && *epoch.TxBufferDataBlock == *epoch.ChainOutputsRoot) {
		return
	}
	key := protectionNoticeKey{root: *epoch.TournamentAddress, kind: protectionDifferentStopAccept,
		commitment: *epoch.AcceptedTransactionHash}
	identity := protectionNoticeIdentity{epoch: epoch.Index, close: *epoch.AcceptedAtBlock}
	if prior, ok := s.protectionNotices[app.ID][key]; ok && prior.identity == identity {
		return
	}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	attrs := []any{stopNoticeConditionField, "stop_epoch_false_result_accepted", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, epoch.TournamentAddress,
		localFinalStateField, epoch.MachineHash, "accepted_final_state", epoch.ChainMachineHash,
		"local_declared_outputs_root", epoch.TxBufferDataBlock, "accepted_outputs_root", epoch.ChainOutputsRoot,
		"acceptance_block", *epoch.AcceptedAtBlock, "acceptance_tx", epoch.AcceptedTransactionHash,
		observationPolicyField, s.defaultBlock}
	if raw != nil {
		attrs = append(attrs, "acceptance_block_hash", raw.BlockHash)
	}
	if app.MachineStop != nil {
		attrs = append(attrs, "stop_kind", app.MachineStop.Kind)
		if app.MachineStop.InputIndex != nil {
			attrs = append(attrs, "stop_input_index", *app.MachineStop.InputIndex)
		}
	}
	s.Logger.Error("A different result was accepted. The covered inputs are finalized and their refunds are unavailable.", attrs...)
}
