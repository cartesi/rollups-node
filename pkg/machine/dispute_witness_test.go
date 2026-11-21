// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"encoding/binary"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

func TestDisputeWitnessMatchesAnExecutedInputOpening(t *testing.T) {
	path := storeAutomaticYieldProgram(t, 20, 0x7f, 7, 3)
	oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", 2*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, oracle.ShutdownServer())
		oracle.Delete()
	})
	require.NoError(t, oracle.Load(path, ""))
	before, err := oracle.GetRootHash()
	require.NoError(t, err)
	input := []byte("dispute witness")
	require.NoError(t, oracle.SendCmioResponse(uint16(AdvanceStateRequest), input, &before))
	require.NoError(t, oracle.RunUarch(1))
	after, err := oracle.GetRootHash()
	require.NoError(t, err)
	require.NotEqual(t, before, after)

	runtime, err := Load(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	proof, err := BuildDisputeWitness(t.Context(), runtime, DisputeTransition{
		Before: before, After: after, Opening: true, Input: input,
	})
	require.NoError(t, err)
	require.Greater(t, len(proof), 8+len(input))
	require.Equal(t, uint64(len(input)), binary.BigEndian.Uint64(proof))
	require.Equal(t, input, proof[8:8+len(input)])
}

func TestDisputeWitnessRejectsUncheckedEndpoints(t *testing.T) {
	path := storeAutomaticYieldProgram(t, 20, 0x7f, 7, 3)
	runtime, err := Load(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)), DefaultConfig(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	before, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	proof, err := BuildDisputeWitness(t.Context(), runtime, DisputeTransition{Opening: true})
	require.ErrorContains(t, err, "witness starts at")
	require.Nil(t, proof)
	proof, err = BuildDisputeWitness(t.Context(), runtime, DisputeTransition{Before: before})
	require.ErrorContains(t, err, "verified transition ends at")
	require.Nil(t, proof)
}
