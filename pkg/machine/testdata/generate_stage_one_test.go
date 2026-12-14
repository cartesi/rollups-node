// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

const origin = 37
const width = 1024
const total = 1 << 18
const height = 20

type stageOneVector struct {
	Name           string   `json:"name"`
	AutoAt         uint64   `json:"automatic_yield_at"`
	FixedAt        uint64   `json:"fixed_at"`
	FinalReason    string   `json:"reason"`
	PeriodsSHA256  string   `json:"ordered_period_roots_sha256"`
	Root           string   `json:"commitment_root"`
	Leaf           string   `json:"last_leaf"`
	SiblingsSHA256 string   `json:"last_leaf_siblings_sha256"`
	ActiveEnd      []string `json:"active_chunk_end_state_hashes"`
	FixedRoot      string   `json:"fixed_period_root"`
}

func TestGenerateStageOneReplayOracle(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	input := []byte("child replay oracle")
	var vectors []stageOneVector
	for _, fixture := range []struct {
		name, reason     string
		automatic, fixed uint64
		word             uint64
	}{
		{"automatic_on_boundary_accepts_at_boundary", "accepted", 1024, 3072, disputeTestManualYield(emulator.ManualYieldReasonAccepted)},
		{"automatic_before_boundary_rejects_at_boundary", "rejected", 1023, 3072, disputeTestManualYield(emulator.ManualYieldReasonRejected)},
		{"automatic_after_boundary_halts_inside_chunk", "halted", 1025, 2051, 1},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			vmPath := storeDisputeSamplingProgram(t, origin, fixture.automatic, fixture.fixed, fixture.word)
			open := func() (Machine, Hash, emulator.RevertUarchTail) {
				runtime, err := Load(t.Context(), log, DefaultConfig(vmPath))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, runtime.Close()) })
				before, err := runtime.Hash(t.Context())
				require.NoError(t, err)
				tail, err := ReadDisputeRevertTail(t.Context(), runtime, before)
				require.NoError(t, err)
				rejected, err := PositionDisputeMachine(t.Context(), runtime, before, input, 0, 0)
				require.NoError(t, err)
				require.False(t, rejected)
				return runtime, before, tail
			}
			runtime, before, tail := open()
			runs, end, err := CollectDisputePeriodRoots(t.Context(), runtime, total, height, before, tail)
			require.NoError(t, err)
			periods := expandStageOne(t, runs, total)
			require.NotEqual(t, periods[fixture.fixed-1], periods[fixture.fixed])
			_, source, err := disputePeriodSource(runtime)
			require.NoError(t, err)
			cycle, err := readDisputeRegister(t.Context(), source, time.Second, emulator.REG_MCYCLE)
			require.NoError(t, err)
			require.Equal(t, origin+fixture.fixed, cycle)
			lastPeriod, err := OpenDisputePeriod(t.Context(), runtime, 1<<height, tail)
			require.NoError(t, err)
			leaves := expandStageOne(t, lastPeriod, 1<<height)
			leaf := leaves[len(leaves)-1]
			periodDigest := orderedSHA256(periods)
			periodRoot, periodSiblings := reduceRightmost(periods)
			lastRoot, lastSiblings := reduceRightmost(leaves)
			require.Equal(t, periods[total-1], lastRoot)
			allSiblings := append(lastSiblings, periodSiblings...)
			require.Len(t, allSiblings, 38)
			require.Equal(t, end, leaf)
			vectors = append(vectors, stageOneVector{
				Name: fixture.name, AutoAt: fixture.automatic, FixedAt: fixture.fixed, FinalReason: fixture.reason,
				PeriodsSHA256: periodDigest, Root: hex.EncodeToString(periodRoot[:]), Leaf: hex.EncodeToString(leaf[:]),
				SiblingsSHA256: orderedSHA256(allSiblings), FixedRoot: hex.EncodeToString(lastRoot[:]),
			})
			v := &vectors[len(vectors)-1]
			// The state at the end of the native period ending at a
			// splice comes from a separate SDK session, at height zero.
			for boundary := uint64(width); boundary < fixture.fixed; boundary += width {
				separate, _, revert := open()
				loaded, source, err := disputePeriodSource(separate)
				require.NoError(t, err)
				goal := origin + boundary - 1
				for {
					reason, err := loaded.backend.Run(goal, time.Second)
					require.NoError(t, err)
					if reason == ReachedTargetMcycle {
						break
					}
					require.Equal(t, YieldedAutomatically, reason)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				data, err := readDisputePeriods(ctx, source, goal+1, 0, revert)
				cancel()
				require.NoError(t, err)
				require.Equal(t, []uint64{0, uint64(len(data.Hashes))}, data.Offsets)
				var last Hash
				require.NoError(t, decodeB64To32(&last, data.Hashes[len(data.Hashes)-1]))
				v.ActiveEnd = append(v.ActiveEnd, hex.EncodeToString(last[:]))
			}
		})
	}
	raw, err := json.MarshalIndent(vectors, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("STAGE_ONE_VECTORS"), append(raw, '\n'), 0o600))
}

func expandStageOne(t *testing.T, runs []DisputePeriodRun, count int) []Hash {
	t.Helper()
	hashes := make([]Hash, 0, count)
	for _, run := range runs {
		require.LessOrEqual(t, run.Count, uint64(count-len(hashes)))
		for range run.Count {
			hashes = append(hashes, run.Root)
		}
	}
	require.Len(t, hashes, count)
	return hashes
}

func orderedSHA256(hashes []Hash) string {
	w := sha256.New()
	for _, h := range hashes {
		_, _ = w.Write(h[:])
	}
	return hex.EncodeToString(w.Sum(nil))
}

// Compute the oracle without the production tree or proof builders.
func reduceRightmost(hashes []Hash) (Hash, []Hash) {
	var siblings []Hash
	for len(hashes) > 1 {
		siblings = append(siblings, hashes[len(hashes)-2])
		for i := 0; i < len(hashes); i += 2 {
			hashes[i/2] = Hash(crypto.Keccak256Hash(hashes[i][:], hashes[i+1][:]))
		}
		hashes = hashes[:len(hashes)/2]
	}
	return hashes[0], siblings
}
