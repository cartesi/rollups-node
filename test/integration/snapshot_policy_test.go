// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

// IMPORTANT: These integration tests share a single Anvil blockchain instance.
// PRT tests call anvilMine() which globally advances the block number, affecting
// Authority epoch boundaries. Tests MUST NOT run in parallel (no t.Parallel()).
// The go test runner executes tests within a package sequentially by default,
// which is required for correctness here.

package integration

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type SnapshotCadenceSuite struct {
	suite.Suite
	LogChecker
	ctx     context.Context
	cancel  context.CancelFunc
	appName string
}

var snapshotRestartExpectedLogs = []ExpectedLog{
	{
		Pattern: regexp.MustCompile(`BlockOutOfRangeError`),
		Level:   LevelError,
		Reason:  "transient Anvil error during rapid block mining or post-restart catchup",
	},
}

func TestSnapshotCadence(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("skipping: node is externally managed (compose); " +
			"snapshot policy tests require test-managed node for restart")
	}
	suite.Run(t, new(SnapshotCadenceSuite))
}

func (s *SnapshotCadenceSuite) SetupSuite() {
	s.ctx, s.cancel = context.WithTimeout(
		context.Background(), 30*time.Minute)
}

func (s *SnapshotCadenceSuite) TearDownSuite() {
	// If a test failed mid-restart, the node may be stopped. Restart it
	// so subsequent test suites have a running node.
	if sharedNode == nil {
		s.T().Log("Restarting shared node for subsequent tests...")
		startSharedNode(s.T())
	}
	s.cancel()
}

func (s *SnapshotCadenceSuite) SetupTest() {
	s.StartLogCapture()
	s.appName = ""
}

func (s *SnapshotCadenceSuite) TearDownTest() {
	if s.appName != "" {
		s.T().Logf("Disabling application %s", s.appName)
		if err := disableApplication(s.ctx, s.appName); err != nil {
			s.T().Logf(
				"warning: failed to disable %s: %v", s.appName, err)
		}
	}
	s.CheckLogs(s.T())
}

// deployWithSnapshotGap verifies the interval saved by the deployment flag
// before it enables the application.
func (s *SnapshotCadenceSuite) deployWithSnapshotGap(
	appName, dappPath string,
	gap uint64,
	extraDeployArgs ...string,
) string {
	require := s.Require()
	t := s.T()

	deployArgs := append(
		[]string{"--salt", uniqueSalt(), "--enable=false"},
		extraDeployArgs...)
	deployArgs = append(deployArgs, "--snapshot-gap-inputs", strconv.FormatUint(gap, 10))

	t.Logf("    deploying %s in disabled state...", appName)
	addr, err := deployApplication(
		s.ctx, appName, dappPath, deployArgs...)
	require.NoError(err, "deploy echo-dapp (disabled)")
	t.Logf("    deployed at %s (disabled)", addr)

	configured, err := runCLI(s.ctx, "app", "execution-parameters", "get", appName, "snapshot_gap_inputs")
	require.NoError(err, "read snapshot cadence after deploy")
	require.Equal(strconv.FormatUint(gap, 10), strings.TrimSpace(configured))

	t.Logf("    enabling application %s...", appName)
	_, err = runCLI(s.ctx,
		"app", "status", appName, "enabled", "--yes")
	require.NoError(err, "enable application")

	return addr
}

// snapshotCadenceConfig configures a snapshot policy test.
type snapshotCadenceConfig struct {
	// Policy is the snapshot policy to test.
	Gap uint64
	// ExtraDeployArgs are additional CLI flags for deploy (e.g., "--prt").
	ExtraDeployArgs []string
	// PreClaimHook, if non-nil, is called before claim/execution verification.
	PreClaimHook func(
		ctx context.Context, t testing.TB,
		require *require.Assertions, appName string,
	)
}

// runSnapshotCadenceTest runs the shared test flow for a given snapshot policy:
// deploy with policy, send input, restart node, send another, verify pipeline.
func (s *SnapshotCadenceSuite) runSnapshotCadenceTest(cfg snapshotCadenceConfig) {
	require := s.Require()
	dappPath := envOrDefault(
		"CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	policyStr := strconv.FormatUint(cfg.Gap, 10)
	s.appName = uniqueAppName("snap-" + policyStr)
	defer timed(s.T(), "snapshot "+policyStr+" test")()

	// === Deploy with snapshot policy ===

	s.T().Logf(
		"--- Setup: deploying echo-dapp with %s snapshot policy ---",
		policyStr)
	addr := s.deployWithSnapshotGap(
		s.appName, dappPath, cfg.Gap, cfg.ExtraDeployArgs...)

	err := anvilSetBalance(s.ctx, addr, oneEtherWei)
	require.NoError(err, "fund application contract")
	s.T().Log("    funded application contract with 1 ETH")

	// === Send first input ===

	s.T().Logf("Sending first input (snap-%s-1)...", policyStr)
	idx1, _, _ := sendInputThroughRelay(
		s.ctx, s.T(), common.HexToAddress(addr), "snap-"+policyStr+"-1")
	s.T().Logf("    input sent (index=%d)", idx1)

	func() {
		defer timed(s.T(), "wait for first input")()
		processCtx, processCancel := context.WithTimeout(
			s.ctx, inputProcessingTimeout)
		defer processCancel()

		input, err := waitForInputProcessed(
			processCtx, s.T(), s.appName, idx1)
		require.NoError(err, "wait for first input processing")
		require.Equal(
			model.InputCompletionStatus_Accepted, input.Status)
		s.T().Log("    first input ACCEPTED")
	}()

	outputs, err := readOutputs(s.ctx, s.appName)
	require.NoError(err, "read outputs after first input")
	require.Equal(
		uint64(echoOutputsPerInput), outputs.Pagination.TotalCount,
		"should have %d outputs after 1 input", echoOutputsPerInput)
	s.T().Logf("    verified %d outputs after first input",
		echoOutputsPerInput)

	// === Restart node to test snapshot loading ===

	s.T().Logf(
		"Restarting node to test snapshot loading with %s policy...",
		policyStr)
	func() {
		defer timed(s.T(), "node restart cycle ("+policyStr+")")()
		stopSharedNode(s.T())
		startSharedNode(s.T())
	}()

	// === Send second input after restart ===

	s.T().Logf(
		"Sending second input after restart (snap-%s-2)...", policyStr)
	idx2, _, err := sendInput(
		s.ctx, s.appName, "snap-"+policyStr+"-2")
	require.NoError(err, "send second input after restart")
	s.T().Logf("    input sent (index=%d)", idx2)

	func() {
		defer timed(s.T(), "wait for second input after restart")()
		processCtx, processCancel := context.WithTimeout(
			s.ctx, inputProcessingTimeout)
		defer processCancel()

		input, err := waitForInputProcessed(
			processCtx, s.T(), s.appName, idx2)
		require.NoError(err, "wait for second input after restart")
		require.Equal(
			model.InputCompletionStatus_Accepted, input.Status)
		s.T().Log("    second input ACCEPTED after restart")
	}()

	if cfg.Gap == 1 {
		// The test harness owns this log and supplies its path.
		log, err := os.ReadFile(os.Getenv("CARTESI_TEST_NODE_LOG_FILE")) //nolint:gosec
		require.NoError(err, "read node log")
		var found bool
		for line := range strings.SplitSeq(string(log), "\n") {
			if strings.Contains(line, "Loaded verified snapshot boundary") && strings.Contains(line, s.appName) {
				found = true
				break
			}
		}
		require.True(found, "restart must load a verified snapshot for this application")
	}

	outputsAfter, err := readOutputs(s.ctx, s.appName)
	require.NoError(err, "read outputs after restart")
	require.Equal(
		uint64(2*echoOutputsPerInput),
		outputsAfter.Pagination.TotalCount,
		"should have %d outputs after 2 inputs",
		2*echoOutputsPerInput)
	s.T().Logf("    verified %d outputs after restart",
		2*echoOutputsPerInput)

	// === Optional pre-claim hook (e.g. PRT tournament settlement) ===

	if cfg.PreClaimHook != nil {
		cfg.PreClaimHook(s.ctx, s.T(), require, s.appName)
	}

	// === Verify full L1 pipeline ===

	s.T().Log("Verifying claim and execution...")
	epochIndex := outputs.Data[0].EpochIndex

	var voucherIdx, noticeIdx uint64
	voucherFound, noticeFound := false, false
	for _, out := range outputs.Data {
		if out.DecodedData == nil {
			continue
		}
		switch out.DecodedData.Type {
		case "Voucher":
			voucherIdx = out.Index
			voucherFound = true
		case "Notice":
			noticeIdx = out.Index
			noticeFound = true
		}
	}
	require.True(voucherFound, "voucher output not found")
	require.True(noticeFound, "notice output not found")

	verifyClaimAndExecute(s.ctx, s.T(), require, verifyAndExecuteConfig{
		AppName:      s.appName,
		EpochIndex:   epochIndex,
		EpochOutputs: outputs.Data,
		VoucherIdx:   voucherIdx,
		NoticeIdx:    noticeIdx,
	})

	s.T().Logf("=== Snapshot %s test complete ===", policyStr)
}

// TestSnapshotCadenceEveryInput tests a gap of one input
// with Authority consensus.
func (s *SnapshotCadenceSuite) TestSnapshotCadenceEveryInput() {
	// The node restart mid-test interrupts in-flight RPC queries against
	// Anvil; the reader-side scan can also briefly outpace block
	// production. Tolerate the transient error class — it retries.
	s.SetExpectedLogs(s.T(), snapshotRestartExpectedLogs...)
	s.runSnapshotCadenceTest(snapshotCadenceConfig{
		Gap: 1,
	})
}

// TestSnapshotCadenceEveryEpoch tests a zero gap
// with Authority consensus.
func (s *SnapshotCadenceSuite) TestSnapshotCadenceEveryEpoch() {
	s.SetExpectedLogs(s.T(), snapshotRestartExpectedLogs...)
	s.runSnapshotCadenceTest(snapshotCadenceConfig{
		Gap: 0,
	})
}

// TestSnapshotCadenceEveryInputPrt tests a gap of one input
// with PRT (Dave) consensus.
func (s *SnapshotCadenceSuite) TestSnapshotCadenceEveryInputPrt() {
	// PRT settlement mines hundreds of blocks rapidly, which can cause
	// transient BlockOutOfRangeError in the EVM reader.
	s.SetExpectedLogs(s.T(), snapshotRestartExpectedLogs...)

	endpoint := envOrDefault(
		"CARTESI_BLOCKCHAIN_HTTP_ENDPOINT", "http://localhost:8545")
	ethClient, err := ethclient.Dial(endpoint)
	s.Require().NoError(err, "dial ethclient")
	defer ethClient.Close()

	s.runSnapshotCadenceTest(snapshotCadenceConfig{
		Gap:             1,
		ExtraDeployArgs: []string{"--prt"},
		PreClaimHook: func(
			ctx context.Context, t testing.TB,
			_ *require.Assertions, appName string,
		) {
			assertReloadedPrtCommitmentCLI(ctx, t, ethClient, appName)
		},
	})
}

// TestSnapshotCadenceDefaultGapPrt tests the default periodic gap
// with PRT (Dave) consensus.
func (s *SnapshotCadenceSuite) TestSnapshotCadenceDefaultGapPrt() {
	// PRT settlement mines hundreds of blocks rapidly, which can cause
	// transient BlockOutOfRangeError in the EVM reader.
	s.SetExpectedLogs(s.T(), snapshotRestartExpectedLogs...)

	endpoint := envOrDefault(
		"CARTESI_BLOCKCHAIN_HTTP_ENDPOINT", "http://localhost:8545")
	ethClient, err := ethclient.Dial(endpoint)
	s.Require().NoError(err, "dial ethclient")
	defer ethClient.Close()

	s.runSnapshotCadenceTest(snapshotCadenceConfig{
		Gap:             model.PrtDefaultSnapshotGapInputs,
		ExtraDeployArgs: []string{"--prt"},
		PreClaimHook: func(
			ctx context.Context, t testing.TB,
			require *require.Assertions, appName string,
		) {
			finalizePrtEpoch(ctx, t, require, ethClient, appName, 0)
			finalizePrtEpoch(ctx, t, require, ethClient, appName, 1)
		},
	})
}

func (s *SnapshotCadenceSuite) TestSnapshotCadenceChangeAppliesToNextEpoch() {
	s.SetExpectedLogs(s.T(), snapshotRestartExpectedLogs...)
	r := s.Require()
	s.appName = uniqueAppName("snap-change")
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	const epochLength = 128
	s.deployWithSnapshotGap(s.appName, dappPath, 1, "--epoch-length", strconv.FormatUint(epochLength, 10))

	client := newIntegrationEthClient(s.ctx, s.T())
	defer client.Close()
	head, err := client.BlockNumber(s.ctx)
	r.NoError(err)
	r.NoError(anvilMine(s.ctx, int(epochLength-head%epochLength)), "start before the first input of a full epoch")

	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, os.Getenv("CARTESI_DATABASE_CONNECTION"))
	r.NoError(err)
	defer repo.Close()
	send := func(payload string) *model.Input {
		index, _, err := sendInput(s.ctx, s.appName, payload)
		r.NoError(err)
		ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
		defer cancel()
		result, err := waitForInputProcessed(ctx, s.T(), s.appName, index)
		r.NoError(err)
		r.Equal(model.InputCompletionStatus_Accepted, result.Status)
		input, err := repo.GetInput(ctx, s.appName, index)
		r.NoError(err)
		return input
	}

	first := send("before cadence change")
	r.NotNil(first.SnapshotURI, "the deploy flag requests a snapshot after the first input")
	_, err = runCLI(s.ctx, "app", "execution-parameters", "set", s.appName, "snapshot_gap_inputs", "0")
	r.NoError(err)
	second := send("after cadence change in the same epoch")
	r.Equal(first.EpochIndex, second.EpochIndex)
	r.NotNil(second.SnapshotURI, "the open epoch keeps the gap fixed by its first input")
	minePastEpochBoundary(s.ctx, s.T(), r, s.appName, second.EpochIndex)

	third := send("first input of the next epoch")
	r.Greater(third.EpochIndex, second.EpochIndex)
	r.Nil(third.SnapshotURI, "the next epoch uses the new end-of-epoch cadence")

	minePastEpochBoundary(s.ctx, s.T(), r, s.appName, third.EpochIndex)
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	epoch, err := waitForEpochStatus(ctx, s.T(), s.appName, third.EpochIndex, model.EpochStatus_ClaimAccepted)
	r.NoError(err)
	input, err := repo.GetInput(ctx, s.appName, third.Index)
	r.NoError(err)
	r.NotNil(input.SnapshotURI, "closing the epoch publishes its final boundary even with gap zero")
	r.Equal(epoch.MachineHash, input.MachineHash, "the final boundary uses the machine Merkle root in the claim")
}
