// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// These protocol constants come from the emulator's rollup-defines.h.
// The period and height below come from the deployed root descriptor.
const (
	cliOracleInputBits      = uint64(24)
	cliOracleMCycleBits     = uint64(48)
	cliOracleUarchCycleBits = uint64(20)
	cliOracleRootHeight     = uint64(54)
)

// cliEpochOptions changes the release CLI replay of one epoch.
// allowInvalidOutputsRoot first requires the release CLI to refuse the declared
// root with its default check (exit code 1 and the mismatch message). Then it
// replays the same inputs without that check.
type cliEpochOptions struct {
	rootLog2Step            uint64
	lastOutputProof         string
	terminalErrorBanner     string
	allowInvalidOutputsRoot bool
}

type cliEpochRun struct {
	root            common.Hash
	final           common.Hash
	storeDir        string
	lastOutputProof string
}

// The CLI shares the emulator collector with the node. Its unbundled tree,
// padding, chain inputs, epoch boundaries, and persistence provide the oracle.
// The fixtures include a terminal ending and its later input windows.
func TestPrtCommitmentMatchesMachineCLI(t *testing.T) {
	const exceptionCase = "exception"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })

	t.Run("echo_empty_and_second_epoch", func(t *testing.T) {
		path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
		name, _ := deployCLIOracleApplication(ctx, t, path)
		assertPrtCommitmentCLI(ctx, t, client, name, 0, path, cliEpochOptions{})
		for index, payload := range []string{"echo", strings.Repeat("a", 32), strings.Repeat("b", 65_000)} {
			input := sendCLIOracleInput(ctx, t, name, payload)
			require.Equal(t, uint64(index), input.Index)
			require.Equal(t, uint64(1), input.EpochIndex)
			require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
		}
		finalizePrtEpoch(ctx, t, require.New(t), client, name, 0)
		first := assertPrtCommitmentCLI(ctx, t, client, name, 1, path, cliEpochOptions{})
		assertCLIOracleMultipleSamples(ctx, t, name, 1, 2)
		require.NotEmpty(t, first.lastOutputProof, "the next epoch needs the cumulative outputs proof")
		input := sendCLIOracleInput(ctx, t, name, "next-epoch")
		require.Equal(t, uint64(3), input.Index)
		require.Equal(t, uint64(2), input.EpochIndex)
		require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
		finalizePrtEpoch(ctx, t, require.New(t), client, name, 1)
		assertPrtCommitmentCLI(ctx, t, client, name, 2, first.storeDir, cliEpochOptions{lastOutputProof: first.lastOutputProof})
	})

	t.Run("rejected_second_input", func(t *testing.T) {
		path := envOrDefault("CARTESI_TEST_REJECT_DAPP_PATH", "applications/reject-loop-dapp")
		name, _ := deployCLIOracleApplication(ctx, t, path)
		for index := range 3 {
			input := sendCLIOracleInput(ctx, t, name, fmt.Sprintf("reject-%d", index))
			require.Equal(t, uint64(index), input.Index)
			require.Equal(t, uint64(1), input.EpochIndex)
			status := model.InputCompletionStatus_Accepted
			if index == 1 {
				status = model.InputCompletionStatus_Rejected
			}
			require.Equal(t, status, input.Status)
		}
		finalizePrtEpoch(ctx, t, require.New(t), client, name, 0)
		assertPrtCommitmentCLI(ctx, t, client, name, 1, path, cliEpochOptions{})
	})
	t.Run("stop_epoch_with_later_inputs", func(t *testing.T) {
		logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist, terminalExecutionExpectedLog)
		for _, tc := range []struct {
			name                string
			dappPathEnv         string
			defaultDappPath     string
			terminalIndex       int
			terminalStatus      model.InputCompletionStatus
			terminalErrorBanner string
		}{
			{
				name: "halt", dappPathEnv: "CARTESI_TEST_HALT_DAPP_PATH", defaultDappPath: "applications/halt-loop-dapp",
				terminalIndex: 1, terminalStatus: model.InputCompletionStatus_MachineHalted,
			},
			{
				name: exceptionCase, dappPathEnv: "CARTESI_TEST_EXCEPTION_DAPP_PATH", defaultDappPath: "applications/exception-loop-dapp",
				terminalIndex: 1, terminalStatus: model.InputCompletionStatus_Exception,
				terminalErrorBanner: "cmio exception with payload:",
			},
			{
				name: "mcycle_overflow", dappPathEnv: "CARTESI_TEST_MCYCLE_OVERFLOW_DAPP_PATH",
				defaultDappPath: "applications/mcycle-overflow-dapp",
				terminalStatus:  model.InputCompletionStatus_Overflow, terminalErrorBanner: "Mcycle overflow",
			},
			{
				name: "unexpected_yield", dappPathEnv: "CARTESI_TEST_UNEXPECTED_YIELD_DAPP_PATH",
				defaultDappPath: "applications/unexpected-yield-dapp",
				terminalStatus:  model.InputCompletionStatus_UnexpectedYield, terminalErrorBanner: "Unexpected manual yield reason 9",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const laterInputCount = 2
				path := envOrDefault(tc.dappPathEnv, tc.defaultDappPath)
				name, consensus := deployCLIOracleApplication(ctx, t, path)
				var terminalHash common.Hash
				for index := range tc.terminalIndex + 1 + laterInputCount {
					input := sendCLIOracleInput(ctx, t, name, fmt.Sprintf("terminal-%d", index))
					require.Equal(t, uint64(index), input.Index)
					require.Equal(t, uint64(1), input.EpochIndex)
					switch {
					case index < tc.terminalIndex:
						require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
					case index == tc.terminalIndex:
						require.Equal(t, tc.terminalStatus, input.Status)
						require.NotNil(t, input.MachineHash)
						terminalHash = *input.MachineHash
					default:
						require.Equal(t, model.InputCompletionStatus_NotExecuted, input.Status)
						require.Equal(t, &terminalHash, input.MachineHash, "later input must retain the stop state")
					}
				}
				finalizePrtEpoch(ctx, t, require.New(t), client, name, 0)
				run := assertPrtCommitmentCLI(ctx, t, client, name, 1, path, cliEpochOptions{terminalErrorBanner: tc.terminalErrorBanner})
				require.Empty(t, run.lastOutputProof, "the CLI must not publish output proofs for the stopped epoch")
				assertStoppedPRTSettlementWithheld(ctx, t, client, &logs, name, consensus, run.root)
				epoch, err := readEpoch(ctx, name, 1)
				require.NoError(t, err)
				require.True(t, epoch.MachineStopped)
				require.False(t, epoch.Settles())
				require.Nil(t, epoch.AcceptedTransactionHash)
				require.Nil(t, epoch.StagedTransactionHash)
			})
		}
	})
}

// TestPrtDynamicTableMatchesMachineCLI compares the node and CLI commitments
// for two factory tables, including an epoch with a rejected input.
func TestPrtDynamicTableMatchesMachineCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist)
	t.Cleanup(func() { logs.CheckLogs(t) })

	for _, step := range []uint64{30, 29} {
		t.Run(fmt.Sprintf("root_log2step_%d", step), func(t *testing.T) {
			path := envOrDefault("CARTESI_TEST_REJECT_DAPP_PATH", "applications/reject-loop-dapp")
			const rulerHeight = 92
			factory := deployTestPRTFactory(ctx, t, client, []testTournamentLevel{
				{Log2Step: step, Height: rulerHeight - step}, {Height: step},
			})
			name, _ := deployCLIOracleApplication(ctx, t, path, testPRTFactoryFlag, factory.Hex())
			options := cliEpochOptions{rootLog2Step: step}
			assertPrtCommitmentCLI(ctx, t, client, name, 0, path, options)
			for index, payload := range []string{"before-reject", "rejected", strings.Repeat("b", 65_000)} {
				input := sendCLIOracleInput(ctx, t, name, payload)
				require.Equal(t, uint64(index), input.Index)
				require.Equal(t, uint64(1), input.EpochIndex)
				status := model.InputCompletionStatus_Accepted
				if index == 1 {
					status = model.InputCompletionStatus_Rejected
				}
				require.Equal(t, status, input.Status)
			}
			finalizePrtEpoch(ctx, t, require.New(t), client, name, 0)
			assertPrtCommitmentCLI(ctx, t, client, name, 1, path, options)
		})
	}
}

func assertStoppedPRTSettlementWithheld(
	ctx context.Context, t testing.TB, client *ethclient.Client, logs *LogChecker,
	name string, consensusAddress common.Address, commitment common.Hash,
) {
	t.Helper()
	const epochIndex = 1
	epoch, err := readEpoch(ctx, name, epochIndex)
	require.NoError(t, err)
	require.NotNil(t, epoch.TournamentAddress)

	log := ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta("condition=stop_epoch_won application=" + name + " ")),
		Level:   LevelError, Required: true, Reason: "the node observes the terminal winner after the root closes",
	}
	logs.SetExpectedLogs(t, append(logs.expectedLogs, log)...)

	consensus, err := idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	require.NoError(t, err)
	// The accepted genesis epoch is the positive control for the stage-event
	// query. It also proves the publisher can settle another epoch of this app.
	genesisStaged := prtEpochHasStage(ctx, t, consensus, 0)
	require.True(t, genesisStaged, "the healthy genesis epoch must have an on-chain stage")

	_, err = mineForTournamentTimeout(ctx, client, *epoch.TournamentAddress)
	require.NoError(t, err, "close the stopped epoch's root")
	waitForTournamentWinner(ctx, t, require.New(t), client, name, epochIndex)
	observeIORPublicationWindow(ctx, t, func(callCtx context.Context) {
		staging, readErr := consensus.CanStageTournamentResult(&bind.CallOpts{Context: callCtx})
		require.NoError(t, readErr)
		require.Equal(t, new(big.Int).SetUint64(epochIndex), staging.EpochNumber, "the stopped epoch must remain sealed")
		require.True(t, staging.IsFinished, "the check must run after the winner is determined")
		require.False(t, staging.IsTournamentFailed)
		require.Equal(t, commitment, common.Hash(staging.WinnerCommitment), "the uncontested CLI commitment must win")
		require.False(t, staging.IsTournamentResultStaged)
	})
	require.False(t, prtEpochHasStage(ctx, t, consensus, epochIndex), "no stage event for the stopped root")
}

func prtEpochHasStage(ctx context.Context, t testing.TB, consensus *idaveconsensus.IDaveConsensus, epoch uint64) bool {
	t.Helper()
	events, err := consensus.FilterEpochStaged(&bind.FilterOpts{Context: ctx}, []*big.Int{new(big.Int).SetUint64(epoch)})
	require.NoError(t, err)
	defer events.Close()
	hasStage := events.Next()
	require.NoError(t, events.Error())
	return hasStage
}

func deployCLIOracleApplication(ctx context.Context, t testing.TB, path string, extraArgs ...string) (string, common.Address) {
	t.Helper()
	name := uniqueAppName("cli-oracle")
	args := append([]string{terminalFixtureSaltFlag, uniqueSalt(), prtFlag}, extraArgs...)
	address, consensus, err := deployApplicationWithConsensus(ctx, name, path, args...)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		require.NoError(t, disableApplication(cleanupCtx, name))
	})
	require.NoError(t, anvilSetBalance(ctx, address, oneEtherWei))
	return name, common.HexToAddress(consensus)
}

func sendCLIOracleInput(ctx context.Context, t testing.TB, name, payload string) *model.Input {
	t.Helper()
	index, _, err := sendInput(ctx, name, payload)
	require.NoError(t, err)
	processCtx, cancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer cancel()
	input, err := waitForInputProcessed(processCtx, t, name, index)
	require.NoError(t, err)
	return input
}

func assertReloadedPrtCommitmentCLI(ctx context.Context, t testing.TB, client *ethclient.Client, name string) {
	t.Helper()
	first, err := readInput(ctx, name, 0)
	require.NoError(t, err)
	second, err := readInput(ctx, name, 1)
	require.NoError(t, err)
	require.Equal(t, first.EpochIndex, second.EpochIndex, "restart must not split the two inputs across epochs")
	require.Equal(t, uint64(1), first.EpochIndex)
	finalizePrtEpoch(ctx, t, require.New(t), client, name, 0)
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	assertPrtCommitmentCLI(ctx, t, client, name, first.EpochIndex, path, cliEpochOptions{})
	finalizePrtEpoch(ctx, t, require.New(t), client, name, first.EpochIndex)
}

func assertPrtCommitmentCLI(
	ctx context.Context, t testing.TB, client *ethclient.Client,
	name string, epochIndex uint64, loadPath string, options cliEpochOptions,
) cliEpochRun {
	t.Helper()
	waitForTournamentAndCommitment(ctx, t, require.New(t), name, epochIndex)
	epoch, err := readEpoch(ctx, name, epochIndex)
	require.NoError(t, err)
	require.NotNil(t, epoch.Commitment)
	require.NotNil(t, epoch.MachineHash)
	require.NotNil(t, epoch.TournamentAddress)
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, name)
	require.NoError(t, err)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, client)
	require.NoError(t, err)
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	opts := &bind.FilterOpts{Start: 0, End: &head, Context: ctx}
	seals, err := consensus.FilterEpochSealed(opts, []*big.Int{new(big.Int).SetUint64(epochIndex)})
	require.NoError(t, err)
	defer seals.Close()
	require.True(t, seals.Next(), "the chain must seal the epoch")
	seal := seals.Event
	require.False(t, seals.Next(), "the epoch must have exactly one seal")
	require.NoError(t, seals.Error())
	require.True(t, seal.InputIndexLowerBound.IsUint64())
	require.True(t, seal.InputIndexUpperBound.IsUint64())
	lower, upper := seal.InputIndexLowerBound.Uint64(), seal.InputIndexUpperBound.Uint64()
	require.LessOrEqual(t, lower, upper)
	require.Equal(t, lower, epoch.InputIndexLowerBound)
	require.Equal(t, upper, epoch.InputIndexUpperBound)
	require.Equal(t, seal.Tournament, *epoch.TournamentAddress)
	callOpts := &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(head)}
	tournament, err := itournament.NewITournament(seal.Tournament, client)
	require.NoError(t, err)
	descriptor, err := tournament.TournamentDescriptor(callOpts)
	require.NoError(t, err)
	require.Zero(t, descriptor.Level)
	require.Equal(t, seal.InitialMachineStateHash, descriptor.InitialHash)
	require.GreaterOrEqual(t, descriptor.Log2Stride, cliOracleUarchCycleBits)
	period := descriptor.Log2Stride - cliOracleUarchCycleBits
	require.LessOrEqual(t, period, cliOracleMCycleBits)
	if options.rootLog2Step != 0 {
		require.Equal(t, options.rootLog2Step, descriptor.Log2Stride)
	}
	require.Equal(t, cliOracleInputBits+cliOracleMCycleBits-period, descriptor.Height)
	inputBoxAddress, err := consensus.GetInputBox(callOpts)
	require.NoError(t, err)
	inputBox, err := iinputbox.NewIInputBox(inputBoxAddress, client)
	require.NoError(t, err)
	inputs := make([][]byte, 0, upper-lower)
	if lower != upper {
		indices := make([]*big.Int, 0, upper-lower)
		for index := lower; index < upper; index++ {
			indices = append(indices, new(big.Int).SetUint64(index))
		}
		events, err := inputBox.FilterInputAdded(opts, []common.Address{app.IApplicationAddress}, indices)
		require.NoError(t, err)
		defer events.Close()
		for events.Next() {
			event := events.Event
			require.True(t, event.Index.IsUint64(), "chain input index must fit uint64")
			require.Equal(t, lower+uint64(len(inputs)), event.Index.Uint64(),
				"chain inputs must be complete and ordered")
			input, err := readInput(ctx, name, event.Index.Uint64())
			require.NoError(t, err)
			require.Equal(t, epochIndex, input.EpochIndex)
			require.Equal(t, event.Input, input.RawData, "node ingestion must preserve the exact chain input")
			inputs = append(inputs, event.Input)
		}
		require.NoError(t, events.Error())
	}
	require.Equal(t, upper-lower, uint64(len(inputs)))
	if epochIndex == 0 {
		require.Zero(t, lower)
		require.Zero(t, upper, "deployment must seal an empty epoch zero")
	} else {
		require.NotEmpty(t, inputs, "the nonempty epoch comparison must exercise execution")
		lastInput, err := repo.GetLastInput(ctx, app.IApplicationAddress.Hex(), epochIndex)
		require.NoError(t, err)
		require.NotNil(t, lastInput)
		require.Equal(t, upper-1, lastInput.Index)
		require.Nil(t, lastInput.FinalBundleSiblingHashes, "the last input is padded")
	}
	run := runEpochCommitmentCLI(ctx, t, loadPath, options, period, inputs, common.Hash(descriptor.InitialHash))
	require.Equal(t, *epoch.Commitment, run.root, "unbundled CLI root must match the node commitment")
	require.Equal(t, *epoch.MachineHash, run.final, "CLI final hash must match the local final state")
	if epochIndex == 0 {
		if options.rootLog2Step == 0 {
			require.Equal(t, cliOracleRootHeight, descriptor.Height)
		}
		repeated := common.Hash(descriptor.InitialHash)
		for range descriptor.Height {
			repeated = crypto.Keccak256Hash(repeated[:], repeated[:])
		}
		require.Equal(t, repeated, run.root, "empty epoch root must match repeated Keccak over its height")
	}
	joined, err := tournament.FilterCommitmentJoined(opts, nil, nil)
	require.NoError(t, err)
	defer joined.Close()
	require.True(t, joined.Next(), "node must publish CommitmentJoined")
	event := joined.Event
	require.False(t, joined.Next(), "this fixture has only the node as a tournament participant")
	require.NoError(t, joined.Error())
	require.Equal(t, run.root, common.Hash(event.Commitment), "CLI root must also match the on-chain commitment")
	require.Equal(t, run.final, common.Hash(event.FinalStateHash), "the join must use the CLI final machine state")
	commitments, err := readCommitments(ctx, name)
	require.NoError(t, err)
	stored := findCommitmentForEpoch(commitments.Data, epochIndex)
	require.NotNil(t, stored)
	require.Equal(t, seal.Tournament, stored.TournamentAddress)
	require.Equal(t, event.Submitter, stored.SubmitterAddress)
	require.Equal(t, event.Raw.TxHash, stored.TxHash)
	require.Equal(t, uint64(event.Raw.Index), stored.LogIndex)
	require.Equal(t, run.root, stored.Commitment)
	return run
}

func runEpochCommitmentCLI(
	ctx context.Context, t testing.TB, loadPath string, options cliEpochOptions,
	period uint64, inputs [][]byte, initialHash common.Hash,
) cliEpochRun {
	t.Helper()
	dir := t.TempDir()
	loadPath, err := filepath.Abs(loadPath)
	require.NoError(t, err)
	for index, input := range inputs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("input-%d.bin", index)), input, 0o600))
	}
	advance := []string{"input_file_index_begin:0", "input_file_index_end:" + strconv.Itoa(len(inputs)),
		"format:json", "output_proof:output-%o-proof.json"}
	if len(inputs) != 0 {
		advance = append(advance, "input:"+filepath.Join(dir, "input-%i.bin"))
	}
	if options.lastOutputProof != "" {
		advance = append(advance, "last_output_proof:"+options.lastOutputProof)
	}
	if options.allowInvalidOutputsRoot {
		// Use the same input files and snapshot with the release CLI's default
		// check. Run locally so its intentional error leaves no remote process.
		strict := exec.CommandContext(ctx, "cartesi-machine", "--revert-mode=none", "--load="+loadPath, //nolint:gosec
			"--cmio-advance-state="+strings.Join(advance, ","))
		strict.Dir = t.TempDir()
		output, err := strict.CombinedOutput()
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr), "expected the default root check to fail, got %v: %s", err, output)
		require.Equal(t, 1, exitErr.ExitCode(), "%s", output)
		require.Contains(t, string(output), "outputs Merkle root mismatch at input 0")
		t.Logf("The release CLI rejected the declared root with its default check: %s", output)
		advance = append(advance, "check_outputs_merkle_root:false")
	}
	rootFile, initialFile := filepath.Join(dir, "root.bin"), filepath.Join(dir, "initial-hash.bin")
	finalFile := filepath.Join(dir, "final-hash.bin")
	storeDir := filepath.Join(dir, "stored-machine")
	args := []string{"--remote-spawn", "--remote-shutdown", "--load=" + loadPath,
		"--store=" + storeDir, "--initial-hash=" + initialFile, "--final-hash=" + finalFile,
		"--cmio-advance-state=" + strings.Join(advance, ","),
		"--mcycle-computation-hash=filename:" + rootFile + ",log2_mcycle_period:" + strconv.FormatUint(period, 10)}
	version, err := exec.CommandContext(ctx, "cartesi-machine", "--version").CombinedOutput()
	require.NoError(t, err, "%s", version)
	require.Regexp(t, `^cartesi-machine 0\.23\.0\r?\n`, string(version))
	pristine, err := emulator.GetUarchPristineHash()
	require.NoError(t, err)
	t.Logf("CLI version: %s; library version: %#x; pristine hash: %s", strings.TrimSpace(string(version)),
		emulator.GetVersion(), common.Hash(pristine).Hex())
	t.Logf("Unbundled CLI command: cartesi-machine %s", strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, "cartesi-machine", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	t.Logf("CLI output: %s", output)
	if options.terminalErrorBanner == "" {
		require.NoError(t, err)
	} else {
		// The CLI writes the padded root before exiting with code 1 for these terminal outcomes.
		var exitErr *exec.ExitError
		require.True(t, errors.As(err, &exitErr), "expected a terminal CLI exit, got %v", err)
		require.Equal(t, 1, exitErr.ExitCode())
		require.Contains(t, string(output), options.terminalErrorBanner)
	}
	readHash := func(filename string) common.Hash {
		data, err := os.ReadFile(filename)
		require.NoError(t, err)
		require.Len(t, data, common.HashLength)
		return common.BytesToHash(data)
	}
	require.Equal(t, initialHash, readHash(initialFile), "CLI must start from the chain descriptor's state")
	result := cliEpochRun{root: readHash(rootFile), final: readHash(finalFile), storeDir: storeDir}
	proofs, err := filepath.Glob(filepath.Join(dir, "output-*-proof.json"))
	require.NoError(t, err)
	var highest uint64
	for _, path := range proofs {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "output-"), "-proof.json")
		index, err := strconv.ParseUint(name, 10, 64)
		require.NoError(t, err)
		if result.lastOutputProof == "" || index > highest {
			highest, result.lastOutputProof = index, path
		}
	}
	return result
}

// Rows are inspected only for fixture coverage, never to calculate a root.
func assertCLIOracleMultipleSamples(ctx context.Context, t testing.TB, name string, epoch, input uint64) {
	t.Helper()
	require.Equal(t, uint64(6), canonicalPRTTestLayout.BundleHeight(), "the node must bundle 64 CLI samples per stored entry")
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, name)
	require.NoError(t, err)
	var cursor *uint64
	var sampled uint64
	var last model.EpochStateHash
	const pageSize = 1000
	for {
		rows, err := repo.ListEpochStateHashes(ctx, app.ID, epoch, cursor, pageSize)
		require.NoError(t, err)
		for _, row := range rows {
			last = row
			if row.InputIndex == input && row.Repetitions == 1 {
				sampled++
			}
		}
		if len(rows) < pageSize {
			break
		}
		index := last.Index
		cursor = &index
	}
	require.GreaterOrEqual(t, sampled, uint64(2), "the large input must exercise multiple periodic state-hash rows")
	require.Equal(t, input, last.InputIndex)
	require.Greater(t, last.Repetitions, uint64(1), "the last row must exercise stored padding")
}
