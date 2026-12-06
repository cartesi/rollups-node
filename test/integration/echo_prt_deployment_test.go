// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/cartesistatetransition"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
)

func (s *EchoPrtSuite) TestEchoPrtDeploymentPins() {
	r := s.Require()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	rawConfig, _, _, err := repo.LoadNodeConfigRaw(s.ctx, prt.PrtConfigKey)
	r.NoError(err)
	var prtConfig config.PersistentSubmitterConfig
	r.NoError(json.Unmarshal(rawConfig, &prtConfig))
	r.True(prtConfig.ClaimSubmissionEnabled)
	signer := prtConfig.ResolvedSignerAddress
	r.NotEqual(common.Address{}, signer)

	blockedThrough := s.checkPrtTransientJoinLink(repo, prtConfig.DefaultBlock, signer)
	tournament := s.waitForRecoveryFixtureCommitment(repo, prtConfig.DefaultBlock, 0)
	app, err := repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	r.Equal(model.ApplicationStatus_OK, app.Status)
	epoch, err := repo.GetEpoch(s.ctx, s.appName, 0)
	r.NoError(err)
	r.NotNil(epoch)
	r.NotNil(epoch.Commitment)
	application, err := iapplication.NewIApplication(app.IApplicationAddress, s.ethClient)
	r.NoError(err)
	deployment, err := application.GetDeploymentBlockNumber(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Equal(deployment.Uint64(), epoch.FirstBlock, "epoch 0 must start at the application deployment block")
	commitment, err := repo.GetCommitment(s.ctx, s.appName, 0, tournament.Address.Hex(), epoch.Commitment.Hex())
	r.NoError(err)
	r.NotNil(commitment)
	r.Equal(signer, commitment.SubmitterAddress)
	r.Greater(commitment.BlockNumber, blockedThrough, "the first join must land after the temporary link fault clears")
	opts := &bind.CallOpts{Context: s.ctx, BlockNumber: new(big.Int).SetUint64(commitment.BlockNumber)}
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	factoryAddress, err := consensus.GetTournamentFactory(opts)
	r.NoError(err)
	tournamentFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	transitionAddress, err := tournamentFactory.StateTransition(opts)
	r.NoError(err)
	transition, err := cartesistatetransition.NewCartesiStateTransition(transitionAddress, s.ethClient)
	r.NoError(err)
	marchID, err := transition.CMMARCHID(opts)
	r.NoError(err)
	r.Equal(model.CartesiMachineMarchID, marchID)
	pristine, err := transition.UARCHPRISTINESTATEHASH(opts)
	r.NoError(err)
	r.Equal(model.UarchPristineStateHash(), common.Hash(pristine))
	levels, err := tournamentFactory.TournamentLevelCount(opts)
	r.NoError(err)
	r.Equal(model.TournamentLevelCount, levels)
	for level := uint64(0); level < levels; level++ {
		parameters, readErr := tournamentFactory.TournamentParameters(opts, level)
		r.NoError(readErr)
		stride, height, geometryErr := canonicalPRTTestLayout.TournamentLevelGeometry(level)
		r.NoError(geometryErr)
		r.Equal(levels, parameters.Levels)
		r.Equal(stride, parameters.Log2step)
		r.Equal(height, parameters.Height)
	}
	root, err := itournament.NewITournament(tournament.Address, s.ethClient)
	r.NoError(err)
	bond, err := root.BondValue(opts)
	r.NoError(err)
	r.Positive(bond.Sign())
	s.T().Logf("root %s bondValue=%s", tournament.Address, bond)
	events, err := root.FilterCommitmentJoined(&bind.FilterOpts{
		Context: s.ctx, Start: commitment.BlockNumber, End: &commitment.BlockNumber,
	}, [][32]byte{commitment.Commitment}, []common.Address{commitment.SubmitterAddress})
	r.NoError(err)
	defer func() { r.NoError(events.Close()) }()
	r.True(events.Next(), "the node must emit its own CommitmentJoined")
	joined := events.Event
	r.False(events.Next(), "the node must join this root once")
	r.NoError(events.Error())
	r.Equal(commitment.Commitment, common.Hash(joined.Commitment))
	r.Equal(commitment.FinalStateHash, common.Hash(joined.FinalStateHash))
	r.Equal(commitment.TxHash, joined.Raw.TxHash)
	r.Equal(commitment.LogIndex, uint64(joined.Raw.Index))
	s.requirePrtEventReceipt(joined.Raw)
	tx, pending, err := s.ethClient.TransactionByHash(s.ctx, joined.Raw.TxHash)
	r.NoError(err)
	r.False(pending)
	r.Equal(&tournament.Address, tx.To())
	r.Zero(tx.Value().Cmp(bond), "the node must pay exactly bondValue")
	contractABI, err := itournament.ITournamentMetaData.GetAbi()
	r.NoError(err)
	r.True(bytes.HasPrefix(tx.Data(), contractABI.Methods["joinTournament"].ID))
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	r.NoError(err)
	r.Equal(commitment.SubmitterAddress, sender)
	app, err = repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	r.Equal(model.ApplicationStatus_OK, app.Status, "compatible deployment must remain healthy")

	defer timed(s.T(), "runtime verification and NodeInfo assertions")()

	client := runtimeValidationRPCClient()
	projected, err := readRuntimeValidationApplication(s.ctx, client, s.appName)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, projected.Status)
	r.Equal(app.IConsensusAddress, projected.ConsensusAddress)
	r.JSONEq("null", string(projected.Verification.Registration), "a healthy registration has an explicit null verification")
	var verified *model.ApplicationVerification
	r.NoError(json.Unmarshal(projected.Verification.DisputeDeployment, &verified))
	r.NotNil(verified)
	r.Equal(model.VerificationVerified, verified.Result)
	r.Nil(verified.Cause)
	r.Positive(uint64(verified.Block))

	output, err := readApplicationStatus(s.ctx, s.appName)
	r.NoError(err)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	r.Equal("OK", firstStatusLine(output))
	r.Contains(lines, "Registration verification: unavailable")
	r.Regexp(`(?m)^Dispute deployment verification: VERIFIED at block 0x[0-9a-f]+$`, output)

	info := requireRuntimeValidationStartupVersion(s.ctx, s.T(), client)
	measured := info.AdvancerMachineIdentity
	r.NotNil(measured)
	r.Equal(marchID, uint64(measured.MarchID), "NodeInfo must report the MARCHID read from the deployed step contract")
	r.Equal(common.Hash(pristine), measured.PristineHash, "NodeInfo must report the pristine hash read from the deployed step contract")
	r.Equal(*info.EmulatorVersion, measured.EmulatorVersion)
}

func (s *EchoPrtSuite) checkPrtTransientJoinLink(repo repository.Repository, policy model.DefaultBlock, signer common.Address) uint64 {
	s.T().Helper()
	r := s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	s.T().Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.NoError(anvilRPC(ctx, "evm_setIntervalMining", 1))
	})
	setAnvilIntervalMining(ctx, s.T(), 0)
	setAnvilAutomine(ctx, s.T(), true)

	// Deploy without registration so the node cannot send before the fault is in place.
	name := uniqueAppName("echo-prt-deployment")
	dapp := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	appHex, daveHex, err := deployApplicationWithConsensus(ctx, name, dapp, prtFlag, "--salt", uniqueSalt(), "--register=false")
	r.NoError(err)
	appAddress, daveAddress := common.HexToAddress(appHex), common.HexToAddress(daveHex)
	restore := s.installPrtJoinLinkFault(ctx, appAddress, signer)
	r.NoError(anvilMine(ctx, 1))
	installedAt, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, installedAt))

	var tag rpc.BlockNumber
	r.NoError(tag.UnmarshalJSON([]byte(fmt.Sprintf("%q", policy.Tag()))))
	policyBlock := func() uint64 {
		head, err := s.ethClient.HeaderByNumber(ctx, big.NewInt(tag.Int64()))
		r.NoError(err)
		return head.Number.Uint64()
	}
	initialBlock := policyBlock()
	latest, err := s.ethClient.HeaderByNumber(ctx, nil)
	r.NoError(err)
	app, err := iapplication.NewIApplication(appAddress, s.ethClient)
	r.NoError(err)
	opts := &bind.CallOpts{Context: ctx, BlockHash: latest.Hash()}
	foreclosed, err := app.IsForeclosed(opts)
	r.NoError(err)
	r.False(foreclosed, "the observer's call must retain the original state")
	opts.From = signer
	_, err = app.IsForeclosed(opts)
	r.ErrorContains(err, "execution reverted")
	bound, err := app.GetOutputsMerkleRootValidator(opts)
	r.NoError(err)
	r.Equal(daveAddress, bound, "the fault must leave other selectors available to the signer")

	_, err = runCLI(ctx, "app", "register", "-n", name, "-a", appHex, "-t", dapp, prtFlag)
	r.NoError(err)
	s.appName = name
	rootAddress, closeBlock := prtProtectionEnd(ctx, s.T(), s.ethClient, daveAddress, 0)
	s.waitForPrtJoinLinkRefusal(ctx, appAddress, rootAddress, latest.Number.Uint64(), s.logStart)
	client := runtimeValidationRPCClient()
	checked, err := readRuntimeValidationApplication(ctx, client, name)
	r.NoError(err)
	var before *model.ApplicationVerification
	r.NoError(json.Unmarshal(checked.Verification.DisputeDeployment, &before))
	r.NotNil(before)
	r.Equal(model.VerificationVerified, before.Result)
	r.Nil(before.Cause)
	r.Equal(initialBlock, uint64(before.Block), "the first verification uses the held observation block")

	observeThrough := func(block uint64) {
		r.NoError(advancePrtFixturePolicyThrough(ctx, s.ethClient, policy, block))
		r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
			root, err := repo.GetTournament(ctx, name, rootAddress.Hex())
			return root != nil && root.Snapshot.AsOfBlock >= block, err
		}), "the PRT observer must process policy block %d while the join fault remains active", block)
	}

	// A recheck at the initial block could leave the public record unchanged.
	// Wait for a new refusal after the observer has processed a later block.
	observeThrough(initialBlock + 1)
	nextLatest, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.Greater(nextLatest, latest.Number.Uint64())
	s.waitForPrtJoinLinkRefusal(ctx, appAddress, rootAddress, nextLatest, time.Now())

	// A root snapshot at the following policy block proves the observer passed
	// through deployment checking after the second refusal.
	observeThrough(policyBlock() + 1)
	after, err := readRuntimeValidationApplication(ctx, client, name)
	r.NoError(err)
	var stillVerified *model.ApplicationVerification
	r.NoError(json.Unmarshal(after.Verification.DisputeDeployment, &stillVerified))
	r.NotNil(stillVerified)
	r.Equal(before.Block, stillVerified.Block, "a sender-only refusal must leave the public verification block unchanged")
	r.Equal(model.VerificationVerified, stillVerified.Result)
	r.Nil(stillVerified.Cause)
	r.Equal(model.ApplicationStatus_OK, after.Status)
	r.JSONEq("null", string(after.Verification.Registration))

	root, err := itournament.NewITournament(rootAddress, s.ethClient)
	r.NoError(err)
	joined, err := root.GetCommitmentJoinedCount(&bind.CallOpts{Context: ctx})
	r.NoError(err)
	r.Zero(joined.Sign(), "no commitment may join the root while the fault is active")
	blockedThrough, err := s.ethClient.BlockNumber(ctx)
	r.NoError(err)
	r.Less(blockedThrough+1, closeBlock, "the signer must still have time to join when the fault clears")
	r.NoError(restore(ctx))
	r.NoError(anvilMine(ctx, 1))
	return blockedThrough
}

// waitForPrtJoinLinkRefusal checks a planning warning at the action block latest.
// Link validation fails before the planner verifies the root clock.
func (s *EchoPrtSuite) waitForPrtJoinLinkRefusal(
	ctx context.Context, app, root common.Address, latest uint64, since time.Time,
) {
	s.T().Helper()
	expected := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(
			`(?i)PRT cannot join tournament; this node cannot defend this epoch .*service=prt application=%s address=%s `+
				`epoch=0 tournament=%s block=%d deadline=unknown reason="execution reverted(?:[^"]*)"`,
			regexp.QuoteMeta(s.appName), regexp.QuoteMeta(app.Hex()), regexp.QuoteMeta(root.Hex()), latest)),
		Level: LevelWarn, Required: true,
		Reason: "the fresh join planner encountered the selective getter revert at this latest block",
	}
	s.SetExpectedLogs(s.T(), append(s.expectedLogs, expected)...)
	s.Require().NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(since, time.Now(), []ExpectedLog{expected})
		return err == nil && matches[0] > 0, err
	}), "the signer-specific revert must refuse the planned root join at block %d", latest)
}

func (s *EchoPrtSuite) installPrtJoinLinkFault(ctx context.Context, app, signer common.Address) func(context.Context) error {
	s.T().Helper()
	r := s.Require()
	original, err := s.ethClient.CodeAt(ctx, app, nil)
	r.NoError(err)
	r.NotEmpty(original)
	implementation := common.BytesToAddress(crypto.Keccak256([]byte("PRT join link test implementation"), app.Bytes()))
	code, err := s.ethClient.CodeAt(ctx, implementation, nil)
	r.NoError(err)
	r.Empty(code)
	abi, err := iapplication.IApplicationMetaData.GetAbi()
	r.NoError(err)
	wrapper := fmt.Sprintf(
		"0x60003560e01c63%x143373%x1416605d57"+ // Match the selector and caller, then jump to REVERT at 0x5d.
			"3660006000376000600036600073%x5af4"+ // DELEGATECALL keeps the original caller and application storage.
			"3d600060003e6058573d6000fd5b3d6000f35b60006000fd", // Return or propagate the revert bytes.
		abi.Methods["isForeclosed"].ID, signer.Bytes(), implementation.Bytes())
	restored := false
	restore := func(ctx context.Context) error {
		if restored {
			return nil
		}
		if err := anvilRPC(ctx, "anvil_setCode", app, hexutil.Encode(original)); err != nil {
			return err
		}
		restored = true
		return nil
	}
	s.T().Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.NoError(restore(ctx))
		s.NoError(anvilRPC(ctx, "anvil_setCode", implementation, "0x"))
	})
	r.NoError(anvilRPC(ctx, "anvil_setCode", implementation, hexutil.Encode(original)))
	r.NoError(anvilRPC(ctx, "anvil_setCode", app, wrapper))
	return restore
}

func requireRuntimeValidationStartupVersion(ctx context.Context, t testing.TB, client *jsonrpcclient.Client) api.NodeInfo {
	t.Helper()
	var response api.SingleResponse[api.NodeInfo]
	require.NoError(t, client.Call(ctx, "cartesi_getNodeInfo", nil, &response))
	const componentBase = 1000
	version := emulator.GetVersion()
	require.Positive(t, version)
	want := fmt.Sprintf("%d.%d.%d", version/(componentBase*componentBase), (version/componentBase)%componentBase, version%componentBase)
	require.Equal(t, &want, response.Data.EmulatorVersion, "NodeInfo must report the version of the linked emulator")
	return response.Data
}
