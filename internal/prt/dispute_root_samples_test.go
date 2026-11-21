// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDecodeRootSampleOpensAnyLeaf(t *testing.T) {
	const count = 1 << model.Log2StateHashesPerEntry
	left, right := common.Hash{0xa1}, common.Hash{0xb2}
	payload := bytes.Repeat(append(bytes.Clone(left[:]), right[:]...), count/2)
	reference := merkle.TreeLeaf(left).Join(merkle.TreeLeaf(right)).Iterated(model.Log2StateHashesPerEntry - 1)
	decoded, err := decodeRootSample(payload, reference.RootHash)
	require.NoError(t, err)
	for i := range uint64(count) {
		position := new(big.Int).SetUint64(i)
		want, err := reference.ProveLeaf(position)
		require.NoError(t, err)
		got, err := decoded.ProveLeaf(position)
		require.NoError(t, err, "position %d", i)
		require.Equal(t, want, got)
	}
}
