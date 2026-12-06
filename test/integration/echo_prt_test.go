// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type EchoPrtSuite struct {
	suite.Suite
	LogChecker
	ctx     context.Context
	cancel  context.CancelFunc
	appName string

	ethClient *ethclient.Client
}

func TestEchoPrt(t *testing.T) {
	t.Run("cleanup after cancellation", testEchoPrtCleanup)
	suite.Run(t, new(EchoPrtSuite))
}

func (s *EchoPrtSuite) SetupSuite() {
	endpoint := envOrDefault("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT", "http://localhost:8545")
	client, err := ethclient.Dial(endpoint)
	s.Require().NoError(err, "dial ethclient")
	s.ethClient = client
}

func (s *EchoPrtSuite) TearDownSuite() {
	s.ethClient.Close()
}

func (s *EchoPrtSuite) SetupTest() {
	// Each case can wait through several finalized epochs; earlier cases
	// must not consume its existing ten-minute polling budget.
	s.ctx, s.cancel = context.WithTimeout(s.T().Context(), 10*time.Minute)
	s.StartLogCapture()
	s.appName = ""
}

func (s *EchoPrtSuite) TearDownTest() {
	defer s.cancel()
	if s.appName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.T().Logf("Disabling application %s", s.appName)
		if err := disableApplication(ctx, s.appName); err != nil {
			s.T().Errorf("failed to disable application %s: %v", s.appName, err)
		}
	}
	s.CheckLogs(s.T())
}

// TestEchoPrtLifecycle tests the PRT (Dave consensus) path:
// deploy with --prt, send input, verify outputs/reports, then complete
// both epoch 0 (empty, sealed at deploy) and epoch 1 (with input) tournaments.
func (s *EchoPrtSuite) TestEchoPrtLifecycle() {
	// Settlement mines blocks while observers read historical state.
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	ethClient := s.ethClient
	s.appName = uniqueAppName("echo-prt")

	runEchoLifecycleTest(s.ctx, s.T(), s.Require(), echoLifecycleConfig{
		AppName:         s.appName,
		DappPath:        dappPath,
		Payload:         "prt-hello",
		ExtraDeployArgs: []string{prtFlag},
		PreClaimHook: func(ctx context.Context, t testing.TB, require *require.Assertions, appName string) {
			finalizePrtEpoch(ctx, t, require, ethClient, appName, 0)
			s.requireRootJoinClockLog(ctx, t, require, appName, 0)
			finalizePrtEpoch(ctx, t, require, ethClient, appName, 1)
			s.requireRootJoinClockLog(ctx, t, require, appName, 1)
		},
	})

	s.T().Log("=== PRT lifecycle complete: L1 -> Machine -> Tournament -> L1 execution verified ===")
}

// requireRootJoinClockLog checks the INFO for the root join of the node. The
// expected numbers come from the chain: the start block and the allowance of
// the root, and the block of the join event of the local commitment.
func (s *EchoPrtSuite) requireRootJoinClockLog(
	ctx context.Context, t testing.TB, require *require.Assertions, appName string, index uint64,
) {
	t.Helper()
	if os.Getenv("CARTESI_TEST_NODE_LOG_FILE") == "" {
		t.Log("CARTESI_TEST_NODE_LOG_FILE not set, skipping the root join clock log check")
		return
	}
	epoch, err := readEpoch(ctx, appName, index)
	require.NoError(err)
	require.NotNil(epoch.TournamentAddress)
	require.NotNil(epoch.Commitment)
	root, err := itournament.NewITournament(*epoch.TournamentAddress, s.ethClient)
	require.NoError(err)
	descriptor, err := root.TournamentDescriptor(&bind.CallOpts{Context: ctx})
	require.NoError(err)
	joins, err := root.FilterCommitmentJoined(&bind.FilterOpts{Start: descriptor.StartInstant, Context: ctx},
		[][32]byte{*epoch.Commitment}, nil)
	require.NoError(err)
	defer joins.Close()
	require.True(joins.Next(), "the local commitment joined the root of epoch %d", index)
	join := joins.Event.Raw.BlockNumber
	require.False(joins.Next(), "the local commitment joins the root one time")
	require.NoError(joins.Error())
	require.GreaterOrEqual(join, descriptor.StartInstant)
	use := join - descriptor.StartInstant
	require.Less(use, descriptor.Allowance)
	identity := fmt.Sprintf("condition=prt_root_join_clock_use application=%s epoch_index=%d ", appName, index)
	blocks := fmt.Sprintf("start_block=%d join_block=%d ", descriptor.StartInstant, join)
	clock := fmt.Sprintf("clock_use=%d allowance=%d clock_rest=%d", use, descriptor.Allowance, descriptor.Allowance-use)
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{Level: LevelInfo, ExactlyOnce: true,
		Pattern: regexp.MustCompile(regexp.QuoteMeta(identity) + ".*" + regexp.QuoteMeta(blocks) + ".*" +
			regexp.QuoteMeta(clock) + `\b`),
		Reason: "the node logs the clock use of its root join one time",
	})
}
