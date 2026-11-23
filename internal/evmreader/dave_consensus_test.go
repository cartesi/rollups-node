// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"math/big"

	"github.com/cartesi/rollups-node/internal/repository"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
)

const daveTestApplicationName = "test-app"

// Keep scan boundaries, InputBox identity, and application status in each test.
func newDaveAppContracts(inputSource InputSourceAdapter, daveConsensus DaveConsensusAdapter) appContracts {
	contracts := appContracts{
		application: &Application{
			ID: 1, Name: daveTestApplicationName,
			IApplicationAddress: app1Addr, IConsensusAddress: consensusAddr, IInputBoxAddress: inputBoxAddr,
		},
		inputSource: inputSource, daveConsensus: daveConsensus,
	}
	return withDaveSourceFixture(contracts)
}

// expectApplicationDeployment makes the application report block as its
// deployment block when the reader reads it at head. DaveAppFactory creates the
// application and its consensus in one transaction, so a test that does not
// test the order of the two deployments gives the consensus block. The
// expectation goes on the mock of newDaveAppContracts, which also answers the
// link check.
func expectApplicationDeployment(app *appContracts, head, block uint64) {
	contract, ok := app.applicationContract.(*MockApplicationContract)
	if !ok {
		contract = newMockApplicationContract()
		app.applicationContract = contract
	}
	contract.On("GetDeploymentBlockNumber", blockRange(head, head+1)).Return(new(big.Int).SetUint64(block), nil)
}

// makeSealedEpochResult constructs the node-owned GetCurrentSealedEpoch result.
func makeSealedEpochResult(
	epochNum int64,
	lowerBound, upperBound uint64,
	tournament common.Address,
) DaveCurrentSealedEpoch {
	return DaveCurrentSealedEpoch{
		EpochNumber:          big.NewInt(epochNum),
		InputIndexLowerBound: new(big.Int).SetUint64(lowerBound),
		InputIndexUpperBound: new(big.Int).SetUint64(upperBound),
		Tournament:           tournament,
	}
}

// makeSealedEpochEvent constructs an IDaveConsensusEpochSealed event for testing.
func makeSealedEpochEvent(
	epochNum uint,
	lowerBound, upperBound, blockNum uint64,
	tournament common.Address,
) *idaveconsensus.IDaveConsensusEpochSealed {
	return &idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber:          new(big.Int).SetUint64(uint64(epochNum)),
		InputIndexLowerBound: new(big.Int).SetUint64(lowerBound),
		InputIndexUpperBound: new(big.Int).SetUint64(upperBound),
		Tournament:           tournament,
		Raw: types.Log{
			Address: consensusAddr, BlockNumber: blockNum, BlockHash: testBlockHash(blockNum),
			TxHash: common.BigToHash(new(big.Int).SetUint64(blockNum*1000 + uint64(epochNum) + 1)),
			Index:  epochNum, TxIndex: epochNum,
		},
	}
}

// --- Test 1: Full sealed pipeline with 2 epoch transitions (no inputs) ---
// Exercises the counted Dave scan and checks the sealed batches and their cursors.
func (s *SealedEpochsSuite) TestSealedEpochsEndToEndTwoTransitions() {
	const (
		inputBoxBlock   uint64 = 10
		sealBlock0      uint64 = 100
		sealBlock1      uint64 = 150
		mostRecentBlock uint64 = 200
	)

	tournamentAddr0 := common.HexToAddress("0xA000")
	tournamentAddr1 := common.HexToAddress("0xA001")

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = inputBoxBlock
	s.dave.On("GetDeploymentBlockNumber", blockRange(mostRecentBlock, mostRecentBlock+1)).
		Return(new(big.Int).SetUint64(sealBlock0), nil).Once()
	expectApplicationDeployment(&app, mostRecentBlock, sealBlock0)

	// Oracle: GetCurrentSealedEpoch returns the epoch number at a pinned block.

	s.dave.On("GetCurrentSealedEpoch",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			b := opts.BlockNumber.Uint64()
			return b >= sealBlock0 && b < sealBlock1
		}),
	).Return(makeSealedEpochResult(0, 0, 0, tournamentAddr0), nil)

	s.dave.On("GetCurrentSealedEpoch",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() >= sealBlock1
		}),
	).Return(makeSealedEpochResult(1, 0, 0, tournamentAddr1), nil)

	// RetrieveSealedEpochs at each transition block
	s.dave.On("RetrieveSealedEpochs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == sealBlock0 }),
	).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
		makeSealedEpochEvent(0, 0, 0, sealBlock0, tournamentAddr0),
	}, nil)

	s.dave.On("RetrieveSealedEpochs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == sealBlock1 }),
	).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
		makeSealedEpochEvent(1, 0, 0, sealBlock1, tournamentAddr1),
	}, nil)

	s.repository.On("GetEpoch", s.ctx, app1Addr.Hex(), uint64(0)).
		Return(&Epoch{Index: 0, FirstBlock: sealBlock0, LastBlock: sealBlock0}, nil).Once()
	var storedEpochs []*Epoch
	for _, batch := range []struct{ from, through uint64 }{{0, sealBlock0}, {sealBlock0, sealBlock1}} {
		s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, batch.from, batch.through, mock.Anything).
			Run(func(args mock.Arguments) {
				seals := args.Get(4).([]repository.SealedEpoch)
				s.Require().Len(seals, 1)
				storedEpochs = append(storedEpochs, seals[0].Epoch)
				if batch.from == 0 {
					s.Nil(seals[0].Acceptance)
				} else {
					s.Equal(&repository.EpochEvent{Block: sealBlock1,
						TransactionHash: makeSealedEpochEvent(1, 0, 0, sealBlock1, tournamentAddr1).Raw.TxHash}, seals[0].Acceptance)
				}
			}).Return(nil).Once()
	}
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, sealBlock1, mostRecentBlock,
		[]repository.SealedEpoch(nil)).Return(nil).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().NoError(err)

	// Two epochs stored
	s.Require().Len(storedEpochs, 2)
	// Sort by index for deterministic assertions
	if storedEpochs[0].Index > storedEpochs[1].Index {
		storedEpochs[0], storedEpochs[1] = storedEpochs[1], storedEpochs[0]
	}

	// Epoch 0
	s.Require().Equal(uint64(0), storedEpochs[0].Index)
	s.Require().Equal(sealBlock0, storedEpochs[0].FirstBlock)
	s.Require().Equal(sealBlock0, storedEpochs[0].LastBlock)
	s.Require().Equal(EpochStatus_Closed, storedEpochs[0].Status)
	s.Require().Equal(&tournamentAddr0, storedEpochs[0].TournamentAddress)

	// Epoch 1 (PRT overlap: FirstBlock = prevEpoch.LastBlock)
	s.Require().Equal(uint64(1), storedEpochs[1].Index)
	s.Require().Equal(sealBlock0, storedEpochs[1].FirstBlock)
	s.Require().Equal(sealBlock1, storedEpochs[1].LastBlock)
	s.Require().Equal(EpochStatus_Closed, storedEpochs[1].Status)
	s.Require().Equal(&tournamentAddr1, storedEpochs[1].TournamentAddress)

	s.Equal(mostRecentBlock, app.application.LastEpochCheckBlock)
	s.repository.AssertExpectations(s.T())
	s.repository.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

// --- Test 2: Open epoch happy path — new epoch with 1 input ---
// Exercises processApplicationOpenEpoch creating a new open epoch and fetching inputs.
func (s *SealedEpochsSuite) TestOpenEpochHappyPathCreatesNewEpoch() {
	const (
		sealBlock       uint64 = 100
		mostRecentBlock uint64 = 200
	)

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = 10

	// Last sealed epoch
	s.repository.On("GetLastNonOpenEpoch", mock.Anything, mock.Anything).
		Return(&Epoch{
			Index: 0, FirstBlock: 10, LastBlock: sealBlock,
			InputIndexLowerBound: 0, InputIndexUpperBound: 3,
		}, nil)

	// Open epoch (index 1) doesn't exist yet
	s.repository.On("GetEpoch", mock.Anything, mock.Anything, uint64(1)).
		Return(nil, nil)

	// Last input check block
	s.repository.On("GetEventLastCheckBlock",
		mock.Anything, int64(1), MonitoredEvent_InputAdded,
	).Return(sealBlock, nil)

	// DB has 3 inputs
	s.repository.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(uint64(3), nil)

	// On-chain: 3 inputs before block 150, 4 from block 150
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() < 150
		}),
		mock.Anything,
	).Return(big.NewInt(3), nil)
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() >= 150
		}),
		mock.Anything,
	).Return(big.NewInt(4), nil)

	// Input 3 at block 150
	s.inputBox.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == 150 }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, 3, 150)}, nil)

	var storedEpoch *Epoch
	var storedInputs []*Input
	s.repository.On("CreateEpochsAndInputs",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Run(func(args mock.Arguments) {
		epochInputMap := args.Get(2).(map[*Epoch][]*Input)
		for epoch, inputs := range epochInputMap {
			storedEpoch = epoch
			storedInputs = inputs
		}
	}).Return(nil)

	err := s.evmReader.processApplicationOpenEpoch(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().NoError(err)

	s.Require().NotNil(storedEpoch)
	s.Require().Equal(uint64(1), storedEpoch.Index)
	s.Require().Equal(sealBlock, storedEpoch.FirstBlock) // PRT overlap
	s.Require().Equal(mostRecentBlock, storedEpoch.LastBlock)
	s.Require().Equal(uint64(3), storedEpoch.InputIndexLowerBound)
	s.Require().Equal(uint64(4), storedEpoch.InputIndexUpperBound) // 3 + 1 new
	s.Require().Equal(EpochStatus_Open, storedEpoch.Status)

	s.Require().Len(storedInputs, 1)
	s.Require().Equal(uint64(3), storedInputs[0].Index)
	s.Require().Equal(uint64(150), storedInputs[0].BlockNumber)
}

// --- Test 3: Open epoch with existing epoch accumulates inputs ---
// When processApplicationOpenEpoch finds an existing open epoch in the DB,
// it must reuse it and add new inputs (incrementing InputIndexUpperBound).
func (s *SealedEpochsSuite) TestOpenEpochExistingEpochAccumulatesInputs() {
	const mostRecentBlock uint64 = 300

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = 10

	// Last sealed epoch
	s.repository.On("GetLastNonOpenEpoch", mock.Anything, mock.Anything).
		Return(&Epoch{
			Index: 0, FirstBlock: 10, LastBlock: 100,
			InputIndexLowerBound: 0, InputIndexUpperBound: 3,
		}, nil)

	// Open epoch already exists from a previous tick
	s.repository.On("GetEpoch", mock.Anything, mock.Anything, uint64(1)).
		Return(&Epoch{
			Index: 1, FirstBlock: 100, LastBlock: 200,
			InputIndexLowerBound: 3, InputIndexUpperBound: 4,
			Status: EpochStatus_Open,
		}, nil)

	// Last input check at block 200
	s.repository.On("GetEventLastCheckBlock",
		mock.Anything, int64(1), MonitoredEvent_InputAdded,
	).Return(uint64(200), nil)

	// DB has 4 inputs
	s.repository.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(uint64(4), nil)

	// On-chain: 4 inputs before block 250, 5 from block 250
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() < 250
		}),
		mock.Anything,
	).Return(big.NewInt(4), nil)
	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() >= 250
		}),
		mock.Anything,
	).Return(big.NewInt(5), nil)

	// Input 4 at block 250
	s.inputBox.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == 250 }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, 4, 250)}, nil)

	var storedEpoch *Epoch
	var storedInputs []*Input
	s.repository.On("CreateEpochsAndInputs",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Run(func(args mock.Arguments) {
		epochInputMap := args.Get(2).(map[*Epoch][]*Input)
		for epoch, inputs := range epochInputMap {
			storedEpoch = epoch
			storedInputs = inputs
		}
	}).Return(nil)

	err := s.evmReader.processApplicationOpenEpoch(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().NoError(err)

	// Existing epoch reused with accumulated inputs
	s.Require().Equal(uint64(1), storedEpoch.Index)
	s.Require().Equal(uint64(100), storedEpoch.FirstBlock)         // Preserved
	s.Require().Equal(mostRecentBlock, storedEpoch.LastBlock)      // Updated
	s.Require().Equal(uint64(3), storedEpoch.InputIndexLowerBound) // Preserved
	s.Require().Equal(uint64(5), storedEpoch.InputIndexUpperBound) // 4 + 1 new
	s.Require().Equal(EpochStatus_Open, storedEpoch.Status)

	s.Require().Len(storedInputs, 1)
	s.Require().Equal(uint64(4), storedInputs[0].Index)
}

func (s *SealedEpochsSuite) TestOpenEpochScansBoundaryBlockAfterIntraTickCursorAdvance() {
	const (
		previousInputCursor uint64 = 100
		mostRecentBlock     uint64 = 200
	)

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = 10
	app.application.LastInputCheckBlock = previousInputCursor

	s.repository.On("GetLastNonOpenEpoch", mock.Anything, mock.Anything).
		Return(&Epoch{
			Index:                0,
			FirstBlock:           10,
			LastBlock:            mostRecentBlock,
			InputIndexLowerBound: 0,
			InputIndexUpperBound: 4,
		}, nil)

	s.repository.On("GetEpoch", mock.Anything, mock.Anything, uint64(1)).
		Return(nil, nil)

	s.repository.On("GetEventLastCheckBlock",
		mock.Anything, int64(1), MonitoredEvent_InputAdded,
	).Return(mostRecentBlock-1, nil)

	s.repository.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(uint64(4), nil)

	s.inputBox.On("GetNumberOfInputs",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() == mostRecentBlock
		}),
		mock.Anything,
	).Return(big.NewInt(5), nil)

	s.inputBox.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == mostRecentBlock }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, 4, mostRecentBlock)}, nil)

	var storedEpoch *Epoch
	var storedInputs []*Input
	s.repository.On("CreateEpochsAndInputs",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Run(func(args mock.Arguments) {
		epochInputMap := args.Get(2).(map[*Epoch][]*Input)
		for epoch, inputs := range epochInputMap {
			storedEpoch = epoch
			storedInputs = inputs
		}
	}).Return(nil)

	err := s.evmReader.processApplicationOpenEpoch(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().NoError(err)

	s.Require().NotNil(storedEpoch)
	s.Require().Equal(uint64(1), storedEpoch.Index)
	s.Require().Equal(mostRecentBlock, storedEpoch.FirstBlock)
	s.Require().Equal(mostRecentBlock, storedEpoch.LastBlock)
	s.Require().Equal(uint64(5), storedEpoch.InputIndexUpperBound)
	s.Require().Len(storedInputs, 1)
	s.Require().Equal(uint64(4), storedInputs[0].Index)
	s.Require().Equal(mostRecentBlock, storedInputs[0].BlockNumber)
}

// --- Test 4: Multiple EpochSealed events in one block ---
// When two epochs are sealed in the same block, FindTransitions sees a single
// transition, but RetrieveSealedEpochs returns both events and each is processed.
func (s *SealedEpochsSuite) TestMultipleSealedEpochsInOneBlock() {
	const (
		sealBlock       uint64 = 100
		mostRecentBlock uint64 = 200
	)

	tournamentAddr0 := common.HexToAddress("0xA000")
	tournamentAddr1 := common.HexToAddress("0xA001")

	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxAddress = inputBoxAddr
	app.application.IInputBoxBlock = 10
	s.dave.On("GetDeploymentBlockNumber", blockRange(mostRecentBlock, mostRecentBlock+1)).
		Return(new(big.Int).SetUint64(sealBlock), nil).Once()
	expectApplicationDeployment(&app, mostRecentBlock, sealBlock)

	s.dave.On("GetCurrentSealedEpoch",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber.Uint64() >= sealBlock
		}),
	).Return(makeSealedEpochResult(1, 0, 0, tournamentAddr1), nil)

	// Both sealed events at the same block
	s.dave.On("RetrieveSealedEpochs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == sealBlock }),
	).Return([]*idaveconsensus.IDaveConsensusEpochSealed{
		makeSealedEpochEvent(0, 0, 0, sealBlock, tournamentAddr0),
		makeSealedEpochEvent(1, 0, 0, sealBlock, tournamentAddr1),
	}, nil)

	var storedEpochs []*Epoch
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, uint64(0), sealBlock, mock.Anything).
		Run(func(args mock.Arguments) {
			seals := args.Get(4).([]repository.SealedEpoch)
			s.Require().Len(seals, 2)
			s.Nil(seals[0].Acceptance)
			s.Equal(&repository.EpochEvent{Block: sealBlock,
				TransactionHash: makeSealedEpochEvent(1, 0, 0, sealBlock, tournamentAddr1).Raw.TxHash}, seals[1].Acceptance)
			for _, seal := range seals {
				storedEpochs = append(storedEpochs, seal.Epoch)
			}
		}).Return(nil).Once()
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, sealBlock, mostRecentBlock,
		[]repository.SealedEpoch(nil)).Return(nil).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().NoError(err)

	s.Require().Len(storedEpochs, 2)
	if storedEpochs[0].Index > storedEpochs[1].Index {
		storedEpochs[0], storedEpochs[1] = storedEpochs[1], storedEpochs[0]
	}

	s.Require().Equal(uint64(0), storedEpochs[0].Index)
	s.Require().Equal(sealBlock, storedEpochs[0].FirstBlock)
	s.Require().Equal(sealBlock, storedEpochs[0].LastBlock)

	s.Require().Equal(uint64(1), storedEpochs[1].Index)
	s.Require().Equal(sealBlock, storedEpochs[1].FirstBlock) // PRT overlap
	s.Require().Equal(sealBlock, storedEpochs[1].LastBlock)  // Same block

	s.repository.AssertExpectations(s.T())
}

// The deployment floor does not certify a successful scan or change its cursor.
func (s *SealedEpochsSuite) TestInitialSealedEpochSearchBlockDoesNotSetCheckpoint() {
	app := newDaveAppContracts(nil, s.dave)

	// DaveConsensus deployed at block 50
	s.dave.On("GetDeploymentBlockNumber", mock.Anything).
		Return(big.NewInt(50), nil)

	block, err := s.evmReader.initialSealedEpochSearchBlock(s.ctx, app, 200)
	s.Require().NoError(err)
	s.Equal(uint64(50), block)
	s.Zero(app.application.LastEpochCheckBlock)
	s.Empty(s.repository.Calls)
}

func (s *SealedEpochsSuite) TestInitializeSealedEpochSyncSkipsBeforeConsensusDeployment() {
	app := newDaveAppContracts(nil, s.dave)

	s.dave.On("GetDeploymentBlockNumber",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber != nil && opts.BlockNumber.Uint64() == 90
		}),
	).Return(new(big.Int), bind.ErrNoCode).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, app, 90)
	s.Require().ErrorIs(err, errContractNotDeployedAtBlock)
	s.Require().ErrorIs(err, bind.ErrNoCode)
	s.Require().Zero(app.application.LastEpochCheckBlock)
	s.repository.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

func withDaveSourceFixture(app appContracts) appContracts {
	if app.applicationContract == nil {
		app.applicationContract = &MockApplicationContract{}
	}
	if app.daveConsensus == nil {
		app.daveConsensus = newMockDaveConsensus()
	}
	if contract, ok := app.applicationContract.(*MockApplicationContract); ok {
		contract.registeredConsensus = app.application.IConsensusAddress
	}
	if dave, ok := app.daveConsensus.(*MockDaveConsensus); ok {
		dave.registeredApp, dave.registeredInputBox = app.application.IApplicationAddress, app.application.IInputBoxAddress
	}
	return app
}

// withCheckedDaveSource gives app the input source that scanDaveConsensusEpochsAndInputs
// sets after a successful link check. A test that calls processApplicationSealedEpochs
// or processApplicationOpenEpoch directly and reaches the write must use it.
func withCheckedDaveSource(app appContracts) appContracts {
	source := repository.NewDaveInputSource(app.application)
	app.checkedInputSource = &source
	return app
}
