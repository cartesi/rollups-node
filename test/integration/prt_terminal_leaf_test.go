// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// The deployed leaf tournament must accept a proof from the full node for a
// real input that ends in an unexpected yield. The witness must open that
// input, so a win in the epoch's padding does not satisfy this test.
func runUnexpectedYieldPlaysToTheLeaf(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), passiveObserverTimeout)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	var logs LogChecker
	logs.StartLogCapture()
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist, terminalExecutionExpectedLog)
	t.Cleanup(func() { logs.CheckLogs(t) })

	path := envOrDefault("CARTESI_TEST_UNEXPECTED_YIELD_DAPP_PATH", "applications/unexpected-yield-dapp")
	d, app, input := prepareActiveDisputeInput(ctx, t, client, path)
	require.Equal(t, model.InputCompletionStatus_UnexpectedYield, input.Status)
	require.Equal(t, model.ApplicationStatus_UnexpectedYield, app.Status)
	require.True(t, d.epoch.MachineStopped)
	require.NotNil(t, input.MachineHash)
	require.Equal(t, input.MachineHash, d.epoch.MachineHash)
	d.state = d.start // The other test commitment repeats the known pre-input state.
	require.NotEqual(t, *input.MachineHash, d.state)

	dispute := openFirstLeafDispute(ctx, t, client, &logs, d, terminalExecutionExpectedLog)
	childCtx, childCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer childCancel()
	var nodeChild common.Hash
	require.NoError(t, pollUntil(childCtx, passiveObserverPoll, func() (bool, error) {
		standing, err := dispute.child.TournamentStanding(&bind.CallOpts{Context: childCtx})
		if err != nil {
			return false, err
		}
		if standing.HasCandidate {
			nodeChild = common.Hash(standing.Candidate)
		}
		return nodeChild != (common.Hash{}), nil
	}), "the node must join the child with its terminal input")
	searchFrom := dispute.playLeaf(nodeChild)
	win := d.requireLeafWin(dispute.childAddress, searchFrom)

	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := abi.Methods["winLeafMatch"]
	args, err := method.Inputs.Unpack(win.Data()[len(method.ID):])
	require.NoError(t, err)
	witness, ok := args[len(args)-1].([]byte)
	require.True(t, ok)
	require.NotEmpty(t, input.RawData)
	require.Greater(t, len(witness), 8+len(input.RawData))
	require.Equal(t, uint64(len(input.RawData)), binary.BigEndian.Uint64(witness))
	require.Equal(t, input.RawData, witness[8:8+len(input.RawData)])
}
