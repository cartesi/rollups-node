// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"io"
	"log/slog"
	"math"
	"testing"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestReachDisputeMCycleReadsActualCycleAfterReachedTarget(t *testing.T) {
	source := &positionSource{
		cycle:       math.MaxUint64 - 4,
		breakReason: emulator.BreakReasonReachedTargetMcycle,
	}
	runtime := positionMachine(source)

	// A reached-target reply without corresponding machine progress does
	// not authenticate the splice. The read must expose the actual cycle.
	actual, reason, err := ReachDisputeMCycle(t.Context(), runtime, math.MaxUint64)
	require.NoError(t, err)
	require.Equal(t, emulator.BreakReasonReachedTargetMcycle, reason)
	require.Equal(t, uint64(math.MaxUint64-4), actual)
	require.Equal(t, []uint64{math.MaxUint64 - 1, math.MaxUint64}, source.targets)

	source.targets = nil
	_, _, err = ReachDisputeMCycle(t.Context(), runtime, math.MaxUint64-5)
	require.ErrorContains(t, err, "precedes current cycle")
	require.Empty(t, source.targets)

	overflow, err := PositionDisputeInput(t.Context(), runtime, Hash{}, []byte{1}, 5)
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxUint64-4), overflow.Origin)
	require.Equal(t, overflow.Origin, overflow.Cycle)
	require.Empty(t, source.targets, "an unrepresentable native target cannot start a saturated Run")
}

func TestReachDisputeMCycleUsesNativeOriginAndReportsEarlyFixedPoint(t *testing.T) {
	const origin, automaticAt, rejectedAt = 17, 7, 18
	path := storeDisputeSamplingProgram(t, origin, automaticAt, rejectedAt,
		disputeTestManualYield(emulator.ManualYieldReasonRejected))
	runtime, err := Load(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	before, err := runtime.Hash(t.Context())
	require.NoError(t, err)

	got, err := PositionDisputeInput(t.Context(), runtime, before, []byte("disputed input"), automaticAt)
	require.NoError(t, err)
	require.Equal(t, uint64(origin), got.Origin)
	require.Equal(t, uint64(origin+automaticAt), got.Cycle)
	require.False(t, got.Rejected)

	actual, reason, err := ReachDisputeMCycle(t.Context(), runtime, origin+automaticAt+1)
	require.NoError(t, err)
	require.Equal(t, uint64(origin+automaticAt+1), actual)
	require.Equal(t, emulator.BreakReasonReachedTargetMcycle, reason)

	actual, reason, err = ReachDisputeMCycle(t.Context(), runtime, origin+rejectedAt+5)
	require.NoError(t, err)
	require.Equal(t, uint64(origin+rejectedAt), actual)
	require.Equal(t, emulator.BreakReasonYieldedManually, reason)
}
