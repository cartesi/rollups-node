// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"time"

	"github.com/cartesi/rollups-node/cmd/cartesi-rollups-cli/util"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/common"
)

func (s *EchoAuthoritySuite) TestOnlyRegisteredRejectedTemplateAdvisesGuardian() {
	const guidance = "template must wait at a manual RX_ACCEPTED yield. No true epoch result can be accepted. " +
		"The guardian must foreclose before a false result is accepted: failed to create machine: last request yielded as rejected"
	r := s.Require()
	ctx, cancel := context.WithTimeout(s.ctx, inputProcessingTimeout)
	defer cancel()
	fixtures := envOrDefault("CARTESI_TEST_REJECTED_TEMPLATES_PATH", "applications/rejected-templates")
	registered, different := filepath.Join(fixtures, "1"), filepath.Join(fixtures, "2")
	registeredRoot, err := util.ReadRootHash(registered)
	r.NoError(err)
	differentRoot, err := util.ReadRootHash(different)
	r.NoError(err)
	r.NotEqual(registeredRoot, differentRoot)

	cases := []struct {
		name   string
		path   string
		reason string
	}{
		{uniqueAppName("registered-rejected-template"), registered, guidance},
		{uniqueAppName("different-rejected-template"), different,
			fmt.Sprintf("failed to create machine: machine hash mismatch: expected %s, got %s", registeredRoot.Hex(), differentRoot.Hex())},
	}
	expected := make([]ExpectedLog, 0, 1+len(cases))
	expected = append(expected, ExpectedLog{
		Pattern: regexp.MustCompile(`Machine hash mismatch .*application=` + regexp.QuoteMeta(cases[1].name) +
			` .*machine-hash=` + differentRoot.Hex() + ` expected-hash=` + registeredRoot.Hex() + `\s*$`),
		Level: LevelError, Required: true,
		Reason: "the local image has a different root",
	})
	for _, tc := range cases {
		expected = append(expected, ExpectedLog{
			Pattern: regexp.MustCompile(`Failed to create machine instance .*application=` + regexp.QuoteMeta(tc.name) +
				` .*error="` + regexp.QuoteMeta(tc.reason) + `"\s*$`),
			Level: LevelError, Required: true,
			Reason: "the node reports the cause of the template load failure",
		})
	}
	s.SetExpectedLogs(s.T(), expected...)

	client := newIntegrationEthClient(ctx, s.T())
	defer client.Close()
	for _, tc := range cases {
		s.Run(tc.name, func() {
			t, r := s.T(), s.Require()
			address, err := deployApplication(ctx, tc.name, registered, "--register=false", "--salt", uniqueSalt())
			r.NoError(err)
			root, err := ethutil.GetTemplateHash(ctx, client, common.HexToAddress(address))
			r.NoError(err)
			r.NotNil(root)
			r.Equal(registeredRoot, *root)
			_, err = runCLI(ctx, "app", "register", "-n", tc.name, "-a", address, "-t", tc.path, "--template-hash", root.Hex())
			r.NoError(err)
			defer func() {
				cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				s.NoError(disableApplication(cleanup, tc.name))
			}()

			index, block, err := sendInput(ctx, tc.name, "input to a template at a rejected yield")
			r.NoError(err)
			r.NoError(waitForApplicationStatus(ctx, t, tc.name, model.ApplicationStatus_Failed.String()))
			status, err := readApplicationStatus(ctx, tc.name)
			r.NoError(err)
			r.Equal("FAILED", firstStatusLine(status))
			r.Contains(status, "Reason: failed to create machine instance: "+tc.reason+"\n")
			if tc.path == different {
				r.NotContains(status, "The guardian must foreclose")
			}

			var input *model.Input
			r.NoError(pollUntil(ctx, time.Second, func() (bool, error) {
				var err error
				input, err = readInput(ctx, tc.name, index)
				if isCLIExitError(err) {
					return false, nil
				}
				return err == nil, err
			}))
			r.Equal(block, input.BlockNumber)
			r.Equal(model.InputCompletionStatus_None, input.Status)
			r.Nil(input.MachineHash)
		})
	}
}
