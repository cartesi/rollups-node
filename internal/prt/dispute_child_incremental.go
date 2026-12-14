// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Prepared data is owned by the planner between jobs. It is attached to one
// collection key and fact pair, and still requires a fresh database selection.
// A failed check retries its mark without appending. Otherwise unwritten is
// the range that still needs confirmation.
type preparedChildReplay struct {
	attempt   int32
	session   repository.ChildSession
	unwritten []repository.ChildPeriodChunk
	check     repository.ChildAttemptCheck
	failure   *childChainCheckError
	notice    *childWriteNotice
}

func (s *delivery) prepareChildReplay(
	ctx context.Context, work childCollectionWork, prepared *preparedChildReplay,
) (result disputePreparation, resultErr error) {
	layout, err := childPeriodLayout(work.child.Height)
	if err != nil {
		return disputePreparation{}, err
	}
	snapshot, err := s.childAttempts.GetChildAttempt(ctx, work.key, work.facts())
	if errors.Is(err, repository.ErrChildEpochTerminal) {
		return disputePreparation{terminal: true}, nil
	}
	if err != nil && !errors.Is(err, repository.ErrChildInvalidPrefix) {
		if prepared != nil && isChildProgressUnavailable(ctx, err) {
			return disputePreparation{}, prepared.writeFailure(err)
		}
		return disputePreparation{}, err
	}

	defer func() { result.childReplaySelected = true }()
	path := selectChildReplay(snapshot, work.facts(), layout)
	switch path {
	case refuseChildOpening, reuseChildOpening:
		// Resolve the race via the durable header. The planner verifies it
		// against the current child and loads its accepted attempt.
		return disputePreparation{opening: *snapshot.Opening, storedOpening: true}, nil
	case replayChildContinuously:
		return s.prepareContinuousChild(ctx, work)
	case resumeChildPrefix, proveCompleteChildPrefix, startChildPrefix:
		// These paths use the selected prefix below.
	}

	var attempt repository.ChildAttempt
	if snapshot.Attempt != nil {
		attempt = *snapshot.Attempt
		if err == nil {
			// Layout limits the number of periods per chunk to 1,024.
			err = repository.ValidateChildPrefix(ctx, attempt.Chunks, layout.count, int(layout.width)) //nolint:gosec
		}
	}
	if errors.Is(err, repository.ErrChildInvalidPrefix) && attempt.Number > 0 {
		failure := &childChainCheckError{phase: childCheckPhaseInvalidPrefix, cause: err}
		return s.finishChildReplay(ctx, work, layout, preparedChildReplay{
			attempt: attempt.Number, check: repository.ChildCheckInvalidPrefix, failure: failure, notice: work.writeNotice,
		})
	}
	if err != nil {
		return disputePreparation{}, err
	}
	if prepared != nil && (prepared.attempt == 0 || prepared.attempt == attempt.Number) {
		return s.finishChildReplay(ctx, work, layout, *prepared)
	}
	if path == proveCompleteChildPrefix {
		return s.proveChildPrefix(ctx, work, layout, attempt)
	}
	return s.collectChildPrefix(ctx, work, layout, attempt)
}

func (s *delivery) collectChildPrefix(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, attempt repository.ChildAttempt,
) (_ disputePreparation, err error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return disputePreparation{}, fmt.Errorf("identify child replay session: %w", err)
	}
	pending := preparedChildReplay{attempt: attempt.Number, session: repository.ChildSession{ID: id}, notice: work.writeNotice}
	var firstMissing int32
	if len(attempt.Chunks) != 0 {
		firstMissing = attempt.Chunks[len(attempt.Chunks)-1].Index + 1
	}
	deferred := false

	runtime, before, tail, evidence, err := s.disputeReplay.openChildPrefix(ctx, work, attempt.Chunks, layout,
		func(runtime repository.ChildRuntimeEvidence) error {
			err := s.registerOpenChildMachine(ctx, work, layout, &pending, runtime)
			if isChildProgressUnavailable(ctx, err) {
				deferred = true
				pending.writeFailure(err).report(s.Logger, true)
				return nil
			}
			return err
		})
	pending.session.Runtime = evidence
	var position *childSplicePositionError
	if errors.As(err, &position) {
		err = &childChainCheckError{phase: childCheckPhasePosition, runtime: evidence, cause: err}
	}
	if err != nil {
		var failure *childChainCheckError
		if errors.As(err, &failure) && !errors.Is(err, machine.ErrOrphanServer) {
			return s.failChildReplay(ctx, work, layout, pending, failure)
		}
		return s.childProgressOutcome(err)
	}
	closeRuntime := func() error {
		err := runtime.Close()
		runtime = nil
		return err
	}
	defer func() {
		if runtime != nil {
			err = errors.Join(err, closeRuntime())
		}
	}()

	if firstMissing > 0 {
		s.reportChildPrefix(work, pending.attempt, firstMissing,
			"PRT resumed child collection from the stored prefix", "prt_child_collection_resumed")
	}
	started := time.Now()
	defer func() {
		s.Logger.Info("Dispute preparation", "phase", "disputed_input", "elapsed", time.Since(started),
			disputeApplicationField, work.path.app.IApplicationAddress, childEpochLogField, work.key.EpochIndex,
			disputeTournamentField, work.child.Address, "error", err)
	}()

	for index := firstMissing; index < layout.count; {
		var chunk machine.DisputePeriodChunk
		chunk, err = machine.CollectDisputePeriodChunk(ctx, runtime, layout.width, int32(disputePeriodHeight), machine.Hash(before), tail)
		if errors.Is(err, machine.ErrDeadlineExceeded) {
			return disputePreparation{}, fmt.Errorf("%w: %w", errChildCollectionRPCTimeout, err)
		}
		if err != nil {
			return disputePreparation{}, err
		}

		last := chunk.FixedRoot != nil || index+1 == layout.count
		if last {
			closeErr := closeRuntime()
			if common.Hash(chunk.End) != work.final {
				failure := &childChainCheckError{
					phase: childCheckPhaseFinal, expected: work.final, actual: common.Hash(chunk.End), runtime: evidence,
				}
				if closeErr != nil {
					return disputePreparation{}, errors.Join(failure, closeErr)
				}
				return s.failChildReplay(ctx, work, layout, pending, failure)
			}
			if closeErr != nil {
				return disputePreparation{}, closeErr
			}
		}

		// The chunk that observes a fixed point belongs to its atomic tail,
		// even when the fixed point falls exactly on the next chunk's start.
		rows, encodeErr := childCollectedRows(ctx, chunk, index, layout, id)
		if encodeErr != nil {
			return disputePreparation{}, encodeErr
		}
		pending.unwritten = append(pending.unwritten, rows...)
		lastIndex := rows[len(rows)-1].Index
		index = lastIndex + 1
		count := len(pending.unwritten)
		if last {
			// Only the closed machine's checked tail gets the full write budget.
			err = s.flushChildProgress(ctx, work, layout, &pending)
		} else {
			err = s.flushWithOpenChildMachine(ctx, work, layout, &pending)
		}
		if isChildProgressUnavailable(ctx, err) {
			write := pending.writeFailure(err)
			if last {
				return disputePreparation{childPrepared: &pending}, write
			}
			deferred = true
			write.report(s.Logger, true)
			continue
		}
		if err != nil {
			return s.childProgressOutcome(err)
		}
		if deferred {
			s.reportChildWriteRecovered(pending.notice, pending.attempt, count)
			deferred = false
		}
	}
	// A subsequent job reads the confirmed prefix and opens only its last
	// period to prove the leaf. No machine or open transaction crosses jobs.
	return disputePreparation{}, nil
}

func childCollectedRows(
	ctx context.Context, chunk machine.DisputePeriodChunk, index int32, layout childChunkLayout, session uuid.UUID,
) ([]repository.ChildPeriodChunk, error) {
	runs, err := newDisputeHashRuns(chunk.Runs, layout.width)
	if err != nil {
		return nil, err
	}
	first, err := encodeChildChunk(ctx, runs, 0, layout.width)
	if err != nil {
		return nil, err
	}
	first.Index, first.Session, first.EndStateHash = index, session, common.Hash(chunk.End)
	rows := []repository.ChildPeriodChunk{first}
	if chunk.FixedRoot == nil || index+1 == layout.count {
		return rows, nil
	}
	fixed := disputeHashRuns{{hash: common.Hash(*chunk.FixedRoot), end: layout.width}}
	repeated, err := encodeChildChunk(ctx, fixed, 0, layout.width)
	if err != nil {
		return nil, err
	}
	repeated.Session, repeated.EndStateHash = session, first.EndStateHash
	for index++; index < layout.count; index++ {
		repeated.Index = index
		rows = append(rows, repeated)
	}
	return rows, nil
}

func (s *delivery) proveChildPrefix(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, attempt repository.ChildAttempt,
) (disputePreparation, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return disputePreparation{}, fmt.Errorf("identify proof session: %w", err)
	}
	pending := preparedChildReplay{attempt: attempt.Number, session: repository.ChildSession{ID: id}, notice: work.writeNotice}
	runs := childRunsFromChunks(attempt.Chunks)
	tree := &childDisputeTree{height: work.child.Height, periods: runs}
	s.reportChildPrefix(work, pending.attempt, layout.count,
		"PRT is proving the complete stored child prefix", "prt_child_collection_proving_prefix")
	var checkedRuntime repository.ChildRuntimeEvidence
	recordSession := func(evidence repository.ChildRuntimeEvidence) error {
		pending.session.Runtime = evidence
		return nil
	}
	tree.open = func(ctx context.Context, period uint64) (disputeHashRuns, error) {
		opened, evidence, err := s.disputeReplay.openChildPeriod(ctx, work.path.app, work.path.epoch, work.position, period, recordSession)
		checkedRuntime = evidence
		return opened, err
	}
	proof, err := verifiedChildJoinProof(ctx, tree, work.final)
	if errors.Is(err, machine.ErrOrphanServer) {
		return disputePreparation{}, err
	}
	if err != nil {
		var period *childPeriodRootError
		if errors.As(err, &period) {
			return s.failChildReplay(ctx, work, layout, pending, &childChainCheckError{
				phase: childCheckPhaseLastPeriodRoot, expected: period.expected, actual: period.actual, runtime: checkedRuntime,
			})
		}
		var failure *childChainCheckError
		if errors.As(err, &failure) {
			failure.runtime = checkedRuntime
			return s.failChildReplay(ctx, work, layout, pending, failure)
		}
		return s.childProgressOutcome(err)
	}
	left, right, err := proof.BuildRootChildren()
	if err != nil {
		return disputePreparation{}, err
	}
	facts := work.facts()
	opening := repository.ChildOpening{Attempt: attempt.Number, Root: proof.BuildRoot(), Left: left, Right: right,
		InitialHash: facts.InitialHash, FinalStateHash: facts.FinalStateHash, Runtime: attempt.LastChunkRuntime}
	tree.runtime = opening.Runtime
	result, err := childOpeningCandidate(ctx, tree, proof, opening)
	result.childProofSession = pending.session
	return result, err
}

// Recording evidence for an open machine has a short parent budget. If
// registration needs a retry after it closes, the proof can use the full budget.
func (s *delivery) registerOpenChildMachine(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, pending *preparedChildReplay,
	evidence repository.ChildRuntimeEvidence,
) error {
	pending.session.Runtime = evidence
	return s.flushWithOpenChildMachine(ctx, work, layout, pending)
}

func (s *delivery) flushWithOpenChildMachine(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, pending *preparedChildReplay,
) error {
	// This limit includes connection setup, locks, the whole range and COMMIT.
	const activeChildWriteLimit = 3 * time.Second
	ctx, cancel := context.WithTimeout(ctx, activeChildWriteLimit)
	defer cancel()
	return s.flushChildProgress(ctx, work, layout, pending)
}

func (s *delivery) flushChildProgress(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, pending *preparedChildReplay,
) error {
	number, err := s.childAttempts.StoreChildProgress(ctx, work.key, work.facts(), pending.attempt,
		pending.session, pending.unwritten, layout.count)
	switch {
	case err == nil:
		pending.attempt, pending.unwritten = number, nil
	case errors.Is(err, repository.ErrChildChunkConflict):
		return &childChainCheckError{
			phase: childCheckPhaseChunkConflict, runtime: pending.session.Runtime, cause: err,
			attempt: number, retained: true, mark: repository.ChildCheckChunkConflict,
		}
	}
	return err
}

func (s *delivery) failChildReplay(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, pending preparedChildReplay, failure *childChainCheckError,
) (disputePreparation, error) {
	// Retain the bytes of an uncertain earlier batch until the mark
	// resolves our selection. A failed replay never appends those bytes.
	pending.failure = failure
	switch failure.phase {
	case childCheckPhaseInitial:
		pending.check = repository.ChildCheckInitial
	case childCheckPhasePosition:
		pending.check = repository.ChildCheckPosition
	case childCheckPhaseSplice:
		pending.check = repository.ChildCheckSplice
	case childCheckPhaseLastPeriodRoot:
		pending.check = repository.ChildCheckLastPeriodRoot
	case childCheckPhaseLastLeaf:
		pending.check = repository.ChildCheckLastLeaf
	case childCheckPhaseFinal:
		pending.check = repository.ChildCheckFinal
	default:
		return disputePreparation{}, failure
	}
	// An initial mismatch on a new collection predates its first possible
	// write. There is no attempt to mark or to preserve as evidence.
	if pending.check == repository.ChildCheckInitial && pending.attempt == 0 {
		return disputePreparation{}, failure
	}
	return s.finishChildReplay(ctx, work, layout, pending)
}

func (s *delivery) finishChildReplay(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, pending preparedChildReplay,
) (disputePreparation, error) {
	if pending.failure != nil {
		session := &pending.session
		if pending.check == repository.ChildCheckInvalidPrefix {
			session = nil
		}
		number, check, err := s.childAttempts.MarkChildAttemptFailed(ctx, work.key, work.facts(), pending.attempt, session,
			pending.check, layout.count, int(layout.width)) //nolint:gosec // Chunk width is at most 1,024.
		failure := *pending.failure
		if err == nil {
			failure.attempt, failure.retained, failure.mark = number, true, check
		}
		if isChildProgressUnavailable(ctx, err) {
			return disputePreparation{childPrepared: &pending}, pending.writeFailure(err)
		}
		if errors.Is(err, repository.ErrChildEpochTerminal) || ctx.Err() != nil {
			return s.childProgressOutcome(err)
		}
		return disputePreparation{}, errors.Join(&failure, err)
	}

	count := len(pending.unwritten)
	if err := s.flushChildProgress(ctx, work, layout, &pending); err != nil {
		if isChildProgressUnavailable(ctx, err) {
			return disputePreparation{childPrepared: &pending}, pending.writeFailure(err)
		}
		return s.childProgressOutcome(err)
	}
	s.reportChildWriteRecovered(pending.notice, pending.attempt, count)

	return disputePreparation{}, nil
}

func (s *delivery) childProgressOutcome(err error) (disputePreparation, error) {
	switch {
	case errors.Is(err, repository.ErrChildEpochTerminal):
		return disputePreparation{terminal: true}, nil
	case errors.Is(err, repository.ErrChildAttemptOutdated),
		errors.Is(err, repository.ErrChildAttemptMarked),
		errors.Is(err, repository.ErrChildOpeningConflict):
		// This session cannot proceed. The next job selects again before
		// opening a machine, including after attempt=0 loses a creation race.
		return disputePreparation{}, nil
	default:
		return disputePreparation{}, err
	}
}

func isChildProgressUnavailable(ctx context.Context, err error) bool {
	return ctx.Err() == nil && errors.Is(err, repository.ErrChildDatabaseUnavailable)
}

const childEpochLogField = "epoch"

func (s *delivery) reportChildWriteRecovered(notice *childWriteNotice, attempt int32, count int) {
	// Keep the warning interval across recoveries so intermittent failures cannot flood the log.
	scope := notice.scope.Load()
	s.Logger.Info("PRT confirmed delayed child chunks", stopNoticeConditionField, "prt_child_chunks_resumed",
		disputeApplicationField, scope.application, childEpochLogField, scope.epoch,
		disputeTournamentField, scope.tournament, "attempt", attempt, "chunks_written", count, "join_close_block", scope.joinClose)
}

func (s *delivery) reportChildPrefix(work childCollectionWork, attempt, count int32, message, condition string) {
	s.Logger.Info(message, stopNoticeConditionField, condition,
		disputeApplicationField, work.path.app.IApplicationAddress, childEpochLogField, work.key.EpochIndex,
		disputeTournamentField, work.child.Address, "attempt", attempt, "stored_chunks", count, "join_close_block", work.closes)
}

// The active job, completed result and planner share the rate limit. The
// planner updates the consumer's clock without changing the job's input facts.
type childWriteNotice struct {
	scope atomic.Pointer[childWriteScope]
	last  atomic.Pointer[time.Time]
}

type childWriteScope struct {
	application, tournament common.Address
	epoch, joinClose        uint64
}

func newChildWriteNotice(work childCollectionWork) *childWriteNotice {
	notice := new(childWriteNotice)
	notice.scope.Store(&childWriteScope{work.path.app.IApplicationAddress, work.child.Address, work.key.EpochIndex, work.closes})
	return notice
}

func (n *childWriteNotice) updateConsumer(r disputeWorkRequest) {
	if n != nil {
		n.scope.Store(&childWriteScope{r.key.address, r.key.tournament, r.key.epoch, r.joinClose})
	}
}

type childWriteFailure struct {
	attempt, first, last int32
	cause                error
	notice               *childWriteNotice
	phase                string
	failedCheck          repository.ChildAttemptCheck
}

func (e *childWriteFailure) Error() string { return e.cause.Error() }
func (e *childWriteFailure) Unwrap() error { return e.cause }

func (p *preparedChildReplay) writeFailure(err error) *childWriteFailure {
	failure := &childWriteFailure{attempt: p.attempt, first: -1, last: -1, cause: err, notice: p.notice}
	if p.failure != nil {
		failure.cause = errors.Join(p.failure, err)
		failure.phase, failure.failedCheck = p.failure.phase, p.check
	} else if len(p.unwritten) != 0 {
		failure.first, failure.last = p.unwritten[0].Index, p.unwritten[len(p.unwritten)-1].Index
	}
	return failure
}

func (e *childWriteFailure) report(logger *slog.Logger, collecting bool) {
	last := e.notice.last.Load()
	if (last != nil && !warningDue(*last)) || !e.notice.last.CompareAndSwap(last, new(time.Now())) {
		return
	}
	scope := e.notice.scope.Load()
	message := "PRT could not confirm prepared child progress and will retry the same material"
	if collecting {
		message = "PRT could not store child progress and will continue collecting with the same session"
	}
	fields := []any{stopNoticeConditionField, "prt_child_chunk_write_failed", disputeApplicationField, scope.application,
		childEpochLogField, scope.epoch, disputeTournamentField, scope.tournament, "join_close_block", scope.joinClose,
		"error", e.cause}
	if e.first >= 0 {
		fields = append(fields, "first_chunk", e.first, "last_chunk", e.last)
	}
	if e.attempt > 0 {
		fields = append(fields, "attempt", e.attempt)
	}
	if e.phase != "" {
		fields = append(fields, "phase", e.phase, "failed_check", e.failedCheck)
	}
	logger.Error(message, fields...)
}

// A planning failure can prevent the planner from offering material
// already in RAM. Report only collections whose consumer it did not see.
// Application zero means discovery failed for the whole inventory.
func (s *delivery) reportUnconfirmedChildProgress(application int64, err error) {
	for key, state := range s.childCollections {
		if application != 0 && key.ApplicationID != application {
			continue
		}
		for facts, prepared := range state.prepared {
			if !s.childInventory[key][facts] {
				prepared.writeFailure(err).report(s.Logger, false)
			}
		}
	}
}
