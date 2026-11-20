// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"bytes"
	"math"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestOversizedAutomaticYieldsFixture(t *testing.T) {
	for _, mode := range []string{fixtureMatchRoot, fixtureMismatchRoot} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "machine")
			require.NoError(t, runOversizedAutomaticYields([]string{"--root", mode, outputsRootOutputFlag, path}))
			machine, err := emulator.CreateMachine(`{"ram":{"length":1048576}}`, "", "")
			require.NoError(t, err)
			t.Cleanup(machine.Delete)
			require.NoError(t, machine.Destroy())
			require.NoError(t, machine.Load(path, ""))
			require.NoError(t, requireAcceptedYield(machine))
			require.NoError(t, sendAdvanceAndRun(machine, emulator.BreakReasonYieldedAutomatically))
			for _, yield := range []struct {
				reason uint64
				length uint64
				prefix string
			}{
				{uint64(emulator.AutomaticYieldReasonOutput), 8, "before!!"},
				{uint64(emulator.AutomaticYieldReasonOutput), 2_097_159, "oversize"},
				{uint64(emulator.AutomaticYieldReasonReport), 2_097_163, "report!!"},
				{uint64(emulator.AutomaticYieldReasonOutput), 8, "after!!!"},
			} {
				reason, err := machine.ReadReg(emulator.REG_HTIF_TOHOST_REASON)
				require.NoError(t, err)
				require.Equal(t, yield.reason, reason)
				length, err := machine.ReadReg(emulator.REG_HTIF_TOHOST_DATA)
				require.NoError(t, err)
				require.Equal(t, yield.length, length)
				want := make([]byte, min(yield.length, 2_097_152))
				copy(want, yield.prefix)
				if yield.length > uint64(len(want)) {
					copy(want[len(want)-3:], []byte{0x9d, 0xe7, 0x51})
				}
				payload, err := machine.ReadMemory(txBufferStart, uint64(len(want)))
				require.NoError(t, err)
				require.True(t, bytes.Equal(want, payload), "unexpected TX bytes after %q", yield.prefix)
				result, err := machine.Run(math.MaxUint64)
				require.NoError(t, err)
				if yield.prefix == "after!!!" {
					require.Equal(t, emulator.BreakReasonYieldedManually, result)
				} else {
					require.Equal(t, emulator.BreakReasonYieldedAutomatically, result)
				}
			}
			command, reason, root, err := machine.ReceiveCmioRequest()
			require.NoError(t, err)
			require.Equal(t, uint8(emulator.YieldManual), command)
			require.Equal(t, uint16(emulator.ManualYieldReasonAccepted), reason)
			wantRoot := oversizedFixtureRoot()
			if mode == fixtureMismatchRoot {
				wantRoot[0] ^= 1
			}
			require.Equal(t, wantRoot[:], root)
		})
	}
}
