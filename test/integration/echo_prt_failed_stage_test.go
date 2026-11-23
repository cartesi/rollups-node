// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	failedStageFixtureReason = "fixture execution failure"
	failedStageFixturePeriod = 200
)

func (s *EchoPrtSuite) TestEchoPrtReportsExternalStageAfterFailure() {
	r := s.Require()
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := anvilRPC(ctx, "evm_setAutomine", true); err != nil {
			s.T().Errorf("restore Anvil automine: %v", err)
		}
		if err := anvilRPC(ctx, "evm_setIntervalMining", 1); err != nil {
			s.T().Errorf("restore Anvil interval mining: %v", err)
		}
	}()
	setAnvilIntervalMining(s.ctx, s.T(), 0)
	setAnvilAutomine(s.ctx, s.T(), true)
	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(s.ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()

	readerConfig, _, err := loadRecoveryFixtureConfig()
	r.NoError(err)
	policy := readerConfig.BlockchainDefaultBlock
	s.appName = uniqueAppName("echo-prt-stage-accept")
	dapp := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	_, err = deployApplication(s.ctx, s.appName, dapp,
		"--salt", uniqueSalt(), prtFlag, claimStagingPeriodFlag, fmt.Sprint(failedStageFixturePeriod))
	r.NoError(err)
	root := s.waitForRecoveryFixtureCommitment(repo, policy, 0)
	app, err := repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	epoch, err := repo.GetEpoch(s.ctx, s.appName, 0)
	r.NoError(err)
	r.NotNil(epoch)
	r.True(epoch.HasMatchingOutputsRoot(), "the node must have a verdict before it fails")
	r.Equal(epoch.InputIndexLowerBound, epoch.InputIndexUpperBound, "only an empty epoch can supply the second application's proof")
	r.NotNil(epoch.Commitment)
	join, err := repo.GetCommitment(s.ctx, s.appName, epoch.Index, root.Address.Hex(), epoch.Commitment.Hex())
	r.NoError(err)
	r.NotNil(join)

	s.allowFailedStageProtectionStop(app, epoch.Index, root.Address)
	r.NoError(repo.UpdateApplicationStatus(s.ctx, app.ID, model.ApplicationStatus_Failed, new(failedStageFixtureReason)))
	// The node can promote the joined epoch to CLAIM_SUBMITTED before the
	// FAILED write. After it, the projection stops for this application.
	epoch, err = repo.GetEpoch(s.ctx, s.appName, epoch.Index)
	r.NoError(err)

	external := transactorForMnemonicIndex(s.ctx, s.T(), s.ethClient, 3)
	r.NotEqual(join.SubmitterAddress, external.From)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	stage := s.stageFailedFixtureResult(external, consensus, epoch, policy, LevelWarn, "equal")
	observed := s.requireStageLocator(repo, epoch.Index, stage)
	r.Equal(epoch.Status, observed.Status)

	before := &bind.CallOpts{Context: s.ctx, BlockNumber: stage.BlockNumber}
	ready, err := consensus.CanAcceptStagedTournamentResult(before)
	r.NoError(err)
	r.False(ready.IsClaimStagingPeriodOver)
	r.False(ready.DoAllSentriesAgreeWithStagedTournamentResult)
	r.NoError(anvilMine(s.ctx, failedStageFixturePeriod))
	tx, err := consensus.AcceptStagedTournamentResult(external, new(big.Int).SetUint64(epoch.Index))
	r.NoError(err)
	receipt := waitReceipt(s.ctx, s.T(), s.ethClient, tx)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	next := s.requirePrtEpochSealed(consensus, app.IConsensusAddress, receipt, epoch.Index+1)
	r.Equal(*epoch.MachineHash, common.Hash(next.InitialMachineStateHash))
	r.Equal(*epoch.TxBufferDataBlock, common.Hash(next.OutputsMerkleRoot))
	s.allowFailedStageProtectionStop(app, next.EpochNumber.Uint64(), next.Tournament)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, policy)
	r.NoError(err)
	s.requireFailedStageEnd(app, epoch.Index, "accepted", LevelWarn, fmt.Sprintf("current_sealed_epoch_index=%d", next.EpochNumber.Uint64()))
	s.requireFailedStageApplication(repo, app)
	r.NoError(repo.UpdateApplicationEnabled(s.ctx, app.ID, false))

	s.requireFailedStageAtForeclosure(repo, policy, epoch)
}

func (s *EchoPrtSuite) requireFailedStageAtForeclosure(repo repository.Repository, policy model.DefaultBlock, reference *model.Epoch) {
	s.T().Helper()
	r := s.Require()
	s.appName = uniqueAppName("echo-prt-stage-foreclose")
	const guardianIndex = 1
	withdrawal, _ := withdrawalConfigForGuardian(s.T(), guardianIndex)
	dapp := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	_, err := deployApplication(s.ctx, s.appName, dapp, "--salt", uniqueSalt(), prtFlag,
		claimStagingPeriodFlag, fmt.Sprint(failedStageFixturePeriod), "--enable=false", "--withdrawal-config", withdrawal)
	r.NoError(err)
	app, err := repo.GetApplication(s.ctx, s.appName)
	r.NoError(err)
	r.NotNil(app)
	r.False(app.Enabled)
	consensus, err := idaveconsensus.NewIDaveConsensus(app.IConsensusAddress, s.ethClient)
	r.NoError(err)
	sealed, err := consensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Zero(sealed.EpochNumber.Sign())
	r.Zero(sealed.InputIndexLowerBound.Sign())
	r.Zero(sealed.InputIndexUpperBound.Sign())
	r.NotEqual(*reference.TournamentAddress, sealed.Tournament)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, policy)
	r.NoError(err)
	s.allowFailedStageProtectionStop(app, 0, sealed.Tournament)
	r.NoError(repo.UpdateApplicationStatus(s.ctx, app.ID, model.ApplicationStatus_Failed, new(failedStageFixtureReason)))
	r.NoError(repo.UpdateApplicationEnabled(s.ctx, app.ID, true))

	// Both deployments start from the same template at the empty seal. Join
	// with the first application's real machine proof and commitment. The
	// second application has no result because it was FAILED before enabling.
	external := transactorForMnemonicIndex(s.ctx, s.T(), s.ethClient, 3)
	externalEpoch := *reference
	externalEpoch.TournamentAddress = &sealed.Tournament
	tournament, winner := joinForeclosureEvidence(s.ctx, s.T(), s.ethClient, external, &externalEpoch, true)
	descriptor, err := tournament.TournamentDescriptor(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.Equal(*reference.MachineHash, common.Hash(descriptor.InitialHash), "both applications start with the same empty-epoch state")
	r.Equal(*reference.MachineHash, winner)
	stage := s.stageFailedFixtureResult(external, consensus, &externalEpoch, policy, LevelError, "no_local_result")
	observed := s.requireStageLocator(repo, externalEpoch.Index, stage)
	r.Nil(observed.MachineHash)
	r.Nil(observed.CalculatedOutputsRoot)

	contract, err := iapplication.NewIApplication(app.IApplicationAddress, s.ethClient)
	r.NoError(err)
	guardian := transactorForMnemonicIndex(s.ctx, s.T(), s.ethClient, guardianIndex)
	tx, err := contract.Foreclose(guardian)
	r.NoError(err)
	receipt := waitReceipt(s.ctx, s.T(), s.ethClient, tx)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	r.Less(receipt.BlockNumber.Uint64(), stage.BlockNumber.Uint64()+failedStageFixturePeriod)
	atForeclosure := &bind.CallOpts{Context: s.ctx, BlockNumber: receipt.BlockNumber}
	foreclosed, err := contract.IsForeclosed(atForeclosure)
	r.NoError(err)
	r.True(foreclosed)
	sealed, err = consensus.GetCurrentSealedEpoch(atForeclosure)
	r.NoError(err)
	r.Zero(sealed.EpochNumber.Sign(), "foreclosure must end the notice without accepting the stage")
	r.Equal(*externalEpoch.TournamentAddress, sealed.Tournament)
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, policy)
	r.NoError(err)
	s.requireFailedStageEnd(app, externalEpoch.Index, "foreclosed", LevelError, "")
	observedApp := s.requireFailedStageApplication(repo, app)
	r.Equal(receipt.BlockNumber.Uint64(), observedApp.ForecloseBlock)
}

func (s *EchoPrtSuite) stageFailedFixtureResult(external *bind.TransactOpts, consensus *idaveconsensus.IDaveConsensus,
	epoch *model.Epoch, policy model.DefaultBlock, level LogLevel, relation string,
) *types.Receipt {
	s.T().Helper()
	r := s.Require()
	_, err := mineForTournamentTimeout(s.ctx, s.ethClient, *epoch.TournamentAddress)
	r.NoError(err)
	proof, err := epoch.StateProof()
	r.NoError(err)
	witness := idaveconsensus.MachineValidityProof{
		IflagsYProof:    idaveconsensus.LeafProof{DataBlock: proof.IflagsYDataBlock, Siblings: proof.IflagsYProof},
		HtifTohostProof: idaveconsensus.LeafProof{DataBlock: proof.HtifTohostDataBlock, Siblings: proof.HtifTohostProof},
		TxBufferProof:   idaveconsensus.LeafProof{DataBlock: proof.TxBufferDataBlock, Siblings: proof.TxBufferProof},
	}
	tx, err := consensus.StageTournamentResult(external, new(big.Int).SetUint64(epoch.Index), witness)
	r.NoError(err)
	receipt := waitReceipt(s.ctx, s.T(), s.ethClient, tx)
	r.Equal(types.ReceiptStatusSuccessful, receipt.Status)
	atStage := &bind.CallOpts{Context: s.ctx, BlockNumber: receipt.BlockNumber}
	sealed, err := consensus.GetCurrentSealedEpoch(atStage)
	r.NoError(err)
	r.True(sealed.IsTournamentResultStaged)
	r.Equal(epoch.Index, sealed.EpochNumber.Uint64())
	r.Equal(*epoch.TournamentAddress, sealed.Tournament)
	r.Equal(receipt.BlockNumber.Uint64(), sealed.StagingBlockNumber.Uint64())
	r.Equal(proof.MachineHash, common.Hash(sealed.StagedPostEpochMachineStateHash))
	r.Equal(proof.TxBufferDataBlock, common.Hash(sealed.StagedPostEpochOutputsMerkleRoot))
	period, err := consensus.GetClaimStagingPeriod(atStage)
	r.NoError(err)
	r.Equal(uint64(failedStageFixturePeriod), period.Uint64())
	_, err = advanceFixtureFinality(s.ctx, s.ethClient, policy)
	r.NoError(err)
	pattern := fmt.Sprintf(`service=prt condition=prt_failed_result_staged application=%s .*epoch_index=%d .*local_result=%s\b.*`+
		`acceptance_from_contract_block=%d\b`, regexp.QuoteMeta(s.appName), epoch.Index, relation,
		sealed.StagingBlockNumber.Uint64()+period.Uint64())
	s.requireFailedStageLog(ExpectedLog{
		Pattern: regexp.MustCompile(pattern), Level: level, Required: true,
		Reason: "a staged result in FAILED must report the guardian's deadline at the level for the local evidence",
	})
	return receipt
}

// requireStageLocator waits for the stage locator of the EVM Reader. The
// reader owns it, and the alert can come before that independent observation
// reaches the staged block.
func (s *EchoPrtSuite) requireStageLocator(repo repository.Repository, epoch uint64, stage *types.Receipt) *model.Epoch {
	s.T().Helper()
	var observed *model.Epoch
	s.Require().NoError(pollUntil(s.ctx, time.Second, func() (bool, error) {
		var err error
		observed, err = repo.GetEpoch(s.ctx, s.appName, epoch)
		return err == nil && observed != nil && observed.StagedAtBlock != nil && observed.StagedTransactionHash != nil, err
	}), "the EVM Reader must record the stage locator")
	s.Require().Equal(stage.BlockNumber.Uint64(), *observed.StagedAtBlock)
	s.Require().Equal(stage.TxHash, *observed.StagedTransactionHash)
	return observed
}

func (s *EchoPrtSuite) allowFailedStageProtectionStop(app *model.Application, epoch uint64, root common.Address) {
	s.T().Helper()
	s.SetExpectedLogs(s.T(), append(s.expectedLogs, ExpectedLog{
		Pattern: regexp.MustCompile(`\bPRT protection stopped service=prt application=` + regexp.QuoteMeta(app.Name) +
			` address=(?i:` + regexp.QuoteMeta(app.IApplicationAddress.Hex()) + fmt.Sprintf(`) epoch_index=%d root_tournament=(?i:`, epoch) +
			regexp.QuoteMeta(root.Hex()) + `) cause="application status FAILED: ` + regexp.QuoteMeta(failedStageFixtureReason) + `"`),
		Level:  LevelError,
		Reason: "the fixture leaves a sealed epoch pending while the application is FAILED",
	})...)
}

func (s *EchoPrtSuite) requireFailedStageEnd(app *model.Application, epoch uint64, outcome string, level LogLevel, detail string) {
	s.T().Helper()
	pattern := fmt.Sprintf(`service=prt condition=prt_failed_stage_finished application=%s .*epoch_index=%d\b.*outcome=%s\b`,
		regexp.QuoteMeta(app.Name), epoch, outcome)
	if detail != "" {
		pattern += `.*` + regexp.QuoteMeta(detail) + `\b`
	}
	s.requireFailedStageLog(ExpectedLog{
		Pattern: regexp.MustCompile(pattern), Level: level, Required: true, ExactlyOnce: true,
		Reason: "an observed stage ends once at the same level after " + outcome,
	})
}

func (s *EchoPrtSuite) requireFailedStageLog(expected ExpectedLog) {
	s.T().Helper()
	s.SetExpectedLogs(s.T(), append(s.expectedLogs, expected)...)
	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	s.Require().NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		_, counts, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{expected})
		return err == nil && counts[0] > 0, err
	}), "observe %s", expected.Reason)
}

func (s *EchoPrtSuite) requireFailedStageApplication(repo repository.Repository, app *model.Application) *model.Application {
	s.T().Helper()
	r := s.Require()
	current, err := repo.GetApplication(s.ctx, app.Name)
	r.NoError(err)
	r.NotNil(current)
	r.True(current.Enabled)
	r.Equal(model.ApplicationStatus_Failed, current.Status)
	return current
}
