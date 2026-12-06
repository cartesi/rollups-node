// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const (
	nativeBundleWidth            = 1 << Log2StateHashesPerEntry
	nativeBundleAdvanceIncrement = 1 << 22
	nativeBundleRPCDeadline      = 2 * time.Second
	nativeBundleAdvanceDeadline  = 20 * time.Second
)

// finalBundleCollector records the raw roots and the proof at the automatic yield.
type finalBundleCollector struct {
	Backend
	calls             int
	state             *HashCollectorState
	automaticSiblings json.RawMessage
	automaticTarget   Hash
}

func (b *finalBundleCollector) RunAndCollectRootHashes(
	end uint64, state *HashCollectorState, timeout time.Duration,
) (BreakReason, error) {
	b.calls++
	b.state = state
	reason, err := b.Backend.RunAndCollectRootHashes(end, state, timeout)
	if err != nil || reason != YieldedAutomatically || len(state.FinalBundleSiblingHashes) == 0 {
		return reason, err
	}

	b.automaticSiblings = state.FinalBundleSiblingHashes
	b.automaticTarget = state.Hashes[len(state.Hashes)-1]
	return reason, nil
}

func nativeBundleRuntime(t *testing.T, path string) (*machineImpl, *finalBundleCollector) {
	t.Helper()
	config := DefaultConfig(path)
	config.ExecutionParameters.AdvanceIncCycles = nativeBundleAdvanceIncrement
	config.ExecutionParameters.AdvanceIncDeadline = nativeBundleRPCDeadline
	config.ExecutionParameters.AdvanceMaxDeadline = nativeBundleAdvanceDeadline
	runtime, err := Load(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	impl := runtime.(*machineImpl)
	collector := &finalBundleCollector{Backend: impl.backend}
	impl.backend = collector
	return impl, collector
}

func nativeBundleSiblings(t *testing.T, data json.RawMessage) []common.Hash {
	t.Helper()
	siblings, err := DecodeFinalBundleSiblingHashes(data, Log2StateHashesPerEntry)
	require.NoError(t, err)
	return siblings
}

// collectDenseSamples uses the emulator sampler with bundling disabled.
func collectDenseSamples(t *testing.T, path string, input []byte, checkpoint Hash, end uint64) []Hash {
	t.Helper()
	backend := collectorBackend(t, path)
	before, err := backend.GetRootHash(nativeBundleRPCDeadline)
	require.NoError(t, err)
	require.Equal(t, checkpoint, before)
	require.NoError(t, backend.SendCmioResponse(uint16(AdvanceStateRequest), input, &checkpoint, nativeBundleRPCDeadline))

	state := &HashCollectorState{MCycleSamplingPeriod: MCycleComputationHashPeriod}
	reason, err := backend.RunAndCollectRootHashes(end, state, nativeBundleRPCDeadline)
	require.NoError(t, err)
	if reason == YieldedAutomatically {
		// The automatic-yield fixture has one such yield before its manual yield.
		reason, err = backend.RunAndCollectRootHashes(end, state, nativeBundleRPCDeadline)
		require.NoError(t, err)
	}
	require.True(t, isFixedPointBreakReason(reason), "expected a fixed point, got %d", reason)
	require.NotEmpty(t, state.Hashes)
	return state.Hashes
}

// denseFinalBundle places the fixed-point sample last and fills its remaining
// positions. If the periodic samples filled a bundle, the target is all padding.
func denseFinalBundle(samples []Hash) [nativeBundleWidth]Hash {
	var leaves [nativeBundleWidth]Hash
	final := samples[len(samples)-1]
	for i := range leaves {
		leaves[i] = final
	}
	first := (len(samples) - 1) / len(leaves) * len(leaves)
	copy(leaves[:], samples[first:])
	return leaves
}

func requireNativeBundleProof(t *testing.T, raw json.RawMessage, leaves []Hash, target Hash) {
	t.Helper()
	require.Len(t, leaves, nativeBundleWidth)
	require.Equal(t, target, denseTestEntry(leaves))
	siblings := nativeBundleSiblings(t, raw)
	for level, sibling := range siblings {
		width := 1 << level
		// The rightmost leaf has the adjacent subtree to its left at every level.
		interval := leaves[len(leaves)-2*width : len(leaves)-width]
		require.Equal(t, common.Hash(denseTestEntry(interval)), sibling, "sibling at level %d", level)
	}
	require.Equal(t, common.Hash(target), model.FinalBundleRoot(leaves[len(leaves)-1], siblings))
}

func TestNativeFinalBundleProofAcrossCalls(t *testing.T) {
	const period = MCycleComputationHashPeriod
	const request = "input"
	for _, test := range []struct {
		name     string
		delta    uint64
		wantKept uint64
	}{
		{"only fixed-point entries", period, 0},
		{"exact completion", nativeBundleWidth * period, 1},
		{"partial bundle", (nativeBundleWidth - 1) * period, 1},
		{"multiple completed bundles", 130*period + 3, 3},
		{"fixed point after completed bundle", nativeBundleWidth*period + 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			local := newCollectorLoop(t, math.MaxUint64-test.delta, math.MaxUint64, true)
			path := storeCollectorFixture(t, local)
			checkpoint, err := local.GetRootHash()
			require.NoError(t, err)
			require.NoError(t, local.SendCmioResponse(uint16(AdvanceStateRequest), []byte(request), &checkpoint))
			localJSON, err := local.CollectMCycleRootHashes(
				math.MaxUint64, Log2MCycleComputationHashPeriod, 0, int32(Log2StateHashesPerEntry), nil,
			)
			require.NoError(t, err)
			var localReply struct {
				Siblings json.RawMessage `json:"final_bundle_sibling_hashes"`
			}
			require.NoError(t, json.Unmarshal(localJSON, &localReply))
			final, err := local.GetRootHash()
			require.NoError(t, err)

			runtime, capture := nativeBundleRuntime(t, path)
			initial, err := runtime.Hash(t.Context())
			require.NoError(t, err)
			require.Equal(t, checkpoint, initial)
			result, err := runtime.Advance(t.Context(), []byte(request), initial, canonicalTestPRTLayout)
			require.NoError(t, err)
			require.Equal(t, CompletionStatusOverflow, result.Status)
			if test.delta > nativeBundleAdvanceIncrement {
				require.Greater(t, capture.calls, 1)
			}
			require.Equal(t, test.wantKept, uint64(len(result.PeriodicStateHashes)))
			require.Equal(t, model.InputHashCollectionCapacity-test.wantKept, result.PaddingRepetitions)
			require.NotEmpty(t, result.FinalBundleSiblingHashes)
			require.Equal(t, capture.state.FinalBundleSiblingHashes, result.FinalBundleSiblingHashes)
			require.Equal(t, Hash(model.FinalStateEntry(final, 6)), result.FinalStateEntry)

			native := result.FinalBundleSiblingHashes
			require.Equal(t, nativeBundleSiblings(t, localReply.Siblings), nativeBundleSiblings(t, native))
			samples := collectDenseSamples(t, path, []byte(request), checkpoint, math.MaxUint64)
			require.Equal(t, final, samples[len(samples)-1])
			leaves := denseFinalBundle(samples)
			raw := capture.state.Hashes
			target := raw[len(raw)-2]
			requireNativeBundleProof(t, native, leaves[:], target)
			switch test.delta {
			case period:
				require.Equal(t, []Hash{result.FinalStateEntry, result.FinalStateEntry}, raw)
			case nativeBundleWidth*period + 1:
				require.Equal(t, []Hash{result.PeriodicStateHashes[0], result.FinalStateEntry, result.FinalStateEntry}, raw)
				require.NotEqual(t, result.PeriodicStateHashes[0], target)
			default:
				require.Equal(t, result.PeriodicStateHashes[len(result.PeriodicStateHashes)-1], target)
			}
		})
	}
}

func TestNativeFinalBundleProofAtAutomaticYield(t *testing.T) {
	const cycle = nativeBundleWidth * MCycleComputationHashPeriod
	const yieldMask = 3 // Enable automatic and manual yields.
	path := storeAutomaticYieldProgram(t, cycle, uint16(AutomaticYieldReasonProgress), 0, yieldMask)
	runtime, capture := nativeBundleRuntime(t, path)
	checkpoint, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	result, err := runtime.Advance(t.Context(), []byte("input"), checkpoint, canonicalTestPRTLayout)
	require.NoError(t, err)
	require.Equal(t, CompletionStatusAccepted, result.Status)
	require.Greater(t, capture.calls, 1)
	require.NotEmpty(t, capture.automaticSiblings)
	require.Equal(t, capture.automaticTarget, result.PeriodicStateHashes[0])
	samples := collectDenseSamples(t, path, []byte("input"), checkpoint, cycle+4*MCycleComputationHashPeriod)
	require.Greater(t, len(samples), nativeBundleWidth)
	requireNativeBundleProof(t, capture.automaticSiblings, samples[:nativeBundleWidth], capture.automaticTarget)
	require.Equal(t, capture.state.FinalBundleSiblingHashes, result.FinalBundleSiblingHashes)

	after, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, after, samples[len(samples)-1])
	leaves := denseFinalBundle(samples)
	raw := capture.state.Hashes
	requireNativeBundleProof(t, result.FinalBundleSiblingHashes, leaves[:], raw[len(raw)-2])
}

func storeDelayedRejectionProgram(t *testing.T) string {
	t.Helper()
	const ramStart = uint64(0x80000000)
	// A pair of instructions per loop iteration advances past one stride.
	const iterations = MCycleComputationHashPeriod / 2
	const upper = (iterations + 0x800) >> 12
	const lower = iterations & 0xfff
	instructions := [...]uint32{
		0x400082b7,                  // lui t0,0x40008: HTIF MMIO
		0x0002b423,                  // sd zero,8(t0): clear fromhost
		uint32(upper)<<12 | 0x3b7,   // lui t2,upper
		uint32(lower)<<20 | 0x38393, // addi t2,t2,lower
		0xfff38393,                  // addi t2,t2,-1
		0xfe039ee3,                  // bne t2,zero,-4
		0x0132b023,                  // sd x19,0(t0): reject
	}
	local := newCollectorLoop(t, 0, 0, true)
	program := make([]byte, len(instructions)*4)
	for i, instruction := range instructions {
		binary.LittleEndian.PutUint32(program[i*4:], instruction)
	}
	require.NoError(t, local.WriteMemory(ramStart, program))
	rejected := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldManual)<<emulator.HtifCommandShift |
		uint64(emulator.ManualYieldReasonRejected)<<emulator.HtifReasonShift
	require.NoError(t, local.WriteReg(emulator.REG_X19, rejected))
	return storeCollectorFixture(t, local)
}

func TestNativeFinalBundleProofUsesRevertRoot(t *testing.T) {
	path := storeDelayedRejectionProgram(t)
	runtime, capture := nativeBundleRuntime(t, path)
	before, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	result, err := runtime.Advance(t.Context(), []byte("input"), before, canonicalTestPRTLayout)
	require.NoError(t, err)
	require.Equal(t, CompletionStatusRejected, result.Status)
	require.Len(t, result.PeriodicStateHashes, 1)
	require.NotEmpty(t, result.FinalBundleSiblingHashes)
	require.Equal(t, capture.state.FinalBundleSiblingHashes, result.FinalBundleSiblingHashes)
	after, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	samples := collectDenseSamples(t, path, []byte("input"), before, math.MaxUint64)
	require.Equal(t, before, samples[len(samples)-1])
	leaves := denseFinalBundle(samples)
	native := result.FinalBundleSiblingHashes
	target := result.PeriodicStateHashes[0]
	requireNativeBundleProof(t, native, leaves[:], target)
	require.NotEqual(t, common.Hash(target), model.FinalBundleRoot(after, nativeBundleSiblings(t, native)),
		"the rejected state must not open the mixed bundle")
}
