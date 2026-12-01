// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type childWorkStage uint8

const (
	loadChildPeriods childWorkStage = iota + 1
	replayChildPeriods
	closeChildPeriods
	proveChildJoin
)

// The planner owns this state. Workers publish their results on its thread.
// Replay without a header produces a pending candidate with a tree, proof,
// and chunks. A write failure keeps all four for the next attempt.
// A successful write sets opening and clears pending and chunks.
// With an existing opening, a failed chunk check sets chunkError, which
// remains the reason for recovery. Matching replay restores the tree in
// memory without creating a new candidate.
type childCollectionState struct {
	opening    *repository.ChildOpening
	pending    *repository.ChildOpening
	tree       *childDisputeTree
	proof      *merkle.Proof
	chunks     []repository.ChildPeriodChunk
	chunkError error
	terminal   bool
}

func (s *delivery) childCollection(
	ctx context.Context, key repository.ChildOpeningKey, initial, final common.Hash,
) (*childCollectionState, error) {
	state := s.childCollections[key]
	if state != nil {
		// A change in the local root can leave an unpublished candidate
		// from the old path. An existing durable header is immutable.
		if state.pending == nil || state.pending.InitialHash == initial && state.pending.FinalStateHash == final {
			return state, nil
		}
	}
	opening, err := s.childOpenings.GetChildOpening(ctx, key)
	if err != nil {
		return nil, err
	}
	if s.childCollections == nil {
		s.childCollections = make(map[repository.ChildOpeningKey]*childCollectionState)
	}
	state = &childCollectionState{opening: opening}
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
	needsJoin             bool
	ownCommitmentObserved bool
}

func (s *delivery) childWork(
	work childCollectionWork, stage childWorkStage,
	prepare func(context.Context) (disputePreparation, error), complete func(disputePreparation),
) error {
	var joinMargin uint64
	if work.expires == work.closes && work.child.Snapshot.AcceptsJoins {
		budget := work.path.budgets[work.child.Level]
		joinMargin = budget.ResponseBudget + min(budget.CommitmentBudget, math.MaxUint64-budget.ResponseBudget)
	}
	base := work.key.BaseCycle.ToBig()
	request := disputeWorkRequest{
		key: disputeWorkKey{
			application: work.key.ApplicationID, address: work.path.app.IApplicationAddress, epoch: work.key.EpochIndex,
			tournament: work.child.Address, parentMatch: work.path.parentMatch, childStage: stage,
			facts: crypto.Keccak256Hash(work.child.InitialHash[:], work.final[:], base.Bytes()),
		},
		freeUntil: disputeFreeBudgetEnd(work.child.StartInstant, joinMargin),
		expiresAt: work.expires, sendBlocks: s.disputeBudget.leafTiming(true).proofBlocks,
		joinClose: work.closes, baseCycle: base.String(), prepare: prepare, complete: complete,
		needsJoin: work.needsJoin, ownCommitmentObserved: work.ownCommitmentObserved, shared: true,
	}
	worker := s.disputeWorker
	if (stage == loadChildPeriods || stage == closeChildPeriods) && s.storedDisputeWorker != nil {
		worker = s.storedDisputeWorker
	}
	_, _, err := worker.offer(request)
	return err
}

func (s *delivery) loadChildCollection(work childCollectionWork, state *childCollectionState) error {
	header := *state.opening
	return s.childWork(work, loadChildPeriods, func(ctx context.Context) (disputePreparation, error) {
		saved, err := s.childOpenings.GetChildCollection(ctx, work.key)
		if errors.Is(err, repository.ErrChildEpochTerminal) {
			return disputePreparation{terminal: true}, nil
		}
		if err != nil {
			return disputePreparation{}, err
		}
		if saved == nil || !sameChildOpening(saved.Opening, header) {
			return disputePreparation{}, nil
		}
		runs, err := decodeChildChunks(ctx, saved.Chunks, header.Root)
		if err != nil {
			return disputePreparation{chunkError: err}, ctx.Err()
		}
		tree := s.disputeReplay.restoreChildTree(work.path.app, work.path.epoch, work.position, runs)
		return disputePreparation{tree: tree}, nil
	}, func(result disputePreparation) {
		state.terminal = result.terminal
		state.tree, state.chunkError = result.tree, result.chunkError
		if result.chunkError != nil {
			s.Logger.Error("PRT stored child period chunks do not verify", "condition", "prt_child_chunk_invalid",
				"application", work.path.app.IApplicationAddress, "epoch", work.key.EpochIndex,
				"tournament", work.child.Address, "base_cycle", work.key.BaseCycle.ToBig(),
				"root", header.Root, "deadline_block", work.expires, "error", result.chunkError)
		}
		if !state.terminal && state.tree == nil && state.chunkError == nil {
			// The header changed between the cheap read and the snapshot.
			// Read the current header on the next pass.
			s.forgetChildCollection(work.key, state)
		}
	})
}

func sameChildOpening(a, b repository.ChildOpening) bool {
	return a.Root == b.Root && a.Left == b.Left && a.Right == b.Right &&
		a.InitialHash == b.InitialHash && a.FinalStateHash == b.FinalStateHash
}

func (s *delivery) replayChildCollection(work childCollectionWork, state *childCollectionState) error {
	retained := state.opening
	return s.childWork(work, replayChildPeriods, func(ctx context.Context) (disputePreparation, error) {
		tree, err := s.disputeReplay.buildChildTree(ctx, work.path.app, work.path.epoch, work.child, work.final)
		if err != nil {
			return disputePreparation{}, err
		}
		if retained != nil {
			root, err := tree.periods.rangeRoot(ctx, 0, disputePeriodsPerChild, uint32(disputePeriodHeight))
			if err != nil {
				return disputePreparation{}, err
			}
			if root != retained.Root {
				return disputePreparation{}, &childOpeningConflictError{retained: retained.Root, recalculated: root}
			}
			return disputePreparation{tree: tree, opening: *retained, recovered: true}, nil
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
		chunks, err := encodeChildChunks(ctx, tree.periods, opening.Root)
		return disputePreparation{tree: tree, proof: proof, opening: opening, chunks: chunks}, err
	}, func(result disputePreparation) {
		state.tree, state.proof = result.tree, result.proof
		if retained == nil {
			state.pending, state.chunks = &result.opening, result.chunks
		}
	})
}

func (s *delivery) closeChildCollection(work childCollectionWork, state *childCollectionState) error {
	candidate := repository.ChildCollection{Opening: *state.pending, Chunks: state.chunks}
	if state.proof != nil {
		copy(candidate.JoinProof[:], state.proof.Siblings)
	}
	return s.childWork(work, closeChildPeriods, func(ctx context.Context) (disputePreparation, error) {
		err := s.childOpenings.StoreChildCollection(ctx, work.key, candidate)
		switch {
		case errors.Is(err, repository.ErrChildEpochTerminal):
			return disputePreparation{terminal: true}, nil
		case errors.Is(err, repository.ErrChildOpeningConflict):
			// An immutable header appeared after the first read. Resolve it
			// through the same read path as a cold process.
			return disputePreparation{}, nil
		default:
			return disputePreparation{opening: candidate.Opening}, err
		}
	}, func(result disputePreparation) {
		state.pending, state.chunks = nil, nil
		switch {
		case result.terminal:
			*state = childCollectionState{terminal: true}
		case !result.opening.Valid():
			s.forgetChildCollection(work.key, state)
		default:
			state.opening = &result.opening
		}
	})
}

func (s *delivery) forgetChildCollection(key repository.ChildOpeningKey, state *childCollectionState) {
	if s.childCollections[key] == state {
		delete(s.childCollections, key)
	}
}

func (s *delivery) prepareChildJoinProof(work childCollectionWork, state *childCollectionState) error {
	tree, root := state.tree, state.opening.Root
	return s.childWork(work, proveChildJoin, func(ctx context.Context) (disputePreparation, error) {
		proof, err := verifiedChildJoinProof(ctx, tree, work.final)
		if err == nil && proof.BuildRoot() != root {
			err = fmt.Errorf("child join proof does not match stored root %s", root)
		}
		return disputePreparation{proof: proof}, err
	}, func(result disputePreparation) {
		state.proof = result.proof
	})
}

func verifiedChildJoinProof(ctx context.Context, tree *childDisputeTree, expected common.Hash) (*merkle.Proof, error) {
	proof, err := tree.proof(ctx, (1<<childDisputeHeight)-1)
	if err != nil {
		return nil, err
	}
	if proof.Node != expected {
		return nil, &childChainCheckError{"last_leaf", expected, proof.Node, tree.runtime}
	}
	return proof, nil
}
