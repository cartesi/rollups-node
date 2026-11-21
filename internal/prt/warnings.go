// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
)

func (s *Service) warnUnsupportedDispute(app *Application, epochIndex uint64, tournament *Tournament) {
	if _, warned := s.disputeWarnings[tournament.Address]; warned {
		return
	}
	s.disputeWarnings[tournament.Address] = struct{}{}
	message := "This node sends no dispute moves for this tournament. The commitment can lose by timeout."
	if isRootTournament(tournament) && !app.IsForeclosed() {
		message += " This node does not defend this root. A different result can win." +
			" If a different result can be accepted, the guardian must foreclose before acceptance."
	}
	s.Logger.Warn(message, stopNoticeConditionField, "prt_match_defense_unavailable",
		"application", app.Name, "epoch_index", epochIndex, "tournament", tournament.Address)
}

func (s *Service) warnZeroStagingPeriod(app *Application) {
	if app.ClaimStagingPeriod != 0 {
		return
	}
	if _, warned := s.zeroStagingWarnings[app.ID]; warned {
		return
	}
	if s.zeroStagingWarnings == nil {
		s.zeroStagingWarnings = make(map[int64]struct{})
	}
	s.zeroStagingWarnings[app.ID] = struct{}{}
	s.Logger.Warn("The claim staging period is zero. A claim can be accepted in its staging block. "+
		"The guardian cannot rely on foreclosure after observing the stage, even if this node gave a wrong result. "+
		"A finalized observation can first report the stage after acceptance.",
		"condition", "zero_claim_staging_period", "application", app.Name, "address", app.IApplicationAddress,
		"consensus", app.ConsensusType, "claim_staging_period", app.ClaimStagingPeriod)
}

func (s *Service) warnRivalWithoutJoin(app *Application, epoch *Epoch, root *Tournament, rival *Commitment) {
	if app.IsForeclosed() || root.Snapshot.Standing == TournamentStandingRootFailed ||
		(root.Snapshot.Standing == TournamentStandingRootWinner &&
			root.Snapshot.FinalStateHash != nil && *root.Snapshot.FinalStateHash == *epoch.MachineHash) {
		return
	}
	key := rivalRoot{app.ID, root.Address}
	if _, warned := s.warnedRivalWithoutJoin[key]; warned {
		return
	}
	if s.warnedRivalWithoutJoin == nil {
		s.warnedRivalWithoutJoin = make(map[rivalRoot]struct{})
	}
	s.warnedRivalWithoutJoin[key] = struct{}{}

	var closeBlock any
	if deadline, err := prtprotection.ClosingBlock(root.StartInstant, root.Allowance); err == nil {
		closeBlock = deadline
	}
	message := "A joined commitment has another final state and the commitment of the node is not joined. " +
		"The guardian must foreclose before the accept if the node does not join."
	if app.Status == ApplicationStatus_Failed {
		// A FAILED cause can put the local result in doubt, as a replay contradiction does.
		message = "A joined commitment has a final state that differs from the stored local result, " +
			"and the commitment of the node is not joined. The node sends no root join while the application is FAILED. " +
			"The guardian must foreclose before the accept if the stored local result is the true result."
	}
	s.Logger.Warn(message,
		stopNoticeConditionField, "prt_rival_without_node_join", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, root.Address,
		"commitment", rival.Commitment, "join_close_block", closeBlock)
}
