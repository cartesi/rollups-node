// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDisputeWorkerWaitsForCloseBeforeUrgentReplay(t *testing.T) {
	w := disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t.Cleanup(func() { require.NoError(t, w.stop()) })
	canceled := make(chan struct{})
	closed := make(chan struct{})
	var release = func() { close(closed) }
	t.Cleanup(func() {
		if release != nil {
			release()
		}
	})
	slow := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 203,
		prepare: func(ctx context.Context) (disputePreparation, error) {
			<-ctx.Done()
			close(canceled)
			<-closed
			return disputePreparation{}, ctx.Err()
		}}
	urgent := disputeWorkRequest{handoff: true, key: disputeWorkKey{application: 2}, expiresAt: 102,
		prepare: func(context.Context) (disputePreparation, error) {
			return disputePreparation{data: []byte("ready")}, nil
		}}
	err := w.offer(slow)
	require.NoError(t, err)
	require.Nil(t, w.handoff)
	w.finishPass(t.Context())
	w.beginPass()
	w.observeHead(txsender.BlockRef{Number: 99})
	err = w.offer(urgent)
	require.NoError(t, err)
	require.Nil(t, w.handoff)
	w.finishPass(t.Context())
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("the urgent job must cancel the slower replay before its deadline")
	}
	require.Equal(t, slow.key, w.active.request.key)
	release()
	release = nil
	result := <-w.active.done
	w.active.done <- result
	w.beginPass()
	err = w.offer(slow)
	require.NoError(t, err)
	err = w.offer(urgent)
	require.NoError(t, err)
	w.finishPass(t.Context())
	require.Equal(t, urgent.key, w.active.request.key)
	result = <-w.active.done
	w.active.done <- result
	w.beginPass()
	prepared, ready := workerTestHandoff(&w, urgent.key)
	require.True(t, ready)
	require.Equal(t, []byte("ready"), prepared.data)
}

func TestDisputeWorkerDoesNotReuseUnconfirmedSlot(t *testing.T) {
	w := disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w.active = &activeDisputeWork{cancel: func() {}, done: make(chan disputeWorkResult, 1)}
	w.active.done <- disputeWorkResult{err: machine.ErrOrphanServer}
	w.beginPass()
	err := w.offer(disputeWorkRequest{key: disputeWorkKey{application: 2}})
	require.Nil(t, w.handoff)
	require.ErrorIs(t, err, machine.ErrOrphanServer)
	w.finishPass(t.Context())
	require.Nil(t, w.active)
}

func TestDisputeWorkerClearsQueuedPriorityAtReplacementHead(t *testing.T) {
	w := disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	head := observerFacts(100)
	w.observeHead(head)
	queued := disputeWorkRequest{expiresAt: 103}
	err := w.offer(queued)
	require.NoError(t, err)
	w.observeHead(head)
	require.Equal(t, &queued, w.best)
	head.Hash[0] ^= 1
	w.observeHead(head)
	require.Nil(t, w.best)
}

func TestDisputeWorkerKeepsSharedChildWorkPastFirstConsumerDeadline(t *testing.T) {
	cancelled := false
	key := disputeWorkKey{application: 1, epoch: 2, childStage: replayChildPeriods, tournament: common.Address{1}}
	var logs bytes.Buffer
	notice := new(childWriteNotice)
	request := disputeWorkRequest{key: key, expiresAt: 100, joinClose: 100, childWriteNotice: notice, shared: true}
	notice.updateConsumer(request)
	worker := &disputeWorker{
		logger: slog.New(slog.NewTextHandler(&logs, nil)), head: observerFacts(99),
		active: &activeDisputeWork{
			request: request,
			cancel:  func() { cancelled = true },
		},
	}
	worker.observeHead(observerFacts(100))
	require.False(t, cancelled, "the previous offer is only the earliest known consumer")
	d := &delivery{disputeWorker: worker}
	d.cancelSupersededPreparation(key.application, key.tournament)
	require.False(t, cancelled, "one tournament cannot cancel collection before the sibling is checked")
	key.tournament = common.Address{2}
	err := worker.offer(disputeWorkRequest{key: key, expiresAt: 110, joinClose: 110, shared: true})
	require.NoError(t, err)
	require.True(t, worker.active.offered)
	require.EqualValues(t, 110, worker.active.request.expiresAt)
	write := childWriteFailure{cause: errors.New("database unavailable"), notice: notice}
	write.report(worker.logger, true)
	require.Regexp(t, `condition=prt_child_chunk_write_failed[^\n]*tournament=`+key.tournament.Hex()+` join_close_block=110`, logs.String(),
		"the active alert must use the tournament and clock from the same current offer")
	d.cancelSupersededPreparation(key.application, common.Address{})
	require.False(t, cancelled)
	worker.active.offered = false
	d.cancelSupersededPreparation(key.application, common.Address{})
	require.True(t, cancelled, "a full inventory with no remaining consumer ends the job")
}

func TestDisputeWorkerKeepsFeasibleHandoffForSharedChild(t *testing.T) {
	key := disputeWorkKey{application: 1, epoch: 2, childStage: replayChildPeriods, tournament: common.Address{1}}
	first := disputeWorkRequest{key: key, expiresAt: 110, sendBlocks: 1, shared: true}
	worker := &disputeWorker{head: observerFacts(100), prepBlocks: 5, preemptor: &first}
	err := worker.offer(first)
	require.NoError(t, err)
	require.True(t, worker.preemptorOffered)

	second := first
	second.key.tournament = common.Address{2}
	second.expiresAt = 104
	err = worker.offer(second)
	require.NoError(t, err)
	require.True(t, worker.preemptorOffered)
	require.Equal(t, first.key, worker.preemptor.key)
}

func TestDisputeWorkerRetryAfterIndependentWorkStarts(t *testing.T) {
	for _, test := range []struct {
		name        string
		failures    int
		wantPreempt bool
	}{
		{"first failure can preempt after the retry delay", 1, true},
		{"second consecutive failure waits for the slot", 2, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker := disputeWorker{
				logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
				head:       txsender.BlockRef{Number: 100},
				prepBlocks: 2,
				retryDelay: time.Hour,
				wake:       make(chan struct{}, 1),
			}
			t.Cleanup(func() { require.NoError(t, worker.stop()) })
			prepareErr := errors.New("a verified snapshot is temporarily unavailable")
			attempts := 0
			urgent := disputeWorkRequest{handoff: true,
				key: disputeWorkKey{application: 1}, expiresAt: 107, sendBlocks: 3,
				prepare: func(context.Context) (disputePreparation, error) {
					attempts++
					if attempts <= test.failures {
						return disputePreparation{}, prepareErr
					}
					return disputePreparation{data: []byte("urgent prepared")}, nil
				},
			}
			started := make(chan context.Context, 1)
			release := make(chan struct{})
			later := disputeWorkRequest{
				key: disputeWorkKey{application: 2}, expiresAt: 140, sendBlocks: 3,
				prepare: func(ctx context.Context) (disputePreparation, error) {
					started <- ctx
					select {
					case <-release:
						return disputePreparation{data: []byte("independent prepared")}, nil
					case <-ctx.Done():
						return disputePreparation{}, ctx.Err()
					}
				},
			}
			offer := func(request disputeWorkRequest) {
				t.Helper()
				request.handoff = true
				err := worker.offer(request)
				require.NoError(t, err)
			}
			waitForCompletion := func() {
				t.Helper()
				select {
				case <-worker.wake:
					worker.beginPass()
				case <-time.After(time.Second):
					t.Fatal("a completed preparation did not wake the publisher")
				}
			}
			endRetryDelay := func() {
				t.Helper()
				failure, failed := worker.failures[urgent.key]
				require.True(t, failed)
				failure.retryAt = time.Now()
				worker.failures[urgent.key] = failure
			}

			for failure := 1; failure <= test.failures; failure++ {
				offer(urgent)
				worker.finishPass(t.Context())
				require.Equal(t, urgent.key, worker.active.request.key)
				waitForCompletion()
				require.Contains(t, worker.failures, urgent.key)
				if failure < test.failures {
					endRetryDelay()
				}
			}
			offer(urgent)
			require.Nil(t, worker.best, "the retry delay is still active")
			offer(later)
			worker.finishPass(t.Context())
			var laterCtx context.Context
			select {
			case laterCtx = <-started:
			case <-time.After(time.Second):
				t.Fatal("independent preparation did not start during the retry delay")
			}

			endRetryDelay()
			worker.beginPass()
			worker.observeHead(txsender.BlockRef{Number: 101})
			offer(urgent)
			offer(later)
			if test.wantPreempt {
				require.ErrorIs(t, laterCtx.Err(), context.Canceled)
			} else {
				require.NoError(t, laterCtx.Err())
				close(release)
			}
			waitForCompletion()
			if !test.wantPreempt {
				prepared, ok := workerTestHandoff(&worker, later.key)
				require.True(t, ok)
				require.Equal(t, []byte("independent prepared"), prepared.data)
			}
			worker.observeHead(txsender.BlockRef{Number: 102})
			offer(urgent)
			worker.finishPass(t.Context())
			require.Equal(t, urgent.key, worker.active.request.key)
			waitForCompletion()
			prepared, ok := workerTestHandoff(&worker, urgent.key)
			require.True(t, ok)
			require.Equal(t, []byte("urgent prepared"), prepared.data)
			require.NotContains(t, worker.failures, urgent.key)
		})
	}
}

func TestDisputeWorkerCompletesEarlierRetryAndHealthyWork(t *testing.T) {
	for _, retryFirst := range []bool{false, true} {
		name := "healthy offer first"
		if retryFirst {
			name = "retry offer first"
		}
		t.Run(name, func(t *testing.T) {
			worker := disputeWorker{
				logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
				prepBlocks: 3,
			}
			t.Cleanup(func() { require.NoError(t, worker.stop()) })
			worker.observeHead(txsender.BlockRef{Number: 100})
			first := true
			release := make(chan struct{})
			retry := disputeWorkRequest{
				key: disputeWorkKey{application: 1}, expiresAt: 107, sendBlocks: 1,
				prepare: func(ctx context.Context) (disputePreparation, error) {
					if first {
						first = false
						return disputePreparation{}, errors.New("temporary preparation failure")
					}
					select {
					case <-release:
						return disputePreparation{data: []byte("retry completed")}, nil
					case <-ctx.Done():
						return disputePreparation{}, ctx.Err()
					}
				},
			}
			healthy := disputeWorkRequest{
				key: disputeWorkKey{application: 2}, expiresAt: 109, sendBlocks: 1,
				prepare: func(context.Context) (disputePreparation, error) {
					return disputePreparation{data: []byte("healthy completed")}, nil
				},
			}
			offer := func(requests ...disputeWorkRequest) {
				t.Helper()
				for _, request := range requests {
					request.handoff = true
					err := worker.offer(request)
					require.NoError(t, err)
				}
			}
			finish := func() disputeWorkResult {
				t.Helper()
				select {
				case result := <-worker.active.done:
					worker.active.done <- result
					worker.beginPass()
					return result
				case <-time.After(time.Second):
					t.Fatal("preparation did not finish")
					return disputeWorkResult{}
				}
			}
			offer(retry)
			worker.finishPass(t.Context())
			require.ErrorContains(t, finish().err, "temporary preparation failure")
			failure := worker.failures[retry.key]
			failure.retryAt = time.Now()
			worker.failures[retry.key] = failure
			requests := []disputeWorkRequest{healthy, retry}
			if retryFirst {
				requests = []disputeWorkRequest{retry, healthy}
			}
			require.True(t, worker.prefer(retry, healthy))
			offer(requests...)
			worker.finishPass(t.Context())
			require.Equal(t, retry.key, worker.active.request.key)
			active := worker.active
			for head := uint64(101); head <= 102; head++ {
				worker.beginPass()
				worker.observeHead(txsender.BlockRef{Number: head})
				require.True(t, worker.prefer(retry, healthy))
				offer(requests...)
				worker.finishPass(t.Context())
				require.Same(t, active, worker.active)
			}
			close(release)
			require.NoError(t, finish().err)
			prepared, ok := workerTestHandoff(&worker, retry.key)
			require.True(t, ok)
			require.Equal(t, []byte("retry completed"), prepared.data)
			offer(healthy)
			worker.finishPass(t.Context())
			require.Equal(t, healthy.key, worker.active.request.key)
			require.NoError(t, finish().err)
			prepared, ok = workerTestHandoff(&worker, healthy.key)
			require.True(t, ok)
			require.Equal(t, []byte("healthy completed"), prepared.data)
		})
	}
}

func TestDisputeWorkerFindsHealthyPreemptorBehindEligibleRetry(t *testing.T) {
	for _, retryFirst := range []bool{false, true} {
		name := "healthy offer first"
		if retryFirst {
			name = "retry offer first"
		}
		t.Run(name, func(t *testing.T) {
			retry := disputeWorkRequest{
				key: disputeWorkKey{application: 1}, expiresAt: 106, sendBlocks: 1,
				prepare: func(context.Context) (disputePreparation, error) {
					return disputePreparation{}, errors.New("retry failed again")
				},
			}
			healthy := disputeWorkRequest{
				key: disputeWorkKey{application: 2}, expiresAt: 107, sendBlocks: 1,
				prepare: func(context.Context) (disputePreparation, error) {
					return disputePreparation{data: []byte("healthy completed")}, nil
				},
			}
			started := make(chan context.Context, 1)
			slow := disputeWorkRequest{
				key: disputeWorkKey{application: 3}, expiresAt: 150, sendBlocks: 1,
				prepare: func(ctx context.Context) (disputePreparation, error) {
					started <- ctx
					<-ctx.Done()
					return disputePreparation{}, ctx.Err()
				},
			}
			worker := disputeWorker{
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				head:   txsender.BlockRef{Number: 100}, prepBlocks: 3,
				failures: map[disputeWorkKey]disputePreparationFailure{retry.key: {
					consecutiveFailures: disputePreemptionFailureLimit, retryAt: time.Now(), lastSeen: time.Now(),
				}},
			}
			t.Cleanup(func() { require.NoError(t, worker.stop()) })
			offer := func(requests ...disputeWorkRequest) {
				t.Helper()
				for _, request := range requests {
					request.handoff = true
					err := worker.offer(request)
					require.NoError(t, err)
				}
			}
			finish := func() disputeWorkResult {
				t.Helper()
				select {
				case result := <-worker.active.done:
					worker.active.done <- result
					worker.beginPass()
					return result
				case <-time.After(time.Second):
					t.Fatal("preparation did not finish")
					return disputeWorkResult{}
				}
			}
			offer(slow)
			worker.finishPass(t.Context())
			var activeCtx context.Context
			select {
			case activeCtx = <-started:
			case <-time.After(time.Second):
				t.Fatal("initial preparation did not start")
			}
			worker.beginPass()
			requests := []disputeWorkRequest{healthy, retry}
			if retryFirst {
				requests = []disputeWorkRequest{retry, healthy}
				offer(retry)
				require.NoError(t, activeCtx.Err(), "the retry cannot cancel healthy work")
			}
			offer(requests...)
			require.Equal(t, retry.key, worker.best.key)
			require.ErrorIs(t, finish().err, context.Canceled)
			worker.observeHead(txsender.BlockRef{Number: 101})
			offer(requests...)
			require.Equal(t, retry.key, worker.best.key)
			worker.finishPass(t.Context())
			require.Equal(t, healthy.key, worker.active.request.key, "the job that preempted gets the slot")
			require.NoError(t, finish().err)
			result, ok := workerTestHandoff(&worker, healthy.key)
			require.True(t, ok)
			require.Equal(t, []byte("healthy completed"), result.data)
		})
	}
}

func TestDisputeWorkerUsesHardExpiryAfterFreeBudget(t *testing.T) {
	far := disputeWorkRequest{key: disputeWorkKey{application: 1}, freeUntil: 90, expiresAt: 500, sendBlocks: 2}
	near := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: 106, sendBlocks: 2}
	canceled := false
	worker := disputeWorker{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		head:   txsender.BlockRef{Number: 100}, prepBlocks: 2,
		active: &activeDisputeWork{request: near, startedAt: 100, cancel: func() { canceled = true }},
	}
	delivery := delivery{disputeWorker: &worker}
	err := worker.offer(far)
	require.NoError(t, err)
	require.False(t, canceled)
	require.False(t, delivery.disputePreparationUrgent(100))

	worker.active.request = far
	worker.best = nil
	err = worker.offer(near)
	require.NoError(t, err)
	require.True(t, canceled)
	require.Equal(t, uint64(101), worker.lastUsefulHead(near))
	require.True(t, delivery.disputePreparationUrgent(100))
}

func TestDisputeWorkerDoesNotChargeActiveWorkForPreparationAgain(t *testing.T) {
	active := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 104, sendBlocks: 1}
	later := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: 110, sendBlocks: 1}
	canceled := false
	worker := disputeWorker{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		head:   txsender.BlockRef{Number: 99}, prepBlocks: 4,
		active: &activeDisputeWork{request: active, startedAt: 99, cancel: func() { canceled = true }},
	}
	// The running job can still complete and publish while its clock is
	// live, even though starting that same preparation now would not fit.
	worker.observeHead(txsender.BlockRef{Number: 100})
	require.False(t, worker.estimatedToFit(active))
	require.True(t, worker.estimatedToFit(later))
	err := worker.offer(later)
	require.NoError(t, err)
	require.False(t, canceled)
}

func TestDisputeWorkerUsesRemainingPreparationBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		start    uint64
		head     uint64
		activeBy uint64
		nextBy   uint64
		preempt  bool
	}{
		{"both fit after the running replay", 99, 102, 111, 109, false},
		{"the earlier deadline cannot wait", 102, 102, 111, 109, true},
		{"fitting work can wait for the overdue replay's proven end", 94, 102, 104, 109, false},
		{"fitting work cannot wait for the overdue replay's proven end", 94, 102, 104, 108, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canceled := false
			active := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: tc.activeBy, sendBlocks: 1}
			worker := disputeWorker{
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)), prepBlocks: 4,
				head:   txsender.BlockRef{Number: tc.head},
				active: &activeDisputeWork{request: active, startedAt: tc.start, cancel: func() { canceled = true }},
			}
			next := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: tc.nextBy, sendBlocks: 1}
			err := worker.offer(next)
			require.NoError(t, err)
			require.Equal(t, tc.preempt, canceled)
		})
	}
}

func TestDisputeWorkerProtectsLateStartUntilItsEstimateEnds(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	first := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 120, sendBlocks: 3}
	second := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: 122, sendBlocks: 3}

	// B's last useful start is 116. If B is present at 115, it takes the
	// empty slot because it cannot wait until A's proven end, 119.
	free := &disputeWorker{logger: logger, head: observerFacts(115), prepBlocks: 2}
	err := free.offer(first)
	require.NoError(t, err)
	err = free.offer(second)
	require.NoError(t, err)
	require.Equal(t, second.key, free.freeSlotChoice().key)

	canceled := false
	busy := &disputeWorker{logger: logger, head: observerFacts(115), prepBlocks: 2}
	err = busy.offer(first)
	require.NoError(t, err)
	require.Equal(t, first.key, busy.freeSlotChoice().key)
	busy.active = &activeDisputeWork{request: first, startedAt: 115, cancel: func() { canceled = true }}
	for _, block := range []uint64{116, 117} {
		busy.observeHead(observerFacts(block))
		err := busy.offer(second)
		require.NoError(t, err)
		require.False(t, canceled, "block %d", block)
	}
	require.Equal(t, uint64(114), busy.lastUsefulHead(first))
	require.Equal(t, uint64(116), busy.lastUsefulHead(second))
	require.False(t, busy.estimatedToFit(second), "B cannot recover its lost start block")
}

func TestDisputeWorkerOverrunRequiresProvenEnd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shared  bool
		end     uint64
		preempt bool
	}{
		{"cannot wait", false, 125, true},
		{"can wait", false, 126, false},
		{"shared work has no proven end", true, 125, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canceled := false
			active := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 122, sendBlocks: 4, shared: tc.shared}
			worker := &disputeWorker{
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
				head:   observerFacts(117), prepBlocks: 2,
				active: &activeDisputeWork{request: active, startedAt: 113, cancel: func() { canceled = true }},
			}
			pending := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: tc.end, sendBlocks: 2}
			err := worker.offer(pending)
			require.NoError(t, err)
			require.Equal(t, tc.preempt, canceled)
		})
	}
}

func TestDisputeWorkerKeepsPreemptorOnlyForPreparationRetry(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlier offer failed: %t", failed), func(t *testing.T) {
			worker := &disputeWorker{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), head: observerFacts(115), prepBlocks: 2}
			t.Cleanup(func() { require.NoError(t, worker.stop()) })
			prepare := func(context.Context) (disputePreparation, error) { return disputePreparation{}, nil }
			first := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 120, sendBlocks: 3, prepare: prepare}
			preemptor := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: 125, sendBlocks: 2, prepare: prepare}
			worker.preemptor = &preemptor
			if failed {
				worker.failures = map[disputeWorkKey]disputePreparationFailure{first.key: {consecutiveFailures: 1}}
			}
			for _, offer := range []disputeWorkRequest{first, preemptor} {
				err := worker.offer(offer)
				require.NoError(t, err)
			}
			require.Equal(t, first.key, worker.freeSlotChoice().key, "the fitting offer can wait until block 119")
			worker.finishPass(t.Context())
			started := first.key
			if failed {
				started = preemptor.key
			}
			require.Equal(t, started, worker.active.request.key)
		})
	}
}

func workerTestHandoff(w *disputeWorker, key disputeWorkKey) (disputePreparation, bool) {
	if w.handoff == nil || w.handoff.key != key {
		return disputePreparation{}, false
	}
	return w.handoff.data, true
}
