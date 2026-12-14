// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"fmt"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

func decodeRootSample(payload []byte, expected common.Hash, bundleHeight uint64) (*merkle.Tree, error) {
	if bundleHeight > model.MaxPRTBundleHeight {
		return nil, fmt.Errorf("root sample bundle height %d is too large", bundleHeight)
	}
	size := common.HashLength << bundleHeight
	if len(payload) != size {
		return nil, fmt.Errorf("root sample has %d bytes, want %d", len(payload), size)
	}
	// Bisection and seal can open any leaf. Keep both children at each level.
	nodes := make([]*merkle.Tree, len(payload)/common.HashLength)
	for i := range nodes {
		start := i * common.HashLength
		nodes[i] = merkle.TreeLeaf(common.Hash(payload[start : start+common.HashLength]))
	}
	for len(nodes) > 1 {
		for i := range len(nodes) / 2 {
			nodes[i] = nodes[2*i].Join(nodes[2*i+1])
		}
		nodes = nodes[:len(nodes)/2]
	}
	tree := nodes[0]
	if tree.RootHash != expected {
		return nil, fmt.Errorf("root sample folds to %s, want %s", tree.RootHash, expected)
	}
	return tree, nil
}

func encodeRootSample(tree *merkle.Tree, bundleHeight uint64) ([]byte, error) {
	if bundleHeight > model.MaxPRTBundleHeight || tree == nil || uint64(tree.Height) != bundleHeight {
		return nil, fmt.Errorf("replayed root sample has invalid height")
	}
	return appendRootSampleHashes(make([]byte, 0, common.HashLength<<bundleHeight), tree)
}

func appendRootSampleHashes(payload []byte, tree *merkle.Tree) ([]byte, error) {
	if tree.Height == 0 {
		return append(payload, tree.RootHash[:]...), nil
	}
	if tree.Subtrees == nil {
		return nil, fmt.Errorf("replayed root sample is missing children")
	}
	left, right, err := tree.Subtrees.Children()
	if err != nil {
		return nil, err
	}
	payload, err = appendRootSampleHashes(payload, left)
	if err != nil {
		return nil, err
	}
	return appendRootSampleHashes(payload, right)
}
