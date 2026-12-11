// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplicationfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// Generated from testdata/Destroyer.sol and testdata/Redeployer.sol with solc
// 0.8.30, no optimizer:
//
//	solc --abi --bin testdata/Destroyer.sol
//	solc --abi --bin testdata/Redeployer.sol
//
// The static artifacts keep the integration tests independent of a local
// Solidity toolchain. Regenerate the files of a contract when its source
// changes.
//
//go:embed testdata/destroyer_abi.json
var destroyerABIJSON string

//go:embed testdata/destroyer_bytecode.hex
var destroyerBytecode string

//go:embed testdata/redeployer_abi.json
var redeployerABIJSON string

//go:embed testdata/redeployer_bytecode.hex
var redeployerBytecode string

const (
	earlierInputsTimeout     = 15 * time.Minute
	earlierInputsEpochLength = 10
	// The EVM Reader is not ready after three consecutive failed passes. After
	// each refusal, the healthy application gets one input in each of more
	// passes than that.
	earlierInputsReaderPasses = 4
)

// TestInputsBeforeReportedDeployment covers an Authority application whose
// InputBox holds an input of the application address in a block before the
// deployment block that the application reports. A deployer can make this
// case: it creates the application, adds an input and destroys the
// application in one transaction, and creates it again at the same address in
// a later block. The node does not support such an application.
//
// The CLI refuses to register it. A row that another system writes is refused
// by the EVM Reader: one ERROR line, FAILED with a reason, and no input, epoch
// or scan cursor of the application, while the node stays ready and a healthy
// application in the same node continues. A node restart and an operator
// enable each make one new check with the same result.
func TestInputsBeforeReportedDeployment(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test restarts the test-managed node")
	}
	ctx, cancel := context.WithTimeout(t.Context(), earlierInputsTimeout)
	defer cancel()
	r := require.New(t)
	var logs LogChecker
	logs.StartLogCapture()
	t.Cleanup(func() { logs.CheckLogs(t) })
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	policy, err := config.ToDefaultBlockFromString(envOrDefault(config.BLOCKCHAIN_DEFAULT_BLOCK, "latest"))
	r.NoError(err, "read the observation policy")
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err, "read the database connection")
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err, "open the repository")
	defer repo.Close()
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	run := &earlierInputsRun{
		ctx: ctx, t: t, client: client, repo: repo, policy: policy, logStart: logs.logStart,
		healthy: uniqueAppName("earlier-inputs-healthy"),
		refused: uniqueAppName("earlier-inputs-refused"),
	}

	t.Log("A healthy application runs in the same node")
	healthyAddress, _, err := deployApplicationWithConsensus(ctx, run.healthy, dappPath,
		"--epoch-length", strconv.Itoa(earlierInputsEpochLength), terminalFixtureSaltFlag, uniqueSalt())
	r.NoError(err, "deploy %s", run.healthy)
	disableApplicationAtEnd(t, run.healthy)

	t.Log("A deployer makes the InputBox hold an input before the deployment block of the application")
	run.chain = makeInputsBeforeDeployment(ctx, t, client, common.HexToAddress(healthyAddress))
	_, err = advanceFixtureFinality(ctx, client, policy)
	r.NoError(err, "make the deployment visible under the %s policy", policy)
	logs.SetExpectedLogs(t, refusalErrorLog(run.refused), failedStatusWarnLog(run.refused))
	disableApplicationAtEnd(t, run.refused)

	t.Log("First entry: app register refuses the application and writes no row")
	requireRegisterRefused(ctx, t, repo, run.refused, run.chain, dappPath)

	t.Log("Second entry: another system writes the application row, and the EVM Reader refuses the application")
	writeApplicationRow(ctx, t, repo, client, run.refused, run.chain, dappPath)
	reason := run.requireRefusal(1, "")

	t.Log("After a node restart, the EVM Reader checks the application again")
	t.Cleanup(func() {
		if sharedNode == nil {
			startSharedNode(t)
		}
	})
	stopSharedNode(t)
	startSharedNode(t)
	run.requireRefusal(2, reason)

	t.Log("After the operator enables the application again, the EVM Reader checks it again")
	_, err = runCLI(ctx, "app", "status", run.refused, "enabled", "--yes")
	r.NoError(err, "enable %s", run.refused)
	run.requireRefusal(3, reason)
}

// earlierInputsChain is what the chain shows about the refused application.
// The scan start block follows the rule for Authority and Quorum: the later
// of the deployment block that the application reports and the deployment
// block of the InputBox.
type earlierInputsChain struct {
	application     common.Address
	consensus       common.Address
	inputBox        common.Address
	inputBoxBlock   uint64
	deploymentBlock uint64
	scanStartBlock  uint64
	inputsBefore    uint64 // the input count of the application at scanStartBlock-1
}

// makeInputsBeforeDeployment runs the deployer sequence. The node takes no
// part in it. The application of transaction 1 has Redeployer as its owner and
// outputs validator, so that it executes the voucher that destroys it.
// Transaction 2, in a later block, creates it again at the same address and
// gives it an Authority that the claimer of the node owns. Transaction 3 adds
// input 1. The template hash and the withdrawal configuration are those of the
// healthy application, which the CLI deployed with the echo template.
func makeInputsBeforeDeployment(
	ctx context.Context, t testing.TB, client *ethclient.Client, healthy common.Address,
) earlierInputsChain {
	t.Helper()
	r := require.New(t)
	inputBox := inputBoxAddress(t)
	templateHash, err := ethutil.GetTemplateHash(ctx, client, healthy)
	r.NoError(err, "read the template hash of the healthy application")
	withdrawalConfig, err := ethutil.GetApplicationWithdrawalConfig(ctx, client, healthy)
	r.NoError(err, "read the withdrawal configuration of the healthy application")
	factoryAddress, err := config.GetContractsApplicationFactoryAddress()
	r.NoError(err, "read the address of the application factory")
	appFactory, err := iapplicationfactory.NewIApplicationFactory(factoryAddress, client)
	r.NoError(err, "bind the application factory")
	consensus := deployClaimerAuthority(ctx, t)
	destroyer, _ := deployFixtureContract(ctx, t, client, "Destroyer", destroyerABIJSON, destroyerBytecode)
	redeployerAddress, redeployer := deployFixtureContract(ctx, t, client, "Redeployer", redeployerABIJSON, redeployerBytecode)
	salt := common.HexToHash(uniqueSalt())
	application, err := appFactory.CalculateApplicationAddress(&bind.CallOpts{Context: ctx},
		redeployerAddress, redeployerAddress, *templateHash, inputBox, withdrawalConfig, salt)
	r.NoError(err, "calculate the application address")

	// Transaction 1: create the application, add input 0, destroy the application.
	created := transactFixture(ctx, t, client, redeployer, "createInputDestroy",
		factoryAddress, inputBox, *templateHash, withdrawalConfig, salt, []byte("input-before-deployment"), destroyer)
	firstLifeBlock := created.BlockNumber.Uint64()
	r.Equal([]common.Address{application}, createdApplications(t, appFactory, factoryAddress, created),
		"transaction 1 creates the application")
	r.Equal([]uint64{0}, inputIndexes(t, client, inputBox, application, created), "transaction 1 adds input 0")
	code, err := client.CodeAt(ctx, application, created.BlockNumber)
	r.NoError(err, "read the code of the application at block %d", firstLifeBlock)
	r.Empty(code, "transaction 1 destroys the application")
	r.Equal(uint64(1), inputCountAt(ctx, t, client, inputBox, application, firstLifeBlock), "input count at block %d", firstLifeBlock)

	// Transaction 2: create the application again at the same address.
	recreated := transactFixture(ctx, t, client, redeployer, "recreate",
		factoryAddress, inputBox, *templateHash, withdrawalConfig, salt, consensus)
	deploymentBlock := recreated.BlockNumber.Uint64()
	r.Greater(deploymentBlock, firstLifeBlock, "transaction 2 is in a later block than transaction 1")
	r.Equal([]common.Address{application}, createdApplications(t, appFactory, factoryAddress, recreated),
		"transaction 2 creates the application at the same address")
	code, err = client.CodeAt(ctx, application, recreated.BlockNumber)
	r.NoError(err, "read the code of the application at block %d", deploymentBlock)
	r.NotEmpty(code, "the application has code again")
	recreatedApp, err := iapplication.NewIApplication(application, client)
	r.NoError(err, "bind the application")
	atDeployment := &bind.CallOpts{Context: ctx, BlockNumber: recreated.BlockNumber}
	reported, err := recreatedApp.GetDeploymentBlockNumber(atDeployment)
	r.NoError(err, "read the deployment block that the application reports")
	r.Equal(deploymentBlock, reported.Uint64(), "the application reports the block of transaction 2")
	validator, err := recreatedApp.GetOutputsMerkleRootValidator(atDeployment)
	r.NoError(err, "read the outputs validator of the application")
	r.Equal(consensus, validator, "the Authority is the consensus of the application")
	r.Equal(uint64(1), inputCountAt(ctx, t, client, inputBox, application, deploymentBlock-1),
		"input count at the block before the reported deployment block")

	// Transaction 3: add input 1 after the reported deployment block.
	box, err := iinputbox.NewIInputBox(inputBox, client)
	r.NoError(err, "bind the InputBox")
	opts := transactorForMnemonicIndex(ctx, t, client, integrationCLIAccountIndex)
	tx, err := box.AddInput(opts, application, []byte("input-after-deployment"))
	r.NoError(err, "send input 1")
	added := waitReceipt(ctx, t, client, tx)
	r.Equal(types.ReceiptStatusSuccessful, added.Status, "status of input 1")
	r.Equal([]uint64{1}, inputIndexes(t, client, inputBox, application, added), "index of the input after the deployment")

	inputBoxBlock, err := ethutil.GetInputBoxDeploymentBlock(ctx, client, inputBox)
	r.NoError(err, "read the deployment block of the InputBox")
	r.True(inputBoxBlock.IsUint64(), "the InputBox deployment block fits uint64")
	scanStart := max(deploymentBlock, inputBoxBlock.Uint64())
	return earlierInputsChain{
		application:     application,
		consensus:       consensus,
		inputBox:        inputBox,
		inputBoxBlock:   inputBoxBlock.Uint64(),
		deploymentBlock: deploymentBlock,
		scanStartBlock:  scanStart,
		inputsBefore:    inputCountAt(ctx, t, client, inputBox, application, scanStart-1),
	}
}

// deployClaimerAuthority deploys an Authority that the claimer of the node
// (account 0) owns, and returns its address.
func deployClaimerAuthority(ctx context.Context, t testing.TB) common.Address {
	t.Helper()
	key, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, 0)
	require.NoError(t, err, "derive the claimer key")
	out, err := runCLI(ctx, deployCommand, "authority", jsonFlag, terminalFixtureSaltFlag, uniqueSalt(),
		"--epoch-length", strconv.Itoa(earlierInputsEpochLength), "--authority-owner", crypto.PubkeyToAddress(key.PublicKey).Hex())
	require.NoError(t, err, "deploy the Authority")
	var authority struct {
		Address common.Address `json:"address"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &authority), "parse the Authority deployment: %s", out)
	require.NotEqual(t, common.Address{}, authority.Address, "address of the Authority")
	return authority.Address
}

func deployFixtureContract(
	ctx context.Context, t testing.TB, client *ethclient.Client, name, abiJSON, bytecode string,
) (common.Address, *bind.BoundContract) {
	t.Helper()
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	require.NoError(t, err, "parse the %s ABI", name)
	opts := transactorForMnemonicIndex(ctx, t, client, integrationCLIAccountIndex)
	address, tx, contract, err := bind.DeployContract(opts, parsed, common.FromHex(strings.TrimSpace(bytecode)), client)
	require.NoError(t, err, "deploy %s", name)
	receipt := waitReceipt(ctx, t, client, tx)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status, "status of the %s deployment", name)
	return address, contract
}

func transactFixture(
	ctx context.Context, t testing.TB, client *ethclient.Client, contract *bind.BoundContract, method string, args ...any,
) *types.Receipt {
	t.Helper()
	opts := transactorForMnemonicIndex(ctx, t, client, integrationCLIAccountIndex)
	tx, err := contract.Transact(opts, method, args...)
	require.NoError(t, err, "send %s", method)
	receipt := waitReceipt(ctx, t, client, tx)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status, "status of %s", method)
	return receipt
}

// createdApplications returns the applications that the factory creates in
// the transaction of receipt.
func createdApplications(
	t testing.TB, appFactory *iapplicationfactory.IApplicationFactory, factoryAddress common.Address, receipt *types.Receipt,
) []common.Address {
	t.Helper()
	var created []common.Address
	for _, log := range receipt.Logs {
		if log.Address != factoryAddress {
			continue
		}
		if event, err := appFactory.ParseApplicationCreated(*log); err == nil {
			created = append(created, event.AppContract)
		}
	}
	return created
}

// inputIndexes returns the InputBox indexes of the inputs of application in
// the transaction of receipt.
func inputIndexes(
	t testing.TB, client *ethclient.Client, inputBox, application common.Address, receipt *types.Receipt,
) []uint64 {
	t.Helper()
	box, err := iinputbox.NewIInputBox(inputBox, client)
	require.NoError(t, err, "bind the InputBox")
	var indexes []uint64
	for _, log := range receipt.Logs {
		if log.Address != inputBox {
			continue
		}
		event, err := box.ParseInputAdded(*log)
		if err == nil && event.AppContract == application {
			require.True(t, event.Index.IsUint64(), "the input index fits uint64")
			indexes = append(indexes, event.Index.Uint64())
		}
	}
	return indexes
}

func inputCountAt(
	ctx context.Context, t testing.TB, client *ethclient.Client, inputBox, application common.Address, block uint64,
) uint64 {
	t.Helper()
	box, err := iinputbox.NewIInputBox(inputBox, client)
	require.NoError(t, err, "bind the InputBox")
	count, err := box.GetNumberOfInputs(&bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(block)}, application)
	require.NoError(t, err, "read the input count of %s at block %d", application, block)
	require.True(t, count.IsUint64(), "the input count fits uint64")
	return count.Uint64()
}

// requireRegisterRefused runs app register for the application. The CLI must
// exit with code 1, give the cause, and write no row.
func requireRegisterRefused(
	ctx context.Context, t testing.TB, repo repository.Repository, name string, chain earlierInputsChain, templatePath string,
) {
	t.Helper()
	out, err := runCLI(ctx, "app", "register", "-n", name, "-a", chain.application.Hex(), "-t", templatePath)
	var refusal *cliError
	require.ErrorAs(t, err, &refusal, "app register must refuse %s; output: %s", name, out)
	require.Equal(t, 1, refusal.ExitCode, "exit code of app register; stderr: %s", refusal.Stderr)
	requireRefusalText(t, "the message of app register", refusal.Stderr, chain)
	for _, key := range []string{name, chain.application.Hex()} {
		app, err := repo.GetApplication(ctx, key)
		require.NoError(t, err, "look for an application row %s", key)
		require.Nil(t, app, "app register must write no row for %s", key)
	}
}

// writeApplicationRow writes the row of the application as a system other
// than the CLI can: through the repository, with the values that the chain
// gives, enabled, status OK and each cursor zero, and with no check of the
// InputBox.
func writeApplicationRow(
	ctx context.Context, t testing.TB, repo repository.Repository, client *ethclient.Client,
	name string, chain earlierInputsChain, templatePath string,
) {
	t.Helper()
	r := require.New(t)
	templateHash, err := ethutil.GetTemplateHash(ctx, client, chain.application)
	r.NoError(err, "read the template hash")
	epochLength, err := ethutil.GetEpochLength(ctx, client, chain.consensus)
	r.NoError(err, "read the epoch length")
	stagingPeriod, err := ethutil.GetClaimStagingPeriod(ctx, client, chain.consensus)
	r.NoError(err, "read the claim staging period")
	withdrawalConfig, err := ethutil.GetApplicationWithdrawalConfig(ctx, client, chain.application)
	r.NoError(err, "read the withdrawal configuration")
	_, err = repo.CreateApplication(ctx, &model.Application{
		Name:                name,
		IApplicationAddress: chain.application,
		IConsensusAddress:   chain.consensus,
		IInputBoxAddress:    chain.inputBox,
		TemplateURI:         templatePath,
		TemplateHash:        *templateHash,
		EpochLength:         epochLength,
		ClaimStagingPeriod:  stagingPeriod,
		WithdrawalConfig:    model.WithdrawalConfig(withdrawalConfig),
		ConsensusType:       model.Consensus_Authority,
		Enabled:             true,
		Status:              model.ApplicationStatus_OK,
		IInputBoxBlock:      chain.inputBoxBlock,
	}, repository.ApplicationCreateOptions{})
	r.NoError(err, "write the row of %s", name)
}

// disableApplicationAtEnd disables the application when the test ends, if it
// has a row.
func disableApplicationAtEnd(t *testing.T, name string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := readApplicationStatus(ctx, name); err != nil {
			t.Logf("no row of %s to disable: %v", name, err)
			return
		}
		require.NoError(t, disableApplication(ctx, name))
	})
}

// earlierInputsRun holds what each check of the refusal uses.
type earlierInputsRun struct {
	ctx           context.Context
	t             *testing.T
	client        *ethclient.Client
	repo          repository.Repository
	policy        model.DefaultBlock
	logStart      time.Time
	chain         earlierInputsChain
	refused       string // the application that the node must refuse
	healthy       string // an application that the node must process
	healthyInputs uint64 // the inputs sent to the healthy application
}

// requireRefusal waits for check number checks of the refused application and
// then lets the EVM Reader make earlierInputsReaderPasses more passes. After
// them, the node must show the result of exactly checks checks: one ERROR line
// and one FAILED write for each, and no input, epoch or cursor of the
// application. A non-empty previousReason must equal the stored reason. It
// returns the stored reason.
func (run *earlierInputsRun) requireRefusal(checks int, previousReason string) string {
	t := run.t
	t.Helper()
	r := require.New(t)
	refusalLine := refusalErrorLog(run.refused)
	run.waitForLogLines(refusalLine, checks)
	run.waitForFailed()
	for range earlierInputsReaderPasses {
		run.processHealthyInput()
	}

	lines := matchingNodeLogLines(t, run.logStart, refusalLine)
	r.Len(lines, checks, "one ERROR line for each check of %s, not one for each pass", run.refused)
	for _, line := range lines {
		requireRefusalFields(t, line, run.refused, run.chain)
	}
	r.Len(matchingNodeLogLines(t, run.logStart, failedStatusWarnLog(run.refused)), checks,
		"one FAILED write for each check of %s", run.refused)

	app, err := run.repo.GetApplication(run.ctx, run.refused)
	r.NoError(err, "read the row of %s", run.refused)
	r.NotNil(app, "the row of %s", run.refused)
	r.True(app.Enabled, "the refusal must not change the enabled flag of the operator")
	r.Equal(model.ApplicationStatus_Failed, app.Status, "status of %s", run.refused)
	r.NotNil(app.Reason, "reason of %s", run.refused)
	reason := *app.Reason
	requireRefusalText(t, "the stored reason", reason, run.chain)
	if previousReason != "" {
		r.Equal(previousReason, reason, "each check of the same chain stores the same reason")
	}
	r.Zero(app.LastInputCheckBlock, "last_input_check_block of %s", run.refused)
	r.Zero(app.LastOutputCheckBlock, "last_output_check_block of %s", run.refused)
	r.Zero(app.LastForecloseCheckBlock, "last_foreclose_check_block of %s", run.refused)
	r.Zero(app.ProcessedInputs, "processed inputs of %s", run.refused)
	inputs, err := run.repo.GetNumberOfInputs(run.ctx, run.refused)
	r.NoError(err, "count the inputs of %s", run.refused)
	r.Zero(inputs, "inputs of %s", run.refused)
	_, epochs, err := run.repo.ListEpochs(run.ctx, run.refused, repository.EpochFilter{}, repository.Pagination{}, false)
	r.NoError(err, "list the epochs of %s", run.refused)
	r.Zero(epochs, "epochs of %s", run.refused)

	status, err := readApplicationStatus(run.ctx, run.refused)
	r.NoError(err, "read app status of %s", run.refused)
	r.Equal("FAILED", firstStatusLine(status), "app status of %s: %s", run.refused, status)
	r.Contains(status, "\nEnabled: true\n", "app status of %s", run.refused)
	r.Contains(status, "\nReason: "+reason+"\n", "app status of %s", run.refused)

	readyCtx, readyCancel := context.WithTimeout(run.ctx, 10*time.Second)
	defer readyCancel()
	r.NoError(sharedNode.waitForHealth(readyCtx, t), "the refusal must not make the node not ready")
	return reason
}

// waitForLogLines waits until the node writes want lines that match expected
// in the log window of the test, and fails at once on more lines.
func (run *earlierInputsRun) waitForLogLines(expected ExpectedLog, want int) {
	t := run.t
	t.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, inputProcessingTimeout)
	defer cancel()
	err := pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		got := len(matchingNodeLogLines(t, run.logStart, expected))
		if got > want {
			return false, fmt.Errorf("%d lines, more than %d", got, want)
		}
		return got == want, nil
	})
	require.NoError(t, err, "wait for line %d: %s", want, expected.Reason)
}

// waitForFailed waits until the refused application has the status FAILED.
// The EVM Reader writes the status after its ERROR line.
func (run *earlierInputsRun) waitForFailed() {
	t := run.t
	t.Helper()
	ctx, cancel := context.WithTimeout(run.ctx, time.Minute)
	defer cancel()
	err := pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		app, err := run.repo.GetApplication(ctx, run.refused)
		if err != nil || app == nil {
			return false, fmt.Errorf("read the row of %s: %v", run.refused, err)
		}
		return app.Status == model.ApplicationStatus_Failed, nil
	})
	require.NoError(t, err, "wait for the FAILED status of %s", run.refused)
}

// processHealthyInput sends one input to the healthy application and waits
// until the node processes it. The previous input of the healthy application
// is processed before this one is sent, so the EVM Reader reads this one in a
// later pass: each call takes at least one more pass of the EVM Reader.
func (run *earlierInputsRun) processHealthyInput() {
	t := run.t
	t.Helper()
	index, _, err := sendInput(run.ctx, run.healthy, fmt.Sprintf("healthy-input-%d", run.healthyInputs))
	require.NoError(t, err, "send input %d to %s", run.healthyInputs, run.healthy)
	require.Equal(t, run.healthyInputs, index, "InputBox index of the input of %s", run.healthy)
	_, err = advanceFixtureFinality(run.ctx, run.client, run.policy)
	require.NoError(t, err, "make input %d of %s visible under the %s policy", index, run.healthy, run.policy)
	run.healthyInputs++
	waitForProcessedInputs(run.ctx, t, run.healthy, run.healthyInputs)
}

// matchingNodeLogLines returns the node log lines from since on that have the
// level of expected and match its pattern.
func matchingNodeLogLines(t testing.TB, since time.Time, expected ExpectedLog) []string {
	t.Helper()
	path := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	require.NotEmpty(t, path, "CARTESI_TEST_NODE_LOG_FILE must name the node log")
	file, err := os.Open(path) //nolint:gosec // The test harness owns this log and supplies its path.
	require.NoError(t, err, "open the node log")
	defer file.Close()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // the limits of the log checker
	for scanner.Scan() {
		line := stripANSI(scanner.Text())
		if ts, ok := parseLogTimestamp(line); ok && ts.Before(since) {
			continue
		}
		if level, ok := parseLogLevel(line); ok && level == expected.Level && expected.Pattern.MatchString(line) {
			lines = append(lines, line)
		}
	}
	require.NoError(t, scanner.Err(), "read the node log")
	return lines
}

// The texts of the refusal. The node and the CLI own their words. Each check
// of this test on a refusal text is in the functions below; the checks use the
// condition name, the field names, the numbers, the addresses and one word.

const refusalCondition = "inputs_before_scan_start"

// refusalErrorLog matches the ERROR line of the EVM Reader that refuses the
// application.
func refusalErrorLog(application string) ExpectedLog {
	condition := `\bcondition=` + refusalCondition + `(\s|$)`
	name := `\bapplication=` + regexp.QuoteMeta(application) + `(\s|$)`
	return ExpectedLog{
		Pattern:  regexp.MustCompile(`\bservice=evm-reader\b.*(` + condition + `.*` + name + `|` + name + `.*` + condition + `)`),
		Level:    LevelError,
		Required: true,
		Reason:   "the EVM Reader refuses an application whose InputBox holds inputs before the scan start block",
	}
}

// requireRefusalFields checks the fields of a refusal line, in any order.
func requireRefusalFields(t testing.TB, line, application string, chain earlierInputsChain) {
	t.Helper()
	for _, field := range []struct{ key, value string }{
		{"application=", regexp.QuoteMeta(application)},
		{"address=", `(?i:` + regexp.QuoteMeta(chain.application.Hex()) + `)`},
		{"inputbox_address=", `(?i:` + regexp.QuoteMeta(chain.inputBox.Hex()) + `)`},
		{"inputbox_block=", strconv.FormatUint(chain.inputBoxBlock, 10)},
		{"application_deployment_block=", strconv.FormatUint(chain.deploymentBlock, 10)},
		{"scan_start_block=", strconv.FormatUint(chain.scanStartBlock, 10)},
		{"inputs_before_scan_start=", strconv.FormatUint(chain.inputsBefore, 10)},
	} {
		require.Regexp(t, `(^|\s)`+regexp.QuoteMeta(field.key)+field.value+`(\s|$)`, line,
			"field %s of the refusal line", field.key)
	}
}

// failedStatusWarnLog matches the line of appstatus.SetFailed for the
// application.
func failedStatusWarnLog(application string) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(`\bmarking application as failed \(recoverable\) service=evm-reader application=` +
			regexp.QuoteMeta(application) + `(\s|$)`),
		Level:    LevelWarn,
		Required: true,
		Reason:   "the EVM Reader stores FAILED for the refused application",
	}
}

// requireRefusalText checks a refusal text for the operator: the message of
// app register and the stored reason. Each names the InputBox, the count of
// the inputs before the scan start block, the blocks, and that the node does
// not support the application.
func requireRefusalText(t testing.TB, what, text string, chain earlierInputsChain) {
	t.Helper()
	for _, want := range []struct{ name, pattern string }{
		{"the InputBox", `(?i)` + regexp.QuoteMeta(chain.inputBox.Hex())},
		{"the input count", `\b` + strconv.FormatUint(chain.inputsBefore, 10) + `\b`},
		{"the scan start block", `\b` + strconv.FormatUint(chain.scanStartBlock, 10) + `\b`},
		{"the application deployment block", `\b` + strconv.FormatUint(chain.deploymentBlock, 10) + `\b`},
		{"that the node does not support the application", `(?i)unsupported|not support`},
	} {
		require.Regexp(t, want.pattern, text, "%s must name %s", what, want.name)
	}
}
