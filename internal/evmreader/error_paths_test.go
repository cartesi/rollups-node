// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"errors"
	"math/big"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// --- Priority 1: CreateEpochsAndInputs error → checkpoint not advanced ---
// When CreateEpochsAndInputs fails for an app with inputs, the checkpoint must
// NOT be advanced. Apps with inputs are excluded from the no-input checkpoint
// update path, so no UpdateEventLastCheckBlock call should occur.
func (s *EvmReaderSuite) TestCreateEpochsAndInputsErrorDoesNotAdvanceCheckpoint() {
	require := require.New(s.T())

	addr := common.HexToAddress("0x1111111111111111111111111111111111111111")

	app := &Application{
		ID:                  1,
		Name:                daveTestApplicationName,
		IApplicationAddress: addr,
		IInputBoxAddress:    inputBoxAddr,
		EpochLength:         10,
		LastInputCheckBlock: 100,
	}

	// Input source: 0 inputs before block 105, 1 from block 105
	inputSrc := &MockInputBox{}
	inputSrc.On("GetNumberOfInputs", blockRange(0, 105), mock.Anything).
		Return(new(big.Int).SetUint64(0), nil)
	inputSrc.On("GetNumberOfInputs", blockFrom(105), mock.Anything).
		Return(new(big.Int).SetUint64(1), nil)
	inputSrc.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == 105 }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(addr, 0, 105)}, nil)

	apps := []appContracts{
		{application: app, inputSource: inputSrc},
	}

	repo := newMockRepository()
	repo.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(uint64(0), nil)
	repo.On("GetEpoch", mock.Anything, mock.Anything, uint64(10)).
		Return(nil, nil)
	repo.On("CreateEpochsAndInputs",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(errors.New("database connection lost"))

	s.evmReader.repository = repo

	err := s.evmReader.readAndStoreApplicationInputs(s.ctx, 100, 110, apps[0])
	require.ErrorContains(err, "store inputs and epochs: database connection lost")

	// CreateEpochsAndInputs was attempted
	repo.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 1)
	// Checkpoint must NOT be advanced
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

// A seal with missing inputs cannot publish an acceptance or move the seal cursor.
func (s *SealedEpochsSuite) TestSealedEpochInputCountMismatchReturnsError() {
	const (
		cursor    uint64 = 100
		sealBlock uint64 = 200
	)
	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxBlock = 10
	app.application.LastEpochCheckBlock = cursor
	event := makeSealedEpochEvent(1, 3, 5, sealBlock, common.HexToAddress("0xAAAA"))
	s.expectSealedTransition(cursor, event)
	s.repository.On("GetEpoch", s.ctx, app1Addr.Hex(), uint64(0)).
		Return(&Epoch{Index: 0, FirstBlock: 10, LastBlock: cursor, InputIndexUpperBound: 3}, nil)
	s.inputBox.On("GetNumberOfInputs", blockRange(0, 150), app1Addr).Return(big.NewInt(3), nil)
	s.inputBox.On("GetNumberOfInputs", blockFrom(150), app1Addr).Return(big.NewInt(4), nil)
	s.inputBox.On("RetrieveInputs", inputLogBlock(150), mock.Anything, mock.Anything).
		Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, 3, 150)}, nil).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), sealBlock)
	s.Require().ErrorIs(err, errInconclusiveEpochView)
	s.Require().ErrorContains(err, "incomplete inputs for sealed blocks 100 through 200")
	s.Equal(cursor, app.application.LastEpochCheckBlock)
	s.repository.AssertNumberOfCalls(s.T(), "StoreSealedEpochs", 0)

	s.inputBox.Unset("GetNumberOfInputs")
	s.inputBox.On("GetNumberOfInputs", blockRange(0, 150), app1Addr).Return(big.NewInt(3), nil)
	s.inputBox.On("GetNumberOfInputs", blockFrom(150), app1Addr).Return(big.NewInt(5), nil)
	s.inputBox.On("RetrieveInputs", inputLogBlock(150), mock.Anything, mock.Anything).
		Return([]iinputbox.IInputBoxInputAdded{makeInputEvent(app1Addr, 3, 150), makeInputEvent(app1Addr, 4, 150)}, nil).Once()
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, cursor, sealBlock, mock.Anything).
		Run(func(args mock.Arguments) {
			seals := args.Get(4).([]repository.SealedEpoch)
			s.Require().Len(seals, 1)
			s.EqualValues(1, seals[0].Epoch.Index)
			s.Equal(EpochStatus_Closed, seals[0].Epoch.Status)
			s.Require().Len(seals[0].Inputs, 2)
		}).Return(nil).Once()
	s.Require().NoError(s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), sealBlock))
	s.Equal(sealBlock, app.application.LastEpochCheckBlock)
	s.repository.AssertExpectations(s.T())
}

// A stored FirstBlock mismatch rejects the atomic seal and reports a corrupt application.
func (s *SealedEpochsSuite) TestSealedEpochFirstBlockMismatchReturnsError() {
	const (
		cursor    uint64 = 100
		sealBlock uint64 = 200
	)
	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.LastEpochCheckBlock = cursor
	app.application.Status = ApplicationStatus_OK
	app.application.Enabled = true
	event := makeSealedEpochEvent(1, 3, 3, sealBlock, common.HexToAddress("0xBBBB"))
	s.expectSealedTransition(cursor, event)
	s.repository.On("GetEpoch", s.ctx, app1Addr.Hex(), uint64(0)).
		Return(&Epoch{Index: 0, LastBlock: cursor, InputIndexUpperBound: 3}, nil).Once()
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, cursor, sealBlock, mock.Anything).
		Run(func(args mock.Arguments) {
			seals := args.Get(4).([]repository.SealedEpoch)
			s.Require().Len(seals, 1)
			s.Equal(cursor, seals[0].Epoch.FirstBlock)
		}).Return(repository.ErrEpochEvidenceConflict).Once()
	s.repository.On("GetApplication", s.ctx, app1Addr.Hex()).Return(app.application, nil).Once()
	s.repository.On("UpdateApplicationStatus", s.ctx, app.application.ID, ApplicationStatus_Corrupted, mock.Anything).
		Return(nil).Once()
	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), sealBlock)
	s.Require().ErrorIs(err, errApplicationStatusReported)
	s.Equal(cursor, app.application.LastEpochCheckBlock)
	s.Equal(ApplicationStatus_Corrupted, app.application.Status)
	s.repository.AssertExpectations(s.T())
}

// --- Priority 4: GetLastNonOpenEpoch nil → app set corrupted ---
// When processApplicationOpenEpoch finds no non-open epoch, the application
// must be set corrupted. This is an invariant of the DaveConsensus protocol.
func (s *SealedEpochsSuite) TestOpenEpochWithNoNonOpenEpochSetsCorrupted() {
	app := appContracts{
		application: &Application{
			ID:                  1,
			Name:                daveTestApplicationName,
			IApplicationAddress: app1Addr,
		},
		inputSource: s.inputBox,
	}

	s.repository.On("GetLastNonOpenEpoch", mock.Anything, mock.Anything).
		Return(nil, nil)
	s.repository.On("UpdateApplicationStatus",
		mock.Anything, int64(1), ApplicationStatus_Corrupted, mock.Anything,
	).Return(nil).Once()

	err := s.evmReader.processApplicationOpenEpoch(s.ctx, app, 200)
	s.Require().Error(err)
	s.Require().ErrorContains(err, "no non open epochs found")

	s.repository.AssertExpectations(s.T())
	s.repository.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 0)
}

// No input of epoch 0 can be older than the InputBox. A registered InputBox
// block after the block of the initial seal is inconsistent: the reader stores
// nothing and retries from the saved cursor.
func (s *SealedEpochsSuite) TestSealedEpoch0BeforeInputBoxBlockReturnsError() {
	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxBlock = 101
	event := makeSealedEpochEvent(0, 0, 0, 100, common.HexToAddress("0xCCCC"))
	s.dave.On("GetDeploymentBlockNumber", blockRange(100, 101)).Return(big.NewInt(100), nil).Once()
	expectApplicationDeployment(&app, 100, 100)
	s.expectSealedTransition(0, event)
	err := s.evmReader.processApplicationSealedEpochs(s.ctx, app, 100)
	s.Require().ErrorIs(err, errInconclusiveEpochView)
	s.Require().ErrorContains(err, "inconsistent input bounds")
	s.repository.AssertNumberOfCalls(s.T(), "StoreSealedEpochs", 0)
}

// --- Priority 6: UpdateOutputsExecution error → checkpoint not advanced ---
// When UpdateOutputsExecution fails, no UpdateEventLastCheckBlock for
// OutputExecuted should be called. The checkpoint update is embedded in
// UpdateOutputsExecution, so failure means no checkpoint advance.
func (s *EvmReaderSuite) TestUpdateOutputsExecutionErrorDoesNotAdvanceCheckpoint() {
	appContract := &MockApplicationContract{}
	// On-chain: 0 executed outputs before block 50, 1 from block 50
	appContract.On("GetNumberOfExecutedOutputs", blockRange(0, 50)).
		Return(new(big.Int).SetUint64(0), nil)
	appContract.On("GetNumberOfExecutedOutputs", blockFrom(50)).
		Return(new(big.Int).SetUint64(1), nil)
	appContract.On("RetrieveOutputExecutionEvents",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool {
			return opts.Start == 50
		}),
	).Return([]*iapplication.IApplicationOutputExecuted{outputExecution0}, nil)

	app := appContracts{
		application: &Application{
			ID:                  1,
			Name:                daveTestApplicationName,
			IApplicationAddress: app1Addr,
		},
		applicationContract: appContract,
	}

	repo := newMockRepository()
	repo.On("GetNumberOfExecutedOutputs", mock.Anything, mock.Anything).
		Return(uint64(0), nil)
	repo.On("GetOutput", mock.Anything, mock.Anything, uint64(0)).
		Return(output0, nil)
	repo.On("UpdateOutputsExecution",
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(errors.New("database connection lost"))

	s.evmReader.repository = repo

	s.evmReader.readAndUpdateOutputs(s.ctx, app, 40, 60)

	// UpdateOutputsExecution was attempted once (and failed)
	repo.AssertNumberOfCalls(s.T(), "UpdateOutputsExecution", 1)
	// Checkpoint must NOT be advanced
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

// --- Priority 7: Block regression → no DB writes, warn logged ---
// When mostRecentBlockNumber < lastProcessedBlock (chain reorg or node
// misconfiguration), scanIConsensusInputs must not write to the database.
func (s *EvmReaderSuite) TestBlockRegressionDoesNotWriteToDb() {
	app := &Application{
		Name:                daveTestApplicationName,
		IApplicationAddress: app1Addr,
		IInputBoxAddress:    inputBoxAddr,
		EpochLength:         10,
		LastInputCheckBlock: 100,
	}

	apps := []appContracts{
		{application: app},
	}

	repo := newMockRepository()
	s.evmReader.repository = repo

	// mostRecentBlockNumber (90) < lastProcessedBlock (100) → block regression
	s.evmReader.scanIConsensusInputs(s.ctx, apps, 90)

	// No DB writes should happen
	repo.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 0)
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	repo.AssertNumberOfCalls(s.T(), "GetEpoch", 0)
	repo.AssertNumberOfCalls(s.T(), "GetNumberOfInputs", 0)
}

// --- Block regression in sealed epoch path → no DB writes ---
// When mostRecentBlockNumber < LastEpochCheckBlock, processApplicationSealedEpochs
// must skip processing and not write to the database.
func (s *SealedEpochsSuite) TestSealedEpochBlockRegressionDoesNotWriteToDb() {
	app := newDaveAppContracts(nil, s.dave)
	app.application.LastEpochCheckBlock = 200

	// mostRecentBlockNumber (150) < LastEpochCheckBlock (200) → regression
	err := s.evmReader.processApplicationSealedEpochs(s.ctx, app, 150)
	s.Require().NoError(err)

	// No DB writes should occur
	s.repository.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 0)
	s.repository.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	s.repository.AssertNumberOfCalls(s.T(), "GetLastNonOpenEpoch", 0)
}

// --- Block regression in output execution path → no DB writes ---
// When mostRecentBlockNumber < LastOutputCheckBlock, checkForOutputExecution
// must skip processing and not write to the database.
func (s *EvmReaderSuite) TestOutputBlockRegressionDoesNotWriteToDb() {
	app := appContracts{
		application: &Application{
			ID:                   1,
			Name:                 daveTestApplicationName,
			IApplicationAddress:  app1Addr,
			LastOutputCheckBlock: 100,
		},
		applicationContract: &MockApplicationContract{},
	}

	repo := newMockRepository()
	s.evmReader.repository = repo

	// mostRecentBlockNumber (80) < LastOutputCheckBlock (100)
	s.evmReader.checkForOutputExecution(s.ctx, []appContracts{app}, 80)

	// No DB writes should occur
	repo.AssertNumberOfCalls(s.T(), "UpdateOutputsExecution", 0)
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	repo.AssertNumberOfCalls(s.T(), "GetNumberOfExecutedOutputs", 0)
}

func (s *EvmReaderSuite) TestOutputExecutionSyncSkipsBeforeApplicationDeployment() {
	appContract := &MockApplicationContract{}
	appContract.On("GetDeploymentBlockNumber",
		mock.MatchedBy(func(opts *bind.CallOpts) bool {
			return opts.BlockNumber != nil && opts.BlockNumber.Uint64() == 90
		}),
	).Return(new(big.Int), bind.ErrNoCode).Once()

	app := appContracts{
		application: &Application{
			ID:                  1,
			Name:                daveTestApplicationName,
			IApplicationAddress: app1Addr,
		},
		applicationContract: appContract,
	}

	repo := newMockRepository()
	s.evmReader.repository = repo

	s.evmReader.checkForOutputExecution(s.ctx, []appContracts{app}, 90)

	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	repo.AssertNumberOfCalls(s.T(), "GetNumberOfPendingExecutableOutputs", 0)
	appContract.AssertExpectations(s.T())
}

// --- Input count mismatch in IConsensus path → app skipped, no checkpoint advance ---
// When the on-chain counter delta at endBlock disagrees with the number of inputs
// returned by RetrieveInputs (e.g., missing event), the app must be skipped
// (not stored) and its checkpoint must NOT advance.
func (s *EvmReaderSuite) TestIConsensusInputCountMismatchSkipsApp() {
	addr := common.HexToAddress("0x6666666666666666666666666666666666666666")

	inputSrc := &MockInputBox{}
	app := &Application{
		ID:                  1,
		Name:                daveTestApplicationName,
		IApplicationAddress: addr,
		IInputBoxAddress:    inputBoxAddr,
		EpochLength:         10,
		LastInputCheckBlock: 100,
	}

	// On-chain counter says 2 new inputs, but RetrieveInputs only returns 1
	inputSrc.On("GetNumberOfInputs", blockRange(0, 105), mock.Anything).
		Return(new(big.Int).SetUint64(0), nil)
	inputSrc.On("GetNumberOfInputs", blockFrom(105), mock.Anything).
		Return(new(big.Int).SetUint64(2), nil)

	// RetrieveInputs at 105 only returns 1 event (missing second input)
	inputSrc.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == 105 }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{
		makeInputEvent(addr, 0, 105),
	}, nil)

	apps := []appContracts{
		{application: app, inputSource: inputSrc},
	}

	repo := newMockRepository()
	repo.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(uint64(0), nil)
	s.evmReader.repository = repo

	err := s.evmReader.readAndStoreApplicationInputs(s.ctx, 100, 110, apps[0])
	s.Require().ErrorContains(err, "input count mismatch")

	// App was skipped: counter says 2 new, but only 1 fetched → no DB writes
	repo.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 0)
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

// The IConsensus count check must validate against the end-block counter
// observed by the same transition walk that fetched the logs. Under normal
// RPC semantics, a second eth_call pinned to the same block number should
// return the same value; using the already-observed value avoids a redundant
// call and keeps validation tied to the fetch walk's chain view.
func (s *EvmReaderSuite) TestIConsensusInputCountValidationUsesObservedEndCount() {
	addr := common.HexToAddress("0x7777777777777777777777777777777777777777")

	inputSrc := &MockInputBox{}
	app := &Application{
		ID:                  1,
		Name:                daveTestApplicationName,
		IApplicationAddress: addr,
		IInputBoxAddress:    inputBoxAddr,
		EpochLength:         10,
		LastInputCheckBlock: 100,
	}

	inputSrc.On("GetNumberOfInputs", blockRange(0, 105), addr).
		Return(new(big.Int).SetUint64(0), nil)
	inputSrc.On("GetNumberOfInputs", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber.Uint64() == 105
	}), addr).Return(new(big.Int).SetUint64(1), nil).Once()

	inputSrc.On("RetrieveInputs",
		mock.MatchedBy(func(opts *bind.FilterOpts) bool { return opts.Start == 105 }),
		mock.Anything, mock.Anything,
	).Return([]iinputbox.IInputBoxInputAdded{
		makeInputEvent(addr, 0, 105),
	}, nil).Once()

	repo := newMockRepository()
	repo.On("GetNumberOfInputs", mock.Anything, addr.String()).
		Return(uint64(0), nil).Once()
	repo.On("GetEpoch", mock.Anything, addr.String(), uint64(10)).
		Return(nil, nil).Once()
	repo.On("CreateEpochsAndInputs",
		mock.Anything,
		addr.String(),
		mock.Anything,
		uint64(105),
	).Run(func(arguments mock.Arguments) {
		epochInputMap, ok := arguments.Get(2).(map[*Epoch][]*Input)
		s.Require().True(ok)
		s.Require().Len(epochInputMap, 1)
		for _, inputs := range epochInputMap {
			s.Require().Len(inputs, 1)
			s.Require().Equal(uint64(0), inputs[0].Index)
		}
	}).Return(nil).Once()
	s.evmReader.repository = repo

	err := s.evmReader.readAndStoreApplicationInputs(s.ctx, 100, 105, appContracts{
		application: app,
		inputSource: inputSrc,
	})
	s.Require().NoError(err)

	repo.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 1)
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
	repo.AssertExpectations(s.T())
	inputSrc.AssertExpectations(s.T())
}

// --- EpochLength=0 sets app corrupted ---
// When an application with EpochLength=0 reaches the epoch indexing logic,
// it must be set corrupted to prevent division-by-zero in calculateEpochIndex.
func (s *EvmReaderSuite) TestEpochLengthZeroSetsAppCorrupted() {
	addr := common.HexToAddress("0x5555555555555555555555555555555555555555")

	inputSrc := &MockInputBox{}
	// On-chain: constant 0 inputs (no transitions, fetchInputs succeeds)
	inputSrc.On("GetNumberOfInputs", mock.Anything, mock.Anything).
		Return(new(big.Int).SetUint64(0), nil)

	apps := []appContracts{{
		application: &Application{
			ID:                  1,
			Name:                daveTestApplicationName,
			IApplicationAddress: addr,
			IInputBoxAddress:    inputBoxAddr,
			EpochLength:         0, // will trigger corrupted
			LastInputCheckBlock: 100,
		},
		inputSource: inputSrc,
	}}

	repo := newMockRepository()
	repo.On("UpdateApplicationStatus",
		mock.Anything, int64(1), ApplicationStatus_Corrupted, mock.Anything,
	).Return(nil)
	s.evmReader.repository = repo

	err := s.evmReader.readAndStoreApplicationInputs(s.ctx, 100, 110, apps[0])
	s.Require().NoError(err)

	// App must be set inoperable
	repo.AssertNumberOfCalls(s.T(), "UpdateApplicationStatus", 1)
	// No epochs or inputs should be stored
	repo.AssertNumberOfCalls(s.T(), "CreateEpochsAndInputs", 0)
	repo.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}

// A failing batch leaves both the seal cursor and its empty tail unpublished.
func (s *SealedEpochsSuite) TestSealedEpochDBFailurePreventsCheckpointAdvance() {
	const (
		sealBlock       uint64 = 100
		mostRecentBlock uint64 = 200
	)
	app := newDaveAppContracts(s.inputBox, s.dave)
	app.application.IInputBoxBlock = 10
	tournament := common.HexToAddress("0xEEEE")
	event := makeSealedEpochEvent(0, 0, 0, sealBlock, tournament)
	s.dave.On("GetDeploymentBlockNumber", blockRange(mostRecentBlock, mostRecentBlock+1)).
		Return(big.NewInt(int64(sealBlock)), nil).Once()
	expectApplicationDeployment(&app, mostRecentBlock, sealBlock)
	s.dave.On("GetCurrentSealedEpoch", blockRange(sealBlock, mostRecentBlock+1)).
		Return(makeSealedEpochResult(0, 0, 0, tournament), nil)
	s.dave.On("RetrieveSealedEpochs", inputLogBlock(sealBlock)).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{event}, nil).Once()
	s.repository.On("StoreSealedEpochs", s.ctx, app.application.ID, uint64(0), sealBlock, mock.Anything).
		Return(errors.New("database connection lost")).Once()

	err := s.evmReader.processApplicationSealedEpochs(s.ctx, withCheckedDaveSource(app), mostRecentBlock)
	s.Require().ErrorContains(err, "database connection lost")
	s.Zero(app.application.LastEpochCheckBlock)
	s.repository.AssertNumberOfCalls(s.T(), "StoreSealedEpochs", 1)
	s.repository.AssertNumberOfCalls(s.T(), "UpdateEventLastCheckBlock", 0)
}
