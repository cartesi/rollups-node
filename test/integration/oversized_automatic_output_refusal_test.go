// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"regexp"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	jsonrpcclient "github.com/cartesi/rollups-node/pkg/jsonrpc/client"
)

func (s *TerminalMachineStatesSuite) TestOversizedAutomaticOutputRefused() {
	require := s.Require()
	s.appName = uniqueAppName("oversized-output")
	const reason = "automatic yield 2 payload length 2097159 exceeds CMIO transmit buffer capacity 2097152"
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern:  regexp.MustCompile("Error executing advance.*application=" + regexp.QuoteMeta(s.appName) + ".*" + reason),
		Level:    LevelError,
		Reason:   "the advancer reports a refused oversized output",
		Required: true,
	}, ExpectedLog{
		Pattern: regexp.MustCompile("Tick.*" + reason),
		Level:   LevelError,
		Reason:  "the service reports the failed advance",
	})

	template := envOrDefault("CARTESI_TEST_OVERSIZED_AUTOMATIC_YIELDS_MATCH_DAPP_PATH",
		"applications/oversized-automatic-yields-match-dapp")
	_, err := deployApplication(s.ctx, s.appName, template, terminalFixtureSaltFlag, uniqueSalt())
	require.NoError(err)
	index, _, err := sendInput(s.ctx, s.appName, "oversized-output")
	require.NoError(err)
	require.Zero(index)

	process, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	rpc := jsonrpcclient.NewClient(envOrDefault("CARTESI_JSONRPC_API_URL", "http://localhost:10011/rpc"))
	var application *model.Application
	err = pollUntil(process, 500*time.Millisecond, func() (bool, error) {
		application = s.getApplication(rpc)
		return application.Status == model.ApplicationStatus_Failed || application.ProcessedInputs > 0, nil
	})
	require.NoError(err)
	require.Equal(model.ApplicationStatus_Failed, application.Status)
	require.NotNil(application.Reason)
	require.Contains(*application.Reason, reason)
	require.Zero(application.ProcessedInputs)

	input, err := waitForInputIndexed(process, s.T(), s.appName, index)
	require.NoError(err)
	require.Equal(model.InputCompletionStatus_None, input.Status)
	require.Nil(input.MachineHash)
	require.Nil(input.TxBufferDataBlock)
	outputs, err := readOutputs(s.ctx, s.appName)
	require.NoError(err)
	require.Zero(outputs.Pagination.TotalCount, "the short output before the refusal must not be stored")
	reports, err := readReports(s.ctx, s.appName)
	require.NoError(err)
	require.Zero(reports.Pagination.TotalCount)
}
