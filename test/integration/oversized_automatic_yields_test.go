// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"math/big"
	"regexp"
	"strconv"

	"github.com/cartesi/rollups-node/internal/jsonrpc/api"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const fixtureAutomaticTxCapacity = 2_097_152

func (s *TerminalMachineStatesSuite) TestOversizedAutomaticYieldsWithMatchingRoot() {
	s.checkOversizedAutomaticYields(envOrDefault("CARTESI_TEST_OVERSIZED_AUTOMATIC_YIELDS_MATCH_DAPP_PATH",
		"applications/oversized-automatic-yields-match-dapp"), true)
}

func (s *TerminalMachineStatesSuite) TestOversizedAutomaticYieldsWithMismatchingRoot() {
	s.checkOversizedAutomaticYields(envOrDefault("CARTESI_TEST_OVERSIZED_AUTOMATIC_YIELDS_MISMATCH_DAPP_PATH",
		"applications/oversized-automatic-yields-mismatch-dapp"), false)
}

func (s *TerminalMachineStatesSuite) checkOversizedAutomaticYields(path string, matchingRoot bool) {
	s.T().Helper()
	ctx, cancel := context.WithTimeout(s.ctx, claimAcceptedTimeout)
	defer cancel()
	s.appName = uniqueAppName("oversized-automatic-yields")
	r := s.Require()
	appAddress, consensusAddress, err := deployApplicationWithConsensus(ctx, s.appName, path,
		terminalFixtureSaltFlag, uniqueSalt())
	r.NoError(err)
	index, _, err := sendInput(ctx, s.appName, "check capped bytes and output indexes")
	r.NoError(err)
	r.Zero(index)
	input, err := waitForInputProcessed(ctx, s.T(), s.appName, index)
	r.NoError(err)
	expectedLogs := []ExpectedLog{anvilBlockOutOfRangeAllowlist, {
		Pattern: regexp.MustCompile(`\bapplication=` + regexp.QuoteMeta(s.appName) +
			` address=(?i:` + regexp.QuoteMeta(appAddress) + `) request=advance` +
			` epoch_index=` + strconv.FormatUint(input.EpochIndex, 10) +
			` input_index=0 condition=automatic_yield_payload_truncated` +
			` declared_length=2097163 limit=2097152 output_count=1 report_count=1(?: |$)`),
		Level: LevelWarn, ExactlyOnce: true, Reason: "one warning covers both capped yields from this input",
	}}
	if !matchingRoot {
		expectedLogs = append(expectedLogs, iorDetectionExpectedLog(s.appName))
	}
	s.SetExpectedLogs(s.T(), expectedLogs...)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status)
	minePastEpochBoundary(ctx, s.T(), r, s.appName, input.EpochIndex)
	status := model.EpochStatus_ClaimComputed
	if matchingRoot {
		status = model.EpochStatus_ClaimAccepted
	}
	epoch, err := waitForEpochStatus(ctx, s.T(), s.appName, input.EpochIndex, status)
	r.NoError(err)
	r.True(epoch.Settles())
	outputs := s.checkOversizedAutomaticPayloads(ctx, input, epoch)
	r.Equal(matchingRoot, epoch.HasMatchingOutputsRoot())
	r.Equal(!matchingRoot, epoch.HasInvalidOutputsRoot())
	declaredLength, hasLength := epoch.DeclaredOutputsRootLength()
	r.True(hasLength)
	r.Equal(uint32(common.HashLength), declaredLength)
	r.NotNil(epoch.TxBufferDataBlock)
	wantDeclaredRoot := *epoch.CalculatedOutputsRoot
	if !matchingRoot {
		wantDeclaredRoot[0] ^= 1
	}
	r.Equal(wantDeclaredRoot, *epoch.TxBufferDataBlock)

	client := newIntegrationEthClient(ctx, s.T())
	defer client.Close()
	consensus, err := iconsensus.NewIConsensus(common.HexToAddress(consensusAddress), client)
	r.NoError(err)
	checkStatus := func(ctx context.Context, expected uint8) {
		claim, readErr := consensus.GetClaim(&bind.CallOpts{Context: ctx}, common.HexToAddress(appAddress),
			new(big.Int).SetUint64(epoch.LastBlock), *epoch.MachineHash)
		r.NoError(readErr)
		r.Equal(expected, claim.Status)
		if matchingRoot {
			r.Equal(wantDeclaredRoot, common.Hash(claim.StagedOutputsMerkleRoot))
		}
	}
	if matchingRoot {
		const acceptedClaimStatus = 2
		checkStatus(ctx, acceptedClaimStatus)
		app, err := iapplication.NewIApplicationCaller(common.HexToAddress(appAddress), client)
		r.NoError(err)
		for i := range outputs {
			output := &outputs[i]
			err := app.ValidateOutputHash(&bind.CallOpts{Context: ctx}, crypto.Keccak256Hash(output.RawData), outputValidityProof(output))
			r.NoError(err, "validate proof for output %d", output.Index)
		}
	} else {
		r.Equal("value", epoch.InvalidOutputsRootCause())
		observeIORPublicationWindow(ctx, s.T(), func(ctx context.Context) { checkStatus(ctx, 0) })
	}
}

func (s *TerminalMachineStatesSuite) checkOversizedAutomaticPayloads(
	ctx context.Context, input *model.Input, epoch *model.Epoch,
) []api.DecodedOutput {
	s.T().Helper()
	r := s.Require()
	capped := func(prefix string) []byte {
		payload := make([]byte, fixtureAutomaticTxCapacity)
		copy(payload, prefix)
		copy(payload[len(payload)-3:], []byte{0x9d, 0xe7, 0x51})
		return payload
	}
	wantOutputs := [][]byte{[]byte("before!!"), capped("oversize"), []byte("after!!!")}
	leaves := make([]common.Hash, len(wantOutputs))
	for i, payload := range wantOutputs {
		leaves[i] = crypto.Keccak256Hash(payload)
	}
	history := merkletest.NewOutputHistory(leaves)
	r.NotNil(epoch.CalculatedOutputsRoot)
	r.Equal(history.Root(), *epoch.CalculatedOutputsRoot)
	outputs, err := readOutputs(ctx, s.appName)
	r.NoError(err)
	r.Len(outputs.Data, len(wantOutputs))
	r.Equal(uint64(len(wantOutputs)), outputs.Pagination.TotalCount)
	for i, output := range outputs.Data {
		r.Equal(uint64(i), output.Index)
		r.Equal(input.Index, output.InputIndex)
		r.Equal(input.EpochIndex, output.EpochIndex)
		r.Len(output.RawData, len(wantOutputs[i]))
		r.True(bytes.Equal(wantOutputs[i], output.RawData), "unexpected stored bytes for output %d", i)
		r.NotNil(output.Hash)
		r.Equal(leaves[i], *output.Hash)
		r.Equal(history.Proof(uint64(i)), output.OutputHashesSiblings)
	}

	reports, err := readReports(ctx, s.appName)
	r.NoError(err)
	r.Len(reports.Data, 1)
	r.Equal(uint64(1), reports.Pagination.TotalCount)
	report := reports.Data[0]
	r.Zero(report.Index)
	r.Equal(input.Index, report.InputIndex)
	r.Equal(input.EpochIndex, report.EpochIndex)
	r.Len(report.RawData, fixtureAutomaticTxCapacity)
	r.True(bytes.Equal(capped("report!!"), report.RawData), "unexpected stored report bytes")
	return outputs.Data
}
