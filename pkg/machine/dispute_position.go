// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

type disputePositionBackend interface {
	disputeCycleBackend
	RunUarch(uint64) error
}

func disputePositionSource(runtime Machine) (*machineImpl, disputeCycleBackend, error) {
	m, ok := runtime.(*machineImpl)
	if !ok {
		return nil, nil, fmt.Errorf("machine cannot reach a dispute position")
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok {
		return nil, nil, fmt.Errorf("machine backend cannot reach a dispute position")
	}
	source, ok := backend.inner.(disputeCycleBackend)
	if !ok {
		return nil, nil, fmt.Errorf("machine server cannot reach a dispute position")
	}
	return m, source, nil
}

// PositionDisputeMachine advances a private input-boundary machine to a point
// inside that input's execution window. A rejected input reports that the
// caller must reopen the verified pre-input boundary and continue there.
func PositionDisputeMachine(ctx context.Context, runtime Machine, before Hash, input []byte, mcycle, ucycle uint64) (bool, error) {
	m, source, err := disputePositionSource(runtime)
	if err != nil {
		return false, err
	}
	if input != nil {
		if err := sendDisputeInput(ctx, m, source, input, before); err != nil {
			return false, fmt.Errorf("deliver dispute input: %w", err)
		}
		reason, err := reachDisputeMCycle(ctx, m, source, mcycle)
		if err != nil {
			return false, err
		}
		rejected, err := disputePositionRejected(ctx, m, source, reason)
		if err != nil || rejected {
			return rejected, err
		}
	}
	if ucycle != 0 {
		uarch, ok := source.(disputePositionBackend)
		if !ok {
			return false, fmt.Errorf("machine server cannot reach a microarchitecture dispute position")
		}
		_, err := disputeWork(ctx, m, source, func() (struct{}, error) { return struct{}{}, uarch.RunUarch(ucycle) })
		if err != nil {
			return false, fmt.Errorf("advance to dispute uarch cycle %d: %w", ucycle, err)
		}
	}
	return false, nil
}

// DisputeNativePosition identifies an input's native origin and the actual cycle
// reached after positioning. A fixed point can be earlier than the requested
// logical offset. Rejected reports a rejected manual yield.
type DisputeNativePosition struct {
	Origin, Cycle uint64
	Reason        emulator.BreakReason
	Rejected      bool
}

// PositionDisputeInput delivers an input once and positions the same machine
// toward a native-cycle offset. If the target exceeds MaxUint64, Cycle stays
// at Origin. Check both the arithmetic and the observed cycle before splicing.
func PositionDisputeInput(ctx context.Context, runtime Machine, before Hash, input []byte, offset uint64) (DisputeNativePosition, error) {
	m, source, err := disputePositionSource(runtime)
	if err != nil {
		return DisputeNativePosition{}, err
	}
	if err := sendDisputeInput(ctx, m, source, input, before); err != nil {
		return DisputeNativePosition{}, fmt.Errorf("deliver dispute input: %w", err)
	}
	origin, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return DisputeNativePosition{}, err
	}
	if offset > math.MaxUint64-origin {
		return DisputeNativePosition{Origin: origin, Cycle: origin}, nil
	}
	cycle, reason, err := readReachedDisputeMCycle(ctx, m, source, origin, origin+offset)
	if err != nil {
		return DisputeNativePosition{}, err
	}
	rejected, err := disputePositionRejected(ctx, m, source, reason)
	if err != nil {
		return DisputeNativePosition{}, err
	}
	return DisputeNativePosition{Origin: origin, Cycle: cycle, Reason: reason, Rejected: rejected}, nil
}

// ReachDisputeMCycle advances an already positioned private machine toward an
// absolute native cycle. The returned register value can precede the target
// at a fixed point. The caller must check the value before resuming collection.
func ReachDisputeMCycle(ctx context.Context, runtime Machine, target uint64) (uint64, emulator.BreakReason, error) {
	m, source, err := disputePositionSource(runtime)
	if err != nil {
		return 0, 0, err
	}
	start, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return 0, 0, err
	}
	if target < start {
		return 0, 0, fmt.Errorf("dispute target cycle %d precedes current cycle %d", target, start)
	}
	return readReachedDisputeMCycle(ctx, m, source, start, target)
}

func readReachedDisputeMCycle(
	ctx context.Context, m *machineImpl, source disputeCycleBackend, start, target uint64,
) (uint64, emulator.BreakReason, error) {
	reason, err := runDisputeToMCycle(ctx, m, source, start, target)
	if err != nil {
		return 0, 0, err
	}
	if start == target {
		return start, reason, nil
	}
	cycle, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return 0, 0, err
	}
	if cycle < start || cycle > target {
		return 0, 0, fmt.Errorf("dispute cycle %d is outside the requested range [%d,%d]", cycle, start, target)
	}
	return cycle, reason, nil
}

func disputePositionRejected(
	ctx context.Context, m *machineImpl, source disputeRegisterReader, reason emulator.BreakReason,
) (bool, error) {
	if reason != emulator.BreakReasonYieldedManually {
		return false, nil
	}
	word, err := readDisputeRegister(ctx, m, source, emulator.REG_HTIF_TOHOST)
	if err != nil {
		return false, err
	}
	return isManualYield(word) && (word>>htifReasonShift)&0xffff == uint64(emulator.ManualYieldReasonRejected), nil
}
