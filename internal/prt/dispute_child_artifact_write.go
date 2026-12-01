// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5/pgconn"
)

type childArtifactWrite struct {
	opening   repository.ChildOpening
	proof     *[sha256.Size]byte
	chunks    []repository.ChildPeriodChunk
	sessions  []repository.ChildSession
	periods   map[uint64]childPeriodWrite
	receipts  []repository.ChildChunkReceipt
	confirmed bool
	failures  uint8
	warnedAt  time.Time
}

type childPeriodWrite struct {
	root      common.Hash
	payload   []byte
	receipt   repository.ChildPeriodReceipt
	confirmed bool
}

func (s *delivery) scheduleChildArtifactReplay(
	ctx context.Context, request disputeWorkRequest, work childCollectionWork, opening repository.ChildOpening,
	need childArtifactNeed,
) error {
	writable, err := s.checkChildArtifactWrite(ctx, work, &opening)
	if err != nil {
		return errors.Join(errDisputeDataUnavailable, err)
	}
	if !writable {
		return nil
	}
	request.replayConsumer = request.key
	request.replayOpening = &opening
	request.key = s.childRequestKey(work, replayPublishedChildArtifact)
	if need.period != nil {
		// A cached job for period p cannot satisfy a sibling's need for q.
		request.key.facts = crypto.Keccak256Hash(request.key.facts[:], binary.BigEndian.AppendUint64(nil, *need.period))
	}
	pendingAtOffer := s.childArtifactWrites[work.key]
	request.handoff = false
	request.shared = len(need.chunks) != 0
	request.prepare = func(ctx context.Context) (disputePreparation, error) {
		candidate := &childArtifactWrite{opening: opening}
		if len(need.chunks) != 0 {
			replay, ok := s.disputeReplay.(childFillReplaySource)
			if !ok {
				return disputePreparation{}, errors.New("child replay does not implement localized collection")
			}
			layout, err := childPeriodLayout(childDisputeHeight)
			if err != nil {
				return disputePreparation{}, err
			}
			candidate.chunks, candidate.sessions, err = replay.collectPublishedChildChunks(ctx, work, layout, need.chunks)
			if err != nil {
				return disputePreparation{}, err
			}
		} else {
			period := *need.period
			runs, _, err := s.disputeReplay.openChildPeriod(ctx, work.path.app, work.path.epoch, work.position, period, nil)
			if err != nil {
				return disputePreparation{}, err
			}
			payload, err := encodeDisputePeriod(runs)
			if err != nil {
				return disputePreparation{}, err
			}
			if _, err := decodeDisputePeriod(ctx, payload, need.root); err != nil {
				return disputePreparation{}, fmt.Errorf("decode replayed child period %d: %w", period, err)
			}
			candidate.periods = map[uint64]childPeriodWrite{period: {root: need.root, payload: payload}}
		}
		return disputePreparation{childArtifact: &childPublishedResult{write: candidate}}, nil
	}
	request.complete = func(result disputePreparation) {
		if result.childArtifact == nil || result.childArtifact.write == nil {
			return
		}
		candidate := result.childArtifact.write
		current := s.childArtifactWrites[work.key]
		if current != pendingAtOffer && (current == nil || !equalPublishedChild(current.opening, opening)) {
			return
		}
		if current != nil && equalPublishedChild(current.opening, opening) {
			candidate.proof = current.proof
			candidate.failures, candidate.warnedAt = current.failures, current.warnedAt
			if len(candidate.chunks) == 0 {
				candidate.chunks, candidate.sessions, candidate.receipts, candidate.confirmed =
					current.chunks, current.sessions, current.receipts, current.confirmed
			}
			for index, period := range current.periods {
				if candidate.periods == nil {
					candidate.periods = make(map[uint64]childPeriodWrite)
				}
				if _, found := candidate.periods[index]; !found {
					candidate.periods[index] = period
				}
			}
		}
		s.keepChildArtifactWrite(work.key, candidate)
	}
	return s.disputeWorker.offer(request)
}

func (s *delivery) keepChildArtifactWrite(key repository.ChildOpeningKey, candidate *childArtifactWrite) {
	if candidate == nil ||
		candidate.proof == nil && len(candidate.chunks) == 0 && len(candidate.receipts) == 0 && len(candidate.periods) == 0 {
		delete(s.childArtifactWrites, key)
		return
	}
	if s.childArtifactWrites == nil {
		s.childArtifactWrites = make(map[repository.ChildOpeningKey]*childArtifactWrite)
	}
	s.childArtifactWrites[key] = candidate
}

// A database job can finish after a machine replay for the same publication.
// Keep changes to the reader's snapshot, including read-back receipts, and
// carry over candidates that arrived while that snapshot was being used.
// A single stored worker owns publication and join proof readback. Only the
// separate machine worker can supply new chunks or periods during this read.
func (s *delivery) completeChildArtifactRead(
	key repository.ChildOpeningKey, opening repository.ChildOpening, atOffer *childArtifactWrite, result *childPublishedResult,
) {
	current := s.childArtifactWrites[key]
	if current != atOffer && (current == nil || !equalPublishedChild(current.opening, opening)) {
		return
	}
	if result.clearWrite {
		delete(s.childArtifactWrites, key)
		return
	}
	updated := result.write
	if updated == nil {
		return
	}
	if current != atOffer {
		var original childArtifactWrite
		if atOffer != nil && equalPublishedChild(atOffer.opening, opening) {
			original = *atOffer
		}
		if !sameReplaySlice(current.chunks, original.chunks) {
			updated.chunks, updated.sessions, updated.receipts, updated.confirmed =
				current.chunks, current.sessions, current.receipts, current.confirmed
			result.need.chunks = nil
		}
		for index, period := range current.periods {
			// A replay delivers an immutable payload. The old slice identifies
			// unchanged material even if the reader consumed its own copy.
			if len(period.payload) == 0 || sameReplaySlice(period.payload, original.periods[index].payload) {
				continue
			}
			if updated.periods == nil {
				updated.periods = make(map[uint64]childPeriodWrite)
			}
			updated.periods[index] = period
			if result.need.period != nil && *result.need.period == index && result.need.root == period.root {
				result.need.period = nil
			}
		}
	}
	s.keepChildArtifactWrite(key, updated)
}

func sameReplaySlice[T any](first, second []T) bool {
	return len(first) == len(second) && (len(first) == 0 || &first[0] == &second[0])
}

// A put returns a receipt before an uncertain COMMIT. Only a new snapshot can
// retire it. A row from a confirmed INSERT must never be filled a second time.
func (s *delivery) flushChildArtifactWrite(
	ctx context.Context, work childCollectionWork, write *childArtifactWrite, chunks []repository.ChildPeriodChunk,
	periods []uint64, result *childPublishedResult,
) {
	var err error
	if len(chunks) != 0 {
		var receipts []repository.ChildChunkReceipt
		receipts, err = s.childArtifacts.StorePublishedChildChunks(ctx, work.key, write.opening, chunks, write.sessions)
		if len(receipts) != 0 {
			write.receipts, write.confirmed = receipts, err == nil
		}
		if err == nil {
			write.chunks, write.sessions = nil, nil
		}
	}
	for _, index := range periods {
		if err != nil {
			break
		}
		prior := write.periods[index]
		var receipt repository.ChildPeriodReceipt
		receipt, err = s.childArtifacts.StoreOpenedChildPeriod(ctx, work.key, write.opening, index, prior.payload)
		prior.receipt, prior.confirmed = receipt, err == nil
		if err == nil {
			prior.payload = nil
		}
		write.periods[index] = prior
	}
	var server *pgconn.PgError
	switch {
	case err == nil:
		write.failures = 0
	case errors.Is(err, repository.ErrChildAttemptMetadataMissing):
		result.metadataError = err
	case errors.Is(err, repository.ErrChildEpochTerminal), errors.Is(err, repository.ErrChildOpeningConflict),
		errors.Is(err, repository.ErrNotFound):
		result.clearWrite = true
	case errors.Is(err, repository.ErrDisputeArtifactOccupied):
		// Another writer committed the period. Verify that row in a new read.
	case errors.As(err, &server) && server.Code == "55P03":
		// Wait for the in-flight writer before deciding if a commit failed.
	case ctx.Err() != nil || errors.Is(err, repository.ErrChildCommitUncertain):
		// An interrupted commit is not a confirmed failure.
	default:
		write.failures = min(write.failures+1, artifactWriteFailureLimit)
		if write.failures == artifactWriteFailureLimit && warningDue(write.warnedAt) {
			write.warnedAt = time.Now()
			result.notices = append(result.notices, childArtifactNotice{kind: "collection", condition: "prt_dispute_artifact_store_failed",
				action: "check the database write", err: err})
		}
	}
}

func checkChildChunkReceipts(
	write *childArtifactWrite, view *repository.PublishedChildSnapshot,
) []childArtifactNotice {
	var notices []childArtifactNotice
	for _, receipt := range write.receipts {
		// In the ACK-uncertain case, the session in the same snapshot
		// distinguishes a committed row that was lost from a retryable absence.
		inserted := write.confirmed || slices.Contains(view.Sessions, receipt.Session)
		if !inserted {
			continue
		}
		_, found := slices.BinarySearchFunc(view.Chunks, receipt.Index, func(chunk repository.ChildPeriodChunk, index int32) int {
			return int(chunk.Index) - int(index)
		})
		if !found {
			notices = append(notices, childArtifactNotice{kind: childChunkArtifact,
				index:     uint64(receipt.Index), //nolint:gosec // A confirmed index is nonnegative.
				condition: artifactReadbackInvalid, action: restoreArtifactStorage,
				expectedDigest: fmt.Sprintf("%x", receipt.Digest), digest: artifactDigestUnavailable,
				err: fmt.Errorf("confirmed chunk from session %s is absent, expected digest %x", receipt.Session, receipt.Digest)})
		}
	}
	return notices
}

func childPendingPeriod(
	ctx context.Context, write *childArtifactWrite, fetch func(uint64) ([]byte, error), index uint64, root common.Hash,
	result *childPublishedResult, toWrite *[]uint64,
) (disputeHashRuns, error) {
	raw, err := fetch(index)
	if err != nil {
		return nil, err
	}
	period := write.periods[index]
	if period.root != root {
		period = childPeriodWrite{}
		delete(write.periods, index)
	}
	if raw == nil {
		switch {
		case period.confirmed && period.receipt.Digest != ([sha256.Size]byte{}):
			err := fmt.Errorf("confirmed period is absent, expected digest %x", period.receipt.Digest)
			result.notices = append(result.notices, childArtifactNotice{kind: "period", condition: artifactReadbackInvalid,
				index: index, action: restoreArtifactStorage, err: err,
				expectedDigest: fmt.Sprintf("%x", period.receipt.Digest), digest: artifactDigestUnavailable})
			return nil, err
		case period.payload != nil:
			if !slices.Contains(*toWrite, index) {
				*toWrite = append(*toWrite, index)
			}
			return decodeDisputePeriod(ctx, period.payload, root)
		default:
			result.need.period, result.need.root = &index, root
			return nil, errDisputeReplayRequired
		}
	}
	runs, err := decodeDisputePeriod(ctx, raw, root)
	if err == nil {
		delete(write.periods, index)
		return runs, nil
	}
	notice := childArtifactNotice{
		kind: "period", condition: artifactInvalid, index: index,
		err: err,
	}
	if period.confirmed {
		notice.condition = artifactReadbackInvalid
		notice.expectedDigest = fmt.Sprintf("%x", period.receipt.Digest)
		notice.periodDigestCheck = true
	} else {
		notice.action = "save the period and run the guarded period deletion in the runbook"
		notice.digest = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	result.notices = append(result.notices, notice)
	return nil, err
}
