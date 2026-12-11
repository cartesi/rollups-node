// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestDisputeSamplesMatchIndependentPeriodicExecution(t *testing.T) {
	path := storeAutomaticYieldProgram(t, 20, 0x7f, 7, 3)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", 2*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, oracle.ShutdownServer())
		oracle.Delete()
	})
	require.NoError(t, oracle.Load(path, ""))
	before, err := oracle.GetRootHash()
	require.NoError(t, err)
	input := []byte("disputed sample")
	require.NoError(t, oracle.SendCmioResponse(uint16(AdvanceStateRequest), input, &before))
	start, err := oracle.ReadReg(emulator.REG_MCYCLE)
	require.NoError(t, err)
	const log2Period = 18
	period := uint64(1 << log2Period)
	want := make([]Hash, 4)
	for i := range want {
		target := start + uint64(i+1)*period
		for {
			reason, err := oracle.Run(target)
			require.NoError(t, err)
			if reason == emulator.BreakReasonReachedTargetMcycle || reason == emulator.BreakReasonYieldedManually {
				break
			}
			require.Equal(t, emulator.BreakReasonYieldedAutomatically, reason)
		}
		want[i], err = oracle.GetRootHash()
		require.NoError(t, err)
	}
	require.NotEqual(t, want[0], want[1], "the oracle crossed active samples")

	runtime, err := Load(ctx, log, DefaultConfig(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	got, err := ReadDisputeSamples(ctx, runtime, input, before, 0, log2Period, 2)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestDisputePeriodMatchesNativeCycleAndClosingWitness(t *testing.T) {
	path := storeAutomaticYieldProgram(t, 20, 0x7f, 7, 3)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	input := []byte("period opening")
	load := func() Machine {
		runtime, err := Load(t.Context(), log, DefaultConfig(path))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, runtime.Close()) })
		return runtime
	}
	oracle := load()
	before, err := oracle.Hash(t.Context())
	require.NoError(t, err)
	want, err := ReadDisputeSamples(t.Context(), oracle, input, before, 0, 0, 0)
	require.NoError(t, err)

	runtime := load()
	tail, err := ReadDisputeRevertTail(t.Context(), runtime, before)
	require.NoError(t, err)
	rejected, err := PositionDisputeMachine(t.Context(), runtime, before, input, 0, 0)
	require.NoError(t, err)
	require.False(t, rejected)
	runs, end, err := CollectDisputePeriodRoots(t.Context(), runtime, 1, 20, before, tail)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, uint64(1), runs[0].Count)
	require.Equal(t, want[0], end)

	closer := load()
	rejected, err = PositionDisputeMachine(t.Context(), closer, before, input, 0, (1<<20)-1)
	require.NoError(t, err)
	require.False(t, rejected)
	atClosing, err := closer.Hash(t.Context())
	require.NoError(t, err)
	proof, err := BuildDisputeWitness(t.Context(), closer, DisputeTransition{
		Before: atClosing, After: want[0], Closing: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, proof)
}
