// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"testing"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestFiniteLoopAcceptsEachInputAfterItsIterations(t *testing.T) {
	const iterations = 1000
	machine, err := createFiniteLoopMachine(iterations)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, machine.Destroy()); machine.Delete() })

	for range 2 {
		before, err := machine.ReadReg(emulator.REG_MCYCLE)
		require.NoError(t, err)
		require.NoError(t, sendAdvanceAndRun(machine, emulator.BreakReasonYieldedManually))
		require.NoError(t, requireAcceptedYield(machine))
		after, err := machine.ReadReg(emulator.REG_MCYCLE)
		require.NoError(t, err)
		// Two instructions for each iteration, plus the fixed instructions.
		require.GreaterOrEqual(t, after-before, uint64(2*iterations))
		require.Less(t, after-before, uint64(2*iterations+32))
	}
}

func TestFiniteLoopRequiresIterations(t *testing.T) {
	require.ErrorContains(t, runFiniteLoop([]string{"--output", t.TempDir() + "/guest"}), "positive --iterations")
}
