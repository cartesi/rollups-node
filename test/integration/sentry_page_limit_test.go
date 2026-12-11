// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

const sentryInventoryTestName = "TestSentryInventoryExceedsOnePage"

var sentryInventoryRPC *sentryRPCProxy
var sentryInventoryLogs LogChecker

func isSentryInventoryRun(pattern string) bool {
	return pattern == "^"+sentryInventoryTestName+"$" || pattern == sentryInventoryTestName
}

func prepareSentryInventoryNode() ([]string, func(), error) {
	proxy, closeProxy, err := startSentryRPCProxy()
	if err != nil {
		return nil, nil, err
	}
	sentryInventoryRPC = proxy
	sentryInventoryLogs.StartLogCapture()
	return []string{
		config.BLOCKCHAIN_HTTP_ENDPOINT + "=" + proxy.URL,
		config.FEATURE_SENTRY_ENABLED + "=true",
		"CARTESI_LOG_LEVEL_PRT=debug",
		"CARTESI_PRT_POLLING_INTERVAL=1",
	}, closeProxy, nil
}

func TestSentryInventoryExceedsOnePage(t *testing.T) {
	// Anvil 1.5.1 can answer a read pinned to the latest block with the state
	// of the block it is mining on the long shared sentry chain. Use a fresh
	// devnet here. Move the case back to sentry when the devnet Anvil is updated.
	proxy := sentryInventoryRPC
	if proxy == nil {
		t.Skip("run the sentry-inventory shard by itself on a fresh devnet and database")
	}
	require.True(t, isNodeSelfManaged(), "the dedicated shard must start its own node with sentry enabled")
	node := sharedNode
	logs := &sentryInventoryLogs
	logs.SetExpectedLogs(t)
	t.Cleanup(func() { logs.CheckLogs(t) })

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	policy, err := config.GetBlockchainDefaultBlock()
	require.NoError(t, err)
	require.Equal(t, model.DefaultBlock_Latest, policy)
	setSentryTransactionMining(ctx, t)
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	filter := repository.ApplicationFilter{ConsensusType: new(model.Consensus_PRT)}
	_, total, err := repo.ListApplications(ctx, filter, repository.Pagination{}, false)
	require.NoError(t, err)
	require.Zero(t, total, "the dedicated shard starts with a fresh database")
	filter.Enabled = new(true)

	signer := sentryTestSigner(t)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-page-candidate", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		roster: []common.Address{signer, other},
	})
	root := prepareOpenSentryRoot(ctx, t, client, app, 0)
	requireUnusedSentrySlot(ctx, t, app, root.epoch, 1)

	// Foreclosure keeps all these registrations enabled without any new joins
	// or settlement transactions. Only the candidate has a useful vote.
	const guardian = 5
	withdrawal, _ := withdrawalConfigForGuardian(t, guardian)
	siblings := make([]string, 0, sentryFixturePageSize)
	for range sentryFixturePageSize {
		name := uniqueAppName("sentry-page-foreclosed")
		address, err := deployApplication(ctx, name, sentryEchoPath(), prtFlag, "--salt", uniqueSalt(),
			"--enable=false", "--withdrawal-config", withdrawal, claimStagingPeriodFlag, fmt.Sprint(sentryWindowBlocks))
		require.NoError(t, err)
		siblings = append(siblings, name)
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			require.NoError(t, disableApplication(cleanup, name))
		})
		require.NoError(t, guardianForeclose(ctx, address, guardian))
	}
	// Only the test sends transactions here. Enable all siblings at the
	// same head, while the candidate's tournament is still open.
	inventoryHead, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Less(t, inventoryHead.Number.Uint64(), root.close)
	mark := proxy.mark()
	for _, name := range siblings {
		_, err := runCLI(ctx, "app", "status", name, "enabled", "--yes")
		require.NoError(t, err)
	}
	require.NoError(t, pollUntil(ctx, time.Second, func() (bool, error) {
		apps, total, err := repo.ListApplications(ctx, filter, repository.Pagination{}, false)
		if err != nil || total != sentryFixturePageSize+1 {
			return false, err
		}
		for _, entry := range apps {
			if entry.ID != app.id && !entry.IsForeclosed() {
				return false, nil
			}
		}
		return true, nil
	}), "the reader must observe all eight foreclosures and keep nine PRT applications enabled")
	last, err := repo.GetApplication(ctx, siblings[len(siblings)-1])
	require.NoError(t, err)
	requirePrtProtectionLogs(ctx, t, logs, requiredSentryCaseLog(LevelWarn,
		`PRT sentry application inventory exceeds one page .*condition=prt_sentry_wait reason=application_page_limit `+
			fmt.Sprintf(`last_useful_block_known=false page_size=8 enabled_lower_bound=9 application_boundary=%d block=%d block_hash=%s`,
				last.ID, inventoryHead.Number.Uint64(), regexp.QuoteMeta(inventoryHead.Hash().Hex())),
		"the sender reports a truncated nine-application inventory"))
	waitNonceAt := func(hash common.Hash) {
		proxy.waitRequest(ctx, t, proxy.mark(), func(r sentryRPCRequest) bool {
			return r.Method == sentryRPCNonce && r.To == signer && r.BlockHash == hash
		})
	}
	waitNonceAt(inventoryHead.Hash())

	// Advance to the close with the original node still up. The observed
	// stage and recovered bond make the candidate useful while nine are enabled.
	mineSentryThrough(ctx, t, client, root.close)
	closeHead, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, closeHead, root.close)
	_, stagedAt, err := waitForPRTStage(ctx, app.name, root.epoch, app.dave)
	require.NoError(t, err)
	waitForRootBondRecovered(ctx, t, require.New(t), client, root.address)
	requireUnusedSentrySlot(ctx, t, app, root.epoch, 1)
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	require.Less(t, head.Number.Uint64(), stagedAt+sentryWindowBlocks)
	waitNonceAt(head.Hash())

	// Keep the node running while blocks arrive one at a time across the inventory change.
	advanceMark := proxy.mark()
	setAnvilIntervalMining(ctx, t, 1)
	advancingRead := func(r sentryRPCRequest) bool {
		return r.Method == sentryRPCNonce && r.To == signer && r.BlockHash != (common.Hash{}) && r.BlockHash != head.Hash()
	}
	read := proxy.waitRequest(ctx, t, advanceMark, advancingRead)
	advanced, err := client.HeaderByHash(ctx, read.BlockHash)
	require.NoError(t, err)
	require.Greater(t, advanced.Number.Uint64(), head.Number.Uint64())
	t.Logf("sentry read block %d with nine applications on the advancing chain", advanced.Number.Uint64())
	// Another publisher read gives the turn at the newer head time to finish.
	proxy.waitRequest(ctx, t, proxy.mark(), advancingRead)

	voteMethod := sentryMethod(t, "submitSentryClaim")
	for _, request := range proxy.requestsSince(mark) {
		require.False(t, request.Tx != nil && bytes.HasPrefix(request.Tx.Data(), voteMethod),
			"the truncated inventory must withhold sentry transactions")
	}
	requireUnusedSentrySlot(ctx, t, app, root.epoch, 1)

	require.NoError(t, disableApplication(ctx, last.Name))
	_, total, err = repo.ListApplications(ctx, filter, repository.Pagination{}, false)
	require.NoError(t, err)
	require.Equal(t, sentryFixturePageSize, total)
	vote := requireSentryVote(ctx, t, client, app, root.epoch, signer, 1, root.initial, 1)
	require.Greater(t, vote.receipt.BlockNumber.Uint64(), head.Number.Uint64())
	require.Greater(t, vote.receipt.BlockNumber.Uint64(), advanced.Number.Uint64())
	require.Less(t, vote.receipt.BlockNumber.Uint64(), stagedAt+sentryWindowBlocks)
	require.Same(t, node, sharedNode, "the node stays up across the inventory change")
}
