// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
)

const iorStageWarningInterval = 30 * time.Second

type iorStageKey struct {
	applicationID int64
	epochIndex    uint64
}

type iorStageNotice struct {
	block      uint64
	reportedAt time.Time
	finalized  bool
}

// Only the epoch observer owns this marker. Restart reconstructs it from
// the persisted stage and the accepted event stream.
func (s *Service) reportStagedIOR(
	app *model.Application, epoch *model.Epoch, stagedAt uint64, source string, observedBlock uint64,
) {
	if app.IsForeclosed() || !epoch.HasInvalidOutputsRoot() {
		return
	}
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	if previous.finalized || previous.block == stagedAt && time.Since(previous.reportedAt) < iorStageWarningInterval {
		return
	}
	length, _ := epoch.DeclaredOutputsRootLength()
	deadline := new(big.Int).Add(new(big.Int).SetUint64(stagedAt), new(big.Int).SetUint64(app.ClaimStagingPeriod))
	s.Logger.Error("Observed staged result with invalid outputs root", "condition", "ior_result_staged",
		"application", app.Name, "address", app.IApplicationAddress, "epoch_index", epoch.Index,
		"cause", epoch.InvalidOutputsRootCause(), "declared_length", length,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"staged_at_block", stagedAt, "staging_period", app.ClaimStagingPeriod,
		"acceptance_from_contract_block", deadline.String(), "foreclose_block", app.ForecloseBlock,
		"observation_source", source, "observation_policy", s.defaultBlock, "observation_block", observedBlock)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	s.iorStages[key] = iorStageNotice{block: stagedAt, reportedAt: time.Now()}
}

func (s *Service) reportStoredStageIOR(ctx context.Context, work claimWork, observedBlock uint64) {
	if work.epoch.StagedAtBlock == nil {
		return
	}
	if !s.defaultBlock.Provisional() {
		s.reportStagedIOR(work.app, work.epoch, *work.epoch.StagedAtBlock, "stored", observedBlock)
		return
	}

	// A retained stage may have been orphaned. Confirm the live clock before
	// advertising a guardian deadline, including while running as a reader.
	if work.ior == nil || work.ior.readErr != nil {
		return
	}
	claim := work.ior.claim
	if claim.Status != claimStatusStaged || work.epoch.TxBufferDataBlock == nil ||
		claim.StagedOutputsMerkleRoot != *work.epoch.TxBufferDataBlock ||
		claim.StagingBlockNumber == nil || !claim.StagingBlockNumber.IsUint64() {
		return
	}
	stagedAt := claim.StagingBlockNumber.Uint64()
	if stagedAt > observedBlock || s.validateIORPointReference(ctx, work) != nil {
		return
	}
	s.reportStagedIOR(work.app, work.epoch, stagedAt, "claim_status", observedBlock)
}

func (s *Service) reportAcceptedIOR(
	app *model.Application, epoch *model.Epoch, source string, observedBlock uint64, observation ...any,
) {
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	delete(s.iorStages, key)
	if !epoch.HasInvalidOutputsRoot() {
		return
	}
	message := "Accepted invalid outputs-root result."
	if !previous.finalized {
		message += " Its inputs are finalized and their refunds are unavailable."
	}
	attrs := make([]any, 0, 18+len(observation))
	attrs = append(attrs, "condition", "ior_result_accepted", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "declared_outputs_root", epoch.TxBufferDataBlock,
		"calculated_outputs_root", epoch.CalculatedOutputsRoot, "observation_source", source,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
	s.Logger.Error(message, append(attrs, observation...)...)
}

func (s *Service) observeCoveringAcceptance(
	work claimWork, covering *iconsensus.IConsensusClaimAccepted, observedBlock uint64,
) {
	if work.ior == nil {
		return
	}
	if covering != nil {
		if work.ior.readErr != nil || work.ior.claim.Status != claimStatusAccepted {
			s.reportCoveredIOR(work.app, work.epoch, covering, observedBlock)
		}
	} else if s.defaultBlock.Provisional() {
		// A complete provisional replay can lose the previous acceptance.
		key := iorStageKey{work.app.ID, work.epoch.Index}
		if s.iorStages[key].finalized {
			delete(s.iorStages, key)
		}
	}
}

// A claim that covers these inputs ends the alert independently of whether
// this epoch's own claim was accepted. Its local claim status is unchanged.
func (s *Service) reportCoveredIOR(
	app *model.Application, epoch *model.Epoch, event *iconsensus.IConsensusClaimAccepted, observedBlock uint64,
) {
	if !epoch.HasInvalidOutputsRoot() {
		return
	}
	key := iorStageKey{app.ID, epoch.Index}
	notice := s.iorStages[key]
	if notice.finalized {
		return
	}
	s.Logger.Error("An accepted claim finalized the inputs of this withheld epoch. Their refunds are unavailable.",
		"condition", "ior_inputs_finalized", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "accepted_last_block", event.LastProcessedBlockNumber,
		"event_block", event.Raw.BlockNumber, "event_transaction", event.Raw.TxHash,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	notice.finalized = true
	s.iorStages[key] = notice
}

func (s *Service) reportForeclosedIOR(app *model.Application, epoch *model.Epoch, observedBlock uint64) {
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	delete(s.iorStages, key)
	if previous.finalized || epoch.Status != model.EpochStatus_ClaimStaged || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.Logger.Error("Foreclosure ended the staging window for the withheld result. Refunds remain available for unfinalized inputs.",
		"condition", "ior_result_foreclosed", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "foreclose_block", app.ForecloseBlock, "foreclose_transaction", app.ForecloseTransaction,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
}
