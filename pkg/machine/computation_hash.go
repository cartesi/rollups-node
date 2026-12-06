// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import "github.com/cartesi/rollups-node/internal/model"

const (
	// Log2MaxUarchCyclesPerMCycle is the emulator's
	// CM_ROLLUP_LOG2_MAX_UARCH_CYCLES_PER_MCYCLE; the Go name omits the C
	// ROLLUP_ prefix. The DAVE 3.0-alpha node calls the same dimension
	// LOG2_UARCH_SPAN_TO_BARCH.
	Log2MaxUarchCyclesPerMCycle uint64 = model.Log2MaxUarchCyclesPerMCycle

	// Log2MaxMCyclesPerAdvanceState is emulator 0.21's
	// CM_ROLLUP_LOG2_MAX_MCYCLES_PER_ADVANCE_STATE; the Go name omits the C
	// ROLLUP_ prefix. The DAVE 3.0-alpha node calls the same dimension
	// LOG2_BARCH_SPAN_TO_INPUT. Keep it aliased to the model definition so
	// the machine endpoint and computation-hash dimensions cannot diverge.
	Log2MaxMCyclesPerAdvanceState uint64 = model.Log2MaxExecutionCycles

	// Log2MaxAdvanceStatesPerEpoch is emulator 0.21's
	// CM_ROLLUP_LOG2_MAX_ADVANCE_STATES_PER_EPOCH; the Go name omits the C
	// ROLLUP_ prefix. The DAVE 3.0-alpha node calls the same dimension
	// LOG2_INPUT_SPAN_TO_EPOCH.
	Log2MaxAdvanceStatesPerEpoch uint64 = model.Log2MaxAdvanceStatesPerEpoch

	// Log2UarchCyclesPerAdvanceState is the full advance-state window expressed
	// in uarch cycles. The DAVE 3.0-alpha node calls it
	// LOG2_UARCH_SPAN_TO_INPUT.
	Log2UarchCyclesPerAdvanceState uint64 = Log2MaxMCyclesPerAdvanceState + Log2MaxUarchCyclesPerMCycle // 68

	// MaxUarchCycle is emulator 0.21's UARCH_CYCLE_MAX. The DAVE 3.0-alpha
	// node calls the same maximum coordinate UARCH_SPAN_TO_BARCH.
	MaxUarchCycle uint64 = (1 << Log2MaxUarchCyclesPerMCycle) - 1

	// MaxMCycleDeltaPerAdvanceState is the largest endpoint delta in one
	// advance-state execution window, not its 2^48-cycle cardinality. The DAVE
	// 3.0-alpha node calls it BARCH_SPAN_TO_INPUT.
	MaxMCycleDeltaPerAdvanceState uint64 = model.MaxExecutionCycleSpan

	// MaxAdvanceStateIndexPerEpoch is the largest zero-based input-slot index.
	// The DAVE 3.0-alpha node calls it INPUT_SPAN_TO_EPOCH.
	MaxAdvanceStateIndexPerEpoch uint64 = model.MaxAdvanceStatesPerEpoch - 1

	// MaxAdvanceStatesPerEpoch is the number of input slots reserved by the
	// emulator computation-hash tree. DAVE derives it as
	// INPUT_SPAN_TO_EPOCH + 1.
	MaxAdvanceStatesPerEpoch uint64 = model.MaxAdvanceStatesPerEpoch

	// Each advance collection call spans at most 2^8 sampling periods. It can also
	// collect a fixed-point sample at its endpoint. This bounds per-call
	// hashing work but does not guarantee completion within its deadline.
	log2SamplesPerCollection uint64 = 8
)

// prtAdvanceCycleIncrement caps the configured increment at one collection span.
func prtAdvanceCycleIncrement(increment, period uint64) uint64 {
	// Compare before shifting so a large sampling period cannot overflow.
	if period > increment>>log2SamplesPerCollection {
		return increment
	}
	return period << log2SamplesPerCollection
}
