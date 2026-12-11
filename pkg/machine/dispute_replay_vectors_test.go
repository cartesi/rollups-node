// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const childReplayVectorRootStep = 38

// Generated on 7078178d5182e5606e1bbba351a9ff464125079c with SDK 0.23.0.
// The stage-one collector ran once for the whole child per fixture. Each
// active ending hash comes from a fresh native run to the preceding cycle
// and the reset hash of one unbundled SDK period. A dense tree gives the
// commitment and 38 siblings. Digests cover concatenated hashes in order.
func TestDisputeChunkResumeMatchesContinuousVectors(t *testing.T) {
	const (
		origin          = 37
		chunkPeriods    = 1024
		periodHeight    = model.Log2MaxUarchCyclesPerMCycle
		childPeriods    = 1 << (childReplayVectorRootStep - periodHeight)
		rejectedFixture = "rejected"
	)
	raw, err := os.ReadFile("testdata/child-replay-stage-one.json")
	require.NoError(t, err)
	var vectors []struct {
		Name           string   `json:"name"`
		AutoAt         uint64   `json:"automatic_yield_at"`
		FixedAt        uint64   `json:"fixed_at"`
		Reason         string   `json:"reason"`
		PeriodsSHA256  string   `json:"ordered_period_roots_sha256"`
		Root           string   `json:"commitment_root"`
		Leaf           string   `json:"last_leaf"`
		SiblingsSHA256 string   `json:"last_leaf_siblings_sha256"`
		ActiveEnd      []string `json:"active_chunk_end_state_hashes"`
		FixedRoot      string   `json:"fixed_period_root"`
	}
	require.NoError(t, json.Unmarshal(raw, &vectors))
	require.Len(t, vectors, 3)
	for _, vector := range vectors {
		t.Run(vector.Name, func(t *testing.T) {
			fixedWord := uint64(1) // HTIF halt.
			switch vector.Reason {
			case "accepted":
				fixedWord = disputeTestManualYield(emulator.ManualYieldReasonAccepted)
			case rejectedFixture:
				fixedWord = disputeTestManualYield(emulator.ManualYieldReasonRejected)
			case "halted":
			default:
				t.Fatalf("unknown stage-one fixture reason %q", vector.Reason)
			}
			path := storeDisputeSamplingProgram(t, origin, vector.AutoAt, vector.FixedAt, fixedWord)
			periodDigest := sha256.New()
			var tree merkle.StreamingBuilder
			appendPeriods := func(want uint64, runs []DisputePeriodRun) {
				var count uint64
				for _, run := range runs {
					count += run.Count
					require.NoError(t, tree.AppendRepeated(merkle.OpaqueTree(common.Hash(run.Root), uint32(periodHeight)), run.Count))
					for range run.Count {
						_, _ = periodDigest.Write(run.Root[:])
					}
				}
				require.Equal(t, want, count)
			}

			require.Len(t, vector.ActiveEnd, 2)
			for i, wantEnd := range vector.ActiveEnd {
				runtime, before, tail := openDisputeVectorMachine(t, path, origin+uint64(i)*chunkPeriods)
				if i != 0 {
					actual, err := runtime.Hash(t.Context())
					require.NoError(t, err)
					require.Equal(t, vector.ActiveEnd[i-1], hex.EncodeToString(actual[:]))
				}
				chunk, err := CollectDisputePeriodChunk(t.Context(), runtime, chunkPeriods, int32(periodHeight), before, tail)
				require.NoError(t, err)
				require.Nil(t, chunk.FixedRoot)
				require.Equal(t, wantEnd, hex.EncodeToString(chunk.End[:]))
				appendPeriods(chunkPeriods, chunk.Runs)
			}

			firstFixedChunk := uint64(len(vector.ActiveEnd)) * chunkPeriods
			runtime, before, tail := openDisputeVectorMachine(t, path, origin+firstFixedChunk)
			splice, err := runtime.Hash(t.Context())
			require.NoError(t, err)
			require.Equal(t, vector.ActiveEnd[len(vector.ActiveEnd)-1], hex.EncodeToString(splice[:]))
			chunk, err := CollectDisputePeriodChunk(t.Context(), runtime, chunkPeriods, int32(periodHeight), before, tail)
			require.NoError(t, err)
			require.NotNil(t, chunk.FixedRoot, "a fixed point exactly at the boundary still supplies its padding root")
			require.Equal(t, vector.FixedRoot, hex.EncodeToString(chunk.FixedRoot[:]))
			require.Equal(t, vector.Leaf, hex.EncodeToString(chunk.End[:]))
			appendPeriods(chunkPeriods, chunk.Runs)
			remaining := childPeriods - firstFixedChunk - chunkPeriods
			appendPeriods(remaining, []DisputePeriodRun{{Root: *chunk.FixedRoot, Count: remaining}})
			require.Equal(t, vector.PeriodsSHA256, hex.EncodeToString(periodDigest.Sum(nil)))

			m, source, err := disputePeriodSource(runtime)
			require.NoError(t, err)
			actual, err := readDisputeRegister(t.Context(), m, source, emulator.REG_MCYCLE)
			require.NoError(t, err)
			require.Equal(t, origin+vector.FixedAt, actual)
			lastPeriod, err := OpenDisputePeriod(t.Context(), runtime, 1<<periodHeight, tail)
			require.NoError(t, err)
			checkDisputeVectorProof(t, &tree, lastPeriod, vector.Root, vector.Leaf, vector.SiblingsSHA256)
		})
	}
}

func openDisputeVectorMachine(t *testing.T, path string, splice uint64) (Machine, Hash, emulator.RevertUarchTail) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := new(PrivateReplay).Load(t.Context(), log, DefaultConfig(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	before, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	tail, err := ReadDisputeRevertTail(t.Context(), runtime, before)
	require.NoError(t, err)
	position, err := PositionDisputeInput(t.Context(), runtime, before, []byte("child replay oracle"), 0)
	require.NoError(t, err)
	require.False(t, position.Rejected)
	if position.Cycle != splice {
		reached, _, err := ReachDisputeMCycle(t.Context(), runtime, splice)
		require.NoError(t, err)
		require.Equal(t, splice, reached)
	}
	return runtime, before, tail
}

func checkDisputeVectorProof(t *testing.T, tree *merkle.StreamingBuilder, lastPeriod []DisputePeriodRun, root, leaf, siblings string) {
	t.Helper()
	var last merkle.StreamingBuilder
	for _, run := range lastPeriod {
		require.NoError(t, last.AppendRepeated(merkle.OpaqueTree(common.Hash(run.Root), 0), run.Count))
	}
	detail, err := last.Build()
	require.NoError(t, err)
	require.NoError(t, tree.ReplaceLast(detail))
	full, err := tree.Build()
	require.NoError(t, err)
	proof, err := full.ProveLast()
	require.NoError(t, err)
	require.Equal(t, root, hex.EncodeToString(full.RootHash[:]))
	require.Equal(t, leaf, hex.EncodeToString(proof.Node[:]))
	require.Len(t, proof.Siblings, childReplayVectorRootStep)
	siblingDigest := sha256.New()
	for _, sibling := range proof.Siblings {
		_, _ = siblingDigest.Write(sibling[:])
	}
	require.Equal(t, siblings, hex.EncodeToString(siblingDigest.Sum(nil)))
}
