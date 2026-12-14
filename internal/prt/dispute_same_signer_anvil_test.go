// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

type anvilSealedLeaf struct {
	appID   int64
	address common.Address
	pair    itournament.MatchId
	opens   uint64
	expires uint64
}

func readAnvilSealedLeaf(
	ctx context.Context, t *testing.T, client *ethclient.Client, appID int64, address common.Address, pair itournament.MatchId,
	opening repository.ChildOpening,
) anvilSealedLeaf {
	t.Helper()
	require.Equal(t, common.Hash(pair.CommitmentOne), opening.Root)
	leaf, err := NewITournamentAdapter(address, client)
	require.NoError(t, err)
	head := anvilDisputeHead(ctx, t, client)
	opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash}
	view, err := leaf.MatchSnapshot(opts, pair.CommitmentOne, pair.CommitmentTwo)
	require.NoError(t, err)
	require.Equal(t, model.MatchPhaseSealed, view.Phase)
	own, err := leaf.CommitmentStanding(opts, pair.CommitmentOne)
	require.NoError(t, err)
	opponent, err := leaf.CommitmentStanding(opts, pair.CommitmentTwo)
	require.NoError(t, err)
	require.True(t, own.ClockRunning && opponent.ClockRunning)
	require.Greater(t, own.ClockDeadline, opponent.ClockDeadline+1)
	return anvilSealedLeaf{appID: appID, address: address, pair: pair, opens: opponent.ClockDeadline, expires: own.ClockDeadline}
}

func TestAnvilPRTDefendsTwoLiveLeavesOnOneSigner(t *testing.T) {
	t.Run("both windows open", func(t *testing.T) {
		anvilDefendTwoLeaves(t, false)
	})
	t.Run("second window opens later", func(t *testing.T) {
		anvilDefendTwoLeaves(t, true)
	})
}

func anvilDefendTwoLeaves(t *testing.T, laterOpening bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	chain := newAnvilDefenseChain(ctx, t, true)
	client := chain.client
	db, dsn := newAnvilPRTRepository(ctx, t)
	left := deployAnvilDefenseApp(ctx, t, chain, prepareAnvilDefenseApp(t, "prt-leaf-one", emulator.ManualYieldReasonAccepted), false)
	right := deployAnvilDefenseApp(ctx, t, chain, prepareAnvilDefenseApp(t, "prt-leaf-two", emulator.ManualYieldReasonAccepted), false)
	first := playAnvilDefense(ctx, t, chain, left, anvilPairedLeaf, db, dsn)
	second := playAnvilDefense(ctx, t, chain, right, anvilPairedLeaf, db, dsn)
	require.NotEqual(t, first.appID, second.appID)
	require.NotEqual(t, first.address, second.address)
	if second.expires < first.expires {
		first, second = second, first
	}
	open := max(first.opens, second.opens)
	if laterOpening {
		require.Less(t, first.opens, second.opens, "the first timeout must open before its sibling")
		open = first.opens
	}
	head := anvilDisputeHead(ctx, t, client)
	require.Less(t, head.Number, open, "the test must reach both leaves before their timeout windows")
	require.Greater(t, first.expires, open+2, "both timeouts must fit after their windows open")
	t.Logf("contract windows first=%s [%d, %d), second=%s [%d, %d)",
		first.address, first.opens, first.expires, second.address, second.opens, second.expires)

	anvilDisputeMineTo(ctx, t, client, open)
	require.NoError(t, client.Client().CallContext(ctx, nil, "evm_setAutomine", false))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		require.NoError(t, client.Client().CallContext(cleanup, nil, "evm_setAutomine", true))
	})
	nonce, err := client.NonceAt(ctx, chain.signer.From, nil)
	require.NoError(t, err)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	timeout := abi.Methods["winMatchByTimeout"].ID
	if laterOpening {
		view, err := itournament.NewITournament(second.address, client)
		require.NoError(t, err)
		classified, err := view.ClassifyMatchTimeout(&bind.CallOpts{Context: ctx}, second.pair)
		require.NoError(t, err)
		require.NotEqualValues(t, 1, classified.Outcome, "the second timeout is not eligible at the opening head")
	}
	process, logPath := startAnvilPRTProcess(ctx, t, dsn, chain.key, "two-live-leaves", t.TempDir())
	for index, leaf := range []anvilSealedLeaf{first, second} {
		anvilDisputeMineTo(ctx, t, client, leaf.opens)
		view, err := itournament.NewITournament(leaf.address, client)
		require.NoError(t, err)
		classified, err := view.ClassifyMatchTimeout(&bind.CallOpts{Context: ctx}, leaf.pair)
		require.NoError(t, err)
		require.EqualValues(t, 1, classified.Outcome, "the contract must authorize the local timeout")
		transaction := waitForAnvilProcessMove(ctx, t, client, logPath, leaf.address, timeout)
		require.Equal(t, nonce+uint64(index), transaction.Nonce())
		if index == 0 {
			// There is only one outstanding nonce until the producer
			// includes the earlier deadline.
			require.Never(t, func() bool {
				pending, err := client.PendingNonceAt(ctx, chain.signer.From)
				return err == nil && pending > nonce+1
			}, 1200*time.Millisecond, 100*time.Millisecond)
		}
		require.NoError(t, client.Client().CallContext(ctx, nil, "evm_mine"))
		receipt := anvilDisputeMined(ctx, t, client, transaction)
		included := receipt.BlockNumber.Uint64()
		require.GreaterOrEqual(t, included, leaf.opens)
		require.Less(t, included, leaf.expires)
		t.Logf("timeout tournament=%s nonce=%d receipt=%d method=%x", leaf.address, transaction.Nonce(), included, timeout)
		// Parent return has its own clock. Keep this fixture focused on
		// the remaining leaf after the first leaf is resolved.
		require.NoError(t, db.UpdateApplicationEnabled(ctx, leaf.appID, false))
	}
	require.NoError(t, process.Process.Signal(os.Interrupt))
	require.NoError(t, process.Wait())
}
