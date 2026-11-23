// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/txsender"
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

type rivalJoinWarning struct {
	firstObserved *uint64
	warned        bool
}

// The root observation is complete through observed and contains no local join.
// Record the first such observation even if the rival has not joined yet.
func (s *Service) warnRivalWithoutJoin(
	ctx context.Context, app *Application, epoch *Epoch, root *Tournament, rival *Commitment, observed txsender.BlockRef,
) error {
	if app.IsForeclosed() || root.Snapshot.Standing == TournamentStandingRootFailed ||
		(root.Snapshot.Standing == TournamentStandingRootWinner &&
			root.Snapshot.FinalStateHash != nil && *root.Snapshot.FinalStateHash == *epoch.MachineHash) {
		return nil
	}
	// Under FAILED the node sends no root join (PERM-2), so it warns at the
	// first observation of the rival, as a reader does.
	nodeCanJoin := s.submissionEnabled && app.Status != ApplicationStatus_Failed
	key := rivalRoot{app.ID, root.Address}
	warning := s.rivalJoinWarnings[key]
	if warning.warned || !nodeCanJoin && rival == nil {
		return nil
	}
	if s.rivalJoinWarnings == nil {
		s.rivalJoinWarnings = make(map[rivalRoot]rivalJoinWarning)
	}

	var fields []any
	if nodeCanJoin {
		if warning.firstObserved == nil {
			latest := observed.Number
			if s.defaultBlock != DefaultBlock_Latest {
				header, err := s.client.HeaderByNumber(ctx, nil)
				if err != nil {
					return fmt.Errorf("read latest block for rival join warning: %w", err)
				}
				if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() < observed.Number {
					return fmt.Errorf("latest block cannot anchor rival join warning: %w", txsender.ErrInconclusive)
				}
				latest = header.Number.Uint64()
			}
			warning.firstObserved = new(latest)
			s.rivalJoinWarnings[key] = warning
		}
		deployment := s.deployments.capture(deploymentIdentity(app)).snapshot
		if rival == nil || !deploymentAllowsVerdict(deployment.State) || len(deployment.Evidence.Rows) == 0 {
			return nil
		}
		budget := deployment.Evidence.Rows[RootLevel].ResponseBudget
		first := *warning.firstObserved
		if observed.Number < first || observed.Number-first < budget {
			return nil
		}
		fields = append(fields, "first_observed_latest_block", first, "response_budget", budget)
	}

	var closeBlock any
	if deadline, err := prtprotection.ClosingBlock(root.StartInstant, root.Allowance); err == nil {
		closeBlock = deadline
	}
	warning.warned = true
	s.rivalJoinWarnings[key] = warning
	fields = append(fields, stopNoticeConditionField, "prt_rival_without_node_join", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, epoch.Index, stopRootTournamentField, root.Address,
		"commitment", rival.Commitment, "join_close_block", closeBlock, observationBlockField, observed.Number,
		observationHashField, observed.Hash, observationPolicyField, s.defaultBlock)
	message := "A joined commitment has another final state and the commitment of the node is not joined. " +
		"This warning is not final. A late join can still land. The guardian must foreclose before the accept if the node does not join."
	if app.Status == ApplicationStatus_Failed {
		// A FAILED cause can put the local result in doubt, as a replay contradiction does.
		message = "A joined commitment has a final state that differs from the stored local result, " +
			"and the commitment of the node is not joined. The node sends no root join while the application is FAILED. " +
			"The guardian must foreclose before the accept if the stored local result is the true result."
	}
	s.Logger.Warn(message, fields...)
	return nil
}
