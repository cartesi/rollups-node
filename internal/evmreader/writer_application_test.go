// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// applicationRecorder keeps the application object that each reader write
// receives and then passes the call to the embedded mock. The repository
// selects the row by the ID and the address of that object, so the reader
// must pass the object that it listed: a new object with the same address
// has ID 0 and selects no row.
type applicationRecorder struct {
	*MockRepository
	written []*model.Application
}

func (r *applicationRecorder) CreateEpochsAndInputs(
	ctx context.Context, app *model.Application, epochs map[*model.Epoch][]*model.Input, block uint64,
) error {
	r.written = append(r.written, app)
	return r.MockRepository.CreateEpochsAndInputs(ctx, app, epochs, block)
}

func (r *applicationRecorder) UpdateOutputsExecution(
	ctx context.Context, app *model.Application, outputs []*model.Output, block uint64,
) error {
	r.written = append(r.written, app)
	return r.MockRepository.UpdateOutputsExecution(ctx, app, outputs, block)
}

func (r *applicationRecorder) requireOneWriteOf(t *testing.T, listed *model.Application) {
	t.Helper()
	require.Len(t, r.written, 1)
	require.Same(t, listed, r.written[0], "the write must use the application object that the scan listed")
}

func TestInputScanWritesListedApplication(t *testing.T) {
	reader, app, repo, _ := inputScanFixture(t, scanEpochWrite, nil, func(mock.Arguments) {})
	recorder := &applicationRecorder{MockRepository: repo}
	reader.repository = recorder
	require.True(t, reader.scanIConsensusInputs(t.Context(), []appContracts{app}, 110))
	recorder.requireOneWriteOf(t, app.application)
}

func TestOutputScanWritesListedApplication(t *testing.T) {
	const head uint64 = 100
	repo := &applicationRecorder{MockRepository: newMockRepository()}
	contract := newMockApplicationContract()
	listed := &model.Application{
		ID: 1, Name: "output-writer", IApplicationAddress: app1Addr, LastOutputCheckBlock: head - 1,
	}
	event := *outputExecution0
	event.Raw.BlockNumber = head
	repo.On("GetNumberOfExecutedOutputs", mock.Anything, app1Addr.Hex()).Return(uint64(0), nil).Once()
	contract.On("GetNumberOfExecutedOutputs", blockFrom(head)).Return(big.NewInt(1), nil)
	contract.On("RetrieveOutputExecutionEvents", mock.Anything).
		Return([]*iapplication.IApplicationOutputExecuted{&event}, nil).Once()
	repo.On("GetOutput", mock.Anything, app1Addr.Hex(), event.OutputIndex).
		Return(&model.Output{Index: event.OutputIndex, RawData: bytes.Clone(event.Output)}, nil).Once()
	repo.On("UpdateOutputsExecution", mock.Anything, app1Addr.Hex(), mock.Anything, head).Return(nil).Once()
	reader := &Service{repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	require.True(t, reader.checkForOutputExecution(t.Context(),
		[]appContracts{{application: listed, applicationContract: contract}}, head))
	repo.requireOneWriteOf(t, listed)
	repo.AssertExpectations(t)
}

func TestDaveSealedEpochWritesListedApplication(t *testing.T) {
	const sealBlock uint64 = 50
	repo := &applicationRecorder{MockRepository: newMockRepository()}
	app := newDaveAppContracts(newMockInputBox(), newMockDaveConsensus())
	app.application.IInputBoxBlock = 10
	repo.On("GetEpoch", mock.Anything, app1Addr.Hex(), uint64(0)).Return(nil, nil).Once()
	repo.On("CreateEpochsAndInputs", mock.Anything, app1Addr.Hex(), mock.Anything, sealBlock-1).Return(nil).Once()
	reader := &Service{repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	event := makeSealedEpochEvent(0, 0, 0, sealBlock, common.HexToAddress("0x1234"))
	require.NoError(t, reader.processSealedEpochEvent(t.Context(), app, event))
	repo.requireOneWriteOf(t, app.application)
	repo.AssertExpectations(t)
}

func TestDaveOpenEpochWritesListedApplication(t *testing.T) {
	const head uint64 = 100
	repo := &applicationRecorder{MockRepository: newMockRepository()}
	inputBox := newMockInputBox()
	app := newDaveAppContracts(inputBox, newMockDaveConsensus())
	app.application.LastInputCheckBlock = head - 1
	repo.On("GetLastNonOpenEpoch", mock.Anything, app1Addr.Hex()).
		Return(&model.Epoch{Index: 0, LastBlock: head - 2, Status: model.EpochStatus_Closed}, nil).Once()
	repo.On("GetEpoch", mock.Anything, app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	repo.On("GetEventLastCheckBlock", mock.Anything, app.application.ID, model.MonitoredEvent_InputAdded).
		Return(head-1, nil).Once()
	repo.On("GetNumberOfInputs", mock.Anything, app1Addr.Hex()).Return(uint64(0), nil).Once()
	inputBox.On("GetNumberOfInputs", mock.Anything, app1Addr).Return(new(big.Int), nil)
	repo.On("CreateEpochsAndInputs", mock.Anything, app1Addr.Hex(), mock.Anything, head).Return(nil).Once()
	reader := &Service{repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	require.NoError(t, reader.processApplicationOpenEpoch(t.Context(), app, head))
	repo.requireOneWriteOf(t, app.application)
	repo.AssertExpectations(t)
}
