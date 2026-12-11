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
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/cartesistatetransition"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/imultileveltournamentfactory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func (s *EchoPrtSuite) TestEchoPrtIncompatibleDeployment() {
	if !isNodeSelfManaged() {
		s.T().Skip("the fixture must restart the node while the incompatible application is disabled")
	}
	suiteCtx := s.ctx
	ctx, cancel := context.WithTimeout(suiteCtx, 3*time.Minute)
	s.ctx = ctx
	defer func() {
		s.ctx = suiteCtx
		cancel()
	}()
	r := s.Require()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	s.T().Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		r.NoError(anvilRPC(ctx, "evm_setAutomine", true))
		r.NoError(anvilRPC(ctx, "evm_setIntervalMining", 1))
		if sharedNode == nil {
			startSharedNode(s.T())
		}
	})
	setAnvilIntervalMining(s.ctx, s.T(), 0)
	setAnvilAutomine(s.ctx, s.T(), true)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	policyRaw, _, _, err := repo.LoadNodeConfigRaw(s.ctx, prt.PrtConfigKey)
	r.NoError(err)
	var prtConfig config.PersistentSubmitterConfig
	r.NoError(json.Unmarshal(policyRaw, &prtConfig))
	r.True(prtConfig.ClaimSubmissionEnabled)
	signer := prtConfig.ResolvedSignerAddress
	r.NotEqual(common.Address{}, signer)
	actor := transactorForMnemonicIndex(s.ctx, s.T(), s.ethClient, passiveActorOneIndex)
	r.NotEqual(signer, actor.From)
	r.NoError(anvilSetBalance(s.ctx, actor.From.Hex(), "0x3635c9adc5dea00000"))

	dapp := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	name := uniqueAppName("echo-prt-incompatible")
	appAddr, daveAddr, err := deployApplicationWithConsensus(s.ctx, name, dapp, prtFlag, "--salt", uniqueSalt(),
		claimStagingPeriodFlag, "5")
	r.NoError(err)
	s.appName = name
	appAddress, daveAddress := common.HexToAddress(appAddr), common.HexToAddress(daveAddr)
	dave, err := idaveconsensus.NewIDaveConsensus(daveAddress, s.ethClient)
	r.NoError(err)
	originalRoot := s.waitForRecoveryFixtureCommitment(repo, prtConfig.DefaultBlock, 0)
	// The status projection shows the submission one tick after the node stores
	// its locator. Capture the epoch after both, so that the later comparison
	// sees only what the incompatible window changes.
	var first *model.Epoch
	r.NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		first, err = repo.GetEpoch(s.ctx, name, 0)
		return first != nil && first.SubmittedAtBlock != nil && first.Status == model.EpochStatus_ClaimSubmitted, err
	}))
	r.NotNil(first.Commitment)
	own, err := repo.GetCommitment(s.ctx, name, 0, originalRoot.Address.Hex(), first.Commitment.Hex())
	r.NoError(err)
	r.NotNil(own)
	r.Equal(signer, own.SubmitterAddress)
	ownedJoin := s.requirePrtFixtureTransaction(own.TxHash, originalRoot.Address, signer)
	firstRoot, err := itournament.NewITournament(originalRoot.Address, s.ethClient)
	r.NoError(err)
	ownStanding, err := firstRoot.CommitmentStanding(&bind.CallOpts{Context: s.ctx}, *first.Commitment)
	r.NoError(err)
	r.True(ownStanding.Joined)
	r.Equal(signer, ownStanding.Claimer)
	firstDescriptor, err := firstRoot.TournamentDescriptor(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	bondValue, err := firstRoot.BondValue(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Positive(bondValue.Sign())
	r.Equal(bondValue, ownedJoin.Value())
	head, err := s.ethClient.BlockNumber(s.ctx)
	r.NoError(err)
	r.Less(head, firstDescriptor.StartInstant+firstDescriptor.Allowance, "the owned bond must still be in a live root")

	// The join above is outside the incompatible window. Keep B disabled
	// until the next input transaction anchors the isolated change at a block.
	r.NoError(disableApplication(s.ctx, name))
	stopSharedNode(s.T())
	startSharedNode(s.T())
	r.NoError(anvilMine(s.ctx, 1), "keep the mined join's historical state outside the code mutation")
	isolation := s.isolatePrtFactory(dave, daveAddress)
	inputIndex, start, _ := sendInputThroughRelay(s.ctx, s.T(), appAddress, "incompatible-prt-input")
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, prtConfig.DefaultBlock, start))
	s.requirePrtFixtureDeployment(appAddress, daveAddress, isolation.factory, isolation.step, isolation.pristine, start)
	s.requirePrtFixtureDeployment(appAddress, daveAddress, isolation.originalFactory, isolation.originalStep,
		model.UarchPristineStateHash(), own.BlockNumber)
	_, err = runCLI(s.ctx, "app", "status", name, "enabled", "--yes")
	r.NoError(err)
	r.NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		app, readErr := repo.GetApplication(s.ctx, name)
		if readErr != nil || app == nil {
			return false, readErr
		}
		verification := app.Verification.DisputeDeployment
		return verification != nil && verification.Result == model.VerificationMismatch &&
			verification.Cause != nil && *verification.Cause == "pristine_hash" && uint64(verification.Block) >= start, nil
	}), "the node must observe the incompatible deployment before the owned bond becomes recoverable")
	requirePrtProtectionLogs(s.ctx, s.T(), &s.LogChecker,
		prtIncompatibilityLog("PRT deployment is incompatible",
			name, appAddress, "", isolation.pristine),
		prtIncompatibilityLog("PRT protection stopped", name, appAddress, fmt.Sprintf(
			" epoch_index=0 root_tournament=%s .*commitment=%s ", originalRoot.Address.Hex(), first.Commitment.Hex()), isolation.pristine))

	firstAcceptance := s.settleIncompatiblePrtEpoch(repo, prtConfig.DefaultBlock, dave, daveAddress, first, actor)
	s.requirePrtFixtureSeal(repo, name, firstAcceptance, 1)
	requirePrtProtectionLogs(s.ctx, s.T(), &s.LogChecker, prtIncompatibilityLog(
		"PRT recoverable bond waits for a compatible deployment", name, appAddress, fmt.Sprintf(
			" epoch_index=0 root_tournament=%s bond_claimer=%s ", originalRoot.Address.Hex(), signer.Hex()), isolation.pristine))
	s.requirePrtBondStillRecoverable(firstRoot, signer)

	input, err := waitForInputProcessed(s.ctx, s.T(), name, inputIndex)
	r.NoError(err)
	r.Equal(uint64(1), input.EpochIndex)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	second, err := waitForEpochStatus(s.ctx, s.T(), name, 1, model.EpochStatus_ClaimComputed)
	r.NoError(err)
	r.True(second.HasCompleteStateProof())
	r.NotNil(second.TournamentAddress)
	secondAddress, closeBlock := prtProtectionEnd(s.ctx, s.T(), s.ethClient, daveAddress, 1)
	r.Equal(*second.TournamentAddress, secondAddress)
	requirePrtProtectionLogs(s.ctx, s.T(), &s.LogChecker, prtIncompatibleJoinClockLog(name, appAddress, 1, secondAddress,
		closeBlock, isolation.pristine))

	// Deploy the compatible control late enough that its own root stays open
	// while B's root finishes, with room for the control to join before B closes.
	head, err = s.ethClient.BlockNumber(s.ctx)
	r.NoError(err)
	const controlWindow uint64 = 160
	r.Less(head, closeBlock)
	if closeBlock-head > controlWindow {
		r.LessOrEqual(closeBlock-head, uint64(maxBlocksToMine))
		r.NoError(anvilMine(s.ctx, int(closeBlock-head-controlWindow))) //nolint:gosec // The gap is bounded by maxBlocksToMine.
	}
	control := uniqueAppName("echo-prt-compatible-control")
	controlApp, controlDave, err := deployApplicationWithConsensus(s.ctx, control, dapp, prtFlag, "--salt", uniqueSalt())
	r.NoError(err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		r.NoError(disableApplication(ctx, control))
	}()
	var sibling *model.Commitment
	r.NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		if _, finalityErr := advanceFixtureFinality(s.ctx, s.ethClient, prtConfig.DefaultBlock); finalityErr != nil {
			return false, finalityErr
		}
		epoch, readErr := repo.GetEpoch(s.ctx, control, 0)
		if readErr != nil || epoch == nil || epoch.TournamentAddress == nil || epoch.Commitment == nil {
			return false, readErr
		}
		sibling, readErr = repo.GetCommitment(s.ctx, control, 0, epoch.TournamentAddress.Hex(), epoch.Commitment.Hex())
		return sibling != nil, readErr
	}), "the compatible sibling must join in the same window")
	r.Less(sibling.BlockNumber, closeBlock)
	r.Greater(sibling.BlockNumber, second.LastBlock)
	r.Equal(signer, sibling.SubmitterAddress)
	join := s.requirePrtFixtureTransaction(sibling.TxHash, sibling.TournamentAddress, signer)
	rootABI, err := itournament.ITournamentMetaData.GetAbi()
	r.NoError(err)
	r.True(bytes.HasPrefix(join.Data(), rootABI.Methods["joinTournament"].ID))
	s.requirePrtFixtureDeployment(common.HexToAddress(controlApp), common.HexToAddress(controlDave), isolation.originalFactory,
		isolation.originalStep, model.UarchPristineStateHash(), sibling.BlockNumber)

	secondRoot, err := itournament.NewITournament(secondAddress, s.ethClient)
	r.NoError(err)
	standing, err := secondRoot.TournamentStanding(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.True(standing.AcceptsJoins, "B must still be able to join when the compatible sibling proves progress")
	joined, err := secondRoot.GetCommitmentJoinedCount(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Zero(joined.Sign(), "the node must leave B's eligible root empty before the external actor joins")
	joinForeclosureEvidence(s.ctx, s.T(), s.ethClient, actor, second, true)
	secondAcceptance := s.settleIncompatiblePrtEpoch(repo, prtConfig.DefaultBlock, dave, daveAddress, second, actor)
	r.Greater(secondAcceptance.BlockNumber.Uint64(), closeBlock)
	third := s.requirePrtFixtureSeal(repo, name, secondAcceptance, 2)
	thirdAddress, thirdClose := prtProtectionEnd(s.ctx, s.T(), s.ethClient, daveAddress, 2)
	r.Equal(thirdAddress, *third.TournamentAddress)
	requirePrtProtectionLogs(s.ctx, s.T(), &s.LogChecker, prtIncompatibleJoinClockLog(
		name, appAddress, 2, thirdAddress, thirdClose, isolation.pristine))
	s.requirePrtBondStillRecoverable(firstRoot, signer)
	for _, index := range []uint64{0, 1} {
		epoch, readErr := repo.GetEpoch(s.ctx, name, index)
		r.NoError(readErr)
		r.NotNil(epoch)
		r.Nil(epoch.ChainMachineHash)
		r.Nil(epoch.ChainOutputsRoot)
		r.False(epoch.Foreclosed)
		if index == 0 {
			r.Equal(first.SubmittedAtBlock, epoch.SubmittedAtBlock, "the earlier owned join must be retained")
			r.Equal(first.Status, epoch.Status)
		} else {
			r.Nil(epoch.SubmittedAtBlock, "the externally joined exact root must not produce a derived submission")
			r.Equal(model.EpochStatus_ClaimComputed, epoch.Status)
		}
	}
	app, err := repo.GetApplication(s.ctx, name)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK, app.Status)
	r.True(app.Enabled)
	r.Nil(app.Verification.Registration, "the incompatible Step is independent of the InputBox registration")
	end, err := s.ethClient.BlockNumber(s.ctx)
	r.NoError(err)
	s.requireNoIncompatiblePrtTransactions(signer, daveAddress, start, end, originalRoot.Address, secondAddress, thirdAddress)

	// Dispose of the assessment while B is disabled. The next enable must
	// observe the restored deployment before the sender can recover.
	r.NoError(disableApplication(s.ctx, name))
	stopSharedNode(s.T())
	startSharedNode(s.T())
	r.NoError(anvilRPC(s.ctx, "anvil_setCode", daveAddress, hexutil.Encode(isolation.originalDaveCode)))
	head, err = s.ethClient.BlockNumber(s.ctx)
	r.NoError(err)
	r.NoError(anvilMine(s.ctx, 1))
	restoredAt := head + 1
	s.requirePrtFixtureDeployment(appAddress, daveAddress, isolation.originalFactory, isolation.originalStep,
		model.UarchPristineStateHash(), restoredAt)
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, prtConfig.DefaultBlock, restoredAt))
	s.requirePrtBondStillRecoverable(firstRoot, signer)
	_, err = runCLI(s.ctx, "app", "status", name, "enabled", "--yes")
	r.NoError(err)
	r.NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		if _, finalityErr := advanceFixtureFinality(s.ctx, s.ethClient, prtConfig.DefaultBlock); finalityErr != nil {
			return false, finalityErr
		}
		app, readErr := repo.GetApplication(s.ctx, name)
		if readErr != nil || app == nil {
			return false, readErr
		}
		check := app.Verification.DisputeDeployment
		return check != nil && check.Result == model.VerificationVerified && uint64(check.Block) >= restoredAt, nil
	}), "the resumed application must pass a new deployment check")
	recovered := s.waitForOwnedRootBondRecovery(originalRoot, own)
	r.Greater(recovered.Raw.BlockNumber, end)
	r.GreaterOrEqual(recovered.Raw.BlockNumber, restoredAt)
}

type incompatiblePrtDeployment struct {
	originalDaveCode              []byte
	originalFactory, originalStep common.Address
	factory, step                 common.Address
	pristine                      common.Hash
}

func (s *EchoPrtSuite) isolatePrtFactory(dave *idaveconsensus.IDaveConsensus, address common.Address) incompatiblePrtDeployment {
	s.T().Helper()
	r := s.Require()
	opts := &bind.CallOpts{Context: s.ctx}
	factoryAddress, err := dave.GetTournamentFactory(opts)
	r.NoError(err)
	originalFactory, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryAddress, s.ethClient)
	r.NoError(err)
	stepAddress, err := originalFactory.StateTransition(opts)
	r.NoError(err)
	step, err := cartesistatetransition.NewCartesiStateTransition(stepAddress, s.ethClient)
	r.NoError(err)
	pristine, err := step.UARCHPRISTINESTATEHASH(opts)
	r.NoError(err)
	r.Equal(model.UarchPristineStateHash(), common.Hash(pristine))
	var fixture incompatiblePrtDeployment
	fixture.originalFactory, fixture.originalStep = factoryAddress, stepAddress
	fixture.step = common.BytesToAddress(crypto.Keccak256([]byte("incompatible prt fixture step"), address[:]))
	fixture.factory = common.BytesToAddress(crypto.Keccak256([]byte("incompatible prt fixture factory"), address[:]))
	fixture.pristine = crypto.Keccak256Hash([]byte("incompatible prt pristine state"), address[:])
	for _, target := range []common.Address{fixture.step, fixture.factory} {
		code, readErr := s.ethClient.CodeAt(s.ctx, target, nil)
		r.NoError(readErr)
		r.Empty(code, "the copied runtime must not overwrite another deployment")
	}
	// Solidity embeds immutable addresses and hash constants as padded words.
	// Copy the runtimes so the real Factory and Step behavior stays isolated.
	replace := func(source, target common.Address, original, alternate []byte) []byte {
		code, readErr := s.ethClient.CodeAt(s.ctx, source, nil)
		r.NoError(readErr)
		r.True(bytes.Contains(code, original), "runtime %s must contain the pinned immutable value", source)
		r.NoError(anvilRPC(s.ctx, "anvil_setCode", target, hexutil.Encode(bytes.ReplaceAll(code, original, alternate))))
		return code
	}
	replace(stepAddress, fixture.step, pristine[:], fixture.pristine[:])
	replace(factoryAddress, fixture.factory, common.LeftPadBytes(stepAddress[:], 32), common.LeftPadBytes(fixture.step[:], 32))
	fixture.originalDaveCode = replace(address, address, common.LeftPadBytes(factoryAddress[:], 32),
		common.LeftPadBytes(fixture.factory[:], 32))
	return fixture
}

func (s *EchoPrtSuite) requirePrtFixtureDeployment(appAddress, daveAddress, factoryAddress, stepAddress common.Address,
	pristine common.Hash, block uint64,
) {
	s.T().Helper()
	r := s.Require()
	header, err := s.ethClient.HeaderByNumber(s.ctx, new(big.Int).SetUint64(block))
	r.NoError(err)
	opts := &bind.CallOpts{Context: s.ctx, BlockHash: header.Hash()}
	app, err := iapplication.NewIApplication(appAddress, s.ethClient)
	r.NoError(err)
	validator, err := app.GetOutputsMerkleRootValidator(opts)
	r.NoError(err)
	r.Equal(daveAddress, validator)
	dave, err := idaveconsensus.NewIDaveConsensus(daveAddress, s.ethClient)
	r.NoError(err)
	linked, err := dave.GetApplicationContract(opts)
	r.NoError(err)
	r.Equal(appAddress, linked)
	inputBox, err := dave.GetInputBox(opts)
	r.NoError(err)
	r.Equal(inputBoxAddress(s.T()), inputBox)
	factoryGetter, err := dave.GetTournamentFactory(opts)
	r.NoError(err)
	r.Equal(factoryAddress, factoryGetter)
	factoryContract, err := imultileveltournamentfactory.NewIMultiLevelTournamentFactory(factoryGetter, s.ethClient)
	r.NoError(err)
	stepGetter, err := factoryContract.StateTransition(opts)
	r.NoError(err)
	r.Equal(stepAddress, stepGetter)
	step, err := cartesistatetransition.NewCartesiStateTransition(stepGetter, s.ethClient)
	r.NoError(err)
	march, err := step.CMMARCHID(opts)
	r.NoError(err)
	r.Equal(model.CartesiMachineMarchID, march)
	actualPristine, err := step.UARCHPRISTINESTATEHASH(opts)
	r.NoError(err)
	r.Equal(pristine, common.Hash(actualPristine))
}

func (s *EchoPrtSuite) settleIncompatiblePrtEpoch(repo repository.Repository, policy model.DefaultBlock,
	dave *idaveconsensus.IDaveConsensus, address common.Address, epoch *model.Epoch, actor *bind.TransactOpts,
) *types.Receipt {
	s.T().Helper()
	r := s.Require()
	rootAddress, closeBlock := prtProtectionEnd(s.ctx, s.T(), s.ethClient, address, epoch.Index)
	_, err := mineForTournamentTimeout(s.ctx, s.ethClient, rootAddress)
	r.NoError(err)
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, policy, closeBlock))
	waitForTournamentWinner(s.ctx, s.T(), r, s.ethClient, s.appName, epoch.Index)
	// The raw root winner must be visible before the actor sends its stage.
	root, err := repo.GetTournament(s.ctx, s.appName, rootAddress.Hex())
	r.NoError(err)
	r.Equal(epoch.Commitment, root.Snapshot.WinnerCommitment)
	sealed, err := dave.GetCurrentSealedEpoch(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Zero(sealed.EpochNumber.Cmp(new(big.Int).SetUint64(epoch.Index)))
	r.Equal(rootAddress, sealed.Tournament)
	r.False(sealed.IsTournamentResultStaged)
	stage, err := dave.StageTournamentResult(actor, new(big.Int).SetUint64(epoch.Index), iorDaveMachineProof(s.T(), epoch))
	r.NoError(err)
	staged := waitReceipt(s.ctx, s.T(), s.ethClient, stage)
	r.Equal(types.ReceiptStatusSuccessful, staged.Status)
	s.requirePrtFixtureTransaction(stage.Hash(), address, actor.From)

	period, err := dave.GetClaimStagingPeriod(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.True(period.IsUint64())
	r.LessOrEqual(period.Uint64(), uint64(maxBlocksToMine))
	r.NoError(anvilMine(s.ctx, int(period.Uint64()))) //nolint:gosec // The period is bounded by maxBlocksToMine.
	matureAt := staged.BlockNumber.Uint64() + period.Uint64()
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, policy, matureAt))
	r.NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		app, readErr := repo.GetApplication(s.ctx, s.appName)
		return app != nil && app.LastEpochCheckBlock >= matureAt && app.LastTournamentCheckBlock >= matureAt, readErr
	}), "both observers must cover a block at which acceptance is eligible")
	// The EVM Reader stores the external stage locator even when the PRT
	// observer is not admitted to compare the staged result. It writes the
	// stage after the epoch cursor, so wait for the locator.
	s.requireStageLocator(repo, epoch.Index, staged)
	ready, err := dave.CanAcceptStagedTournamentResult(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.True(ready.IsTournamentResultStaged)
	r.True(ready.IsClaimStagingPeriodOver)
	accept, err := dave.AcceptStagedTournamentResult(actor, new(big.Int).SetUint64(epoch.Index))
	r.NoError(err)
	receipt := waitReceipt(s.ctx, s.T(), s.ethClient, accept)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	s.requirePrtFixtureTransaction(accept.Hash(), address, actor.From)
	event := s.requirePrtEpochSealed(dave, address, receipt, epoch.Index+1)
	r.Equal(*epoch.MachineHash, common.Hash(event.InitialMachineStateHash))
	r.Equal(*epoch.TxBufferDataBlock, common.Hash(event.OutputsMerkleRoot))
	r.NoError(advancePrtFixturePolicyThrough(s.ctx, s.ethClient, policy, receipt.BlockNumber.Uint64()))
	return receipt
}

func (s *EchoPrtSuite) requirePrtFixtureSeal(repo repository.Repository, name string, acceptance *types.Receipt, next uint64) *model.Epoch {
	s.T().Helper()
	block := acceptance.BlockNumber.Uint64()
	var successor *model.Epoch
	s.Require().NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		epoch, err := repo.GetEpoch(s.ctx, name, next-1)
		if err != nil || epoch == nil || epoch.AcceptedAtBlock == nil || epoch.AcceptedTransactionHash == nil {
			return false, err
		}
		s.Require().Equal(block, *epoch.AcceptedAtBlock)
		s.Require().Equal(acceptance.TxHash, *epoch.AcceptedTransactionHash)
		successor, err = repo.GetEpoch(s.ctx, name, next)
		return successor != nil && successor.TournamentAddress != nil, err
	}), "persist the raw acceptance locator and successor seal despite the incompatible deployment")
	s.Require().Equal(block, successor.LastBlock)
	return successor
}

func advancePrtFixturePolicyThrough(ctx context.Context, client fixtureFinalityReader, policy model.DefaultBlock, block uint64) error {
	// advanceFixtureFinality needs a transaction to determine its target. The
	// fixtures also observe explicit empty blocks that close a join window.
	for range 129 {
		covered, err := confirmedBlockAtLeast(ctx, client.HeaderByNumber, policy, block)
		if err != nil || covered {
			return err
		}
		if err := anvilMine(ctx, 1); err != nil {
			return err
		}
	}
	return fmt.Errorf("fixture %s head did not reach block %d after mining", policy, block)
}

func (s *EchoPrtSuite) requirePrtFixtureTransaction(hash common.Hash, target, sender common.Address) *types.Transaction {
	s.T().Helper()
	tx, pending, err := s.ethClient.TransactionByHash(s.ctx, hash)
	s.Require().NoError(err)
	s.Require().False(pending)
	s.Require().Equal(&target, tx.To())
	actual, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	s.Require().NoError(err)
	s.Require().Equal(sender, actual)
	return tx
}

func (s *EchoPrtSuite) requireNoIncompatiblePrtTransactions(signer, dave common.Address, start, end uint64, roots ...common.Address) {
	s.T().Helper()
	r := s.Require()
	rootABI, err := itournament.ITournamentMetaData.GetAbi()
	r.NoError(err)
	daveABI, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	r.NoError(err)
	targets := map[common.Address][][]byte{
		dave: {daveABI.Methods["stageTournamentResult"].ID, daveABI.Methods["acceptStagedTournamentResult"].ID},
	}
	for _, root := range roots {
		targets[root] = [][]byte{rootABI.Methods["joinTournament"].ID, rootABI.Methods["tryRecoveringBond"].ID}
	}
	for blockNumber := start; blockNumber <= end; blockNumber++ {
		block, err := s.ethClient.BlockByNumber(s.ctx, new(big.Int).SetUint64(blockNumber))
		r.NoError(err)
		for _, tx := range block.Transactions() {
			if tx.To() == nil {
				continue
			}
			for _, method := range targets[*tx.To()] {
				if bytes.HasPrefix(tx.Data(), method) {
					sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
					r.NoError(err)
					r.NotEqual(signer, sender, "node tx %s targeted incompatible deployment %s at block %d",
						tx.Hash(), *tx.To(), blockNumber)
				}
			}
		}
	}
}

func (s *EchoPrtSuite) requirePrtBondStillRecoverable(root *itournament.ITournament, signer common.Address) {
	s.T().Helper()
	bond, err := root.BondRecovery(&bind.CallOpts{Context: s.ctx})
	s.Require().NoError(err)
	s.Require().Equal(uint8(bondDispositionRecoverable), bond.Disposition)
	s.Require().Equal(signer, bond.Claimer)
	s.Require().Positive(bond.Payment.Sign())
}

func prtIncompatibilityLog(message, name string, app common.Address, detail string, pristine common.Hash) ExpectedLog {
	const remedy = `operator_action="Run a compatible node and emulator to continue protection and recover bonds"`
	return ExpectedLog{
		Pattern: regexp.MustCompile("(?i)" + regexp.QuoteMeta(message) + " .*application=" + regexp.QuoteMeta(name) +
			" address=" + regexp.QuoteMeta(app.Hex()) + detail + ".*reason=pristine_hash .*contract_pristine_hash=" +
			regexp.QuoteMeta(pristine.Hex()) + " .*" + regexp.QuoteMeta(remedy)),
		Level: LevelError, Required: true,
		Reason: "the incompatible PRT deployment must identify the application, the mismatched pristine hash, and the operator action",
	}
}

func prtIncompatibleJoinClockLog(name string, app common.Address, epoch uint64, root common.Address,
	closeBlock uint64, pristine common.Hash,
) ExpectedLog {
	detail := fmt.Sprintf(" epoch_index=%d root_tournament=%s .*clock_available=true join_close_block=%d ",
		epoch, regexp.QuoteMeta(root.Hex()), closeBlock)
	return prtIncompatibilityLog("PRT protection stopped", name, app, detail, pristine)
}
