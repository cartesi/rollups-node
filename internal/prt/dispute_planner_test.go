// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestLeafPlannerReservesTheOnlyTimeoutWindow(t *testing.T) {
	timing := leafTiming{proofReady: true, proofBlocks: 3, timeoutBlocks: 1}
	decision := planLeafAction(10, 14, 12, timing)
	require.Equal(t, disputeDecision{opensAt: 12, expiresAt: 14, reserveSigner: true}, decision)

	decision = planLeafAction(12, 14, 12, timing)
	require.Equal(t, disputeDecision{move: winDisputeByTimeout, opensAt: 12, expiresAt: 14}, decision)

	decision = planLeafAction(13, 14, 12, timing)
	require.Equal(t, disputeDecision{opensAt: 12, expiresAt: 14, budgetMissed: true}, decision)
}

func TestLeafPlannerPreservesALegalProof(t *testing.T) {
	for _, test := range []struct {
		name       string
		ours       uint64
		opponent   uint64
		proof      uint64
		timeout    uint64
		deadline   uint64
		budgetMiss bool
	}{
		{"proof fits before opponent", 14, 12, 1, 1, 12, false},
		{"own clock expires first", 12, 14, 3, 1, 12, true},
		{"equal clocks", 12, 12, 3, 1, 12, true},
		{"proof fit uncertain and timeout cannot land", 13, 12, 3, 1, 12, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			timing := leafTiming{proofReady: true, proofBlocks: test.proof, timeoutBlocks: test.timeout}
			decision := planLeafAction(10, test.ours, test.opponent, timing)
			require.Equal(t, disputeDecision{move: proveDisputeLeaf, expiresAt: test.deadline, budgetMissed: test.budgetMiss}, decision)
		})
	}
}

func TestLeafPlannerDoesNotBlockTimeoutOnMissingProof(t *testing.T) {
	notReady := leafTiming{proofBlocks: 1, timeoutBlocks: 1}
	require.Equal(t, disputeDecision{expiresAt: 12, awaitProof: true}, planLeafAction(10, 14, 12, notReady))
	require.Equal(t, disputeDecision{move: winDisputeByTimeout, opensAt: 12, expiresAt: 14}, planLeafAction(12, 14, 12, notReady))
	require.Equal(t, disputeDecision{}, planLeafAction(14, 14, 12, notReady))
}

func TestMatchPlannerRechecksExpiredLeaf(t *testing.T) {
	honest := common.HexToHash("0x01")
	other := common.HexToHash("0x02")
	match := &model.Match{
		CommitmentOne: honest, CommitmentTwo: other,
		LeafSeal: &model.LeafMatchSeal{BlockNumber: 9, DeadlineOne: 14, DeadlineTwo: 12, EliminableAt: 14},
		Snapshot: model.MatchSnapshot{AsOfBlock: 10, Phase: model.MatchPhaseSealed, Sealed: &model.MatchSealedSnapshot{},
			TimeoutOutcome: model.MatchTimeoutNone},
	}
	one := CommitmentStanding{ClockRunning: true, ClockDeadline: 14}
	two := CommitmentStanding{ClockRunning: true, ClockDeadline: 12}
	timing := leafTiming{proofReady: true, proofBlocks: 1, timeoutBlocks: 1}
	before, err := planDisputeAction(10, model.TournamentKindLeaf, match, honest, one, two, timing)
	require.NoError(t, err)
	require.Equal(t, proveDisputeLeaf, before.move)

	_, err = planDisputeAction(12, model.TournamentKindLeaf, match, honest, one, two, timing)
	require.ErrorContains(t, err, "snapshot block")
	match.Snapshot.AsOfBlock = 12
	_, err = planDisputeAction(12, model.TournamentKindLeaf, match, honest, one, two, timing)
	require.ErrorContains(t, err, "timeout classification")
	match.Snapshot.TimeoutOutcome = model.MatchTimeoutOneWins
	after, err := planDisputeAction(12, model.TournamentKindLeaf, match, honest, one, two, timing)
	require.NoError(t, err)
	require.Equal(t, winDisputeByTimeout, after.move)

	match.Snapshot.AsOfBlock = 14
	match.Snapshot.TimeoutOutcome = model.MatchTimeoutEliminateBoth
	after, err = planDisputeAction(14, model.TournamentKindLeaf, match, honest, one, two, timing)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{move: eliminateTimedOutMatch, opensAt: 14}, after)
}

func TestBisectionPlannerUsesTheCurrentResponder(t *testing.T) {
	snapshot := model.MatchSnapshot{Phase: model.MatchPhaseReadyToSeal, TimeoutOutcome: model.MatchTimeoutNone,
		Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideTwo}}
	one := CommitmentStanding{ClockAllowance: 4}
	two := CommitmentStanding{ClockRunning: true, ClockDeadline: 23}
	decision, err := planBisectionAction(21, model.TournamentKindNonLeaf, snapshot, model.CommitmentSideTwo, one, two)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{move: sealDisputeInner, expiresAt: 23}, decision)

	snapshot.TimeoutOutcome = model.MatchTimeoutOneWins
	snapshot.DeferredCharge = 2
	decision, err = planBisectionAction(25, model.TournamentKindNonLeaf, snapshot, model.CommitmentSideOne, one, two)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{move: winDisputeByTimeout, opensAt: 23, expiresAt: 27}, decision)

	snapshot.DeferredCharge = 1
	_, err = planBisectionAction(25, model.TournamentKindNonLeaf, snapshot, model.CommitmentSideOne, one, two)
	require.ErrorContains(t, err, "timeout classification")
}

func TestChildPlannerReturnsDifferentWinnerForTheSameParent(t *testing.T) {
	ours := common.HexToHash("0x01")
	other := common.HexToHash("0x02")
	parent := &model.Match{IDHash: common.HexToHash("0x44"), TournamentAddress: common.HexToAddress("0x55"),
		CommitmentOne: ours, CommitmentTwo: other,
		Snapshot: model.MatchSnapshot{AsOfBlock: 10, Phase: model.MatchPhaseSealed}}
	foreignChildWinner := common.HexToHash("0x33")
	child := &model.Tournament{ParentMatchIDHash: &parent.IDHash, ParentTournamentAddress: &parent.TournamentAddress,
		Snapshot: model.TournamentSnapshot{AsOfBlock: 10, WinnerCommitment: &foreignChildWinner, WinnerExpiresAt: 14,
			ParentCommitment: &ours, InnerResult: &model.TournamentInnerResult{
				Disposition: model.InnerTournamentWinner, ParentCommitment: &ours,
			}}}

	decision, err := planChildReturn(10, parent, child, ours)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{move: returnDisputeChild, expiresAt: 14}, decision)
	decision, err = planChildReturn(10, parent, child, other)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{}, decision)

	child.Snapshot.InnerResult = &model.TournamentInnerResult{Disposition: model.InnerTournamentEliminable}
	decision, err = planChildReturn(10, parent, child, ours)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{move: eliminateDisputeChild}, decision)

	parent.Snapshot.Phase = model.MatchPhaseUninitialized
	decision, err = planChildReturn(10, parent, child, ours)
	require.NoError(t, err)
	require.Equal(t, disputeDecision{}, decision)
}
