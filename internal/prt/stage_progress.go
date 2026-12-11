// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func (s *Service) compareCurrentStage(ctx context.Context, app *model.Application, epoch *model.Epoch, consensus DaveConsensusAdapter,
	view daveConsensusSnapshot, at txsender.BlockRef, admission *repository.DeploymentAssessment,
) (*repository.EpochEvent, error) {
	if epoch.StagedAtBlock == nil || epoch.StagedTransactionHash == nil || epoch.AcceptedAtBlock != nil ||
		*epoch.StagedAtBlock != view.sealed.StagingBlockNumber || *epoch.StagedAtBlock > at.Number {
		return nil, nil
	}
	machine, outputs := view.sealed.StagedPostEpochMachineStateHash, view.sealed.StagedPostEpochOutputsMerkleRoot
	alreadyCompared := epoch.ChainMachineHash != nil && epoch.ChainOutputsRoot != nil &&
		*epoch.ChainMachineHash == machine && *epoch.ChainOutputsRoot == outputs
	if alreadyCompared && epoch.Status != model.EpochStatus_ClaimLost {
		return nil, nil
	}

	event := repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
	if err := s.verifyStageReceipt(ctx, app, epoch.Index, event, machine, outputs); err != nil {
		return nil, err
	}
	if err := s.validateObservationBlock(ctx, at); err != nil {
		return nil, err
	}
	if alreadyCompared {
		return &event, nil
	}
	if admission == nil {
		return nil, nil
	}
	stage := &repository.PRTEpochStage{Index: epoch.Index, Event: event, Machine: machine, Outputs: outputs}
	return &event, s.commitObservedPRTVerdict(ctx, app, epoch, consensus, admission, at.Number, nil, false, stage)
}

func (s *Service) verifyStageReceipt(ctx context.Context, app *model.Application, epoch uint64, event repository.EpochEvent,
	machine, outputs common.Hash,
) error {
	receipt, err := s.client.TransactionReceipt(ctx, event.TransactionHash)
	if err != nil {
		return err
	}
	if receipt == nil || receipt.TxHash != event.TransactionHash || receipt.Status != types.ReceiptStatusSuccessful ||
		receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() || receipt.BlockNumber.Uint64() != event.Block {
		return fmt.Errorf("%w: invalid Dave stage receipt for epoch %d", txsender.ErrInconclusive, epoch)
	}
	if err := s.validateCanonicalReceipt(ctx, receipt); err != nil {
		return err
	}
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return err
	}
	eventABI := contract.Events["EpochStaged"]
	data, err := eventABI.Inputs.NonIndexed().Pack(machine, outputs)
	if err != nil {
		return err
	}
	index := common.BigToHash(new(big.Int).SetUint64(epoch))
	var found bool
	for _, log := range receipt.Logs {
		if log == nil || log.Address != app.IConsensusAddress || len(log.Topics) != 2 ||
			log.Topics[0] != eventABI.ID || log.Topics[1] != index {
			continue
		}
		if found || log.Removed || log.BlockNumber != event.Block || log.BlockHash != receipt.BlockHash ||
			log.TxHash != event.TransactionHash || !bytes.Equal(log.Data, data) {
			return fmt.Errorf("%w: Dave stage receipt disagrees with the staged result of epoch %d", txsender.ErrInconclusive, epoch)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: Dave stage receipt has no EpochStaged for epoch %d", txsender.ErrInconclusive, epoch)
	}
	return nil
}

func (s *Service) reportLostEpochStage(app *model.Application, epoch *model.Epoch, view daveConsensusSnapshot, at txsender.BlockRef) {
	if epoch.Status != model.EpochStatus_ClaimLost || epoch.MachineStopped || app.IsForeclosed() || !view.stage.IsFinished ||
		epoch.AcceptedAtBlock != nil && *epoch.AcceptedAtBlock <= at.Number {
		return
	}
	block := view.sealed.StagingBlockNumber
	sentriesAgree := view.accept.DoAllSentriesAgreeWithStagedTournamentResult
	key := protectionNoticeKey{kind: protectionLostEpochStage}
	identity := protectionNoticeIdentity{epoch: epoch.Index, close: block, available: sentriesAgree,
		cause: view.stage.WinnerCommitment.Hex()}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	if !view.sealed.IsTournamentResultStaged {
		s.Logger.Error("The PRT root chose a different result. The guardian must foreclose before acceptance.",
			stopNoticeConditionField, "prt_lost_epoch_waiting_for_stage", stageApplicationField, app.Name,
			stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, disputeTournamentField, epoch.TournamentAddress,
			"winner_commitment", view.stage.WinnerCommitment, "winner_final_state", view.stage.WinnerPostEpochMachineStateHash,
			"acceptance_clock_available", false, observationBlockField, at.Number, observationHashField, at.Hash,
			observationPolicyField, s.defaultBlock)
		return
	}
	earliest := new(big.Int).Add(new(big.Int).SetUint64(block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
	attrs := []any{stopNoticeConditionField, "prt_lost_epoch_staged", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epoch.Index, disputeTournamentField, epoch.TournamentAddress, "staged_at_block", block,
		"staged_machine_hash", view.sealed.StagedPostEpochMachineStateHash,
		"staged_outputs_root", view.sealed.StagedPostEpochOutputsMerkleRoot,
		"acceptance_from_contract_block", earliest.String(), "sentries_agree", sentriesAgree,
		observationBlockField, at.Number, observationHashField, at.Hash, observationPolicyField, s.defaultBlock}
	if view.stageEvent != nil {
		attrs = append(attrs, "staged_transaction_hash", view.stageEvent.TransactionHash)
	}
	if sentriesAgree || view.accept.IsClaimStagingPeriodOver {
		attrs = append(attrs, "acceptance_observed_eligible_block", at.Number)
	}
	s.Logger.Error("A different PRT result was staged. The guardian must foreclose before acceptance.", attrs...)
}

func (s *Service) reportSettlementWait(app *model.Application, epoch *model.Epoch, view daveConsensusSnapshot, at txsender.BlockRef) {
	if !view.stage.IsFinished || app.IsForeclosed() || epoch.MachineStopped ||
		epoch.HasInvalidOutputsRoot() || epoch.AcceptedAtBlock != nil || epoch.Status == model.EpochStatus_ClaimLost {
		return
	}
	condition := "prt_winner_waiting_for_stage"
	message := "Dave chose the local final state. Waiting for a stage."
	if view.sealed.IsTournamentResultStaged {
		condition = "prt_stage_waiting_for_accept"
		message = "Dave staged the local result. Waiting for acceptance."
	}
	key := protectionNoticeKey{kind: protectionSettlementWait}
	identity := protectionNoticeIdentity{epoch: epoch.Index, cause: condition, close: view.sealed.StagingBlockNumber}
	previous, seen := s.protectionNotices[app.ID][key]
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	attrs := []any{stopNoticeConditionField, condition, stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epoch.Index,
		disputeTournamentField, view.sealed.Tournament, "winner_commitment", view.stage.WinnerCommitment,
		"winner_final_state", view.stage.WinnerPostEpochMachineStateHash,
		observationBlockField, at.Number, observationHashField, at.Hash, observationPolicyField, s.defaultBlock}
	if view.sealed.IsTournamentResultStaged {
		block := view.sealed.StagingBlockNumber
		earliest := new(big.Int).Add(new(big.Int).SetUint64(block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
		attrs = append(attrs, "staged_at_block", block, "acceptance_from_contract_block", earliest.String(),
			"staging_period_over", view.accept.IsClaimStagingPeriodOver,
			"sentries_agree", view.accept.DoAllSentriesAgreeWithStagedTournamentResult)
	}
	if seen && previous.identity == identity {
		s.Logger.Warn(message, attrs...)
	} else {
		s.Logger.Info(message, attrs...)
	}
}
