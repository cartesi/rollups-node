// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math"
	"math/bits"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

type childChunkLayout struct {
	width, count uint64
}

func childPeriodLayout(height uint64) (childChunkLayout, error) {
	if height < disputePeriodHeight || height-disputePeriodHeight >= 64 {
		return childChunkLayout{}, fmt.Errorf("invalid child height %d for period chunks", height)
	}
	const maxPeriodsPerChunk = 1024
	periods := uint64(1) << (height - disputePeriodHeight)
	width := min(periods, maxPeriodsPerChunk)
	count := periods / width
	if count > uint64(math.MaxInt32)+1 {
		return childChunkLayout{}, fmt.Errorf("child height %d exceeds the chunk index limit", height)
	}
	return childChunkLayout{width: width, count: count}, nil
}

func encodeChildChunks(ctx context.Context, runs disputeHashRuns, root common.Hash) ([]repository.ChildPeriodChunk, error) {
	layout, err := childPeriodLayout(childDisputeHeight)
	if err != nil {
		return nil, err
	}
	chunks := make([]repository.ChildPeriodChunk, 0, layout.count)
	run := 0
	for index := uint64(0); index < layout.count; index++ {
		start := index * layout.width
		end := start + layout.width
		span, err := runs.rangeRoot(ctx, start, end, uint32(disputePeriodHeight))
		if err != nil {
			return nil, err
		}
		payload := make([]byte, 0, layout.width*common.HashLength)
		for pos := start; pos < end; pos++ {
			if pos == runs[run].end {
				run++
			}
			payload = append(payload, runs[run].hash[:]...)
		}
		chunks = append(chunks, repository.ChildPeriodChunk{
			Index:   int32(index),
			Periods: payload, SpanRoot: span,
		})
	}
	if err := verifyChildChunkRoot(chunks, layout, root); err != nil {
		return nil, err
	}
	return chunks, nil
}

func decodeChildChunks(ctx context.Context, chunks []repository.ChildPeriodChunk, root common.Hash) (disputeHashRuns, error) {
	layout, err := childPeriodLayout(childDisputeHeight)
	if err != nil {
		return nil, err
	}
	if uint64(len(chunks)) != layout.count {
		return nil, fmt.Errorf("expected %d period chunks, got %d", layout.count, len(chunks))
	}
	var runs disputeHashRuns
	for index, chunk := range chunks {
		if int(chunk.Index) != index || uint64(len(chunk.Periods)) != layout.width*common.HashLength {
			return nil, fmt.Errorf("invalid layout for period chunk %d", index)
		}
		start := uint64(index) * layout.width
		pos := start
		for offset := 0; offset < len(chunk.Periods); offset += common.HashLength {
			period := common.Hash(chunk.Periods[offset : offset+common.HashLength])
			pos++
			runs = runs.appendRoot(period, pos)
		}
		span, err := runs.rangeRoot(ctx, start, pos, uint32(disputePeriodHeight))
		if err != nil {
			return nil, err
		}
		if span != chunk.SpanRoot {
			return nil, fmt.Errorf("period chunk %d has root %s, expected %s", index, span, chunk.SpanRoot)
		}
	}
	if err := verifyChildChunkRoot(chunks, layout, root); err != nil {
		return nil, err
	}
	return runs, nil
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
