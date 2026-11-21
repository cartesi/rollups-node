// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type disputeHashRows []model.EpochStateHash

func (r disputeHashRows) ListEpochStateHashesInRange(_ context.Context, _ int64, _ uint64, inputs repository.Range,
	after *uint64, limit uint64,
) ([]model.EpochStateHash, error) {
	var result []model.EpochStateHash
	for _, row := range r {
		if row.InputIndex >= inputs.Start && row.InputIndex <= inputs.End && (after == nil || row.Index > *after) {
			result = append(result, row)
		}
		if uint64(len(result)) == limit {
			break
		}
	}
	return result, nil
}

func TestRootDisputeTreeOpensStoredEntryAndEpochPadding(t *testing.T) {
	const input = 18
	first, second := common.HexToHash("0xa1"), common.HexToHash("0xb1")
	final := merkle.TreeLeaf(common.HexToHash("0xff"))
	entry := merkle.TreeLeaf(first).Join(merkle.TreeLeaf(second)).Iterated(model.Log2StateHashesPerEntry - 1)
	// Independent reference: first entry has alternating leaves. Every leaf
	// after that entry in the epoch has the same final state.
	reference := entry
	for uint64(reference.Height) < model.Log2EpochComputationHashLeafCount {
		reference = reference.Join(final.Iterated(uint64(reference.Height)))
	}
	rows := disputeHashRows{
		{InputIndex: input, Index: 1, MachineHash: entry.RootHash, Repetitions: 1},
		{InputIndex: input, Index: 2, MachineHash: final.Iterated(model.Log2StateHashesPerEntry).RootHash,
			Repetitions: model.InputHashCollectionCapacity - 1},
	}
	opened := 0
	tree := rootDisputeTree{epoch: &model.Epoch{InputIndexLowerBound: input, InputIndexUpperBound: input + 1,
		MachineHash: &final.RootHash, Commitment: &reference.RootHash}, rows: rows,
		open: func(_ context.Context, index, bundle uint64) (*merkle.Tree, error) {
			require.Equal(t, uint64(input), index)
			require.Zero(t, bundle)
			opened++
			return entry, nil
		}}
	root, err := tree.subtree(t.Context(), 0, model.Log2EpochComputationHashLeafCount)
	require.NoError(t, err)
	require.Equal(t, reference.RootHash, root)
	require.Zero(t, opened)
	got, err := tree.proof(t.Context(), 1)
	require.NoError(t, err)
	want, err := reference.ProveLeaf(big.NewInt(1))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, opened, "the six lower siblings require only one entry replay")
	for _, leaf := range []uint64{0, 1, 2, 3} {
		node, err := tree.subtree(t.Context(), leaf, 0)
		require.NoError(t, err)
		expected, err := reference.ProveLeaf(new(big.Int).SetUint64(leaf))
		require.NoError(t, err)
		require.Equal(t, expected.Node, node)
	}
	require.Equal(t, 1, opened, "bisection reuses the verified entry")
	pad := uint64(1) << model.Log2InputComputationHashLeafCount
	got, err = tree.proof(t.Context(), pad)
	require.NoError(t, err)
	want, err = reference.ProveLeaf(new(big.Int).SetUint64(pad))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, opened, "epoch padding does not require a machine")
}

func TestRootDisputeTreeRejectsIncompleteRunsAndUnverifiedReplay(t *testing.T) {
	const entryHeight = model.Log2StateHashesPerEntry
	const capacity = model.InputHashCollectionCapacity
	final := common.HexToHash("0xff")
	row := model.EpochStateHash{InputIndex: 5, Index: 1, MachineHash: final, Repetitions: capacity - 1}
	tree := rootDisputeTree{epoch: &model.Epoch{MachineHash: &final, InputIndexLowerBound: 5, InputIndexUpperBound: 6},
		rows: disputeHashRows{row}}
	_, err := tree.subtree(t.Context(), 0, entryHeight)
	require.ErrorContains(t, err, "do not cover inputs")
	row.Repetitions = capacity
	tree.rows = disputeHashRows{row}
	tree.open = func(context.Context, uint64, uint64) (*merkle.Tree, error) {
		return merkle.TreeLeaf(final).Iterated(entryHeight), nil
	}
	_, err = tree.subtree(t.Context(), 0, 0)
	require.ErrorContains(t, err, "does not match its stored hash")
}
