// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"log/slog"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/txsender"
)

func protectionLocallyReady(epoch *model.Epoch) bool {
	if epoch == nil || epoch.Commitment == nil || epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil ||
		epoch.CalculatedOutputsRoot == nil || epoch.IflagsYDataBlock == nil || epoch.HtifTohostDataBlock == nil {
		return false
	}
	if epoch.SubmittedAtBlock != nil {
		return true
	}
	// ListEpochs omits the siblings. The epoch_state_proof_tuple_check and
	// epoch_published_validity_proof_check constraints guarantee the full proof.
	return pendingTournamentResult(epoch)
}

func pendingExecutionInputs(lower, upper, processed uint64) (uint64, error) {
	if lower > upper {
		return 0, errors.New("sealed epoch input bounds are inverted")
	}
	cursor := min(upper, max(lower, processed))
	return upper - cursor, nil
}

const sealBacklogMessage = "PRT sealed epoch is not locally ready for a root join"
const stopBacklogMessage = "PRT stop epoch is waiting for its local result"

func (s *Service) reportSealBacklog(ctx context.Context, app *model.Application, target protectionTarget,
	clock prtprotection.Clock, facts txsender.BlockRef, seal rootSeal, responseBudget, start *uint64, profileErr error,
) {
	key := protectionNoticeKey{root: clock.Root, kind: protectionBacklog}
	infoKey := protectionNoticeKey{root: clock.Root, kind: protectionBacklogInfo}
	stop := app.MachineStop
	if protectionLocallyReady(target.epoch) || stop != nil && target.index > stop.EpochIndex {
		// A later epoch is outside the permitted root join prefix.
		delete(s.protectionNotices[app.ID], key)
		delete(s.protectionNotices[app.ID], infoKey)
		return
	}
	status := "unavailable"
	if target.epoch != nil {
		status = target.epoch.Status.String()
	}
	pending, err := pendingExecutionInputs(target.lower, target.upper, app.ProcessedInputs)
	clockErr := clock.Err
	if clockErr == nil && (start == nil || clock.ClosingBlock == nil) {
		clockErr = errors.New("sealed root clock is unavailable")
	}
	identity := protectionClockIdentity(protectionNoticeIdentity{cause: status, epoch: clock.EpochIndex}, clock, facts)
	switch {
	case err != nil:
		identity.cause += ": invalid input bounds"
	case clockErr != nil:
		identity.cause += ": clock unavailable"
	case profileErr != nil:
		identity.cause += ": profile unavailable"
	}
	// A missing header can become a proved delay or closure on the next
	// pass. Recheck that evidence even while repeats of the failure wait.
	identity.backlogWarning = s.protectionNotices[app.ID][key].identity.backlogWarning
	if identity.backlogWarning != sealLatestUnavailable &&
		!s.protectionNoticeDueAfter(app.ID, key, identity, publicationWarningInterval) {
		return
	}
	var latest sealLatestSample
	var warning sealWarning
	if err == nil && clockErr == nil && responseBudget != nil {
		warning = sealWarningAt(seal, *start, *responseBudget, *clock.ClosingBlock, facts.Number, latest)
		if warning == sealWithinGrace && (seal.firstLatest != nil || seal.awaitingAnchor) {
			latest = s.readSealLatest(ctx, app.ID, clock.Root, facts)
			if txsender.ShutdownOnly(ctx, latest.err) {
				return
			}
			warning = sealWarningAt(seal, *start, *responseBudget, *clock.ClosingBlock, facts.Number, latest)
		}
	}
	level := sealBacklogLevel(pending, warning, err, clockErr, profileErr)
	if level == slog.LevelInfo {
		if previous, ok := s.protectionNotices[app.ID][infoKey]; ok && previous.identity.epoch == target.index {
			return
		}
		s.recordProtectionNotice(app.ID, infoKey, identity)
	}
	if level == slog.LevelWarn {
		identity.backlogWarning = warning
		if !s.protectionNoticeDueAfter(app.ID, key, identity, publicationWarningInterval) {
			return
		}
		s.recordProtectionNotice(app.ID, key, identity)
	}
	args := []any{"application", app.Name, "address", app.IApplicationAddress, "epoch_index", target.index,
		"root_tournament", target.root, "epoch_status", status, "configured_head", facts.Number,
		"advance_max_deadline_ns", int64(app.ExecutionParameters.AdvanceMaxDeadline),
		"clock_available", clock.ClosingBlock != nil, "clock_source", clock.Source,
		"validation_pending", true}
	if clock.ClosingBlock != nil {
		args = append(args, "join_close_block", *clock.ClosingBlock,
			"join_window_closed", facts.Number >= *clock.ClosingBlock || warning == sealWindowClosed)
	}
	if latest.head != nil {
		args = append(args, lateJoinLatestBlockField, latest.head.Number)
	}
	if clockErr != nil {
		args = append(args, "clock_error", clockErr)
	}
	if profileErr != nil {
		args = append(args, "profile_error", profileErr)
	}
	if warning == sealLatestUnavailable {
		args = append(args, "latest_block_error", latest.err)
	}
	message := sealBacklogMessage
	switch {
	case err != nil:
		args = append(args, "backlog_error", err)
	case stop != nil && target.index == stop.EpochIndex:
		message = stopBacklogMessage
		args = append(args, "pending_fixed_state_inputs", pending)
	default:
		args = append(args, "pending_execution_inputs", pending, "execution_budget_scope", "execution only")
		if deadline := app.ExecutionParameters.AdvanceMaxDeadline; deadline > 0 {
			// This exact budget covers the execution of pending inputs only.
			budget := new(big.Int).Mul(new(big.Int).SetUint64(pending), big.NewInt(int64(deadline)))
			args = append(args, "execution_budget_ns", budget.String())
		} else {
			args = append(args, "execution_budget_ns", "unbounded")
		}
	}
	s.Logger.Log(ctx, level, message, args...)
}

func sealBacklogLevel(pending uint64, warning sealWarning, queueErr, clockErr, profileErr error) slog.Level {
	switch {
	case warning != sealWithinGrace || queueErr != nil || clockErr != nil || profileErr != nil:
		return slog.LevelWarn
	case pending > 0:
		return slog.LevelInfo
	default:
		return slog.LevelDebug
	}
}
