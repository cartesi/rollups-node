// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

func TestAnvilPRTDefendsAfterReorganizedMove(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		nodeMoves int
	}{
		{name: "held move removed", nodeMoves: 1},
		{name: "move and held successor removed", nodeMoves: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			chain := newAnvilDefenseChain(ctx, t, false)
			chain.checkRootDefense = func(d *delivery, root *itournament.ITournament, address common.Address,
				peer *bind.TransactOpts, match itournament.MatchId, peerState common.Hash,
			) {
				requireReorganizedRootAdvance(
					ctx, t, chain.client, d, root, address, peer, match, peerState, scenario.nodeMoves,
				)
			}
			app := prepareAnvilDefenseApp(t, "reorganized-dispute-move", emulator.ManualYieldReasonAccepted)
			app = deployAnvilDefenseApp(ctx, t, chain, app, false)
			playAnvilDefense(ctx, t, chain, app, anvilEmptyEpoch, nil, "")
		})
	}
}

func requireReorganizedRootAdvance(
	ctx context.Context, t *testing.T, client *ethclient.Client, d *delivery,
	root *itournament.ITournament, address common.Address, peer *bind.TransactOpts, match itournament.MatchId,
	peerState common.Hash, nodeMoves int,
) {
	t.Helper()
	adapter, err := NewITournamentAdapter(address, client)
	require.NoError(t, err)
	backend := d.deliveryBackend.(*joinRevertBackend)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	advanceID := abi.Methods["advanceMatch"].ID
	matchAt := func(hash common.Hash) ObservedMatchSnapshot {
		view, err := adapter.MatchSnapshot(&bind.CallOpts{Context: ctx, BlockHash: hash}, match.CommitmentOne, match.CommitmentTwo)
		require.NoError(t, err)
		return view
	}

	anchor := anvilDisputeHead(ctx, t, client)
	opening := matchAt(anchor.Hash)
	require.Equal(t, model.MatchPhaseBisecting, opening.Phase)
	require.Equal(t, model.CommitmentSideOne, opening.Bisecting.Responder)
	// Keep the policy view at the common ancestor while the real latest branch changes.
	previousClient, previousBlock := d.client, d.defaultBlock
	d.client, d.defaultBlock = &anvilPolicyBlock{Client: client, number: anchor.Number}, model.DefaultBlock_Finalized
	defer func() { d.client, d.defaultBlock = previousClient, previousBlock }()

	start := len(backend.publications)
	anvilDisputeUntil(ctx, t, d, func() bool {
		published := len(backend.publications) - start
		if published >= nodeMoves {
			return true // The sender still holds the last publication.
		}
		if published == 1 {
			head := anvilDisputeHead(ctx, t, client)
			view := matchAt(head.Hash)
			require.Equal(t, model.MatchPhaseBisecting, view.Phase)
			if view.Bisecting.Responder == model.CommitmentSideTwo {
				height := view.Bisecting.CurrentHeight
				children := model.RepeatedStateHashRoot(peerState, height-1)
				next := model.RepeatedStateHashRoot(peerState, height-2)
				tx, err := root.AdvanceMatch(peer, match, children, children, next, next)
				require.NoError(t, err)
				anvilDisputeMined(ctx, t, client, tx)
			}
		}
		return false
	})
	moves := backend.publications[start:]
	require.Len(t, moves, nodeMoves)
	for _, move := range moves {
		require.Equal(t, &address, move.To())
		require.True(t, bytes.HasPrefix(move.Data(), advanceID), "the node published an actual bisection move")
	}
	removed := moves[0]
	removedReceipt := anvilDisputeMined(ctx, t, client, removed)
	require.Equal(t, anchor.Number+1, removedReceipt.BlockNumber.Uint64())
	if nodeMoves == 2 {
		require.Equal(t, removed.Nonce()+1, moves[1].Nonce())
	}
	signer, err := types.Sender(types.LatestSignerForChainID(removed.ChainId()), removed)
	require.NoError(t, err)

	previous := anvilDisputeHead(ctx, t, client)
	depth := previous.Number - anchor.Number
	require.EqualValues(t, 2*nodeMoves-1, depth)
	require.NoError(t, client.Client().CallContext(ctx, nil, "anvil_reorg", depth, []any{}))
	head := anvilDisputeHead(ctx, t, client)
	require.Equal(t, previous.Number, head.Number, "the new branch has the same height")
	require.NotEqual(t, previous.Hash, head.Hash)
	require.Equal(t, anchor, d.observedFacts)
	nonce, err := client.NonceAt(ctx, signer, nil)
	require.NoError(t, err)
	require.Equal(t, removed.Nonce(), nonce, "the reorganization restores the consumed nonce")
	for _, move := range moves {
		_, err := client.TransactionReceipt(ctx, move.Hash())
		require.ErrorIs(t, err, ethereum.NotFound)
	}
	restore := matchAt(head.Hash)
	require.Equal(t, opening, restore, "the replacement branch restores the exact bisection frontier")
	standing, err := adapter.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: head.Hash}, match.CommitmentOne)
	require.NoError(t, err)
	require.True(t, standing.ClockRunning)
	require.Greater(t, standing.ClockDeadline, head.Number+1, "there is time to include the move")

	before := len(backend.publications)
	err = d.tick(ctx)
	if !deliveryWaitOnly(err) {
		require.NoError(t, err)
	}
	require.Len(t, backend.publications, before, "the replacement branch queues a fresh preparation")
	anvilDisputeUntil(ctx, t, d, func() bool { return len(backend.publications) > before })
	require.Len(t, backend.publications, before+1, "the node resends the removed move as soon as its bytes are available")
	resent := backend.publications[before]
	require.Equal(t, nonce, resent.Nonce())
	require.Equal(t, removed.To(), resent.To())
	require.Equal(t, removed.Data(), resent.Data())
	require.Equal(t, removed.Value(), resent.Value())
	receipt := anvilDisputeMined(ctx, t, client, resent)
	require.Greater(t, receipt.BlockNumber.Uint64(), head.Number)
	require.Less(t, receipt.BlockNumber.Uint64(), standing.ClockDeadline)
	require.NotEqual(t, removedReceipt.BlockHash, receipt.BlockHash)
	after := matchAt(receipt.BlockHash)
	require.Equal(t, model.MatchPhaseBisecting, after.Phase)
	require.Equal(t, opening.Bisecting.CurrentHeight-1, after.Bisecting.CurrentHeight)
	require.Equal(t, model.CommitmentSideTwo, after.Bisecting.Responder)
	t.Logf("reorg depth %d at block %d restored nonce %d; move included at %d, deadline %d",
		depth, head.Number, nonce, receipt.BlockNumber.Uint64(), standing.ClockDeadline)
}
