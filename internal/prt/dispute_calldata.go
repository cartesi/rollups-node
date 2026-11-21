// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var errDisputeReplayRequired = errors.New("dispute preparation requires machine replay")

type disputeTree interface {
	subtree(context.Context, uint64, uint64) (common.Hash, error)
	proof(context.Context, uint64) (*merkle.Proof, error)
}

type disputeOpening struct {
	left, right common.Hash
}

func (o disputeOpening) verify(expected common.Hash) bool {
	return crypto.Keccak256Hash(o.left[:], o.right[:]) == expected
}

func openDisputeNode(ctx context.Context, tree disputeTree, start, height uint64, expected common.Hash) (disputeOpening, error) {
	if height == 0 {
		return disputeOpening{}, fmt.Errorf("cannot open the children of a dispute leaf")
	}
	half := uint64(1) << (height - 1)
	left, err := tree.subtree(ctx, start, height-1)
	if err != nil {
		return disputeOpening{}, err
	}
	right, err := tree.subtree(ctx, start+half, height-1)
	if err != nil {
		return disputeOpening{}, err
	}
	opening := disputeOpening{left: left, right: right}
	if !opening.verify(expected) {
		return disputeOpening{}, fmt.Errorf("dispute opening at %d height %d does not match %s", start, height, expected)
	}
	return opening, nil
}

func disputeMatchID(match *model.Match) (itournament.MatchId, error) {
	if match.CommitmentOne == match.CommitmentTwo ||
		crypto.Keccak256Hash(match.CommitmentOne[:], match.CommitmentTwo[:]) != match.IDHash {
		return itournament.MatchId{}, fmt.Errorf("match identity does not match its commitment pair")
	}
	return itournament.MatchId{CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo}, nil
}

func disputeCycle(tournament *model.Tournament, position uint64) *big.Int {
	offset := new(big.Int).Lsh(new(big.Int).SetUint64(position), uint(tournament.Log2Step))
	return offset.Add(offset, tournament.BaseCycle.ToBig())
}

// A stored worker can open whole entries or periods and root padding. Route
// directly to replay only when every possible divergent branch needs it.
func disputeMoveNeedsReplay(tree disputeTree, frontier *model.MatchBisectionSnapshot, move disputeMove) bool {
	if frontier == nil {
		return false
	}
	height, lowest := uint64(1), uint64(0)
	switch move { //nolint:exhaustive // Only moves that open a frontier can use the stored worker.
	case advanceDisputeMatch:
		const openingDepth = 2 // Open the frontier and then its first divergent child.
		if frontier.CurrentHeight == nil || *frontier.CurrentHeight < openingDepth {
			return false
		}
		height = *frontier.CurrentHeight
		lowest = height - openingDepth
	case sealDisputeLeaf, sealDisputeInner:
	default:
		return false
	}
	switch t := tree.(type) {
	case *childDisputeTree:
		return lowest < disputePeriodHeight
	case *rootDisputeTree:
		start := frontier.SegmentStartPosition.ToBig()
		if lowest >= model.Log2StateHashesPerEntry || !start.IsUint64() || t.validatePosition(start.Uint64(), height) != nil {
			return false
		}
		// Even the rightmost sample must be from a real input. If the
		// frontier touches padding, its opening or predecessor can depend
		// on which side diverges, so let the stored worker try first.
		last := start.Uint64() + (1 << height) - 1
		inputOffset := (last >> model.Log2StateHashesPerEntry) / model.InputHashCollectionCapacity
		return inputOffset < t.epoch.InputIndexUpperBound-t.epoch.InputIndexLowerBound
	default:
		return false
	}
}

// prepareDisputeBisection opens the revealing side and, on an advance, opens
// its first divergent child. A seal includes the verified predecessor leaf.
func prepareDisputeBisection(
	ctx context.Context, tree disputeTree, tournament *model.Tournament,
	match *model.Match, local common.Hash, move disputeMove,
) ([]byte, error) {
	frontier := match.Snapshot.Bisection
	id, err := disputeMatchID(match)
	if err != nil {
		return nil, err
	}
	if frontier == nil || matchSide(match, local) == "" || frontier.Responder != matchSide(match, local) {
		return nil, fmt.Errorf("local commitment does not own the revealing frontier")
	}
	at := frontier.SegmentStartPosition.ToBig()
	height := uint64(1)
	switch move { //nolint:exhaustive // This prepares only bisection and seal moves.
	case advanceDisputeMatch:
		if match.Snapshot.Phase != model.MatchPhaseBisecting || frontier.CurrentHeight == nil || *frontier.CurrentHeight <= 1 {
			return nil, fmt.Errorf("advance requires a bisecting frontier")
		}
		height = *frontier.CurrentHeight
	case sealDisputeLeaf, sealDisputeInner:
		if match.Snapshot.Phase != model.MatchPhaseReadyToSeal || frontier.CurrentHeight != nil {
			return nil, fmt.Errorf("seal requires a frontier ready to seal")
		}
	default:
		return nil, fmt.Errorf("invalid bisection move %d", move)
	}
	if height > tournament.Height || tournament.Height >= 64 || !at.IsUint64() ||
		at.Uint64() >= 1<<tournament.Height || at.Uint64()&((1<<height)-1) != 0 ||
		disputeCycle(tournament, at.Uint64()).Cmp(frontier.SegmentStartCycle.ToBig()) != 0 {
		return nil, fmt.Errorf("revealing frontier is outside the tournament coordinates")
	}
	responder := model.CommitmentSideOne
	if (tournament.Height-height)%2 != 0 {
		responder = model.CommitmentSideTwo
	}
	if responder != frontier.Responder {
		return nil, fmt.Errorf("revealing side contradicts the frontier height")
	}
	start := at.Uint64()
	nodes, err := openDisputeNode(ctx, tree, start, height, frontier.RevealingParent)
	if err != nil {
		return nil, err
	}
	leftDiverges := nodes.left != frontier.WaitingLeft
	divergence, selected := start, nodes.left
	if !leftDiverges {
		if nodes.right == frontier.WaitingRight {
			return nil, fmt.Errorf("revealing frontier has no divergent branch")
		}
		divergence += 1 << (height - 1)
		selected = nodes.right
	}

	if move == advanceDisputeMatch {
		next, err := openDisputeNode(ctx, tree, divergence, height-1, selected)
		if err != nil {
			return nil, err
		}
		return packDisputeMove("advanceMatch", id, nodes.left, nodes.right, next.left, next.right)
	}
	agree := tournament.InitialHash
	siblings := make([][32]byte, 0, tournament.Height)
	if divergence != 0 {
		proof, err := tree.proof(ctx, divergence-1)
		if err != nil {
			return nil, err
		}
		if proof == nil || proof.Pos == nil || !proof.Pos.IsUint64() || proof.Pos.Uint64() != divergence-1 ||
			uint64(len(proof.Siblings)) != tournament.Height || !proof.VerifyRoot(local) || !leftDiverges && proof.Node != nodes.left {
			return nil, fmt.Errorf("dispute agreement does not match the local commitment")
		}
		agree = proof.Node
		for _, sibling := range proof.Siblings {
			siblings = append(siblings, sibling)
		}
	}
	method := "sealLeafMatch"
	if move == sealDisputeInner {
		method = "sealInnerMatchAndCreateInnerTournament"
	}
	return packDisputeMove(method, id, nodes.left, nodes.right, agree, siblings)
}

func packDisputeMove(method string, args ...any) ([]byte, error) {
	abi, err := itournament.ITournamentMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	return abi.Pack(method, args...)
}
