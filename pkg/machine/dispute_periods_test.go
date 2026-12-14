// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

const (
	collectRootsCall = "collect roots"
	readCycleCall    = "read cycle"
	readRootCall     = "read root"
)

func TestCollectDisputePeriodRootsResumesAfterAutomaticYield(t *testing.T) {
	const (
		chunk      = 64
		yieldCycle = chunk
		count      = chunk + 1
		height     = 20
		timeout    = 2 * time.Second
	)
	path := storeAutomaticYieldProgram(t, yieldCycle, uint16(emulator.AutomaticYieldReasonReport), 7, 3)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	input := []byte("disputed input")
	openAt := func(t *testing.T, start uint64) (Machine, Hash, emulator.RevertUarchTail) {
		t.Helper()
		runtime, err := Load(t.Context(), log, DefaultConfig(path))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		before, err := runtime.Hash(t.Context())
		require.NoError(t, err)
		tail, err := ReadDisputeRevertTail(t.Context(), runtime, before)
		require.NoError(t, err)
		rejected, err := PositionDisputeMachine(t.Context(), runtime, before, input, start, 0)
		require.NoError(t, err)
		require.False(t, rejected)
		return runtime, before, tail
	}

	// Use one-cycle SDK calls to check the root on each side of the resume.
	// The native Run oracle below checks the final state without collection.
	oracleRuntime, _, oracleTail := openAt(t, yieldCycle-1)
	oracleMachine, oracleSource, err := disputePeriodSource(oracleRuntime)
	require.NoError(t, err)
	oracleCtx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	var wantAtYield [2]DisputePeriodRun
	for i := range wantAtYield {
		target := uint64(yieldCycle) + uint64(i)
		period, err := readDisputePeriods(oracleCtx, oracleMachine, oracleSource, target, height, oracleTail)
		require.NoError(t, err)
		require.Equal(t, []uint64{0, 2}, period.Offsets)
		require.NoError(t, decodeB64To32(&wantAtYield[i].Root, period.Hashes[1]))
		wantAtYield[i].Count = 1
	}
	require.NotEqual(t, wantAtYield[0], wantAtYield[1])

	for _, test := range []struct {
		name         string
		cycleInChunk uint64
	}{
		{name: "first", cycleInChunk: 1},
		{name: "middle", cycleInChunk: chunk / 2},
		{name: "last", cycleInChunk: chunk},
	} {
		t.Run(test.name, func(t *testing.T) {
			start := yieldCycle - test.cycleInChunk
			target := start + count
			runtime, before, tail := openAt(t, start)

			native := collectorBackend(t, path)
			require.NoError(t, native.SendCmioResponse(uint16(AdvanceStateRequest), input, &before, timeout))
			reason, err := native.Run(target, timeout)
			require.NoError(t, err)
			require.Equal(t, YieldedAutomatically, reason)
			cycle, err := native.ReadMCycle(timeout)
			require.NoError(t, err)
			require.Equal(t, uint64(yieldCycle), cycle)
			reason, err = native.Run(target, timeout)
			require.NoError(t, err)
			require.Equal(t, ReachedTargetMcycle, reason)
			cycle, err = native.ReadMCycle(timeout)
			require.NoError(t, err)
			require.Equal(t, target, cycle)
			wantEnd, err := native.GetRootHash(timeout)
			require.NoError(t, err)

			runs, end, err := CollectDisputePeriodRoots(t.Context(), runtime, count, height, before, tail)
			require.NoError(t, err)
			require.Equal(t, wantEnd, end)
			require.Len(t, runs, count)
			for i, run := range runs {
				require.Equal(t, uint64(1), run.Count, "period %d", i+1)
			}
			yieldIndex := test.cycleInChunk - 1
			require.Equal(t, wantAtYield[:], runs[yieldIndex:yieldIndex+2])
		})
	}
}

const testDisputeReachedTarget = "reached_target_mcycle"

func TestCollectDisputePeriodRootsCapsEachRPCAt64Cycles(t *testing.T) {
	source := &timedDisputePeriodSource{cycle: 19}
	const count = 130
	runs, end, err := CollectDisputePeriodRoots(t.Context(), timedDisputeMachine(source), count, 20, Hash{}, nil)
	require.NoError(t, err)
	require.Len(t, runs, count)
	require.Equal(t, Hash{1}, end)
	require.Equal(t, []uint64{83, 147, 149}, source.targets)
}

func TestCollectDisputePeriodChunkBoundsShiftedGrid(t *testing.T) {
	source := &timedDisputePeriodSource{cycle: 19, automaticAt: 82}
	const count = 65
	for range 2 {
		chunk, err := CollectDisputePeriodChunk(t.Context(), timedDisputeMachine(source), count, 20, Hash{}, nil)
		require.NoError(t, err)
		require.Len(t, chunk.Runs, count)
		require.Nil(t, chunk.FixedRoot)
	}
	require.Equal(t, []uint64{83, 84, 148, 149}, source.targets)
}

// A register read gets fast_deadline. The collection and the root read
// after it have no limit: the double holds each of them 400 s, longer than
// any control limit, and both finish.
func TestCollectDisputePeriodRootsLimitsOnlyControlRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &timedDisputePeriodSource{delay: time.Second, collectDelay: 400 * time.Second, rootDelay: 400 * time.Second}
		start := time.Now()

		runs, end, err := CollectDisputePeriodRoots(t.Context(), timedDisputeMachine(source), 1, 20, Hash{}, nil)
		require.NoError(t, err)
		require.Equal(t, []DisputePeriodRun{{Count: 1}}, runs)
		require.Equal(t, Hash{1}, end)
		require.Equal(t, 802*time.Second, time.Since(start))
		require.Equal(t, []string{readCycleCall, collectRootsCall, readCycleCall, readRootCall}, source.calls)
		require.Equal(t, []int64{5_000, -1, 5_000, -1}, source.timeouts)
	})
}

// The end root of the collection pays the hash debt, so the next root read
// starts at a clean boundary and uses load_deadline.
func TestCollectDisputePeriodRootsLeavesACleanBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &timedDisputePeriodSource{delay: time.Second}
		machine := timedDisputeMachine(source)
		_, _, err := CollectDisputePeriodRoots(t.Context(), machine, 1, 20, Hash{}, nil)
		require.NoError(t, err)
		_, err = machine.Hash(t.Context())
		require.NoError(t, err)
		require.Equal(t, []int64{5_000, -1, 5_000, -1, 300_000}, source.timeouts)
	})
}

func TestCollectDisputePeriodRootsStopsAfterTimedOutControlRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &timedDisputePeriodSource{delay: 6 * time.Second}

		_, _, err := CollectDisputePeriodRoots(t.Context(), timedDisputeMachine(source), 1, 20, Hash{}, nil)
		require.ErrorIs(t, err, ErrDeadlineExceeded)
		require.ErrorIs(t, err, testDisputeRPCTimeout)
		require.Equal(t, []string{readCycleCall}, source.calls)
	})
}

// A deadline of the parent context does not shorten a dispute request: each
// request keeps the limit of its class. The collection stops on the expired
// context after the request that was running ends. In production, the end of
// the context also kills the private process (PrivateReplay.start).
func TestCollectDisputePeriodRootsKeepsLimitsUnderParentDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &timedDisputePeriodSource{delay: 500 * time.Millisecond}
		ctx, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
		defer cancel()
		start := time.Now()

		_, _, err := CollectDisputePeriodRoots(ctx, timedDisputeMachine(source), 1, 20, Hash{}, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrDeadlineExceeded, "no request reached its own limit")
		require.Equal(t, []string{readCycleCall, collectRootsCall}, source.calls)
		require.Equal(t, []int64{5_000, -1}, source.timeouts)
		require.Equal(t, time.Second, time.Since(start), "the collection request is not cut at the deadline")
	})
}

func timedDisputeMachine(source *timedDisputePeriodSource) Machine {
	return &machineImpl{
		backend: &LibCartesiBackend{inner: source},
		params:  model.ExecutionParameters{FastDeadline: 5 * time.Second, LoadDeadline: 300 * time.Second},
		dispute: true,
	}
}

type timedDisputePeriodSource struct {
	RemoteMachineInterface
	// delay applies to each request; collectDelay and rootDelay replace it.
	delay, collectDelay, rootDelay time.Duration
	timeout                        time.Duration
	cycle, automaticAt             uint64
	calls                          []string
	targets                        []uint64
	timeouts                       []int64
}

func (s *timedDisputePeriodSource) SetTimeout(milliseconds int64) error {
	s.timeouts = append(s.timeouts, milliseconds)
	s.timeout = time.Duration(milliseconds) * time.Millisecond
	if milliseconds < 0 {
		s.timeout = noTimeLimit
	}
	return nil
}

func (s *timedDisputePeriodSource) ReadReg(emulator.RegID) (uint64, error) {
	return s.cycle, s.run(readCycleCall, s.delay)
}

func (s *timedDisputePeriodSource) CollectUarchCycleRootHashes(
	target uint64, _ int32, _ emulator.RevertUarchTail,
) ([]byte, error) {
	delay := s.delay
	if s.collectDelay > 0 {
		delay = s.collectDelay
	}
	if err := s.run(collectRootsCall, delay); err != nil {
		return nil, err
	}
	s.targets = append(s.targets, target)
	reached, reason := target, testDisputeReachedTarget
	if s.cycle < s.automaticAt && s.automaticAt <= target {
		reached, reason = s.automaticAt, "yielded_automatically"
	}
	periods := reached - s.cycle
	s.cycle = reached
	reply := disputePeriods{
		Hashes:      make([]string, 2*periods),
		Offsets:     make([]uint64, periods+1),
		BreakReason: reason,
	}
	for i := range reply.Hashes {
		reply.Hashes[i] = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	}
	for i := range periods {
		reply.Offsets[i+1] = 2 * (i + 1)
	}
	return json.Marshal(reply)
}

func (s *timedDisputePeriodSource) GetRootHash() (emulator.Hash, error) {
	delay := s.delay
	if s.rootDelay > 0 {
		delay = s.rootDelay
	}
	return Hash{1}, s.run(readRootCall, delay)
}

func (s *timedDisputePeriodSource) run(name string, delay time.Duration) error {
	s.calls = append(s.calls, name)
	time.Sleep(min(delay, s.timeout))
	if delay >= s.timeout {
		return testDisputeRPCTimeout
	}
	return nil
}
