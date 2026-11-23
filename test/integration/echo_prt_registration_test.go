// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
)

type runtimeValidationApplication struct {
	ConsensusAddress common.Address          `json:"iconsensus_address"`
	Status           model.ApplicationStatus `json:"status"`
	Verification     struct {
		Registration      json.RawMessage `json:"registration"`
		DisputeDeployment json.RawMessage `json:"dispute_deployment"`
	} `json:"verification"`
}

func runtimeValidationRPCClient() *jsonrpcclient.Client {
	return jsonrpcclient.NewClient(envOrDefault("CARTESI_JSONRPC_API_URL", "http://localhost:10011/rpc"))
}

func readRuntimeValidationApplication(
	ctx context.Context, rpc *jsonrpcclient.Client, name string,
) (runtimeValidationApplication, error) {
	var response api.SingleResponse[runtimeValidationApplication]
	err := rpc.Call(ctx, "cartesi_getApplication", api.GetApplicationParams{Application: name}, &response)
	return response.Data, err
}

func (s *EchoPrtSuite) TestEchoPrtRegistrationMismatch() {
	r := s.Require()
	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	badName, healthyName := uniqueAppName("prt-wrong-registration"), uniqueAppName("prt-correct-registration")
	badAddress, badDave, err := deployApplicationWithConsensus(s.ctx, badName, path, prtFlag, "--register=false", "--salt", uniqueSalt())
	r.NoError(err)
	healthyAddress, healthyDave, err := deployApplicationWithConsensus(s.ctx, healthyName, path, prtFlag, "--register=false",
		"--salt", uniqueSalt())
	r.NoError(err)
	r.NotEqual(common.HexToAddress(badAddress), common.HexToAddress(healthyAddress))
	r.NotEqual(common.HexToAddress(badDave), common.HexToAddress(healthyDave))

	const alert = "PRT registration mismatch. Re-register with the correct contract links"
	registrationError := ExpectedLog{
		Pattern: regexp.MustCompile(regexp.QuoteMeta(alert) +
			` .*service=evm-reader application=` + regexp.QuoteMeta(badName) +
			` address=(?i:` + regexp.QuoteMeta(badAddress) + `) kind=REGISTRATION result=MISMATCH cause=dave_application_address` +
			` expected=(?i:` + regexp.QuoteMeta(badAddress) + `) actual=(?i:` + regexp.QuoteMeta(healthyAddress) +
			`) block=[0-9]+ block_hash=0x[[:xdigit:]]{64}(?: |$)`),
		Level: LevelError, Required: true,
		Reason: "the EVM Reader reports the expected and on-chain application addresses at its observation block",
	}
	protectionWait := ExpectedLog{
		Pattern: regexp.MustCompile(`PRT deployment verification waits for evidence .*service=prt application=` +
			regexp.QuoteMeta(badName) + ` reason=application_link_mismatch` +
			` operator_action="Re-register with the correct contract links"(?: |$)`),
		Level: LevelWarn, Required: true,
		Reason: "the PRT observer waits for the bound application without a second ERROR",
	}
	s.SetExpectedLogs(s.T(), anvilBlockOutOfRangeAllowlist, registrationError, protectionWait)
	_, err = runCLI(s.ctx, "app", "register", "-n", badName, "-a", badAddress, "-t", path, prtFlag, "--consensus", healthyDave)
	r.NoError(err)
	s.appName = badName
	_, err = runCLI(s.ctx, "app", "register", "-n", healthyName, "-a", healthyAddress, "-t", path, prtFlag)
	r.NoError(err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.NoError(disableApplication(ctx, healthyName), "disable the correctly registered control")
	}()

	badIndex, badInputBlock, err := sendInput(s.ctx, badName, "wrong-registration")
	r.NoError(err)
	r.Zero(badIndex, "the wrong registration has a real input on chain")
	goodIndex, goodInputBlock, err := sendInput(s.ctx, healthyName, "correct-registration")
	r.NoError(err)
	r.Zero(goodIndex)
	policy, err := config.GetBlockchainDefaultBlock()
	r.NoError(err)
	observed, err := advanceFixtureFinality(s.ctx, s.ethClient, policy)
	r.NoError(err)
	r.GreaterOrEqual(observed, goodInputBlock)

	client := runtimeValidationRPCClient()
	var wrong runtimeValidationApplication
	var mismatch *model.ApplicationVerification
	mismatchCtx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	err = pollUntil(mismatchCtx, time.Second, func() (bool, error) {
		var readErr error
		wrong, readErr = readRuntimeValidationApplication(mismatchCtx, client, badName)
		if readErr != nil {
			return false, readErr
		}
		if readErr := json.Unmarshal(wrong.Verification.Registration, &mismatch); readErr != nil {
			return false, fmt.Errorf("read registration verification for %s: %w", badName, readErr)
		}
		return mismatch != nil && uint64(mismatch.Block) >= badInputBlock, nil
	})
	r.NoError(err, "the EVM Reader must check the mismatched registration at or after the input block")
	r.Equal(model.ApplicationStatus_OK, wrong.Status)
	r.Equal(common.HexToAddress(healthyDave), wrong.ConsensusAddress)
	r.Equal(model.VerificationMismatch, mismatch.Result)
	r.Equal(new("dave_application_address"), mismatch.Cause)

	app, err := iapplication.NewIApplication(common.HexToAddress(badAddress), s.ethClient)
	r.NoError(err)
	actual, err := app.GetOutputsMerkleRootValidator(&bind.CallOpts{
		Context: s.ctx, BlockNumber: new(big.Int).SetUint64(uint64(mismatch.Block)),
	})
	r.NoError(err)
	r.Equal(common.HexToAddress(badDave), actual)
	r.NotEqual(wrong.ConsensusAddress, actual)

	status, err := readApplicationStatus(s.ctx, badName)
	r.NoError(err)
	r.Equal("OK", firstStatusLine(status))
	r.Regexp(`(?m)^Registration verification: MISMATCH at block 0x[0-9a-f]+ \(dave_application_address\)$`, status)

	input, err := waitForInputProcessed(s.ctx, s.T(), healthyName, goodIndex)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	r.Equal(goodInputBlock, input.BlockNumber)
	control, err := readRuntimeValidationApplication(s.ctx, client, healthyName)
	r.NoError(err)
	r.Equal(common.HexToAddress(healthyDave), control.ConsensusAddress)
	r.Equal(model.ApplicationStatus_OK, control.Status)
	r.JSONEq("null", string(control.Verification.Registration))

	var epochs, inputs api.ListResponse[json.RawMessage]
	r.NoError(client.Call(s.ctx, "cartesi_listEpochs", api.ListEpochsParams{Application: badName}, &epochs))
	r.NoError(client.Call(s.ctx, "cartesi_listInputs", api.ListInputsParams{Application: badName}, &inputs))
	r.Empty(epochs.Data)
	r.Zero(epochs.Pagination.TotalCount)
	r.Empty(inputs.Data)
	r.Zero(inputs.Pagination.TotalCount)

	logCtx, cancelLogs := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancelLogs()
	r.NoError(pollUntil(logCtx, time.Second, func() (bool, error) {
		_, matches, err := readNodeLogMatches(s.logStart, time.Now(), []ExpectedLog{registrationError, protectionWait})
		return err == nil && matches[0] > 0 && matches[1] > 0, err
	}), "wait for the EVM Reader ERROR and the named PRT WARN")
}
