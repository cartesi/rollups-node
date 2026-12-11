// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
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
			for _, epoch := range []uint64{0, 1} {
				// Check the join while its historical state is still retained.
				// Finalizing mines the full tournament timeout.
				waitForTournamentAndCommitment(ctx, t, require, appName, epoch)
				s.requireRootJoinClockLog(ctx, t, require, appName, epoch)
				finalizePrtEpoch(ctx, t, require, ethClient, appName, epoch)
			}
		},
	})

	s.T().Log("=== PRT lifecycle complete: L1 -> Machine -> Tournament -> L1 execution verified ===")
}

// requireRootJoinClockLog checks both budgets against the contract at the
// block of the local commitment's join.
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
	defer func() { require.NoError(joins.Close()) }()
	require.True(joins.Next(), "the local commitment joined the root of epoch %d", index)
	join := joins.Event.Raw
	require.False(joins.Next(), "the local commitment joins the root one time")
	require.NoError(joins.Error())
	require.GreaterOrEqual(join.BlockNumber, descriptor.StartInstant)
	use := join.BlockNumber - descriptor.StartInstant
	require.Less(use, descriptor.Allowance)

	opts := &bind.CallOpts{Context: ctx, BlockHash: join.BlockHash}
	standing, err := root.CommitmentStanding(opts, *epoch.Commitment)
	require.NoError(err)
	require.True(standing.Joined)
	require.False(standing.ClockRunning, "the uncontested join pauses its clock at the initial allowance")
	require.Equal(descriptor.Allowance-use, standing.ClockAllowance)

	app, err := readRuntimeValidationApplication(ctx, runtimeValidationRPCClient(), appName)
	require.NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.ConsensusAddress, s.ethClient)
	require.NoError(err)
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	require.NoError(err)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	require.NoError(err)
	params, err := factory.TournamentParameters(opts, descriptor.Level)
	require.NoError(err)
	require.Equal(descriptor.Allowance, params.MaxAllowance)
	require.Positive(params.Levels)
	// The release profile reserves two responses for the root and one refill
	// for each inner level, as specified in ClockBudgets.sol.
	responses := new(big.Int).Lsh(new(big.Int).SetUint64(params.ResponseBudget), 1)
	refill := new(big.Int).Add(new(big.Int).SetUint64(params.CommitmentBudget), responses)
	reserved := new(big.Int).Mul(new(big.Int).SetUint64(params.Levels-1), refill)
	reserved.Add(reserved, responses)
	budget := new(big.Int).Sub(new(big.Int).SetUint64(descriptor.Allowance), reserved)
	require.True(budget.IsUint64(), "the profile must reserve at most the root allowance")
	delay := budget.Uint64()
	delayUsed := min(delay, use)

	identity := fmt.Sprintf("condition=prt_root_join_clock_use application=%s epoch_index=%d ", appName, index)
	blocks := fmt.Sprintf("start_block=%d join_block=%d join_tx=%s", descriptor.StartInstant, join.BlockNumber, join.TxHash.Hex())
	clock := fmt.Sprintf("clock_use=%d allowance=%d commitment_clock_remaining_blocks=%d", use, descriptor.Allowance,
		standing.ClockAllowance)
	margin := fmt.Sprintf("delay_budget_blocks=%d delay_budget_used_blocks=%d "+
		"delay_budget_remaining_blocks=%d delay_budget_excess_blocks=%d",
		delay, delayUsed, delay-delayUsed, use-delayUsed)
	requirePrtProtectionLogs(ctx, t, &s.LogChecker, ExpectedLog{Level: LevelInfo, ExactlyOnce: true,
		Pattern: regexp.MustCompile(regexp.QuoteMeta(identity) + ".*" + regexp.QuoteMeta(blocks) + ".*" +
			regexp.QuoteMeta(clock) + ".*" + regexp.QuoteMeta(margin) + `\b`),
		Reason: "the node logs the initial commitment clock and the verified delay budget of its root join one time",
	})
}
