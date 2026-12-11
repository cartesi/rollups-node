// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

type childWorkStage uint8

const (
	replayChildPeriods childWorkStage = iota + 1
	closeChildPeriods
	proveChildJoin
	replayPublishedChildArtifact
)

// The planner owns this state. Workers publish their results on its thread.
// Prepared bytes live here only until the writer resolves publication. The
// stored header can guide STEP or timeouts, but tree calls read the rows again.
type childCollectionState struct {
	joinProof     repository.ChildJoinProof
	closeFailures uint8
	closeWarned   time.Time
	opening       *repository.ChildOpening
	pending       *repository.ChildOpening
	chunks        []repository.ChildPeriodChunk
	sessions      []repository.ChildSession
	proofSession  repository.ChildSession
	prepared      map[repository.ChildFacts]*preparedChildReplay
	terminal      bool
}

func (s *delivery) childCollection(
	ctx context.Context, key repository.ChildOpeningKey, initial, final common.Hash,
) (*childCollectionState, error) {
	opening, err := s.childOpenings.GetChildOpening(ctx, key)
	if err != nil {
		return nil, err
	}
	state := s.childCollections[key]
	if state != nil && opening != nil {
		*state = childCollectionState{opening: opening}
		return state, nil
	}
	if state != nil {
		state.opening = nil
		// A change in the local root can leave an unpublished candidate
		// from the old path. An existing durable header is immutable.
		if state.pending == nil || state.pending.InitialHash == initial && state.pending.FinalStateHash == final {
			return state, nil
		}
	}
	if s.childCollections == nil {
		s.childCollections = make(map[repository.ChildOpeningKey]*childCollectionState)
	}
	var prepared map[repository.ChildFacts]*preparedChildReplay
	if state != nil && opening == nil {
		prepared = state.prepared
	}
	state = &childCollectionState{opening: opening, prepared: prepared}
	if opening == nil || opening.Valid() {
		s.childCollections[key] = state
	}
	return state, nil
}

type childCollectionWork struct {
	path                  disputePath
	child                 *model.Tournament
	position              disputePosition
	final                 common.Hash
	key                   repository.ChildOpeningKey
	closes, expires       uint64
	ownCommitmentObserved bool
	writeNotice           *childWriteNotice // Set by replayChildCollection. Nil in other stages.
}

func (s *delivery) childRequestKey(work childCollectionWork, stage childWorkStage) disputeWorkKey {
	generation := work.path.generation
	if stage != proveChildJoin {
		generation = common.Hash{}
	}
	return disputeWorkKey{
		application: work.key.ApplicationID, address: work.path.app.IApplicationAddress, epoch: work.key.EpochIndex,
		tournament: work.child.Address, parentMatch: work.path.parentMatch, childStage: stage,
		facts: crypto.Keccak256Hash(generation[:], work.child.InitialHash[:], work.final[:], work.key.BaseCycle.ToBig().Bytes()),
	}
}

func (s *delivery) childWork(
	work childCollectionWork, stage childWorkStage,
	prepare func(context.Context) (disputePreparation, error), complete func(disputePreparation),
) error {
	var joinMargin uint64
	if work.expires == work.closes && work.child.Snapshot.AcceptsJoins {
		budget := work.path.assessment.Evidence.Rows[work.child.Level]
		joinMargin = budget.ResponseBudget + min(budget.CommitmentBudget, math.MaxUint64-budget.ResponseBudget)
	}
	base := work.key.BaseCycle.ToBig()
	request := disputeWorkRequest{
		key:             s.childRequestKey(work, stage),
		childOpeningKey: work.key,
		metadataError:   func(err error) { s.receiveChildMetadataError(work, err) },
		freeUntil:       disputeFreeBudgetEnd(work.child.StartInstant, joinMargin),
		expiresAt:       work.expires, sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks,
		joinClose: work.closes, baseCycle: base.String(), prepare: prepare, complete: complete,
		ownCommitmentObserved: work.ownCommitmentObserved, childWriteNotice: work.writeNotice, shared: true,
	}
	worker := s.disputeWorker
	if stage == closeChildPeriods {
		worker = s.storedDisputeWorker
	}
	return worker.offer(request)
}

func sameChildOpening(a, b repository.ChildOpening) bool {
	return a.Root == b.Root && a.Left == b.Left && a.Right == b.Right &&
		a.InitialHash == b.InitialHash && a.FinalStateHash == b.FinalStateHash
}

func (s *delivery) replayChildCollection(work childCollectionWork, state *childCollectionState) error {
	facts := work.facts()
	prepared := state.prepared[facts]
	if prepared != nil {
		work.writeNotice = prepared.notice
	}
	if work.writeNotice == nil {
		work.writeNotice = newChildWriteNotice(work)
	}
	return s.childWork(work, replayChildPeriods, func(ctx context.Context) (disputePreparation, error) {
		return s.prepareChildReplay(ctx, work, prepared)
	}, func(result disputePreparation) {
		if s.childCollections[work.key] != state {
			return
		}
		switch {
		case result.terminal:
			*state = childCollectionState{terminal: true}
		case result.storedOpening:
			*state = childCollectionState{opening: &result.opening}
		case result.childPrepared != nil:
			if state.prepared == nil {
				state.prepared = make(map[repository.ChildFacts]*preparedChildReplay)
			}
			state.prepared[facts] = result.childPrepared
		default:
			delete(state.prepared, facts)
			if !result.opening.Valid() {
				return
			}
			state.pending, state.chunks, state.sessions = &result.opening, result.chunks, result.childSessions
			state.proofSession, state.joinProof = result.childProofSession, result.childJoinProof
		}
	})
}

func (s *delivery) prepareContinuousChild(
	ctx context.Context, work childCollectionWork,
) (disputePreparation, error) {
	tree, err := s.disputeReplay.buildChildTree(ctx, work.path.app, work.path.epoch, work.child, work.final)
	if err != nil {
		return disputePreparation{}, err
	}
	var proofRuntime repository.ChildRuntimeEvidence
	tree.open = func(ctx context.Context, period uint64) (disputeHashRuns, error) {
		runs, evidence, err := s.disputeReplay.openChildPeriod(ctx, work.path.app, work.path.epoch, work.position, period, nil)
		proofRuntime = evidence
		return runs, err
	}
	proof, err := verifiedChildJoinProof(ctx, tree, work.final)
	if err != nil {
		return disputePreparation{}, err
	}
	left, right, err := proof.BuildRootChildren()
	if err != nil {
		return disputePreparation{}, err
	}
	opening := repository.ChildOpening{
		Root: proof.BuildRoot(), Left: left, Right: right, InitialHash: work.child.InitialHash,
		FinalStateHash: work.final, Runtime: tree.runtime,
	}
	chunks, err := encodeChildChunks(ctx, tree.height, tree.periods, opening.Root)
	if err != nil {
		return disputePreparation{}, err
	}
	result, err := childOpeningCandidate(ctx, tree, proof, opening)
	if err != nil {
		return disputePreparation{}, err
	}
	result.chunks = chunks
	collector, err := uuid.NewRandom()
	if err != nil {
		return disputePreparation{}, fmt.Errorf("identify continuous child collector: %w", err)
	}
	prover, err := uuid.NewRandom()
	if err != nil {
		return disputePreparation{}, fmt.Errorf("identify continuous child prover: %w", err)
	}
	result.childSessions = []repository.ChildSession{{ID: collector, Runtime: tree.runtime}}
	result.childProofSession = repository.ChildSession{ID: prover, Runtime: proofRuntime}
	for i := range chunks {
		chunks[i].Session = collector
	}
	return result, nil
}

func (s *delivery) closeChildCollection(work childCollectionWork, state *childCollectionState) error {
	candidate := repository.ChildCollection{
		Opening: *state.pending, Chunks: state.chunks, Sessions: state.sessions, ProofSession: state.proofSession,
		JoinProof: state.joinProof,
	}
	return s.childWork(work, closeChildPeriods, func(ctx context.Context) (disputePreparation, error) {
		opening := candidate.Opening
		var err error
		switch {
		case opening.Attempt != 0:
			layout, layoutErr := childPeriodLayout(work.child.Height)
			if layoutErr != nil {
				return disputePreparation{}, layoutErr
			}
			opening, err = s.childAttempts.CloseChildAttempt(ctx, work.key, opening, layout.count,
				candidate.JoinProof, candidate.ProofSession)
		default:
			opening, err = s.childAttempts.StoreChildContinuousCollection(ctx, work.key, candidate)
		}
		switch {
		case errors.Is(err, repository.ErrChildEpochTerminal):
			return disputePreparation{terminal: true}, nil
		case errors.Is(err, repository.ErrChildOpeningConflict), errors.Is(err, repository.ErrChildAttemptMarked),
			errors.Is(err, repository.ErrChildAttemptOutdated), errors.Is(err, repository.ErrChildInvalidPrefix):
			// An immutable header appeared after the first read. Resolve it
			// through the same read path as a cold process.
			return disputePreparation{}, nil
		case errors.Is(err, repository.ErrLockTimeout), errors.Is(err, repository.ErrChildCommitUncertain):
			return disputePreparation{childCloseRetry: true}, nil
		case err != nil && ctx.Err() == nil && !errors.Is(err, repository.ErrChildAttemptMetadataMissing):
			// Keep the verified material for a database retry. Operational
			// failures here do not use or penalize the machine slot.
			return disputePreparation{childCloseRetry: true, childCloseFailure: err}, nil
		default:
			return disputePreparation{opening: opening}, err
		}
	}, func(result disputePreparation) {
		if s.childCollections[work.key] != state ||
			state.opening != nil && !equalPublishedChild(*state.opening, result.opening) {
			return
		}
		if result.childCloseRetry {
			if result.childCloseFailure == nil {
				return // The candidate awaits a conclusive database result.
			}
			state.closeFailures = min(state.closeFailures+1, artifactWriteFailureLimit)
			if state.closeFailures == artifactWriteFailureLimit && warningDue(state.closeWarned) {
				state.closeWarned = time.Now()
				s.reportDisputeArtifact("prt_dispute_artifact_store_failed", work.key,
					"check the database write", work.expires, result.childCloseFailure,
					"application", work.path.app.IApplicationAddress, "application_id", work.key.ApplicationID,
					"epoch", work.key.EpochIndex, "base_cycle", work.key.BaseCycle.ToBig(), "tournament", work.child.Address)
			}
			return
		}
		state.closeFailures = 0
		state.pending, state.chunks, state.sessions = nil, nil, nil
		state.joinProof, state.proofSession = repository.ChildJoinProof{}, repository.ChildSession{}
		switch {
		case result.terminal:
			*state = childCollectionState{terminal: true}
		case !result.opening.Valid():
			s.forgetChildCollection(work.key, state)
		default:
			state.opening = &result.opening
			if result.opening.ProofSession == candidate.ProofSession.ID {
				var proof []byte
				for _, sibling := range candidate.JoinProof {
					proof = append(proof, sibling[:]...)
				}
				receipt := childArtifactWrite{opening: result.opening}
				if pending := s.childArtifactWrites[work.key]; pending != nil && equalPublishedChild(pending.opening, result.opening) {
					receipt = *pending
				}
				receipt.proof = new(sha256.Sum256(proof))
				s.keepChildArtifactWrite(work.key, &receipt)
			}
		}
	})
}

func (s *delivery) forgetChildCollection(key repository.ChildOpeningKey, state *childCollectionState) {
	if s.childCollections[key] == state {
		delete(s.childCollections, key)
	}
}

func verifiedChildJoinProof(ctx context.Context, tree *childDisputeTree, expected common.Hash) (*merkle.Proof, error) {
	proof, err := tree.proof(ctx, (uint64(1)<<tree.height)-1)
	if err != nil {
		return nil, err
	}
	if proof.Node != expected {
		return nil, &childChainCheckError{phase: childCheckPhaseLastLeaf, expected: expected, actual: proof.Node, runtime: tree.runtime}
	}
	return proof, nil
}

func childOpeningCandidate(
	ctx context.Context, tree *childDisputeTree, proof *merkle.Proof, opening repository.ChildOpening,
) (disputePreparation, error) {
	result := disputePreparation{opening: opening}
	if uint64(len(proof.Siblings)) != tree.height {
		return disputePreparation{}, fmt.Errorf("invalid child proof height %d", len(proof.Siblings))
	}
	copy(result.childJoinProof[:], proof.Siblings)
	// Use the same validation that reads the published proof. Only the
	// lower siblings travel to the writer and survive a write failure.
	raw := make([]byte, 0, len(result.childJoinProof)*common.HashLength)
	for _, sibling := range result.childJoinProof {
		raw = append(raw, sibling[:]...)
	}
	if _, err := publishedChildJoinSiblings(ctx, opening, tree.periods, raw, tree.height); err != nil {
		return disputePreparation{}, err
	}
	return result, nil
}
