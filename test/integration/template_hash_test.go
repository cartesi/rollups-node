// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

func (s *EchoAuthoritySuite) TestTemplateHashMismatchFailsOnlyTheApplication() {
	if !isNodeSelfManaged() {
		s.T().Skip("the test must pass the old setting to the managed node")
	}
	r := s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	s.T().Cleanup(func() {
		if isNodeSelfManaged() {
			stopSharedNode(s.T())
		}
		startSharedNode(s.T())
	})
	stopSharedNode(s.T())
	// A leftover setting must not bypass the mandatory template check.
	startSharedNodeWithEnv(s.T(), "CARTESI_FEATURE_MACHINE_HASH_CHECK_ENABLED=false")

	path := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	badName, goodName := uniqueAppName("wrong-template-hash"), uniqueAppName("correct-template-hash")
	badAddress, err := deployApplication(ctx, badName, path, "--register=false", "--salt", uniqueSalt())
	r.NoError(err)
	client, err := ethclient.DialContext(ctx, envOrDefault("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT", "http://localhost:8545"))
	r.NoError(err)
	defer client.Close()
	actual, err := ethutil.GetTemplateHash(ctx, client, common.HexToAddress(badAddress))
	r.NoError(err)
	registered := *actual
	registered[0] ^= 1

	quotedName := regexp.QuoteMeta(badName)
	reason := fmt.Sprintf("failed to create machine: machine hash mismatch: expected %s, got %s", registered.Hex(), actual.Hex())
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern: regexp.MustCompile(`Machine hash mismatch .*application=` + quotedName + ` .*machine-hash=` +
			actual.Hex() + ` expected-hash=` + registered.Hex() + `(?: |$)`),
		Level: LevelError, Required: true, Reason: "the Advancer reports both roots for the application that failed to load",
	}, ExpectedLog{
		Pattern: regexp.MustCompile(`Failed to create machine instance .*application=` + quotedName + ` .*error="` +
			regexp.QuoteMeta(reason) + `"`),
		Level: LevelError, Required: true, Reason: "the manager reports the same template load failure",
	})
	_, err = runCLI(ctx, "app", "register", "-n", badName, "-a", badAddress, "-t", path, "--template-hash", registered.Hex())
	r.NoError(err)
	s.appName = badName

	waitCtx, stopWait := context.WithTimeout(ctx, inputProcessingTimeout)
	defer stopWait()
	r.NoError(waitForApplicationStatus(waitCtx, s.T(), badName, model.ApplicationStatus_Failed.String()))
	status, err := readApplicationStatus(ctx, badName)
	r.NoError(err)
	r.Equal("FAILED", firstStatusLine(status))
	r.Contains(status, "Reason: failed to create machine instance: "+reason)

	_, err = deployApplication(ctx, goodName, path, "--salt", uniqueSalt())
	r.NoError(err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		s.NoError(disableApplication(cleanup, goodName), "disable the correctly registered control")
	}()
	index, block, err := sendInput(ctx, goodName, "correct template hash")
	r.NoError(err)
	input, err := waitForInputProcessed(ctx, s.T(), goodName, index)
	r.NoError(err)
	r.Equal(block, input.BlockNumber)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	status, err = readApplicationStatus(ctx, goodName)
	r.NoError(err)
	r.Equal("OK", firstStatusLine(status))
	r.NoError(sharedNode.waitForHealth(ctx, s.T()))
}
