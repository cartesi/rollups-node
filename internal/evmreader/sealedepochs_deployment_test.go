// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"errors"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (s *SealedEpochsSuite) TestDaveScanWaitsForDeploymentAndResumes() {
	const (
		beforeDeployment uint64 = 90
		deploymentBlock  uint64 = 100
	)
	var output bytes.Buffer
	s.evmReader.Logger = slog.New(slog.NewTextHandler(&output, nil))
	app := appContracts{
		application: &model.Application{
			ID: 1, Name: "new-app", Status: model.ApplicationStatus_OK,
			IApplicationAddress: app1Addr, IConsensusAddress: consensusAddr,
			IInputBoxAddress: inputBoxAddr, IInputBoxBlock: 10,
		},
		inputSource: s.inputBox, daveConsensus: s.dave,
	}
	s.dave.On("GetDeploymentBlockNumber", blockRange(beforeDeployment, beforeDeployment+1)).
		Return(new(big.Int), bind.ErrNoCode).Once()

	// The absent contract must not prevent a later application from being scanned.
	otherInputBox := newMockInputBox()
	other := appContracts{
		application: &model.Application{
			ID: 2, Name: "existing-app", Status: model.ApplicationStatus_OK,
			IApplicationAddress: app2Addr, IConsensusAddress: consensusAddr, IInputBoxAddress: inputBoxAddr,
			LastEpochCheckBlock: beforeDeployment,
			LastInputCheckBlock: beforeDeployment - 1,
		},
		inputSource: otherInputBox,
	}
	s.repository.On("GetLastNonOpenEpoch", s.ctx, app2Addr.Hex()).Return(&model.Epoch{
		Index: 0, LastBlock: beforeDeployment - 1, Status: model.EpochStatus_Closed,
	}, nil).Once()
	s.repository.On("GetEpoch", s.ctx, app2Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	s.repository.On("GetEventLastCheckBlock", s.ctx, other.application.ID, model.MonitoredEvent_InputAdded).
		Return(beforeDeployment-1, nil).Once()
	s.repository.On("GetNumberOfInputs", s.ctx, app2Addr.Hex()).Return(uint64(0), nil).Once()
	otherInputBox.On("GetNumberOfInputs", blockRange(beforeDeployment, beforeDeployment+1), app2Addr).
		Return(new(big.Int), nil).Once()
	s.repository.On("CreateEpochsAndInputs", s.ctx, app2Addr.Hex(), mock.Anything, beforeDeployment).
		Return(nil).Once()

	apps := []appContracts{withDaveSourceFixture(app), withDaveSourceFixture(other)}
	s.True(s.evmReader.scanDaveConsensusEpochsAndInputs(s.ctx, apps, beforeDeployment))
	s.Equal(model.ApplicationStatus_OK, app.application.Status)
	s.Zero(app.application.LastEpochCheckBlock)
	s.Zero(app.application.LastInputCheckBlock)
	s.repository.AssertNotCalled(s.T(), "GetLastNonOpenEpoch", s.ctx, app1Addr.Hex())
	s.repository.AssertNumberOfCalls(s.T(), "UpdateApplicationStatus", 0)
	s.repository.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	s.repository.AssertCalled(s.T(), "CreateEpochsAndInputs", s.ctx, app2Addr.Hex(), mock.Anything, beforeDeployment)
	s.Empty(s.inputBox.Calls)
	s.NotContains(output.String(), "level=ERROR")
	s.repository.AssertExpectations(s.T())
	s.dave.AssertExpectations(s.T())
	otherInputBox.AssertExpectations(s.T())

	// The configured head now includes deployment. The same registered app must
	// ingest the constructor's sealed epoch and then create its open epoch.
	tournament := common.HexToAddress("0x1234")
	s.dave.On("GetDeploymentBlockNumber", blockRange(deploymentBlock, deploymentBlock+1)).
		Return(new(big.Int).SetUint64(deploymentBlock), nil).Once()
	expectApplicationDeployment(&app, deploymentBlock, deploymentBlock)
	sealed := &model.Epoch{
		Index: 0, FirstBlock: deploymentBlock, LastBlock: deploymentBlock,
		Status: model.EpochStatus_Closed, TournamentAddress: &tournament,
	}
	s.repository.On("GetLastNonOpenEpoch", s.ctx, app1Addr.Hex()).Return(sealed, nil).Once()
	s.repository.On("GetEpoch", s.ctx, app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
	s.dave.On("GetCurrentSealedEpoch", blockRange(deploymentBlock, deploymentBlock+1)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil).Twice()
	s.dave.On("RetrieveSealedEpochs", mock.MatchedBy(func(opts *bind.FilterOpts) bool {
		return opts.Start == deploymentBlock && opts.End != nil && *opts.End == deploymentBlock
	})).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
		makeSealedEpochEvent(0, 0, 0, deploymentBlock, tournament),
	}, nil).Once()
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, uint64(0), deploymentBlock,
		mock.MatchedBy(func(seals []repository.SealedEpoch) bool {
			return len(seals) == 1 && seals[0].Epoch.Index == 0 &&
				seals[0].Epoch.Status == model.EpochStatus_Closed && seals[0].Acceptance == nil
		})).Return(nil).Once()
	s.repository.On("GetEventLastCheckBlock", s.ctx, app.application.ID, model.MonitoredEvent_InputAdded).
		Return(deploymentBlock-1, nil).Once()
	s.repository.On("GetNumberOfInputs", s.ctx, app1Addr.Hex()).Return(uint64(0), nil).Once()
	s.inputBox.On("GetNumberOfInputs", blockRange(deploymentBlock, deploymentBlock+1), app1Addr).
		Return(new(big.Int), nil).Once()
	s.repository.On("CreateEpochsAndInputs", s.ctx, app1Addr.Hex(),
		mock.MatchedBy(func(epochs map[*model.Epoch][]*model.Input) bool {
			for epoch := range epochs {
				return len(epochs) == 1 && epoch.Index == 1 && epoch.Status == model.EpochStatus_Open
			}
			return false
		}), deploymentBlock).Return(nil).Once()

	s.True(s.evmReader.scanDaveConsensusEpochsAndInputs(s.ctx, []appContracts{withDaveSourceFixture(app)}, deploymentBlock))
	s.Equal(model.ApplicationStatus_OK, app.application.Status)
	s.repository.AssertNumberOfCalls(s.T(), "UpdateApplicationStatus", 0)
	s.repository.AssertExpectations(s.T())
	s.dave.AssertExpectations(s.T())
	s.inputBox.AssertExpectations(s.T())
}

func TestFailedSealedInitializationWaitsForDeploymentAgain(t *testing.T) {
	const deploymentBlock uint64 = 100
	for _, regressedHead := range []uint64{80, deploymentBlock - 1} {
		t.Run(new(big.Int).SetUint64(regressedHead).String(), func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			inputBox := newMockInputBox()
			var output bytes.Buffer
			r := &Service{client: canonicalTestClient{}, repository: repo}
			r.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app := newDaveAppContracts(inputBox, dave)
			app.application.IInputBoxBlock = 10
			app.application.Status = model.ApplicationStatus_OK
			tournament := common.HexToAddress("0x1234")
			dave.On("GetDeploymentBlockNumber", blockRange(deploymentBlock, deploymentBlock+1)).
				Return(new(big.Int).SetUint64(deploymentBlock), nil).Twice()
			expectApplicationDeployment(&app, deploymentBlock, deploymentBlock)
			dave.On("GetCurrentSealedEpoch", blockRange(deploymentBlock, deploymentBlock+1)).
				Return(makeSealedEpochResult(0, 0, 0, tournament), nil)
			filter := mock.MatchedBy(func(opts *bind.FilterOpts) bool {
				return opts.Start == deploymentBlock && opts.End != nil && *opts.End == deploymentBlock
			})
			dave.On("RetrieveSealedEpochs", filter).
				Return([]*idaveconsensus.IDaveConsensusEpochSealed{}, errors.New("log retrieval interrupted")).Once()

			require.False(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, deploymentBlock))
			require.Empty(t, repo.Calls, "a failed first scan must not persist the deployment floor")
			require.Zero(t, app.application.LastEpochCheckBlock)
			require.NotContains(t, output.String(), "sync initialized")
			require.Contains(t, output.String(), "log retrieval interrupted")
			output.Reset()

			dave.On("GetDeploymentBlockNumber", blockRange(regressedHead, regressedHead+1)).
				Return(new(big.Int), bind.ErrNoCode).Once()
			require.True(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, regressedHead))
			require.Empty(t, repo.Calls, "the open scan must not run before deployment is visible again")
			require.Zero(t, app.application.LastEpochCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
			require.Empty(t, output.String(), "ordinary deployment lag needs no Info or Error log")

			dave.On("RetrieveSealedEpochs", filter).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
				makeSealedEpochEvent(0, 0, 0, deploymentBlock, tournament),
			}, nil).Once()
			repo.On("StoreSealedEpochs", t.Context(), app.application.ID, uint64(0), deploymentBlock, mock.Anything).
				Return(nil).Once()
			repo.On("GetLastNonOpenEpoch", t.Context(), app1Addr.Hex()).Return(&model.Epoch{
				Index: 0, FirstBlock: deploymentBlock, LastBlock: deploymentBlock, Status: model.EpochStatus_Closed,
			}, nil).Once()
			repo.On("GetEpoch", t.Context(), app1Addr.Hex(), uint64(1)).Return(nil, nil).Once()
			repo.On("GetEventLastCheckBlock", t.Context(), app.application.ID, model.MonitoredEvent_InputAdded).
				Return(deploymentBlock-1, nil).Once()
			repo.On("GetNumberOfInputs", t.Context(), app1Addr.Hex()).Return(uint64(0), nil).Once()
			inputBox.On("GetNumberOfInputs", blockRange(deploymentBlock, deploymentBlock+1), app1Addr).
				Return(new(big.Int), nil).Once()
			repo.On("CreateEpochsAndInputs", t.Context(), app1Addr.Hex(), mock.Anything, deploymentBlock).Return(nil).Once()

			require.True(t, r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, deploymentBlock))
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
			require.Contains(t, output.String(), "sync initialized")
			require.NotContains(t, output.String(), "level=ERROR")
			repo.AssertExpectations(t)
			dave.AssertExpectations(t)
			inputBox.AssertExpectations(t)
		})
	}
}

// Epoch 0 holds the inputs that the application has when its consensus is
// deployed. They start at the earlier of the two deployment blocks, and not
// before the InputBox deployment. The reader never reads the input count of
// the application before that block.
func TestEpochZeroStartsAtEarlierDeployment(t *testing.T) {
	const head uint64 = 200
	for _, tc := range []struct {
		name        string
		inputBox    uint64
		application uint64
		consensus   uint64
		inputBlocks []uint64
		want        uint64
	}{
		{name: "application older than consensus", inputBox: 10, application: 60, consensus: 100,
			inputBlocks: []uint64{60, 80}, want: 60},
		{name: "application newer than consensus", inputBox: 10, application: 150, consensus: 100, want: 100},
		{name: "application older than InputBox", inputBox: 10, application: 5, consensus: 100, want: 10},
		{name: "zero InputBox block", inputBox: 0, application: 100, consensus: 100, want: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			inputBox := newMockInputBox()
			for _, m := range []*mock.Mock{&repo.Mock, &dave.Mock, &inputBox.Mock} {
				m.Test(t)
			}
			r := &Service{client: canonicalTestClient{}, repository: repo}
			r.Logger = testLogger(t)
			app := newDaveAppContracts(inputBox, dave)
			app.application.IInputBoxBlock = tc.inputBox
			application := newMockApplicationContract()
			application.On("GetDeploymentBlockNumber", blockRange(head, head+1)).
				Return(new(big.Int).SetUint64(tc.application), nil).Once()
			app.applicationContract = application

			upper := uint64(len(tc.inputBlocks))
			tournament := common.HexToAddress("0x1234")
			dave.On("GetDeploymentBlockNumber", blockRange(head, head+1)).
				Return(new(big.Int).SetUint64(tc.consensus), nil).Once()
			dave.On("GetCurrentSealedEpoch", protectedBlockRange(tc.consensus, head+1)).
				Return(makeSealedEpochResult(0, 0, upper, tournament), nil)
			dave.On("RetrieveSealedEpochs", inputLogBlock(tc.consensus)).Return(
				[]*idaveconsensus.IDaveConsensusEpochSealed{makeSealedEpochEvent(0, 0, upper, tc.consensus, tournament)}, nil).Once()
			for index, block := range tc.inputBlocks {
				end := tc.consensus + 1
				if index+1 < len(tc.inputBlocks) {
					end = tc.inputBlocks[index+1]
				}
				inputBox.On("GetNumberOfInputs", protectedBlockRange(block, end), app1Addr).
					Return(new(big.Int).SetUint64(uint64(index+1)), nil)
				inputBox.On("RetrieveInputs", inputLogBlock(block), []common.Address{app1Addr}, mock.Anything).
					Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, uint64(index), block)}, nil).Once()
			}
			var stored *repository.SealedEpoch
			repo.On("StoreSealedEpochs", t.Context(), app.application.ID, uint64(0), tc.consensus, mock.Anything).
				Run(func(args mock.Arguments) {
					seals := args.Get(4).([]repository.SealedEpoch)
					require.Len(t, seals, 1)
					stored = &seals[0]
				}).Return(nil).Once()
			repo.On("StoreSealedEpochs", t.Context(), app.application.ID, tc.consensus, head,
				[]repository.SealedEpoch(nil)).Return(nil).Once()

			require.NoError(t, r.processApplicationSealedEpochs(t.Context(), withCheckedDaveSource(app), head))
			require.NotNil(t, stored)
			require.Equal(t, tc.want, stored.Epoch.FirstBlock)
			require.Equal(t, tc.consensus, stored.Epoch.LastBlock)
			require.Len(t, stored.Inputs, len(tc.inputBlocks))
			for index, block := range tc.inputBlocks {
				require.Equal(t, uint64(index), stored.Inputs[index].Index)
				require.Equal(t, block, stored.Inputs[index].BlockNumber)
			}
			require.Equal(t, head, app.application.LastEpochCheckBlock)
			repo.AssertExpectations(t)
			dave.AssertExpectations(t)
			inputBox.AssertExpectations(t)
			application.AssertExpectations(t)
		})
	}
}

// The reader reads the application deployment block at the observation block,
// as it reads the consensus deployment block. An application with no code
// there is not visible yet, and the scan waits for it with no failure. A value
// that no deployed application can report fails the pass.
func TestEpochZeroWaitsForApplicationDeployment(t *testing.T) {
	const (
		head      uint64 = 200
		consensus uint64 = 100
	)
	for _, tc := range []struct {
		name    string
		block   *big.Int
		err     error
		scanOK  bool
		logText string
	}{
		{name: "no code", block: new(big.Int), err: bind.ErrNoCode, scanOK: true},
		{name: "zero", block: new(big.Int), logText: "invalid deployment block 0 at block 200"},
		{name: "after observation block", block: new(big.Int).SetUint64(head + 1),
			logText: "invalid deployment block 201 at block 200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockRepository()
			dave := newMockDaveConsensus()
			inputBox := newMockInputBox()
			for _, m := range []*mock.Mock{&repo.Mock, &dave.Mock, &inputBox.Mock} {
				m.Test(t)
			}
			var output bytes.Buffer
			r := &Service{client: canonicalTestClient{}, repository: repo}
			r.Logger = slog.New(slog.NewTextHandler(&output, nil))
			app := newDaveAppContracts(inputBox, dave)
			app.application.IInputBoxBlock = 10
			app.application.Status = model.ApplicationStatus_OK
			application := newMockApplicationContract()
			application.On("GetDeploymentBlockNumber", blockRange(head, head+1)).Return(tc.block, tc.err).Once()
			app.applicationContract = application
			dave.On("GetDeploymentBlockNumber", blockRange(head, head+1)).
				Return(new(big.Int).SetUint64(consensus), nil).Once()

			require.Equal(t, tc.scanOK,
				r.scanDaveConsensusEpochsAndInputs(t.Context(), []appContracts{withDaveSourceFixture(app)}, head))
			require.Empty(t, repo.Calls, "no seal, epoch or input is read or stored before epoch 0 has a first block")
			require.Empty(t, inputBox.Calls)
			dave.AssertNotCalled(t, "GetCurrentSealedEpoch", mock.Anything)
			require.Zero(t, app.application.LastEpochCheckBlock)
			require.Equal(t, model.ApplicationStatus_OK, app.application.Status)
			if tc.scanOK {
				require.Empty(t, output.String(), "ordinary deployment lag needs no Info or Error log")
			} else {
				require.Contains(t, output.String(), "level=ERROR")
				require.Contains(t, output.String(), tc.logText)
			}
			dave.AssertExpectations(t)
			application.AssertExpectations(t)
		})
	}
}
