// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
)

type disputeEvidenceError struct {
	scope            actionID
	cause            error
	includesChildren bool
}

func (e *disputeEvidenceError) Error() string { return e.cause.Error() }
func (e *disputeEvidenceError) Unwrap() error { return e.cause }

type disputeClock struct {
	asOf             txsender.BlockRef
	deadline         uint64
	running          bool
	remaining        uint64
	opponentDeadline uint64
}

func observedDisputeDeadline(ours, theirs CommitmentStanding) uint64 {
	if !ours.ClockRunning && theirs.ClockRunning {
		if deadline, ok := pausedCommitmentDeadline(theirs.ClockDeadline, ours.ClockAllowance); ok {
			return deadline
		}
	}
	// If the elimination block does not fit, report the local standing's deadline.
	return ours.ClockDeadline
}

// These clock observations are diagnostics. They never authorize a send.
func (s *delivery) rememberDisputeClock(
	path disputePath, tournament *model.Tournament, match *model.Match, side model.CommitmentSide, one, two CommitmentStanding,
) {
	ours, theirs := one, two
	if side == model.CommitmentSideTwo {
		ours, theirs = two, one
	}
	key := actionID{ApplicationID: path.app.ID, Application: path.app.IApplicationAddress, Epoch: path.epoch.Index,
		Kind: defendDispute, Target: tournament.Address, Match: match.IDHash}
	if s.disputeClocks == nil {
		s.disputeClocks = make(map[actionID]disputeClock)
	}
	s.disputeClocks[key] = disputeClock{asOf: path.head, deadline: observedDisputeDeadline(ours, theirs), running: ours.ClockRunning,
		remaining: ours.ClockAllowance, opponentDeadline: theirs.ClockDeadline}
}

func (s *delivery) reportDisputeEvidence(scope actionID, head txsender.BlockRef, err error) {
	s.reportDisputeEvidenceInScope(scope, head, err, false)
}

func (s *delivery) reportDisputeEvidenceInScope(scope actionID, head txsender.BlockRef, err error, includesChildren bool) {
	switch cause := err.(type) {
	case nil:
		return
	case *disputeEvidenceError:
		s.reportDisputeEvidenceInScope(cause.scope, head, cause.cause, cause.includesChildren)
		return
	case interface{ Unwrap() []error }:
		for _, cause := range cause.Unwrap() {
			s.reportDisputeEvidenceInScope(scope, head, cause, includesChildren)
		}
		return
	default:
		if errors.Is(err, errDisputeDataUnavailable) {
			// An enclosing error can also carry an independent chain failure.
			if err != errDisputeDataUnavailable {
				s.reportDisputeEvidenceInScope(scope, head, errors.Unwrap(err), includesChildren)
			}
			return
		}
	}
	reported := false
	for key, clock := range s.disputeClocks {
		if key.ApplicationID == scope.ApplicationID && (scope.Match == (common.Hash{}) || scope.Match == key.Match) &&
			(scope.Target == (common.Address{}) || key.Target == scope.Target || includesChildren && key.Epoch == scope.Epoch) {
			s.warnDisputeEvidence(key, head, clock, err)
			reported = true
		}
	}
	if !reported {
		s.warnDisputeEvidence(scope, head, disputeClock{}, err)
	}
}

func (s *delivery) warnDisputeEvidence(scope actionID, head txsender.BlockRef, clock disputeClock, err error) {
	key := scope
	if scope.Kind == recoverBond {
		// Keep this cutoff separate from the ordinary planning warning, as for a root join.
		key.Application = common.Address{}
	}
	if s.planningWarningDue(key) {
		cause := "path_read"
		wait := "complete canonical tournament evidence"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			cause, wait = "path_timeout", "a complete reply within the dispute read limit"
		case errors.Is(err, txsender.ErrInconclusive):
			cause = "inconclusive_view"
		}
		const evidenceCauseField = "cause"
		fields := []any{stopNoticeConditionField, "prt_tournament_evidence_incomplete",
			disputeApplicationField, scope.Application, "epoch", scope.Epoch, "tournament", scope.Target, "match", scope.Match,
			"block", head.Number, "block_hash", head.Hash, "clock_available", clock.deadline != 0,
			"clock_running", clock.running,
			"deadline_block", clock.deadline, "remaining_allowance_blocks", clock.remaining,
			"opponent_deadline_block", clock.opponentDeadline,
			"as_of_block", clock.asOf.Number, "as_of_hash", clock.asOf.Hash,
			evidenceCauseField, cause, "waits_for", wait, "error", err}
		if scope.Kind == recoverBond {
			fields = append(fields, "action", actionName(scope.Kind))
		}
		s.Logger.Warn("PRT could not verify a live dispute path", fields...)
	}
}

func (s *delivery) reportInactiveDisputeClocks(appID int64, head txsender.BlockRef) {
	for key, clock := range s.disputeClocks {
		if key.ApplicationID != appID {
			continue
		}
		s.Logger.Warn("PRT dispute planning stopped for this application",
			"condition", "prt_dispute_inactive", "address", key.Application, "epoch", key.Epoch,
			"tournament", key.Target, "match", key.Match, "block", head.Number,
			"deadline_block", clock.deadline, "clock_running", clock.running, "as_of_block", clock.asOf.Number)
		delete(s.disputeClocks, key)
	}
}
