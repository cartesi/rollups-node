// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package integration

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/cartesi/rollups-node/internal/cli"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

const cliBinary = "cartesi-rollups-cli"

const (
	deployCommand = "deploy"
	jsonFlag      = "--json"
	prtFlag       = "--prt"
)

// The devnet funds these mnemonic accounts. Account 0 submits node claims;
// account 6 submits node PRT actions. Account 5 pays for ordinary test CLI
// transactions and relay calls, which the test driver runs sequentially.
const integrationCLIAccountIndex uint32 = 5

// cliCommandTimeout is the maximum time a single CLI command may run before
// being killed. This prevents a hanging command from consuming the entire
// suite timeout.
const cliCommandTimeout = 60 * time.Second

// uniqueSalt generates a random 32-byte hex salt for CREATE2 deployments,
// ensuring tests are idempotent when re-run against the same blockchain state.
func uniqueSalt() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("generate salt: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// uniqueAppName generates a unique application name by appending a random
// 8-char hex suffix. This avoids DB unique-constraint violations when tests
// are re-run against the same postgres without a schema reset.
func uniqueAppName(prefix string) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("generate app name suffix: %v", err))
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

// CLI execution helpers.

func envOrDefault(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

// Match make env and development Compose defaults, preserving explicit policy
// selection. Many tests stop the Anvil mining, so the block age checks of the
// EVM Reader are off; a test of those checks sets its own limits. Per-fixture
// environment overrides are appended after this value.
func developmentDeliveryEnv() []string {
	return []string{
		config.BLOCKCHAIN_DEFAULT_BLOCK + "=" + envOrDefault(config.BLOCKCHAIN_DEFAULT_BLOCK, "latest"),
		config.EVM_READER_LATEST_BLOCK_MAX_AGE + "=0",
		config.EVM_READER_FINALIZED_BLOCK_MAX_AGE + "=0",
	}
}

// cliError wraps a CLI execution failure, preserving the exit code for
// error discrimination in poll helpers.
type cliError struct {
	Args     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *cliError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("cli %v failed (exit %d): %s", e.Args, e.ExitCode, e.Stderr)
	}
	return fmt.Sprintf("cli %v failed: %v", e.Args, e.Err)
}

func (e *cliError) Unwrap() error { return e.Err }

// isCLIExitError returns true if the error is a CLI command that exited
// with a non-zero code (as opposed to a context cancellation, JSON parse
// failure, or other structural error). Poll helpers use this to distinguish
// "not found yet" from genuine failures.
func isCLIExitError(err error) bool {
	var ce *cliError
	return errors.As(err, &ce)
}

// runCLI executes the CLI binary with the given arguments and returns stdout.
// Each command is given an independent timeout (cliCommandTimeout) to prevent
// a single hanging call from consuming the entire suite timeout.
func runCLI(ctx context.Context, args ...string) (string, error) {
	return runCLIWithEnv(ctx, nil, args...)
}

// runCLIWithEnv keeps the test driver's transactions separate from node
// transactions. Overrides are applied last so tests can select a guardian,
// depositor, or other actor. The node's environment is never changed.
func runCLIWithEnv(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, cliCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, cliBinary, args...)
	cmd.Env = append(os.Environ(),
		"CARTESI_AUTH_KIND=mnemonic",
		"CARTESI_AUTH_MNEMONIC="+ethutil.FoundryMnemonic,
		fmt.Sprintf("CARTESI_AUTH_MNEMONIC_ACCOUNT_INDEX=%d", integrationCLIAccountIndex),
	)
	cmd.Env = append(append(append(cmd.Env, nodeAPIURLEnv()...), developmentDeliveryEnv()...), extraEnv...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), &cliError{
				Args:     args,
				ExitCode: exitErr.ExitCode(),
				Stderr:   string(exitErr.Stderr),
				Err:      err,
			}
		}
		return string(out), fmt.Errorf("cli %v failed: %w", args, err)
	}
	return string(out), nil
}

// deployApplication deploys a self-hosted application using the CLI and returns
// the application address from the JSON output.
// Extra CLI flags (e.g., "--salt", value, "--prt") can be appended via extraArgs.
func deployApplication(ctx context.Context, appName, dappPath string, extraArgs ...string) (string, error) {
	address, _, err := deployApplicationWithConsensus(ctx, appName, dappPath, extraArgs...)
	return address, err
}

// deployApplicationWithConsensus also returns the consensus address.
func deployApplicationWithConsensus(
	ctx context.Context,
	appName, dappPath string,
	extraArgs ...string,
) (string, string, error) {
	args, err := applicationDeployArgs(appName, dappPath, extraArgs...)
	if err != nil {
		return "", "", err
	}
	out, err := runCLI(ctx, args...)
	if err != nil {
		return "", "", fmt.Errorf("deploy: %w", err)
	}

	var app struct {
		IApplicationAddress string `json:"iapplication_address"`
		IConsensusAddress   string `json:"iconsensus_address"`
	}
	if err := json.Unmarshal([]byte(out), &app); err != nil {
		return "", "", fmt.Errorf("parse deploy output: %w", err)
	}
	if app.IApplicationAddress == "" || app.IConsensusAddress == "" {
		return "", "", fmt.Errorf("deploy output missing addresses: %s", out)
	}
	return app.IApplicationAddress, app.IConsensusAddress, nil
}

// applicationDeployArgs returns the CLI arguments that deploy an application.
// The Authority owner remains the devnet Claimer (account 0), not the test
// payer. Explicit owner flags in extraArgs take precedence over this fixture
// default.
func applicationDeployArgs(appName, dappPath string, extraArgs ...string) ([]string, error) {
	key, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, 0)
	if err != nil {
		return nil, fmt.Errorf("derive devnet Authority owner: %w", err)
	}
	return slices.Concat([]string{deployCommand, "application", appName, dappPath, jsonFlag,
		"--authority-owner", crypto.PubkeyToAddress(key.PublicKey).Hex()}, extraArgs), nil
}

// disableApplication sets the application status to disabled so the node
// stops processing it. Call this from TearDownTest (or equivalent per-test
// teardown) to prevent a finished test's application from generating errors.
func disableApplication(ctx context.Context, appName string) error {
	_, err := runCLI(ctx, "app", "status", appName, "disabled", "--yes")
	if err != nil {
		return fmt.Errorf("disable %s: %w", appName, err)
	}
	return nil
}

// inspectResult holds the parsed output of the inspect CLI command.
type inspectResult struct {
	Status              string `json:"status"`
	ProcessedInputCount int    `json:"processed_input_count"`
	Reports             []struct {
		Payload string `json:"payload"`
	} `json:"reports"`
}

// inspectApplication sends an inspect request and returns the parsed result.
func inspectApplication(ctx context.Context, appName, payload string) (*inspectResult, error) {
	out, err := runCLI(ctx, "inspect", appName, payload)
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", appName, err)
	}
	var result inspectResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, fmt.Errorf("parse inspect output: %w", err)
	}
	return &result, nil
}

// sendInput sends a payload to the application and returns (inputIndex, blockNumber).
func sendInput(ctx context.Context, appName string, payload string) (uint64, uint64, error) {
	out, err := runCLI(ctx, "send", appName, payload, "--yes", jsonFlag)
	if err != nil {
		return 0, 0, fmt.Errorf("send: %w", err)
	}
	var result cli.SendResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return 0, 0, fmt.Errorf("parse send output: %w", err)
	}
	inputIndex, err := hexutil.DecodeUint64(result.InputIndex)
	if err != nil {
		return 0, 0, fmt.Errorf("parse input_index %q: %w", result.InputIndex, err)
	}
	blockNumber, err := hexutil.DecodeUint64(result.BlockNumber)
	if err != nil {
		return 0, 0, fmt.Errorf("parse block_number %q: %w", result.BlockNumber, err)
	}
	return inputIndex, blockNumber, nil
}

const cliReadCommand = "read"

// readOutputs lists all outputs for the application.
func readOutputs(ctx context.Context, appName string, args ...string) (*api.ListResponse[api.DecodedOutput], error) {
	out, err := runCLI(ctx, append([]string{cliReadCommand, "outputs", appName}, args...)...)
	if err != nil {
		return nil, err
	}
	var resp api.ListResponse[api.DecodedOutput]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse outputs: %w", err)
	}
	return &resp, nil
}

// readOutput reads a single output by index.
func readOutput(ctx context.Context, appName string, index uint64, args ...string) (*api.DecodedOutput, error) {
	out, err := runCLI(ctx, append([]string{cliReadCommand, "outputs", appName, strconv.FormatUint(index, 10)}, args...)...)
	if err != nil {
		return nil, err
	}
	var resp api.SingleResponse[api.DecodedOutput]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse output: %w", err)
	}
	return &resp.Data, nil
}

// readReports lists all reports for the application.
func readReports(ctx context.Context, appName string, args ...string) (*api.ListResponse[model.Report], error) {
	cliArgs := append([]string{"read", "reports", appName}, args...)
	out, err := runCLI(ctx, cliArgs...)
	if err != nil {
		return nil, err
	}
	var resp api.ListResponse[model.Report]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse reports: %w", err)
	}
	return &resp, nil
}

func readReport(ctx context.Context, appName string, index uint64, args ...string) (*model.Report, error) {
	cliArgs := append([]string{"read", "reports", appName, strconv.FormatUint(index, 10)}, args...)
	out, err := runCLI(ctx, cliArgs...)
	if err != nil {
		return nil, err
	}
	var resp api.SingleResponse[model.Report]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse report: %w", err)
	}
	return &resp.Data, nil
}

// readEpoch reads a single epoch by index.
func readEpoch(ctx context.Context, appName string, epochIndex uint64) (*model.Epoch, error) {
	out, err := runCLI(ctx, "read", "epochs", appName, strconv.FormatUint(epochIndex, 10))
	if err != nil {
		return nil, err
	}
	var resp api.SingleResponse[model.Epoch]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse epoch: %w", err)
	}
	return &resp.Data, nil
}

// readInput reads a single input by index.
func readInput(ctx context.Context, appName string, inputIndex uint64) (*model.Input, error) {
	out, err := runCLI(ctx, "read", "inputs", appName, strconv.FormatUint(inputIndex, 10))
	if err != nil {
		return nil, err
	}
	var resp api.SingleResponse[model.Input]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse input: %w", err)
	}
	return &resp.Data, nil
}

// executeOutput executes a voucher on L1 via the CLI.
func executeOutput(ctx context.Context, appName string, index uint64) (string, error) {
	out, err := runCLI(ctx, "execute", appName, strconv.FormatUint(index, 10), "--yes", jsonFlag)
	if err != nil {
		return "", fmt.Errorf("execute: %w", err)
	}
	var result cli.TransactionResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return "", fmt.Errorf("parse execute output: %w", err)
	}
	return result.TransactionHash, nil
}

// validateOutput validates a notice on L1 via the CLI.
func validateOutput(ctx context.Context, appName string, index uint64) error {
	_, err := runCLI(ctx, "validate", appName, strconv.FormatUint(index, 10))
	return err
}

// readTournaments lists all tournaments for the application.
func readTournaments(
	ctx context.Context,
	appName string,
) (*api.ListResponse[model.Tournament], error) {
	out, err := runCLI(ctx, "read", "tournaments", appName)
	if err != nil {
		return nil, err
	}
	var resp api.ListResponse[model.Tournament]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse tournaments: %w", err)
	}
	return &resp, nil
}

// readCommitments lists all commitments for the application.
func readCommitments(
	ctx context.Context,
	appName string,
) (*api.ListResponse[model.Commitment], error) {
	out, err := runCLI(ctx, "read", "commitments", appName)
	if err != nil {
		return nil, err
	}
	var resp api.ListResponse[model.Commitment]
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		return nil, fmt.Errorf("parse commitments: %w", err)
	}
	return &resp, nil
}
