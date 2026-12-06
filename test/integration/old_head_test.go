// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"math/big"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
)

// The devnet mines one block each second, so a limit of some seconds is far
// from a normal block age.
const (
	oldHeadTestLimitSeconds = 15
	oldHeadTestLimit        = oldHeadTestLimitSeconds * time.Second
)

// The EVM Reader repeats the ERROR of an old latest block each minute.
const oldLatestHeadReportInterval = time.Minute

// While the Anvil mining stops, the EVM Reader logs one ERROR for the old
// latest block. When the mining comes back, the report ends: the next stop
// gives a new ERROR at once, not after the repetition interval.
func TestEvmReaderReportsOldLatestBlock(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test starts the node with its own block age limit")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	t.Cleanup(client.Close)

	var logs LogChecker
	logs.StartLogCapture()
	t.Cleanup(func() { logs.CheckLogs(t) })
	// Cleanups run in reverse order: the mining comes back before the node
	// starts again with the limits of the other tests.
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		startSharedNode(t)
	})
	t.Cleanup(func() {
		restore, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, anvilRPC(restore, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(restore, "evm_setIntervalMining", 1))
	})
	stopSharedNode(t)
	startSharedNodeWithEnv(t, config.EVM_READER_POLLING_INTERVAL+"=1",
		config.EVM_READER_LATEST_BLOCK_MAX_AGE+"="+strconv.Itoa(oldHeadTestLimitSeconds))

	first, firstSeen := stopMiningUntilOldHeadError(ctx, t, client)
	logs.SetExpectedLogs(t, first)

	resumed := time.Now()
	setAnvilAutomine(ctx, t, true)
	setAnvilIntervalMining(ctx, t, 1)
	newHead := ExpectedLog{
		Pattern: regexp.MustCompile(`Got new block header service=evm-reader block=`),
		Level:   LevelInfo,
	}
	require.NoError(t, pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(resumed, time.Now(), []ExpectedLog{newHead})
		return err == nil && matches[0] > 0, err
	}), "the reader must read a new block after the mining comes back")

	second, secondSeen := stopMiningUntilOldHeadError(ctx, t, client)
	logs.SetExpectedLogs(t, first, second)
	// Five seconds cover the delay of the test in seeing the first ERROR.
	require.Less(t, secondSeen.Sub(firstSeen), oldLatestHeadReportInterval-5*time.Second,
		"the new block ended the report, so the second ERROR does not wait for the interval of the first")
}

func TestEvmReaderReportsOldSafeBlock(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test restarts the node with the safe policy")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	t.Cleanup(client.Close)
	var logs LogChecker
	logs.StartLogCapture()
	t.Cleanup(func() { logs.CheckLogs(t) })
	t.Cleanup(func() {
		restore, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		setAnvilAutomine(restore, t, true)
		setAnvilIntervalMining(restore, t, 1)
	})

	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, false)
	safe, err := client.HeaderByNumber(ctx, big.NewInt(rpc.SafeBlockNumber.Int64()))
	require.NoError(t, err)
	latest, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.Less(t, safe.Number.Uint64(), latest, "the safe block must be distinct from the latest block")
	expected := ExpectedLog{
		Pattern: regexp.MustCompile(`Safe block is old: .* service=evm-reader condition=safe_block_old ` +
			`block=` + safe.Number.String() + ` age=\S+ limit=` + regexp.QuoteMeta(oldHeadTestLimit.String()) + `\s*$`),
		Level: LevelError, Required: true, ExactlyOnce: true,
		Reason: "the safe block reached the observation policy age limit",
	}
	logs.SetExpectedLogs(t, expected)
	startReaderNodeWithPolicy(ctx, t, model.DefaultBlock_Safe,
		config.EVM_READER_POLLING_INTERVAL+"=1",
		config.EVM_READER_LATEST_BLOCK_MAX_AGE+"=300",
		config.EVM_READER_FINALIZED_BLOCK_MAX_AGE+"="+strconv.Itoa(oldHeadTestLimitSeconds))
	wait, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	require.NoError(t, pollUntil(wait, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(logs.logStart, time.Now(), []ExpectedLog{expected})
		return err == nil && matches[0] > 0, err
	}), "the reader must report the exact safe block at the policy age limit")

	setAnvilAutomine(ctx, t, true)
	setAnvilIntervalMining(ctx, t, 1)
	app := uniqueAppName("old-safe-head")
	_, err = deployApplication(ctx, app, echoTemplate(), "--salt", uniqueSalt())
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, disableApplication(cleanup, app))
	})
	index, block, err := sendInput(ctx, app, "0x73616665")
	require.NoError(t, err)
	input, err := waitForInputProcessed(ctx, t, app, index)
	require.NoError(t, err, "the reader and advancer must resume after the safe block advances")
	require.Equal(t, block, input.BlockNumber)
	require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
}

// stopMiningUntilOldHeadError stops the mining and waits for the ERROR of
// the last block. The ERROR must not come before the block is older than the
// limit, and it must not repeat at each poll. It returns the expected log and
// the time when the test saw the ERROR.
func stopMiningUntilOldHeadError(ctx context.Context, t *testing.T, client *ethclient.Client) (ExpectedLog, time.Time) {
	t.Helper()
	setAnvilIntervalMining(ctx, t, 0)
	setAnvilAutomine(ctx, t, false)
	stopped := time.Now()
	head, err := client.HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	expected := ExpectedLog{
		Pattern: regexp.MustCompile(`Latest block is old: .* service=evm-reader condition=latest_block_old ` +
			`block=` + head.Number.String() + ` age=`),
		Level: LevelError, Required: true, ExactlyOnce: true,
		Reason: "the Anvil mining stopped for longer than the latest block limit",
	}
	old := time.Unix(int64(head.Time), 0).Add(oldHeadTestLimit) //nolint:gosec // A devnet timestamp fits.
	count := func() int {
		_, matches, err := readNodeLogMatches(stopped, time.Now(), []ExpectedLog{expected})
		require.NoError(t, err, "the reader must log one ERROR for block %s", head.Number)
		return matches[0]
	}

	// Two seconds cover the timestamp of the block, which has whole seconds.
	sleepUntil(ctx, t, old.Add(-2*time.Second))
	require.Zero(t, count(), "the ERROR came before block %s was older than the limit", head.Number)
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	require.NoError(t, pollUntil(wait, 250*time.Millisecond, func() (bool, error) { return count() > 0, nil }),
		"the reader must report block %s while the mining is stopped", head.Number)
	seen := time.Now()

	// The reader polls each second. More polls must not log the ERROR again.
	sleepUntil(ctx, t, seen.Add(5*time.Second))
	require.Equal(t, 1, count())
	return expected, seen
}

func sleepUntil(ctx context.Context, t *testing.T, deadline time.Time) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(time.Until(deadline)):
	}
}
