// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"io"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type daveStageReadMock struct {
	*MockDaveConsensus
}

func (m daveStageReadMock) ReadCurrentStage(ctx context.Context, head uint64) (*repository.PRTEpochStage, error) {
	args := m.MethodCalled("ReadCurrentStage", ctx, head)
	return args.Get(0).(*repository.PRTEpochStage), args.Error(1)
}

func TestDaveStageScanFollowsRegistrationAndSealBeforeOpenInputs(t *testing.T) {
	ctx := t.Context()
	const head = uint64(100)
	repo := mockDaveInputRepository{newMockRepository()}
	dave := newMockDaveConsensus()
	inputBox := newMockInputBox()
	app := newDaveAppContracts(inputBox, dave)
	app.application.IInputBoxBlock = 10
	app.application.Status = model.ApplicationStatus_OK
	app.daveConsensus = daveStageReadMock{dave}
	reader := &Service{client: canonicalTestClient{}, repository: repo}
	reader.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	contract := app.applicationContract.(*MockApplicationContract)
	source := repository.NewDaveInputSource(app.application)
	wrong := common.HexToAddress("0x12345")
	require.NotEqual(t, source.ConsensusAddress, wrong)
	contract.On(getOutputsMerkleRootValidatorMethod, protectedBlockRange(head, head+1)).Return(wrong, nil).Once()
	repo.On("RecordRegistrationMismatch", ctx, source, head, "consensus_address").Return(nil).Once()

	require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{app}, head))
	require.Zero(t, app.application.LastEpochCheckBlock)
	require.Empty(t, dave.Calls, "a registration mismatch must stop the seal, stage and open-input scans")
	require.Empty(t, inputBox.Calls)
	require.Len(t, repo.Calls, 1, "only the registration mismatch may be recorded")

	// Observe the same head again with the registered link restored.
	link := contract.On(getOutputsMerkleRootValidatorMethod, protectedBlockRange(head, head+1)).
		Return(source.ConsensusAddress, nil).Once()
	tournament := common.HexToAddress("0x1234")
	dave.On("GetDeploymentBlockNumber", blockRange(head, head+1)).Return(new(big.Int).SetUint64(head), nil).Once()
	expectApplicationDeployment(&app, head, head)
	dave.On("GetCurrentSealedEpoch", protectedBlockRange(head, head+1)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Twice()
	dave.On("RetrieveSealedEpochs", inputLogBlock(head)).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{makeSealedEpochEvent(0, 0, 0, head, tournament)}, nil).Once()
	seal := repo.On("StoreDaveSealedEpochs", ctx, source, uint64(0), head, mock.Anything).Return(nil).Once().NotBefore(link)
	stage := repository.PRTEpochStage{Event: repository.EpochEvent{Block: head, TransactionHash: common.HexToHash("0x9876")}}
	stageRead := dave.On("ReadCurrentStage", ctx, head).Return(&stage, nil).Once().NotBefore(seal)
	stageWrite := repo.On("StorePRTEpochStage", ctx, app.application.ID, stage).Return(nil).Once().NotBefore(stageRead)

	repo.On("GetLastNonOpenEpoch", ctx, app1Addr.Hex()).Return(&model.Epoch{
		Index: 0, FirstBlock: head, LastBlock: head, Status: model.EpochStatus_Closed,
	}, nil).Once().NotBefore(stageWrite)
	repo.On("GetEpoch", ctx, app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	repo.On("GetEventLastCheckBlock", ctx, app.application.ID, model.MonitoredEvent_InputAdded).Return(head-1, nil).Once()
	repo.On("GetNumberOfInputs", ctx, app1Addr.Hex()).Return(uint64(0), nil).Once()
	inputBox.On("GetNumberOfInputs", blockRange(head, head+1), app1Addr).Return(new(big.Int), nil).Once()
	repo.On("CreateDaveOpenEpochInputs", ctx, source, mock.Anything, head).Return(nil).Once()

	require.True(t, reader.scanDaveConsensusEpochsAndInputs(ctx, []appContracts{app}, head))
	require.Equal(t, head, app.application.LastEpochCheckBlock)
	contract.AssertExpectations(t)
	dave.AssertExpectations(t)
	repo.AssertExpectations(t)
	inputBox.AssertExpectations(t)
}
