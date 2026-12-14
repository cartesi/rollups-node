// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/advancer"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/evmreader"
	"github.com/cartesi/rollups-node/internal/manager"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/internal/validator"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// Run the real reader and advancer while the validator has not been created.
// The schedule, rather than a polling interval, guarantees ET(P) precedes
// validation of the complete earlier epoch E.
type terminalPrefixFixture struct {
	t          *testing.T
	ctx        context.Context
	repo       repository.Repository
	client     *ethclient.Client
	cfg        *config.NodeConfig
	reader     *evmreader.Service
	advancer   *advancer.Service
	machines   *manager.MachineManager
	supervisor service.Supervisor
	closed     bool
}

func newTerminalPrefixFixture(ctx context.Context, t *testing.T) *terminalPrefixFixture {
	t.Helper()
	require.Nil(t, sharedNode, "the fixture must own execution before the validator starts")
	_, _, err := loadRecoveryFixtureConfig()
	require.NoError(t, err)
	cfg, err := config.LoadNodeConfig()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, cfg.DatabaseConnection.Raw())
	require.NoError(t, err)
	t.Cleanup(repo.Close)
	client := newIntegrationEthClient(ctx, t)
	t.Cleanup(client.Close)
	readerService, err := evmreader.Create(ctx, &evmreader.CreateInfo{
		Config: *cfg.ToEvmreaderConfig(), Repository: repo, EthClient: client,
	})
	require.NoError(t, err)
	f := &terminalPrefixFixture{t: t, ctx: ctx, repo: repo, client: client, cfg: cfg, reader: readerService.(*evmreader.Service)}
	logger := service.NewLogger("terminal-prefix-fixture", cfg.LogLevel, cfg.LogColor)
	boundaries := snapshot.NewWriter(repo, cfg.SnapshotsDir, logger)
	f.machines = manager.NewMachineManager(repo, logger, cfg.AdvancerInputBatchSize,
		manager.WithBoundaryLoader(snapshot.NewLoader(repo, cfg.SnapshotsDir, logger)),
		manager.WithAdvancerIdentityWriter(repo.StoreAdvancerMachineIdentity))
	f.supervisor, err = service.NewSupervisor(ctx, &service.SupervisorConfigs{
		BaseConfigs: service.BaseConfigs{Name: "terminal-prefix-fixture", Logger: logger},
		Factories: []service.FactoryFunction{func(ctx context.Context, sup service.Supervisor) (service.SupervisedService, error) {
			svc, createErr := advancer.Create(ctx, &advancer.CreateInfo{Config: *cfg.ToAdvancerConfig(), Logger: logger,
				Repository: repo, Machines: f.machines, Supervisor: sup, Snapshots: boundaries})
			if createErr == nil {
				f.advancer = svc.(*advancer.Service)
			}
			return svc, createErr
		}},
	})
	require.NoError(t, err)
	t.Cleanup(f.closeExecution)
	return f
}

func (f *terminalPrefixFixture) closeExecution() {
	if !f.closed {
		f.machines.Close()
		f.supervisor.Stop()
		f.closed = true
	}
}

func (f *terminalPrefixFixture) waitInput(name string, index uint64, status model.InputCompletionStatus) *model.Input {
	f.t.Helper()
	var input *model.Input
	err := pollUntil(f.ctx, time.Second, func() (bool, error) {
		if _, err := advanceFixtureFinality(f.ctx, f.client, f.cfg.BlockchainDefaultBlock); err != nil {
			return false, err
		}
		if _, err := f.reader.Tick(f.ctx); err != nil {
			return false, err
		}
		if _, err := f.advancer.Tick(f.ctx); err != nil {
			return false, err
		}
		var err error
		input, err = f.repo.GetInput(f.ctx, name, index)
		return input != nil && input.Status == status, err
	})
	require.NoError(f.t, err, "reader/advancer must reach input %d %s without a validator", index, status)
	return input
}

func (f *terminalPrefixFixture) snapshotEveryInput(name string) {
	f.t.Helper()
	app, err := f.repo.GetApplication(f.ctx, name)
	require.NoError(f.t, err)
	app.ExecutionParameters.SnapshotGapInputs = 1
	require.NoError(f.t, f.repo.UpdateExecutionParameters(f.ctx, &app.ExecutionParameters))
}

func (f *terminalPrefixFixture) validateEarlier(name string, earlier, terminal *model.Input) *model.Epoch {
	f.t.Helper()
	require.Greater(f.t, terminal.EpochIndex, earlier.EpochIndex, "the terminal input must belong to a later epoch")
	app, err := f.repo.GetApplication(f.ctx, name)
	require.NoError(f.t, err)
	require.Equal(f.t, model.ApplicationStatus_MachineHalted, app.Status)
	epoch, err := f.repo.GetEpoch(f.ctx, name, earlier.EpochIndex)
	require.NoError(f.t, err)
	require.Equal(f.t, model.EpochStatus_InputsProcessed, epoch.Status)
	require.True(f.t, epoch.HasCompleteStateProof())
	require.Nil(f.t, epoch.Commitment)
	// This single Tick is the original-gate negative control on the baseline:
	// its OK-only application filter leaves E stuck at INPUTS_PROCESSED.
	svc, err := validator.Create(f.ctx, &validator.CreateInfo{Config: *f.cfg.ToValidatorConfig(), Repository: f.repo})
	require.NoError(f.t, err)
	_, err = svc.(*validator.Service).Tick(f.ctx)
	require.NoError(f.t, err)
	epoch, err = f.repo.GetEpoch(f.ctx, name, earlier.EpochIndex)
	require.NoError(f.t, err)
	require.Equal(f.t, model.EpochStatus_ClaimComputed, epoch.Status, "NODE-3: ET(P) must not hide valid E from the validator")
	stopped, err := f.repo.GetEpoch(f.ctx, name, terminal.EpochIndex)
	require.NoError(f.t, err)
	require.Nil(f.t, stopped.AcceptedTransactionHash)
	require.True(f.t, stopped.MachineStopped)
	require.False(f.t, stopped.Settles())
	return epoch
}

func (f *terminalPrefixFixture) preserveSnapshotOnTeardown(name string, input *model.Input) {
	f.t.Helper()
	require.NotNil(f.t, input.SnapshotURI)
	_, err := os.Stat(filepath.Join(f.cfg.SnapshotsDir, filepath.FromSlash(*input.SnapshotURI)))
	require.NoError(f.t, err)
	app, err := f.repo.GetApplication(f.ctx, name)
	require.NoError(f.t, err)
	// UpdateMachines performs the real status-based teardown, independently of
	// pending earlier claims. It must retain the previously saved machine.
	_, err = f.advancer.Tick(f.ctx)
	require.NoError(f.t, err)
	require.False(f.t, f.machines.HasMachine(app.ID))
	stored, err := f.repo.GetInput(f.ctx, name, input.Index)
	require.NoError(f.t, err)
	require.Equal(f.t, input.SnapshotURI, stored.SnapshotURI)
	require.Equal(f.t, input.MachineHash, stored.MachineHash)
	_, err = os.Stat(filepath.Join(f.cfg.SnapshotsDir, filepath.FromSlash(*input.SnapshotURI)))
	require.NoError(f.t, err, "terminal teardown preserves the recovery snapshot")
}

func (f *terminalPrefixFixture) waitEpoch(name string, index uint64, ready func(*model.Epoch) bool) *model.Epoch {
	f.t.Helper()
	var epoch *model.Epoch
	err := pollUntil(f.ctx, time.Second, func() (bool, error) {
		if _, err := advanceFixtureFinality(f.ctx, f.client, f.cfg.BlockchainDefaultBlock); err != nil {
			return false, err
		}
		var err error
		epoch, err = f.repo.GetEpoch(f.ctx, name, index)
		return epoch != nil && ready(epoch), err
	})
	require.NoError(f.t, err, "wait for epoch %d protocol progress", index)
	return epoch
}

func terminalPrefixMining(ctx context.Context, t *testing.T) {
	t.Helper()
	require.NoError(t, anvilRPC(ctx, "evm_setIntervalMining", 0))
	require.NoError(t, anvilRPC(ctx, "evm_setAutomine", true))
	t.Cleanup(func() {
		restore, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, anvilRPC(restore, "evm_setAutomine", true))
		require.NoError(t, anvilRPC(restore, "evm_setIntervalMining", 1))
		if sharedNode == nil {
			startSharedNode(t)
		}
	})
}

func (f *terminalPrefixFixture) minePast(block uint64) {
	f.t.Helper()
	head, err := f.client.BlockNumber(f.ctx)
	require.NoError(f.t, err)
	if head <= block {
		gap := block - head
		require.Less(f.t, gap, uint64(maxBlocksToMine))
		require.NoError(f.t, anvilMine(f.ctx, int(gap+1))) //nolint:gosec // Bounded by maxBlocksToMine above.
	}
}

func (f *terminalPrefixFixture) acceptClaim(name string, index uint64) *model.Epoch {
	f.t.Helper()
	app, err := f.repo.GetApplication(f.ctx, name)
	require.NoError(f.t, err)
	require.Greater(f.t, app.ClaimStagingPeriod, uint64(0))
	if app.IsDaveConsensus() {
		consensus, bindErr := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, f.client)
		require.NoError(f.t, bindErr)
		stageBlock, waitErr := waitForPRTStageBlock(f.ctx, index, consensus)
		require.NoError(f.t, waitErr)
		f.minePast(stageBlock + app.ClaimStagingPeriod)
		accepted := f.waitEpoch(name, index, func(epoch *model.Epoch) bool { return epoch.Status == model.EpochStatus_ClaimAccepted })
		// Mining is paused in this fixture. Confirm the observed stage after
		// the acceptance wait advances the observation frontier.
		_, stageErr := waitForObservedPRTStage(f.ctx, name, index, stageBlock, consensus)
		require.NoError(f.t, stageErr)
		return accepted
	}
	staged := f.waitEpoch(name, index, func(epoch *model.Epoch) bool {
		return epoch.StagedAtBlock != nil || epoch.Status == model.EpochStatus_ClaimAccepted
	})
	if staged.Status == model.EpochStatus_ClaimAccepted {
		return staged
	}
	f.minePast(*staged.StagedAtBlock + app.ClaimStagingPeriod)
	return f.waitEpoch(name, index, func(epoch *model.Epoch) bool { return epoch.Status == model.EpochStatus_ClaimAccepted })
}

func terminalPrefixStopLog(application string) ExpectedLog {
	log := terminalExecutionExpectedLog
	log.Pattern = regexp.MustCompile(`condition=application_machine_stopped.*application=` +
		regexp.QuoteMeta(application) + `\b.*completion_status=MACHINE_HALTED\b`)
	log.Required = true
	log.ExactlyOnce = true
	return log
}

func (s *TerminalMachineStatesSuite) TestEarlierEpochCompletesAfterLaterMachineHalt() {
	terminalPrefixMining(s.ctx, s.T())
	stopSharedNode(s.T())
	f := newTerminalPrefixFixture(s.ctx, s.T())
	s.appName = uniqueAppName("terminal-prefix-authority")
	originalStop := terminalPrefixStopLog(s.appName)
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, originalStop)
	path := envOrDefault("CARTESI_TEST_HALT_DAPP_PATH", "applications/halt-loop-dapp")
	withdrawal, _ := withdrawalConfigForGuardian(s.T(), 1)
	address, err := deployApplication(s.ctx, s.appName, path, "--salt", uniqueSalt(),
		claimStagingPeriodFlag, "5", "--withdrawal-config", withdrawal)
	s.Require().NoError(err)
	f.snapshotEveryInput(s.appName)
	_, _, err = sendInput(s.ctx, s.appName, "valid earlier input")
	s.Require().NoError(err)
	earlier := f.waitInput(s.appName, 0, model.InputCompletionStatus_Accepted)
	epoch, err := f.repo.GetEpoch(s.ctx, s.appName, earlier.EpochIndex)
	s.Require().NoError(err)
	f.minePast(epoch.LastBlock)
	_, _, err = sendInput(s.ctx, s.appName, "later terminal input")
	s.Require().NoError(err)
	terminal := f.waitInput(s.appName, 1, model.InputCompletionStatus_MachineHalted)
	f.validateEarlier(s.appName, earlier, terminal)
	f.preserveSnapshotOnTeardown(s.appName, earlier)
	f.closeExecution()
	startSharedNode(s.T())
	accepted := f.acceptClaim(s.appName, earlier.EpochIndex)

	// The same canonical chain is replayed with ET committed before validation.
	// Compare only the promised accepted prefix, not status/receipt history.
	s.Require().NoError(guardianForeclose(s.ctx, s.appName, 1))
	err = pollUntil(s.ctx, time.Second, func() (bool, error) {
		if _, err := advanceFixtureFinality(s.ctx, f.client, f.cfg.BlockchainDefaultBlock); err != nil {
			return false, err
		}
		app, err := f.repo.GetApplication(s.ctx, s.appName)
		if err != nil || app == nil || !app.IsForeclosed() || !app.ForeclosureScanCaughtUp() {
			return false, err
		}
		through, err := f.repo.GetEventLastCheckBlock(s.ctx, app.ID, model.MonitoredEvent_ClaimFacts)
		return through >= app.ForecloseBlock, err
	})
	s.Require().NoError(err)
	s.Require().NoError(disableApplication(s.ctx, s.appName))
	s.Require().NoError(removeApplication(s.ctx, s.appName))
	stopSharedNode(s.T())
	s.appName = uniqueAppName("terminal-prefix-replay")
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, originalStop, terminalPrefixStopLog(s.appName))
	s.Require().NoError(registerApplication(s.ctx, s.appName, address, path))
	replay := newTerminalPrefixFixture(s.ctx, s.T())
	replay.snapshotEveryInput(s.appName)
	replayTerminal := replay.waitInput(s.appName, 1, model.InputCompletionStatus_MachineHalted)
	replayEarlier, err := replay.repo.GetInput(s.ctx, s.appName, 0)
	s.Require().NoError(err)
	replay.validateEarlier(s.appName, replayEarlier, replayTerminal)
	replay.preserveSnapshotOnTeardown(s.appName, replayEarlier)
	replay.closeExecution()
	startSharedNode(s.T())
	replayAccepted := replay.waitEpoch(s.appName, earlier.EpochIndex, func(epoch *model.Epoch) bool {
		return epoch.Status == model.EpochStatus_ClaimAccepted
	})
	compareReplayedEpoch(s.T(), s.Require(), accepted, replayAccepted, earlier.EpochIndex)
	compareReplayedInput(s.T(), s.Require(), earlier, replayEarlier, 0)
}

func (s *EchoQuorumSuite) TestEarlierEpochCompletesAfterLaterMachineHalt() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires a test-managed node")
	}
	terminalPrefixMining(s.ctx, s.T())
	stopSharedNode(s.T())
	f := newTerminalPrefixFixture(s.ctx, s.T())
	deployment := s.deployQuorumApp("terminal-prefix-quorum", envOrDefault("CARTESI_TEST_HALT_DAPP_PATH", "applications/halt-loop-dapp"))
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, terminalPrefixStopLog(s.appName))
	f.snapshotEveryInput(s.appName)
	_, _, err := sendInput(s.ctx, s.appName, "valid earlier input")
	s.Require().NoError(err)
	earlier := f.waitInput(s.appName, 0, model.InputCompletionStatus_Accepted)
	epoch, err := f.repo.GetEpoch(s.ctx, s.appName, earlier.EpochIndex)
	s.Require().NoError(err)
	f.minePast(epoch.LastBlock)
	_, _, err = sendInput(s.ctx, s.appName, "later terminal input")
	s.Require().NoError(err)
	terminal := f.waitInput(s.appName, 1, model.InputCompletionStatus_MachineHalted)
	computed := f.validateEarlier(s.appName, earlier, terminal)
	f.preserveSnapshotOnTeardown(s.appName, earlier)
	s.submitQuorumClaim(deployment, computed, quorumValidatorIndexA, computed)
	f.closeExecution()
	startSharedNode(s.T())
	f.acceptClaim(s.appName, earlier.EpochIndex)
	s.requireStoppedQuorumAcceptance(f, deployment, computed, terminal.EpochIndex)
}

func (s *EchoQuorumSuite) requireStoppedQuorumAcceptance(
	f *terminalPrefixFixture, deployment quorumAppDeployment, earlier *model.Epoch, stopEpoch uint64,
) {
	t, r := s.T(), s.Require()
	t.Helper()
	target, err := f.repo.GetEpoch(s.ctx, s.appName, stopEpoch)
	r.NoError(err)
	r.NotNil(target)
	f.minePast(target.LastBlock)
	target = f.waitEpoch(s.appName, stopEpoch, func(epoch *model.Epoch) bool {
		return epoch.Status == model.EpochStatus_ClaimComputed
	})
	r.True(target.MachineStopped)
	r.NotEqual(earlier.MachineHash, target.MachineHash)

	stopLog := terminalPrefixStopLog(s.appName)
	_, stops, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{stopLog})
	r.NoError(err)
	r.Equal([]int{1}, stops, "the first node reports the persisted stop once")
	// A new process can report the same persisted stop before it sees the acceptance.
	stopLog.ExactlyOnce = false
	s.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist, stopLog)

	// Give the observer both events in one read by completing the external
	// stage and accept while the node is stopped.
	stopSharedNode(t)
	first := s.submitQuorumClaim(deployment, target, quorumValidatorIndexA, earlier)
	stage := s.submitQuorumClaim(deployment, target, quorumValidatorIndexB, earlier)
	r.Less(first.BlockNumber.Uint64(), stage.BlockNumber.Uint64())
	f.minePast(stage.BlockNumber.Uint64() + quorumClaimStagingPeriod)
	actor := transactorForMnemonicIndex(s.ctx, t, s.client, quorumValidatorIndexA)
	tx, err := deployment.quorum.AcceptClaim(actor, deployment.appAddress, new(big.Int).SetUint64(target.LastBlock), *earlier.MachineHash)
	r.NoError(err, "accept the earlier valid proof for the stopped window")
	accepted := waitReceipt(s.ctx, t, s.client, tx)
	r.Equal(types.ReceiptStatusSuccessful, accepted.Status)
	var event *types.Log
	for _, raw := range accepted.Logs {
		claim, parseErr := deployment.quorum.ParseClaimAccepted(*raw)
		if parseErr == nil && raw.Address == deployment.consensusAddress && claim.AppContract == deployment.appAddress {
			r.Equal(target.LastBlock, claim.LastProcessedBlockNumber.Uint64())
			r.EqualValues(*earlier.MachineHash, claim.MachineMerkleRoot)
			event = raw
		}
	}
	r.NotNil(event, "the receipt must accept the stale proof for the target window")
	observed, err := advanceFixtureFinality(s.ctx, s.client, f.cfg.BlockchainDefaultBlock)
	r.NoError(err)
	r.GreaterOrEqual(observed, accepted.BlockNumber.Uint64())

	name := regexp.QuoteMeta(s.appName)
	acceptanceLog := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bsource=independent_claim_observer application=%s .*`+
			`\bcovered_block=%d .*\bphase=accepted .*\bmachine_stopped=true .*\bacceptance_block=%d .*`+
			`\bacceptance_tx=%s .*\bstop_kind=MACHINE_HALTED stop_input_index=1(?: |$)`,
			name, target.LastBlock, accepted.BlockNumber.Uint64(), accepted.TxHash.Hex())),
		Level: LevelError, Required: true, Reason: "the acceptance diagnostic gives the stop input index as a number",
	}
	expected := make([]ExpectedLog, 0, len(s.expectedLogs)+4)
	expected = append(expected, s.expectedLogs...)
	expected = append(expected, acceptanceLog, ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bcondition=epoch_claim_lost phase=accepted application=%s .*`+
			`\bepoch_index=%d .*\baccepted_at_block=%d accept_transaction=%s\b`,
			name, target.Index, accepted.BlockNumber.Uint64(), accepted.TxHash.Hex())),
		Level: LevelError, Reason: "the stopped window took a different result on chain",
	})
	for _, vote := range []struct {
		account uint32
		receipt *types.Receipt
	}{{quorumValidatorIndexA, first}, {quorumValidatorIndexB, stage}} {
		validator := mnemonicAddress(t, vote.account)
		expected = append(expected, ExpectedLog{
			Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bcondition=quorum_different_claim_voted application=%s .*`+
				`\bvalidator=%s epoch_index=%d covered_block=%d vote_block=%d vote_tx=%s\b`,
				name, validator.Hex(), target.Index, target.LastBlock, vote.receipt.BlockNumber.Uint64(), vote.receipt.TxHash.Hex())),
			Level: LevelError, Reason: "a peer voted in favor of the earlier proof for the stopped window",
		})
	}
	s.SetExpectedLogs(t, expected...)
	startSharedNode(t)
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	r.NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{acceptanceLog})
		return err == nil && matches[0] != 0, err
	}), "wait for Claimer to identify the accepted result and stop input")
	r.NoError(waitForApplicationStatus(ctx, t, s.appName, "DIVERGED"))
	_, stops, err = readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{stopLog})
	r.NoError(err)
	r.LessOrEqual(stops[0], 2, "each process reports the persisted stop at most once")
}

func (s *EchoPrtSuite) TestEarlierEpochCompletesAfterLaterMachineHalt() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires a test-managed node")
	}
	terminalPrefixMining(s.ctx, s.T())
	s.appName = uniqueAppName("terminal-prefix-prt")
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, terminalPrefixStopLog(s.appName))
	_, err := deployApplication(s.ctx, s.appName, envOrDefault("CARTESI_TEST_HALT_DAPP_PATH", "applications/halt-loop-dapp"),
		"--salt", uniqueSalt(), prtFlag, claimStagingPeriodFlag, "5")
	s.Require().NoError(err)
	_, _, err = loadRecoveryFixtureConfig()
	s.Require().NoError(err)
	cfg, err := config.LoadNodeConfig()
	s.Require().NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, cfg.DatabaseConnection.Raw())
	s.Require().NoError(err)
	defer repo.Close()
	root0 := s.waitForRecoveryFixtureCommitment(repo, cfg.BlockchainDefaultBlock, 0)
	_, _, err = sendInput(s.ctx, s.appName, "valid epoch one input")
	s.Require().NoError(err)
	var earlier *model.Input
	err = pollUntil(s.ctx, time.Second, func() (bool, error) {
		if _, err := advanceFixtureFinality(s.ctx, s.ethClient, cfg.BlockchainDefaultBlock); err != nil {
			return false, err
		}
		var err error
		earlier, err = repo.GetInput(s.ctx, s.appName, 0)
		return earlier != nil && earlier.Status == model.InputCompletionStatus_Accepted, err
	})
	s.Require().NoError(err)
	stopSharedNode(s.T())
	app, err := repo.GetApplication(s.ctx, s.appName)
	s.Require().NoError(err)
	epoch0, err := repo.GetEpoch(s.ctx, s.appName, 0)
	s.Require().NoError(err)
	local, err := repo.GetCommitment(s.ctx, s.appName, 0, root0.Address.Hex(), epoch0.Commitment.Hex())
	s.Require().NoError(err)
	s.Require().NotNil(local)
	_, err = mineForTournamentTimeout(s.ctx, s.ethClient, root0.Address)
	s.Require().NoError(err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	s.Require().NoError(err)
	s.acceptPrtEpochAsExternalSigner(consensus, app.IConsensusAddress, epoch0, local.SubmitterAddress)
	_, _, err = sendInput(s.ctx, s.appName, "later epoch two terminal input")
	s.Require().NoError(err)
	f := newTerminalPrefixFixture(s.ctx, s.T())
	terminal := f.waitInput(s.appName, 1, model.InputCompletionStatus_MachineHalted)
	for i := range uint64(2) {
		index, _, err := sendInput(s.ctx, s.appName, "input after terminal state")
		s.Require().NoError(err)
		s.Require().Equal(i+2, index)
		skipped := f.waitInput(s.appName, index, model.InputCompletionStatus_NotExecuted)
		s.Require().Equal(terminal.EpochIndex, skipped.EpochIndex)
		s.Require().Equal(terminal.MachineHash, skipped.MachineHash)
	}
	computed := f.validateEarlier(s.appName, earlier, terminal)
	s.Require().Equal(uint64(1), computed.Index, "exercise a nonempty earlier PRT epoch")
	f.closeExecution()
	proxy := s.publisherProxy()
	startPublisherNode(s.T(), proxy, "20", "1")
	root1 := s.waitForRecoveryFixtureCommitment(repo, cfg.BlockchainDefaultBlock, 1)
	// Joining is positively observed before any timeout mining for E=1.
	_, err = mineForTournamentTimeout(s.ctx, s.ethClient, root1.Address)
	s.Require().NoError(err)
	f.acceptClaim(s.appName, 1)
	root := s.waitForRecoveryFixtureCommitment(repo, cfg.BlockchainDefaultBlock, terminal.EpochIndex)
	stopped, err := repo.GetEpoch(s.ctx, s.appName, terminal.EpochIndex)
	s.Require().NoError(err)
	s.Require().NotNil(stopped.Commitment)
	s.Require().Equal(root.Address, *stopped.TournamentAddress)
	s.Require().True(stopped.MachineStopped)
	s.Require().False(stopped.Settles())
	s.Require().Nil(stopped.AcceptedTransactionHash)
	s.Require().Equal(uint64(3), stopped.InputIndexUpperBound-stopped.InputIndexLowerBound)
	address, closeBlock := prtProtectionEnd(s.ctx, s.T(), s.ethClient, app.IConsensusAddress, terminal.EpochIndex)
	s.Require().Equal(root.Address, address)
	s.Require().Equal(closeBlock, root.StartInstant+root.Allowance)
	s.requireRecoveredStopRootRetired(proxy, repo, app, stopped, closeBlock, cfg.BlockchainDefaultBlock)
}

// Process a malformed accepted yield in the open epoch before validating the
// complete healthy prefix. The malformed epoch can join when it is sealed.
func (s *EchoPrtSuite) TestEarlierEpochCompletesAfterInvalidOutputsRoot() {
	if !isNodeSelfManaged() {
		s.T().Skip("requires a test-managed node")
	}
	s.appName = uniqueAppName("ior-prefix-prt")
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, iorDetectionExpectedLog(s.appName))
	terminalPrefixMining(s.ctx, s.T())
	stopSharedNode(s.T())
	f := newTerminalPrefixFixture(s.ctx, s.T())
	path := envOrDefault("CARTESI_TEST_INVALID_OUTPUTS_ROOT_LENGTH_DAPP_PATH", "applications/invalid-outputs-root-length-dapp")
	_, err := deployApplication(s.ctx, s.appName, path, "--salt", uniqueSalt(), prtFlag, claimStagingPeriodFlag, "5")
	s.Require().NoError(err)
	_, _, err = sendInput(s.ctx, s.appName, "malformed root in later epoch")
	s.Require().NoError(err)
	later := f.waitInput(s.appName, 0, model.InputCompletionStatus_Accepted)
	s.Require().Equal(uint64(1), later.EpochIndex)
	_, _, err = sendInput(s.ctx, s.appName, "next input in the same open epoch")
	s.Require().NoError(err)
	next := f.waitInput(s.appName, 1, model.InputCompletionStatus_Accepted)
	s.Require().Equal(later.EpochIndex, next.EpochIndex)
	state, err := f.repo.GetEpochCompletionState(s.ctx, s.appName, 0)
	s.Require().NoError(err)
	s.Require().Equal(model.ApplicationStatus_OK, state.Application.Status)
	s.Require().Nil(state.Problem)
	s.Require().Equal(model.EpochStatus_InputsProcessed, state.Epoch.Status)
	s.Require().True(state.Epoch.HasCompleteStateProof())
	s.Require().Nil(state.Epoch.Commitment)

	svc, err := validator.Create(s.ctx, &validator.CreateInfo{Config: *f.cfg.ToValidatorConfig(), Repository: f.repo})
	s.Require().NoError(err)
	_, err = svc.(*validator.Service).Tick(s.ctx)
	s.Require().NoError(err)
	earlier, err := f.repo.GetEpoch(s.ctx, s.appName, 0)
	s.Require().NoError(err)
	s.Require().Equal(model.EpochStatus_ClaimComputed, earlier.Status)
	s.Require().True(earlier.HasMatchingOutputsRoot())

	f.closeExecution()
	startSharedNode(s.T())
	root := s.waitForRecoveryFixtureCommitment(f.repo, f.cfg.BlockchainDefaultBlock, 0)
	_, err = mineForTournamentTimeout(s.ctx, s.ethClient, root.Address)
	s.Require().NoError(err)
	accepted := f.acceptClaim(s.appName, 0)
	s.Require().True(accepted.HasMatchingOutputsRoot())
	s.Require().NotNil(accepted.AcceptedTransactionHash)

	s.waitForRecoveryFixtureCommitment(f.repo, f.cfg.BlockchainDefaultBlock, later.EpochIndex)
	state, err = f.repo.GetEpochCompletionState(s.ctx, s.appName, later.EpochIndex)
	s.Require().NoError(err)
	s.Require().Equal(model.ApplicationStatus_OK, state.Application.Status)
	s.Require().Nil(state.Application.Reason)
	s.Require().Equal(uint64(2), state.Application.ProcessedInputs)
	s.Require().Nil(state.Problem)
	// The PRT observer stored the node's commitment, so the observation policy
	// shows the join. The status changes to CLAIM_SUBMITTED in a later PRT
	// pass; until that pass runs, it is CLAIM_COMPUTED.
	s.Require().Contains([]model.EpochStatus{model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted},
		state.Epoch.Status)
	s.Require().Equal(next.MachineHash, state.Epoch.MachineHash)
	s.Require().Equal("length", state.Epoch.InvalidOutputsRootCause())
	s.Require().Equal(state.Epoch.CalculatedOutputsRoot, state.Epoch.TxBufferDataBlock)
	s.Require().NotNil(state.Epoch.Commitment)
	s.Require().Nil(state.Epoch.AcceptedTransactionHash)
}
