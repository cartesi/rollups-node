// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

func TestPrtDynamicTableRejectsUnsupportedDeployment(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the fixture controls the test-managed sending node and its log")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	policy, err := config.GetBlockchainDefaultBlock()
	require.NoError(t, err)
	dsn, err := config.GetDatabaseConnection()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	require.NoError(t, err)
	defer repo.Close()

	for _, tc := range []struct {
		cause  string
		levels []testTournamentLevel
		step   uint64
		remedy string
	}{
		{
			cause: "unsupported_tournament_table", step: 38,
			levels: []testTournamentLevel{{Log2Step: 44, Height: 48}, {Log2Step: 27, Height: 17}, {Height: 27}},
			remedy: "This node binary does not support the tournament table",
		},
		{
			cause: "registered_root_log2step_mismatch", step: 30,
			levels: []testTournamentLevel{{Log2Step: 29, Height: 63}, {Height: 29}},
			remedy: "Disable, remove, and register the application again with the CLI",
		},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			start := time.Now()
			path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
			prtFactory := deployTestPRTFactory(ctx, t, client, tc.levels)
			guardianIndex := uint32(passiveActorTwoIndex)
			withdrawalCfg, _ := withdrawalConfigForGuardian(t, guardianIndex)
			name := uniqueAppName("prt-refused-table")
			const withdrawalConfigFlag = "--withdrawal-config"
			flags := []string{prtFlag, testPRTFactoryFlag, prtFactory.Hex(),
				claimStagingPeriodFlag, "5", withdrawalConfigFlag, withdrawalCfg}
			if len(tc.levels) == 3 {
				args := append(append([]string{}, flags...), terminalFixtureSaltFlag, uniqueSalt())
				_, _, deployErr := deployApplicationWithConsensus(ctx, name, path, args...)
				require.ErrorContains(t, deployErr, "unsupported PRT tournament table")
			}
			args := append(append([]string{}, flags...), terminalFixtureSaltFlag, uniqueSalt(), "--register=false")
			appAddress, consensusAddress, err := deployApplicationWithConsensus(ctx, name, path, args...)
			require.NoError(t, err)
			if len(tc.levels) == 3 {
				require.ErrorContains(t, registerApplication(ctx, name, appAddress, path), "unsupported PRT tournament table")
			}
			app, dave := registerRefusedPRTApplication(ctx, t, client, repo, name, path,
				common.HexToAddress(appAddress), common.HexToAddress(consensusAddress), tc.step)
			t.Cleanup(func() {
				cleanupCtx, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				require.NoError(t, disableApplication(cleanupCtx, name))
			})
			startBlock, err := client.BlockNumber(ctx)
			require.NoError(t, err)
			require.NoError(t, advancePrtFixturePolicyThrough(ctx, client, policy, startBlock))
			require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
				state, err := repo.GetApplication(ctx, name)
				if err != nil || state == nil {
					return false, err
				}
				verification := state.Verification.DisputeDeployment
				return verification != nil && verification.Result == model.VerificationMismatch &&
					verification.Cause != nil && *verification.Cause == tc.cause, nil
			}))

			input, _, _ := sendInputThroughRelay(ctx, t, app.IApplicationAddress, "executes-despite-prt-mismatch")
			genesis, err := waitForEpochStatus(ctx, t, name, 0, model.EpochStatus_ClaimComputed)
			require.NoError(t, err)
			require.NotNil(t, genesis.TournamentAddress)
			require.NotNil(t, genesis.MachineHash)
			peer := transactorForMnemonicIndex(ctx, t, client, passiveActorOneIndex)
			require.NotEqual(t, app.IApplicationAddress, peer.From)
			require.NoError(t, anvilSetBalance(ctx, peer.From.Hex(), oneEtherWei))

			// The external actor stages and accepts an empty epoch. Its
			// membership proof uses the factory height, independent of
			// the node commitment computed from the wrong registered step.
			honest := joinRefusedPRTRoot(ctx, t, client, *genesis.TournamentAddress, peer, *genesis.MachineHash)
			staged, accepted := settleRefusedPRTGenesis(ctx, t, client, policy, dave, genesis, peer, honest)
			var observed *model.Epoch
			require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
				var readErr error
				observed, readErr = readEpoch(ctx, name, 0)
				// The EVM Reader can record the stage after the acceptance locator.
				return readErr == nil && observed != nil &&
					observed.StagedTransactionHash != nil && observed.AcceptedTransactionHash != nil, readErr
			}), "observe the external stage and acceptance locators")
			require.Equal(t, model.EpochStatus_ClaimComputed, observed.Status)
			require.Nil(t, observed.SubmittedAtBlock)
			require.Nil(t, observed.ChainMachineHash)
			require.Nil(t, observed.ChainOutputsRoot)
			require.False(t, observed.Foreclosed)
			require.False(t, observed.OutputsExecutable())
			require.Equal(t, &staged.TxHash, observed.StagedTransactionHash)
			require.Equal(t, &accepted.TxHash, observed.AcceptedTransactionHash)

			processed, err := waitForInputProcessed(ctx, t, name, input)
			require.NoError(t, err)
			require.Equal(t, model.InputCompletionStatus_Accepted, processed.Status)
			require.Equal(t, uint64(1), processed.EpochIndex)
			outputs, err := readOutputs(ctx, name)
			require.NoError(t, err)
			require.NotEmpty(t, outputs.Data, "local outputs remain readable")
			epoch, err := waitForEpochStatus(ctx, t, name, 1, model.EpochStatus_ClaimComputed)
			require.NoError(t, err)
			require.NotNil(t, epoch.TournamentAddress)
			require.NotNil(t, epoch.Commitment)
			require.NotNil(t, epoch.MachineHash)
			require.NotNil(t, epoch.CalculatedOutputsRoot)
			second := *epoch.TournamentAddress
			other := transactorForMnemonicIndex(ctx, t, client, guardianIndex)
			require.NoError(t, anvilSetBalance(ctx, other.From.Hex(), oneEtherWei))
			left := joinRefusedPRTRoot(ctx, t, client, second, peer, crypto.Keccak256Hash(epoch.MachineHash[:], []byte("peer")))
			right := joinRefusedPRTRoot(ctx, t, client, second, other, crypto.Keccak256Hash(epoch.MachineHash[:], []byte("other")))
			require.NotEqual(t, *epoch.Commitment, left)
			require.NotEqual(t, *epoch.Commitment, right)
			root, err := itournament.NewITournament(second, client)
			require.NoError(t, err)
			matches, err := root.GetMatchCreatedCount(&bind.CallOpts{Context: ctx})
			require.NoError(t, err)
			require.Equal(t, big.NewInt(1), matches)
			waitRefusedPRTObservation(ctx, t, client, name, second, policy, left, right)

			control, _ := deployCLIOracleApplication(ctx, t, path)
			waitForTournamentAndCommitment(ctx, t, require.New(t), control, 0)
			require.NoError(t, guardianForeclose(ctx, name, guardianIndex))
			head, err := client.BlockNumber(ctx)
			require.NoError(t, err)
			require.NoError(t, advancePrtFixturePolicyThrough(ctx, client, policy, head))
			require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
				state, err := repo.GetApplication(ctx, name)
				return err == nil && state != nil && state.ForecloseBlock != 0, err
			}), "the reader must record the external guardian's foreclosure")
			observed, err = readEpoch(ctx, name, 1)
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_ClaimComputed, observed.Status)
			require.Nil(t, observed.SubmittedAtBlock)
			require.Nil(t, observed.ChainOutputsRoot)
			require.False(t, observed.Foreclosed)
			require.False(t, observed.OutputsExecutable())
			signer := dynamicPRTSigner(ctx, t, client)
			requireNoRefusedPRTSends(ctx, t, client, signer, startBlock, head, app.IApplicationAddress,
				app.IConsensusAddress, *genesis.TournamentAddress, second)
			assertRefusedPRTLogs(ctx, t, start, name, app.IApplicationAddress, tc.cause, tc.remedy)
		})
	}

	t.Run("verified_rival_warning_control", func(t *testing.T) {
		var suite EchoPrtSuite
		suite.SetT(t)
		suite.ctx, suite.ethClient = ctx, client
		suite.StartLogCapture()
		suite.SetExpectedLogs(t, anvilBlockOutOfRangeAllowlist)
		t.Cleanup(func() { suite.CheckLogs(t) })
		// The established control holds the canonical join while the signer
		// cannot pay and requires the actual WARN at the A+G boundary.
		suite.checkRivalWarning(t, true, false)
	})
}

func registerRefusedPRTApplication(
	ctx context.Context, t testing.TB, client *ethclient.Client, repo repository.Repository,
	name, path string, appAddress, consensusAddress common.Address, step uint64,
) (*model.Application, *idaveconsensus.IDaveConsensus) {
	t.Helper()
	opts := &bind.CallOpts{Context: ctx}
	contract, err := iapplication.NewIApplication(appAddress, client)
	require.NoError(t, err)
	template, err := contract.GetTemplateHash(opts)
	require.NoError(t, err)
	withdrawal, err := contract.GetWithdrawalConfig(opts)
	require.NoError(t, err)
	dave, err := idaveconsensus.NewIDaveConsensus(consensusAddress, client)
	require.NoError(t, err)
	period, err := dave.GetClaimStagingPeriod(opts)
	require.NoError(t, err)
	inputBox, err := dave.GetInputBox(opts)
	require.NoError(t, err)
	inputBoxBlock, err := ethutil.GetInputBoxDeploymentBlock(ctx, client, inputBox)
	require.NoError(t, err)
	require.True(t, inputBoxBlock.IsUint64())
	require.Positive(t, inputBoxBlock.Uint64())
	require.True(t, period.IsUint64())
	app := &model.Application{
		Name: name, ConsensusType: model.Consensus_PRT, PRTRootLog2Step: &step, Enabled: true, Status: model.ApplicationStatus_OK,
		IApplicationAddress: appAddress, IConsensusAddress: consensusAddress, IInputBoxAddress: inputBox,
		IInputBoxBlock: inputBoxBlock.Uint64(),
		TemplateURI:    path, TemplateHash: common.Hash(template), ClaimStagingPeriod: period.Uint64(),
		WithdrawalConfig: model.WithdrawalConfig(withdrawal),
	}
	_, err = repo.CreateApplication(ctx, app, repository.ApplicationCreateOptions{})
	require.NoError(t, err, "a writer outside the CLI can register a wrong in-range step")
	return app, dave
}

func joinRefusedPRTRoot(
	ctx context.Context, t testing.TB, client *ethclient.Client, address common.Address, actor *bind.TransactOpts, final common.Hash,
) common.Hash {
	t.Helper()
	root, err := itournament.NewITournament(address, client)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	descriptor, err := root.TournamentDescriptor(opts)
	require.NoError(t, err)
	finalWithProof, err := newSparseDisputeCommitment(descriptor.Height, common.Hash(descriptor.InitialHash), final)
	require.NoError(t, err)
	left, right, err := finalWithProof.rightmostChildren(descriptor.Height)
	require.NoError(t, err)
	_, siblings, err := finalWithProof.proof(finalWithProof.leafCount() - 1)
	require.NoError(t, err)
	joiner := *actor
	joiner.Value, err = root.BondValue(opts)
	require.NoError(t, err)
	tx, err := root.JoinTournament(&joiner, final, siblings, left, right)
	require.NoError(t, err)
	require.Equal(t, types.ReceiptStatusSuccessful, waitReceipt(ctx, t, client, tx).Status)
	return crypto.Keccak256Hash(left[:], right[:])
}

func settleRefusedPRTGenesis(
	ctx context.Context, t testing.TB, client *ethclient.Client, policy model.DefaultBlock,
	dave *idaveconsensus.IDaveConsensus, epoch *model.Epoch, actor *bind.TransactOpts, winner common.Hash,
) (*types.Receipt, *types.Receipt) {
	t.Helper()
	_, err := mineForTournamentTimeout(ctx, client, *epoch.TournamentAddress)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}
	ready, err := dave.CanStageTournamentResult(opts)
	require.NoError(t, err)
	require.True(t, ready.EpochNumber.IsUint64())
	require.Equal(t, epoch.Index, ready.EpochNumber.Uint64())
	require.True(t, ready.IsFinished)
	require.False(t, ready.IsTournamentFailed)
	require.Equal(t, winner, common.Hash(ready.WinnerCommitment))
	tx, err := dave.StageTournamentResult(actor, ready.EpochNumber, iorDaveMachineProof(t, epoch))
	require.NoError(t, err)
	stage := waitReceipt(ctx, t, client, tx)
	require.Equal(t, types.ReceiptStatusSuccessful, stage.Status)

	period, err := dave.GetClaimStagingPeriod(opts)
	require.NoError(t, err)
	require.True(t, period.IsInt64())
	require.LessOrEqual(t, period.Int64(), int64(maxBlocksToMine))
	require.NoError(t, anvilMine(ctx, int(period.Int64())))
	tx, err = dave.AcceptStagedTournamentResult(actor, ready.EpochNumber)
	require.NoError(t, err)
	accepted := waitReceipt(ctx, t, client, tx)
	require.Equal(t, types.ReceiptStatusSuccessful, accepted.Status)
	require.NoError(t, advancePrtFixturePolicyThrough(ctx, client, policy, accepted.BlockNumber.Uint64()))
	return stage, accepted
}

func waitRefusedPRTObservation(
	ctx context.Context, t *testing.T, client *ethclient.Client, name string, root common.Address,
	policy model.DefaultBlock, left, right common.Hash,
) {
	t.Helper()
	require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		result, err := readCommitments(ctx, name)
		if err != nil {
			return false, err
		}
		var sawLeft, sawRight bool
		for _, row := range result.Data {
			if row.TournamentAddress == root {
				sawLeft = sawLeft || row.Commitment == left
				sawRight = sawRight || row.Commitment == right
			}
		}
		return sawLeft && sawRight, nil
	}), "passive observation must store both rival commitments")
	rpc := jsonrpcclient.NewClient(jsonrpcAPIURL())
	require.NoError(t, pollUntil(ctx, passiveObserverPoll, func() (bool, error) {
		var matches api.ListResponse[model.Match]
		if err := rpc.Call(ctx, "cartesi_listMatches", api.ListMatchesParams{Application: name}, &matches); err != nil {
			return false, err
		}
		for _, match := range matches.Data {
			if match.TournamentAddress == root && match.CommitmentOne == left && match.CommitmentTwo == right {
				return true, nil
			}
		}
		return false, nil
	}), "passive observation must store the match between the rival commitments")
	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	margin := head + testPRTResponseBlocks
	require.NoError(t, advancePrtFixturePolicyThrough(ctx, client, policy, margin))
	waitRivalWarningRootObservation(ctx, t, name, root, margin)
	require.NoError(t, advancePrtFixturePolicyThrough(ctx, client, policy, margin+1))
	waitRivalWarningRootObservation(ctx, t, name, root, margin+1)
	t.Logf("rival commitments observed before block %d, absence checked after block %d", head, margin+1)
}

func assertRefusedPRTLogs(
	ctx context.Context, t testing.TB, start time.Time, name string, address common.Address, cause, remedy string,
) {
	t.Helper()
	rpc := jsonrpcclient.NewClient(jsonrpcAPIURL())
	var response api.SingleResponse[struct {
		Verification model.ApplicationVerifications `json:"verification"`
		Status       model.ApplicationStatus        `json:"status"`
	}]
	require.NoError(t, rpc.Call(ctx, "cartesi_getApplication", api.GetApplicationParams{Application: name}, &response))
	require.NotNil(t, response.Data.Verification.DisputeDeployment)
	require.Equal(t, model.VerificationMismatch, response.Data.Verification.DisputeDeployment.Result)
	require.Equal(t, &cause, response.Data.Verification.DisputeDeployment.Cause)
	require.Equal(t, model.ApplicationStatus_OK, response.Data.Status)
	identity := regexp.QuoteMeta(" application=" + name + " ")
	stopEvidence := identity + ".*" + regexp.QuoteMeta("reason="+cause) + ".*" + regexp.QuoteMeta(remedy)
	// Gas estimation can refuse a transaction before it reaches the chain.
	logAddress := regexp.QuoteMeta(address.Hex())
	expected := []ExpectedLog{
		{Level: LevelError, Pattern: regexp.MustCompile("PRT deployment is incompatible.*" + stopEvidence)},
		{Level: LevelInfo, Pattern: regexp.MustCompile("condition=prt_different_final_state_joined" + identity)},
		{Level: LevelWarn, Pattern: regexp.MustCompile("condition=prt_rival_without_node_join" + identity)},
		{Level: LevelError, Pattern: regexp.MustCompile("PRT protection stopped.*" + stopEvidence)},
		// TestPRTHeldPublicationErrorsWarnWithBackoff in internal/prt pins both address formats.
		{Level: LevelWarn, Pattern: regexp.MustCompile(`(?i)PRT transaction could not publish.* address=` + logAddress + `\b`)},
		{Level: LevelWarn, Pattern: regexp.MustCompile(`(?i)PRT publication deferred.*PRT application ` + logAddress + `\b`)},
		anvilBlockOutOfRangeAllowlist,
	}
	unexpected, counts, err := readNodeLogMatches(start, time.Now(), expected)
	require.NoError(t, err)
	require.Positive(t, counts[0], "the ERROR must name the cause and the operator action")
	require.Zero(t, counts[1], "a mismatch cannot compare its commitment")
	require.Zero(t, counts[2], "no rival-without-join WARN even after the response budget")
	require.Positive(t, counts[3], "the protection stop must name the cause and the operator action")
	require.Zero(t, counts[4]+counts[5], "no PRT publication attempts (could not publish: %d, deferred: %d)", counts[4], counts[5])
	// Error logs can identify the application by name or by address.
	addressText := strings.ToLower(address.Hex())
	for _, line := range unexpected {
		if strings.Contains(line, name) || strings.Contains(strings.ToLower(line), addressText) {
			t.Errorf("unexpected error for the incompatible deployment: %s", line)
		}
	}
}

func requireNoRefusedPRTSends(
	ctx context.Context, t testing.TB, client *ethclient.Client, signer common.Address,
	start, end uint64, addresses ...common.Address,
) {
	t.Helper()
	target := make(map[common.Address]bool, len(addresses))
	for _, address := range addresses {
		target[address] = true
	}
	for height := start; height <= end; height++ {
		block, err := client.BlockByNumber(ctx, new(big.Int).SetUint64(height))
		require.NoError(t, err)
		for _, tx := range block.Transactions() {
			if tx.To() != nil && target[*tx.To()] {
				from, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
				require.NoError(t, err)
				require.NotEqual(t, signer, from, "node sent transaction %s to the incompatible deployment", tx.Hash())
			}
		}
	}
}
