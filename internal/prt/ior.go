// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func (s *Service) reportStagedIOR(
	app *model.Application, epoch *model.Epoch, snapshot daveConsensusSnapshot, observed txsender.BlockRef,
) {
	if !app.IsForeclosed() {
		s.logStagedIOR(app, epoch, snapshot, observed, false)
	}
}

// The observer owns this emission marker. It is reconstructed after restart.
func (s *Service) logStagedIOR(app *model.Application, epoch *model.Epoch,
	snapshot daveConsensusSnapshot, observed txsender.BlockRef, foreclosureUnconfirmed bool,
) {
	if !epoch.HasInvalidOutputsRoot() || epoch.StagedAtBlock == nil || epoch.TournamentAddress == nil {
		return
	}
	key := stagedResultKey{app.ID, epoch.Index}
	identity := stagedResultIdentity{*epoch.TournamentAddress, *epoch.StagedAtBlock}
	previous := s.stagedResults[key]
	if previous.finalized || previous.closedAt != (txsender.BlockRef{}) && !s.defaultBlock.Provisional() {
		return
	}
	if previous.identity != identity || previous.closedAt != (txsender.BlockRef{}) {
		previous = stagedResultNotice{identity: identity}
	}
	if previous.comparison != 0 {
		previous.comparison = 0
		previous.reportedAt = time.Time{}
	}
	clock := s.stageAcceptanceFields(app, &previous, snapshot, observed, foreclosureUnconfirmed)
	if s.stagedResults == nil {
		s.stagedResults = make(map[stagedResultKey]stagedResultNotice)
	}
	if !warningDue(previous.reportedAt) {
		s.stagedResults[key] = previous
		return
	}
	length, _ := epoch.DeclaredOutputsRootLength()
	attrs := []any{"condition", "ior_result_staged", stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epoch.Index, "cause", epoch.InvalidOutputsRootCause(), "declared_length", length,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"root_tournament", identity.tournament}
	attrs = append(attrs, clock...)
	if app.Status == model.ApplicationStatus_Failed {
		attrs = append(attrs, "local_result", "equal", "staged_machine_hash", snapshot.sealed.StagedPostEpochMachineStateHash,
			"staged_outputs_root", snapshot.sealed.StagedPostEpochOutputsMerkleRoot)
	}
	s.Logger.Error("Observed staged result with invalid outputs root", attrs...)
	previous.reportedAt = time.Now()
	s.stagedResults[key] = previous
}

func (s *Service) reportAcceptedIOR(app *model.Application, epoch *model.Epoch, event *types.Log) {
	s.reportEarlierFinalizedIOR(app, epoch.Index, event)
	key := stagedResultKey{app.ID, epoch.Index}
	previous := s.stagedResults[key]
	delete(s.stagedResults, key)
	if winner, ok := s.iorWinners[app.ID]; ok && winner.epochIndex == epoch.Index {
		delete(s.iorWinners, app.ID)
	}
	if !epoch.HasInvalidOutputsRoot() {
		return
	}
	message := "Accepted invalid outputs-root result."
	if !previous.finalized && previous.closedAt == (txsender.BlockRef{}) {
		message += " Its inputs are finalized and their refunds are unavailable."
	}
	s.Logger.Error(message,
		"condition", "ior_result_accepted",
		stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"foreclose_block", app.ForecloseBlock, "observation_source", "epoch_sealed_event", "observation_policy", s.defaultBlock,
		"event_block", event.BlockNumber, "event_block_hash", event.BlockHash, "event_transaction", event.TxHash)
}

func (s *Service) reportEarlierFinalizedIOR(app *model.Application, acceptedEpoch uint64, event *types.Log) {
	for key, notice := range s.stagedResults {
		if key.applicationID != app.ID || key.epochIndex >= acceptedEpoch {
			continue
		}
		delete(s.stagedResults, key)
		if notice.comparison == 0 && !notice.finalized && notice.closedAt == (txsender.BlockRef{}) {
			s.reportIORInputsFinalized(app, key.epochIndex, acceptedEpoch, event)
		}
	}
}

func (s *Service) reportDivergentAcceptanceIOR(app *model.Application, epoch *model.Epoch, event *types.Log) {
	s.reportEarlierFinalizedIOR(app, epoch.Index, event)
	key := stagedResultKey{app.ID, epoch.Index}
	previous := s.stagedResults[key]
	if previous.finalized || previous.closedAt != (txsender.BlockRef{}) ||
		epoch.Status != model.EpochStatus_ClaimStaged || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.reportIORInputsFinalized(app, epoch.Index, epoch.Index, event)
	if s.stagedResults == nil {
		s.stagedResults = make(map[stagedResultKey]stagedResultNotice)
	}
	previous.finalized = true
	s.stagedResults[key] = previous
}

func (s *Service) reportIORInputsFinalized(app *model.Application, epochIndex, acceptedEpoch uint64, event *types.Log) {
	s.logStageEnd(app, epochIndex, "ior_inputs_finalized", stageEndAccepted, slog.LevelError,
		"accepted_epoch_index", acceptedEpoch,
		"event_block", event.BlockNumber, "event_block_hash", event.BlockHash, "event_transaction", event.TxHash)
}

func (s *Service) reportForeclosedIOR(app *model.Application, epoch *model.Epoch, observedBlock uint64) {
	key := stagedResultKey{app.ID, epoch.Index}
	previous := s.stagedResults[key]
	delete(s.stagedResults, key)
	if previous.finalized || previous.closedAt != (txsender.BlockRef{}) ||
		epoch.Status != model.EpochStatus_ClaimStaged || !epoch.HasInvalidOutputsRoot() {
		return
	}
	s.logIORForeclosure(app, epoch, observedBlock, "foreclose_block", app.ForecloseBlock, "foreclose_transaction", app.ForecloseTransaction)
}

func (s *Service) logIORForeclosure(app *model.Application, epoch *model.Epoch, observedBlock uint64, evidence ...any) {
	s.logStageEnd(app, epoch.Index, "ior_result_foreclosed", stageEndForeclosed, slog.LevelError,
		append([]any{"observation_block", observedBlock}, evidence...)...)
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
		"condition", "ior_winner_settlement_withheld", stageApplicationField, app.Name, stageAddressField, app.IApplicationAddress,
		stageEpochIndexField, epoch.Index, "root_tournament", snapshot.sealed.Tournament,
		"winner_commitment", snapshot.stage.WinnerCommitment,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"foreclose_block", app.ForecloseBlock, "observation_source", "consensus_snapshot",
		"observation_policy", s.defaultBlock, "observation_block", observed.Number, "observation_hash", observed.Hash)
	if s.iorWinners == nil {
		s.iorWinners = make(map[int64]iorWinnerIdentity)
	}
	s.iorWinners[app.ID] = identity
}
