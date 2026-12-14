// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

type childChunkRow struct {
	Index   int32
	Periods []byte
	Span    []byte
	End     []byte
	Session uuid.UUID
}

func readChildChunkRows(t *testing.T, r *PostgresRepository, key repository.ChildOpeningKey, attempt int32) []childChunkRow {
	t.Helper()
	rows, err := r.db.Query(t.Context(), `SELECT chunk_index,periods,span_root::bytea,end_state_hash::bytea,session
		FROM prt_child_period_chunk WHERE application_id=$1 AND epoch_index=$2::text::uint64
		AND base_cycle=$3::text::uint256 AND attempt=$4 ORDER BY chunk_index`,
		key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String(), attempt)
	require.NoError(t, err)
	defer rows.Close()
	var out []childChunkRow
	for rows.Next() {
		var row childChunkRow
		var s pgtype.UUID
		require.NoError(t, rows.Scan(&row.Index, &row.Periods, &row.Span, &row.End, &s))
		row.Session = s.Bytes
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

func expectChildChunkRows(chunks []repository.ChildPeriodChunk, session uuid.UUID) []childChunkRow {
	out := make([]childChunkRow, len(chunks))
	for i, c := range chunks {
		s := c.Session
		if session != uuid.Nil {
			s = session
		}
		out[i] = childChunkRow{Index: c.Index, Periods: c.Periods, Span: c.SpanRoot.Bytes(), End: c.EndStateHash.Bytes(), Session: s}
	}
	return out
}

func childChunkPayload(seed byte, n int) []byte {
	p := make([]byte, 32*n)
	for i := range p {
		p[i] = seed ^ byte(i*7)
	}
	return p
}

// A sequence where adjacent chunks differ in exactly one field. Runs:
// [0] [1-4] [5 end only] [6 span only] [7-9 periods only, then equal] [10-11].
func childChunkSequence(session uuid.UUID) []repository.ChildPeriodChunk {
	h := func(b byte) common.Hash {
		var hash common.Hash
		hash[0], hash[31] = b, b
		return hash
	}
	c := func(i int32, p []byte, s, e common.Hash) repository.ChildPeriodChunk {
		return repository.ChildPeriodChunk{Index: i, Periods: p, SpanRoot: s, EndStateHash: e, Session: session}
	}
	pa, p1, p7, p10 := childChunkPayload(1, 4), childChunkPayload(2, 4), childChunkPayload(3, 4), childChunkPayload(4, 4)
	return []repository.ChildPeriodChunk{
		c(0, pa, h(0xa0), h(0xe0)),
		c(1, p1, h(0xa1), h(0xe1)), c(2, p1, h(0xa1), h(0xe1)), c(3, p1, h(0xa1), h(0xe1)), c(4, p1, h(0xa1), h(0xe1)),
		c(5, p1, h(0xa1), h(0xe5)),
		c(6, p1, h(0xa6), h(0xe5)),
		c(7, p7, h(0xa6), h(0xe5)), c(8, p7, h(0xa6), h(0xe5)), c(9, p7, h(0xa6), h(0xe5)),
		c(10, p10, h(0xaa), h(0xea)), c(11, p10, h(0xaa), h(0xea)),
	}
}

func TestStoreChildProgressExpandsExactChunks(t *testing.T) {
	r, _, _, key := childCollectionFixture(t)
	facts, session := progressFacts(), progressSession()
	chunks := childChunkSequence(session.ID)
	attempt, err := r.StoreChildProgress(t.Context(), key, facts, 0, session, chunks, 12)
	require.NoError(t, err)
	require.Equal(t, expectChildChunkRows(chunks, session.ID), readChildChunkRows(t, r, key, attempt))

	// Continuous: identical content across a session boundary must keep each
	// chunk's own session.
	r2, _, _, key2 := childCollectionFixture(t)
	s1, s2 := progressSession(), progressSession()
	coll := newChildCollection(repotest.UniqueHash(), repotest.UniqueHash())
	same := childChunkPayload(9, 2)
	coll.Chunks = []repository.ChildPeriodChunk{
		{Index: 0, Periods: same, SpanRoot: common.Hash{1}, EndStateHash: common.Hash{2}, Session: s1.ID},
		{Index: 1, Periods: same, SpanRoot: common.Hash{1}, EndStateHash: common.Hash{2}, Session: s1.ID},
		{Index: 2, Periods: same, SpanRoot: common.Hash{1}, EndStateHash: common.Hash{2}, Session: s2.ID},
		{Index: 3, Periods: same, SpanRoot: common.Hash{1}, EndStateHash: common.Hash{2}, Session: s2.ID},
	}
	coll.Sessions = []repository.ChildSession{s1, s2}
	opening, err := r2.StoreChildContinuousCollection(t.Context(), key2, coll)
	require.NoError(t, err)
	require.Equal(t, expectChildChunkRows(coll.Chunks, uuid.Nil), readChildChunkRows(t, r2, key2, opening.Attempt))
}

func TestStoreChildProgressComparesEveryOverlappingChunk(t *testing.T) {
	type comparisonCase struct {
		name           string
		changedDurable bool
		from, index    int
	}
	flip := func(c *repository.ChildPeriodChunk, field string) {
		switch field {
		case "periods":
			c.Periods = bytes.Clone(c.Periods)
			c.Periods[5] ^= 0xff
		case "span":
			c.SpanRoot[7] ^= 0xff
		case "end":
			c.EndStateHash[9] ^= 0xff
		}
	}
	cases := []comparisonCase{
		{name: "distinct chunk", index: 0},
		{name: "distinct mid", from: 3, index: 6},
		{name: "inside compact run", changedDurable: true, from: 1, index: 3},
		{name: "last of compact run", changedDurable: true, from: 7, index: 9},
		{name: "first of compact run", changedDurable: true, from: 1, index: 1},
		{name: "distinct against durable run", from: 7, index: 8},
	}
	for _, field := range []string{"periods", "span", "end"} {
		for _, test := range cases {
			t.Run(test.name+"/"+field, func(t *testing.T) {
				r, _, _, key := childCollectionFixture(t)
				ctx := t.Context()
				facts, owner, other := progressFacts(), progressSession(), progressSession()
				durable := childChunkSequence(owner.ID)
				resend := childChunkSequence(other.ID)[test.from:]
				if test.changedDurable {
					flip(&durable[test.index], field)
				} else {
					flip(&resend[test.index-test.from], field)
				}
				attempt, err := r.StoreChildProgress(ctx, key, facts, 0, owner, durable, 14)
				require.NoError(t, err)
				before := readChildChunkRows(t, r, key, attempt)
				require.Equal(t, expectChildChunkRows(durable, owner.ID), before)

				tail := repository.ChildPeriodChunk{
					Index: 12, Periods: childChunkPayload(7, 1), SpanRoot: common.Hash{12},
					EndStateHash: common.Hash{12}, Session: other.ID,
				}
				resend = append(resend, tail)
				tail.Index++
				resend = append(resend, tail)
				number, err := r.StoreChildProgress(ctx, key, facts, attempt, other, resend, 14)
				require.ErrorIs(t, err, repository.ErrChildChunkConflict)
				require.Contains(t, err.Error(), fmt.Sprintf("chunk %d:", test.index))
				require.Equal(t, attempt, number)
				require.Equal(t, before, readChildChunkRows(t, r, key, attempt), "no part of the range is appended")
				view, err := r.GetChildAttempt(ctx, key, facts)
				require.NoError(t, err)
				require.Equal(t, repository.ChildCheckChunkConflict, view.Attempt.FailedCheck)
				require.Equal(t, other.ID, view.Attempt.FailedSession)
			})
		}
	}

	t.Run("identical overlap from another session appends only the suffix", func(t *testing.T) {
		r, _, _, key := childCollectionFixture(t)
		ctx := t.Context()
		facts, owner, other := progressFacts(), progressSession(), progressSession()
		all := childChunkSequence(owner.ID)
		attempt, err := r.StoreChildProgress(ctx, key, facts, 0, owner, all[:6], 12)
		require.NoError(t, err)
		resend := append([]repository.ChildPeriodChunk(nil), all[2:]...)
		for i := range resend {
			resend[i].Session = other.ID
		}
		_, err = r.StoreChildProgress(ctx, key, facts, attempt, other, resend, 12)
		require.NoError(t, err)
		want := append(expectChildChunkRows(all[:6], owner.ID), expectChildChunkRows(all[6:], other.ID)...)
		require.Equal(t, want, readChildChunkRows(t, r, key, attempt))
		requireChildProgressRows(t, r, key, 1, 2, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11)
	})
}
