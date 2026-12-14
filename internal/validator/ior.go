// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package validator

import (
	"context"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

func (s *Service) reportWithheldSettlement(app *model.Application, epoch *model.Epoch, observation ...any) {
	cause := epoch.InvalidOutputsRootCause()
	if cause == "" {
		return
	}
	length, _ := epoch.DeclaredOutputsRootLength()
	message := "This node withholds local settlement for an invalid outputs root. " +
		"The application or this node can be wrong. Check this node first."
	const laterAcceptance = " A later accepted claim can finalize these inputs and make their refunds unavailable, " +
		"even if this epoch has no staged claim."
	switch app.ConsensusType {
	case model.Consensus_Authority:
		message += " This node withholds its Authority claim and accept for this epoch." + laterAcceptance
	case model.Consensus_Quorum:
		message += " This node withholds its Quorum vote and accept for this epoch." + laterAcceptance
	case model.Consensus_PRT:
		message += " The next PRT tournament requires acceptance of this epoch by another party."
	}
	if !app.IsForeclosed() && epoch.Status != model.EpochStatus_ClaimAccepted && epoch.Status != model.EpochStatus_ClaimForeclosed {
		message += " Ask the guardian to review foreclosure."
	}

	attrs := make([]any, 0, 24+len(observation))
	attrs = append(attrs, "condition", "ior_settlement_withheld", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "consensus", app.ConsensusType, "cause", cause, "declared_length", length,
		"declared_outputs_root", epoch.TxBufferDataBlock, "calculated_outputs_root", epoch.CalculatedOutputsRoot,
		"epoch_status", epoch.Status, "application_status", app.Status, "foreclose_block", app.ForecloseBlock)
	s.Logger.Error(message, append(attrs, observation...)...)
}

// Recover stored conditions once per application in this service instance.
// Failed reads remain retryable without blocking eligible computation.
func (s *Service) recoverWithheldSettlements(ctx context.Context, app *model.Application) {
	if s.recoveredIOR[app.ID] {
		return
	}
	epochs, _, err := s.repository.ListEpochs(ctx, app.IApplicationAddress.Hex(),
		repository.EpochFilter{InvalidOutputsRoot: true}, repository.Pagination{}, false)
	if err != nil {
		if ctx.Err() == nil {
			s.Logger.Warn("Unable to inspect stored invalid outputs roots",
				"application", app.Name, "address", app.IApplicationAddress, "error", err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	for _, epoch := range epochs {
		if ctx.Err() != nil {
			return
		}
		observation := []any{"observation_source", "stored", "join_state", "not_checked",
			"commitment", epoch.Commitment, "root_tournament", epoch.TournamentAddress}
		if epoch.Status == model.EpochStatus_ClaimStaged && epoch.StagedAtBlock != nil {
			observation = append(observation, "staged_at_block", *epoch.StagedAtBlock, "staging_period", app.ClaimStagingPeriod)
		}
		s.reportWithheldSettlement(app, epoch, observation...)
	}
	if ctx.Err() != nil {
		return
	}
	if s.recoveredIOR == nil {
		s.recoveredIOR = make(map[int64]bool)
	}
	s.recoveredIOR[app.ID] = true
}
