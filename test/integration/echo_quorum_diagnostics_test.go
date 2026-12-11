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
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
)

const quorumOwnDifferentVote = "quorum_own_signer_voted_different_claim"

func (s *EchoQuorumSuite) TestOwnSignerDifferentVoteBeforeMatchingVotes() {
	s.runDifferentFirstQuorumVote("quorum-own-first-different", quorumNodeValidatorIndex, quorumOwnDifferentVote)
}

func (s *EchoQuorumSuite) TestPeerDifferentVoteBeforeMatchingVotes() {
	s.runDifferentFirstQuorumVote("quorum-peer-first-different", quorumValidatorIndexA, "quorum_different_claim_voted")
}

func (s *EchoQuorumSuite) runDifferentFirstQuorumVote(prefix string, account uint32, condition string) {
	t, r := s.T(), s.Require()
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("ordering the first vote requires a test-managed node")
	}
	app := s.deployQuorumEchoApp(prefix)
	source := s.prepareAcceptedQuorumEpoch(app, "source of the different vote")
	epochLength, err := app.quorum.GetEpochLength(&bind.CallOpts{Context: s.ctx})
	r.NoError(err)
	r.True(epochLength.IsUint64())
	length := epochLength.Uint64()
	r.NotZero(length)

	// Keep the node stopped until the different vote has landed. The input
	// receipt and the contract epoch length identify the target window.
	defer func() {
		if sharedNode == nil {
			startSharedNode(t)
		}
	}()
	stopSharedNode(t)
	inputIndex, inputBlock, err := sendInput(s.ctx, app.appAddress.Hex(), "target of the different vote")
	r.NoError(err)
	r.Equal(uint64(1), inputIndex)
	window := model.Epoch{Index: inputBlock / length, LastBlock: (inputBlock/length+1)*length - 1}
	r.Greater(window.Index, source.Index)
	s.minePastBlock(window.LastBlock)
	vote := s.submitQuorumClaim(app, &window, account, source)
	wrongClaim, err := app.quorum.GetClaim(&bind.CallOpts{Context: s.ctx, BlockNumber: vote.BlockNumber},
		app.appAddress, new(big.Int).SetUint64(window.LastBlock), *source.MachineHash)
	r.NoError(err)
	r.Zero(wrongClaim.Status, "a single different vote must leave that claim unstaged")

	validator := mnemonicAddress(t, account)
	name := regexp.QuoteMeta(app.appName)
	warning := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bcondition=%s application=%s address=%s validator=%s `+
			`epoch_index=%d covered_block=%d vote_block=%d vote_tx=%s\b`,
			condition, name, app.appAddress, validator, window.Index, window.LastBlock, vote.BlockNumber.Uint64(), vote.TxHash)),
		Level: LevelError, Required: true, Reason: "the Claimer identifies the first different vote from its chain event",
	}
	expected := []ExpectedLog{warning}
	if account == quorumNodeValidatorIndex {
		// Publication can also discover the signer's vote using a point read.
		// This line cannot satisfy the chain-event assertion above.
		expected = append(expected, ExpectedLog{
			Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bsource=publication application=%s address=%s signer=%s .*`+
				`\bepoch_index=%d covered_block=%d .*\bcondition=%s\b`, name, app.appAddress, validator,
				window.Index, window.LastBlock, condition)),
			Level: LevelError, Reason: "the publisher can see that its signer already voted for another result",
		})
	}
	s.SetExpectedLogs(t, expected...)
	startSharedNode(t)

	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	input, err := waitForInputProcessed(ctx, t, app.appName, inputIndex)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	r.Equal(window.Index, input.EpochIndex)
	target := s.waitForEpochWithClaim(app.appName, window.Index)
	r.Equal(window.LastBlock, target.LastBlock)
	r.NotEqual(*source.MachineHash, *target.MachineHash)
	s.waitForQuorumDiagnostic(ctx, warning)

	if account == quorumNodeValidatorIndex {
		s.submitQuorumClaim(app, target, quorumValidatorIndexA, target)
	} else {
		_, err = waitForEpochStatus(ctx, t, app.appName, target.Index, model.EpochStatus_ClaimSubmitted)
		r.NoError(err, "the node must vote for the local result")
	}
	s.submitQuorumClaim(app, target, quorumValidatorIndexB, target)
	s.waitForQuorumAccepted(app.appName, target.Index)
	accepted, err := readEpoch(ctx, app.appName, target.Index)
	r.NoError(err)
	r.Equal(model.EpochStatus_ClaimAccepted, accepted.Status)
	r.Equal(target.MachineHash, accepted.ChainMachineHash)
	r.Equal(target.TxBufferDataBlock, accepted.ChainOutputsRoot)
	status, err := readApplicationStatus(ctx, app.appName)
	r.NoError(err)
	r.Equal(model.ApplicationStatus_OK.String(), firstStatusLine(status))
}

func (s *EchoQuorumSuite) TestInvalidOutputsRootForeclosureStaysProvisional() {
	t, r := s.T(), s.Require()
	latest := model.DefaultBlock_Latest.Tag()
	if envOrDefault(config.BLOCKCHAIN_DEFAULT_BLOCK, latest) != latest {
		t.Skip("the test needs the latest block observation policy")
	}
	const guardianIndex = 1
	withdrawalConfig, _ := withdrawalConfigForGuardian(t, guardianIndex)
	dapp := envOrDefault("CARTESI_TEST_INVALID_OUTPUTS_ROOT_RECOVERY_DAPP_PATH", "applications/invalid-outputs-root-recovery-dapp")
	app := s.deployQuorumApp("quorum-ior-foreclosure", dapp, "--withdrawal-config", withdrawalConfig)
	s.SetExpectedLogs(t, iorDetectionExpectedLog(app.appName))
	epoch := s.prepareQuorumEpoch(app.appName, "invalid outputs root")
	r.Equal("value", epoch.InvalidOutputsRootCause())
	r.Nil(epoch.StagedAtBlock)

	s.submitQuorumClaim(app, epoch, quorumValidatorIndexA, epoch)
	stage := s.submitQuorumClaim(app, epoch, quorumValidatorIndexB, epoch)
	claim, err := app.quorum.GetClaim(&bind.CallOpts{Context: s.ctx, BlockNumber: stage.BlockNumber},
		app.appAddress, new(big.Int).SetUint64(epoch.LastBlock), *epoch.MachineHash)
	r.NoError(err)
	const claimStaged = 1
	r.EqualValues(claimStaged, claim.Status, "two external votes must stage the withheld result")
	r.Equal(stage.BlockNumber, claim.StagingBlockNumber)
	r.EqualValues(*epoch.TxBufferDataBlock, claim.StagedOutputsMerkleRoot)

	name := regexp.QuoteMeta(app.appName)
	stagedLog := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`\bcondition=ior_result_staged application=%s .*`+
			`\bepoch_index=%d .*\bstaged_at_block=%d\b`, name, epoch.Index, stage.BlockNumber.Uint64())),
		Level: LevelError, Required: true, Reason: "the Claimer observes the external stage of the IOR result",
	}
	s.SetExpectedLogs(t, append(s.expectedLogs, stagedLog, ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bcondition=claim_stage_ahead_of_input_coverage application=%s .*`+
			`\bepoch_index=%d .*\bstage_transaction=%s\b`, name, epoch.Index, stage.TxHash)),
		Level: LevelError, Reason: "the stage can be visible before the input reader reaches its block",
	})...)
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	s.waitForQuorumDiagnostic(ctx, stagedLog)

	application, err := iapplication.NewIApplication(app.appAddress, s.client)
	r.NoError(err)
	guardian := transactorForMnemonicIndex(ctx, t, s.client, guardianIndex)
	tx, err := application.Foreclose(guardian)
	r.NoError(err, "guardian forecloses the application with an unaccepted stage")
	foreclosure := waitReceipt(ctx, t, s.client, tx)
	r.Equal(types.ReceiptStatusSuccessful, foreclosure.Status)
	r.Greater(foreclosure.BlockNumber.Uint64(), stage.BlockNumber.Uint64())

	provisional := ExpectedLog{
		Pattern: regexp.MustCompile(fmt.Sprintf(`(?i)\bcondition=ior_foreclosure_provisional application=%s address=%s `+
			`epoch_index=%d observation_policy=LATEST .*\brecorded_foreclose_block=%d recorded_foreclose_transaction=%s\b`,
			name, app.appAddress, epoch.Index, foreclosure.BlockNumber.Uint64(), foreclosure.TxHash)),
		Level: LevelWarn, Required: true, Reason: "the Claimer reports the observed foreclosure without a durable epoch verdict",
	}
	s.SetExpectedLogs(t, append(s.expectedLogs, provisional)...)
	s.waitForQuorumDiagnostic(ctx, provisional)
	stored, err := readEpoch(ctx, app.appName, epoch.Index)
	r.NoError(err)
	r.Equal("value", stored.InvalidOutputsRootCause())
	r.Equal(&stage.TxHash, stored.StagedTransactionHash)
	r.Nil(stored.AcceptedAtBlock)
	r.False(stored.Foreclosed, "latest observation must leave the durable epoch foreclosure flag unset")
}

func (s *EchoQuorumSuite) waitForQuorumDiagnostic(ctx context.Context, expected ExpectedLog) {
	s.T().Helper()
	s.Require().NoError(pollUntil(ctx, 250*time.Millisecond, func() (bool, error) {
		_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{expected})
		return err == nil && matches[0] > 0, err
	}), "wait for Quorum diagnostic %s", expected.Pattern)
}
