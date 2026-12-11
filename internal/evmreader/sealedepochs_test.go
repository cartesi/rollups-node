// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"bytes"
	"context"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/config"
	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type SealedEpochsSuite struct {
	suite.Suite
	ctx        context.Context
	cancel     context.CancelFunc
	repository *MockRepository
	inputBox   *MockInputBox
	dave       *MockDaveConsensus
	evmReader  *Service
}

func TestSealedEpochsSuite(t *testing.T) {
	suite.Run(t, new(SealedEpochsSuite))
}

func (s *SealedEpochsSuite) SetupSuite() {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	config.SetDefaults()
}

func (s *SealedEpochsSuite) TearDownSuite() {
	s.cancel()
}

func (s *SealedEpochsSuite) SetupTest() {
	s.repository = newMockRepository()
	s.inputBox = newMockInputBox()
	s.dave = newMockDaveConsensus()

	s.evmReader = &Service{
		client:         canonicalTestClient{},
		repository:     s.repository,
		defaultBlock:   DefaultBlock_Latest,
		hasEnabledApps: true,
	}

	logLevel, err := config.GetLogLevel()
	s.Require().NoError(err)
	serviceArgs := &service.BaseConfigs{Name: "evm-reader", LogLevel: logLevel}
	service.InitServiceTemplate(&s.evmReader.BaseTemplate, serviceArgs)
}

// TestProcessSealedEpochFindsInputAtOverlapBlock verifies that when an input
// is added at the same block where the previous epoch was sealed (the overlap
// block in PRT's block boundary design), the sealed epoch processing correctly
// finds it. Without the fix, the search would start from lastInputCheckBlock+1,
// skipping the overlap block entirely.
func (s *SealedEpochsSuite) TestProcessSealedEpochFindsInputAtOverlapBlock() {
	const (
		sealBlock0 uint64 = 100 // Epoch 0 sealed here
		sealBlock1 uint64 = 200 // Epoch 1 sealed here
	)

	tournamentAddr := common.HexToAddress("0xAAAA")

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = 10

	// Epoch 0 was already stored with LastBlock=100 and InputIndexUpperBound=3.
	// An earlier open-epoch scan can already have reached block 100, so its
	// input cursor must not determine where this sealed-epoch scan starts.
	//
	// Now epoch 1 is sealed at block 200:
	//   FirstBlock = prevEpoch.LastBlock = 100 (PRT overlap)
	//   InputIndexLowerBound = 3, InputIndexUpperBound = 4
	//
	// Input index 3 was added at block 100 (same block as epoch 0 seal, later tx).
	// The search must start from epoch.FirstBlock=100 (not lastInputCheckBlock+1=101)
	// to find this input.

	app.application.LastEpochCheckBlock = sealBlock0
	app.application.LastInputCheckBlock = sealBlock0
	sealedEvent := makeSealedEpochEvent(1, 3, 4, sealBlock1, tournamentAddr)
	s.expectSealedTransition(sealBlock0, sealedEvent)

	// Epoch 0 exists (the previous epoch) — needed to compute FirstBlock.
	s.repository.On("GetEpoch", mock.Anything, mock.Anything, uint64(0)).
		Return(&Epoch{
			Index:                0,
			FirstBlock:           10,
			LastBlock:            sealBlock0,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 3,
		}, nil)

	// On-chain: 3 inputs at block 99, 4 inputs from block 100 onward
	// (input 3 was added at block 100, same block as epoch 0 seal).
	s.inputBox.Unset("GetNumberOfInputs")
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() < sealBlock0
		}),
		mock.Anything,
	).Return(big.NewInt(3), nil)
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() >= sealBlock0
		}),
		mock.Anything,
	).Return(big.NewInt(4), nil)

	// Input 3 is at block 100 (the overlap block).
	overlapInput := makeInputEvent(app1Addr, 3, sealBlock0)
	s.inputBox.Unset("RetrieveInputs")
	s.inputBox.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool {
			return opts.Start == sealBlock0
		}),
		mock.Anything,
		mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{overlapInput}, nil)

	// No inputs at other blocks in the range.
	s.inputBox.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool {
			return opts.Start != sealBlock0
		}),
		mock.Anything,
		mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{}, nil)

	var storedInputs []*Input
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, sealBlock0, sealBlock1, mock.Anything).
		Run(func(args mock.Arguments) {
			seals := args.Get(4).([]repository.SealedEpoch)
			s.Require().Len(seals, 1)
			s.Require().Equal(sealBlock0, seals[0].Epoch.FirstBlock)
			s.Require().Equal(&repository.EpochEvent{Block: sealBlock1, TransactionHash: sealedEvent.Raw.TxHash}, seals[0].Acceptance)
			storedInputs = seals[0].Inputs
		}).Return(nil).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), sealBlock1)
	s.Require().NoError(err)
	s.Require().Len(storedInputs, 1, "should find exactly one input")
	s.Require().Equal(uint64(3), storedInputs[0].Index, "input should have index 3")
	s.Require().Equal(sealBlock0, storedInputs[0].BlockNumber, "input should be at the overlap block")
}

func (s *SealedEpochsSuite) TestCatchUpForeclosedSealedEpochsAdvancesCursor() {
	const (
		lastEpochCheckBlock uint64 = 50
		forecloseBlock      uint64 = 70
	)

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.Name = "test-prt-app"
	app.application.ConsensusType = Consensus_PRT
	app.application.ForecloseBlock = forecloseBlock
	app.application.LastEpochCheckBlock = lastEpochCheckBlock
	app.application.LastInputCheckBlock = forecloseBlock
	app.application.LastOutputCheckBlock = lastEpochCheckBlock

	currentSealedEpoch := DaveCurrentSealedEpoch{
		EpochNumber:          big.NewInt(2),
		InputIndexLowerBound: big.NewInt(0),
		InputIndexUpperBound: big.NewInt(0),
		Tournament:           common.Address{},
	}
	s.dave.On("GetCurrentSealedEpoch", mock.Anything).
		Return(currentSealedEpoch, nil)

	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, lastEpochCheckBlock, forecloseBlock,
		[]repository.SealedEpoch(nil)).Return(nil).Once()

	s.evmReader.scanDaveConsensusEpochsAndInputs(s.ctx, []appContracts{withDaveSourceFixture(app)}, forecloseBlock+10)

	s.repository.AssertExpectations(s.T())
	s.dave.AssertExpectations(s.T())
}

func (s *SealedEpochsSuite) TestTerminalDaveConsensusAppProcessesOpenEpochToForeclosure() {
	const forecloseBlock uint64 = 70

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.Name = "test-prt-app"
	app.application.ConsensusType = Consensus_PRT
	app.application.Status = ApplicationStatus_MachineHalted
	app.application.ForecloseBlock = forecloseBlock
	app.application.LastEpochCheckBlock = forecloseBlock
	app.application.LastInputCheckBlock = forecloseBlock - 1

	s.repository.On("GetLastNonOpenEpoch",
		mock.Anything, app.application.IApplicationAddress.String()).
		Return(&Epoch{
			Index:                2,
			LastBlock:            50,
			InputIndexUpperBound: 0,
		}, nil).Once()
	s.repository.On("GetEpoch",
		mock.Anything, app.application.IApplicationAddress.Hex(), uint64(3)).
		Return(nil, nil).Once()
	s.repository.On("GetEventLastCheckBlock",
		mock.Anything, app.application.ID, MonitoredEvent_InputAdded).
		Return(forecloseBlock-1, nil).Once()
	s.repository.On("GetNumberOfInputs",
		mock.Anything, app.application.IApplicationAddress.String()).
		Return(uint64(0), nil).Once()
	s.inputBox.On("GetNumberOfInputs", mock.Anything, app.application.IApplicationAddress).
		Return(big.NewInt(0), nil)
	s.repository.On("CreateEpochsAndInputs",
		mock.Anything,
		app.application.IApplicationAddress.String(),
		mock.MatchedBy(func(epochInputs map[*Epoch][]*Input) bool {
			if len(epochInputs) != 1 {
				return false
			}
			for epoch, inputs := range epochInputs {
				return epoch.Status == EpochStatus_Open &&
					epoch.Index == 3 &&
					epoch.LastBlock == forecloseBlock &&
					len(inputs) == 0
			}
			return false
		}),
		forecloseBlock,
	).Return(nil).Once()

	s.evmReader.scanDaveConsensusEpochsAndInputs(s.ctx, []appContracts{withDaveSourceFixture(app)}, forecloseBlock+10)

	s.repository.AssertExpectations(s.T())
	s.inputBox.AssertExpectations(s.T())
	s.dave.AssertNumberOfCalls(s.T(), "GetCurrentSealedEpoch", 0)
}

func (s *SealedEpochsSuite) TestDaveConsensusWithMissingInputBoxAdapterDoesNotPanic() {
	var logs bytes.Buffer
	s.evmReader.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	app := appContracts{
		application: &Application{
			ID:                  1,
			Name:                "missing-input-box-adapter-prt-app",
			IApplicationAddress: app1Addr,
			IInputBoxAddress:    inputBoxAddr,
			ConsensusType:       Consensus_PRT,
			Status:              ApplicationStatus_OK,
		},
		daveConsensus: s.dave,
	}

	s.NotPanics(func() {
		s.evmReader.scanDaveConsensusEpochsAndInputs(
			s.ctx, []appContracts{app}, 100)
	})
	s.Contains(logs.String(), "InputBox adapter is missing")
	s.Equal(ApplicationStatus_OK, app.application.Status)
	s.dave.AssertNotCalled(s.T(), "GetCurrentSealedEpoch")
	s.repository.AssertNumberOfCalls(s.T(), "UpdateApplicationStatus", 0)
}

func (s *SealedEpochsSuite) TestSealedEpochAtGenesisDoesNotPublishCursor() {
	app := newDaveAppContracts(nil, s.dave)
	s.dave.On("GetDeploymentBlockNumber", blockRange(1, 2)).Return(big.NewInt(0), nil).Once()
	s.Require().ErrorContains(s.evmReader.processApplicationSealedEpochs(s.ctx, app, 1), "invalid deployment block 0 at block 1")
	s.Zero(app.application.LastEpochCheckBlock)
	s.repository.AssertNumberOfCalls(s.T(), "StoreSealedEpochs", 0)
}

func (s *SealedEpochsSuite) TestSealedEpochAtFirstBlockPublishesInitialSeal() {
	app := newDaveAppContracts(nil, s.dave)
	app.application.IInputBoxBlock = 1
	event := makeSealedEpochEvent(0, 0, 0, 1, common.HexToAddress("0xAAAA"))
	s.dave.On("GetDeploymentBlockNumber", blockRange(1, 2)).Return(big.NewInt(1), nil).Once()
	expectApplicationDeployment(&app, 1, 1)
	s.expectSealedTransition(0, event)
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, uint64(0), uint64(1), mock.Anything).
		Run(func(args mock.Arguments) {
			seals := args.Get(4).([]repository.SealedEpoch)
			s.Require().Len(seals, 1)
			s.EqualValues(1, seals[0].Epoch.FirstBlock)
			s.EqualValues(1, seals[0].Epoch.LastBlock)
			s.Empty(seals[0].Inputs)
			s.Nil(seals[0].Acceptance)
		}).Return(nil).Once()
	s.Require().NoError(s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), 1))
	s.EqualValues(1, app.application.LastEpochCheckBlock)
	s.repository.AssertExpectations(s.T())
}

// expectSealedTransition supplies one counted transition at the scan head.
func (s *SealedEpochsSuite) expectSealedTransition(cursor uint64, event *idaveconsensus.IDaveConsensusEpochSealed) {
	block := event.Raw.BlockNumber
	if cursor > 0 {
		s.dave.On("GetCurrentSealedEpoch", blockRange(cursor, block)).
			Return(makeSealedEpochResult(event.EpochNumber.Int64()-1, 0, event.InputIndexLowerBound.Uint64(), event.Tournament), nil)
	}
	s.dave.On("GetCurrentSealedEpoch", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber.Uint64() == block && opts.BlockHash == testBlockHash(block)
	})).Return(makeSealedEpochResult(event.EpochNumber.Int64(), event.InputIndexLowerBound.Uint64(),
		event.InputIndexUpperBound.Uint64(), event.Tournament), nil)
	s.dave.On("RetrieveSealedEpochs", inputLogBlock(block)).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{event}, nil)
}
