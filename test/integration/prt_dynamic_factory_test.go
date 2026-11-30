// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	_ "embed"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

// From testdata/TestTournamentParametersProvider.sol, with solc 0.8.30,
// no optimizer. Run from test/integration and add a trailing LF to each file.
//
//	solc --abi --bin testdata/TestTournamentParametersProvider.sol
//
// SHA-256 of the hex file: 2a5ce31079813c2dbf4e67904fe074b7082eca103f28f207eef46663e7069912.
//
//go:embed testdata/test_tournament_parameters_provider_abi.json
var testTournamentProviderABI string

//go:embed testdata/test_tournament_parameters_provider_bytecode.hex
var testTournamentProviderBytecode string

//go:embed testdata/multilevel_tournament_factory_constructor.json
var testTournamentFactoryABI string

//go:embed testdata/multilevel_tournament_factory_bytecode.hex
var testTournamentFactoryBytecode string

//go:embed testdata/dave_app_factory_constructor.json
var testDaveAppFactoryABI string

//go:embed testdata/dave_app_factory_bytecode.hex
var testDaveAppFactoryBytecode string

const testPRTFactoryFlag = "--prt-factory"

// testPRTResponseBlocks and testPRTCommitmentBlocks are the canonical devnet
// budgets: 5 minutes and 120 minutes of 12-second blocks. The devnet mines one
// block per second, so the windows are 12 times shorter in wall time.
const testPRTResponseBlocks, testPRTCommitmentBlocks = 25, 600

type testTournamentLevel struct {
	Log2Step uint64
	Height   uint64
}

func deployTestPRTFactory(
	ctx context.Context,
	t testing.TB,
	client *ethclient.Client,
	levels []testTournamentLevel,
) common.Address {
	t.Helper()
	// The deterministic addresses in the beta.1 devnet release manifest.
	const tournamentImpl = "0x91E90022F25Fbab1b39DA0Fc19bF463182c5f507"
	const stateTransitionImpl = "0xC53c5Eb75ea47A3b75cc7b9eD39C9769649aA99A"
	tournament := common.HexToAddress(tournamentImpl)
	stateTransition := common.HexToAddress(stateTransitionImpl)
	inputBox := inputBoxAddress(t)
	appFactoryAddress := os.Getenv("CARTESI_CONTRACTS_APPLICATION_FACTORY_ADDRESS")
	require.True(t, common.IsHexAddress(appFactoryAddress), "set the devnet ApplicationFactory address")
	appFactory := common.HexToAddress(appFactoryAddress)
	// The Keccak-256 hashes of accounts[address].code in state.json of the
	// beta.1 devnet tarball pinned in test/devnet/Dockerfile. The addresses
	// come from deployments/31337/<contract>.json in the same archive.
	for _, contract := range []struct {
		name     string
		address  common.Address
		codeHash string
	}{
		{"Tournament", tournament, "0x6f58321f5b10f766786a43b30ee2acfb0583f2686a4552f1bbff4544fe3eb118"},
		{"CartesiStateTransition", stateTransition, "0x3cd05ebe008d4772a46754facd26a9edaff0bd50a24de38a58bf916453b008a6"},
		{"InputBox", inputBox, "0xe820011264a35a18c47e2dcf49eb00face8bcc1b464d01f51aa4d8f6e1b0aa08"},
		{"ApplicationFactory", appFactory, "0xb6ea13d24ad77b6aac4f6141d097dcde70ec75ab3beefc2e1f16a76aee63ddc5"},
	} {
		code, err := client.CodeAt(ctx, contract.address, nil)
		require.NoError(t, err)
		require.Equal(t, common.HexToHash(contract.codeHash), crypto.Keccak256Hash(code),
			"%s at %s must have the pinned devnet runtime", contract.name, contract.address)
	}

	var maxAllowance uint64 = 700
	if len(levels) == 3 {
		maxAllowance = 1350
	}
	parameters := make([]imultileveltournamentfactory.TournamentParameters, len(levels))
	for i, level := range levels {
		parameters[i] = imultileveltournamentfactory.TournamentParameters{
			Levels: uint64(len(levels)), Log2step: level.Log2Step, Height: level.Height,
			ResponseBudget: testPRTResponseBlocks, CommitmentBudget: testPRTCommitmentBlocks, MaxAllowance: maxAllowance,
		}
	}
	deploy := func(name, rawABI, code string, args ...any) common.Address {
		t.Helper()
		parsed, err := abi.JSON(strings.NewReader(rawABI))
		require.NoError(t, err, "parse %s constructor", name)
		opts := transactorForMnemonicIndex(ctx, t, client, integrationCLIAccountIndex)
		address, tx, _, err := bind.DeployContract(opts, parsed, common.FromHex(strings.TrimSpace(code)), client, args...)
		require.NoError(t, err, "deploy %s", name)
		receiptCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		receipt := waitReceipt(receiptCtx, t, client, tx)
		require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status, "deploy %s", name)
		require.Equal(t, address, receipt.ContractAddress)
		return address
	}
	provider := deploy("tournament parameters provider", testTournamentProviderABI, testTournamentProviderBytecode, parameters)
	factoryAddress := deploy("MultiLevelTournamentFactory", testTournamentFactoryABI, testTournamentFactoryBytecode,
		tournament, provider, stateTransition)
	factory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	transition, err := factory.StateTransition(opts)
	require.NoError(t, err)
	require.Equal(t, stateTransition, transition)
	count, err := factory.TournamentLevelCount(opts)
	require.NoError(t, err)
	require.Equal(t, uint64(len(parameters)), count)
	for i, want := range parameters {
		actual, err := factory.TournamentParameters(opts, uint64(i))
		require.NoError(t, err)
		require.Equal(t, want, actual, "factory row %d", i)
	}
	return deploy("DaveAppFactory", testDaveAppFactoryABI, testDaveAppFactoryBytecode, inputBox, appFactory, factoryAddress)
}
