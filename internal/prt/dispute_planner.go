// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
)

type disputeMove uint8

const (
	waitForDisputeMove disputeMove = iota
	advanceDisputeMatch
	sealDisputeLeaf
	sealDisputeInner
	proveDisputeLeaf
	winDisputeByTimeout
	returnDisputeChild
	eliminateTimedOutMatch
	eliminateDisputeChild
	joinDisputeChild
)

// disputeDecision carries the legal inclusion window. A wait for a timeout
// carries the same window but does not authorize publication before it opens.
type disputeDecision struct {
	move          disputeMove
	opensAt       uint64
	expiresAt     uint64
	awaitProof    bool
	reserveSigner bool
	budgetMissed  bool
}

type leafTiming struct {
	proofReady    bool
	proofBlocks   uint64
	timeoutBlocks uint64
}

type disputeBudget struct {
	preparation, proofPublication, timeoutPublication uint64
}

func (b disputeBudget) leafTiming(ready bool) leafTiming {
	proof := max(b.proofPublication, 1)
	if !ready {
		proof += min(math.MaxUint64-proof, max(b.preparation, 1))
	}
	return leafTiming{proofReady: ready, proofBlocks: proof, timeoutBlocks: max(b.timeoutPublication, 1)}
}

func canIncludeBefore(head, blocks, expiry uint64) bool {
	return head < expiry && max(blocks, 1) < expiry-head
}

// planLeafAction uses exclusive expiry for both clocks. The sender must first
// simulate the timeout in a block in which it is legal. It cannot include a
// transaction in a block it already observed.
func planLeafAction(head, ownExpiry, opponentExpiry uint64, timing leafTiming) disputeDecision {
	if head >= ownExpiry {
		return disputeDecision{}
	}
	if head >= opponentExpiry {
		if !canIncludeBefore(head, 1, ownExpiry) {
			return disputeDecision{opensAt: opponentExpiry, expiresAt: ownExpiry, budgetMissed: true}
		}
		return disputeDecision{move: winDisputeByTimeout, opensAt: opponentExpiry, expiresAt: ownExpiry,
			budgetMissed: !canIncludeBefore(head, timing.timeoutBlocks, ownExpiry)}
	}

	proofExpiry := min(ownExpiry, opponentExpiry)
	proofFits := canIncludeBefore(head, timing.proofBlocks, proofExpiry)
	if opponentExpiry < ownExpiry && !proofFits && canIncludeBefore(opponentExpiry, timing.timeoutBlocks, ownExpiry) {
		return disputeDecision{opensAt: opponentExpiry, expiresAt: ownExpiry, reserveSigner: true}
	}

	decision := disputeDecision{expiresAt: proofExpiry, budgetMissed: !proofFits}
	if canIncludeBefore(head, 1, proofExpiry) {
		if timing.proofReady {
			decision.move = proveDisputeLeaf
		} else {
			decision.awaitProof = true
		}
	}
	return decision
}

func timeoutWinner(one, two, head uint64) model.MatchTimeoutOutcome {
	switch {
	case head >= one && head >= two:
		return model.MatchTimeoutEliminateBoth
	case head >= one:
		return model.MatchTimeoutTwoWins
	case head >= two:
		return model.MatchTimeoutOneWins
	default:
		return model.MatchTimeoutNone
	}
}

func matchSide(match *model.Match, commitment common.Hash) model.CommitmentSide {
	switch commitment {
	case match.CommitmentOne:
		return model.CommitmentSideOne
	case match.CommitmentTwo:
		return model.CommitmentSideTwo
	default:
		return ""
	}
}

func planDisputeAction(
	head uint64, kind model.TournamentKind, match *model.Match, local common.Hash,
	one, two CommitmentStanding, timing leafTiming,
) (disputeDecision, error) {
	if match.Snapshot.AsOfBlock != head {
		return disputeDecision{}, fmt.Errorf("match snapshot block %d differs from action block %d", match.Snapshot.AsOfBlock, head)
	}
	side := matchSide(match, local)
	switch match.Snapshot.Phase {
	case model.MatchPhaseUninitialized:
		return disputeDecision{}, nil
	case model.MatchPhaseBisecting, model.MatchPhaseReadyToSeal:
		return planBisectionAction(head, kind, match.Snapshot, side, one, two)
	case model.MatchPhaseSealed:
		if kind == model.TournamentKindNonLeaf {
			if match.Snapshot.TimeoutOutcome != model.MatchTimeoutNone || match.Snapshot.DeferredCharge != 0 {
				return disputeDecision{}, fmt.Errorf("sealed parent has a timeout outcome")
			}
			return disputeDecision{}, nil
		}
		leaf := match.LeafSeal
		sealed := match.Snapshot.Sealed
		if kind != model.TournamentKindLeaf || leaf == nil || sealed == nil || !one.ClockRunning || !two.ClockRunning ||
			leaf.AgreeState != sealed.AgreeState || leaf.DivergencePosition != sealed.DivergencePosition ||
			leaf.FinalStateOne != sealed.FinalStateOne || leaf.FinalStateTwo != sealed.FinalStateTwo ||
			leaf.DeadlineOne <= leaf.BlockNumber || leaf.DeadlineTwo <= leaf.BlockNumber ||
			leaf.DeadlineOne != one.ClockDeadline || leaf.DeadlineTwo != two.ClockDeadline ||
			leaf.EliminableAt != max(leaf.DeadlineOne, leaf.DeadlineTwo) {
			return disputeDecision{}, fmt.Errorf("sealed leaf clocks do not match the seal")
		}
		expected := timeoutWinner(leaf.DeadlineOne, leaf.DeadlineTwo, head)
		if expected != match.Snapshot.TimeoutOutcome || match.Snapshot.DeferredCharge != 0 {
			return disputeDecision{}, fmt.Errorf("sealed leaf timeout classification differs from clock evidence")
		}
		if expected == model.MatchTimeoutEliminateBoth {
			return disputeDecision{move: eliminateTimedOutMatch, opensAt: leaf.EliminableAt}, nil
		}
		switch side {
		case model.CommitmentSideOne:
			return planLeafAction(head, leaf.DeadlineOne, leaf.DeadlineTwo, timing), nil
		case model.CommitmentSideTwo:
			return planLeafAction(head, leaf.DeadlineTwo, leaf.DeadlineOne, timing), nil
		}
	default:
		return disputeDecision{}, fmt.Errorf("unknown dispute match phase %q", match.Snapshot.Phase)
	}
	return disputeDecision{}, nil
}

func planBisectionAction(
	head uint64, kind model.TournamentKind, match model.MatchSnapshot,
	side model.CommitmentSide, one, two CommitmentStanding,
) (disputeDecision, error) {
	if match.Bisection == nil {
		return disputeDecision{}, fmt.Errorf("bisection phase has no frontier")
	}
	responder := match.Bisection.Responder
	running, paused := one, two
	winner := model.MatchTimeoutTwoWins
	if responder == model.CommitmentSideTwo {
		running, paused = two, one
		winner = model.MatchTimeoutOneWins
	} else if responder != model.CommitmentSideOne {
		return disputeDecision{}, fmt.Errorf("unknown match responder %q", responder)
	}
	deadline := running.ClockDeadline
	if !running.ClockRunning || paused.ClockRunning || deadline == 0 || paused.ClockAllowance == 0 ||
		math.MaxUint64-deadline < paused.ClockAllowance {
		return disputeDecision{}, fmt.Errorf("bisection clocks are inconsistent")
	}
	expiry := deadline + paused.ClockAllowance
	outcome, charge := model.MatchTimeoutNone, uint64(0)
	switch {
	case head >= expiry:
		outcome = model.MatchTimeoutEliminateBoth
	case head >= deadline:
		outcome, charge = winner, head-deadline
	}
	if match.TimeoutOutcome != outcome || match.DeferredCharge != charge {
		return disputeDecision{}, fmt.Errorf("bisection timeout classification differs from clock evidence")
	}

	switch outcome {
	case model.MatchTimeoutEliminateBoth:
		return disputeDecision{move: eliminateTimedOutMatch, opensAt: expiry}, nil
	case model.MatchTimeoutOneWins, model.MatchTimeoutTwoWins:
		if side != "" && side != responder && canIncludeBefore(head, 1, expiry) {
			return disputeDecision{move: winDisputeByTimeout, opensAt: deadline, expiresAt: expiry}, nil
		}
	case model.MatchTimeoutNone:
		if side == responder && canIncludeBefore(head, 1, deadline) {
			move := advanceDisputeMatch
			if match.Phase == model.MatchPhaseReadyToSeal {
				move = sealDisputeLeaf
				if kind == model.TournamentKindNonLeaf {
					move = sealDisputeInner
				}
			}
			return disputeDecision{move: move, expiresAt: deadline}, nil
		}
	}
	return disputeDecision{}, nil
}

// planChildReturn consumes the live parent link. The child's winner can have a
// different root from ours if it proves the same parent commitment.
func planChildReturn(head uint64, parent *model.Match, child *model.Tournament, localParent common.Hash) (disputeDecision, error) {
	if parent.Snapshot.AsOfBlock != head || child.Snapshot.AsOfBlock != head {
		return disputeDecision{}, fmt.Errorf("parent and child evidence must use the action block")
	}
	if parent.Snapshot.Phase == model.MatchPhaseUninitialized {
		return disputeDecision{}, nil
	}
	if parent.Snapshot.Phase != model.MatchPhaseSealed || child.ParentMatchIDHash == nil ||
		*child.ParentMatchIDHash != parent.IDHash || child.ParentTournamentAddress == nil ||
		*child.ParentTournamentAddress != parent.TournamentAddress {
		return disputeDecision{}, fmt.Errorf("child evidence does not identify the sealed parent")
	}
	result := child.Snapshot.InnerResult
	if result == nil {
		return disputeDecision{}, fmt.Errorf("missing child result")
	}
	switch result.Disposition {
	case model.InnerTournamentUnsettled:
		return disputeDecision{}, nil
	case model.InnerTournamentEliminable:
		return disputeDecision{move: eliminateDisputeChild}, nil
	case model.InnerTournamentWinner:
		if result.ParentCommitment == nil || matchSide(parent, *result.ParentCommitment) == "" ||
			child.Snapshot.ParentCommitment == nil || *child.Snapshot.ParentCommitment != *result.ParentCommitment ||
			child.Snapshot.WinnerExpiresAt <= head {
			return disputeDecision{}, fmt.Errorf("child winner does not have live parent and carryover evidence")
		}
		if *result.ParentCommitment == localParent && canIncludeBefore(head, 1, child.Snapshot.WinnerExpiresAt) {
			return disputeDecision{move: returnDisputeChild, expiresAt: child.Snapshot.WinnerExpiresAt}, nil
		}
	}
	return disputeDecision{}, nil
}
