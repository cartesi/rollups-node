// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func (s *EchoAuthoritySuite) TestAcceptedEpochRecoversSubmissionUnderFailed() {
	testAcceptedEpochRecoversSubmissionUnderFailed(s.ctx, s.T(), false)
}

func (s *EchoQuorumSuite) TestAcceptedEpochRecoversSubmissionUnderFailed() {
	testAcceptedEpochRecoversSubmissionUnderFailed(s.ctx, s.T(), true)
}

func testAcceptedEpochRecoversSubmissionUnderFailed(ctx context.Context, t *testing.T, quorum bool) {
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("requires stopping the claimer before the submission and acceptance are mined")
	}
	terminalPrefixMining(ctx, t)
	stopSharedNode(t)
	f := newTerminalPrefixFixture(ctx, t)
	app := deployIndependentWatchApplication(t, f, quorum)
	f.snapshotEveryInput(app.Name)

	index, _, err := sendInput(ctx, app.Name, "echo an output that can be executed")
	require.NoError(t, err)
	input := f.waitInput(app.Name, index, model.InputCompletionStatus_Accepted)
	require.NotNil(t, input.SnapshotURI, "the next Advancer starts after this completed input")
	epoch, err := f.repo.GetEpoch(ctx, app.Name, input.EpochIndex)
	require.NoError(t, err)
	mineIndependentClaimPast(t, f, epoch.LastBlock)
	confirmIndependentWatchBlock(t, f, epoch.LastBlock+1)
	processedIndependentWatchEpoch(t, f, app.Name, epoch.Index)
	validateIndependentWatchEpochs(t, f, app.Name, epoch.Index)
	epoch, err = f.repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.True(t, epoch.HasMatchingOutputsRoot())
	output, err := f.repo.GetOutput(ctx, app.Name, 0)
	require.NoError(t, err)
	require.NotNil(t, output)
	require.NotEmpty(t, output.RawData)

	// The real reader, Advancer and validator ran without a claimer. The
	// external signers can now settle the exact proof while the locator is absent.
	consensus, staged, accepted := acceptWhileClaimerStopped(t, f, app, epoch, quorum)
	submission := staged.Raw
	if quorum {
		votes, err := consensus.FilterClaimSubmitted(&bind.FilterOpts{Context: ctx, Start: epoch.LastBlock + 1,
			End: &staged.Raw.BlockNumber}, nil, []common.Address{app.IApplicationAddress})
		require.NoError(t, err)
		defer votes.Close()
		require.True(t, votes.Next(), "the first equal vote must exist on chain")
		require.Equal(t, staged.MachineMerkleRoot, votes.Event.MachineMerkleRoot)
		require.Equal(t, staged.OutputsMerkleRoot, votes.Event.OutputsMerkleRoot)
		submission = votes.Event.Raw
		require.Less(t, submission.BlockNumber, staged.Raw.BlockNumber, "the first vote is before the majority stage")
	}
	healthy, err := f.repo.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, healthy.Status, "the application is healthy when the chain accepts")
	assertAcceptedEpochWithoutLocator(t, f, app, epoch.Index)
	t.Logf("%s acceptance is canonical at block %d while the app is OK and the submission locator is absent",
		app.ConsensusType, accepted.Raw.BlockNumber)

	failApplicationOnLaterInput(t, f, app, epoch)
	assertAcceptedEpochWithoutLocator(t, f, app, epoch.Index)

	startSharedNode(t)
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rpc := jsonrpcclient.NewClient(envOrDefault("CARTESI_JSONRPC_API_URL", "http://localhost:10011/rpc"))
	var result api.SingleResponse[struct {
		Status                   model.EpochStatus `json:"status"`
		OutputsExecutable        bool              `json:"outputs_executable"`
		SubmittedTransactionHash *common.Hash      `json:"submitted_transaction_hash"`
		AcceptedTransactionHash  *common.Hash      `json:"accepted_transaction_hash"`
	}]
	err = pollUntil(waitCtx, time.Second, func() (bool, error) {
		params := api.GetEpochParams{Application: app.Name, EpochIndex: fmt.Sprintf("0x%x", epoch.Index)}
		if err := rpc.Call(waitCtx, "cartesi_getEpoch", params, &result); err != nil {
			return false, err
		}
		return result.Data.Status == model.EpochStatus_ClaimAccepted, nil
	})
	if err != nil {
		stored, readErr := f.repo.GetEpoch(ctx, app.Name, epoch.Index)
		require.NoError(t, readErr)
		require.Equal(t, &accepted.Raw.TxHash, stored.AcceptedTransactionHash, "the node must observe the canonical acceptance")
		require.NoError(t, err, "canonical acceptance was stored but status is %s, submitted block is %v, and outputs_executable is %t",
			result.Data.Status, stored.SubmittedAtBlock, result.Data.OutputsExecutable)
	}
	require.True(t, result.Data.OutputsExecutable)
	require.Equal(t, &submission.TxHash, result.Data.SubmittedTransactionHash)
	require.Equal(t, &accepted.Raw.TxHash, result.Data.AcceptedTransactionHash)
	failed, err := f.repo.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Failed, failed.Status)
	require.True(t, failed.Enabled)
	t.Logf("%s epoch %d reached %s with outputs_executable=%t while the enabled application remained %s",
		app.ConsensusType, epoch.Index, result.Data.Status, result.Data.OutputsExecutable, failed.Status)
}

func assertAcceptedEpochWithoutLocator(t *testing.T, f *terminalPrefixFixture, app *model.Application, index uint64) {
	t.Helper()
	stored, err := f.repo.GetEpoch(f.ctx, app.Name, index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, stored.Status)
	require.Nil(t, stored.SubmittedAtBlock)
	require.Nil(t, stored.SubmittedTransactionHash)
	require.Nil(t, stored.AcceptedAtBlock)
	require.False(t, stored.OutputsExecutable())
}

func acceptWhileClaimerStopped(t *testing.T, f *terminalPrefixFixture, app *model.Application, epoch *model.Epoch, quorum bool,
) (*iconsensus.IConsensus, *iconsensus.IConsensusClaimStaged, *iconsensus.IConsensusClaimAccepted) {
	t.Helper()
	root, proof := authorityMachineValidityProof(t, epoch)
	consensus, staged := stageIndependentWatchProof(t, f, app, root, proof, epoch.LastBlock, quorum)
	mineIndependentClaimPast(t, f, staged.Raw.BlockNumber+app.ClaimStagingPeriod)
	const acceptSigner = 5
	tx, err := consensus.AcceptClaim(transactorForMnemonicIndex(f.ctx, t, f.client, acceptSigner), app.IApplicationAddress,
		staged.LastProcessedBlockNumber, staged.MachineMerkleRoot)
	require.NoError(t, err)
	receipt := waitReceipt(f.ctx, t, f.client, tx)
	require.Equal(t, uint64(types.ReceiptStatusSuccessful), receipt.Status)
	for _, log := range receipt.Logs {
		if log.Address != app.IConsensusAddress {
			continue
		}
		acceptance, err := consensus.ParseClaimAccepted(*log)
		if err != nil {
			continue
		}
		require.Equal(t, app.IApplicationAddress, acceptance.AppContract)
		require.Equal(t, staged.LastProcessedBlockNumber, acceptance.LastProcessedBlockNumber)
		require.Equal(t, staged.MachineMerkleRoot, acceptance.MachineMerkleRoot)
		require.Equal(t, staged.OutputsMerkleRoot, acceptance.OutputsMerkleRoot)
		confirmIndependentWatchBlock(t, f, acceptance.Raw.BlockNumber)
		return consensus, staged, acceptance
	}
	t.Fatal("the canonical receipt must contain the matching acceptance event")
	return nil, nil, nil
}

func failApplicationOnLaterInput(t *testing.T, f *terminalPrefixFixture, app *model.Application, epoch *model.Epoch) {
	t.Helper()
	// Start a fresh Advancer from the snapshot with a small local cycle limit.
	// Real execution of the later input then records FAILED while the claimer
	// is still stopped.
	f.closeExecution()
	_, err := runCLI(f.ctx, "app", "execution-parameters", "set", app.Name, "advance_max_cycles", "1")
	require.NoError(t, err)
	failure := newTerminalPrefixFixture(f.ctx, t)
	defer failure.closeExecution()
	index, block, err := sendInput(f.ctx, app.Name, "echo after the cycle limit was set")
	require.NoError(t, err)
	confirmIndependentWatchBlock(t, failure, block)
	_, err = failure.reader.Tick(f.ctx)
	require.NoError(t, err)
	later, err := failure.repo.GetInput(f.ctx, app.Name, index)
	require.NoError(t, err)
	require.NotNil(t, later)
	require.Greater(t, later.EpochIndex, epoch.Index)
	require.Equal(t, model.InputCompletionStatus_None, later.Status)
	_, err = failure.advancer.Tick(f.ctx)
	var limit *machine.AdvanceCycleLimitError
	require.ErrorAs(t, err, &limit)
	require.Equal(t, uint64(1), limit.Limit)
	failed, err := failure.repo.GetApplication(f.ctx, app.Name)
	require.NoError(t, err)
	require.True(t, failed.Enabled)
	require.Equal(t, model.ApplicationStatus_Failed, failed.Status)
	require.NotNil(t, failed.Reason)
	require.Contains(t, *failed.Reason, fmt.Sprintf("epoch %d input %d: advance cycle limit exceeded", later.EpochIndex, index))
	t.Logf("later input %d in epoch %d made the application FAILED before claimer startup", index, later.EpochIndex)
}
