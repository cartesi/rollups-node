// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type anvilTemplateLoader struct{ *snapshot.Loader }

func (anvilTemplateLoader) LoadNearest(context.Context, *model.Application, string, uint64, uint64) (machine.Machine, uint64, error) {
	return nil, 0, snapshot.ErrNoBoundary
}

func storeDisputeAnvilMachine(t *testing.T, reason emulator.CmioYieldReason, start uint64) (string, common.Hash) {
	t.Helper()
	return storeDisputeMachineProgram(t, reason, start, 0)
}

func storeDisputeActiveLoopMachine(t *testing.T, reason emulator.CmioYieldReason, start uint64, iterations uint32) (string, common.Hash) {
	t.Helper()
	require.Positive(t, iterations)
	require.LessOrEqual(t, iterations, uint32(0x7ff))
	return storeDisputeMachineProgram(t, reason, start, iterations)
}

func storeDisputeMachineProgram(t *testing.T, reason emulator.CmioYieldReason, start uint64, iterations uint32) (string, common.Hash) {
	t.Helper()
	config := `{"processor":{"registers":{"pc":2147483648,"htif":{"iyield":3}}},"ram":{"length":4096},` +
		`"cmio":{"rx_buffer":{},"tx_buffer":{}}}`
	vm, err := emulator.CreateMachine(config, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vm.Destroy()); vm.Delete() })
	accepted := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 | 32
	// Delivering an input resumes these instructions and publishes a
	// manual yield through the HTIF register. An optional loop keeps native
	// execution active before the yield.
	var words []uint32
	dataOffset := 24
	if iterations > 0 {
		words = []uint32{
			(iterations << 20) | (28 << 7) | 0x13, // addi x28, x0, iterations
			0xfffe0e13,                            // addi x28, x28, -1
			0xfe0e1ee3,                            // bne x28, x0, -4
			0x400082b7,                            // lui t0, 0x40008
			0x00000317,                            // auipc t1, 0
			0x01833383,                            // ld t2, 24(t1)
			0x0072b023,                            // sd t2, 0(t0)
			0x0000006f,                            // j .
		}
		dataOffset = 40
	} else {
		words = []uint32{0x400082b7, 0x00000317, 0x01433383, 0x0072b023, 0x0000006f}
	}
	program := make([]byte, dataOffset+8)
	for i, word := range words {
		binary.LittleEndian.PutUint32(program[4*i:], word)
	}
	yield := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 | uint64(reason)<<32
	if reason == emulator.ManualYieldReasonAccepted {
		yield |= 32
	}
	binary.LittleEndian.PutUint64(program[dataOffset:], yield)
	require.NoError(t, vm.WriteMemory(0x80000000, program))
	require.NoError(t, vm.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, vm.WriteReg(emulator.REG_HTIF_TOHOST, accepted))
	require.NoError(t, vm.WriteReg(emulator.REG_MCYCLE, start))
	initial, err := vm.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "boundary")
	require.NoError(t, vm.Store(path))
	return path, common.Hash(initial)
}
