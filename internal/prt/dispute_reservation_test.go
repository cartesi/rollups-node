// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestKnownLeafProtectsSignerWhenHeadAdvancesDuringSigning(t *testing.T) {
	delivery := &delivery{}
	path := disputePath{app: &model.Application{ID: 3}, epoch: &model.Epoch{Index: 4}, head: txsender.BlockRef{Number: 100}}
	tournament := &model.Tournament{Kind: model.TournamentKindLeaf, Address: common.HexToAddress("0x10")}
	match := &model.Match{IDHash: common.HexToHash("0x20"), Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseSealed},
		LeafSeal: &model.LeafMatchSeal{DeadlineOne: 106, DeadlineTwo: 103}}
	timing := leafTiming{proofBlocks: 2, timeoutBlocks: 1}
	decision := planLeafAction(path.head.Number, 106, 103, timing)
	require.True(t, decision.awaitProof)
	delivery.recordDisputeReservation(path, tournament, match, model.CommitmentSideOne, decision, timing)
	var reservation disputeReservation
	for _, current := range delivery.disputeReservations {
		reservation = current
	}
	require.False(t, reservation.blocks(100, 0, 1), "unrelated maintenance still fits at the selection block")
	require.True(t, reservation.blocks(101, 0, 1), "head advance enters the protected window")
	require.False(t, reservation.blocks(101, 105, 1), "an earlier independently checked deadline retains priority")
	delivery.expireDisputeReservations(105)
	require.Empty(t, delivery.disputeReservations, "there is no later legal inclusion")
}

func TestDisabledAppReleasesReservationBeforeSelection(t *testing.T) {
	f, action, _ := preparePRTAction(t, stageTournament)
	other := addSecondStageApplication(f)
	other.Enabled = false
	scope := actionID{ApplicationID: other.ID, Application: other.IApplicationAddress, Match: common.HexToHash("0x99")}
	f.d.disputeReservations = map[actionID]disputeReservation{
		scope: {head: f.chainRef(100), from: 100, exclusive: 150},
	}
	report, err := f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Attempted)
	require.Equal(t, action.Key, report.Current.Action)
	require.Empty(t, f.d.disputeReservations)
}

func TestRecheckWithholdsMaintenanceDuringFreshLeafReservation(t *testing.T) {
	f, action, _ := preparePRTAction(t, stageTournament)
	f.d.observedFacts = f.chainRef(100)
	other := addSecondStageApplication(f)
	scope := actionID{ApplicationID: other.ID, Application: other.IApplicationAddress, Match: common.HexToHash("0x99")}
	f.d.disputeReservations = map[actionID]disputeReservation{
		scope: {head: f.block, from: f.block.Number, exclusive: f.block.Number + 4},
	}
	// Let the real sender prepare and sign the already selected maintenance.
	// Recheck must withhold it before POST.
	report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, action})
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.False(t, report.Attempted)
	require.Empty(t, f.backend.published)
}

func TestDisputeReservationKeepsSlotBeforeTimeoutCanOpen(t *testing.T) {
	reservation := disputeReservation{from: 100, opensAt: 103, exclusive: 106, sendBlocks: 2}
	require.False(t, reservation.blocks(101, 109, 2), "the nonce can clear by the first legal timeout head")
	require.True(t, reservation.blocks(102, 109, 2), "the funding and publication estimate overlaps the timeout")
	require.False(t, reservation.blocks(102, 105, 2), "a fresh earlier deadline can still compete")
	reservation.sendBlocks = 1
	require.False(t, reservation.blocks(102, 109, 2), "one block of spare timeout slack permits both moves")
	require.True(t, reservation.blocks(101, 0, 1), "discretionary work waits in the predictive reserve")
}

func TestTimedSiblingCompetesThroughSenderBeforeReservedTimeout(t *testing.T) {
	for _, waits := range []bool{false, true} {
		f, join, _ := preparePRTAction(t, joinTournament)
		other := addSecondStageApplication(f)
		head := f.block
		exclusive := head.Number + 3
		require.Greater(t, join.Deadline, exclusive)
		opens := head.Number + 1
		timeoutBlocks := uint64(1)
		if waits {
			opens = head.Number
			timeoutBlocks = 2
		}
		scope := actionID{ApplicationID: other.ID, Application: other.IApplicationAddress,
			Kind: defendDispute, Target: common.HexToAddress("0x61"), Match: common.HexToHash("0x62")}
		f.d.disputeReservations = map[actionID]disputeReservation{
			scope: {head: head, from: head.Number, opensAt: opens, exclusive: exclusive, sendBlocks: timeoutBlocks},
		}
		pass := &deliveryPass{delivery: f.d, planned: true, plannedAt: head, candidates: []plannedAction{join}, planningPolicy: f.d.observedFacts}
		report, err := f.d.sender.PublishNext(t.Context(), pass)
		require.NoError(t, err)
		require.Equal(t, !waits, report.Attempted)
		if waits {
			require.Empty(t, f.backend.published)
		} else {
			require.Equal(t, join.Key, report.Current.Action)
			require.Len(t, f.backend.published, 1)
		}
	}
}
