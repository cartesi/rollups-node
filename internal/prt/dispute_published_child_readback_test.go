// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// Model the server digest independently of the bytes returned to the reader.
type publishedChildReadbackRepo struct {
	*childPlannerStore
	periodDigest    []byte
	periodDigestErr error
	chunkDigests    map[int32][sha256.Size]byte
	requestedPeriod *uint64
	requestedChunks []int32
}

func (s *publishedChildReadbackRepo) GetPublishedChild(
	ctx context.Context, key repository.ChildOpeningKey, query repository.PublishedChildQuery,
) (*repository.PublishedChildSnapshot, error) {
	snapshot, err := s.childPlannerStore.GetPublishedChild(ctx, key, query)
	if err != nil || snapshot == nil {
		return snapshot, err
	}
	if query.PeriodDigest != nil {
		s.requestedPeriod = query.PeriodDigest()
		if s.requestedPeriod != nil {
			snapshot.PeriodDigest, snapshot.PeriodDigestError = s.periodDigest, s.periodDigestErr
		}
	}
	if query.ChunkDigests != nil {
		s.requestedChunks = query.ChunkDigests()
		snapshot.ChunkDigests = s.chunkDigests
	}
	return snapshot, nil
}

func TestPublishedChildPeriodReadbackUsesServerDigest(t *testing.T) {
	for _, tc := range []struct {
		name, wantAction string
		digestErr        error
		digestChanged    bool
	}{
		{name: "reader rejected bytes the server still reads intact", wantAction: inspectArtifactDecoder},
		{name: "server reads changed bytes", digestChanged: true, wantAction: restoreArtifactStorage},
		{name: "server reports an index failure", digestErr: &pgconn.PgError{Code: "XX002"},
			wantAction: "identify the index in the server log and rebuild it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChildPlannerFixture()
			opening := f.seedPublishedChild(t)
			work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
			candidate, err := encodeDisputePeriod(disputeHashRuns{{hash: f.end, end: 1 << disputePeriodHeight}})
			require.NoError(t, err)
			delivered, err := encodeDisputePeriod(disputeHashRuns{{hash: f.wrong, end: 1 << disputePeriodHeight}})
			require.NoError(t, err)
			f.store.periods[0] = delivered
			expected, changed := sha256.Sum256(candidate), sha256.Sum256(delivered)
			store := &publishedChildReadbackRepo{childPlannerStore: f.store, periodDigest: expected[:], periodDigestErr: tc.digestErr}
			switch {
			case tc.digestErr != nil:
				store.periodDigest = nil
			case tc.digestChanged:
				store.periodDigest = changed[:]
			}
			f.d.childArtifacts = store
			pending := childArtifactWrite{opening: opening, periods: map[uint64]childPeriodWrite{
				0: {root: model.RepeatedStateHashRoot(f.end, disputePeriodHeight), confirmed: true,
					receipt: repository.ChildPeriodReceipt{Digest: expected}},
			}}
			assembled, err := f.d.readPublishedChildArtifact(t.Context(), work, opening, false, func(
				ctx context.Context, tree *childDisputeTree,
			) ([]byte, error) {
				_, err := tree.subtree(ctx, 0, 0)
				return nil, err
			}, pending, false)
			require.NoError(t, err)
			require.Empty(t, assembled.data)
			require.Equal(t, new(uint64(0)), store.requestedPeriod)
			require.Len(t, assembled.childArtifact.notices, 1)
			notice := assembled.childArtifact.notices[0]
			require.Equal(t, artifactReadbackInvalid, notice.condition)
			require.Equal(t, tc.wantAction, notice.action)
			require.Equal(t, fmt.Sprintf("%x", expected), notice.expectedDigest)
			if tc.digestErr != nil {
				require.Equal(t, "XX002", notice.sqlstate)
				require.Equal(t, artifactDigestUnavailable, notice.digest)
			} else {
				require.Equal(t, fmt.Sprintf("%x", store.periodDigest), notice.digest)
			}
			require.ErrorContains(t, notice.err, "folds to")
			require.Equal(t, pending.periods[0], assembled.childArtifact.write.periods[0])
			require.Empty(t, f.store.periodWrites)
		})
	}
}

func TestPublishedChildFoldChecksAcknowledgedChunkBeforeCollectionDiagnosis(t *testing.T) {
	f := newChildPlannerFixture()
	opening := f.seedPublishedChild(t)
	work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
	const index = 1
	original := f.store.saved.Chunks[index]
	original.Session = uuid.UUID{0x12}
	layout, err := childPeriodLayout(childDisputeHeight)
	require.NoError(t, err)
	wrongPeriod := model.RepeatedStateHashRoot(f.wrong, disputePeriodHeight)
	changed, err := encodeChildChunk(t.Context(), disputeHashRuns{{hash: wrongPeriod, end: layout.width}}, 0, layout.width)
	require.NoError(t, err)
	changed.Index, changed.Session = index, original.Session
	f.store.saved.Chunks[index] = changed
	expected, observed := repository.ChildChunkDigest(original), repository.ChildChunkDigest(changed)
	store := &publishedChildReadbackRepo{
		childPlannerStore: f.store, chunkDigests: map[int32][sha256.Size]byte{index: observed},
	}
	f.d.childArtifacts = store
	pending := childArtifactWrite{opening: opening, confirmed: true,
		receipts: []repository.ChildChunkReceipt{{Index: index, Session: original.Session, Digest: expected}}}
	assembled, err := f.d.readPublishedChildArtifact(t.Context(), work, opening, true, nil, pending, false)
	require.NoError(t, err)
	require.Empty(t, assembled.childArtifact.siblings)
	require.Equal(t, []int32{index}, store.requestedChunks)
	require.Len(t, assembled.childArtifact.notices, 1)
	notice := assembled.childArtifact.notices[0]
	require.EqualValues(t, index, notice.index)
	require.Equal(t, artifactReadbackInvalid, notice.condition)
	require.Equal(t, restoreArtifactStorage, notice.action)
	require.Equal(t, fmt.Sprintf("%x", expected), notice.expectedDigest)
	require.Equal(t, fmt.Sprintf("%x", observed), notice.digest)
	require.False(t, notice.collection, "a confirmed changed chunk takes precedence over the collection-wide repair")
	require.Equal(t, pending.receipts, assembled.childArtifact.write.receipts)
	require.Zero(t, f.store.chunkWrites)
}

func TestPublishedChildReportsOneMissingJoinProof(t *testing.T) {
	f := newChildPlannerFixture()
	opening := f.seedPublishedChild(t)
	f.store.saved.JoinProof = repository.ChildJoinProof{}
	work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key, expires: 160}
	result, err := f.d.readPublishedChildArtifact(t.Context(), work, opening, true, nil, childArtifactWrite{opening: opening}, false)
	require.NoError(t, err)
	require.Empty(t, result.childArtifact.siblings)
	require.Len(t, result.childArtifact.notices, 1)
	f.d.reportChildArtifactNotices(work, opening, result.childArtifact.notices)
	require.Contains(t, f.logs.String(), "condition=prt_dispute_artifact_missing")
	require.Contains(t, f.logs.String(), " count=1 ")
	require.Contains(t, f.logs.String(), " deadline_block=160 ")
}

func TestOccupiedChildPeriodWaitsForReadbackWithoutReportingFailure(t *testing.T) {
	f := newChildPlannerFixture()
	opening := f.seedPublishedChild(t)
	f.store.writeErr = repository.ErrDisputeArtifactOccupied
	const index = uint64(1)
	payload := []byte{1, 2, 3}
	work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key}
	pending := childArtifactWrite{
		opening: opening, periods: map[uint64]childPeriodWrite{index: {payload: payload}}, failures: 1,
	}
	result := new(childPublishedResult)
	f.d.flushChildArtifactWrite(t.Context(), work, &pending, nil, []uint64{index}, result)
	require.Len(t, f.store.periodWrites, 1)
	require.Equal(t, payload, pending.periods[index].payload)
	require.False(t, pending.periods[index].confirmed)
	require.EqualValues(t, 1, pending.failures)
	require.Empty(t, result.notices)
	require.False(t, result.clearWrite)
}

type childArtifactCommitResultStore struct {
	repository.ChildArtifactRepository
	periodReceipt repository.ChildPeriodReceipt
	chunkReceipts []repository.ChildChunkReceipt
	err           error
}

func (s childArtifactCommitResultStore) StoreOpenedChildPeriod(
	context.Context, repository.ChildOpeningKey, repository.ChildOpening, uint64, []byte,
) (repository.ChildPeriodReceipt, error) {
	return s.periodReceipt, s.err
}

func (s childArtifactCommitResultStore) StorePublishedChildChunks(
	context.Context, repository.ChildOpeningKey, repository.ChildOpening, []repository.ChildPeriodChunk, []repository.ChildSession,
) ([]repository.ChildChunkReceipt, error) {
	return s.chunkReceipts, s.err
}

func TestChildArtifactFlushDistinguishesCommitOutcome(t *testing.T) {
	t.Run("period commit response lost while worker context remains valid", func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key}
		const index = uint64(1)
		payload := []byte{1, 2, 3}
		receipt := repository.ChildPeriodReceipt{Index: index, Digest: sha256.Sum256(payload)}
		f.d.childArtifacts = childArtifactCommitResultStore{
			ChildArtifactRepository: f.store, periodReceipt: receipt,
			err: fmt.Errorf("lost response after RETURNING: %w", repository.ErrChildCommitUncertain),
		}
		pending := childArtifactWrite{
			opening: opening, periods: map[uint64]childPeriodWrite{index: {payload: payload}}, failures: 1,
		}
		result := new(childPublishedResult)
		f.d.flushChildArtifactWrite(t.Context(), work, &pending, nil, []uint64{index}, result)
		require.NoError(t, t.Context().Err())
		require.Equal(t, receipt, pending.periods[index].receipt)
		require.Equal(t, payload, pending.periods[index].payload)
		require.False(t, pending.periods[index].confirmed)
		require.EqualValues(t, 1, pending.failures)
		require.Empty(t, result.notices)
	})

	t.Run("chunk commit rejected after RETURNING", func(t *testing.T) {
		f := newChildPlannerFixture()
		opening := f.seedPublishedChild(t)
		work := childCollectionWork{path: f.path, child: f.batch.Tournament, key: f.key}
		chunk := f.store.saved.Chunks[0]
		chunks := []repository.ChildPeriodChunk{chunk}
		receipts := []repository.ChildChunkReceipt{{Index: chunk.Index, Session: chunk.Session, Digest: repository.ChildChunkDigest(chunk)}}
		commitFailure := &pgconn.PgError{Code: "23514", Message: "deferred constraint rejected the commit"}
		f.d.childArtifacts = childArtifactCommitResultStore{
			ChildArtifactRepository: f.store, chunkReceipts: receipts, err: commitFailure,
		}
		pending := childArtifactWrite{opening: opening, chunks: chunks, failures: 1}
		result := new(childPublishedResult)
		f.d.flushChildArtifactWrite(t.Context(), work, &pending, chunks, nil, result)
		require.NoError(t, t.Context().Err())
		require.Equal(t, receipts, pending.receipts)
		require.False(t, pending.confirmed)
		require.Equal(t, chunks, pending.chunks)
		require.EqualValues(t, 2, pending.failures)
		require.Len(t, result.notices, 1)
		require.Equal(t, "prt_dispute_artifact_store_failed", result.notices[0].condition)
		require.ErrorIs(t, result.notices[0].err, commitFailure)
	})
}
