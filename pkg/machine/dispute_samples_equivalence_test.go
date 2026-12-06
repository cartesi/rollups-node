// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestDisputeSamplesMatchSDKOffsetCollection(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		offset, period       uint64
		height               int32
		increment, start     uint64
		automaticAt, fixedAt uint64
		fixedWord            uint64
		padding              int
	}{
		{name: "offset_zero", period: 2, height: 2, increment: 7},
		{name: "yield_on_step", offset: 1, period: 2, height: 2, increment: 7, automaticAt: 7},
		{name: "yield_at_bundle_start", offset: 1, period: 2, height: 2, increment: 7, automaticAt: 16},
		{name: "accepted_at_bundle_start", offset: 1, period: 2, height: 2, increment: 7, fixedAt: 16,
			fixedWord: disputeTestManualYield(emulator.ManualYieldReasonAccepted)},
		{name: "rejected_before_bundle", offset: 1, period: 2, height: 2, increment: 7, fixedAt: 10, padding: 4,
			fixedWord: disputeTestManualYield(emulator.ManualYieldReasonRejected)},
		{name: "rejected_at_bundle_start", offset: 1, period: 2, height: 2, increment: 7, fixedAt: 16, padding: 4,
			fixedWord: disputeTestManualYield(emulator.ManualYieldReasonRejected)},
		{name: "rejected_in_bundle", offset: 1, period: 2, height: 2, increment: 7, fixedAt: 22, padding: 3,
			fixedWord: disputeTestManualYield(emulator.ManualYieldReasonRejected)},
		{name: "manual_exception", offset: 1, period: 2, height: 2, increment: 7, fixedAt: 12,
			fixedWord: disputeTestManualYield(emulator.ManualYieldReasonException)},
		{name: "halt_with_large_offset", offset: 1 << 62, period: 2, height: 2, increment: 7, fixedAt: 12, fixedWord: 1},
		{name: "saturated_offset_and_target", offset: 1 << 62, period: 2, height: 2, increment: 7, start: math.MaxUint64 - 31},
		{name: "canonical_table", offset: 1, period: 18, height: 6, increment: (1 << 22) + 3, automaticAt: 16},
		{name: "root_log2step_30", offset: 1, period: 10, height: 14, increment: (1 << 22) + 3, automaticAt: 16},
		{name: "root_log2step_29", offset: 1, period: 9, height: 15, increment: (1 << 22) + 3, automaticAt: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := storeDisputeSamplingProgram(t, tc.start, tc.automaticAt, tc.fixedAt, tc.fixedWord)
			cfg := DefaultConfig(path)
			cfg.ExecutionParameters.AdvanceIncCycles = tc.increment
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			runtime, err := Load(t.Context(), log, cfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, runtime.Close()) })
			before, err := runtime.Hash(t.Context())
			require.NoError(t, err)

			// Keep the stepped Go reference independent of the native offset.
			oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", 5*time.Second)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, oracle.ShutdownServer())
				oracle.Delete()
			})
			require.NoError(t, oracle.Load(path, ""))
			input := []byte("disputed sample")
			require.NoError(t, oracle.SendCmioResponse(uint16(AdvanceStateRequest), input, &before))
			positionDisputeSampleReference(t, oracle, tc.offset, tc.period, tc.height, tc.increment)
			raw, err := oracle.CollectMCycleBundle(0, tc.period, tc.height)
			require.NoError(t, err)
			var encoded []string
			require.NoError(t, json.Unmarshal(raw, &encoded))
			require.Len(t, encoded, 1<<tc.height)
			want := make([]Hash, len(encoded))
			for i, hash := range encoded {
				require.NoError(t, decodeB64To32(&want[i], hash))
			}

			got, err := ReadDisputeSamples(t.Context(), runtime, input, before, tc.offset, tc.period, tc.height)
			require.NoError(t, err)
			require.Equal(t, want, got)
			for i := range tc.padding {
				require.Equal(t, before, got[len(got)-1-i], "rejection pads with the root before the input")
			}
			wantRoot, err := oracle.GetRootHash()
			require.NoError(t, err)
			gotRoot, err := runtime.Hash(t.Context())
			require.NoError(t, err)
			require.Equal(t, wantRoot, gotRoot)

			source := runtime.(*machineImpl).backend.(*LibCartesiBackend).inner
			for _, register := range []emulator.RegID{
				emulator.REG_MCYCLE, emulator.REG_UARCH_CYCLE, emulator.REG_PC, emulator.REG_IMCYCLEMAX,
				emulator.REG_IFLAGS_X, emulator.REG_IFLAGS_Y, emulator.REG_IFLAGS_H, emulator.REG_HTIF_TOHOST,
			} {
				want, err := oracle.ReadReg(register)
				require.NoError(t, err)
				got, err := source.ReadReg(register)
				require.NoError(t, err)
				require.Equal(t, want, got, "register %d", register)
			}
		})
	}
}

// Position the reference with bounded Run requests before sampling at offset zero.
func positionDisputeSampleReference(
	t *testing.T, oracle *emulator.RemoteMachine, offset, period uint64, height int32, increment uint64,
) {
	t.Helper()
	start, err := oracle.ReadReg(emulator.REG_MCYCLE)
	require.NoError(t, err)
	span := uint64(1) << (period + uint64(height))
	target := uint64(math.MaxUint64)
	if offset <= (math.MaxUint64-start)/span {
		target = start + offset*span
	}

	for current := start; current < target; {
		step := current + min(increment, target-current)
		reason, err := oracle.Run(step)
		require.NoError(t, err)
		switch reason { //nolint:exhaustive // Other breaks cannot establish a position.
		case emulator.BreakReasonReachedTargetMcycle:
			current = step
		case emulator.BreakReasonYieldedAutomatically:
			next, err := oracle.ReadReg(emulator.REG_MCYCLE)
			require.NoError(t, err)
			require.Greater(t, next, current)
			require.LessOrEqual(t, next, step)
			current = next
		case emulator.BreakReasonHalted, emulator.BreakReasonMcycleOverflow, emulator.BreakReasonYieldedManually:
			return
		default:
			t.Fatalf("unexpected break %s in the stepped sample reference", reason)
		}
	}
}

func storeDisputeSamplingProgram(t *testing.T, start, automaticAt, fixedAt, fixedWord uint64) string {
	t.Helper()
	const (
		ramStart = uint64(0x80000000)
		htifBase = uint64(0x40008000)
		addOne   = uint32(0x00150513) // addi a0,a0,1
		loop     = uint32(0xffdff06f) // jal zero,-4
		store20  = uint32(0x0142b023) // sd x20,0(x5)
		store21  = uint32(0x0152b023) // sd x21,0(x5)
	)
	const pageSize = 4096
	programSize := 4 * (max(automaticAt, fixedAt) + 2)
	ramLength := pageSize * ((programSize + pageSize - 1) / pageSize)
	config := fmt.Sprintf(`{"processor":{"registers":{"pc":%d,"htif":{"iyield":3}}},`+
		`"ram":{"length":%d},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, ramStart, ramLength)
	vm, err := emulator.CreateMachine(config, "", "")
	require.NoError(t, err)
	defer vm.Delete()
	words := make([]uint32, max(automaticAt, fixedAt), max(automaticAt, fixedAt)+2)
	for i := range words {
		words[i] = addOne
	}
	if automaticAt != 0 {
		words[automaticAt-1] = store20
	}
	if fixedAt != 0 {
		words[fixedAt-1] = store21
	}
	words = append(words, addOne, loop)
	program := make([]byte, 0, len(words)*4)
	for _, word := range words {
		program = binary.LittleEndian.AppendUint32(program, word)
	}
	require.NoError(t, vm.WriteMemory(ramStart, program))
	automatic := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldAutomatic)<<emulator.HtifCommandShift |
		uint64(emulator.AutomaticYieldReasonProgress)<<emulator.HtifReasonShift | 7
	require.NoError(t, vm.WriteReg(emulator.REG_X5, htifBase))
	require.NoError(t, vm.WriteReg(emulator.REG_X20, automatic))
	require.NoError(t, vm.WriteReg(emulator.REG_X21, fixedWord))
	require.NoError(t, vm.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, vm.WriteReg(emulator.REG_HTIF_TOHOST, disputeTestManualYield(emulator.ManualYieldReasonAccepted)))
	require.NoError(t, vm.WriteReg(emulator.REG_MCYCLE, start))
	path := filepath.Join(t.TempDir(), "boundary")
	require.NoError(t, vm.Store(path))
	return path
}

func disputeTestManualYield(reason emulator.CmioYieldReason) uint64 {
	word := emulator.HtifDeviceYield<<emulator.HtifDeviceShift | uint64(emulator.YieldManual)<<emulator.HtifCommandShift |
		uint64(reason)<<emulator.HtifReasonShift
	if reason == emulator.ManualYieldReasonAccepted {
		word |= HashSize
	}
	return word
}
