// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestChildPeriodLayout(t *testing.T) {
	for _, test := range []struct {
		height uint64
		want   childChunkLayout
	}{
		{38, childChunkLayout{1024, 256}},
		{30, childChunkLayout{1024, 1}},
		{29, childChunkLayout{512, 1}},
		{27, childChunkLayout{128, 1}},
		{20, childChunkLayout{1, 1}},
	} {
		got, err := childPeriodLayout(test.height)
		require.NoError(t, err)
		require.Equal(t, test.want, got)
	}
	for _, height := range []uint64{19, 62, 84} {
		_, err := childPeriodLayout(height)
		require.Error(t, err)
	}
}

func TestChildPeriodChunksMatchIndependentRoot(t *testing.T) {
	a, b, c := common.HexToHash("0x1a"), common.HexToHash("0x2b"), common.HexToHash("0x3c")
	runs := disputeHashRuns{{a, 1023}, {b, 1025}, {c, disputePeriodsPerChild}}
	want := merkletest.Root([]merkletest.Run{
		{Hash: a, Count: 1023}, {Hash: b, Count: 2}, {Hash: c, Count: 262144 - 1025},
	}, 18)
	chunks, err := encodeChildChunks(t.Context(), childDisputeHeight, runs, want)
	require.NoError(t, err)
	require.Len(t, chunks, 256)
	require.Equal(t, bytes.Repeat(a[:], 1023), chunks[0].Periods[:1023*32])
	require.Equal(t, b[:], chunks[0].Periods[1023*32:])
	require.Equal(t, b[:], chunks[1].Periods[:32])
	require.Equal(t, bytes.Repeat(c[:], 1023), chunks[1].Periods[32:])
	require.Equal(t, merkletest.Root([]merkletest.Run{{Hash: a, Count: 1023}, {Hash: b, Count: 1}}, 10), chunks[0].SpanRoot)
	layout := childChunkLayout{width: 1024, count: 256}
	opening := repository.ChildOpening{Root: want,
		Left: merkletest.Root([]merkletest.Run{
			{Hash: a, Count: 1023}, {Hash: b, Count: 2}, {Hash: c, Count: 131072 - 1025},
		}, 17),
		Right: merkletest.Root([]merkletest.Run{{Hash: c, Count: 131072}}, 17),
	}
	checked, err := classifyPublishedChildChunks(t.Context(), chunks, layout)
	require.NoError(t, err)
	decompressed, err := checked.verifiedRuns(t.Context(), opening, childDisputeHeight)
	require.NoError(t, err)
	require.Equal(t, runs, decompressed)

	for _, test := range []struct {
		name   string
		change func([]repository.ChildPeriodChunk) []repository.ChildPeriodChunk
	}{
		{"missing chunk", func(rows []repository.ChildPeriodChunk) []repository.ChildPeriodChunk { return rows[1:] }},
		{"wrong index", func(rows []repository.ChildPeriodChunk) []repository.ChildPeriodChunk {
			rows[1].Index = 0
			return rows
		}},
		{"wrong size", func(rows []repository.ChildPeriodChunk) []repository.ChildPeriodChunk {
			rows[1].Periods = rows[1].Periods[:32]
			return rows
		}},
		{"changed root", func(rows []repository.ChildPeriodChunk) []repository.ChildPeriodChunk {
			rows[1].SpanRoot = a
			return rows
		}},
		{"changed payload with valid span", func(rows []repository.ChildPeriodChunk) []repository.ChildPeriodChunk {
			rows[1].Periods = bytes.Repeat(b[:], 1024)
			rows[1].SpanRoot = merkletest.Root([]merkletest.Run{{Hash: b, Count: 1024}}, 10)
			return rows
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			changed := test.change(append([]repository.ChildPeriodChunk{}, chunks...))
			checked, err := classifyPublishedChildChunks(t.Context(), changed, layout)
			require.NoError(t, err)
			_, err = checked.verifiedRuns(t.Context(), opening, childDisputeHeight)
			require.Error(t, err)
		})
	}
}

func TestChildPeriodChunksPreserveShortAndFullRows(t *testing.T) {
	a, b := common.HexToHash("0x1a"), common.HexToHash("0x2b")
	for _, test := range []struct {
		height, otherHeight, periodCount uint64
		log2Periods                      uint32
	}{
		{29, 30, 512, 9}, {30, 29, 1024, 10},
	} {
		t.Run(fmt.Sprint(test.height), func(t *testing.T) {
			runs := disputeHashRuns{{a, test.periodCount - 1}, {b, test.periodCount}}
			want := merkletest.Root([]merkletest.Run{
				{Hash: a, Count: test.periodCount - 1}, {Hash: b, Count: 1},
			}, test.log2Periods)
			chunks, err := encodeChildChunks(t.Context(), test.height, runs, want)
			require.NoError(t, err)
			require.Len(t, chunks, 1)
			require.Equal(t, test.periodCount*common.HashLength, uint64(len(chunks[0].Periods)))
			require.Equal(t, want, chunks[0].SpanRoot)
			half := test.periodCount / 2
			opening := repository.ChildOpening{Root: want,
				Left: merkletest.Root([]merkletest.Run{{Hash: a, Count: half}}, test.log2Periods-1),
				Right: merkletest.Root([]merkletest.Run{
					{Hash: a, Count: half - 1}, {Hash: b, Count: 1},
				}, test.log2Periods-1),
			}
			layout, err := childPeriodLayout(test.height)
			require.NoError(t, err)
			checked, err := classifyPublishedChildChunks(t.Context(), chunks, layout)
			require.NoError(t, err)
			got, err := checked.verifiedRuns(t.Context(), opening, test.height)
			require.NoError(t, err)
			require.Equal(t, runs, got)

			otherLayout, err := childPeriodLayout(test.otherHeight)
			require.NoError(t, err)
			checked, err = classifyPublishedChildChunks(t.Context(), chunks, otherLayout)
			require.NoError(t, err)
			_, err = checked.verifiedRuns(t.Context(), opening, test.otherHeight)
			require.ErrorContains(t, err, "incomplete child publication")
		})
	}
}
