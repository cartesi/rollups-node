// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math/big"
	"slices"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

type publishedChildChunks struct {
	ordered []repository.ChildPeriodChunk
	missing []int32
	wrong   []repository.ChildPeriodChunk
}

// Position is part of the check. An absent position cannot hide a bad row
// elsewhere in the same inventory.
func classifyPublishedChildChunks(
	ctx context.Context, chunks []repository.ChildPeriodChunk, layout childChunkLayout,
) (publishedChildChunks, error) {
	result := publishedChildChunks{ordered: make([]repository.ChildPeriodChunk, layout.count)}
	present := make([]bool, layout.count)
	for _, chunk := range chunks {
		index := chunk.Index
		if index < 0 || index >= layout.count || present[index] ||
			uint64(len(chunk.Periods)) != layout.width*common.HashLength {
			result.wrong = append(result.wrong, chunk)
			continue
		}
		present[index] = true
		runs := childRunsFromChunks([]repository.ChildPeriodChunk{chunk})
		actual, err := runs.rangeRoot(ctx, 0, layout.width, uint32(disputePeriodHeight))
		if err != nil {
			return publishedChildChunks{}, err
		}
		if actual != chunk.SpanRoot {
			result.wrong = append(result.wrong, chunk)
			continue
		}
		result.ordered[index] = chunk
	}
	for index, ok := range present {
		if !ok {
			result.missing = append(result.missing, int32(index))
		}
	}
	return result, nil
}

func (c publishedChildChunks) verifiedRuns(
	ctx context.Context, opening repository.ChildOpening, height uint64,
) (disputeHashRuns, error) {
	if len(c.missing) != 0 || len(c.wrong) != 0 || !opening.Valid() {
		return nil, fmt.Errorf("cannot authenticate an incomplete child publication")
	}
	runs := childRunsFromChunks(c.ordered)
	periodCount := childPeriodCount(height)
	middle := periodCount >> 1
	left, err := runs.rangeRoot(ctx, 0, middle, uint32(disputePeriodHeight))
	if err != nil {
		return nil, err
	}
	right, err := runs.rangeRoot(ctx, middle, periodCount, uint32(disputePeriodHeight))
	if err != nil {
		return nil, err
	}
	if left != opening.Left || right != opening.Right {
		return nil, fmt.Errorf("child period chunks fold to [%s, %s], want [%s, %s]", left, right, opening.Left, opening.Right)
	}
	return runs, nil
}

func publishedChildJoinSiblings(
	ctx context.Context, opening repository.ChildOpening, periods disputeHashRuns, raw []byte, childHeight uint64,
) ([]common.Hash, error) {
	if len(raw) != len(repository.ChildJoinProof{})*common.HashLength {
		return nil, fmt.Errorf("child join proof has %d bytes, want %d", len(raw), len(repository.ChildJoinProof{})*common.HashLength)
	}
	finalPos := uint64(1)<<childHeight - 1
	periodCount := childPeriodCount(childHeight)
	proof := merkle.Leaf(opening.FinalStateHash, new(big.Int).SetUint64(finalPos))
	for raw := range slices.Chunk(raw, common.HashLength) {
		proof.PushHash(common.Hash(raw))
	}
	period, err := periods.rangeRoot(ctx, periodCount-1, periodCount, uint32(disputePeriodHeight))
	if err != nil {
		return nil, err
	}
	if !proof.VerifyRoot(period) {
		return nil, fmt.Errorf("child join proof does not match the last period %s", period)
	}
	for height := uint64(disputePeriodHeight); height < childHeight; height++ {
		start := (finalPos>>height ^ 1) << (height - disputePeriodHeight)
		width := uint64(1) << (height - disputePeriodHeight)
		hash, err := periods.rangeRoot(ctx, start, start+width, uint32(disputePeriodHeight))
		if err != nil {
			return nil, err
		}
		proof.PushHash(hash)
	}
	left, right, err := proof.BuildRootChildren()
	if err != nil {
		return nil, err
	}
	if left != opening.Left || right != opening.Right || !proof.VerifyRoot(opening.Root) {
		return nil, fmt.Errorf("child join proof differs from the published opening")
	}
	return proof.Siblings, nil
}

func equalPublishedChild(a, b repository.ChildOpening) bool {
	return a.Attempt == b.Attempt && a.ProofSession == b.ProofSession && sameChildOpening(a, b)
}
