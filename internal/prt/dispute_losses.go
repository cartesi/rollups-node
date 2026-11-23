// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

const disputeTournamentField = "tournament"

func (s *Service) reportObservedDisputeLosses(ctx context.Context, app *model.Application, facts txsender.BlockRef) error {
	losses, err := s.repository.ListPRTDisputeLosses(ctx, app.ID, facts.Number)
	if err != nil {
		return err
	}
	live := make(map[protectionNoticeKey]struct{}, len(losses))
	for _, loss := range losses {
		key := protectionNoticeKey{root: loss.Tournament, kind: protectionCommitmentLoss, commitment: loss.Match}
		live[key] = struct{}{}
		s.reportDisputeLoss(app, facts, key, loss)
	}
	for key := range s.protectionNotices[app.ID] {
		if _, ok := live[key]; !ok && key.kind == protectionCommitmentLoss {
			delete(s.protectionNotices[app.ID], key)
		}
	}
	return nil
}

func (s *Service) reportDisputeLoss(app *model.Application, facts txsender.BlockRef, key protectionNoticeKey,
	loss repository.PRTDisputeLoss,
) {
	rootDecided := isTerminalTournamentStanding(loss.RootStanding)
	foreclosed := app.IsForeclosed() && app.ForecloseBlock <= facts.Number
	historical := loss.Accepted || foreclosed
	identity := protectionNoticeIdentity{
		epoch: loss.Epoch, close: loss.Block, cause: fmt.Sprintf("%s/%d", loss.Transaction, loss.LogIndex),
		available: loss.EqualRootCompetes, closed: historical,
	}
	previous, seen := s.protectionNotices[app.ID][key]
	sameLoss := seen && previous.identity.epoch == identity.epoch && previous.identity.close == identity.close &&
		previous.identity.cause == identity.cause
	if sameLoss && previous.identity.closed == historical && (rootDecided || historical) {
		return
	}
	if !s.protectionNoticeDue(app.ID, key, identity) {
		return
	}
	cause := "elimination"
	if loss.Reason == model.MatchDeletionReason_TIMEOUT {
		cause = "timeout"
	}
	attrs := []any{stopNoticeConditionField, "prt_commitment_lost", stageApplicationField, app.Name,
		stageAddressField, app.IApplicationAddress, stageEpochIndexField, loss.Epoch,
		stopRootTournamentField, loss.Root, disputeTournamentField, loss.Tournament, "tournament_level", loss.Level, "match", loss.Match,
		"commitment", loss.Commitment, "cause", cause, "deletion_reason", loss.Reason, "loss_block", loss.Block,
		"loss_transaction_hash", loss.Transaction, "loss_log_index", loss.LogIndex,
		"equal_final_state_still_competes", loss.EqualRootCompetes, "root_standing", loss.RootStanding, "accepted", loss.Accepted,
		"historical", historical, "foreclosed", foreclosed,
		observationBlockField, facts.Number, observationHashField, facts.Hash, observationPolicyField, s.defaultBlock}
	if earliest, err := prtprotection.ClosingBlock(loss.RootStart, loss.RootAllowance); err == nil {
		attrs = append(attrs, "earliest_acceptance_bound", earliest)
	}
	message := "The defended PRT commitment left its tournament."
	if historical {
		s.Logger.Info(message, attrs...)
		return
	}
	if !loss.EqualRootCompetes {
		switch loss.RootStanding { //nolint:exhaustive // The query selects root tournaments.
		case model.TournamentStandingRootFailed:
			message += " The root finished without a winner."
		case model.TournamentStandingRootWinner:
			message += " The root chose a different result." + guardianForecloseBeforeAcceptance
		default:
			message += " A different result can win." + guardianForecloseBeforeAcceptance
		}
	}
	s.Logger.Error(message, attrs...)
}
