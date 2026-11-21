// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"fmt"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

type disputePositionBackend interface {
	disputeCycleBackend
	RunUarch(uint64) error
}

// PositionDisputeMachine advances a private input-boundary machine to a point
// inside that input's execution window. A rejected input reports that the
// caller must reopen the verified pre-input boundary and continue there.
func PositionDisputeMachine(ctx context.Context, runtime Machine, before Hash, input []byte, mcycle, ucycle uint64) (bool, error) {
	m, ok := runtime.(*machineImpl)
	if !ok {
		return false, fmt.Errorf("machine cannot reach a dispute position")
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok {
		return false, fmt.Errorf("machine backend cannot reach a dispute position")
	}
	source, ok := backend.inner.(disputePositionBackend)
	if !ok {
		return false, fmt.Errorf("machine server cannot reach a dispute position")
	}
	if input != nil {
		if err := sendDisputeInput(ctx, m, source, input, before); err != nil {
			return false, fmt.Errorf("deliver dispute input: %w", err)
		}
		reason, err := reachDisputeMCycle(ctx, m, source, mcycle)
		if err != nil {
			return false, err
		}
		if reason == emulator.BreakReasonYieldedManually {
			word, err := readDisputeRegister(ctx, m, source, emulator.REG_HTIF_TOHOST)
			if err != nil {
				return false, err
			}
			if isManualYield(word) && (word>>htifReasonShift)&0xffff == uint64(emulator.ManualYieldReasonRejected) {
				return true, nil
			}
		}
	}
	if ucycle != 0 {
		_, err := disputeWork(ctx, m, source, func() (struct{}, error) { return struct{}{}, source.RunUarch(ucycle) })
		if err != nil {
			return false, fmt.Errorf("advance to dispute uarch cycle %d: %w", ucycle, err)
		}
	}
	return false, nil
}
