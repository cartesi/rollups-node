// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestForeclosedDisputeMatchReportsEndingCallFromActionBlock(t *testing.T) {
	const (
		block    = 100
		winMatch = "winMatchByTimeout"
	)
	winner := common.Hash{1}
	child := func(disposition model.InnerTournamentDisposition, expiresAt uint64) *model.Tournament {
		return &model.Tournament{Snapshot: model.TournamentSnapshot{
			AsOfBlock:       block,
			WinnerExpiresAt: expiresAt,
			InnerResult:     &model.TournamentInnerResult{Disposition: disposition, ParentCommitment: &winner},
		}}
	}
	// The outcomes are those of classifyMatchTimeout and innerResult at
	// this block. In bisection the elimination window can open while the
	// other clock is paused. In a leaf equal deadlines open elimination.
	for _, test := range []struct {
		name    string
		kind    model.TournamentKind
		phase   model.MatchPhase
		outcome model.MatchTimeoutOutcome
		child   *model.Tournament
		want    string
	}{
		{"before responder expires", model.TournamentKindNonLeaf, model.MatchPhaseBisecting, model.MatchTimeoutNone, nil, "wait"},
		{"bisection win window", model.TournamentKindNonLeaf, model.MatchPhaseBisecting, model.MatchTimeoutTwoWins,
			nil, winMatch},
		{"bisection after waiting allowance", model.TournamentKindNonLeaf, model.MatchPhaseBisecting,
			model.MatchTimeoutEliminateBoth, nil, "eliminateMatchByTimeout"},
		{"leaf proof window", model.TournamentKindLeaf, model.MatchPhaseSealed, model.MatchTimeoutNone, nil, "winLeafMatch"},
		{"leaf between deadlines", model.TournamentKindLeaf, model.MatchPhaseSealed, model.MatchTimeoutOneWins,
			nil, winMatch},
		{"leaf equal deadlines", model.TournamentKindLeaf, model.MatchPhaseSealed, model.MatchTimeoutEliminateBoth,
			nil, "eliminateMatchByTimeout"},
		{"known unsettled child", model.TournamentKindNonLeaf, model.MatchPhaseSealed, model.MatchTimeoutNone,
			child(model.InnerTournamentUnsettled, 0), "wait"},
		{"live child winner", model.TournamentKindNonLeaf, model.MatchPhaseSealed, model.MatchTimeoutNone,
			child(model.InnerTournamentWinner, block+1), "winInnerTournament"},
		{"eliminable child", model.TournamentKindNonLeaf, model.MatchPhaseSealed, model.MatchTimeoutNone,
			child(model.InnerTournamentEliminable, 0), "eliminateInnerTournament"},
		{"no authenticated child", model.TournamentKindNonLeaf, model.MatchPhaseSealed, model.MatchTimeoutNone,
			nil, unknownMatchEndingCall},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			service := &delivery{Service: &Service{}}
			service.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			path := disputePath{app: &model.Application{}, epoch: &model.Epoch{}, head: txsender.BlockRef{Number: block}}
			tournament := &model.Tournament{Kind: test.kind}
			match := &model.Match{
				CommitmentOne: winner,
				Snapshot:      model.MatchSnapshot{AsOfBlock: block, Phase: test.phase, TimeoutOutcome: test.outcome},
			}
			service.warnForeclosedDisputeMatch(path, tournament, match, model.CommitmentSnapshot{}, model.CommitmentSnapshot{}, test.child)
			msg := logs.String()
			require.Contains(t, msg, "condition=prt_foreclosed_live_match")
			require.Contains(t, msg, "ending_call="+test.want+" ")
			require.Contains(t, msg, "Any address can send the call.")
			require.Contains(t, msg, "partial gas refund from its bond balance, up to the cap of the action")
			require.Contains(t, msg, "can be zero and can fail without a revert")
		})
	}
}
