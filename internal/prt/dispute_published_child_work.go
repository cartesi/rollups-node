// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

// A published tree goes to the stored worker before any subtree is read.
// Each assembly owns a new authenticated view for its whole move.
type publishedChildTree struct {
	childDisputeTree
	work    childCollectionWork
	opening repository.ChildOpening
}

type childArtifactKey struct {
	base    repository.ChildOpeningKey
	attempt int32
	kind    string
	index   uint64
}

type childArtifactNotice struct {
	kind              string
	condition         string
	action            string
	index             uint64
	digest            string
	expectedDigest    string
	digestCheck       *int32
	periodDigestCheck bool
	sqlstate          string
	relation          string
	collectionDigest  string
	missing           []int32
	missingCount      int
	collection        bool
	err               error
}

type childArtifactNeed struct {
	chunks []int32
	period *uint64
	root   common.Hash
}

type childPublishedResult struct {
	opening       repository.ChildOpening
	siblings      []common.Hash
	notices       []childArtifactNotice
	need          childArtifactNeed
	write         *childArtifactWrite
	clearWrite    bool
	metadataError error
}

type childMetadataHold struct {
	cause error
}

const childChunkArtifact = "chunk"

const childMetadataOperatorAction = "Stop the node. Switch to a physical standby that still has the data or restore the storage. " +
	"Rebuild the indexes of the affected table before writing to it again, only if the database remains in use. " +
	"Do not insert the attempt manually."

func (s *delivery) receiveChildMetadataError(work childCollectionWork, err error) {
	var missing *repository.ChildAttemptMetadataMissingError
	if !errors.As(err, &missing) {
		return
	}
	if s.childMetadataHolds == nil {
		s.childMetadataHolds = make(map[repository.ChildOpeningKey]childMetadataHold)
	}
	s.childMetadataHolds[work.key] = childMetadataHold{cause: err}
	if active := s.disputeWorker.active; active != nil && active.request.childOpeningKey == work.key {
		active.supersede()
	}
	s.reportDisputeArtifact("prt_dispute_storage_metadata_missing", work.key, childMetadataOperatorAction, work.expires, err,
		"application", work.path.app.IApplicationAddress, "application_id", work.key.ApplicationID, "epoch", work.key.EpochIndex,
		"base_cycle", work.key.BaseCycle.ToBig(), "attempts", missing.Attempts)
}

// A head refresh within the same pass cannot repeat the preflight. Without
// a conclusive check, a retained base cannot take the machine slot.
func (s *delivery) preflightChildArtifact(
	ctx context.Context, work childCollectionWork, opening *repository.ChildOpening,
) error {
	if s.disputePass != nil {
		if prior, found := s.disputePass.childMetadataChecks[work.key]; found {
			return prior
		}
	}
	ctx, cancel := s.disputeReadContext(ctx)
	defer cancel()
	var err error
	if opening == nil {
		err = s.childArtifacts.CheckChildAttemptCreation(ctx, work.key)
	} else {
		err = s.childArtifacts.CheckPublishedChildAttempt(ctx, work.key, *opening)
	}
	err = disputeReadError(ctx, err)
	if s.disputePass != nil {
		if s.disputePass.childMetadataChecks == nil {
			s.disputePass.childMetadataChecks = make(map[repository.ChildOpeningKey]error)
		}
		s.disputePass.childMetadataChecks[work.key] = err
	}
	if err == nil {
		delete(s.childMetadataHolds, work.key)
	} else if errors.Is(err, repository.ErrChildAttemptMetadataMissing) {
		s.receiveChildMetadataError(work, err)
	} else if hold, retained := s.childMetadataHolds[work.key]; retained {
		s.receiveChildMetadataError(work, hold.cause)
	}
	return err
}

func (s *delivery) checkChildArtifactWrite(ctx context.Context, work childCollectionWork, opening *repository.ChildOpening) (bool, error) {
	err := s.preflightChildArtifact(ctx, work, opening)
	if _, held := s.childMetadataHolds[work.key]; held || errors.Is(err, repository.ErrChildAttemptMetadataMissing) {
		// The hold has its own diagnostic. Only the caller that still needs
		// this artifact has an inconclusive action; the scan remains complete.
		return false, nil
	}
	return err == nil, err
}

func (s *delivery) preparePublishedTreeMove(
	ctx context.Context, request disputeWorkRequest, tree *publishedChildTree, match *model.Match, tournament *model.Tournament,
	local common.Hash, move disputeMove,
) ([]byte, error) {
	if ready, ok := s.disputeHandoff(request.key); ok && len(ready.data) != 0 &&
		ready.childArtifact != nil && equalPublishedChild(tree.opening, ready.childArtifact.opening) {
		return ready.data, nil
	}
	work := tree.work
	work.expires = request.expiresAt
	assemble := func(ctx context.Context, tree *childDisputeTree) ([]byte, error) {
		return prepareDisputeBisection(ctx, tree, tournament, match, local, move)
	}
	return nil, s.offerChildArtifact(ctx, request, work, tree.opening, false, assemble)
}

func (s *delivery) preparePublishedChildJoin(
	ctx context.Context, work childCollectionWork, batch *repository.TournamentEventBatch,
	parent *model.Match, opening repository.ChildOpening,
) ([]plannedAction, error) {
	key := s.childRequestKey(work, proveChildJoin)
	// This key includes the child and its sealed parent, even for two
	// consumers of the same published base.
	ready, ok := s.disputeHandoff(key)
	if !ok || ready.childArtifact == nil || !equalPublishedChild(opening, ready.childArtifact.opening) ||
		len(ready.childArtifact.siblings) == 0 {
		request := disputeWorkRequest{key: key, handoff: true, expiresAt: work.expires, joinClose: work.closes,
			sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks, baseCycle: work.key.BaseCycle.ToBig().String()}
		return nil, s.offerChildArtifact(ctx, request, work, opening, true, nil)
	}
	policy, err := s.policyChildJoinView(ctx, work.path, batch.Tournament, parent.IDHash)
	if err != nil {
		return nil, err
	}
	if commitmentOnPath(policy.Commitments, opening.Root) != nil || !policy.Tournament.Snapshot.AcceptsJoins {
		return nil, nil
	}
	return s.childJoinCall(work.path, batch.Tournament, policy.Tournament, parent.IDHash, disputeOpening{opening.Left, opening.Right},
		ready.childArtifact.siblings, work.final, work.closes)
}

func (s *delivery) offerChildArtifact(
	ctx context.Context, request disputeWorkRequest, work childCollectionWork, opening repository.ChildOpening, join bool,
	move func(context.Context, *childDisputeTree) ([]byte, error),
) error {
	request.childOpeningKey = work.key
	request.handoff = true
	request.metadataError = func(err error) { s.receiveChildMetadataError(work, err) }
	var readOnly bool
	if _, held := s.childMetadataHolds[work.key]; held {
		// A held base stays held on any non-nil preflight error, so checkChildArtifactWrite returns nil.
		writable, _ := s.checkChildArtifactWrite(ctx, work, &opening)
		readOnly = !writable
	}
	if active := s.disputeWorker.active; !readOnly && active != nil && !active.superseded {
		replay := active.request
		if replay.replayOpening != nil && replay.childOpeningKey == work.key && equalPublishedChild(*replay.replayOpening, opening) &&
			(replay.shared || replay.replayConsumer == request.key) {
			// A read miss is a one-pass result. Keep its admitted machine
			// job offered while a current consumer still needs this opening.
			replay.key.tournament, replay.key.parentMatch = request.key.tournament, request.key.parentMatch
			replay.freeUntil, replay.expiresAt, replay.sendBlocks = request.freeUntil, request.expiresAt, request.sendBlocks
			return s.disputeWorker.offer(replay)
		}
	}
	if prior, ok := s.disputeHandoff(request.key); !readOnly && ok && prior.childArtifact != nil &&
		equalPublishedChild(opening, prior.childArtifact.opening) {
		need := prior.childArtifact.need
		if len(need.chunks) != 0 || need.period != nil {
			return s.scheduleChildArtifactReplay(ctx, request, work, opening, need)
		}
	}
	write := childArtifactWrite{opening: opening}
	pending := s.childArtifactWrites[work.key]
	if pending != nil && equalPublishedChild(opening, pending.opening) {
		write = *pending
		write.periods = maps.Clone(pending.periods)
	}
	request.complete = func(result disputePreparation) {
		if artifact := result.childArtifact; artifact != nil {
			if artifact.metadataError != nil {
				s.receiveChildMetadataError(work, artifact.metadataError)
			}
			s.completeChildArtifactRead(work.key, opening, pending, artifact)
			s.reportChildArtifactNotices(work, opening, artifact.notices)
		}
	}
	request.prepare = func(ctx context.Context) (disputePreparation, error) {
		return s.readPublishedChildArtifact(ctx, work, opening, join, move, write, readOnly)
	}
	return s.storedDisputeWorker.offer(request)
}

func (s *delivery) readPublishedChildArtifact(
	ctx context.Context, work childCollectionWork, opening repository.ChildOpening, join bool,
	move func(context.Context, *childDisputeTree) ([]byte, error), write childArtifactWrite, readOnly bool,
) (_ disputePreparation, err error) {
	writeCtx := ctx
	ctx, cancel := s.disputeReadContext(ctx)
	defer func() {
		err = disputeReadError(ctx, err)
		cancel()
	}()
	result := &childPublishedResult{opening: opening, write: &write}
	var data []byte
	var needsDigest, samePublication bool
	var toWriteChunks []repository.ChildPeriodChunk
	var toWritePeriods []uint64
	layout, err := childPeriodLayout(work.child.Height)
	if err != nil {
		return disputePreparation{}, err
	}
	var digests []int32
	query := repository.PublishedChildQuery{
		ChunkCount:   layout.count,
		ChunkDigests: func() []int32 { return digests },
		PeriodDigest: func() *uint64 {
			for i := range result.notices {
				if result.notices[i].periodDigestCheck {
					return &result.notices[i].index
				}
			}
			return nil
		},
		JoinProof:            join,
		JoinProofDigest:      join && write.proof != nil,
		Sessions:             len(write.receipts) != 0,
		NeedCollectionDigest: func(*repository.PublishedChildSnapshot) bool { return needsDigest },
		Inspect: func(view *repository.PublishedChildSnapshot, fetch func(uint64) ([]byte, error)) error {
			if !equalPublishedChild(opening, view.Opening) {
				return nil // A stale result cannot be used against a new publication.
			}
			samePublication = true
			result.notices = append(result.notices, checkChildChunkReceipts(&write, view)...)
			if len(result.notices) != 0 {
				return nil
			}
			chunks, err := classifyPublishedChildChunks(ctx, view.Chunks, layout)
			if err != nil {
				return err
			}
			for _, wrong := range chunks.wrong {
				notice := childArtifactNotice{
					kind: childChunkArtifact, condition: artifactInvalid,
					index:  uint64(wrong.Index), //nolint:gosec // The key is reported even if invalid.
					digest: fmt.Sprintf("%x", repository.ChildChunkDigest(wrong)),
					action: "save the chunk and run the guarded chunk deletion in the runbook",
				}
				if receipt := confirmedChildChunkReceipt(&write, view, wrong); receipt != nil {
					notice = childChunkReadbackNotice(wrong.Index, receipt.Digest,
						errors.New("stored chunk failed its layout or span check"))
					digests = append(digests, wrong.Index)
				}
				result.notices = append(result.notices, notice)
			}
			if len(chunks.wrong) != 0 {
				return nil
			}
			if len(chunks.missing) != 0 {
				toWriteChunks = supplementChildChunks(ctx, &chunks, layout, write.chunks)
				if len(toWriteChunks) != 0 {
					// Authenticate the whole hypothetical collection before a
					// writer can insert its missing positions.
					if _, err := chunks.verifiedRuns(ctx, opening, work.child.Height); err != nil {
						toWriteChunks = nil
						write.chunks, write.sessions = nil, nil
						result.notices = append(result.notices, childArtifactNotice{kind: childChunkArtifact,
							condition: "prt_dispute_artifact_check_failed",
							action:    "restore a runtime that reproduces the opening", err: err})
					} else {
						// The writer checks positions that became occupied again
						// under the attempt lock before inserting the complement.
						toWriteChunks = write.chunks
					}
					return nil
				}
				result.need.chunks = chunks.missing
				result.notices = append(result.notices, childArtifactNotice{
					kind: childChunkArtifact, condition: "prt_dispute_artifact_missing",
					action: "watch the fill and the deadline", missing: chunks.missing, missingCount: len(chunks.missing),
					err: fmt.Errorf("missing child chunks %v", chunks.missing),
				})
				return nil
			}
			periods, err := chunks.verifiedRuns(ctx, opening, work.child.Height)
			if err != nil {
				// Payload and span can agree with each other and still
				// differ from the acknowledged write. Resolve any such
				// receipt before attributing damage to the collection.
				for _, chunk := range chunks.ordered {
					receipt := confirmedChildChunkReceipt(&write, view, chunk)
					if receipt != nil && repository.ChildChunkDigest(chunk) != receipt.Digest {
						result.notices = append(result.notices, childChunkReadbackNotice(chunk.Index, receipt.Digest, err))
						digests = append(digests, chunk.Index)
					}
				}
				if len(digests) != 0 {
					return nil
				}
				needsDigest = true
				result.notices = append(result.notices, childArtifactNotice{
					kind: "collection", condition: artifactInvalid, collection: true, err: err,
					action: "save and remove the whole collection with the guarded SQL; this requires collecting the child again",
				})
				return nil
			}
			write.chunks, write.sessions, write.receipts = nil, nil, nil
			if join {
				result.siblings, err = publishedChildJoinSiblings(ctx, opening, periods, view.JoinProof, work.child.Height)
				switch {
				case err == nil:
					write.proof = nil
				case write.proof != nil:
					notice := childArtifactNotice{
						kind: "join proof", condition: artifactReadbackInvalid, err: err,
						expectedDigest: fmt.Sprintf("%x", *write.proof), digest: artifactDigestUnavailable,
						action: inspectArtifactRead,
					}
					if view.JoinProof == nil {
						notice.missingCount = 1
					}
					if len(view.JoinProofDigest) == sha256.Size {
						notice.digest = fmt.Sprintf("%x", view.JoinProofDigest)
						notice.action = restoreArtifactStorage
						if bytes.Equal(view.JoinProofDigest, write.proof[:]) {
							notice.action = inspectArtifactDecoder
						}
					}
					result.notices = append(result.notices, notice)
				default:
					needsDigest = true
					notice := childArtifactNotice{kind: "join proof", condition: artifactInvalid,
						action: "save and remove the collection with the guarded join proof SQL", collection: true, err: err}
					if view.JoinProof == nil {
						notice.condition = "prt_dispute_artifact_missing"
						notice.action = "save and remove the whole collection with the guarded SQL"
						notice.missingCount = 1
					} else {
						notice.digest = fmt.Sprintf("%x", sha256.Sum256(view.JoinProof))
					}
					result.notices = append(result.notices, notice)
				}
				return nil
			}
			tree := &childDisputeTree{height: work.child.Height, periods: periods}
			tree.open = func(ctx context.Context, index uint64) (disputeHashRuns, error) {
				root, err := periods.rangeRoot(ctx, index, index+1, uint32(disputePeriodHeight))
				if err != nil {
					return nil, err
				}
				return childPendingPeriod(ctx, &write, fetch, index, root, result, &toWritePeriods)
			}
			data, err = move(ctx, tree)
			if errors.Is(err, errDisputeReplayRequired) || len(result.notices) != 0 {
				toWritePeriods = nil
				return nil
			}
			return err
		},
	}
	view, err := s.childArtifacts.GetPublishedChild(ctx, work.key, query)
	if errors.Is(err, repository.ErrChildEpochTerminal) {
		return disputePreparation{terminal: true}, nil
	}
	if err != nil {
		cause := disputeReadDiagnosis(err)
		if cause.condition != "" {
			notice := func(kind string, index uint64, cause disputeStorageDiagnosis, err error) childArtifactNotice {
				return childArtifactNotice{
					kind: kind, index: index, condition: cause.condition, action: cause.action,
					sqlstate: cause.sqlstate, relation: cause.relation, digest: artifactDigestUnavailable, err: err,
				}
			}
			var isolated *repository.ChildChunkReadError
			if errors.As(err, &isolated) {
				for _, index := range slices.Sorted(maps.Keys(isolated.Failed)) {
					failed := isolated.Failed[index]
					position := disputeReadDiagnosis(failed)
					if position.condition == "" {
						position = cause
					}
					// The diagnostic enumerates nonnegative indices.
					result.notices = append(result.notices, notice(childChunkArtifact, uint64(index), position, failed)) //nolint:gosec
				}
				if len(isolated.Unchecked) != 0 {
					result.notices = append(result.notices, notice("collection", 0, cause,
						fmt.Errorf("unchecked chunks %v: %w", isolated.Unchecked, err)))
				}
			}
			if len(result.notices) == 0 {
				result.notices = append(result.notices, notice("collection", 0, cause, err))
			}
			return disputePreparation{childArtifact: result}, nil
		}
		return disputePreparation{}, err
	}
	if ctx.Err() != nil {
		return disputePreparation{}, ctx.Err()
	}
	if !samePublication {
		result.clearWrite = true
	}
	if view != nil {
		for i := range result.notices {
			notice := &result.notices[i]
			if notice.collection && needsDigest && view.CollectionDigestError == nil {
				notice.collectionDigest = fmt.Sprintf("%x", view.CollectionDigest)
			}
			if notice.digestCheck != nil {
				digest, found := view.ChunkDigests[*notice.digestCheck]
				var raw []byte
				if found {
					raw = digest[:]
				}
				finishChildArtifactReadbackNotice(notice, raw, view.ChunkDigestError)
			} else if notice.periodDigestCheck {
				finishChildArtifactReadbackNotice(notice, view.PeriodDigest, view.PeriodDigestError)
			}
		}
	}
	if len(toWriteChunks) != 0 || len(toWritePeriods) != 0 {
		// The read transaction is closed. The put rechecks the publication.
		// A move computed with any candidate data cannot be handed off.
		data, result.siblings = nil, nil
		if !readOnly {
			s.flushChildArtifactWrite(writeCtx, work, &write, toWriteChunks, toWritePeriods, result)
		}
	}
	return disputePreparation{childArtifact: result, data: data}, nil
}

func supplementChildChunks(
	ctx context.Context, current *publishedChildChunks, layout childChunkLayout, candidate []repository.ChildPeriodChunk,
) []repository.ChildPeriodChunk {
	if len(candidate) == 0 {
		return nil
	}
	replayed, err := classifyPublishedChildChunks(ctx, candidate, layout)
	if err != nil || len(replayed.wrong) != 0 {
		return nil
	}
	var writes []repository.ChildPeriodChunk
	for _, chunk := range candidate {
		stored := current.ordered[chunk.Index]
		if stored.Periods != nil && (stored.SpanRoot != chunk.SpanRoot || !bytes.Equal(stored.Periods, chunk.Periods)) {
			return nil
		}
	}
	for _, index := range current.missing {
		chunk := replayed.ordered[index]
		if chunk.Periods == nil {
			return nil
		}
		writes = append(writes, chunk)
	}
	for _, chunk := range writes {
		current.ordered[chunk.Index] = chunk
	}
	current.missing = nil
	return writes
}

func confirmedChildChunkReceipt(
	write *childArtifactWrite, view *repository.PublishedChildSnapshot, chunk repository.ChildPeriodChunk,
) *repository.ChildChunkReceipt {
	for i := range write.receipts {
		receipt := &write.receipts[i]
		if receipt.Index == chunk.Index && receipt.Session == chunk.Session &&
			(write.confirmed || slices.Contains(view.Sessions, receipt.Session)) {
			return receipt
		}
	}
	return nil
}

func childChunkReadbackNotice(index int32, expected [sha256.Size]byte, err error) childArtifactNotice {
	return childArtifactNotice{
		kind: childChunkArtifact, condition: artifactReadbackInvalid,
		index:          uint64(index), //nolint:gosec // The receipt records a checked position.
		expectedDigest: fmt.Sprintf("%x", expected), digestCheck: &index, err: err,
	}
}

func finishChildArtifactReadbackNotice(notice *childArtifactNotice, digest []byte, err error) {
	notice.digest, notice.action = artifactDigestUnavailable, inspectArtifactRead
	notice.err = errors.Join(notice.err, err)
	cause := disputeReadDiagnosis(err)
	notice.sqlstate, notice.relation = cause.sqlstate, cause.relation
	if cause.action != "" {
		notice.action = cause.action
	}
	if len(digest) == sha256.Size {
		notice.digest = fmt.Sprintf("%x", digest)
		if notice.digest == notice.expectedDigest {
			notice.action = inspectArtifactDecoder
		} else {
			notice.action = restoreArtifactStorage
		}
	}
}

func (s *delivery) reportChildArtifactNotices(work childCollectionWork, opening repository.ChildOpening, notices []childArtifactNotice) {
	for _, notice := range notices {
		key := childArtifactKey{base: work.key, attempt: opening.Attempt, kind: notice.kind, index: notice.index}
		s.reportDisputeArtifact(notice.condition, key, notice.action, work.expires, notice.err,
			"application", work.path.app.IApplicationAddress, "application_id", work.key.ApplicationID, "epoch", work.key.EpochIndex,
			"base_cycle", work.key.BaseCycle.ToBig(), "attempt", opening.Attempt, "artifact", notice.kind,
			"tournament", work.child.Address, "count", notice.missingCount, "missing_indices", notice.missing,
			"index", notice.index, "observed_sha256", notice.digest, "expected_sha256", notice.expectedDigest,
			"observed_collection_sha256", notice.collectionDigest, "sqlstate", notice.sqlstate, "relation", notice.relation)
	}
}
