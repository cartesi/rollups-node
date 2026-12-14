// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

const (
	advanceDeadlineParameter = "advance_max_deadline"
	advanceLimitCondition    = "advance_execution_limit_configured"
	advanceTimeLimitCause    = "advance time limit exceeded"
	advanceLimitOperator     = "Keep the application enabled."
	advanceLimitRecovery     = "set a smaller positive advance_max_deadline, stop the Advancer and then start it."
	advanceLimitGuardian     = "Ask the guardian to foreclose before a false result is accepted."
	advanceLimitProtection   = "While the application is FAILED, this version of the node sends no new root join, stage or accept" +
		" for any epoch. Moves, child-tournament joins with their bonds, cleanup calls and bond recovery continue for a commitment" +
		" that the node computed and checked, whoever joined it." +
		" Cleanup calls can also serve roots without that commitment."
)

func (s *EchoPrtSuite) TestAdvanceHasNoDeadlineByDefault() {
	r := s.Require()
	s.appName = uniqueAppName("prt-unlimited-advance")
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	_, err := deployApplication(s.ctx, s.appName, path, prtFlag, "--salt", uniqueSalt())
	r.NoError(err, "deploy without an execution parameters file")

	maximum, err := runCLI(s.ctx, "app", "execution-parameters", "get", s.appName, advanceDeadlineParameter)
	r.NoError(err)
	r.Equal("0s", strings.TrimSpace(maximum), "read the advance limit from the saved configuration")

	const payload = "echo with the default advance limit"
	inputIndex, _, err := sendInput(s.ctx, s.appName, payload)
	r.NoError(err)
	processCtx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	input, err := waitForInputProcessed(processCtx, s.T(), s.appName, inputIndex)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	reports, err := readReports(s.ctx, s.appName)
	r.NoError(err)
	r.Len(reports.Data, echoReportsPerInput)
	r.Equal(inputIndex, reports.Data[0].InputIndex)
	r.Equal([]byte(payload), reports.Data[0].RawData)

	_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{
		{Pattern: regexp.MustCompile(advanceAppField(s.appName) + ` .*condition=` + advanceLimitCondition), Level: LevelWarn},
	})
	r.NoError(err, "read the node log to check the default")
	r.Zero(counts[0], "the default has no local limit to warn about")
}

func (s *EchoPrtSuite) TestAdvanceDeadlineFailsWithProtectionClock() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires a test-managed node to start the advance after the epoch is sealed")
	}

	r := s.Require()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	terminalPrefixMining(s.ctx, s.T())
	readerConfig, _, err := loadRecoveryFixtureConfig()
	r.NoError(err)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()

	const guardianIndex = 1
	const expiry = 500 * time.Millisecond
	const cycleLimit = uint64(1 << 35)
	withdrawal, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)
	path := envOrDefault("CARTESI_TEST_ADVANCE_LOOP_DAPP_PATH", "applications/advance-loop-dapp")
	s.appName = uniqueAppName("prt-advance-limit")
	appAddress, consensusAddress, err := deployApplicationWithConsensus(s.ctx, s.appName, path,
		prtFlag, "--salt", uniqueSalt(), claimStagingPeriodFlag, "5", "--withdrawal-config", withdrawal)
	r.NoError(err, "deploy a template that loops after the first input")
	root0 := s.waitForRecoveryFixtureCommitment(repo, readerConfig.BlockchainDefaultBlock, 0)
	epoch0, err := readEpoch(s.ctx, s.appName, 0)
	r.NoError(err)
	commitments, err := readCommitments(s.ctx, s.appName)
	r.NoError(err)
	initialJoin := findCommitmentForEpoch(commitments.Data, 0)
	r.NotNil(initialJoin)

	// The test driver submits the input and seals its epoch while the node is
	// stopped. This makes the clock an on-chain fact before the advance starts.
	stopSharedNode(s.T())
	inputIndex, _, err := sendInput(s.ctx, appAddress, "run the looping instruction")
	r.NoError(err)
	_, err = mineForTournamentTimeout(s.ctx, s.ethClient, root0.Address)
	r.NoError(err)
	consensusAddr := common.HexToAddress(consensusAddress)
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddr, s.ethClient)
	r.NoError(err)
	s.acceptPrtEpochAsExternalSigner(consensus, consensusAddr, epoch0, initialJoin.SubmitterAddress)

	const affectedEpoch = uint64(1)
	root, closeBlock := prtProtectionEnd(s.ctx, s.T(), s.ethClient, consensusAddr, affectedEpoch)
	_, err = runCLI(s.ctx, "app", "execution-parameters", "set", s.appName, advanceDeadlineParameter, expiry.String())
	r.NoError(err)
	// The shorter cycle span makes the WARN expose both numbers. This many
	// cycles takes much longer than the 500 ms cumulative time limit.
	_, err = runCLI(s.ctx, "app", "execution-parameters", "set", s.appName, "advance_max_cycles", strconv.FormatUint(cycleLimit, 10))
	r.NoError(err)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, readerConfig.BlockchainDefaultBlock)
	r.NoError(err)

	expected := append([]ExpectedLog{
		advanceDeadlineWarn(s.appName, expiry, cycleLimit),
		{
			Pattern: regexp.MustCompile(`PRT protection stopped.*` + advanceAppField(s.appName) +
				fmt.Sprintf(`.*epoch_index=%d\b.*root_tournament=%s\b`, affectedEpoch, strings.ToLower(root.Hex())) +
				`.*` + advanceDeadlineCause(expiry) + `.*` + regexp.QuoteMeta(advanceLimitOperator) +
				`.*` + regexp.QuoteMeta(advanceLimitGuardian) +
				fmt.Sprintf(`.*clock_available=true join_close_block=%d\b`, closeBlock)),
			Level: LevelError, Required: true,
			Reason: "the guardian sees the exact exclusive join deadline from the sealed root with the cause and actions",
		},
	}, advanceDeadlineFailureLogs(s.appName, expiry)...)
	s.SetExpectedLogs(s.T(), append(expected, anvilBlockOutOfRangeAllowlist)...)
	startSharedNode(s.T())

	failureCtx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	r.NoError(waitForApplicationStatus(failureCtx, s.T(), s.appName, model.ApplicationStatus_Failed.String()))
	status, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err)
	r.Contains(status, advanceTimeLimitCause, "persist the specific cause")
	r.Contains(status, advanceDeadlineParameter+"="+expiry.String(), "persist the configured limit")
	input, err := readInput(s.ctx, s.appName, inputIndex)
	r.NoError(err)
	r.Equal(affectedEpoch, input.EpochIndex)
	r.Equal(model.InputCompletionStatus_None, input.Status)
	r.Nil(input.MachineHash, "do not persist a protocol result for the incomplete advance")
	r.Nil(input.TxBufferDataBlock)

	r.NoError(pollUntil(failureCtx, time.Second, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), expected)
		if err != nil {
			return false, err
		}
		// Read the log file itself, so a missing file cannot satisfy this test.
		return counts[0] == 1 && counts[1] > 0 && counts[2] > 0, nil
	}), "find the effective-limit WARN, the advance error and the exact protection clock")
}

func (s *EchoPrtSuite) TestAdvanceDeadlineFailsBeforeEpochSeals() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires a test-managed node to apply the new deadline before advancing")
	}

	r := s.Require()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	terminalPrefixMining(s.ctx, s.T())
	readerConfig, prtConfig, err := loadRecoveryFixtureConfig()
	r.NoError(err)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()

	const guardianIndex = 1
	const expiry = 500 * time.Millisecond
	const affectedEpoch = uint64(1)
	withdrawal, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)
	path := envOrDefault("CARTESI_TEST_ADVANCE_LOOP_DAPP_PATH", "applications/advance-loop-dapp")
	s.appName = uniqueAppName("prt-advance-before-seal")
	appAddress, consensusAddress, err := deployApplicationWithConsensus(s.ctx, s.appName, path,
		prtFlag, "--salt", uniqueSalt(), claimStagingPeriodFlag, "5", "--withdrawal-config", withdrawal)
	r.NoError(err)
	root0 := s.waitForRecoveryFixtureCommitment(repo, readerConfig.BlockchainDefaultBlock, 0)
	epoch0, err := repo.GetEpoch(s.ctx, s.appName, 0)
	r.NoError(err)
	r.True(epoch0.HasMatchingOutputsRoot(), "the earlier epoch must have a verified outputs root")
	local, err := repo.GetCommitment(s.ctx, s.appName, 0, root0.Address.Hex(), epoch0.Commitment.Hex())
	r.NoError(err)
	r.NotNil(local)

	// Apply only the time limit. Keep the application enabled so the running
	// PRT service can observe the root that seals after the failure.
	stopSharedNode(s.T())
	_, err = runCLI(s.ctx, "app", "execution-parameters", "set", s.appName, advanceDeadlineParameter, expiry.String())
	r.NoError(err)
	warning := advanceDeadlineWarn(s.appName, expiry, 0)
	failureLogs := advanceDeadlineFailureLogs(s.appName, expiry)
	// The observer can see epoch zero stage and end while the signer mines
	// the acceptance. A pass can also miss the short staging window.
	prtFields := `.*` + advanceAppField(s.appName) + `.*epoch_index=0\b`
	stageLogs := []ExpectedLog{
		{
			Pattern: regexp.MustCompile(`service=prt condition=prt_failed_result_staged` + prtFields + `.*local_result=equal\b`),
			Level:   LevelWarn,
			Reason:  "the earlier epoch has a verified local result equal to the staged result",
		},
		{
			Pattern: regexp.MustCompile(`service=prt condition=prt_failed_stage_finished` + prtFields + `.*outcome=accepted\b`),
			Level:   LevelWarn,
			Reason:  "acceptance ends the earlier epoch's WARN if the node observed its stage",
		},
		anvilBlockOutOfRangeAllowlist,
	}
	s.SetExpectedLogs(s.T(), append(append([]ExpectedLog{warning}, failureLogs...), stageLogs...)...)
	startSharedNode(s.T())

	inputIndex, _, err := sendInput(s.ctx, appAddress, "run the looping instruction in the open epoch")
	r.NoError(err)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, readerConfig.BlockchainDefaultBlock)
	r.NoError(err)
	failureCtx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	r.NoError(waitForApplicationStatus(failureCtx, s.T(), s.appName, model.ApplicationStatus_Failed.String()))

	failed, err := repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.NotNil(failed)
	r.True(failed.Enabled)
	r.Equal(model.ApplicationStatus_Failed, failed.Status)
	r.Zero(failed.ExecutionParameters.AdvanceMaxCycles)
	r.NotNil(failed.Reason)
	reason := *failed.Reason
	r.Contains(reason, advanceTimeLimitCause)
	r.Contains(reason, advanceDeadlineParameter+"="+expiry.String())
	r.Contains(reason, advanceLimitOperator)
	r.NotContains(reason, advanceLimitRecovery)
	r.Contains(reason, advanceLimitGuardian)

	input, err := repo.GetInput(s.ctx, s.appName, inputIndex)
	r.NoError(err)
	r.NotNil(input)
	r.Equal(affectedEpoch, input.EpochIndex)
	r.Equal(model.InputCompletionStatus_None, input.Status)
	r.Nil(input.MachineHash, "the stopped advance must not produce settlement data")
	open, err := repo.GetEpoch(s.ctx, s.appName, affectedEpoch)
	r.NoError(err)
	r.NotNil(open)
	r.Equal(model.EpochStatus_Open, open.Status)
	r.Nil(open.TournamentAddress)

	consensusAddr := common.HexToAddress(consensusAddress)
	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddr, s.ethClient)
	r.NoError(err)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Zero(sealed.EpochNumber.Sign(), "the contract must still have epoch zero sealed when the application fails")
	r.Equal(root0.Address, sealed.Tournament)
	_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{
		{Pattern: regexp.MustCompile(`PRT protection stopped.*` + advanceAppField(s.appName) +
			fmt.Sprintf(`.*epoch_index=%d\b`, affectedEpoch)), Level: LevelError},
	})
	r.NoError(err)
	r.Zero(counts[0], "there is no stop alert for an open epoch without a root")

	// Another signer accepts epoch zero while the observer is running. Read
	// the newly sealed root and its clock from the chain, not the node.
	_, err = mineForTournamentTimeout(s.ctx, s.ethClient, root0.Address)
	r.NoError(err)
	seal := s.acceptPrtEpochAsExternalSigner(consensus, consensusAddr, epoch0, local.SubmitterAddress)
	root, closeBlock := prtProtectionEnd(s.ctx, s.T(), s.ethClient, consensusAddr, affectedEpoch)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, readerConfig.BlockchainDefaultBlock)
	r.NoError(err)
	stop := prtProtectionStopLog(s.appName, failed.IApplicationAddress,
		affectedEpoch, root, closeBlock, reason, prtPinnedClockSource)
	expected := append([]ExpectedLog{warning, stop}, failureLogs...)
	s.SetExpectedLogs(s.T(), append(expected, stageLogs...)...)

	alertCtx, cancelAlert := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancelAlert()
	r.NoError(pollUntil(alertCtx, time.Second, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), expected)
		if err != nil {
			return false, err
		}
		return counts[0] == 1 && counts[1] > 0, nil
	}), "warn about the time limit alone and report the saved failure with the new root's exact join-close block")

	backlogFrom := time.Now()
	r.NoError(guardianForeclose(s.ctx, s.appName, guardianIndex))
	r.NoError(waitForApplicationForeclosed(s.ctx, s.T(), s.appName))
	foreclosed, err := repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.True(foreclosed.IsForeclosed())
	r.True(foreclosed.Enabled)
	r.Equal(model.ApplicationStatus_Failed, foreclosed.Status)

	opts := &bind.CallOpts{Context: s.ctx, BlockHash: seal.BlockHash}
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	profile, err := tournamentFactory.TournamentParameters(opts, 0)
	r.NoError(err)
	startBlock := seal.BlockNumber.Uint64()
	r.Less(startBlock, closeBlock)
	r.Less(profile.ResponseBudget, closeBlock-startBlock)
	overdueBlock := startBlock + profile.ResponseBudget + 1
	r.Less(overdueBlock, closeBlock, "the join window must stay open beyond the response budget")
	s.requireNoFailedStopAfterForeclosure(
		root, readerConfig.BlockchainDefaultBlock, max(overdueBlock, foreclosed.ForecloseBlock), closeBlock,
		backlogFrom, prtConfig.PrtPollingInterval)
}

func (s *EchoPrtSuite) requireNoFailedStopAfterForeclosure(
	root common.Address, policy model.DefaultBlock, backlogBlock, closeBlock uint64, backlogFrom time.Time, prtPoll time.Duration,
) {
	s.T().Helper()
	r := s.Require()
	rootFields := advanceAppField(s.appName) + `.*root_tournament=` + strings.ToLower(root.Hex()) + `\b`
	backlog := regexp.MustCompile(` WRN PRT sealed epoch is not locally ready for a root join.*` + rootFields)
	backlogError := regexp.MustCompile(` (backlog|clock|profile|latest_block)_error=`)
	closeField := fmt.Sprintf(" join_close_block=%d ", closeBlock)
	stop := ExpectedLog{
		Pattern: regexp.MustCompile(`PRT protection stopped.*` + rootFields + `.*application status FAILED`),
		Level:   LevelError,
	}
	// Let the observer read the durable foreclosure before counting repeats.
	timer := time.NewTimer(prtPoll)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-s.ctx.Done():
		r.NoError(s.ctx.Err())
	}
	const repeatInterval = 30 * time.Second
	stopFrom := time.Now()
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, policy, backlogBlock))
	latest, err := s.ethClient.BlockNumber(s.ctx)
	r.NoError(err)
	r.Less(latest, closeBlock, "the overdue warning must be observed while the join window is open")

	window := repeatInterval + 2*prtPoll
	until := time.Now().Add(window)
	ctx, cancel := context.WithTimeout(s.ctx, window+3*prtPoll+time.Second)
	defer cancel()
	r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
		now := time.Now()
		_, counts, err := readNodeLogMatches(stopFrom, now, []ExpectedLog{stop})
		if err != nil {
			return false, err
		}
		if counts[0] > 0 {
			return false, fmt.Errorf("repeated the FAILED protection stop after observing foreclosure")
		}
		// The two notices have separate timers. Seeing the backlog alone
		// does not prove that a repeated stop would have been due.
		if now.Before(until) {
			return false, nil
		}
		lines := rootLogLines(s.T(), backlog, "configured_head")
		return slices.ContainsFunc(lines, func(line rootLogLine) bool {
			return !line.at.Before(backlogFrom) && line.hasBlock && line.block >= backlogBlock && line.block < closeBlock &&
				strings.Contains(line.text, " clock_available=true ") && strings.Contains(line.text, closeField) &&
				strings.Contains(line.text, " join_window_closed=false ") &&
				strings.Contains(line.text, " pending_execution_inputs=1 ") && !backlogError.MatchString(line.text)
		}), nil
	}), "the foreclosed application still reports its backlog, with no FAILED protection stop")
	s.T().Logf("%s covered overdue block %d before join close %d: backlog WARN observed, no repeated FAILED ERROR",
		policy, backlogBlock, closeBlock)
}

func advanceAppField(name string) string {
	return `application=` + regexp.QuoteMeta(name) + `\b`
}

func advanceDeadlineWarn(name string, expiry time.Duration, cycleLimit uint64) ExpectedLog {
	pattern := `Application advance uses a local execution limit.*` + advanceAppField(name) +
		`.*condition=` + advanceLimitCondition +
		`.*effect="An input that exceeds the local limit leaves the application in FAILED"` +
		`.*operator_action="[^"]*` + regexp.QuoteMeta(advanceLimitOperator) + `[^"]*` +
		regexp.QuoteMeta(advanceLimitRecovery) + `[^"]*"` +
		`.*advance_max_deadline=` + regexp.QuoteMeta(expiry.String()) + `\b`
	if cycleLimit > 0 {
		pattern += fmt.Sprintf(`.*advance_max_cycles=%d\b.*protocol_max_cycles=%d\b`, cycleLimit, model.MaxExecutionCycleSpan)
	}
	pattern += `.*protection_effect="` + regexp.QuoteMeta(advanceLimitProtection) + `"`
	return ExpectedLog{
		Pattern: regexp.MustCompile(pattern), Level: LevelWarn, ExactlyOnce: true,
		Reason: "the node warns when it applies the local limit and describes the effect on PRT",
	}
}

func advanceDeadlineCause(expiry time.Duration) string {
	return regexp.QuoteMeta(advanceTimeLimitCause) + `.*` + advanceDeadlineParameter + `=` + regexp.QuoteMeta(expiry.String())
}

func advanceDeadlineFailureLogs(name string, expiry time.Duration) []ExpectedLog {
	app := advanceAppField(name)
	timeout := advanceDeadlineCause(expiry)
	return []ExpectedLog{
		{
			Pattern: regexp.MustCompile(`Error executing advance.*` + app + `.*` + timeout),
			Level:   LevelError, Required: true,
			Reason: "the total advance deadline aborts the looping input",
		},
		{
			Pattern: regexp.MustCompile(`PRT protection stopped.*` + app + `.*` + timeout),
			Level:   LevelError,
			Reason:  "the same failure may be reported for another epoch or before its clock is known",
		},
		{
			Pattern: regexp.MustCompile(`\bTick service=advancer\b.*` + regexp.QuoteMeta(advanceTimeLimitCause)),
			Level:   LevelError,
			Reason:  "the tick reports the same failure returned by the advance",
		},
	}
}
