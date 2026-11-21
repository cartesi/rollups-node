// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

const disputeStateHashPageSize uint64 = 10_000

type disputeStateHashReader interface {
	ListEpochStateHashesInRange(ctx context.Context, appID int64, epochIndex uint64, inputs repository.Range,
		afterIndex *uint64, limit uint64) ([]model.EpochStateHash, error)
}

type sampleEntryOpener func(context.Context, uint64, uint64) (*merkle.Tree, error)
type rootSampleLoader func(context.Context, uint64, uint64, common.Hash) (*merkle.Tree, error)

type rootDisputeTree struct {
	epoch   *model.Epoch
	rows    disputeStateHashReader
	open    sampleEntryOpener
	load    rootSampleLoader
	entries map[uint64]*merkle.Tree
}

// subtree returns a node at an aligned leaf position in the canonical root tree.
// The caller compares the resulting opening or proof with the on-chain root.
func (t *rootDisputeTree) subtree(ctx context.Context, start, height uint64) (common.Hash, error) {
	const entryHeight = model.Log2StateHashesPerEntry
	if err := t.validatePosition(start, height); err != nil {
		return common.Hash{}, err
	}
	if height >= entryHeight {
		return t.entryRangeRoot(ctx, start>>entryHeight, (start+(1<<height))>>entryHeight)
	}
	return t.sampleRangeRoot(ctx, start, height)
}

func (t *rootDisputeTree) validatePosition(start, height uint64) error {
	const treeHeight = model.Log2EpochComputationHashLeafCount
	if height > treeHeight || start >= 1<<treeHeight || start&((1<<height)-1) != 0 {
		return fmt.Errorf("invalid root subtree position %d at height %d", start, height)
	}
	if t.epoch.MachineHash == nil || t.epoch.InputIndexUpperBound < t.epoch.InputIndexLowerBound ||
		t.epoch.InputIndexUpperBound-t.epoch.InputIndexLowerBound > model.MaxAdvanceStatesPerEpoch {
		return fmt.Errorf("epoch %d has no valid root tree input span and final state", t.epoch.Index)
	}
	return nil
}

func (t *rootDisputeTree) sampleRangeRoot(ctx context.Context, start, height uint64) (common.Hash, error) {
	const entryHeight = model.Log2StateHashesPerEntry
	entry := start >> entryHeight
	tree, err := t.openEntry(ctx, entry)
	if err != nil {
		return common.Hash{}, err
	}
	offset := start & ((1 << entryHeight) - 1)
	for uint64(tree.Height) > height {
		if tree.Subtrees == nil {
			return common.Hash{}, fmt.Errorf("replayed state hash entry %d is missing its children", entry)
		}
		left, right, err := tree.Subtrees.Children()
		if err != nil {
			return common.Hash{}, err
		}
		tree = left
		if offset&(1<<left.Height) != 0 {
			tree = right
		}
	}
	return tree.RootHash, nil
}

func (t *rootDisputeTree) openEntry(ctx context.Context, entry uint64) (*merkle.Tree, error) {
	const entryHeight = model.Log2StateHashesPerEntry
	if tree := t.entries[entry]; tree != nil {
		return tree, nil
	}
	inputOffset := entry / model.InputHashCollectionCapacity
	inputCount := t.epoch.InputIndexUpperBound - t.epoch.InputIndexLowerBound
	if inputOffset >= inputCount {
		return merkle.TreeLeaf(*t.epoch.MachineHash).Iterated(entryHeight), nil
	}
	if t.open == nil && t.load == nil {
		return nil, errDisputeReplayRequired
	}
	expected, err := t.entryRangeRoot(ctx, entry, entry+1)
	if err != nil {
		return nil, err
	}
	input := t.epoch.InputIndexLowerBound + inputOffset
	bundle := entry % model.InputHashCollectionCapacity
	var tree *merkle.Tree
	if t.load != nil {
		tree, err = t.load(ctx, input, bundle, expected)
	} else {
		tree, err = t.open(ctx, input, bundle)
	}
	if err != nil {
		return nil, err
	}
	if tree == nil || tree.Height != uint32(entryHeight) || tree.RootHash != expected {
		return nil, fmt.Errorf("replayed input %d entry %d does not match its stored hash", input, entry)
	}
	if t.entries == nil {
		t.entries = make(map[uint64]*merkle.Tree)
	}
	t.entries[entry] = tree
	return tree, nil
}

func (t *rootDisputeTree) entryRangeRoot(ctx context.Context, start, end uint64) (common.Hash, error) {
	const capacity = model.InputHashCollectionCapacity
	finalEntry := merkle.OpaqueTree(model.FinalStateEntry(*t.epoch.MachineHash), uint32(model.Log2StateHashesPerEntry))
	inputCount := t.epoch.InputIndexUpperBound - t.epoch.InputIndexLowerBound
	paddingStart := inputCount * capacity
	var builder merkle.StreamingBuilder
	if start < paddingStart {
		if err := t.appendStoredEntries(ctx, &builder, start, min(paddingStart, end)); err != nil {
			return common.Hash{}, err
		}
	}
	if end > paddingStart {
		if err := builder.AppendRepeated(finalEntry, end-max(start, paddingStart)); err != nil {
			return common.Hash{}, err
		}
	}
	tree, err := builder.Build()
	if err != nil {
		return common.Hash{}, err
	}
	return tree.RootHash, nil
}

func (t *rootDisputeTree) appendStoredEntries(ctx context.Context, builder *merkle.StreamingBuilder, start, end uint64) error {
	const capacity = model.InputHashCollectionCapacity
	inputs := repository.Range{Start: t.epoch.InputIndexLowerBound + start/capacity,
		End: t.epoch.InputIndexLowerBound + (end-1)/capacity}
	nextEntry := start / capacity * capacity
	lastEntry := ((end-1)/capacity + 1) * capacity
	var after *uint64
	for {
		rows, err := t.rows.ListEpochStateHashesInRange(ctx, t.epoch.ApplicationID, t.epoch.Index, inputs, after, disputeStateHashPageSize)
		if err != nil {
			return err
		}
		if uint64(len(rows)) > disputeStateHashPageSize {
			return fmt.Errorf("state hash range returned an oversized page")
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			input := t.epoch.InputIndexLowerBound + nextEntry/capacity
			if nextEntry >= lastEntry || row.InputIndex != input || row.Repetitions == 0 ||
				row.Repetitions > capacity-nextEntry%capacity || (after != nil && row.Index <= *after) {
				return fmt.Errorf("invalid state hash run at row %d for input %d, expected input %d", row.Index, row.InputIndex, input)
			}
			overlapStart, overlapEnd := max(start, nextEntry), min(end, nextEntry+row.Repetitions)
			if overlapStart < overlapEnd {
				tree := merkle.OpaqueTree(row.MachineHash, uint32(model.Log2StateHashesPerEntry))
				if err := builder.AppendRepeated(tree, overlapEnd-overlapStart); err != nil {
					return err
				}
			}
			nextEntry += row.Repetitions
			after = new(row.Index)
		}
		if uint64(len(rows)) < disputeStateHashPageSize {
			break
		}
	}
	if nextEntry != lastEntry {
		return fmt.Errorf("state hash entries do not cover inputs %d to %d", inputs.Start, inputs.End)
	}
	return nil
}

func (t *rootDisputeTree) proof(ctx context.Context, position uint64) (*merkle.Proof, error) {
	const entryHeight = model.Log2StateHashesPerEntry
	if err := t.validatePosition(position, 0); err != nil {
		return nil, err
	}
	tree, err := t.openEntry(ctx, position>>entryHeight)
	if err != nil {
		return nil, err
	}
	proof, err := tree.ProveLeaf(new(big.Int).SetUint64(position & ((1 << entryHeight) - 1)))
	if err != nil {
		return nil, err
	}
	proof.Pos = new(big.Int).SetUint64(position)
	for height := entryHeight; height < model.Log2EpochComputationHashLeafCount; height++ {
		sibling := (position>>height ^ 1) << height
		hash, err := t.subtree(ctx, sibling, height)
		if err != nil {
			return nil, err
		}
		proof.PushHash(hash)
	}
	if t.epoch.Commitment == nil || !proof.VerifyRoot(*t.epoch.Commitment) {
		return nil, fmt.Errorf("root proof at %d does not match the computed commitment", position)
	}
	return proof, nil
}
