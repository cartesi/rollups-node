// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestChildDisputeTreeOpensOnlyTheRequestedPeriod(t *testing.T) {
	a, b := merkle.TreeLeaf(common.HexToHash("0xa")), merkle.TreeLeaf(common.HexToHash("0xb"))
	raw := []machine.DisputePeriodRun{{Root: machine.Hash(a.RootHash), Count: (1 << disputePeriodHeight) - 1},
		{Root: machine.Hash(b.RootHash), Count: 1}}
	reference := b
	for height := range disputePeriodHeight {
		reference = a.Iterated(height).Join(reference)
	}
	periods, err := newDisputeHashRuns([]machine.DisputePeriodRun{{
		Root: machine.Hash(reference.RootHash), Count: disputePeriodsPerChild,
	}}, disputePeriodsPerChild)
	require.NoError(t, err)
	wantRoot := reference.Iterated(childDisputeHeight - disputePeriodHeight)
	opens := 0
	child := &childDisputeTree{periods: periods, open: func(_ context.Context, period uint64) (disputeHashRuns, error) {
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

	child = &childDisputeTree{periods: periods, open: child.open}
	raw[1].Root = machine.Hash(a.RootHash)
	_, err = child.proof(t.Context(), position)
	require.ErrorContains(t, err, "differs from the child commitment")
}
