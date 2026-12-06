// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Only the wait for a deployment logs at DEBUG. A cursor above the head is a
// head regression after the admission saw the deployment, so it logs at WARN.
func TestInputScanLowerHeadLogsOnlyDeploymentWaitAtDebug(t *testing.T) {
	const (
		head      uint64 = 90
		waitMsg          = `msg="Skipping application before its deployment is visible"`
		lowerHead        = `msg="Input search skipped: most recent block is lower than the last processed one"`
	)
	for _, test := range []struct {
		name          string
		inputBoxBlock uint64
		cursor        uint64
		wantLevel     slog.Level
		wantMsg       string
	}{
		{name: "InputBox not visible", inputBoxBlock: 100, wantLevel: slog.LevelDebug, wantMsg: waitMsg},
		{name: "application not visible", inputBoxBlock: 10, wantLevel: slog.LevelDebug, wantMsg: waitMsg},
		{name: "head regressed below first cursor", inputBoxBlock: 100, cursor: 99, wantLevel: slog.LevelWarn, wantMsg: lowerHead},
		{name: "previous scan above deployment", inputBoxBlock: 100, cursor: 101, wantLevel: slog.LevelWarn, wantMsg: lowerHead},
		{name: "head regressed after deployment", inputBoxBlock: 10, cursor: 100, wantLevel: slog.LevelWarn, wantMsg: lowerHead},
		{name: "no deployment evidence", cursor: 100, wantLevel: slog.LevelWarn, wantMsg: lowerHead},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newMockRepository()
			contract := &MockApplicationContract{}
			var output bytes.Buffer
			r := &Service{repository: repo}
			r.Logger = slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
			app := inputUnitApp(1, inputBoxAddr, test.cursor)
			app.application.IInputBoxBlock = test.inputBoxBlock
			app.applicationContract = contract
			if test.cursor == 0 {
				if test.inputBoxBlock <= head {
					contract.On("GetDeploymentBlockNumber", blockRange(head, head+1)).Return(new(big.Int), bind.ErrNoCode).Once()
				}
				admitted, ok := r.admitApplications(t.Context(), []appContracts{app}, head)
				require.True(t, ok)
				require.Empty(t, admitted)
			} else {
				require.Empty(t, r.buildIConsensusInputScanUnits([]appContracts{app}, head))
			}

			require.Contains(t, output.String(), "level="+test.wantLevel.String()+" "+test.wantMsg)
			if test.wantLevel == slog.LevelDebug {
				require.NotContains(t, output.String(), "level=WARN")
			}
			require.Equal(t, test.cursor, app.application.LastInputCheckBlock)
			repo.AssertExpectations(t)
			contract.AssertExpectations(t)
		})
	}
}

func TestIConsensusPredeploymentObservationDoesNotCorrupt(t *testing.T) {
	const (
		head        uint64 = 90
		epochLength uint64 = 10
	)
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		for _, test := range []struct {
			name          string
			inputBoxBlock uint64
		}{
			{name: "InputBox not yet visible", inputBoxBlock: 100},
			{name: "existing InputBox", inputBoxBlock: 10},
		} {
			t.Run(consensus.String()+"/"+test.name, func(t *testing.T) {
				repo := newMockRepository()
				inputBox := newMockInputBox()
				applicationContract := newMockApplicationContract()
				r := &Service{repository: repo}
				r.Logger = testLogger(t)
				app := appContracts{
					application: &model.Application{
						ID: 1, Name: "new-app", Enabled: true, Status: model.ApplicationStatus_OK, ConsensusType: consensus,
						IApplicationAddress: app1Addr, IConsensusAddress: consensusAddr,
						IInputBoxAddress: inputBoxAddr, IInputBoxBlock: test.inputBoxBlock, EpochLength: epochLength,
					},
					applicationContract: applicationContract, inputSource: inputBox,
				}
				// Registration saw the application at latest, but this configured
				// head does not show its deployment. The admission step reads it
				// only when the InputBox is visible, and no scanner reads the
				// application before its admission.
				if test.inputBoxBlock <= head {
					applicationContract.On("GetDeploymentBlockNumber", blockRange(head, head+1)).
						Return(new(big.Int), bind.ErrNoCode).Once()
				}

				require.True(t, r.runBlockScanners(t.Context(), []appContracts{app}, head))
				require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
				require.Zero(t, app.application.LastInputCheckBlock)
				require.Zero(t, app.application.LastOutputCheckBlock)
				require.Zero(t, app.application.LastForecloseCheckBlock)
				repo.AssertNotCalled(t, "UpdateEventLastCheckBlock", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				repo.AssertNotCalled(t, "CreateEpochsAndInputs", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
				inputBox.AssertNotCalled(t, "RetrieveInputs", mock.Anything, mock.Anything, mock.Anything)
				applicationContract.AssertNotCalled(t, "IsForeclosed", mock.Anything)
				repo.AssertExpectations(t)
				inputBox.AssertExpectations(t)
				applicationContract.AssertExpectations(t)
			})
		}
	}
}
