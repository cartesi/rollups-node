// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

const (
	// One echo input runs for many more machine cycles than this.
	failedClearCycleLimit = uint64(1_000)
	// 2^40 mcycles cover each echo input.
	failedClearRaisedLimit = uint64(1) << 40
	// The PRT service repeats an unchanged stop alert after this interval.
	failedClearStopRepeat = 30 * time.Second
)

// TestPrtJoinsRootAfterFailedClear follows "Respond to a limit failure" in
// docs/execution-parameters.md. A local cycle limit stops the first input of
// a sealed epoch, so the root has no commitment of the node. While FAILED, the
// node does not join, and the PRT service names the root with its join-close
// block. The operator raises the limit and clears FAILED. The node then runs
// the failed input from its start, completes the epoch, and joins the root
// before the join window closes. The stop alert for the root ends at the clear.
//
// Chain time: Anvil mines one block for each transaction and has no interval
// mining. The join window counts blocks, so it stays open while the node works.
// After the clear, the test mines one block and holds the chain there for the
// stop alert's repeat interval plus two polls. The observer publishes the root
// snapshot through that block while the join cannot be included.
func TestPrtJoinsRootAfterFailedClear(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the fixture seals the epoch while the test-managed node is stopped")
	}
	// The EchoPrtSuite fixture methods need only the fields that SetupSuite
	// and SetupTest set. This test is not in the suite, so it can be in a
	// shorter shard than prt.
	s := new(EchoPrtSuite)
	s.SetT(t)
	s.SetupSuite()
	t.Cleanup(s.TearDownSuite)
	s.SetupTest()
	t.Cleanup(s.TearDownTest)
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
	terminalPrefixMining(s.ctx, t)

	r := s.Require()
	ctx, client := s.ctx, s.ethClient
	readerConfig, prtConfig, err := loadRecoveryFixtureConfig()
	r.NoError(err)
	policy := readerConfig.BlockchainDefaultBlock
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	signerIndex, err := strconv.ParseUint(envOrDefault("CARTESI_PRT_AUTH_MNEMONIC_ACCOUNT_INDEX", "6"), 10, 32)
	r.NoError(err)
	signer := transactorForMnemonicIndex(ctx, t, client, uint32(signerIndex)).From

	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("prt-failed-clear")
	name := s.appName
	appAddress, consensusAddress, err := deployApplicationWithConsensus(ctx, name, path,
		prtFlag, "--salt", uniqueSalt(), claimStagingPeriodFlag, "5")
	r.NoError(err)
	root0 := s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	epoch0, err := readEpoch(ctx, name, 0)
	r.NoError(err)
	commitments, err := readCommitments(ctx, name)
	r.NoError(err)
	join0 := findCommitmentForEpoch(commitments.Data, 0)
	r.NotNil(join0)

	// The inputs arrive and epoch 1 seals while the node is stopped. Thus the
	// root exists on chain before the first advance of input 0.
	stopSharedNode(t)
	payloads := []string{"first input of the failed epoch", "second input of the failed epoch"}
	for want, payload := range payloads {
		index, _, err := sendInput(ctx, appAddress, payload)
		r.NoError(err)
		r.Equal(uint64(want), index, "epoch 0 is empty, so these are the first inputs")
	}
	_, err = mineForTournamentTimeout(ctx, client, root0.Address)
	r.NoError(err)
	consensusAddr := common.HexToAddress(consensusAddress)
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddr, client)
	r.NoError(err)
	seal := s.acceptPrtEpochAsExternalSigner(consensus, consensusAddr, epoch0, join0.SubmitterAddress)
	rootAddress, closeBlock := prtProtectionEnd(ctx, t, client, consensusAddr, 1)
	root, err := itournament.NewITournament(rootAddress, client)
	r.NoError(err)
	_, err = runCLI(ctx, "app", "execution-parameters", "set", name, "advance_max_cycles",
		strconv.FormatUint(failedClearCycleLimit, 10))
	r.NoError(err)
	_, err = advanceFixtureFinality(ctx, client, policy)
	r.NoError(err)

	app := advanceAppField(name)
	cycleCause := regexp.QuoteMeta(fmt.Sprintf("advance cycle limit exceeded (advance_max_cycles=%d)", failedClearCycleLimit))
	failureLogs := []ExpectedLog{
		{
			Pattern: regexp.MustCompile(`Error executing advance .*` + app + `.*` + cycleCause),
			Level:   LevelError, Required: true,
			Reason: "the local cycle limit stops input 0",
		},
		{
			Pattern: regexp.MustCompile(`PRT protection stopped .*` + app + `.*` + cycleCause),
			Level:   LevelError,
			Reason:  "the Advancer and the PRT service report the roots without the commitment of the node",
		},
		{
			Pattern: regexp.MustCompile(`\bTick service=advancer\b.*cycle limit`),
			Level:   LevelError,
			Reason:  "the tick reports the error of the advance",
		},
		anvilBlockOutOfRangeAllowlist,
	}
	s.SetExpectedLogs(t, failureLogs...)
	proxy := newPublisherRPCProxy(t, envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
	})
	startSharedNodeWithEnv(t, config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.URL)

	failureCtx, cancelFailure := context.WithTimeout(ctx, inputProcessingTimeout)
	defer cancelFailure()
	r.NoError(waitForApplicationStatus(failureCtx, t, name, model.ApplicationStatus_Failed.String()))
	failed, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.True(failed.Enabled)
	r.Equal(model.ApplicationStatus_Failed, failed.Status)
	r.NotNil(failed.Reason)
	reason := *failed.Reason
	r.Regexp(`^epoch 1 input 0: `+cycleCause+`\. `, reason, "the reason names the input and the configured limit")
	for index := range payloads {
		input, err := repo.GetInput(ctx, name, uint64(index))
		r.NoError(err)
		r.Equal(uint64(1), input.EpochIndex)
		r.Equal(model.InputCompletionStatus_None, input.Status, "a stopped advance gives no result")
		r.Nil(input.MachineHash)
	}

	stop := ExpectedLog{
		Pattern: regexp.MustCompile(`PRT protection stopped .*` + app + ` address=(?i:` + regexp.QuoteMeta(appAddress) +
			`) epoch_index=1 root_tournament=(?i:` + regexp.QuoteMeta(rootAddress.Hex()) + `) cause="` +
			regexp.QuoteMeta("application status FAILED: "+reason) + `" clock_source="[^"]*" clock_available=true ` +
			fmt.Sprintf(`join_close_block=%d observation_block=[0-9]+\b`, closeBlock)),
		Level: LevelError, Required: true,
		Reason: "while FAILED, the PRT service names the root without the commitment of the node and its join-close block",
	}
	s.SetExpectedLogs(t, append([]ExpectedLog{stop}, failureLogs...)...)
	r.NoError(pollUntil(failureCtx, time.Second, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{stop})
		return err == nil && counts[0] > 0, err
	}), "the PRT service reports the root of the failed epoch")
	// With no local result the node cannot join here even without the
	// status gate. TestAnvilPRTTimeoutSurvivesColdReplayRestart in
	// internal/prt covers the gate for a stored result.
	joins, err := rootCommitmentJoins(ctx, root)
	r.NoError(err)
	r.Empty(joins, "no root join while FAILED")
	// The log scan counts a line only for its first matching pattern.
	finished := ExpectedLog{Pattern: regexp.MustCompile(`Processing input finished .*` + app + ` epoch=1 index=0\b`), Level: LevelInfo}
	started := ExpectedLog{Pattern: regexp.MustCompile(`Processing input .*` + app + ` epoch=1 index=0\b`), Level: LevelInfo}
	_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{finished, started})
	r.NoError(err)
	r.Equal([]int{0, 1}, counts, "input 0 started one time and did not finish")
	before := publisherCursor(failureCtx, t, repo, name, rootAddress, seal.BlockNumber.Uint64())
	r.Equal(failed.ID, before.ApplicationID)
	r.Equal(uint64(1), before.EpochIndex)
	r.Equal(rootAddress, before.Address)
	previous := before.Snapshot.AsOfBlock

	// Steps 1 and 2 of the procedure, while latest + 1 < join_close_block.
	head, err := client.BlockNumber(ctx)
	r.NoError(err)
	r.Less(head+1, closeBlock)
	t.Logf("join window: %d blocks left at the clear (head %d, join_close_block %d)", closeBlock-head-1, head, closeBlock)
	_, err = runCLI(ctx, "app", "execution-parameters", "set", name, "advance_max_cycles",
		strconv.FormatUint(failedClearRaisedLimit, 10))
	r.NoError(err)
	// From the clear until the end of the hold, a transaction waits in the
	// mempool: the root keeps no commitment of the node.
	setAnvilAutomine(ctx, t, false)
	selector := publisherSelector(t, "joinTournament")
	joinGate := proxy.hold(func(request publisherRPCRequest) bool {
		return bytes.HasPrefix(signedTournamentCall(request, signer, rootAddress), selector)
	})
	defer joinGate.release()
	cleared := time.Now()
	_, err = runCLI(ctx, "app", "status", name, "enabled", "--yes")
	r.NoError(err)
	current, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, current.Status)
	r.True(current.Enabled)
	// Each PRT observation at this block or later reads the application after
	// the clear: the observer reads the head before the application rows.
	r.NoError(anvilMine(ctx, 1))
	marker, err := client.HeaderByNumber(ctx, nil)
	r.NoError(err)
	boundary := marker.Number.Uint64()
	// The gated join can now reach the mempool. The marker's explicit mine
	// cannot include it, even if execution finishes as soon as the clear commits.
	joinGate.release()
	r.Less(previous, boundary, "the marker must be newer than the projection before the clear")
	r.Less(boundary+1, closeBlock, "the next block must admit the held join")
	// A stop alert that continued after the clear would repeat in the hold.
	holdEnd := time.NewTimer(failedClearStopRepeat + 2*prtConfig.PrtPollingInterval)
	defer holdEnd.Stop()
	select {
	case <-holdEnd.C:
	case <-ctx.Done():
		r.NoError(ctx.Err())
	}
	observed, err := repo.GetTournament(ctx, name, rootAddress.Hex())
	r.NoError(err)
	r.NotNil(observed, "the observer must keep the projection of the sealed root")
	r.Equal(current.ID, observed.ApplicationID, "the projection belongs to the cleared application")
	r.Equal(uint64(1), observed.EpochIndex, "the projection belongs to the failed epoch")
	r.Equal(rootAddress, observed.Address, "the projection belongs to the sealed root")
	r.Equal(boundary, observed.Snapshot.AsOfBlock, "the observer must project the root through the held block")
	r.Greater(observed.Snapshot.AsOfBlock, previous, "the observer must advance the root after the clear")
	t.Logf("root %s projection advanced from block %d to held block %d after the clear", rootAddress, previous, boundary)
	stillHeld, err := client.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Equal(marker.Hash(), stillHeld.Hash(), "the chain must stay at the marker until the hold ends")
	joins, err = rootCommitmentJoins(ctx, root)
	r.NoError(err)
	r.Empty(joins, "the hold keeps the root without a commitment")
	requireNoStopAfterClear(t, name, rootAddress, cleared, boundary)
	setAnvilAutomine(ctx, t, true)
	r.NoError(anvilMine(ctx, 1))

	joinCtx, cancelJoin := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer cancelJoin()
	r.NoError(pollUntil(joinCtx, time.Second, func() (bool, error) {
		joins, err = rootCommitmentJoins(joinCtx, root)
		return len(joins) > 0, err
	}), "the node joins the root after the clear")
	r.Len(joins, 1, "only the node joins this root")
	join := joins[0]
	r.Equal(signer, join.Submitter, "the PRT signer of the node sends the join")
	r.Equal(rootAddress, join.Raw.Address)
	r.False(join.Raw.Removed)
	r.Greater(join.Raw.BlockNumber, boundary, "the join comes after the hold")
	r.Less(join.Raw.BlockNumber, closeBlock, "the join window ends before join_close_block")
	receipt, err := client.TransactionReceipt(ctx, join.Raw.TxHash)
	r.NoError(err)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	r.Equal(join.Raw.TxHash, receipt.TxHash)
	r.Equal(join.Raw.BlockNumber, receipt.BlockNumber.Uint64())
	r.Equal(join.Raw.BlockHash, receipt.BlockHash)
	canonical, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	r.NoError(err)
	r.Equal(canonical.Hash(), receipt.BlockHash, "the join event belongs to the canonical receipt")
	t.Logf("canonical join at block %d, after held block %d and before join_close_block %d",
		join.Raw.BlockNumber, boundary, closeBlock)
	standing, err := root.CommitmentStanding(&bind.CallOpts{Context: ctx}, join.Commitment)
	r.NoError(err)
	r.True(standing.Joined)
	r.Equal(signer, standing.Claimer)

	// The echo application writes each payload as a report.
	for index := range payloads {
		input, err := readInput(ctx, name, uint64(index))
		r.NoError(err)
		r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	}
	reports, err := readReports(ctx, name)
	r.NoError(err)
	r.Len(reports.Data, len(payloads)*echoReportsPerInput)
	for index, report := range reports.Data {
		r.Equal(uint64(index), report.InputIndex)
		r.Equal([]byte(payloads[index]), report.RawData)
	}
	// The machine CLI runs the chain inputs of epoch 1 from the template. Its
	// commitment and final state must be those of the only join of the root.
	assertPrtCommitmentCLI(ctx, t, client, name, 1, path, cliEpochOptions{})

	limit := `Application advance uses a local execution limit .*` + app + `.*advance_max_cycles=%d\b`
	_, counts, err = readNodeLogMatches(cleared, time.Now(), []ExpectedLog{finished, started,
		{Pattern: regexp.MustCompile(fmt.Sprintf(limit, failedClearRaisedLimit)), Level: LevelWarn},
		{Pattern: regexp.MustCompile(fmt.Sprintf(limit, failedClearCycleLimit)), Level: LevelWarn},
	})
	r.NoError(err)
	r.Equal(1, counts[0], "the failed input finishes after the clear")
	r.Positive(counts[1], "the failed input starts again after the clear")
	r.Positive(counts[2], "the new machine instance uses the raised limit")
	r.Zero(counts[3], "no instance uses the old limit after the clear")
	joins, err = rootCommitmentJoins(ctx, root)
	r.NoError(err)
	r.Len(joins, 1, "the recovered root has exactly one join at the end of the test")
	r.Equal(join.Raw.TxHash, joins[0].Raw.TxHash)
	requireNoStopAfterClear(t, name, rootAddress, cleared, boundary)
}

// requireNoStopAfterClear checks stop errors for the sealed root. The PRT
// observer reports the stop only from an observation before the marker block.
// The Advancer reports it only before the clear.
func requireNoStopAfterClear(t *testing.T, name string, root common.Address, cleared time.Time, boundary uint64) {
	t.Helper()
	rootFields := advanceAppField(name) + `.* epoch_index=1 root_tournament=(?i:` + regexp.QuoteMeta(root.Hex()) + `)\b`
	stops := rootLogLines(t, regexp.MustCompile(`PRT protection stopped .*`+rootFields), "observation_block")
	var observations []uint64
	var advancerStops int
	for _, line := range stops {
		if level, _ := parseLogLevel(line.text); level != LevelError {
			continue
		}
		if line.hasBlock {
			require.Less(t, line.block, boundary, "no PRT observation after the clear reports the stop: %s", line.text)
			observations = append(observations, line.block)
		} else {
			require.True(t, line.at.Before(cleared), "the Advancer reports the stop only at the failure: %s", line.text)
			advancerStops++
		}
	}
	require.NotEmpty(t, observations, "the PRT observer reported the stop while FAILED")
	t.Logf("root stop errors: PRT observations %v and %d from the Advancer, all before the clear marker",
		observations, advancerStops)
}

func rootCommitmentJoins(ctx context.Context, root *itournament.ITournament) ([]*itournament.ITournamentCommitmentJoined, error) {
	events, err := root.FilterCommitmentJoined(&bind.FilterOpts{Context: ctx}, nil, nil)
	if err != nil {
		return nil, err
	}
	defer events.Close()
	var joins []*itournament.ITournamentCommitmentJoined
	for events.Next() {
		joins = append(joins, events.Event)
	}
	return joins, events.Error()
}

type rootLogLine struct {
	at       time.Time
	block    uint64
	hasBlock bool
	text     string
}

// rootLogLines returns, in log order, each node log line that matches the
// pattern, with the value of the block field when the line has it.
func rootLogLines(t *testing.T, pattern *regexp.Regexp, blockField string) []rootLogLine {
	t.Helper()
	file, err := os.Open(os.Getenv("CARTESI_TEST_NODE_LOG_FILE")) //nolint:gosec // The node log of this test run.
	require.NoError(t, err)
	defer file.Close()
	field := regexp.MustCompile(` ` + blockField + `=([0-9]+)\b`)
	var lines []rootLogLine
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		text := stripANSI(scanner.Text())
		if !pattern.MatchString(text) {
			continue
		}
		line := rootLogLine{text: text}
		var ok bool
		line.at, ok = parseLogTimestamp(text)
		require.True(t, ok, "a log line without a timestamp: %s", text)
		if match := field.FindStringSubmatch(text); match != nil {
			line.block, err = strconv.ParseUint(match[1], 10, 64)
			require.NoError(t, err)
			line.hasBlock = true
		}
		lines = append(lines, line)
	}
	require.NoError(t, scanner.Err())
	return lines
}
