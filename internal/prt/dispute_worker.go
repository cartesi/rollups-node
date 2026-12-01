// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type disputeWorkKey struct {
	application int64
	address     common.Address
	epoch       uint64
	tournament  common.Address
	match       common.Hash
	parentMatch common.Hash
	facts       common.Hash
	childStage  childWorkStage
}

type disputePreparation struct {
	childJoinProof      repository.ChildJoinProof
	childCloseRetry     bool
	childCloseFailure   error
	rootSamples         []rootSampleResult
	childArtifact       *childPublishedResult
	data                []byte
	opening             repository.ChildOpening
	chunks              []repository.ChildPeriodChunk
	childSessions       []repository.ChildSession
	childProofSession   repository.ChildSession
	childPrepared       *preparedChildReplay
	childReplaySelected bool
	storedOpening       bool
	terminal            bool
	readMiss            bool
}

type disputeWorkRequest struct {
	childOpeningKey       repository.ChildOpeningKey
	replayOpening         *repository.ChildOpening
	replayConsumer        disputeWorkKey
	metadataError         func(error)
	key                   disputeWorkKey
	freeUntil             uint64 // Last inclusion block in the free budget, if known.
	expiresAt             uint64 // Exclusive chain deadline. Zero means no chain deadline.
	sendBlocks            uint64 // Estimated blocks from prepared values to inclusion.
	joinClose             uint64
	baseCycle             string
	ownCommitmentObserved bool
	childWriteNotice      *childWriteNotice
	prepare               func(context.Context) (disputePreparation, error)
	complete              func(disputePreparation)
	handoff               bool // Transfer checked publication data to the next pass.
	witness               bool // Keep a checked STEP witness until its obligation ends.
	shared                bool // The deadline belongs to one consumer, not the whole job.
}

type disputeWorkResult struct {
	data disputePreparation
	err  error
}

type disputeHandoff struct {
	key  disputeWorkKey
	data disputePreparation
}

type activeDisputeWork struct {
	request          disputeWorkRequest
	startedAt        uint64
	cancel           context.CancelFunc
	done             chan disputeWorkResult
	deadlineReported bool
	offered          bool
	superseded       bool
}

func (w *activeDisputeWork) supersede() {
	if w.superseded {
		return
	}
	w.superseded = true
	w.cancel()
}

const disputePreemptionFailureLimit = 2
const disputeApplicationField = "application"

type disputePreparationFailure struct {
	consecutiveFailures uint8
	retryAt             time.Time
	lastSeen            time.Time
	warnedAt            time.Time
}

type disputeWorker struct {
	logger     *slog.Logger
	head       txsender.BlockRef
	prepBlocks uint64
	runtime    *machine.PrivateReplay
	active     *activeDisputeWork

	best      *disputeWorkRequest
	fitting   *disputeWorkRequest
	handoff   *disputeHandoff
	witnesses map[disputeWorkKey]leafWitness
	// A cancellation for a more urgent job releases the slot for that job
	// if it is still offered after the active preparation has closed.
	preemptor        *disputeWorkRequest
	preemptorOffered bool
	orphaned         bool
	failures         map[disputeWorkKey]disputePreparationFailure
	retryDelay       time.Duration
	wake             chan struct{}
	waiting          disputeWorkKey
	waitLogged       time.Time
}

// The publisher owns the scheduler. Only the active preparation uses the
// private runtime. It releases the slot after the result confirms closure.
func (w *disputeWorker) beginPass() {
	w.best, w.fitting = nil, nil
	w.preemptorOffered = false
	w.receive()
	if w.orphaned && w.runtime != nil && w.runtime.Available() {
		w.orphaned = false
		w.logger.Info("PRT confirmed the replay server exited")
	}
	for key, failure := range w.failures {
		if time.Since(failure.lastSeen) >= 2*publicationWarningInterval {
			delete(w.failures, key)
		}
	}
}

func (w *disputeWorker) receive() {
	if w.active == nil {
		return
	}
	select {
	case result := <-w.active.done:
		work := w.active
		w.active = nil
		work.cancel()
		if !errors.Is(result.err, context.Canceled) {
			w.preemptor = nil
		}
		if errors.Is(result.err, machine.ErrOrphanServer) {
			w.preemptor = nil
			w.orphaned = true
			w.logger.Error("PRT replay slot blocked by an unconfirmed machine shutdown",
				"application_id", work.request.key.application, "epoch", work.request.key.epoch,
				"tournament", work.request.key.tournament, "latest_useful_head", w.lastUsefulHead(work.request), "error", result.err)
		}
		if work.superseded {
			return
		}
		if errors.Is(result.err, repository.ErrChildAttemptMetadataMissing) && work.request.metadataError != nil {
			work.request.metadataError(result.err)
			return
		}
		scope := work.request.key
		key := scope.preparationKey()
		if result.err == nil {
			delete(w.failures, key)
			switch {
			case work.request.witness:
				if w.witnesses == nil {
					w.witnesses = make(map[disputeWorkKey]leafWitness)
				}
				w.witnesses[scope] = leafWitness{data: result.data.data, expiresAt: work.request.expiresAt}
			case work.request.handoff:
				if work.request.complete != nil {
					work.request.complete(result.data)
				}
				w.handoff = &disputeHandoff{key: scope, data: result.data}
			case work.request.complete != nil:
				work.request.complete(result.data)
			}
		} else if !errors.Is(result.err, context.Canceled) && !w.orphaned {
			if result.data.childReplaySelected && work.request.complete != nil {
				work.request.complete(result.data)
			}
			if w.failures == nil {
				w.failures = make(map[disputeWorkKey]disputePreparationFailure)
			}
			failure := w.failures[key]
			failure.consecutiveFailures = min(failure.consecutiveFailures+1, disputePreemptionFailureLimit)
			now := time.Now()
			delay := w.retryDelay
			if delay <= 0 {
				delay = time.Second
			}
			var write *childWriteFailure
			switch {
			case errors.As(result.err, &write):
				// A database outage uses the material's rate limit. It cannot
				// suppress the later report of a confirmed chain check.
				write.report(w.logger, false)
			default:
				if warningDue(failure.warnedAt) {
					failure.warnedAt = now
					w.reportPreparationFailure(work.request, result.err)
				}
			}
			failure.retryAt, failure.lastSeen = now.Add(delay), now
			w.failures[key] = failure
		}
	default:
	}
}

func (key disputeWorkKey) preparationKey() disputeWorkKey {
	if key.childStage != 0 && key.childStage != proveChildJoin {
		// A collection can serve another child at this position.
		// The request retains the current child for eligibility and clock diagnostics.
		// scanDisputeCandidates and cancelSupersededPreparation decide when to cancel shared work.
		key.tournament = common.Address{}
		key.parentMatch = common.Hash{}
	}
	return key
}

func (w *disputeWorker) reportPreparationFailure(request disputeWorkRequest, err error) {
	key := request.key
	attrs := []any{disputeApplicationField, key.address, "epoch", key.epoch, "tournament", key.tournament, "match", key.match,
		"deadline_block", request.expiresAt, "latest_useful_head", w.lastUsefulHead(request), "error", err}
	var check *childChainCheckError
	switch {
	case errors.As(err, &check):
		var libraryVersion any
		if version := check.runtime.LibraryVersion; version != nil {
			libraryVersion = *version
		}
		w.logger.Error("PRT child replay does not reproduce the declared state; check the runtime environment if the mismatch persists",
			append(attrs, "condition", "prt_child_chain_check_failed", "phase", check.phase,
				"expected", check.expected, "actual", check.actual, "base_cycle", request.baseCycle,
				"join_close_block", request.joinClose, "own_commitment_observed", request.ownCommitmentObserved,
				"server_sha256", check.runtime.ServerSHA256, "pristine_hash", check.runtime.PristineHash,
				"attempt", check.attempt, "stored_chunks_retained", check.retained,
				"failed_check", check.mark, "library_version", libraryVersion)...)
	case errors.Is(err, errChildCollectionRPCTimeout):
		w.logger.Error("PRT child collection RPC timed out; retrying with a fresh machine",
			append(attrs, "condition", "prt_child_collection_rpc_timeout", "join_close_block", request.joinClose,
				"own_commitment_observed", request.ownCommitmentObserved)...)
	default:
		w.logger.Error("PRT preparation failed; retrying with a fresh machine", append(attrs, "condition", "prt_replay_failed")...)
	}
}

func (w *disputeWorker) offer(request disputeWorkRequest) error {
	key := request.key.preparationKey()
	if w.active != nil && w.active.request.key.preparationKey() == key {
		if !w.active.offered || w.preferOffer(request, w.active.request) {
			// The result belongs to the closures captured when this job started.
			// Only the current consumer and its clock can change while it runs.
			active := &w.active.request
			active.key, active.joinClose = request.key, request.joinClose
			active.freeUntil, active.expiresAt, active.sendBlocks = request.freeUntil, request.expiresAt, request.sendBlocks
			active.ownCommitmentObserved = request.ownCommitmentObserved
			active.childWriteNotice.updateConsumer(request)
		}
		w.active.offered = true
	}
	if w.orphaned {
		if w.waiting != request.key || warningDue(w.waitLogged) {
			w.waiting, w.waitLogged = request.key, time.Now()
			w.logger.Error("PRT dispute preparation awaits confirmation that the previous emulator exited",
				"condition", "prt_replay_slot_blocked", disputeApplicationField, request.key.address, "epoch", request.key.epoch,
				"tournament", request.key.tournament, "deadline_block", request.expiresAt, "block", w.head.Number)
		}
		return machine.ErrOrphanServer
	}
	if failure, failed := w.failures[key]; failed {
		failure.lastSeen = time.Now()
		w.failures[key] = failure
		if failure.lastSeen.Before(failure.retryAt) {
			return nil
		}
	}
	if request.expiresAt != 0 && !canIncludeBefore(w.head.Number, 1, request.expiresAt) {
		return nil
	}
	if w.preemptor != nil && w.preemptor.key.preparationKey() == key &&
		(!w.preemptorOffered || w.preferOffer(request, *w.preemptor)) {
		w.preemptor = &request
		w.preemptorOffered = w.estimatedToFit(request)
	}
	if w.estimatedToFit(request) && (w.fitting == nil || w.prefer(request, *w.fitting)) {
		w.fitting = &request
	}
	if w.best == nil || w.prefer(request, *w.best) {
		w.best = &request
		if w.active != nil && key != w.active.request.key.preparationKey() {
			w.reportQueuedWork(request)
		}
	}
	w.preemptIfNeeded(request)
	return nil
}

// lastUsefulHead counts preparation and publication once. The contract's
// deadline is exclusive, so the last permitted inclusion is expiresAt - 1.
func (w *disputeWorker) lastUsefulHead(request disputeWorkRequest) uint64 {
	if request.expiresAt == 0 {
		return math.MaxUint64
	}
	lastBlock := request.expiresAt - 1
	lastBlock -= min(lastBlock, max(w.prepBlocks, 1))
	return lastBlock - min(lastBlock, max(request.sendBlocks, 1))
}

func (w *disputeWorker) estimatedToFit(request disputeWorkRequest) bool {
	return w.fitsAfter(request, w.head.Number)
}

func (w *disputeWorker) fitsAfter(request disputeWorkRequest, head uint64) bool {
	if request.expiresAt == 0 {
		return true
	}
	preparation := max(w.prepBlocks, 1)
	publication := max(request.sendBlocks, 1)
	needed := preparation + min(publication, math.MaxUint64-preparation)
	return canIncludeBefore(head, needed, request.expiresAt)
}

func (w *disputeWorker) prefer(one, two disputeWorkRequest) bool {
	oneHead, twoHead := w.lastUsefulHead(one), w.lastUsefulHead(two)
	if oneHead != twoHead {
		return oneHead < twoHead
	}
	return one.expiresAt < two.expiresAt
}

// preferOffer compares the live consumers of the same preparation.
func (w *disputeWorker) preferOffer(one, two disputeWorkRequest) bool {
	oneFits, twoFits := w.estimatedToFit(one), w.estimatedToFit(two)
	if oneFits != twoFits {
		return oneFits
	}
	return w.prefer(one, two)
}

// provenEnd is known only for work with a fixed deadline of its own.
func (w *disputeWorker) provenEnd(request disputeWorkRequest) (uint64, bool) {
	if request.expiresAt == 0 || request.shared {
		return 0, false
	}
	head := w.head.Number
	next := head + min(1, math.MaxUint64-head)
	return max(next, request.expiresAt-1), true
}

func (w *disputeWorker) freeSlotChoice() *disputeWorkRequest {
	first := w.best
	fitting := w.fitting
	if first == nil || fitting == nil || w.estimatedToFit(*first) {
		return first
	}
	end, known := w.provenEnd(*first)
	// This fitting offer has the earliest last useful start. If it can wait,
	// every other fitting offer can wait too.
	if known && w.fitsAfter(*fitting, end) {
		return first
	}
	return fitting
}

func (w *disputeWorker) finishPass(ctx context.Context) {
	if w.best == nil || w.orphaned || w.active != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	request := *w.freeSlotChoice()
	_, retry := w.failures[request.key.preparationKey()]
	if retry && w.preemptorOffered && w.estimatedToFit(*w.preemptor) {
		request = *w.preemptor
	}
	w.preemptor, w.preemptorOffered = nil, false
	done := make(chan disputeWorkResult, 1)
	w.active = &activeDisputeWork{request: request, startedAt: w.head.Number, cancel: cancel, done: done}
	request.childWriteNotice.updateConsumer(request)
	go func() {
		result, err := request.prepare(ctx)
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		done <- disputeWorkResult{data: result, err: err}
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}()
}

func (w *disputeWorker) preemptIfNeeded(request disputeWorkRequest) {
	if w.active == nil || request.key.preparationKey() == w.active.request.key.preparationKey() {
		return
	}
	active := w.active.request
	// One failure can be transient. Repeated failures must wait for a free
	// slot so they cannot keep canceling other required work.
	failure := w.failures[request.key.preparationKey()]
	if failure.consecutiveFailures >= disputePreemptionFailureLimit || !w.estimatedToFit(request) {
		return
	}
	head := w.head.Number
	start := min(w.active.startedAt, head)
	estimatedEnd := start + min(max(w.prepBlocks, 1), math.MaxUint64-start)
	overrun := head >= estimatedEnd && head > w.lastUsefulHead(active)
	if overrun {
		end, known := w.provenEnd(active)
		if !known || w.fitsAfter(request, end) {
			return
		}
	} else {
		// Even at the estimated end, a running job still needs a handoff.
		next := head + min(1, math.MaxUint64-head)
		if !w.prefer(request, active) || w.fitsAfter(request, max(estimatedEnd, next)) {
			return
		}
	}
	if !w.preemptorOffered || w.prefer(request, *w.preemptor) {
		w.preemptor, w.preemptorOffered = &request, true
	}
	w.reportQueuedWork(request)
	w.active.cancel()
}

func (w *disputeWorker) reportQueuedWork(work disputeWorkRequest) {
	if w.waiting == work.key && !warningDue(w.waitLogged) {
		return
	}
	w.waiting, w.waitLogged = work.key, time.Now()
	w.logger.Warn("PRT dispute preparation is waiting for the replay slot", "condition", "prt_replay_queued",
		disputeApplicationField, work.key.address, "epoch", work.key.epoch, "tournament", work.key.tournament,
		"latest_useful_head", w.lastUsefulHead(work), "deadline_block", work.expiresAt, "block", w.head.Number,
		"active_application", w.active.request.key.address, "active_tournament", w.active.request.key.tournament)
}

func (w *disputeWorker) observeHead(head txsender.BlockRef) {
	if w.head == head {
		return
	}
	w.head, w.best, w.fitting = head, nil, nil
	for key, witness := range w.witnesses {
		if !canIncludeBefore(head.Number, 1, witness.expiresAt) {
			delete(w.witnesses, key)
		}
	}
	w.preemptorOffered = false
	if w.active == nil {
		return
	}
	work := w.active
	if !work.request.shared && work.request.expiresAt != 0 && !canIncludeBefore(head.Number, 1, work.request.expiresAt) {
		work.supersede()
	}
	latest := w.lastUsefulHead(work.request)
	free := work.request.freeUntil
	if !work.deadlineReported && (head.Number > latest || free != 0 && head.Number > free) {
		work.deadlineReported = true
		w.logger.Warn("PRT replay exceeded its publication estimate", "condition", "prt_replay_deadline",
			disputeApplicationField, work.request.key.address, "epoch", work.request.key.epoch, "tournament", work.request.key.tournament,
			"block", head.Number, "latest_useful_head", latest, "free_budget_end", free, "deadline_block", work.request.expiresAt)
	}
}

func (w *disputeWorker) stop() error {
	clear(w.witnesses)
	w.handoff = nil
	if w.active == nil {
		if w.orphaned && (w.runtime == nil || !w.runtime.Available()) {
			return machine.ErrOrphanServer
		}
		return nil
	}
	w.active.cancel()
	const shutdownBudget = 3 * time.Second
	timer := time.NewTimer(shutdownBudget)
	defer timer.Stop()
	select {
	case result := <-w.active.done:
		w.active = nil
		if errors.Is(result.err, machine.ErrOrphanServer) {
			w.orphaned = true
			return result.err
		}
		return nil
	case <-timer.C:
		return fmt.Errorf("%w: PRT replay did not finish within its shutdown budget", machine.ErrOrphanServer)
	}
}
