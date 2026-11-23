// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDaveCorruptionReasonIsNotLoggedAgainOnEveryScan(t *testing.T) {
	const head uint64 = 100
	repo := newMockRepository()
	var output bytes.Buffer
	r := &Service{client: canonicalTestClient{}, repository: repo}
	r.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := newDaveAppContracts(newMockInputBox(), nil)
	app.application.LastEpochCheckBlock = head
	app.application.Status = model.ApplicationStatus_OK
	repo.On("GetLastNonOpenEpoch", t.Context(), app1Addr.Hex()).Return(nil, nil).Twice()
	repo.On("UpdateApplicationStatus", t.Context(), app.application.ID, model.ApplicationStatus_Corrupted, mock.Anything).
		Return(nil).Once()

	require.True(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, head))
	require.Equal(t, model.ApplicationStatus_Corrupted, app.application.Status)
	require.Equal(t, 1, strings.Count(output.String(), "level=ERROR"), "the status helper logs the first corruption once")
	require.Contains(t, output.String(), "no non open epochs found")
	output.Reset()

	require.True(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, head))
	require.NotContains(t, output.String(), "level=ERROR", "the same terminal reason needs no repeated Error log")
	repo.AssertNotCalled(t, "GetEpoch", mock.Anything, mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}

func TestDaveStatusWriteFailureRemainsVisibleAndRetryable(t *testing.T) {
	const head uint64 = 100
	repo := newMockRepository()
	var output bytes.Buffer
	r := &Service{client: canonicalTestClient{}, repository: repo}
	r.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := newDaveAppContracts(newMockInputBox(), nil)
	app.application.LastEpochCheckBlock = head
	app.application.Status = model.ApplicationStatus_OK
	writeErr := errors.New("status database unavailable")
	repo.On("GetLastNonOpenEpoch", t.Context(), app1Addr.Hex()).Return(nil, nil).Twice()
	repo.On("UpdateApplicationStatus", t.Context(), app.application.ID, model.ApplicationStatus_Corrupted, mock.Anything).
		Return(writeErr).Twice()

	err := r.processApplicationOpenEpoch(t.Context(), app, head)
	require.ErrorIs(t, err, writeErr, "the marker must preserve the actual database error")
	require.ErrorIs(t, err, errApplicationStatusReported)
	require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
	output.Reset()

	require.False(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, head))
	require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
	require.Equal(t, 2, strings.Count(output.String(), "level=ERROR"), "retain the reason and the failed-write log")
	require.Contains(t, output.String(), "failed to update application status")
	require.Contains(t, output.String(), writeErr.Error())
	repo.AssertNotCalled(t, "GetEpoch", mock.Anything, mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}

func TestDaveTerminalApplicationStillLogsObservationFailure(t *testing.T) {
	const head uint64 = 100
	for _, sealed := range []bool{true, false} {
		name := daveOpenScan
		if sealed {
			name = daveSealedScan
		}
		t.Run(name, func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			var output bytes.Buffer
			r := &Service{client: canonicalTestClient{}, repository: repo}
			r.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app := newDaveAppContracts(newMockInputBox(), dave)
			app.application.LastEpochCheckBlock = head
			app.application.Status = model.ApplicationStatus_Corrupted
			readErr := errors.New("observation temporarily unavailable")
			if sealed {
				app.application.LastEpochCheckBlock--
				dave.On("GetCurrentSealedEpoch", blockRange(head-1, head)).Return(DaveCurrentSealedEpoch{}, readErr).Once()
			} else {
				repo.On("GetLastNonOpenEpoch", t.Context(), app1Addr.Hex()).Return(nil, readErr).Once()
			}

			require.False(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, head))
			require.Equal(t, 1, strings.Count(output.String(), "level=ERROR"))
			require.Contains(t, output.String(), readErr.Error())
			repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			repo.AssertExpectations(t)
			dave.AssertExpectations(t)
		})
	}
}

func TestDaveSealWriteRejectionKeepsSavedCursor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cause   error
		scanOK  bool
		logText string
	}{
		{name: "lock timeout", cause: repository.ErrLockTimeout, logText: "level=WARN"},
		{name: "source changed", cause: repository.ErrDaveInputSourceChanged, logText: "Dave input source changed"},
		{name: "disabled", cause: repository.ErrApplicationDisabled, scanOK: true},
		{name: "unexpected refusal", cause: repository.ErrNoUpdate, logText: "level=ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkDaveSealWriteRetry(t, tc.cause, tc.scanOK, tc.logText)
		})
	}
}

func checkDaveSealWriteRetry(t *testing.T, writeErr error, scanOK bool, logText string) {
	t.Helper()
	const block uint64 = 100
	ctx := t.Context()
	repo := mockDaveInputRepository{newMockRepository()}
	dave := newMockDaveConsensus()
	inputBox := newMockInputBox()
	var output bytes.Buffer
	reader := &Service{client: canonicalTestClient{}, repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := newDaveAppContracts(inputBox, dave)
	app.application.IInputBoxBlock = 10
	app.application.Status = model.ApplicationStatus_OK
	tournament := common.HexToAddress("0x1234")
	dave.On("GetDeploymentBlockNumber", blockRange(block, block+1)).Return(new(big.Int).SetUint64(block), nil).Twice()
	expectApplicationDeployment(&app, block, block)
	dave.On("GetCurrentSealedEpoch", protectedBlockRange(block, block+1)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Times(4)
	dave.On("RetrieveSealedEpochs", inputLogBlock(block)).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{makeSealedEpochEvent(0, 0, 0, block, tournament)}, nil).Twice()
	source := repository.DaveInputSource{DeploymentIdentity: repository.DeploymentIdentity{
		ApplicationID: 1, ApplicationAddress: app1Addr, ConsensusAddress: consensusAddr,
	}, InputBox: inputBoxAddr, ScanFloor: 10}
	repo.On("StoreDaveSealedEpochs", ctx, source, uint64(0), block, mock.Anything).
		Return(fmt.Errorf("storing seal: %w", writeErr)).Once()
	repo.On("StoreDaveSealedEpochs", ctx, source, uint64(0), block, mock.Anything).Return(nil).Once()
	repo.On("GetLastNonOpenEpoch", ctx, app1Addr.Hex()).Return(&model.Epoch{
		Index: 0, FirstBlock: 10, LastBlock: block, Status: model.EpochStatus_Closed,
	}, nil).Once()
	repo.On("GetEpoch", ctx, app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	repo.On("GetEventLastCheckBlock", ctx, app.application.ID, model.MonitoredEvent_InputAdded).
		Return(block-1, nil).Once()
	repo.On("GetNumberOfInputs", ctx, app1Addr.Hex()).Return(uint64(0), nil).Once()
	inputBox.On("GetNumberOfInputs", blockRange(block, block+1), app1Addr).Return(new(big.Int), nil).Once()
	repo.On("CreateDaveOpenEpochInputs", ctx, source, mock.Anything, block).Return(nil).Once()

	require.Equal(t, scanOK, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{withDaveSourceFixture(app)}, block))
	require.Zero(t, app.application.LastEpochCheckBlock)
	if logText == "" {
		require.Empty(t, output.String())
	} else {
		require.Contains(t, output.String(), logText)
	}
	if writeErr == repository.ErrLockTimeout || writeErr == repository.ErrDaveInputSourceChanged {
		require.Contains(t, output.String(), "retrying from the saved cursor")
		require.NotContains(t, output.String(), "level=ERROR")
	}
	repo.AssertNotCalled(t, "GetLastNonOpenEpoch", mock.Anything, mock.Anything)

	require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{withDaveSourceFixture(app)}, block))
	require.Equal(t, block, app.application.LastEpochCheckBlock)
	require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
	repo.AssertExpectations(t)
	dave.AssertExpectations(t)
	inputBox.AssertExpectations(t)
}

func TestDaveAcceptanceConflictWhileDivergedReportsOnce(t *testing.T) {
	repo := newMockRepository()
	var output bytes.Buffer
	reader := &Service{repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := &model.Application{ID: 1, IApplicationAddress: app1Addr, Enabled: true, Status: model.ApplicationStatus_OK}
	current := *app
	current.Status, current.Reason = model.ApplicationStatus_Diverged, new("previous divergence")
	repo.On("GetApplication", t.Context(), app1Addr.Hex()).Return(&current, nil).Twice()
	conflict := &repository.SealAcceptanceConflict{
		EpochIndex: 4,
		Acceptance: repository.EpochEvent{Block: 99, TransactionHash: common.HexToHash("0xabc")},
		Cause:      repository.ErrEpochEvidenceConflict,
	}
	for range 2 {
		err := reader.reportSealConflict(t.Context(), app, 100, conflict)
		require.ErrorIs(t, err, errApplicationStatusReported)
		require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
	}
	require.Equal(t, 1, strings.Count(output.String(), "condition=dave_seal_acceptance_conflict"))
	require.Contains(t, output.String(), "epoch_index=4 acceptance_block=99")
	require.Contains(t, output.String(), conflict.Acceptance.TransactionHash.Hex())
	require.Equal(t, model.ApplicationStatus_Diverged, app.Status)
	require.Equal(t, "previous divergence", *app.Reason)
	repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}

func TestDaveSealEvidenceConflictWhileDivergedReportsOnce(t *testing.T) {
	const block uint64 = 100
	ctx := t.Context()
	repo := newMockRepository()
	dave := newMockDaveConsensus()
	var output bytes.Buffer
	reader := &Service{client: canonicalTestClient{}, repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := newDaveAppContracts(newMockInputBox(), dave)
	app.application.Enabled = true
	app.application.IInputBoxBlock = 10
	app.application.Status = model.ApplicationStatus_Diverged
	app.application.Reason = new("prior divergence")
	tournament := common.HexToAddress("0x1234")
	dave.On("GetDeploymentBlockNumber", blockRange(block, block+1)).Return(new(big.Int).SetUint64(block), nil).Twice()
	expectApplicationDeployment(&app, block, block)
	dave.On("GetCurrentSealedEpoch", protectedBlockRange(block, block+1)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Times(4)
	dave.On("RetrieveSealedEpochs", inputLogBlock(block)).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{makeSealedEpochEvent(0, 0, 0, block, tournament)}, nil).Twice()
	conflict := fmt.Errorf("%w: different bounds for epoch 0", repository.ErrEpochEvidenceConflict)
	repo.On("StoreSealedEpochs", ctx, app.application.ID, uint64(0), block, mock.Anything).Return(conflict).Twice()
	repo.On("GetApplication", ctx, app.application.IApplicationAddress.Hex()).Return(app.application, nil).Twice()

	for range 2 {
		require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{withDaveSourceFixture(app)}, block))
		require.Zero(t, app.application.LastEpochCheckBlock)
	}
	require.Equal(t, 1, strings.Count(output.String(), "condition=dave_seal_evidence_conflict"))
	require.Contains(t, output.String(), "level=ERROR")
	require.Contains(t, output.String(), "different bounds for epoch 0")
	require.Equal(t, model.ApplicationStatus_Diverged, app.application.Status)
	require.Equal(t, "prior divergence", *app.application.Reason)
	repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	repo.AssertNotCalled(t, "GetLastNonOpenEpoch", mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
	dave.AssertExpectations(t)
}

type daveCurrentStageMock struct {
	*MockDaveConsensus
	stage *repository.PRTEpochStage
}

func (m daveCurrentStageMock) ReadCurrentStage(context.Context, uint64) (*repository.PRTEpochStage, error) {
	return m.stage, nil
}

func TestDaveStageLockRetryKeepsInputScan(t *testing.T) {
	ctx := t.Context()
	const head uint64 = 100
	repo := newMockRepository()
	dave := newMockDaveConsensus()
	inputBox := newMockInputBox()
	app := newDaveAppContracts(inputBox, dave)
	app.application.LastEpochCheckBlock = head
	app.application.Status = model.ApplicationStatus_OK
	stage := repository.PRTEpochStage{Event: repository.EpochEvent{Block: head, TransactionHash: common.HexToHash("0x1234")}}
	app.daveConsensus = daveCurrentStageMock{dave, &stage}
	var output bytes.Buffer
	reader := &Service{client: canonicalTestClient{}, repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(&output, nil))
	repo.On("StorePRTEpochStage", ctx, app.application.ID, stage).Return(repository.ErrLockTimeout).Once()
	repo.On("StorePRTEpochStage", ctx, app.application.ID, stage).Return(nil).Once()
	repo.On("GetLastNonOpenEpoch", ctx, app1Addr.Hex()).Return(&model.Epoch{
		Index: 0, FirstBlock: 10, LastBlock: head, Status: model.EpochStatus_Closed,
	}, nil).Twice()
	repo.On("GetEpoch", ctx, app1Addr.Hex(), uint64(1)).Return(nil, nil).Twice()
	repo.On("GetEventLastCheckBlock", ctx, app.application.ID, model.MonitoredEvent_InputAdded).Return(head-1, nil).Twice()
	repo.On("GetNumberOfInputs", ctx, app1Addr.Hex()).Return(uint64(0), nil).Twice()
	inputBox.On("GetNumberOfInputs", blockRange(head, head+1), app1Addr).Return(new(big.Int), nil).Twice()
	repo.On("CreateEpochsAndInputs", ctx, app1Addr.Hex(), mock.Anything, head).Return(nil).Twice()

	require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{app}, head))
	require.Contains(t, output.String(), "level=WARN")
	require.Contains(t, output.String(), "condition=dave_stage_lock_timeout")
	require.NotContains(t, output.String(), "dave_stage_evidence_incomplete")
	require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{app}, head))
	require.Empty(t, reader.stageWarnings)
	repo.AssertExpectations(t)
	inputBox.AssertExpectations(t)
}
