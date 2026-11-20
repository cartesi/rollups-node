// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const iorApplicationField = "application"

type iorStageKey struct {
	applicationID int64
	epochIndex    uint64
}

type iorStageIdentity struct {
	tournament common.Address
	block      uint64
}

type iorStageNotice struct {
	identity   iorStageIdentity
	reportedAt time.Time
	finalized  bool
}

// The observer owns this emission marker. It is reconstructed after restart.
func (s *Service) reportStagedIOR(
	app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, observed txsender.BlockRef,
) {
	if app.IsForeclosed() || !epoch.HasInvalidOutputsRoot() || epoch.StagedAtBlock == nil || epoch.TournamentAddress == nil {
		return
	}
	key := iorStageKey{app.ID, epoch.Index}
	identity := iorStageIdentity{*epoch.TournamentAddress, *epoch.StagedAtBlock}
	previous := s.iorStages[key]
	if previous.finalized || previous.identity == identity && !warningDue(previous.reportedAt) {
		return
	}
	length, _ := epoch.DeclaredOutputsRootLength()
	deadline := new(big.Int).Add(new(big.Int).SetUint64(identity.block), new(big.Int).SetUint64(app.ClaimStagingPeriod))
	attrs := []any{"condition", "ior_result_staged", iorApplicationField, app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "cause", epoch.InvalidOutputsRootCause(), "declared_length", length,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"root_tournament", identity.tournament, "staged_at_block", identity.block,
		"staging_period", app.ClaimStagingPeriod, "acceptance_from_contract_block", deadline.String(),
		"sentries_agree", snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult,
		"staging_period_over", snapshot.accept.IsClaimStagingPeriodOver, "foreclose_block", app.ForecloseBlock,
		"observation_source", "consensus_snapshot",
		"observation_policy", s.defaultBlock, "observation_block", observed.Number, "observation_hash", observed.Hash}
	if snapshot.accept.DoAllSentriesAgreeWithStagedTournamentResult || snapshot.accept.IsClaimStagingPeriodOver {
		attrs = append(attrs, "acceptance_observed_eligible_block", observed.Number)
	}
	s.Logger.Error("Observed staged result with invalid outputs root", attrs...)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	s.iorStages[key] = iorStageNotice{identity: identity, reportedAt: time.Now()}
}

func (s *Service) reportAcceptedIOR(app *model.Application, epoch *model.Epoch, event *types.Log) {
	s.reportEarlierFinalizedIOR(app, epoch.Index, event)
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	delete(s.iorStages, key)
	if winner, ok := s.iorWinners[app.ID]; ok && winner.epochIndex == epoch.Index {
		delete(s.iorWinners, app.ID)
	}
	if !epoch.HasInvalidOutputsRoot() {
		return
	}
	message := "Accepted invalid outputs-root result."
	if !previous.finalized {
		message += " Its inputs are finalized and their refunds are unavailable."
	}
	s.Logger.Error(message,
		"condition", "ior_result_accepted",
		iorApplicationField, app.Name, "address", app.IApplicationAddress, "epoch_index", epoch.Index,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"foreclose_block", app.ForecloseBlock, "observation_source", "epoch_sealed_event", "observation_policy", s.defaultBlock,
		"event_block", event.BlockNumber, "event_block_hash", event.BlockHash, "event_transaction", event.TxHash)
}

func (s *Service) reportEarlierFinalizedIOR(app *model.Application, acceptedEpoch uint64, event *types.Log) {
	for key, notice := range s.iorStages {
		if key.applicationID != app.ID || key.epochIndex >= acceptedEpoch {
			continue
		}
		delete(s.iorStages, key)
		if !notice.finalized {
			s.reportIORInputsFinalized(app, key.epochIndex, acceptedEpoch, event)
		}
	}
}

func (s *Service) reportDivergentAcceptanceIOR(app *model.Application, epoch *model.Epoch, event *types.Log) {
	s.reportEarlierFinalizedIOR(app, epoch.Index, event)
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	if previous.finalized || epoch.Status != model.EpochStatus_ClaimStaged || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.reportIORInputsFinalized(app, epoch.Index, epoch.Index, event)
	if s.iorStages == nil {
		s.iorStages = make(map[iorStageKey]iorStageNotice)
	}
	previous.finalized = true
	s.iorStages[key] = previous
}

func (s *Service) reportIORInputsFinalized(app *model.Application, epochIndex, acceptedEpoch uint64, event *types.Log) {
	s.Logger.Error("An accepted epoch finalized the inputs of this withheld epoch. Their refunds are unavailable.",
		"condition", "ior_inputs_finalized", iorApplicationField, app.Name, "address", app.IApplicationAddress,
		"epoch_index", epochIndex, "accepted_epoch_index", acceptedEpoch,
		"event_block", event.BlockNumber, "event_block_hash", event.BlockHash, "event_transaction", event.TxHash,
		"observation_policy", s.defaultBlock)
}

func (s *Service) reportForeclosedIOR(app *model.Application, epoch *model.Epoch, observedBlock uint64) {
	key := iorStageKey{app.ID, epoch.Index}
	previous := s.iorStages[key]
	delete(s.iorStages, key)
	if previous.finalized || epoch.Status != model.EpochStatus_ClaimStaged || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.Logger.Error("Foreclosure ended the staging window for the withheld result. Refunds remain available for unfinalized inputs.",
		"condition", "ior_result_foreclosed", iorApplicationField, app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "foreclose_block", app.ForecloseBlock, "foreclose_transaction", app.ForecloseTransaction,
		"observation_policy", s.defaultBlock, "observation_block", observedBlock)
}

// Only the existing observer of the current sealed epoch owns this marker.
type iorWinnerIdentity struct {
	epochIndex uint64
	tournament common.Address
	winner     common.Hash
}

// Call only after the normal result/proof and consensus compatibility checks.
func (s *Service) reportUnstagedIORWinner(
	app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, observed txsender.BlockRef,
) {
	if !app.Enabled || app.IsForeclosed() || !epoch.HasInvalidOutputsRoot() || !snapshot.stage.IsFinished ||
		snapshot.stage.IsTournamentFailed || snapshot.sealed.IsTournamentResultStaged ||
		snapshot.stage.WinnerCommitment == (common.Hash{}) {
		delete(s.iorWinners, app.ID)
		return
	}
	identity := iorWinnerIdentity{epoch.Index, snapshot.sealed.Tournament, snapshot.stage.WinnerCommitment}
	if previous, ok := s.iorWinners[app.ID]; ok && previous == identity {
		return
	}
	s.Logger.Error("Current epoch has a compatible winner with invalid outputs root; local settlement is withheld. "+
		"If no other actor settles, the next sealed epoch cannot start. Ask the guardian to review foreclosure.",
		"condition", "ior_winner_settlement_withheld", iorApplicationField, app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "root_tournament", snapshot.sealed.Tournament,
		"winner_commitment", snapshot.stage.WinnerCommitment,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"foreclose_block", app.ForecloseBlock, "observation_source", "consensus_snapshot",
		"observation_policy", s.defaultBlock, "observation_block", observed.Number, "observation_hash", observed.Hash)
	if s.iorWinners == nil {
		s.iorWinners = make(map[int64]iorWinnerIdentity)
	}
	s.iorWinners[app.ID] = identity
}
