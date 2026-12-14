// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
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

func canonicalDisputeLayout(t testing.TB) model.PRTLayout {
	t.Helper()
	layout, err := model.NewPRTLayout(38)
	require.NoError(t, err)
	return layout
}

func TestRootDisputeTreeOpensStoredEntryAndEpochPadding(t *testing.T) {
	for _, test := range []struct {
		step, height, entryHeight uint64
	}{
		{29, 63, 15}, {30, 62, 14}, {38, 54, 6},
	} {
		t.Run(fmt.Sprint(test.step), func(t *testing.T) {
			assertRootDisputeTreeOpensStoredEntryAndEpochPadding(t, test.step, test.height, test.entryHeight)
		})
	}
}

func assertRootDisputeTreeOpensStoredEntryAndEpochPadding(t *testing.T, step, height, entryHeight uint64) {
	t.Helper()
	layout, err := model.NewPRTLayout(step)
	require.NoError(t, err)
	const input = 18
	first, second := common.HexToHash("0xa1"), common.HexToHash("0xb1")
	final := merkle.TreeLeaf(common.HexToHash("0xff"))
	entry := merkle.TreeLeaf(first).Join(merkle.TreeLeaf(second)).Iterated(entryHeight - 1)
	// Independent reference: first entry has alternating leaves. Every leaf
	// after that entry in the epoch has the same final state.
	reference := entry
	for uint64(reference.Height) < height {
		reference = reference.Join(final.Iterated(uint64(reference.Height)))
	}
	rows := disputeHashRows{
		{InputIndex: input, Index: 1, MachineHash: entry.RootHash, Repetitions: 1},
		{InputIndex: input, Index: 2, MachineHash: final.Iterated(entryHeight).RootHash,
			Repetitions: model.InputHashCollectionCapacity - 1},
	}
	opened := 0
	tree := rootDisputeTree{layout: layout, epoch: &model.Epoch{InputIndexLowerBound: input, InputIndexUpperBound: input + 1,
		MachineHash: &final.RootHash, Commitment: &reference.RootHash}, rows: rows,
		open: func(_ context.Context, index, bundle uint64) (*merkle.Tree, error) {
			require.Equal(t, uint64(input), index)
			require.Zero(t, bundle)
			opened++
			return entry, nil
		}}
	root, err := tree.subtree(t.Context(), 0, height)
	require.NoError(t, err)
	require.Equal(t, reference.RootHash, root)
	require.Zero(t, opened)
	got, err := tree.proof(t.Context(), 1)
	require.NoError(t, err)
	want, err := reference.ProveLeaf(big.NewInt(1))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, opened, "the lower siblings require only one entry replay")
	for _, leaf := range []uint64{0, 1, 2, 3} {
		node, err := tree.subtree(t.Context(), leaf, 0)
		require.NoError(t, err)
		expected, err := reference.ProveLeaf(new(big.Int).SetUint64(leaf))
		require.NoError(t, err)
		require.Equal(t, expected.Node, node)
	}
	require.Equal(t, 1, opened, "bisection reuses the verified entry")
	pad := uint64(model.InputHashCollectionCapacity) << entryHeight
	got, err = tree.proof(t.Context(), pad)
	require.NoError(t, err)
	want, err = reference.ProveLeaf(new(big.Int).SetUint64(pad))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, 1, opened, "epoch padding does not require a machine")
	last := (uint64(1) << height) - 1
	got, err = tree.proof(t.Context(), last)
	require.NoError(t, err)
	want, err = reference.ProveLeaf(new(big.Int).SetUint64(last))
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = tree.proof(t.Context(), last+1)
	require.ErrorContains(t, err, "invalid root subtree position")
}

func TestRootDisputeTreeRejectsIncompleteRunsAndUnverifiedReplay(t *testing.T) {
	layout := canonicalDisputeLayout(t)
	entryHeight := layout.BundleHeight()
	const capacity = model.InputHashCollectionCapacity
	final := common.HexToHash("0xff")
	row := model.EpochStateHash{InputIndex: 5, Index: 1, MachineHash: final, Repetitions: capacity - 1}
	tree := rootDisputeTree{layout: layout, epoch: &model.Epoch{MachineHash: &final, InputIndexLowerBound: 5, InputIndexUpperBound: 6},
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
