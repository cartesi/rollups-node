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
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// These dimensions describe the existing canonical test fixtures.
const (
	canonicalRootHeight   uint64 = 54
	childDisputeHeight    uint64 = 38
	canonicalBundleHeight uint64 = 6
)
const disputePeriodsPerChild = 1 << (childDisputeHeight - disputePeriodHeight)

func TestChildDisputeTreeOpensOnlyTheRequestedPeriod(t *testing.T) {
	for _, height := range []uint64{29, 30, 38} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			testChildDisputeTreeOpensOnlyTheRequestedPeriod(t, height)
		})
	}
}

func testChildDisputeTreeOpensOnlyTheRequestedPeriod(t *testing.T, height uint64) {
	t.Helper()
	a, b := merkle.TreeLeaf(common.HexToHash("0xa")), merkle.TreeLeaf(common.HexToHash("0xb"))
	raw := []machine.DisputePeriodRun{{Root: machine.Hash(a.RootHash), Count: (1 << disputePeriodHeight) - 1},
		{Root: machine.Hash(b.RootHash), Count: 1}}
	reference := b
	for height := range disputePeriodHeight {
		reference = a.Iterated(height).Join(reference)
	}
	periodCount := uint64(1) << (height - disputePeriodHeight)
	periods, err := newDisputeHashRuns([]machine.DisputePeriodRun{{
		Root: machine.Hash(reference.RootHash), Count: periodCount,
	}}, periodCount)
	require.NoError(t, err)
	wantRoot := reference.Iterated(height - disputePeriodHeight)
	opens := 0
	child := &childDisputeTree{height: height, periods: periods, open: func(_ context.Context, period uint64) (disputeHashRuns, error) {
		require.Equal(t, uint64(1), period)
		opens++
		return newDisputeHashRuns(raw, 1<<disputePeriodHeight)
	}}
	position := (uint64(2) << disputePeriodHeight) - 1
	p, err := child.proof(t.Context(), position)
	require.NoError(t, err)
	want, err := wantRoot.ProveLeaf(new(big.Int).SetUint64(position))
	require.NoError(t, err)
	require.Equal(t, want, p)
	require.Equal(t, 1, opens)

	child = &childDisputeTree{height: height, periods: periods, open: child.open}
	raw[1].Root = machine.Hash(a.RootHash)
	_, err = child.proof(t.Context(), position)
	require.ErrorContains(t, err, "differs from the child commitment")
}

func TestChildDisputePositionUsesConfiguredHeight(t *testing.T) {
	for _, step := range []uint64{29, 30, 38} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			layout, err := model.NewPRTLayout(step)
			require.NoError(t, err)
			// The second child of the second input is one child span into that input.
			cycle := new(big.Int).Lsh(big.NewInt(1), 68)
			cycle.Add(cycle, new(big.Int).Lsh(big.NewInt(1), uint(step)))
			base, err := model.Uint256FromBig(cycle)
			require.NoError(t, err)
			child := &model.Tournament{Level: 1, Height: step, Kind: model.TournamentKindLeaf, BaseCycle: base}
			pos, err := childDisputePosition(child, layout)
			require.NoError(t, err)
			require.Equal(t, disputePosition{inputOffset: 1, mcycle: uint64(1) << (step - 20)}, pos)

			child.Height++
			_, err = childDisputePosition(child, layout)
			require.ErrorContains(t, err, "unsupported child tournament coordinates")
			child.Height = step
			child.BaseCycle, err = model.Uint256FromBig(cycle.Add(cycle, big.NewInt(1)))
			require.NoError(t, err)
			_, err = childDisputePosition(child, layout)
			require.ErrorContains(t, err, "unsupported child tournament coordinates")
		})
	}
}
