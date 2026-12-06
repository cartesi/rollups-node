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
	layout  model.PRTLayout
	epoch   *model.Epoch
	rows    disputeStateHashReader
	open    sampleEntryOpener
	load    rootSampleLoader
	entries map[uint64]*merkle.Tree
}

// subtree returns a node at an aligned leaf position in the epoch's root tree.
// The caller compares the resulting opening or proof with the on-chain root.
func (t *rootDisputeTree) subtree(ctx context.Context, start, height uint64) (common.Hash, error) {
	entryHeight := t.layout.BundleHeight()
	if err := t.validatePosition(start, height); err != nil {
		return common.Hash{}, err
	}
	if height >= entryHeight {
		return t.entryRangeRoot(ctx, start>>entryHeight, (start+(uint64(1)<<height))>>entryHeight)
	}
	return t.sampleRangeRoot(ctx, start, height)
}

func (t *rootDisputeTree) validatePosition(start, height uint64) error {
	treeHeight := t.layout.RootHeight()
	if height > treeHeight || start >= uint64(1)<<treeHeight || start&((uint64(1)<<height)-1) != 0 {
		return fmt.Errorf("invalid root subtree position %d at height %d", start, height)
	}
	if t.epoch.MachineHash == nil || t.epoch.InputIndexUpperBound < t.epoch.InputIndexLowerBound ||
		t.epoch.InputIndexUpperBound-t.epoch.InputIndexLowerBound > model.MaxAdvanceStatesPerEpoch {
		return fmt.Errorf("epoch %d has no valid root tree input span and final state", t.epoch.Index)
	}
	return nil
}

func (t *rootDisputeTree) sampleRangeRoot(ctx context.Context, start, height uint64) (common.Hash, error) {
	entryHeight := t.layout.BundleHeight()
	entry := start >> entryHeight
	tree, err := t.openEntry(ctx, entry)
	if err != nil {
		return common.Hash{}, err
	}
	offset := start & ((uint64(1) << entryHeight) - 1)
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
	entryHeight := t.layout.BundleHeight()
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
	if tree == nil || uint64(tree.Height) != entryHeight || tree.RootHash != expected {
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
	entryHeight := t.layout.BundleHeight()
	bundleHeight := uint32(entryHeight) //nolint:gosec // A supported bundle has at most 15 levels.
	finalEntry := merkle.OpaqueTree(model.FinalStateEntry(*t.epoch.MachineHash, entryHeight), bundleHeight)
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
	bundleHeight := uint32(t.layout.BundleHeight()) //nolint:gosec // A supported bundle has at most 15 levels.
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
				tree := merkle.OpaqueTree(row.MachineHash, bundleHeight)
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
	entryHeight := t.layout.BundleHeight()
	if err := t.validatePosition(position, 0); err != nil {
		return nil, err
	}
	tree, err := t.openEntry(ctx, position>>entryHeight)
	if err != nil {
		return nil, err
	}
	proof, err := tree.ProveLeaf(new(big.Int).SetUint64(position & ((uint64(1) << entryHeight) - 1)))
	if err != nil {
		return nil, err
	}
	proof.Pos = new(big.Int).SetUint64(position)
	for height := entryHeight; height < t.layout.RootHeight(); height++ {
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
