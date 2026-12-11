// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/suite"
)

type EchoAuthoritySuite struct {
	suite.Suite
	LogChecker
	ctx     context.Context
	cancel  context.CancelFunc
	appName string
}

func TestEchoAuthority(t *testing.T) {
	suite.Run(t, new(EchoAuthoritySuite))
}

func (s *EchoAuthoritySuite) SetupSuite() {
	s.ctx, s.cancel = context.WithTimeout(context.Background(), 10*time.Minute)
}

func (s *EchoAuthoritySuite) TearDownSuite() {
	s.cancel()
}

func (s *EchoAuthoritySuite) SetupTest() {
	s.StartLogCapture()
	s.appName = ""
}

func (s *EchoAuthoritySuite) TearDownTest() {
	if s.appName != "" {
		s.T().Logf("Disabling application %s", s.appName)
		if err := disableApplication(s.ctx, s.appName); err != nil {
			s.T().Errorf("failed to disable application %s: %v", s.appName, err)
		}
	}
	s.CheckLogs(s.T())
}

// TestEchoAuthorityLifecycle tests the full L1->Machine->L1 pipeline:
// deploy, send input, verify outputs, wait for claim, execute voucher, validate notice.
func (s *EchoAuthoritySuite) TestEchoAuthorityLifecycle() {
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("echo-authority")

	runEchoLifecycleTest(s.ctx, s.T(), s.Require(), echoLifecycleConfig{
		AppName:  s.appName,
		DappPath: dappPath,
		Payload:  "hello cartesi",
	})

	versionCheckDone := timed(s.T(), "Authority runtime version assertion")
	requireRuntimeValidationStartupVersion(s.ctx, s.T(), runtimeValidationRPCClient())
	versionCheckDone()

	s.T().Log("=== Authority lifecycle complete: L1 → Machine → Proofs → L1 execution verified ===")
}

func (s *EchoAuthoritySuite) TestExecutionParametersRejectUnknownKeys() {
	const input = `{"advance_inc_cycles":"0x10","inspect_inc_cycles":"0x10","snapshot_gap_input":"0x1"}`
	const want = `json: unknown field "snapshot_gap_input"`
	fixture := filepath.Join(s.T().TempDir(), "execution-parameters.json")
	s.Require().NoError(os.WriteFile(fixture, []byte(input), 0600))
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")

	s.Run("deploy", func() {
		_, err := deployApplication(s.ctx, uniqueAppName("strict-deploy"), dappPath,
			"--salt", uniqueSalt(), "--execution-parameters-file", fixture)
		s.Require().ErrorContains(err, want)
	})

	s.appName = uniqueAppName("strict-execution-parameters")
	address, err := deployApplication(s.ctx, s.appName, dappPath, "--salt", uniqueSalt())
	s.Require().NoError(err)
	s.Run("register", func() {
		_, err := runCLI(s.ctx, "app", "register", "--name", uniqueAppName("strict-register"), "--address", address,
			"--template-path", dappPath, "--execution-parameters-file", fixture)
		s.Require().ErrorContains(err, want)
	})

	s.Run("load", func() {
		ctx, cancel := context.WithTimeout(s.ctx, cliCommandTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, cliBinary, "app", "execution-parameters", "load", s.appName)
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		s.Require().ErrorAs(err, &exitErr)
		s.Require().Contains(string(output), want)
	})
}

// TestInspect verifies the inspect API happy path: a deployed echo-dapp
// returns the payload as a report with status Accepted. No errors are
// expected in the node logs — the polling loop gets 503 (machine not
// ready) until the advancer creates the machine, which is logged at
// WARN level, not ERR.
func (s *EchoAuthoritySuite) TestInspect() {
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	s.appName = uniqueAppName("echo-inspect")

	s.T().Logf("Deploying echo-dapp %s for inspect test", s.appName)
	_, err := deployApplication(s.ctx, s.appName, dappPath, "--salt", uniqueSalt())
	s.Require().NoError(err, "deploy echo-dapp")

	// Wait for the machine to be ready by polling inspect until it succeeds.
	s.T().Log("Waiting for inspect to become available...")
	var result *inspectResult
	deadline := time.After(2 * time.Minute)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		result, err = inspectApplication(s.ctx, s.appName, "hello")
		if err == nil {
			break
		}
		select {
		case <-deadline:
			s.Require().NoError(err, "inspect did not become available within timeout")
		case <-ticker.C:
		}
	}

	s.Require().Equal("Accepted", result.Status)
	s.Require().Len(result.Reports, 1, "echo-dapp should return 1 report")
	s.Equal(hexutil.Encode([]byte("hello")), result.Reports[0].Payload)
	s.T().Logf("Inspect returned status=%s reports=%d", result.Status, len(result.Reports))
	s.T().Log("=== Inspect happy path complete ===")
}

// TestInspectNotFound verifies that inspecting a non-existent application
// returns an error from the CLI and that the node logs the event at Info
// level (404 is a client error, not a server fault). The Required
// expected log ensures the test fails if the node does NOT emit the
// corresponding log entry.
func (s *EchoAuthoritySuite) TestInspectNotFound() {
	s.SetExpectedLogs(s.T(), ExpectedLog{
		Pattern:  regexp.MustCompile(`Application not found`),
		Level:    LevelInfo,
		Reason:   "intentional inspect of non-existent application",
		Required: true,
	})

	s.T().Log("Inspecting non-existent application (should fail with 404)...")
	_, err := inspectApplication(s.ctx, "nonexistent-app-12345", "hello")
	s.Require().Error(err, "inspect of non-existent app should fail")
	s.T().Logf("Got expected error: %v", err)
	s.T().Log("=== Inspect not-found test complete ===")
}
