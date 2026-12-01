// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestChildIncrementalCollectionKeepsSessionThroughDatabaseFailure(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	const layoutWidth, layoutCount = 1, 16
	layout := childChunkLayout{width: layoutWidth, count: layoutCount}
	saved.flush = func(ctx context.Context, chunks []repository.ChildPeriodChunk) error {
		if chunks[len(chunks)-1].Index == layout.count-1 {
			require.True(t, owner.Available(), "the final flush must not hold an open machine")
			_, limited := ctx.Deadline()
			require.False(t, limited, "the final flush receives the parent context and uses the repository budget")
			return nil
		}
		require.False(t, owner.Available(), "nonfinal writes belong to the same open collector")
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "an active write must have a deadline")
		require.LessOrEqual(t, time.Until(deadline), 3*time.Second, "even a stall after setup must have a short deadline")
		switch len(saved.calls) {
		case 2:
			require.EqualValues(t, 1, chunks[0].Index)
			// Setup completed. The transfer stalls until the caller abandons it.
			<-ctx.Done()
			return errors.Join(repository.ErrChildDatabaseUnavailable, ctx.Err())
		case 3:
			return repository.ErrChildDatabaseUnavailable
		default:
			return nil
		}
	}

	_, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	require.True(t, owner.Available(), "the private collector has exited")
	require.GreaterOrEqual(t, len(saved.calls), 4)
	require.EqualValues(t, 0, saved.calls[0][0].Index)
	require.Len(t, saved.calls[0], 1)
	require.EqualValues(t, 1, saved.calls[1][0].Index)
	require.Len(t, saved.calls[1], 1)
	require.EqualValues(t, 1, saved.calls[2][0].Index)
	require.Len(t, saved.calls[2], 2, "the next boundary includes the original unconfirmed chunk")
	require.Equal(t, saved.calls[1][0], saved.calls[2][0])
	require.EqualValues(t, 1, saved.calls[3][0].Index)
	require.Equal(t, saved.calls[2], saved.calls[3][:2], "recovery must offer the same unconfirmed chunks in order")
	require.Len(t, saved.durable, layoutCount)
	for _, session := range saved.sessions {
		require.Equal(t, saved.sessions[0], session)
	}
	for i, row := range saved.durable {
		require.EqualValues(t, i, row.Index)
		require.Equal(t, saved.sessions[0].ID, row.Session)
	}
	require.Zero(t, saved.marks)
	logs := f.logs.String()
	require.Regexp(t, `level=ERROR[^\n]*condition=prt_child_chunk_write_failed[^\n]*join_close_block=190(?:\s|$)`, logs,
		"the join deadline must be on the write ERROR")
	require.Equal(t, 1, strings.Count(logs, "condition=prt_child_chunk_write_failed"), "two failures in one interval give one ERROR")
	require.Regexp(t, `level=INFO[^\n]*condition=prt_child_chunks_resumed[^\n]*chunks_written=`, logs,
		"a successful retry reports confirmed progress")
}

func TestChildIncrementalCollectionChecksFinalBeforeSendingTail(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	work.final[0] ^= 1
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	layout := childChunkLayout{width: 1, count: 16}

	saved.mark = func(check repository.ChildAttemptCheck) error {
		require.True(t, owner.Available(), "the mismatch closes the machine before recording its verdict")
		require.Equal(t, repository.ChildCheckFinal, check)
		require.NotEmpty(t, saved.durable, "a real prefix was committed before the fixed point")
		require.Less(t, len(saved.durable), int(layout.count), "no batch can commit the last chunk before the check")
		for _, call := range saved.calls {
			require.Len(t, call, 1, "the fixed tail is never sent for a false final state")
		}
		return nil
	}
	_, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	var failure *childChainCheckError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "final", failure.phase)
	require.Equal(t, f.end, failure.actual)
	require.Equal(t, work.final, failure.expected)
	require.EqualValues(t, 1, failure.attempt)
	require.True(t, failure.retained)
	require.Equal(t, 1, saved.marks)
}

func TestChildIncrementalCollectionKeepsUnconfirmedRangeUntilFinalMark(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	work.final[0] ^= 1
	outage := repository.ErrChildDatabaseUnavailable
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	layout := childChunkLayout{width: 1, count: 16}
	saved.flush = func(_ context.Context, chunks []repository.ChildPeriodChunk) error {
		require.Less(t, chunks[len(chunks)-1].Index, layout.count-1, "the rejected tail must never reach storage")
		if len(saved.calls) > 1 {
			return outage
		}
		return nil
	}
	saved.mark = func(check repository.ChildAttemptCheck) error {
		require.True(t, owner.Available())
		require.Equal(t, repository.ChildCheckFinal, check)
		return outage
	}
	result, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.ErrorIs(t, err, outage)
	var mismatch *childChainCheckError
	require.ErrorAs(t, err, &mismatch)
	require.False(t, mismatch.retained)
	require.Len(t, saved.durable, 1)
	require.NotNil(t, result.childPrepared)
	require.NotEmpty(t, result.childPrepared.unwritten)
	require.Equal(t, saved.calls[len(saved.calls)-1], result.childPrepared.unwritten)

	saved.mark = func(repository.ChildAttemptCheck) error { return nil }
	calls := len(saved.calls)
	result, err = f.d.finishChildReplay(t.Context(), work, layout, *result.childPrepared)
	require.ErrorAs(t, err, &mismatch)
	require.True(t, mismatch.retained)
	require.EqualValues(t, 1, mismatch.attempt)
	require.Nil(t, result.childPrepared)
	require.Len(t, saved.calls, calls, "confirming the mark must never append the unconfirmed bytes")
	require.Len(t, saved.durable, 1)
}

func TestChildIncrementalCollectionEndsOutdatedSession(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	saved := &childProgressProbe{
		flush: func(context.Context, []repository.ChildPeriodChunk) error {
			return repository.ErrChildAttemptOutdated
		},
	}
	f.d.childAttempts = saved
	layout := childChunkLayout{width: 1, count: 16}

	result, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	require.True(t, owner.Available(), "the old session exits before the next job can select again")
	require.Nil(t, result.childPrepared, "an outdated session cannot be reoffered as prepared")
	require.Len(t, saved.calls, 1, "the rejected first write must stop this collector")
	require.Empty(t, saved.durable)
	require.Zero(t, saved.marks)
}

func TestChildIncrementalCollectionReoffersFailedTailWithoutReplaying(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	layout := childChunkLayout{width: 1, count: 16}
	saved.flush = func(_ context.Context, chunks []repository.ChildPeriodChunk) error {
		if chunks[len(chunks)-1].Index == layout.count-1 {
			require.True(t, owner.Available(), "the long tail write starts after the collecting machine closes")
			return repository.ErrChildDatabaseUnavailable
		}
		return nil
	}

	result, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.ErrorIs(t, err, repository.ErrChildDatabaseUnavailable)
	var write *childWriteFailure
	require.ErrorAs(t, err, &write)
	require.NotNil(t, result.childPrepared, "the last write failure preserves the verified tail")
	pending := *result.childPrepared
	rejectedTail := saved.calls[len(saved.calls)-1]
	require.NotEmpty(t, saved.durable)
	require.Equal(t, rejectedTail, pending.unwritten)
	require.EqualValues(t, len(saved.durable), write.first)
	require.Equal(t, layout.count-1, write.last)
	require.EqualValues(t, 1, write.attempt)
	require.Zero(t, saved.marks)

	previousCalls := len(saved.calls)
	saved.flush = nil
	f.d.disputeReplay = nil // The reoffer must use the existing bytes without any machine access.
	result, err = f.d.finishChildReplay(t.Context(), work, layout, pending)
	require.NoError(t, err)
	require.Nil(t, result.childPrepared)
	require.Len(t, saved.calls, previousCalls+1)
	require.Equal(t, rejectedTail, saved.calls[previousCalls])
	require.Equal(t, pending.session, saved.sessions[previousCalls])
	require.Len(t, saved.durable, int(layout.count))
	require.Regexp(t, `level=INFO[^\n]*condition=prt_child_chunks_resumed[^\n]*join_close_block=190(?:\s|$)`, f.logs.String())
}

func TestChildIncrementalCollectionPlannerKeepsFailedTailAcrossJobs(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	f.batch.Tournament.Snapshot.AcceptsJoins = true
	store := &childProgressProbe{}
	store.flush = func(context.Context, []repository.ChildPeriodChunk) error {
		if len(store.calls) == 1 {
			return repository.ErrChildDatabaseUnavailable
		}
		return nil
	}
	f.d.childAttempts = store
	worker := f.d.disputeWorker
	worker.retryDelay = time.Millisecond
	t.Cleanup(func() { require.NoError(t, worker.stop()) })

	plan := func() {
		t.Helper()
		worker.beginPass()
		calls, err := f.d.planDisputeChild(t.Context(), f.path, f.root, f.parent,
			recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, nil)
		require.NoError(t, err)
		require.Empty(t, calls, "a failed tail cannot authorize a join")
	}
	finish := func() {
		t.Helper()
		worker.finishPass(t.Context())
		active := worker.active
		require.NotNil(t, active)
		select {
		case result := <-active.done:
			active.done <- result
		case <-t.Context().Done():
			t.Fatal("child replay did not finish")
		}
		worker.receive()
		require.True(t, owner.Available())
	}

	plan()
	finish()
	require.Len(t, store.calls, 1, "the fixed input sends its whole tail in one call")
	layout, err := childPeriodLayout(childDisputeHeight)
	require.NoError(t, err)
	require.Len(t, store.calls[0], int(layout.count))
	require.Empty(t, store.durable)
	state := f.d.childCollections[f.key]
	require.NotNil(t, state)
	facts := work.facts()
	retained := state.prepared[facts]
	require.NotNil(t, retained, "the planner keeps the tail returned by a failed job")

	// Another child at the same position can have different final-state facts.
	// A candidate for that child can coexist with the original child's tail.
	otherOpening, _ := f.repeatedOpening(t)
	otherOpening.FinalStateHash = f.wrong
	state.pending = &otherOpening
	time.Sleep(worker.retryDelay)
	plan()
	recreated := f.d.childCollections[f.key]
	require.NotSame(t, state, recreated, "a pending opening for other facts requires a fresh cache entry")
	require.Same(t, retained, recreated.prepared[facts], "recreating the cache entry preserves the verified tail")
	finish()

	require.Len(t, store.calls, 2)
	require.Equal(t, store.sessions[0].ID, store.sessions[1].ID, "the next job uses the same collector session")
	require.Equal(t, store.calls[0], store.calls[1], "the next job writes the same bytes")
	require.Equal(t, store.calls[1], store.durable)
	require.Empty(t, recreated.prepared, "confirmation drops the in-memory copy")
}

func TestChildIncrementalCollectionStopsOnWriteRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"wrong request", &repository.ChildRequestError{Operation: "store progress", Reason: "invalid chunk range"}},
		{"marked attempt", repository.ErrChildAttemptMarked},
		{"operational database error with no outage", errors.New("scan: incompatible database type")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, work, owner := childIncrementalFixture(t)
			saved := &childProgressProbe{}
			f.d.childAttempts = saved
			layout := childChunkLayout{width: 1, count: 16}
			saved.flush = func(context.Context, []repository.ChildPeriodChunk) error {
				if len(saved.calls) > 1 {
					return tc.err
				}
				return nil
			}
			result, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
			if errors.Is(tc.err, repository.ErrChildAttemptMarked) {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			require.True(t, owner.Available())
			require.Len(t, saved.calls, 2, "a semantic rejection stops the session immediately")
			require.Nil(t, result.childPrepared)
			require.Len(t, saved.durable, 1, "the rejection preserves the earlier confirmed chunk")
			require.Zero(t, saved.marks, "a bad request cannot mark a healthy attempt")
			require.NotContains(t, f.logs.String(), "condition=prt_child_chunk_write_failed")
		})
	}
}

func TestChildIncrementalCollectionDetectsInvalidSplice(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	layout := childChunkLayout{width: 1, count: 16}
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	_, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	fixed := saved.calls[len(saved.calls)-1][0].Index
	require.GreaterOrEqual(t, fixed, int32(2), "the fixture needs an active prefix before the fixed point")

	for _, tc := range []struct {
		name   string
		length int32
		check  repository.ChildAttemptCheck
		phase  string
	}{
		{"valid active prefix", fixed, repository.ChildCheckNone, ""},
		{"wrong hash at the right cycle", fixed, repository.ChildCheckSplice, "splice"},
		// A forged prefix that ends inside the atomic tail has the genuine fixed
		// hash. Only checking the cycle can distinguish it from a valid splice.
		{"correct hash at the wrong cycle", fixed + 2, repository.ChildCheckPosition, "position"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := append([]repository.ChildPeriodChunk(nil), saved.durable[:tc.length]...)
			if tc.check == repository.ChildCheckSplice {
				prefix[len(prefix)-1].EndStateHash[0] ^= 1
			}
			store := &childProgressProbe{}
			f.d.childAttempts = store
			attempt := repository.ChildAttempt{Number: 7, Chunks: prefix}
			store.mark = func(check repository.ChildAttemptCheck) error {
				require.True(t, owner.Available(), "close the machine before recording the mismatch")
				require.Equal(t, tc.check, check)
				return nil
			}
			result, err := f.d.collectChildPrefix(t.Context(), work, layout, attempt)
			require.True(t, owner.Available())
			require.Nil(t, result.childPrepared)
			if tc.check == repository.ChildCheckNone {
				require.NoError(t, err)
				require.Len(t, store.durable, int(layout.count-fixed))
				require.Equal(t, saved.durable[fixed].Periods, store.durable[0].Periods)
				require.Zero(t, store.marks)
				return
			}
			var failure *childChainCheckError
			require.ErrorAs(t, err, &failure, "an invalid splice must leave a durable classification")
			require.Equal(t, tc.phase, failure.phase)
			require.Equal(t, tc.check, failure.mark)
			require.Equal(t, attempt.Number, failure.attempt)
			require.True(t, failure.retained)
			require.Equal(t, 1, store.marks)
			require.Equal(t, [][]repository.ChildPeriodChunk{nil}, store.calls, "only session registration may write")
			require.Empty(t, store.durable, "never append after a failed splice")
			if tc.check == repository.ChildCheckPosition {
				var position *childSplicePositionError
				require.ErrorAs(t, err, &position)
				require.EqualValues(t, tc.length, position.target)
				require.Less(t, position.reached, position.target)
				t.Logf("splice requested native cycle %d, reached %d, marked %s", position.target, position.reached, failure.mark)
			}
		})
	}
}

func TestChildIncrementalCollectionResumesAfterNonzeroChildStart(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	const childStartCycle = 1
	work.position.mcycle = childStartCycle
	layout := childChunkLayout{width: 1, count: 16}

	// Obtain the initial hash from a continuous replay at the child start.
	replay := f.d.disputeReplay.(*disputeReplay)
	runtime, _, _, err := replay.openChildSpanPosition(t.Context(), work.path.app, work.path.epoch, work.position)
	require.NoError(t, err)
	initial, hashErr := runtime.Hash(t.Context())
	require.NoError(t, errors.Join(hashErr, runtime.Close()))
	child := *work.child
	child.InitialHash = common.Hash(initial)
	work.child = &child

	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	_, err = f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	fixed := saved.calls[len(saved.calls)-1][0].Index
	require.Positive(t, fixed, "the fixture needs an active prefix before the fixed point")
	require.Len(t, saved.durable, int(layout.count))
	require.NotContains(t, f.logs.String(), "condition=prt_child_collection_resumed")
	f.logs.Reset()

	store := &childProgressProbe{}
	f.d.childAttempts = store
	const attemptNumber = 7
	prefix := saved.durable[:fixed]
	_, err = f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{Number: attemptNumber, Chunks: prefix})
	require.NoError(t, err, "a valid prefix must splice at input origin plus child start plus stored span")
	require.True(t, owner.Available())
	require.Zero(t, store.marks)
	require.Len(t, store.durable, int(layout.count-fixed))
	for i, row := range store.durable {
		want := saved.durable[int(fixed)+i]
		require.Equal(t, want.Index, row.Index)
		require.Equal(t, want.Periods, row.Periods)
		require.Equal(t, want.SpanRoot, row.SpanRoot)
		require.Equal(t, want.EndStateHash, row.EndStateHash)
	}
	prefixLog := fmt.Sprintf("attempt=%d stored_chunks=%d join_close_block=190", attemptNumber, fixed)
	require.Regexp(t, `level=INFO[^\n]*condition=prt_child_collection_resumed[^\n]*`+prefixLog, f.logs.String())
}

func TestChildIncrementalCollectionMarksCompletePrefixProofFailure(t *testing.T) {
	f, work, owner := childIncrementalFixture(t)
	layout, err := childPeriodLayout(childDisputeHeight)
	require.NoError(t, err)
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	_, err = f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	require.Len(t, saved.durable, int(layout.count))

	for _, tc := range []struct {
		name  string
		check repository.ChildAttemptCheck
	}{
		{"valid last period and leaf", repository.ChildCheckNone},
		{"runtime disagrees with the stored last period", repository.ChildCheckLastPeriodRoot},
		{"last leaf differs from the declared final state", repository.ChildCheckLastLeaf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := work
			chunks := append([]repository.ChildPeriodChunk(nil), saved.durable...)
			if tc.check == repository.ChildCheckLastPeriodRoot {
				last := &chunks[len(chunks)-1]
				// Build a well-formed chunk whose last period is false. This
				// reaches the emulator-backed check, past prefix validation.
				var falsePeriod common.Hash
				copy(falsePeriod[:], last.Periods[len(last.Periods)-len(falsePeriod):])
				falsePeriod[0] ^= 1
				runs := disputeHashRuns{{hash: falsePeriod, end: layout.width}}
				replacement, err := encodeChildChunk(t.Context(), runs, 0, layout.width)
				require.NoError(t, err)
				last.Periods, last.SpanRoot = replacement.Periods, replacement.SpanRoot
			}
			if tc.check == repository.ChildCheckLastLeaf {
				work.final[0] ^= 1
			}

			attempt := repository.ChildAttempt{
				Number: 1, Chunks: chunks, FailedCheck: repository.ChildCheckNone,
				LastChunkRuntime: saved.sessions[len(saved.sessions)-1].Runtime,
			}
			store := &childProgressProbe{snapshot: repository.ChildAttemptSnapshot{Attempt: &attempt}}
			store.mark = func(check repository.ChildAttemptCheck) error {
				require.True(t, owner.Available())
				require.Equal(t, tc.check, check)
				return nil
			}
			f.d.childAttempts = store
			f.logs.Reset()
			result, err := f.d.prepareChildReplay(t.Context(), work, nil)
			require.True(t, owner.Available())
			prefixLog := fmt.Sprintf("stored_chunks=%d join_close_block=190", layout.count)
			require.Regexp(t, `level=INFO[^\n]*condition=prt_child_collection_proving_prefix[^\n]*`+prefixLog, f.logs.String())
			require.NotContains(t, f.logs.String(), "condition=prt_child_collection_resumed")
			require.Empty(t, store.calls, "the proof neither appends chunks nor records a session outside publication")
			require.Nil(t, result.childPrepared)
			if tc.check == repository.ChildCheckNone {
				require.NoError(t, err)
				require.True(t, result.opening.Valid())
				require.NotEqual(t, [16]byte{}, [16]byte(result.childProofSession.ID), "the closing transaction needs the proof session")
				require.Zero(t, store.marks)
				return
			}
			var failure *childChainCheckError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.check, failure.mark)
			require.Equal(t, attempt.Number, failure.attempt)
			require.True(t, failure.retained)
			require.Equal(t, 1, store.marks)
			require.False(t, result.opening.Valid())
			require.Zero(t, result.childProofSession.ID)
		})
	}
}

func TestChildIncrementalCollectionKeepsOneSessionAcrossManyActiveChunks(t *testing.T) {
	// 20 loop iterations keep the machine active for 44 mcycles before the
	// yield, so one session collects 44 active chunks and then the fixed tail.
	path, before := storeDisputeActiveLoopMachine(t, emulator.ManualYieldReasonAccepted, 0, 20)
	f, work, owner := childIncrementalFixtureWithTemplate(t, path, before)
	saved := &childProgressProbe{}
	f.d.childAttempts = saved
	const layoutCount = 48
	layout := childChunkLayout{width: 1, count: layoutCount}

	_, err := f.d.collectChildPrefix(t.Context(), work, layout, repository.ChildAttempt{})
	require.NoError(t, err)
	require.True(t, owner.Available(), "the private collector must exit after finishing the span")
	require.Len(t, saved.durable, layoutCount, "one session must collect all 48 chunks without stopping early")
	require.NotEqual(t, work.final, saved.durable[39].EndStateHash, "execution must still be active at chunk 39")
	require.Equal(t, work.final, saved.durable[layoutCount-1].EndStateHash)
	require.NotEmpty(t, saved.sessions)
	for i, row := range saved.durable {
		require.EqualValues(t, i, row.Index)
		require.Equal(t, saved.sessions[0].ID, row.Session, "every chunk must belong to the same collector session")
	}
	require.Zero(t, saved.marks)
}

func childIncrementalFixture(t *testing.T) (*childPlannerFixture, childCollectionWork, *machine.PrivateReplay) {
	t.Helper()
	path, before := storeDisputeAnvilMachine(t, emulator.ManualYieldReasonAccepted, 0)
	return childIncrementalFixtureWithTemplate(t, path, before)
}

func childIncrementalFixtureWithTemplate(
	t *testing.T, path string, before common.Hash,
) (*childPlannerFixture, childCollectionWork, *machine.PrivateReplay) {
	t.Helper()
	f := newChildPlannerFixture()
	input := &model.Input{
		EpochApplicationID: f.path.app.ID, EpochIndex: f.path.epoch.Index, RawData: []byte("child progress"),
		Status: model.InputCompletionStatus_Accepted,
	}
	config := machine.DefaultConfig(path)
	runtime, err := machine.Load(t.Context(), f.d.Logger, config)
	require.NoError(t, err)
	advanced, advanceErr := runtime.Advance(t.Context(), input.RawData, machine.Hash(before), false)
	finalRoot, hashErr := runtime.Hash(t.Context())
	require.NoError(t, errors.Join(advanceErr, hashErr, runtime.Close()))
	require.Equal(t, machine.CompletionStatusAccepted, advanced.Status)
	final := common.Hash(finalRoot)
	f.end = final
	input.MachineHash = &final
	f.path.app.TemplateHash, f.path.app.TemplateURI = before, path
	f.path.app.ExecutionParameters = config.ExecutionParameters
	f.path.epoch.InputIndexUpperBound = 1
	child := f.batch.Tournament
	child.InitialHash = before
	owner := new(machine.PrivateReplay)
	f.d.disputeReplay = &disputeReplay{
		inputs: childProgressInput{input},
		loader: anvilTemplateLoader{snapshot.NewPrivateLoader(nil, "", f.d.Logger, owner)},
		logger: f.d.Logger,
	}
	work := childCollectionWork{path: f.path, child: child, final: final, key: f.key,
		closes: child.StartInstant + child.Allowance}
	work.writeNotice = newChildWriteNotice(work)
	return f, work, owner
}

type childProgressInput struct{ input *model.Input }

func (i childProgressInput) GetInput(_ context.Context, _ string, _ uint64) (*model.Input, error) {
	return i.input, nil
}

type childProgressProbe struct {
	repository.ChildAttemptRepository
	snapshot repository.ChildAttemptSnapshot
	calls    [][]repository.ChildPeriodChunk
	sessions []repository.ChildSession
	durable  []repository.ChildPeriodChunk
	flush    func(context.Context, []repository.ChildPeriodChunk) error
	mark     func(repository.ChildAttemptCheck) error
	marks    int
}

func (p *childProgressProbe) GetChildAttempt(
	context.Context, repository.ChildOpeningKey, repository.ChildFacts,
) (repository.ChildAttemptSnapshot, error) {
	return p.snapshot, nil
}

func (p *childProgressProbe) StoreChildProgress(
	ctx context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts, number int32, session repository.ChildSession,
	chunks []repository.ChildPeriodChunk, _ int32,
) (int32, error) {
	p.calls = append(p.calls, append([]repository.ChildPeriodChunk(nil), chunks...))
	p.sessions = append(p.sessions, session)
	if p.flush != nil {
		if err := p.flush(ctx, chunks); err != nil {
			return 0, err
		}
	}
	p.durable = append(p.durable, chunks...)
	if number == 0 {
		number = 1
	}
	return number, nil
}

func (p *childProgressProbe) MarkChildAttemptFailed(
	_ context.Context, _ repository.ChildOpeningKey, _ repository.ChildFacts, actual int32, _ *repository.ChildSession,
	check repository.ChildAttemptCheck, _ int32, _ int,
) (int32, repository.ChildAttemptCheck, error) {
	p.marks++
	if p.mark != nil {
		if err := p.mark(check); err != nil {
			return 0, repository.ChildCheckNone, err
		}
	}
	return actual, check, nil
}
