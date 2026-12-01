// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

type disputePeriodBackend interface {
	disputeRegisterReader
	GetRootHash() (emulator.Hash, error)
	CollectUarchCycleRootHashes(uint64, int32, emulator.RevertUarchTail) ([]byte, error)
}

const (
	disputeManualYield   = "yielded_manually"
	disputePeriodRPCSpan = uint64(64)
)

type disputePeriods struct {
	Hashes      []string `json:"hashes"`
	Offsets     []uint64 `json:"mcycle_hash_offsets"`
	BreakReason string   `json:"break_reason"`
}

type DisputePeriodRun struct {
	Root  Hash
	Count uint64
}

func disputePeriodSource(runtime Machine) (*machineImpl, disputePeriodBackend, error) {
	m, ok := runtime.(*machineImpl)
	if !ok {
		return nil, nil, fmt.Errorf("machine cannot collect dispute periods")
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok {
		return nil, nil, fmt.Errorf("machine backend cannot collect dispute periods")
	}
	source, ok := backend.inner.(disputePeriodBackend)
	if !ok {
		return nil, nil, fmt.Errorf("machine server cannot collect dispute periods")
	}
	return m, source, nil
}

// ReadDisputeRevertTail records the idle period at a verified input boundary.
// The root remains unchanged, so the same private machine can next run the input.
func ReadDisputeRevertTail(ctx context.Context, runtime Machine, before Hash) (emulator.RevertUarchTail, error) {
	m, source, err := disputePeriodSource(runtime)
	if err != nil {
		return nil, err
	}
	cycle, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return nil, err
	}
	// The collection runs the microarchitecture over one no-op cycle.
	periods, err := readDisputePeriods(ctx, m, source, cycle, 0, nil)
	if err != nil {
		return nil, err
	}
	if len(periods.Offsets) != 2 || len(periods.Hashes) < 2 {
		return nil, fmt.Errorf("dispute revert boundary is missing its idle period")
	}
	var last Hash
	if err := decodeB64To32(&last, periods.Hashes[len(periods.Hashes)-1]); err != nil {
		return nil, err
	}
	actual, err := disputeRoot(ctx, m, source, source.GetRootHash)
	if err != nil {
		return nil, err
	}
	if last != before || actual != before {
		return nil, fmt.Errorf("dispute revert tail does not preserve its boundary")
	}
	return json.Marshal(periods.Hashes)
}

// CollectDisputePeriodRoots consumes a positioned private machine. It emits
// one root per active native cycle and one run for the remaining idle cycles.
// The RPC span is independent of the 1,024 hashes in each stored child chunk.
func CollectDisputePeriodRoots(
	ctx context.Context, runtime Machine, count uint64, height int32, before Hash, tail emulator.RevertUarchTail,
) ([]DisputePeriodRun, Hash, error) {
	chunk, err := CollectDisputePeriodChunk(ctx, runtime, count, height, before, tail)
	return chunk.Runs, chunk.End, err
}

// DisputePeriodChunk describes the requested period roots and the canonical
// state at their end. FixedRoot is the repetition for periods after this chunk
// if collection reached a fixed point, including at the exact chunk boundary.
type DisputePeriodChunk struct {
	Runs      []DisputePeriodRun
	End       Hash
	FixedRoot *Hash
}

// CollectDisputePeriodChunk runs each RPC to at most the end of this chunk.
// The fixed root returned by the SDK can fall outside the requested span.
// Keep it for the caller to extend the fixed tail without further RPCs.
func CollectDisputePeriodChunk(
	ctx context.Context, runtime Machine, count uint64, height int32, before Hash, tail emulator.RevertUarchTail,
) (DisputePeriodChunk, error) {
	m, source, err := disputePeriodSource(runtime)
	if err != nil {
		return DisputePeriodChunk{}, err
	}
	current, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return DisputePeriodChunk{}, err
	}
	var chunk DisputePeriodChunk
	for count != 0 {
		step := min(disputePeriodRPCSpan, count, math.MaxUint64-current)
		raw, err := disputeWork(ctx, m, source, func() ([]byte, error) {
			return source.CollectUarchCycleRootHashes(current+step, height, tail)
		})
		if err != nil {
			return DisputePeriodChunk{}, err
		}
		periods, err := decodeDisputePeriods(raw)
		if err != nil {
			return DisputePeriodChunk{}, err
		}
		reached, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
		if err != nil {
			return DisputePeriodChunk{}, err
		}
		if reached < current || reached-current > step {
			return DisputePeriodChunk{}, fmt.Errorf("dispute period collection advanced outside its native block")
		}
		progress := reached - current
		fixed := periods.BreakReason == disputeManualYield || periods.BreakReason == "halted" || periods.BreakReason == "mcycle_overflow"
		want := progress
		if fixed {
			want++
		}
		// An automatic yield closes its current period. The next call resumes at reached.
		needsTarget := !fixed && periods.BreakReason != "yielded_automatically"
		if len(periods.Offsets)-1 != int(want) || needsTarget && progress != step { //nolint:gosec // A call returns at most 65 periods.
			return DisputePeriodChunk{}, fmt.Errorf(
				"unexpected periods at native cycle %d: target=%d reached=%d hashes=%d offsets=%d reason=%s",
				current, current+step, reached, len(periods.Hashes), len(periods.Offsets), periods.BreakReason)
		}
		for i, end := range periods.Offsets[1:] {
			if end <= periods.Offsets[i] || end-periods.Offsets[i] != 2 || end > uint64(len(periods.Hashes)) {
				return DisputePeriodChunk{}, fmt.Errorf("dispute period is missing its padding or full root")
			}
			// The SDK includes the repeated-halt root before the full
			// period root, even when the full span fits in one bundle.
			var hash Hash
			if err := decodeB64To32(&hash, periods.Hashes[end-1]); err != nil {
				return DisputePeriodChunk{}, fmt.Errorf("read dispute period root %d: %w", i, err)
			}
			if uint64(i) < progress {
				chunk.Runs = append(chunk.Runs, DisputePeriodRun{Root: hash, Count: 1})
			} else {
				chunk.FixedRoot = &hash
				if count > progress {
					chunk.Runs = append(chunk.Runs, DisputePeriodRun{Root: hash, Count: count - progress})
				}
			}
		}
		current = reached
		count -= progress
		if fixed {
			word, err := readDisputeRegister(ctx, m, source, emulator.REG_HTIF_TOHOST)
			if err != nil {
				return DisputePeriodChunk{}, err
			}
			if periods.BreakReason == disputeManualYield && isManualYield(word) &&
				(word>>htifReasonShift)&0xffff == uint64(emulator.ManualYieldReasonRejected) {
				chunk.End = before
				return chunk, nil
			}
			break
		}
		if progress == 0 {
			return DisputePeriodChunk{}, fmt.Errorf("dispute period collection made no progress")
		}
	}
	chunk.End, err = disputeRoot(ctx, m, source, source.GetRootHash)
	if err != nil {
		return DisputePeriodChunk{}, err
	}
	return chunk, nil
}

func readDisputePeriods(
	ctx context.Context, m *machineImpl, source disputePeriodBackend, target uint64, height int32, tail emulator.RevertUarchTail,
) (disputePeriods, error) {
	raw, err := disputeWork(ctx, m, source, func() ([]byte, error) {
		return source.CollectUarchCycleRootHashes(target, height, tail)
	})
	if err != nil {
		return disputePeriods{}, err
	}
	return decodeDisputePeriods(raw)
}

func decodeDisputePeriods(raw []byte) (disputePeriods, error) {
	var periods disputePeriods
	if err := json.Unmarshal(raw, &periods); err != nil {
		return disputePeriods{}, fmt.Errorf("decode dispute period collection: %w", err)
	}
	if len(periods.Offsets) == 0 || periods.Offsets[0] != 0 ||
		periods.Offsets[len(periods.Offsets)-1] != uint64(len(periods.Hashes)) {
		return disputePeriods{}, fmt.Errorf("dispute periods do not cover the returned hashes")
	}
	return periods, nil
}

// OpenDisputePeriod expands one native cycle into runs of microarchitecture hashes.
func OpenDisputePeriod(
	ctx context.Context, runtime Machine, count uint64, tail emulator.RevertUarchTail,
) ([]DisputePeriodRun, error) {
	m, source, err := disputePeriodSource(runtime)
	if err != nil {
		return nil, err
	}
	cycle, err := readDisputeRegister(ctx, m, source, emulator.REG_MCYCLE)
	if err != nil {
		return nil, err
	}
	// One emulator call collects the roots of this cycle, with no time limit.
	// It runs the microarchitecture, so the next root read pays the hash of
	// the pages that it and the positioning changed.
	periods, err := readDisputePeriods(ctx, m, source, cycle+min(1, math.MaxUint64-cycle), 0, tail)
	if err != nil {
		return nil, err
	}
	if len(periods.Offsets) < 2 || periods.Offsets[1] < 2 || periods.Offsets[1] > count {
		return nil, fmt.Errorf("invalid length for the opened dispute period")
	}
	last := periods.Offsets[1]
	runs := make([]DisputePeriodRun, 0, last)
	for i, encoded := range periods.Hashes[:last] {
		var hash Hash
		if err := decodeB64To32(&hash, encoded); err != nil {
			return nil, err
		}
		repetitions := uint64(1)
		if uint64(i) == last-2 {
			// The halted uarch's root repeats until the closing reset.
			repetitions += count - last
		}
		runs = append(runs, DisputePeriodRun{Root: hash, Count: repetitions})
	}
	return runs, nil
}
