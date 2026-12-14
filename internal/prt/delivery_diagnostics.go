// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
)

const (
	publicationWarningInterval = 30 * time.Second
	frozenLiveHeadInterval     = time.Minute
	stalledNonceBlocks         = 6
)

type publicationDiagnostics struct {
	head                                                   txsender.BlockRef
	deadlineAction                                         actionID
	deadline                                               uint64
	expiryReported                                         bool
	headSince                                              time.Time
	nonce, nonceAtBlock                                    uint64
	hadNonce                                               bool
	warnedHead, warnedNonce, warnedJoin, warnedHardFailure time.Time
	lastReply                                              txsender.ReplyClass
	planningWarnings                                       map[any]time.Time
	lastPublishedAction                                    actionID
	lastPublishedNonce                                     uint64
	hadPublication                                         bool
	warnedRepeatedAction                                   time.Time
	warnedPublication                                      time.Time
}

func actionName(kind actionKind) string {
	switch kind {
	case noAction:
		return "cancel obsolete transaction"
	case joinTournament:
		return "join tournament"
	case stageTournament:
		return "stage tournament result"
	case acceptTournament:
		return "accept tournament result"
	case recoverBond:
		return "recover bond"
	case defendDispute:
		return "defend dispute"
	case sentryClaim:
		return "sentry_claim"
	default:
		return fmt.Sprintf("unknown action %d", kind)
	}
}

func warningDue(last time.Time) bool { return time.Since(last) >= publicationWarningInterval }

func (d *publicationDiagnostics) pendingDeadline(action actionID) uint64 {
	if d.deadlineAction == action {
		return d.deadline
	}
	return 0
}

func (s *delivery) recordLiveProgress(report txsender.Report[actionID], selected, held *plannedAction, err error) {
	if report.Block == (txsender.BlockRef{}) {
		return
	}
	d := &s.diagnostics
	block := report.Block
	if d.deadline != 0 && d.hadNonce && (d.deadlineAction.Kind == defendDispute || d.deadlineAction.Kind == joinTournament) {
		var reason string
		switch {
		case report.Nonce > d.nonce:
			reason = "nonce_mined"
		case block.Number >= d.deadline && !d.expiryReported:
			reason = "deadline_passed"
			d.expiryReported = true
		case block.Number < d.deadline:
			d.expiryReported = false
		}
		if reason != "" {
			action := d.deadlineAction
			s.Logger.Info("PRT released priority for a pending timed action", "condition", "prt_pending_priority_released",
				"reason", reason, "address", action.Application, "epoch", action.Epoch, "tournament", action.Target,
				"match", action.Match, "move", action.Move, "nonce", d.nonce, "deadline_block", d.deadline,
				"block", block.Number)
		}
	}
	if report.Current == nil && selected != nil && d.head != (txsender.BlockRef{}) && report.Nonce > d.nonce &&
		(errors.Is(err, txsender.ErrStale) || report.Class == txsender.NonceLow) && warningDue(d.warnedNonce) {
		s.Logger.Warn("PRT publication lost a race while signer nonce advanced; inspect other signer users",
			"address", selected.Key.Application, "action", actionName(selected.Key.Kind), "epoch", selected.Key.Epoch,
			"signer", s.txOptsFactory.From(), "previous_nonce", d.nonce, "nonce", report.Nonce, "error", err)
		d.warnedNonce = time.Now()
	}
	if d.head != block {
		d.head, d.headSince = block, time.Now()
	} else if time.Since(d.headSince) >= frozenLiveHeadInterval && warningDue(d.warnedHead) {
		s.Logger.Warn("PRT latest block has not advanced; publication may miss a deadline", "block", block.Number)
		d.warnedHead = time.Now()
	}
	if d.hadNonce && report.Nonce == d.nonce && d.deadline != 0 && report.Attempted &&
		selected != nil && selected.Deadline > block.Number && selected.Key != d.deadlineAction &&
		report.Current != nil && !report.Current.Neutral && report.Current.Action == selected.Key {
		pendingDeadline := d.deadline
		if held != nil && held.Key == d.deadlineAction && held.Deadline != 0 {
			pendingDeadline = held.Deadline
		}
		s.Logger.Warn("PRT submitted a timed replacement at the pending nonce", "condition", "prt_pending_priority_replaced",
			"address", selected.Key.Application, "epoch", selected.Key.Epoch, "tournament", selected.Key.Target,
			"match", selected.Key.Match, "move", selected.Key.Move, "deadline_block", selected.Deadline,
			"pending_tournament", d.deadlineAction.Target, "pending_match", d.deadlineAction.Match,
			"pending_deadline_block", pendingDeadline,
			"nonce", report.Nonce, "block", block.Number, "transaction", report.Hash, "reply", report.Class)
	}
	if report.Attempted {
		d.lastReply = report.Class
		if report.Current != nil && !report.Current.Neutral &&
			(report.Class == txsender.Accepted || report.Class == txsender.Known || report.Class == txsender.Uncertain) {
			action := report.Current.Action
			if d.hadPublication && report.Nonce > d.lastPublishedNonce && action == d.lastPublishedAction &&
				warningDue(d.warnedRepeatedAction) {
				s.Logger.Warn("PRT action is still required after the signer nonce advanced; inspect execution and other signer users",
					"address", action.Application, "action", actionName(action.Kind), "epoch", action.Epoch,
					"previous_nonce", d.lastPublishedNonce, "nonce", report.Nonce, "block", block.Number)
				d.warnedRepeatedAction = time.Now()
			}
			d.lastPublishedAction, d.lastPublishedNonce, d.hadPublication = action, report.Nonce, true
		}
	}
	if report.Current == nil {
		d.nonce = report.Nonce
		d.hadNonce = false
		d.deadlineAction, d.deadline, d.expiryReported = actionID{}, 0, false
		return
	}
	action := report.Current.Action
	if d.hadNonce && report.Nonce < d.nonce && action == d.deadlineAction && !report.Current.Neutral && !report.Attempted {
		return // A lagging account read leaves the same transaction pending.
	}
	if action != d.deadlineAction || report.Nonce != d.nonce || report.Current.Neutral {
		d.deadlineAction, d.deadline, d.expiryReported = actionID{}, 0, false
	}
	for _, planned := range []*plannedAction{held, selected} {
		if planned != nil && planned.Key == action && planned.Deadline > block.Number {
			d.deadlineAction, d.deadline = action, planned.Deadline
		}
	}
	deadline := d.pendingDeadline(action)
	if !d.hadNonce || d.nonce != report.Nonce || block.Number < d.nonceAtBlock {
		d.nonce, d.nonceAtBlock, d.hadNonce = report.Nonce, block.Number, true
	}
	if block.Number-d.nonceAtBlock >= stalledNonceBlocks && warningDue(d.warnedNonce) {
		s.Logger.Warn("PRT signer nonce is stalled", "nonce", report.Nonce, "address", action.Application,
			"action", actionName(action.Kind), "epoch", action.Epoch, "blocks_held", block.Number-d.nonceAtBlock,
			"tournament", action.Target, "match", action.Match, "move", action.Move, "deadline_block", deadline, "last_reply", d.lastReply)
		d.warnedNonce = time.Now()
	}
	if !report.Current.Neutral && action.Kind == defendDispute && deadline > block.Number &&
		deadline-block.Number <= s.disputeBudget.leafTiming(true).proofBlocks && warningDue(d.warnedJoin) {
		s.Logger.Warn("PRT defense is pending near its deadline", "condition", "prt_defense_pending",
			"address", action.Application, "epoch", action.Epoch, "tournament", action.Target,
			"match", action.Match, "move", action.Move, "nonce", report.Nonce, "deadline_block", deadline, "last_reply", d.lastReply)
		d.warnedJoin = time.Now()
	}
	if !report.Current.Neutral && action.Kind == joinTournament && deadline > block.Number &&
		deadline-block.Number <= joinWarningMargin && warningDue(d.warnedJoin) {
		s.Logger.Warn("PRT join remains pending near its deadline", "address", action.Application,
			"epoch", action.Epoch, "nonce", report.Nonce, "blocks_remaining", deadline-block.Number, "last_reply", d.lastReply)
		d.warnedJoin = time.Now()
	}
}

type consensusRefusal struct {
	key    actionID
	reason error
}

func (e *consensusRefusal) Error() string { return e.reason.Error() }
func (e *consensusRefusal) Unwrap() error { return e.reason }

type planningWarningKey struct {
	action    actionID
	condition string
}

// planningWarningDue limits each planning WARN to one in publicationWarningInterval
// for its key. A key is an actionID or the own comparable key type of one WARN.
func (s *delivery) planningWarningDue(key any) bool {
	if s.diagnostics.planningWarnings == nil {
		s.diagnostics.planningWarnings = make(map[any]time.Time)
	}
	for action, last := range s.diagnostics.planningWarnings {
		if time.Since(last) >= 2*publicationWarningInterval {
			delete(s.diagnostics.planningWarnings, action)
		}
	}
	if !warningDue(s.diagnostics.planningWarnings[key]) {
		return false
	}
	s.diagnostics.planningWarnings[key] = time.Now()
	return true
}

func (s *delivery) warnPlanningPause(app *model.Application, kind actionKind, block txsender.BlockRef, err error) {
	if err == nil || txsender.HardFailure(err) {
		return
	}
	var join *joinRefusal
	if errors.As(err, &join) {
		return // warnJoinPlanningRefusal supplies its tournament and deadline context.
	}
	var refusal *consensusRefusal
	if errors.As(err, &refusal) {
		if !s.planningWarningDue(refusal.key) {
			return
		}
		s.Logger.Warn("PRT cannot publish consensus action with the registered contracts",
			"application", app.Name, "address", app.IApplicationAddress, "epoch", refusal.key.Epoch,
			"action", actionName(kind), "block", block.Number, "reason", refusal.reason)
		return
	}
	if errors.Is(err, txsender.ErrIneligible) || errors.Is(err, errProtocolWait) || txsender.WaitOnly(err) {
		return
	}
	if s.planningWarningDue(actionID{ApplicationID: app.ID, Application: app.IApplicationAddress, Kind: kind}) {
		s.Logger.Warn("PRT application action could not be planned; other applications can continue",
			"application", app.Name, "address", app.IApplicationAddress, "action", actionName(kind),
			"block", block.Number, "error", err)
	}
}

func (s *delivery) warnPublicationRefusal(call plannedAction, report txsender.Report[actionID], err error) {
	action, deadline := call.Key, call.Deadline
	var funds *txsender.LimitError
	// The sender holds an earlier signed transaction for this action at this nonce.
	// This does not show that a pool has it or that it can be included.
	retained := report.Current != nil && !report.Current.Neutral && report.Current.Action == action
	if action.Kind == joinTournament && !report.Canceling && errors.As(err, &funds) && funds.Limit == "signer balance" {
		s.Logger.Error("PRT signer cannot fund tournament join; fund the signer now; join must be included before the closing block",
			"address", action.Application, "epoch", action.Epoch, "tournament", action.Target,
			"join_closes_at_block", deadline, "signer", s.txOptsFactory.From(), "action", actionName(action.Kind),
			"required_wei", funds.Required.String(), "available_wei", funds.Available.String(),
			"missing_wei", new(big.Int).Sub(funds.Required, funds.Available).String(),
			"retained_attempt", retained, "error", err)
		return
	}
	if action.Kind == defendDispute && !report.Canceling && errors.As(err, &funds) && funds.Limit == "signer balance" {
		s.Logger.Error("PRT signer cannot fund a dispute action; fund the signer while the action is eligible",
			"condition", "prt_dispute_insufficient_funds", "address", action.Application, "epoch", action.Epoch,
			"tournament", action.Target, "match", action.Match, "move", action.Move, "exclusive_expiry", deadline,
			"signer", s.txOptsFactory.From(), "required_wei", funds.Required.String(),
			"available_wei", funds.Available.String(), "missing_wei", new(big.Int).Sub(funds.Required, funds.Available).String(),
			"retained_attempt", retained, "error", err)
		return
	}
	if !s.planningWarningDue(action) {
		return
	}
	if action.Kind == defendDispute && !report.Canceling {
		s.Logger.Warn("PRT dispute action could not publish; planning will retry",
			"condition", "prt_dispute_publication_refused", "address", action.Application, "epoch", action.Epoch,
			"tournament", action.Target, "match", action.Match, "move", action.Move, "deadline_block", deadline,
			"nonce", report.Nonce, "block", report.Block.Number, "error", err)
		return
	}
	kind := actionName(action.Kind)
	if report.Canceling {
		kind = "cancel obsolete " + kind
	}
	s.Logger.Warn("PRT transaction could not publish; planning will retry", "address", action.Application,
		"action", kind, "epoch", action.Epoch, "nonce", report.Nonce,
		"block", report.Block.Number, "deadline", deadline, "error", err)
}

func (s *delivery) reportPublicationError(ctx context.Context, err error) {
	if txsender.ShutdownOnly(ctx, err, repository.ErrTournamentIntervalStale, txsender.ErrLimit) {
		return
	}
	if !warningDue(s.diagnostics.warnedPublication) {
		s.Logger.Debug("PRT publication deferred", "error", err)
		return
	}
	s.Logger.Warn("PRT publication deferred", "error", err)
	s.diagnostics.warnedPublication = time.Now()
}

func (s *delivery) reportHardPublicationFailure(ctx context.Context, err error) {
	if warningDue(s.diagnostics.warnedHardFailure) {
		s.Logger.Error("PRT publication stopped by a protected-state contradiction; operator intervention required", "error", err)
		s.diagnostics.warnedHardFailure = time.Now()
		filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT), Enabled: new(true)}
		through, readErr := s.repository.GetApplicationIDBoundary(ctx, filter)
		if readErr != nil {
			s.Logger.Error("PRT global stop deadline discovery unavailable", "clock_available", false, "cause", errors.Join(err, readErr))
			return
		}
		s.reportGlobalProtectionStop(ctx, through, err)
	}
}

// The timeout outcome comes from classifyMatchTimeout at the action block.
const unknownMatchEndingCall = "unknown"

func foreclosedMatchEndingCall(head uint64, tournament *model.Tournament, match *model.Match, child *model.Tournament) string {
	if match.Snapshot.AsOfBlock != head || match.Snapshot.Phase == model.MatchPhaseUninitialized {
		return unknownMatchEndingCall
	}
	if tournament.Kind == model.TournamentKindNonLeaf && match.Snapshot.Phase == model.MatchPhaseSealed {
		if child == nil || child.Snapshot.AsOfBlock != head || child.Snapshot.InnerResult == nil {
			return unknownMatchEndingCall
		}
		result := child.Snapshot.InnerResult
		switch result.Disposition {
		case model.InnerTournamentUnsettled:
			return "wait"
		case model.InnerTournamentEliminable:
			return "eliminateInnerTournament"
		case model.InnerTournamentWinner:
			if result.ParentCommitment != nil && matchSide(match, *result.ParentCommitment) != "" &&
				child.Snapshot.WinnerExpiresAt > head {
				return "winInnerTournament"
			}
		}
		return unknownMatchEndingCall
	}
	switch match.Snapshot.TimeoutOutcome {
	case model.MatchTimeoutEliminateBoth:
		return "eliminateMatchByTimeout"
	case model.MatchTimeoutOneWins, model.MatchTimeoutTwoWins:
		return "winMatchByTimeout"
	case model.MatchTimeoutNone:
		if tournament.Kind == model.TournamentKindLeaf && match.Snapshot.Phase == model.MatchPhaseSealed {
			return "winLeafMatch"
		}
		return "wait"
	}
	return unknownMatchEndingCall
}

func (s *delivery) warnForeclosedDisputeMatch(
	path disputePath, tournament *model.Tournament, match *model.Match, one, two model.CommitmentSnapshot, child *model.Tournament,
) {
	key := actionID{ApplicationID: path.app.ID, Epoch: path.epoch.Index, Target: tournament.Address,
		Match: match.IDHash, Kind: defendDispute, Move: eliminateTimedOutMatch}
	if !s.planningWarningDue(key) {
		return
	}
	endingCall := foreclosedMatchEndingCall(path.head.Number, tournament, match, child)
	s.Logger.Warn("A foreclosed PRT application still has a live match. "+
		"Any address can send the call. A win call needs the two children of the winning commitment, "+
		"and winLeafMatch also needs the step proof. "+
		"The called tournament pays the sender a partial gas refund from its bond balance, up to the cap of the action. "+
		"The refund can be less than the cost, can be zero and can fail without a revert.",
		"condition", "prt_foreclosed_live_match", "application", path.app.IApplicationAddress, "epoch", path.epoch.Index,
		"tournament", tournament.Address, "match", match.IDHash, "phase", match.Snapshot.Phase, "block", path.head.Number,
		"deadline_one", one.ClockDeadline, "allowance_one", one.ClockAllowance, "deadline_two", two.ClockDeadline,
		"allowance_two", two.ClockAllowance, "ending_call", endingCall, "reimbursement", "partial refund from tournament bonds")
}

// A canceled ordinary join can have a verified seal and clock even though
// the remaining reads did not produce a transaction.
type rootJoinRead struct {
	epoch      *uint64
	closeBlock *uint64
}

type rootJoinReadTimeout struct {
	rootJoinRead
	cause error
}

func (e *rootJoinReadTimeout) Error() string { return e.cause.Error() }
func (e *rootJoinReadTimeout) Unwrap() error { return e.cause }

func (s *delivery) warnRootJoinReadTimeout(app *model.Application, err error, elapsed time.Duration) {
	var evidence rootJoinRead
	var cutoff *rootJoinReadTimeout
	if errors.As(err, &cutoff) {
		evidence = cutoff.rootJoinRead
	}
	key := actionID{ApplicationID: app.ID, Kind: joinTournament}
	if evidence.epoch != nil {
		key.Epoch = *evidence.epoch
	}
	if s.planningWarningDue(key) {
		var epoch, closeBlock any
		if evidence.epoch != nil {
			epoch = *evidence.epoch
		}
		if evidence.closeBlock != nil {
			closeBlock = *evidence.closeBlock
		}
		s.Logger.Warn("PRT root join read timed out", stageApplicationField, app.Name,
			stageEpochIndexField, epoch, "join_close_block", closeBlock, "elapsed", elapsed)
	}
}
