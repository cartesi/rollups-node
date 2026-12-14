// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
)

const (
	sentryTestPeriod   = uint64(1000)
	sentryTestPeer     = uint32(7)
	sentryTestManager  = uint32(9)
	sentryTestEchoPath = "applications/echo-dapp"
)

func testSentryWinnerVoteAndUnanimity(t *testing.T, client *ethclient.Client) {
	t.Run("declare_after_winner", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		// Viper treats an empty variable as unset, so read the default.
		t.Setenv(config.FEATURE_SENTRY_ENABLED, "")
		proxy, logs := beginSentryVoteCase(ctx, t)
		startSentryTestNode(t, proxy.URL, false, config.FEATURE_SENTRY_ENABLED+"=")
		requirePrtProtectionLogs(ctx, t, logs, requiredSentryCaseLog(LevelInfo,
			"condition=prt_sentry_config effective=off", "the default leaves declarations off"))
		offMark := proxy.mark()
		signer := sentryTestSigner(t)
		peer := transactorForMnemonicIndex(ctx, t, client, sentryTestPeer)
		manager := transactorForMnemonicIndex(ctx, t, client, sentryTestManager)
		path := envOrDefault("CARTESI_TEST_DAPP_PATH", sentryTestEchoPath)
		app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
			prefix: "sentry-winner", dappPath: path, period: sentryTestPeriod,
			manager: manager.From, roster: []common.Address{signer, peer.From},
		})
		genesis := prepareOpenSentryRoot(ctx, t, client, app, 0)
		// The accept of epoch 0 seals epoch 1. Add the input before that accept.
		input := sendCLIOracleInput(ctx, t, app.name, "sentry oracle input")
		require.Equal(t, uint64(1), input.EpochIndex)
		require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
		stage, _ := closeAndStageSentryRoot(ctx, t, client, app, genesis)
		mineSentryThrough(ctx, t, client, stage+sentryTestPeriod)
		accepted := requireSentryAccept(ctx, t, client, app, genesis, signer)
		require.GreaterOrEqual(t, accepted.BlockNumber.Uint64(), stage+sentryTestPeriod)
		requireSentrySlotUnused(ctx, t, app, genesis.epoch, 1, accepted.BlockHash)

		root := prepareOpenSentryRoot(ctx, t, client, app, 1)
		oracle := assertPrtCommitmentCLI(ctx, t, client, app.name, root.epoch, path, cliEpochOptions{})
		offRequests := proxy.requestsSince(offMark)
		requireSentryRPCRead(t, offRequests, app.consensusAddress)
		requireNoSentryRPC(t, offRequests, app.consensusAddress,
			"getSentryId", "getNumberOfSentries", "getSentryManager", "hasSentryClaimedInEpoch", "submitSentryClaim")

		mark := proxy.mark()
		startSentryTestNode(t, proxy.URL, true)
		requirePrtProtectionLogs(ctx, t, logs,
			requiredSentryCaseLog(LevelInfo, "condition=prt_sentry_config effective=on", "opt-in enables declarations"),
			requiredSentryCaseLog(LevelDebug,
				fmt.Sprintf("application=%s .*epoch=%d .*condition=prt_sentry_wait reason=root_running", app.name, root.epoch),
				"the optional turn checked the open root after its projection was available"))
		requireSentrySlotUnused(ctx, t, app, root.epoch, 1, common.Hash{})

		before := root.close - 1
		mineSentryThrough(ctx, t, client, before)
		head, err := client.HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		require.Equal(t, before, head.Number.Uint64(), "the fixture must still be before the winner block")
		openRequests := proxy.requestsSince(mark)
		requireSentryRPCRead(t, openRequests, app.consensusAddress)
		requireNoSentryRPC(t, openRequests, app.consensusAddress, "submitSentryClaim")
		mineSentryThrough(ctx, t, client, root.close)
		assertSentryWinnerBoundary(ctx, t, client, app, root, oracle.root, oracle.final)
		vote := requireSentryVote(ctx, t, client, app, root.epoch, signer, 1, oracle.final, 1)
		require.Greater(t, vote.receipt.BlockNumber.Uint64(), root.close)
	})

	t.Run("unanimity_accepts_early", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		proxy, _ := beginSentryVoteCase(ctx, t)
		startSentryTestNode(t, proxy.URL, false)
		signer := sentryTestSigner(t)
		peer := transactorForMnemonicIndex(ctx, t, client, sentryTestPeer)
		manager := transactorForMnemonicIndex(ctx, t, client, sentryTestManager)
		app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
			prefix: "sentry-unanimous", dappPath: envOrDefault("CARTESI_TEST_DAPP_PATH", sentryTestEchoPath),
			period: sentryTestPeriod, manager: manager.From, roster: []common.Address{signer, peer.From},
		})
		root := prepareOpenSentryRoot(ctx, t, client, app, 0)
		// The sealed epoch has no inputs; its descriptor gives the unchanged final hash.
		tx, err := app.dave.SubmitSentryClaim(peer, new(big.Int).SetUint64(root.epoch), [32]byte(root.initial))
		require.NoError(t, err)
		external := requireSentryVote(ctx, t, client, app, root.epoch, peer.From, 2, root.initial, 1)
		require.Equal(t, tx.Hash(), external.receipt.TxHash)
		stage, stageHash := closeAndStageSentryRoot(ctx, t, client, app, root)
		require.Less(t, external.receipt.BlockNumber.Uint64(), stage)

		assertSentryAcceptanceCondition(ctx, t, app, root.epoch, external.receipt.BlockHash, false, false)
		assertSentryAcceptanceCondition(ctx, t, app, root.epoch, stageHash, true, false)
		requireSentrySlotUnused(ctx, t, app, root.epoch, 1, stageHash)
		// Root bond recovery can advance the head after staging. Let it finish before quoting.
		waitForRootBondRecovered(ctx, t, require.New(t), client, root.address)

		// With interval mining off H stays unchanged until the elected signer sends.
		head, err := client.HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		tip, err := client.SuggestGasTipCap(ctx)
		require.NoError(t, err)
		require.NotNil(t, head.BaseFee)
		require.Positive(t, head.BaseFee.Sign())
		ordinary := new(big.Int).Lsh(new(big.Int).Set(head.BaseFee), 1)
		ordinary.Add(ordinary, tip)
		reduced := new(big.Int).Add(head.BaseFee, tip)
		// D = floor(100*C/110) is one base fee below the current ordinary quote.
		ceiling := new(big.Int).Mul(reduced, big.NewInt(11))
		ceiling.Add(ceiling, big.NewInt(9))
		ceiling.Quo(ceiling, big.NewInt(10))
		check := new(big.Int).Mul(ceiling, big.NewInt(100))
		check.Quo(check, big.NewInt(110))
		require.Zero(t, check.Cmp(reduced))
		require.Negative(t, reduced.Cmp(ordinary), "the optional cap must actually reduce the ordinary quote")
		require.Negative(t, reduced.Cmp(ceiling))

		startSentryTestNode(t, proxy.URL, true, "CARTESI_BLOCKCHAIN_TX_MAX_FEE_PER_GAS="+ceiling.String())
		vote := requireSentryVote(ctx, t, client, app, root.epoch, signer, 1, root.initial, 2)
		inclusion, err := client.HeaderByHash(ctx, vote.receipt.BlockHash)
		require.NoError(t, err)
		require.Equal(t, head.Hash(), inclusion.ParentHash, "the independent fee quote must correspond to the action head")
		require.Equal(t, uint8(types.DynamicFeeTxType), vote.tx.Type())
		require.Zero(t, vote.tx.GasFeeCap().Cmp(reduced))
		require.Zero(t, vote.tx.GasTipCap().Cmp(tip), "D exceeds the observed priority quote")
		assertSentryAcceptanceCondition(ctx, t, app, root.epoch, vote.receipt.BlockHash, true, true)
		accepted := requireSentryAccept(ctx, t, client, app, root, signer)
		require.Less(t, accepted.BlockNumber.Uint64(), stage+sentryTestPeriod,
			"without the node's vote the contract cannot accept inside the staging period")
		require.Greater(t, accepted.BlockNumber.Uint64(), vote.receipt.BlockNumber.Uint64())
	})
}

func testSentryNonmember(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	proxy, logs := beginSentryVoteCase(ctx, t)
	startSentryTestNode(t, proxy.URL, false)
	signer := sentryTestSigner(t)
	peer := transactorForMnemonicIndex(ctx, t, client, sentryTestPeer)
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", sentryTestEchoPath)
	a := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-nonmember", dappPath: path, period: sentryTestPeriod, roster: []common.Address{peer.From},
	})
	b := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-member", dappPath: path, period: sentryTestPeriod, roster: []common.Address{signer, peer.From},
	})
	rootA := prepareOpenSentryRoot(ctx, t, client, a, 0)
	rootB := prepareOpenSentryRoot(ctx, t, client, b, 0)
	stage, stageHash := closeAndStageSentryRoot(ctx, t, client, a, rootA)
	closeAndStageSentryRoot(ctx, t, client, b, rootB)
	slot, err := a.dave.GetSentryId(&bind.CallOpts{Context: ctx, BlockHash: stageHash}, signer)
	require.NoError(t, err)
	require.Zero(t, slot.Sign(), "S is absent from A's verified roster")

	mark := proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	requirePrtProtectionLogs(ctx, t, logs,
		requiredSentryCaseLog(LevelWarn, "application="+a.name+" .*condition=prt_sentry_signer_not_registered .*signer="+signer.Hex(),
			"the node recognized that its signer cannot declare for A"),
		requiredSentryCaseLog(LevelWarn, "application="+a.name+" .*condition=prt_sentry_role_permanent .*sentry_count=1",
			"A has a real roster and its zero manager cannot add the signer"))
	voteB := requireSentryVote(ctx, t, client, b, rootB.epoch, signer, 1, rootB.initial, 1)
	require.Less(t, voteB.receipt.BlockNumber.Uint64(), stage+sentryTestPeriod,
		"B declares inside A's staging window")
	mineSentryThrough(ctx, t, client, stage+sentryTestPeriod)
	accepted := requireSentryAccept(ctx, t, client, a, rootA, signer)
	require.GreaterOrEqual(t, accepted.BlockNumber.Uint64(), stage+sentryTestPeriod)
	requireSentrySlotUnused(ctx, t, a, rootA.epoch, 1, accepted.BlockHash)
	requests := proxy.requestsSince(mark)
	requireSentryRPCRead(t, requests, a.consensusAddress)
	requireNoSentryRPC(t, requests, a.consensusAddress, "submitSentryClaim")
}

func beginSentryVoteCase(ctx context.Context, t *testing.T) (*sentryRPCProxy, *LogChecker) {
	t.Helper()
	proxy := newSentryRPCProxy(t)
	logs := beginSentryLogCheck(t)
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		setAnvilIntervalMining(cleanup, t, 1)
		startSharedNode(t)
	})
	setSentryTransactionMining(ctx, t)
	return proxy, logs
}

func setSentryTransactionMining(ctx context.Context, t testing.TB) {
	t.Helper()
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, true)
	raw, err := anvilRPCCall(ctx, "anvil_getAutomine")
	require.NoError(t, err)
	var automatic bool
	require.NoError(t, json.Unmarshal(raw, &automatic))
	require.True(t, automatic, "use only transaction-triggered mining")
}

func requiredSentryCaseLog(level LogLevel, pattern, reason string) ExpectedLog {
	return ExpectedLog{Pattern: regexp.MustCompile("(?i)" + pattern), Level: level, Required: true, Reason: reason}
}

func closeAndStageSentryRoot(
	ctx context.Context, t testing.TB, client *ethclient.Client, app sentryTestApp, root sentryTestRoot,
) (uint64, common.Hash) {
	t.Helper()
	mineSentryThrough(ctx, t, client, root.close)
	epoch, stage, err := waitForPRTStage(ctx, app.name, root.epoch, app.dave)
	require.NoError(t, err)
	require.NotNil(t, epoch.StagedTransactionHash)
	receipt, err := client.TransactionReceipt(ctx, *epoch.StagedTransactionHash)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	require.Equal(t, stage, receipt.BlockNumber.Uint64())
	return stage, receipt.BlockHash
}

func assertSentryWinnerBoundary(
	ctx context.Context, t testing.TB, client *ethclient.Client, app sentryTestApp, root sentryTestRoot,
	wantRoot, wantFinal common.Hash,
) {
	t.Helper()
	for _, height := range []uint64{root.close - 1, root.close} {
		header, err := client.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
		require.NoError(t, err)
		opts := &bind.CallOpts{Context: ctx, BlockHash: header.Hash()}
		result, err := app.dave.CanStageTournamentResult(opts)
		require.NoError(t, err)
		require.Zero(t, result.EpochNumber.Cmp(new(big.Int).SetUint64(root.epoch)))
		require.Equal(t, height == root.close, result.IsFinished)
		if result.IsFinished {
			require.False(t, result.IsTournamentFailed)
			require.Equal(t, wantRoot, common.Hash(result.WinnerCommitment))
			require.Equal(t, wantFinal, common.Hash(result.WinnerPostEpochMachineStateHash))
			standing, err := root.view.TournamentStanding(opts)
			require.NoError(t, err)
			require.Equal(t, root.close, standing.FinishedAt)
		}
		requireSentrySlotUnused(ctx, t, app, root.epoch, 1, header.Hash())
	}
}

func requireSentrySlotUnused(ctx context.Context, t testing.TB, app sentryTestApp, epoch, slot uint64, hash common.Hash) {
	t.Helper()
	voted, err := app.dave.HasSentryClaimedInEpoch(&bind.CallOpts{Context: ctx, BlockHash: hash},
		new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(slot))
	require.NoError(t, err)
	require.False(t, voted)
}

func assertSentryAcceptanceCondition(
	ctx context.Context, t testing.TB, app sentryTestApp, epoch uint64, hash common.Hash, staged, agrees bool,
) {
	t.Helper()
	got, err := app.dave.CanAcceptStagedTournamentResult(&bind.CallOpts{Context: ctx, BlockHash: hash})
	require.NoError(t, err)
	require.Zero(t, got.EpochNumber.Cmp(new(big.Int).SetUint64(epoch)))
	require.Equal(t, staged, got.IsTournamentResultStaged)
	require.Equal(t, agrees, got.DoAllSentriesAgreeWithStagedTournamentResult)
	require.False(t, got.IsClaimStagingPeriodOver)
}

func requireSentryAccept(
	ctx context.Context, t testing.TB, client *ethclient.Client, app sentryTestApp, root sentryTestRoot, signer common.Address,
) *types.Receipt {
	t.Helper()
	accepted := waitForPrtEpochAcceptedAndBondRecovered(ctx, t, require.New(t), client, app.name, root.epoch, root.address)
	receipt, err := client.TransactionReceipt(ctx, *accepted.AcceptedTransactionHash)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	tx, pending, err := client.TransactionByHash(ctx, receipt.TxHash)
	require.NoError(t, err)
	require.False(t, pending)
	require.Equal(t, &app.consensusAddress, tx.To())
	from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	require.NoError(t, err)
	require.Equal(t, signer, from)
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	epoch := new(big.Int).SetUint64(root.epoch)
	data, err := contract.Pack("acceptStagedTournamentResult", epoch)
	require.NoError(t, err)
	require.Equal(t, data, tx.Data())
	epoch.Add(epoch, big.NewInt(1))
	var sealed *idaveconsensus.IDaveConsensusEpochSealed
	for _, entry := range receipt.Logs {
		if entry.Address == app.consensusAddress && len(entry.Topics) != 0 && entry.Topics[0] == contract.Events["EpochSealed"].ID {
			require.Nil(t, sealed)
			sealed, err = app.dave.ParseEpochSealed(*entry)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, sealed, "the accept transaction seals the next epoch")
	require.Zero(t, sealed.EpochNumber.Cmp(epoch))
	t.Logf("sentry case accepted app=%s epoch=%d tx=%s block=%d", app.name, root.epoch, receipt.TxHash, receipt.BlockNumber.Uint64())
	return receipt
}

func requireSentryRPCRead(t testing.TB, requests []sentryRPCRequest, target common.Address) {
	t.Helper()
	require.True(t, slices.ContainsFunc(requests, func(request sentryRPCRequest) bool {
		return request.Method == sentryRPCCall && request.To == target
	}), "the proxy must observe the node reading %s during this window", target)
}

func requireNoSentryRPC(t testing.TB, requests []sentryRPCRequest, target common.Address, methods ...string) {
	t.Helper()
	for _, method := range methods {
		selector := sentryMethod(t, method)
		for _, request := range requests {
			require.False(t, request.matchesMethod(target, selector), "unexpected %s for %s via %s", method, target, request.Method)
		}
	}
}
