// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"sort"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

type childChunkLayout struct {
	width uint64
	count int32
}

// childPeriodLayout splits the child's periods into chunks of at most 1024.
// planDisputeChild matches the stored height to the checked factory row. The
// check, the fill and the diagnosis of one child use this one layout.
func childPeriodLayout(height uint64) (childChunkLayout, error) {
	if height < disputePeriodHeight || height-disputePeriodHeight >= 64 {
		return childChunkLayout{}, fmt.Errorf("invalid child height %d for period chunks", height)
	}
	const maxPeriodsPerChunk = 1024
	periods := childPeriodCount(height)
	width := min(periods, maxPeriodsPerChunk)
	count := periods / width
	if count > uint64(math.MaxInt32) {
		return childChunkLayout{}, fmt.Errorf("child height %d exceeds the chunk index limit", height)
	}
	return childChunkLayout{width: width, count: int32(count)}, nil
}

func encodeChildChunks(ctx context.Context, height uint64, runs disputeHashRuns, root common.Hash) ([]repository.ChildPeriodChunk, error) {
	layout, err := childPeriodLayout(height)
	if err != nil {
		return nil, err
	}
	chunks := make([]repository.ChildPeriodChunk, 0, layout.count)
	for index := int32(0); index < layout.count; index++ {
		start := uint64(index) * layout.width
		chunk, err := encodeChildChunk(ctx, runs, start, start+layout.width)
		if err != nil {
			return nil, err
		}
		chunk.Index = index
		chunks = append(chunks, chunk)
	}
	if err := verifyChildChunkRoot(chunks, layout, root); err != nil {
		return nil, err
	}
	return chunks, nil
}

func encodeChildChunk(ctx context.Context, runs disputeHashRuns, start, end uint64) (repository.ChildPeriodChunk, error) {
	span, err := runs.rangeRoot(ctx, start, end, uint32(disputePeriodHeight))
	if err != nil {
		return repository.ChildPeriodChunk{}, err
	}
	payload := make([]byte, 0, (end-start)*common.HashLength)
	run := sort.Search(len(runs), func(i int) bool { return runs[i].end > start })
	for pos := start; pos < end; pos++ {
		if pos == runs[run].end {
			run++
		}
		payload = append(payload, runs[run].hash[:]...)
	}
	return repository.ChildPeriodChunk{Periods: payload, SpanRoot: span}, nil
}

// The caller already checked the durable sequence and each chunk's span root.
func childRunsFromChunks(chunks []repository.ChildPeriodChunk) disputeHashRuns {
	var runs disputeHashRuns
	var period uint64
	for _, chunk := range chunks {
		for offset := 0; offset < len(chunk.Periods); offset += common.HashLength {
			period++
			runs = runs.appendRoot(common.Hash(chunk.Periods[offset:offset+common.HashLength]), period)
		}
	}
	return runs
}

func verifyChildChunkRoot(chunks []repository.ChildPeriodChunk, layout childChunkLayout, expected common.Hash) error {
	var builder merkle.StreamingBuilder
	height := uint32(disputePeriodHeight) + uint32(bits.TrailingZeros64(layout.width)) //nolint:gosec // At most 64 bits.
	for _, chunk := range chunks {
		if err := builder.Append(merkle.OpaqueTree(chunk.SpanRoot, height)); err != nil {
			return err
		}
	}
	tree, err := builder.Build()
	if err != nil {
		return err
	}
	if tree.RootHash != expected {
		return fmt.Errorf("composed period chunks have root %s, expected %s", tree.RootHash, expected)
	}
	return nil
}
