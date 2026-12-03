// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

func testSentryOrdinaryReplacement(t *testing.T, client *ethclient.Client) {
	beginSentryLogCheck(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	external := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount)
	base := sentryDeployOptions{dappPath: sentryEchoPath(), period: sentryWindowBlocks}
	bOptions := base
	bOptions.prefix = "sentry-ordinary"
	bOptions.roster = []common.Address{external.From}
	b := deploySentryTestApp(ctx, t, client, bOptions)
	bRoot := prepareOpenSentryRoot(ctx, t, client, b, 0)
	require.NoError(t, disableApplication(ctx, b.name))
	aOptions := base
	aOptions.prefix = "sentry-replaced"
	aOptions.roster = []common.Address{signer, external.From}
	a := deploySentryTestApp(ctx, t, client, aOptions)
	aRoot, _ := stageSentryGenesis(ctx, t, client, a)
	// A third party can recover B's bond while B is disabled. Leave only
	// staging eligible when B comes back, so the next free nonce goes to A.
	recovery, err := bRoot.view.TryRecoveringBond(external)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, waitReceipt(ctx, t, client, recovery).Status)
	waitForRootBondRecovered(ctx, t, require.New(t), client, bRoot.address)
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.GreaterOrEqual(t, head.Number.Uint64(), bRoot.close)
	stage, err := b.dave.CanStageTournamentResult(&bind.CallOpts{Context: ctx, BlockHash: head.Hash()})
	require.NoError(t, err)
	require.True(t, stage.IsFinished)
	require.False(t, stage.IsTournamentResultStaged)
	require.False(t, stage.IsTournamentFailed)

	setAnvilIntervalMining(ctx, t, 0)
	mark := proxy.mark()
	startSentryTestNode(t, proxy.URL, true, "CARTESI_BLOCKCHAIN_TX_MAX_FEE_PER_GAS=2000000000")
	voteSelector := sentryMethod(t, "submitSentryClaim")
	vote := waitSentryPoolTransaction(ctx, t, client, proxy, mark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.matchesMethod(a.consensusAddress, voteSelector)
	})
	requireSentryTransactionSender(t, vote, signer)
	requireUnusedSentrySlot(ctx, t, a, 0, 1)

	stageMark := proxy.mark()
	_, err = runCLI(ctx, "app", "status", b.name, "enabled", "--yes")
	require.NoError(t, err)
	repo := sentryTestRepository(ctx, t)
	enabled, readErr := repo.GetApplication(ctx, b.name)
	repo.Close()
	require.NoError(t, readErr)
	require.NotNil(t, enabled)
	require.True(t, enabled.Enabled, "confirm that B can enter the publisher's ordinary inventory")
	stageSelector := sentryMethod(t, "stageTournamentResult")
	nonce := vote.Nonce()
	ordinary := waitSentryPoolTransaction(ctx, t, client, proxy, stageMark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.Tx.Nonce() == nonce && r.matchesMethod(b.consensusAddress, stageSelector)
	})
	requireSentryTransactionSender(t, ordinary, signer)
	requests := proxy.requestsSince(mark)
	firstStage := slices.IndexFunc(requests, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.Tx.Hash() == ordinary.Hash()
	})
	require.GreaterOrEqual(t, firstStage, 0, "the stage transaction must appear in the proxy trace")
	requireOnlyHeldSentryPosts(t, requests[:firstStage], signer, vote)
	require.GreaterOrEqual(t, ordinary.GasFeeCap().Cmp(sentryReplacementMinimum(vote.GasFeeCap())), 0)
	require.GreaterOrEqual(t, ordinary.GasTipCap().Cmp(sentryReplacementMinimum(vote.GasTipCap())), 0)
	require.NoError(t, anvilMine(ctx, 1))
	receipt := waitReceipt(ctx, t, client, ordinary)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	onChain, err := b.dave.CanAcceptStagedTournamentResult(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash})
	require.NoError(t, err)
	require.True(t, onChain.IsTournamentResultStaged)
	_, err = client.TransactionReceipt(ctx, vote.Hash())
	require.ErrorIs(t, err, ethereum.NotFound)
	requireUnusedSentrySlot(ctx, t, a, 0, 1)

	nextNonce := nonce + 1
	retried := waitSentryPoolTransaction(ctx, t, client, proxy, stageMark, func(r sentryRPCRequest) bool {
		return r.Tx != nil && r.Tx.Nonce() == nextNonce && r.matchesMethod(a.consensusAddress, voteSelector)
	})
	require.NoError(t, anvilMine(ctx, 1))
	voted := requireSentryVote(ctx, t, client, a, 0, signer, 1, aRoot.initial, 1)
	require.Equal(t, retried.Hash(), voted.tx.Hash())
	require.Equal(t, voted.tx.Nonce(), nextNonce)
}
