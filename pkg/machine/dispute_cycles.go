// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

type disputeCycleBackend interface {
	disputeRegisterReader
	SendCmioResponse(uint16, []byte, *emulator.Hash) error
	Run(uint64) (emulator.BreakReason, error)
}

// sendDisputeInput is a control request, but it writes the input into the
// machine, so the next root read pays the hash of those pages.
func sendDisputeInput(ctx context.Context, m *machineImpl, source disputeCycleBackend, input []byte, before Hash) error {
	m.hashDebt = true
	_, err := disputeControl(ctx, m, source, func() (struct{}, error) {
		return struct{}{}, source.SendCmioResponse(uint16(AdvanceStateRequest), input, &before)
	})
	return err
}

// reachDisputeMCycle stops at the requested cycle or the first fixed point.
func reachDisputeMCycle(
	ctx context.Context, m *machineImpl, source disputeCycleBackend, distance uint64,
) (emulator.BreakReason, error) {
	start, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return 0, err
	}
	target := start + min(distance, math.MaxUint64-start)
	return runDisputeToMCycle(ctx, m, source, start, target)
}

// runDisputeToMCycle advances toward an absolute native cycle.
// Each run request covers at most advance_inc_cycles and has no time limit.
func runDisputeToMCycle(
	ctx context.Context, m *machineImpl, source disputeCycleBackend, start, target uint64,
) (emulator.BreakReason, error) {
	increment := m.params.AdvanceIncCycles
	if increment == 0 {
		return 0, fmt.Errorf("advance_inc_cycles must be greater than 0 for dispute positioning")
	}
	for current := start; current < target; {
		step := current + min(increment, target-current)
		reason, err := disputeWork(ctx, m, source, func() (emulator.BreakReason, error) { return source.Run(step) })
		if err != nil {
			return 0, err
		}
		switch reason { //nolint:exhaustive // Unrecognized breaks cannot establish a position.
		case emulator.BreakReasonReachedTargetMcycle:
			current = step
		case emulator.BreakReasonHalted, emulator.BreakReasonMcycleOverflow, emulator.BreakReasonYieldedManually:
			return reason, nil
		case emulator.BreakReasonYieldedAutomatically:
			next, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
			if err != nil {
				return 0, err
			}
			if next <= current || next > step {
				return 0, fmt.Errorf("automatic yield did not advance within dispute step ending at cycle %d", step)
			}
			current = next
		default:
			return 0, fmt.Errorf("unexpected break reason %s before dispute position", reason)
		}
	}
	return emulator.BreakReasonReachedTargetMcycle, nil
}
