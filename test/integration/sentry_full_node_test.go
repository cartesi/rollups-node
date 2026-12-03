// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

func TestSentry(t *testing.T) {
	require.True(t, isNodeSelfManaged(), "sentry tests must restart the test-managed node")
	requireSentryTestPage(t.Context(), t)

	client := newIntegrationEthClient(t.Context(), t)
	t.Cleanup(client.Close)
	policy, err := config.GetBlockchainDefaultBlock()
	require.NoError(t, err)
	switch policy {
	case model.DefaultBlock_Latest:
		for _, test := range []struct {
			name string
			run  func(*testing.T, *ethclient.Client)
		}{
			{"winner_vote_and_unanimity", testSentryWinnerVoteAndUnanimity},
			{"nonmember_warns_and_settles", testSentryNonmember},
			{"sibling_waits_while_vote_pending", testSentrySiblingWait},
			{"removed_vote_releases_nonce", testSentryRemovedVote},
			{"invalid_outputs_root", testSentryInvalidOutputsRoot},
			{"terminal_result", testSentryTerminalResult},
			{"rotated_slots", testSentryRotatedSlots},
			{"foreclosed_application", testSentryForeclosedApplication},
			{"outputs_validator_wait", testSentryOutputsValidatorWait},
			{"chain_foreclosed_sibling", testSentryChainForeclosedSibling},
			{"ordinary_action_replaces_vote", testSentryOrdinaryReplacement},
		} {
			t.Run(test.name, func(t *testing.T) { test.run(t, client) })
		}
	case model.DefaultBlock_Finalized:
		mineSentryThrough(t.Context(), t, client, sentryFinalityLag)
		latest, finalized := sentryFinality(t.Context(), t, client)
		t.Logf("finality precondition: head %d, finalized %d", latest, finalized)
		t.Run("dissent_before_finalized_loss", func(t *testing.T) { testSentryDissent(t, client, false) })
		t.Run("dissent_after_lost_restart", func(t *testing.T) { testSentryDissent(t, client, true) })
	case model.DefaultBlock_Safe:
		t.Skip("sentry integration covers latest and finalized")
	case model.DefaultBlock_Pending:
		t.Fatalf("unexpected sentry integration policy %s", policy)
	}
}

const sentryFinalityLag = 64

func sentryFinality(ctx context.Context, t testing.TB, client *ethclient.Client) (uint64, uint64) {
	t.Helper()
	policy, err := client.HeaderByNumber(ctx, big.NewInt(int64(rpc.FinalizedBlockNumber)))
	require.NoError(t, err)
	latest, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, latest, policy.Number.Uint64()+sentryFinalityLag)
	return latest, policy.Number.Uint64()
}
