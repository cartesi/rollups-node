// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDecodeRootSampleOpensAnyLeaf(t *testing.T) {
	for _, test := range []struct {
		step  uint64
		count int
	}{
		{29, 32768}, {32, 4096}, {38, 64},
	} {
		t.Run(fmt.Sprintf("step %d", test.step), func(t *testing.T) {
			layout, err := model.NewPRTLayout(test.step)
			require.NoError(t, err)
			height := layout.BundleHeight()
			left, right := common.Hash{0xa1}, common.Hash{0xb2}
			half := test.count >> 1
			payload := bytes.Repeat(append(bytes.Clone(left[:]), right[:]...), half)
			reference := merkle.TreeLeaf(left).Join(merkle.TreeLeaf(right)).Iterated(height - 1)
			decoded, err := decodeRootSample(payload, reference.RootHash, height)
			require.NoError(t, err)
			require.EqualValues(t, height, decoded.Height)
			encoded, err := encodeRootSample(decoded, height)
			require.NoError(t, err)
			require.Equal(t, payload, encoded)
			positions := []int{0, 1, half - 1, half, test.count - 1}
			if test.count == 64 {
				positions = make([]int, 0, test.count)
				for i := range test.count {
					positions = append(positions, i)
				}
			}
			for _, i := range positions {
				position := big.NewInt(int64(i))
				want, err := reference.ProveLeaf(position)
				require.NoError(t, err)
				got, err := decoded.ProveLeaf(position)
				require.NoError(t, err, "position %d", i)
				require.Equal(t, want, got)
			}
			_, err = decodeRootSample(payload[:len(payload)-common.HashLength], reference.RootHash, height)
			require.ErrorContains(t, err, "root sample has")
		})
	}
}
