// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	sentryWindowBlocks   = 1_000
	sentryManagerAccount = 9
	sentryOtherAccount   = 7
	sentryUnusedAccount  = 8
)

func sentryEchoPath() string {
	return envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
}

func sentryCaseProxy(t *testing.T) *sentryRPCProxy {
	t.Helper()
	p := newSentryRPCProxy(t)
	t.Cleanup(func() {
		startSentryTestNode(t, "", false)
	})
	policy, err := config.GetBlockchainDefaultBlock()
	require.NoError(t, err)
	if policy == model.DefaultBlock_Finalized {
		setAnvilIntervalMining(t.Context(), t, 1)
	} else {
		setAnvilIntervalMining(t.Context(), t, 0)
		setAnvilAutomine(t.Context(), t, true)
	}
	startSentryTestNode(t, p.URL, false)
	return p
}

func waitSentryCaseLog(
	ctx context.Context, t *testing.T, start time.Time, app sentryTestApp, level LogLevel, condition, fields string,
) {
	t.Helper()
	want := ExpectedLog{
		Pattern: regexp.MustCompile("(?i)application=" + regexp.QuoteMeta(app.name) + "\\b.*condition=" +
			regexp.QuoteMeta(condition) + fields),
		Level: level, Required: true, Reason: "the sender inspected this application",
	}
	waitSentryNonceLog(ctx, t, start, want)
}

func requireUnusedSentrySlot(ctx context.Context, t testing.TB, app sentryTestApp, epoch, slot uint64) {
	t.Helper()
	used, err := app.dave.HasSentryClaimedInEpoch(&bind.CallOpts{Context: ctx},
		new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(slot))
	require.NoError(t, err)
	require.False(t, used)
}

func stageSentryGenesis(ctx context.Context, t *testing.T, client *ethclient.Client, app sentryTestApp) (sentryTestRoot, uint64) {
	t.Helper()
	root := prepareOpenSentryRoot(ctx, t, client, app, 0)
	mineSentryThrough(ctx, t, client, root.close)
	_, stagedAt, err := waitForPRTStage(ctx, app.name, 0, app.dave)
	require.NoError(t, err)
	waitForRootBondRecovered(ctx, t, require.New(t), client, root.address)
	return root, stagedAt
}

func settleSentryGenesis(ctx context.Context, t *testing.T, client *ethclient.Client, app sentryTestApp) {
	t.Helper()
	root, stagedAt := stageSentryGenesis(ctx, t, client, app)
	period, err := app.dave.GetClaimStagingPeriod(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.True(t, period.IsUint64())
	mineSentryThrough(ctx, t, client, stagedAt+period.Uint64())
	waitForPrtEpochAcceptedAndBondRecovered(ctx, t, require.New(t), client, app.name, 0, root.address)
}

func testSentryRotatedSlots(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	manager := transactorForMnemonicIndex(ctx, t, client, sentryManagerAccount)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	unused := transactorForMnemonicIndex(ctx, t, client, sentryUnusedAccount).From
	app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-slot", dappPath: sentryEchoPath(), period: sentryWindowBlocks, manager: manager.From,
		roster: []common.Address{signer, other, unused},
	})
	root, stage := stageSentryGenesis(ctx, t, client, app)
	startSentryTestNode(t, proxy.URL, true)
	first := requireSentryVote(ctx, t, client, app, 0, signer, 1, root.initial, 1)
	require.Less(t, first.receipt.BlockNumber.Uint64(), stage+sentryWindowBlocks)

	rotate := func(from, to common.Address, expectedSlot int64) {
		t.Helper()
		tx, err := app.dave.RotateSentry(manager, from, to)
		require.NoError(t, err)
		receipt := waitReceipt(ctx, t, client, tx)
		require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
		id, err := app.dave.GetSentryId(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash}, signer)
		require.NoError(t, err)
		require.Zero(t, id.Cmp(big.NewInt(expectedSlot)))
	}

	// Use a fourth account to take slot 1. Slot 3 stays silent throughout.
	replacement := transactorForMnemonicIndex(ctx, t, client, 4).From
	start := time.Now()
	rotate(signer, replacement, 0)
	waitSentryCaseLog(ctx, t, start, app, LevelInfo, "prt_sentry_role_checked", `.*\bslot=0\b`)

	mark := proxy.mark()
	start = time.Now()
	rotate(replacement, signer, 1)
	waitSentryCaseLog(ctx, t, start, app, LevelInfo, "prt_sentry_role_checked", `.*\bslot=1\b`)
	bitmapSelector := sentryMethod(t, "hasSentryClaimedInEpoch")
	readUsedSlot := func(r sentryRPCRequest) bool {
		return r.matchesMethod(app.consensusAddress, bitmapSelector)
	}
	proxy.waitRequest(ctx, t, mark, readUsedSlot)
	proxy.waitRequest(ctx, t, proxy.mark(), readUsedSlot)
	// The frozen slot bit, unchanged count, and a real decision about slot 1
	// distinguish the decline from a gate that never considers this app.
	count, err := app.dave.GetSentryClaimCount(&bind.CallOpts{Context: ctx}, big.NewInt(0), root.initial)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1), count)
	requireNoSentryRPC(t, proxy.requestsSince(mark), app.consensusAddress, "submitSentryClaim")
	rotate(signer, replacement, 0)
	rotate(other, signer, 2)
	second := requireSentryVote(ctx, t, client, app, 0, signer, 2, root.initial, 2)
	require.Less(t, second.receipt.BlockNumber.Uint64(), stage+sentryWindowBlocks)
	requireUnusedSentrySlot(ctx, t, app, 0, 3)
}

func testSentryForeclosedApplication(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	const guardian = 5
	const withdrawalConfigFlag = "--withdrawal-config"
	withdrawal, _ := withdrawalConfigForGuardian(t, guardian)
	deploy := sentryDeployOptions{
		prefix: "sentry-foreclosed", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		roster: []common.Address{signer, other}, extraArgs: []string{withdrawalConfigFlag, withdrawal},
	}
	app := deploySentryTestApp(ctx, t, client, deploy)
	_, stage := stageSentryGenesis(ctx, t, client, app)
	requireUnusedSentrySlot(ctx, t, app, 0, 1)
	require.NoError(t, guardianForeclose(ctx, app.name, guardian))
	contract, err := iapplication.NewIApplication(app.address, client)
	require.NoError(t, err)
	foreclosure, err := contract.FilterForeclosure(&bind.FilterOpts{Start: stage, Context: ctx})
	require.NoError(t, err)
	defer foreclosure.Close()
	require.True(t, foreclosure.Next())
	event := foreclosure.Event.Raw
	receipt, err := client.TransactionReceipt(ctx, event.TxHash)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	require.Equal(t, event.BlockHash, receipt.BlockHash)
	isForeclosed, err := contract.IsForeclosed(&bind.CallOpts{Context: ctx, BlockHash: receipt.BlockHash})
	require.NoError(t, err)
	require.True(t, isForeclosed)
	require.Less(t, receipt.BlockNumber.Uint64(), stage+sentryWindowBlocks)

	deploy.prefix = "sentry-foreclosed-sibling"
	deploy.extraArgs = nil
	sibling := deploySentryTestApp(ctx, t, client, deploy)
	root, _ := stageSentryGenesis(ctx, t, client, sibling)
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.Less(t, head, stage+sentryWindowBlocks, "the target would still be eligible without foreclosure")
	start, mark := time.Now(), proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	waitSentryCaseLog(ctx, t, start, app, LevelInfo, "prt_sentry_refused", `.*\breason=application_foreclosed\b`)
	requireSentryVote(ctx, t, client, sibling, 0, signer, 1, root.initial, 1)
	requireUnusedSentrySlot(ctx, t, app, 0, 1)
	requests := proxy.requestsSince(mark)
	// The foreclosure check can close this path before it reads Dave.
	requireSentryRPCRead(t, requests, app.address)
	requireNoSentryRPC(t, requests, app.consensusAddress, "submitSentryClaim")
}

// A vote waits while the outputs validator of its application is another
// address, and the vote of a sibling goes out meanwhile. When the field
// comes back while the window is open, the vote goes out.
func testSentryOutputsValidatorWait(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	logs := beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	deploy := sentryDeployOptions{
		prefix: "sentry-field", dappPath: sentryEchoPath(), period: sentryWindowBlocks, roster: []common.Address{signer, other},
	}
	app := deploySentryTestApp(ctx, t, client, deploy)
	root, stage := stageSentryGenesis(ctx, t, client, app)
	requireUnusedSentrySlot(ctx, t, app, 0, 1)
	elsewhere := inputBoxAddress(t) // A contract with code that is not a consensus of the application.
	logs.SetExpectedLogs(t, append(logs.expectedLogs, requiredSentryCaseLog(LevelError,
		regexp.QuoteMeta(consensusMismatchAlert)+`.*application=`+regexp.QuoteMeta(app.name)+`\b.*\bcause=consensus_address\b`,
		"the EVM Reader reports the changed outputs validator"))...)
	t.Cleanup(func() {
		// A failed test must not leave the field changed for the next subtests.
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, writeApplicationValidator(cleanup, client, app.address, app.consensusAddress))
	})
	require.NoError(t, writeApplicationValidator(ctx, client, app.address, elsewhere))
	require.NoError(t, anvilMine(ctx, 1))

	deploy.prefix = "sentry-field-sibling"
	sibling := deploySentryTestApp(ctx, t, client, deploy)
	siblingRoot, _ := stageSentryGenesis(ctx, t, client, sibling)
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.Less(t, head, stage+sentryWindowBlocks, "the vote would still be eligible with the registered field")
	start, mark := time.Now(), proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	waitSentryNonceLog(ctx, t, start, ExpectedLog{
		Pattern: regexp.MustCompile(`(?i)condition=prt_outputs_validator_wait application=` + regexp.QuoteMeta(app.name) +
			`\b.*\baction=sentry_claim epoch=0\b.*\boutputs_validator=` + elsewhere.Hex() + `\b`),
		Level: LevelWarn, Required: true, Reason: "the vote waits while the application points elsewhere",
	})
	requireSentryVote(ctx, t, client, sibling, 0, signer, 1, siblingRoot.initial, 1)
	// The vote must wait in each pass while the field differs, not only in the pass
	// that logs the WARN. Each pass plans the vote again and reads its slot before it
	// reads the field. Anvil mined the sibling's vote at once, so each later pass has a
	// free signer. The second slot read from here comes after one such pass has decided.
	slotSelector := sentryMethod(t, "hasSentryClaimedInEpoch")
	readSlot := func(r sentryRPCRequest) bool { return r.matchesMethod(app.consensusAddress, slotSelector) }
	proxy.waitRequest(ctx, t, proxy.mark(), readSlot)
	proxy.waitRequest(ctx, t, proxy.mark(), readSlot)
	requireNoSentryRPC(t, proxy.requestsSince(mark), app.consensusAddress, "submitSentryClaim")
	requireUnusedSentrySlot(ctx, t, app, 0, 1)

	require.NoError(t, writeApplicationValidator(ctx, client, app.address, app.consensusAddress))
	// Anvil mines each block after this head after the write.
	restored, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	require.NoError(t, anvilMine(ctx, 1))
	vote := requireSentryVote(ctx, t, client, app, 0, signer, 1, root.initial, 1)
	require.Greater(t, vote.receipt.BlockNumber.Uint64(), restored, "the vote must follow the registered field")
}

// applicationForeclosedByte is the index in the big-endian slot word of
// _isForeclosed, which is at offset 20 of the validator slot.
const applicationForeclosedByte = common.HashLength - 1 - 20

// writeApplicationForeclosedFlag sets _isForeclosed of the application in
// the Anvil state, as a write of the validator slot can, and keeps the other
// bytes of the slot. The write emits no Foreclosure event.
func writeApplicationForeclosedFlag(ctx context.Context, client *ethclient.Client, address common.Address) error {
	slot := common.BigToHash(big.NewInt(applicationValidatorSlot))
	word, err := client.StorageAt(ctx, address, slot, nil)
	if err != nil {
		return err
	}
	if len(word) != common.HashLength || word[applicationForeclosedByte] != 0 {
		return fmt.Errorf("slot %d (%x) does not hold a clear foreclosure flag", applicationValidatorSlot, word)
	}
	word[applicationForeclosedByte] = 1
	return anvilRPC(ctx, "anvil_setStorageAt", address, slot, common.BytesToHash(word))
}

// A foreclosure that only the chain shows stops the stage of its
// application. That wait must not close the optional turn: the vote of a
// sibling goes out.
func testSentryChainForeclosedSibling(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	// The node is not a sentry of this application, so only its stage can wait.
	foreclosed := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-chain-foreclosed", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		roster: []common.Address{other},
	})
	root := prepareOpenSentryRoot(ctx, t, client, foreclosed, 0)
	require.NoError(t, writeApplicationForeclosedFlag(ctx, client, foreclosed.address))
	require.NoError(t, anvilMine(ctx, 1))
	contract, err := iapplication.NewIApplication(foreclosed.address, client)
	require.NoError(t, err)
	isForeclosed, err := contract.IsForeclosed(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.True(t, isForeclosed)
	validator, err := contract.GetOutputsMerkleRootValidator(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Equal(t, foreclosed.consensusAddress, validator, "the write must keep the address in the slot")
	events, err := contract.FilterForeclosure(&bind.FilterOpts{Context: ctx})
	require.NoError(t, err)
	defer events.Close()
	require.False(t, events.Next(), "the EVM Reader must find no Foreclosure event to record")
	require.NoError(t, events.Error())
	mineSentryThrough(ctx, t, client, root.close)
	waitForTournamentWinner(ctx, t, require.New(t), client, foreclosed.name, 0)

	sibling := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-chain-foreclosed-sibling", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		roster: []common.Address{signer, other},
	})
	siblingRoot, _ := stageSentryGenesis(ctx, t, client, sibling)
	startSentryTestNode(t, proxy.URL, true)
	start := time.Now() // Only this node counts: the node before it also planned the stage.
	requireSentryVote(ctx, t, client, sibling, 0, signer, 1, siblingRoot.initial, 1)
	repo := sentryTestRepository(ctx, t)
	defer repo.Close()
	record, err := repo.GetApplication(ctx, foreclosed.name)
	require.NoError(t, err)
	require.False(t, record.IsForeclosed(), "only the chain shows the foreclosure")
	// The vote shows that the wait of the stage leaves the optional turn open only if
	// this node planned the stage and reached that wait. For a new stage, only the
	// foreclosure at the action block gives this wait, so the line names it. A pass
	// logs its planning errors at DBG, or at WRN when an error that is not a wait
	// joins them.
	stageWait := regexp.MustCompile(regexp.QuoteMeta("planning PRT application " + foreclosed.name +
		", action stage tournament result: PRT action waits for its protocol window"))
	expected := []ExpectedLog{{Pattern: stageWait, Level: LevelDebug}, {Pattern: stageWait, Level: LevelWarn}}
	require.NoError(t, pollUntil(ctx, 100*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(start.Truncate(time.Millisecond), time.Now(), expected)
		return err == nil && matches[0]+matches[1] > 0, err
	}), "expected the stage of the foreclosed application waits at the foreclosure")
}

func testSentryTerminalResult(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	logs := beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	other := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount).From
	path := envOrDefault("CARTESI_TEST_UNEXPECTED_YIELD_DAPP_PATH", "applications/unexpected-yield-dapp")
	app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-terminal", dappPath: path, period: sentryWindowBlocks, roster: []common.Address{signer, other},
	})
	name := regexp.QuoteMeta(app.name)
	logs.SetExpectedLogs(t, append(logs.expectedLogs,
		requiredSentryCaseLog(LevelError,
			`condition=application_machine_stopped.*application=`+name+`\b.*completion_status=UNEXPECTED_YIELD\b`,
			"the guest stopped after the unexpected manual yield"),
		requiredSentryCaseLog(LevelError, `condition=stop_epoch_won application=`+name+`\b`,
			"the node observes the terminal epoch winner"))...)
	stopped := sendCLIOracleInput(ctx, t, app.name, "stop")
	require.Equal(t, model.InputCompletionStatus_UnexpectedYield, stopped.Status)
	later := sendCLIOracleInput(ctx, t, app.name, "queued after stop")
	require.Equal(t, model.InputCompletionStatus_NotExecuted, later.Status)
	require.Equal(t, stopped.EpochIndex, later.EpochIndex)
	settleSentryGenesis(ctx, t, client, app)
	root := prepareOpenSentryRoot(ctx, t, client, app, stopped.EpochIndex)
	oracle := assertPrtCommitmentCLI(ctx, t, client, app.name, root.epoch, path, cliEpochOptions{
		terminalErrorBanner: "Unexpected manual yield reason 9",
	})
	epoch, err := readEpoch(ctx, app.name, root.epoch)
	require.NoError(t, err)
	require.True(t, epoch.MachineStopped)
	require.Equal(t, &oracle.final, epoch.MachineHash)
	join, err := root.view.CommitmentStanding(&bind.CallOpts{Context: ctx}, oracle.root)
	require.NoError(t, err)
	require.True(t, join.Joined)
	require.Equal(t, oracle.final, common.Hash(join.FinalState))

	sibling := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-terminal-sibling", dappPath: sentryEchoPath(), period: sentryWindowBlocks, roster: []common.Address{signer},
	})
	siblingRoot, _ := stageSentryGenesis(ctx, t, client, sibling)
	mineSentryThrough(ctx, t, client, root.close)
	waitForTournamentWinner(ctx, t, require.New(t), client, app.name, root.epoch)
	mark := proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	vote := requireSentryVote(ctx, t, client, app, root.epoch, signer, 1, oracle.final, 1)
	require.Greater(t, vote.receipt.BlockNumber.Uint64(), root.close)
	requireSentryVote(ctx, t, client, sibling, 0, signer, 1, siblingRoot.initial, 1)
	waitForPrtEpochAcceptedAndBondRecovered(ctx, t, require.New(t), client, sibling.name, 0, siblingRoot.address)
	require.False(t, prtEpochHasStage(ctx, t, app.dave, root.epoch))
	requests := proxy.requestsSince(mark)
	requireSentryRPCRead(t, requests, app.consensusAddress)
	requireNoSentryRPC(t, requests, app.consensusAddress, "stageTournamentResult", "acceptStagedTournamentResult")
}

func testSentryInvalidOutputsRoot(t *testing.T, client *ethclient.Client) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	logs := beginSentryLogCheck(t)
	proxy := sentryCaseProxy(t)
	signer := sentryTestSigner(t)
	actor := transactorForMnemonicIndex(ctx, t, client, sentryOtherAccount)
	path := envOrDefault("CARTESI_TEST_INVALID_OUTPUTS_ROOT_RECOVERY_DAPP_PATH", "applications/invalid-outputs-root-recovery-dapp")
	app := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-ior-value", dappPath: path, period: sentryWindowBlocks,
		roster: []common.Address{signer, actor.From},
	})
	name := regexp.QuoteMeta(app.name)
	logs.SetExpectedLogs(t, append(logs.expectedLogs, iorDetectionExpectedLog(app.name), iorWinnerWithheldExpectedLog(app.name),
		requiredSentryCaseLog(LevelError, `condition=ior_result_staged.*application=`+name+`\b`,
			"the external actor stages the invalid-root result"),
		requiredSentryCaseLog(LevelError, `condition=ior_result_accepted.*application=`+name+`\b`,
			"the external actor accepts the invalid-root result"))...)

	input := sendCLIOracleInput(ctx, t, app.name, "invalid declared outputs root")
	require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
	settleSentryGenesis(ctx, t, client, app)
	root := prepareOpenSentryRoot(ctx, t, client, app, input.EpochIndex)
	// The release CLI rejects the wrong root with its default check. Only
	// after that proof, replay without the check to obtain the next snapshot.
	previous := assertPrtCommitmentCLI(ctx, t, client, app.name, root.epoch, path, cliEpochOptions{
		allowInvalidOutputsRoot: true,
	})
	epoch, err := readEpoch(ctx, app.name, input.EpochIndex)
	require.NoError(t, err)
	require.Equal(t, "value", epoch.InvalidOutputsRootCause(), "the node must retain the independently verified mismatch")
	mineSentryThrough(ctx, t, client, root.close)
	waitForTournamentWinner(ctx, t, require.New(t), client, app.name, root.epoch)
	state, err := app.dave.CanStageTournamentResult(&bind.CallOpts{Context: ctx})
	require.NoError(t, err)
	require.Zero(t, state.EpochNumber.Cmp(new(big.Int).SetUint64(root.epoch)))
	require.Equal(t, previous.root, common.Hash(state.WinnerCommitment))
	require.False(t, state.IsTournamentResultStaged)

	sibling := deploySentryTestApp(ctx, t, client, sentryDeployOptions{
		prefix: "sentry-ior-sibling", dappPath: sentryEchoPath(), period: sentryWindowBlocks,
		roster: []common.Address{signer, actor.From},
	})
	siblingRoot, _ := stageSentryGenesis(ctx, t, client, sibling)
	start, mark := time.Now(), proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	reason := `.*\breason=invalid_outputs_root\b`
	waitSentryCaseLog(ctx, t, start, app, LevelInfo, "prt_sentry_refused", reason)
	requireUnusedSentrySlot(ctx, t, app, root.epoch, 1)
	requireSentryVote(ctx, t, client, sibling, 0, signer, 1, siblingRoot.initial, 1)
	requireSentryRPCRead(t, proxy.requestsSince(mark), app.consensusAddress)

	// The release contract permits staging, which the node withheld because of the invalid root.
	nextInput := sendCLIOracleInput(ctx, t, app.name, "next execution")
	tx, err := app.dave.StageTournamentResult(actor, state.EpochNumber, iorDaveMachineProof(t, epoch))
	require.NoError(t, err, "contract precondition: another actor can stage the declared result")
	receipt := waitReceipt(ctx, t, client, tx)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status)
	start, stagedMark := time.Now(), proxy.mark()
	startSentryTestNode(t, proxy.URL, true)
	waitSentryCaseLog(ctx, t, start, app, LevelInfo, "prt_sentry_refused", reason)
	requireUnusedSentrySlot(ctx, t, app, root.epoch, 1)
	requireSentryRPCRead(t, proxy.requestsSince(stagedMark), app.consensusAddress)
	requireNoSentryRPC(t, proxy.requestsSince(mark), app.consensusAddress, "submitSentryClaim")

	mineSentryThrough(ctx, t, client, receipt.BlockNumber.Uint64()+sentryWindowBlocks)
	accepted, err := app.dave.AcceptStagedTournamentResult(actor, state.EpochNumber)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, waitReceipt(ctx, t, client, accepted).Status)
	next := prepareOpenSentryRoot(ctx, t, client, app, nextInput.EpochIndex)
	healthy, err := readEpoch(ctx, app.name, next.epoch)
	require.NoError(t, err)
	require.True(t, healthy.HasMatchingOutputsRoot())
	mineSentryThrough(ctx, t, client, next.close)
	oracle := assertPrtCommitmentCLI(ctx, t, client, app.name, next.epoch, previous.storeDir, cliEpochOptions{
		lastOutputProof: previous.lastOutputProof,
	})
	requireSentryVote(ctx, t, client, app, next.epoch, signer, 1, oracle.final, 1)
}
