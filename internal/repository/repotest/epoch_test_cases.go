// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"errors"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

type EpochSuite struct {
	BaseSuite
}

func NewEpochSuite(factory RepositoryFactory) *EpochSuite {
	return &EpochSuite{BaseSuite: BaseSuite{factory: factory}}
}

func (s *EpochSuite) TestCreateEpochsAndInputs() {
	s.Run("SingleEpochSingleInput", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).WithIndex(0).WithStatus(EpochStatus_Closed).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(uint64(0), got.Index)
		s.Equal(EpochStatus_Closed, got.Status)
	})

	s.Run("MultipleEpochsMultipleInputs", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Open).WithBlocks(10, 19).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).WithBlockNumber(15).Build()

		epochInputMap := map[*Epoch][]*Input{
			epoch0: {input0},
			epoch1: {input1},
		}
		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app, epochInputMap, 20)
		s.Require().NoError(err)

		got0, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got0.Status)

		got1, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 1)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Open, got1.Status)
	})

	s.Run("EpochWithNoInputs", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {}}, 10)
		s.Require().NoError(err)

		// Epoch should exist
		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Require().NotNil(got)
		s.Equal(EpochStatus_Closed, got.Status)

		// No inputs should exist
		inputs, total, err := s.Repo.ListInputs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.InputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(inputs)
		s.Equal(uint64(0), total)
	})

	s.Run("UpsertExistingEpoch", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Open).WithBlocks(0, 9).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		// Upsert the same epoch with updated status
		epoch2 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input2 := NewInputBuilder().WithIndex(1).WithBlockNumber(8).Build()

		err = s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch2: {input2}}, 10)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
	})

	s.Run("HistoricalCatchUpDoesNotRewindInputCursor", func() {
		const (
			currentBlock    uint64 = 100
			historicalBlock uint64 = 90
		)
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, currentBlock-1).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {}}, currentBlock)
		s.Require().NoError(err)

		err = s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {}}, historicalBlock)
		s.Require().NoError(err)

		block, err := s.Repo.GetEventLastCheckBlock(
			s.Ctx, app.ID, MonitoredEvent_InputAdded)
		s.Require().NoError(err)
		s.Equal(currentBlock, block)
	})
}

func (s *EpochSuite) TestGetEpoch() {
	s.Run("ExistingEpoch", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		got, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(seed.App.ID, got.ApplicationID)
		s.Equal(uint64(0), got.Index)
		s.Equal(seed.Epoch.FirstBlock, got.FirstBlock)
		s.Equal(seed.Epoch.LastBlock, got.LastBlock)
		s.Equal(seed.Epoch.InputIndexLowerBound, got.InputIndexLowerBound)
		s.Equal(seed.Epoch.InputIndexUpperBound, got.InputIndexUpperBound)
		s.Equal(EpochStatus_Closed, got.Status)
		s.Equal(uint64(0), got.VirtualIndex)
		s.Nil(got.MachineHash)
		s.Nil(got.TxBufferDataBlock)
		s.Nil(got.AcceptedTransactionHash)
		s.Nil(got.Commitment)
		s.False(got.CreatedAt.IsZero(), "CreatedAt should be set")
		s.False(got.UpdatedAt.IsZero(), "UpdatedAt should be set")
	})

	s.Run("NotFound", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 99)
		s.Require().NoError(err)
		s.Nil(got)
	})
}

func (s *EpochSuite) TestGetEpochByVirtualIndex() {
	s.Run("ExistingVirtualIndex", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		got, err := s.Repo.GetEpochByVirtualIndex(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(uint64(0), got.VirtualIndex)
	})

	s.Run("NotFound", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		got, err := s.Repo.GetEpochByVirtualIndex(
			s.Ctx, app.IApplicationAddress.String(), 99)
		s.Require().NoError(err)
		s.Nil(got)
	})

	s.Run("DivergentVirtualAndPhysicalIndex", func() {
		// CreateEpochsAndInputs auto-assigns VirtualIndex as MAX(VirtualIndex)+1.
		// By creating an epoch with Index=5, VirtualIndex will be auto-assigned as 0.
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(5).
			WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		// Lookup by virtual index 0 (auto-assigned) should find the epoch with Index=5
		got, err := s.Repo.GetEpochByVirtualIndex(
			s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Require().NotNil(got)
		s.Equal(uint64(5), got.Index)
		s.Equal(uint64(0), got.VirtualIndex)

		// Lookup by virtual index 5 should NOT find it
		got, err = s.Repo.GetEpochByVirtualIndex(
			s.Ctx, app.IApplicationAddress.String(), 5)
		s.Require().NoError(err)
		s.Nil(got)
	})
}

//nolint:mnd // Numeric values are intentionally explicit repository fixtures.
func (s *EpochSuite) TestGetLastAcceptedEpochIndex() {
	s.Run("WithAcceptedEpoch", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Closed).WithBlocks(10, 19).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).WithBlockNumber(15).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch0: {input0}, epoch1: {input1}}, 20)
		s.Require().NoError(err)
		AdvanceEpochStatus(
			s.Ctx, s.T(), s.Repo, app.IApplicationAddress.String(), epoch0,
			EpochStatus_ClaimAccepted,
		)

		idx, err := s.Repo.GetLastAcceptedEpochIndex(s.Ctx, app.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(0), idx)
	})

	s.Run("ErrorWhenNoAcceptedEpochs", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		_, err = s.Repo.GetLastAcceptedEpochIndex(
			s.Ctx, app.IApplicationAddress.String())
		s.Require().Error(err)
		s.True(errors.Is(err, repository.ErrNotFound))
	})
}

func (s *EpochSuite) TestGetLastNonOpenEpoch() {
	s.Run("ReturnsClosedEpoch", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		got, err := s.Repo.GetLastNonOpenEpoch(s.Ctx, app.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
	})

	s.Run("NilWhenAllEpochsAreOpen", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Open).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		got, err := s.Repo.GetLastNonOpenEpoch(
			s.Ctx, app.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Nil(got)
	})
}

//nolint:mnd // Numeric values are intentionally explicit repository fixtures.
func (s *EpochSuite) TestListEpochs() {
	s.Run("EmptyResult", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(epochs)
		s.Equal(uint64(0), total)
	})

	s.Run("FilterByStatus", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Open).WithBlocks(10, 19).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).WithBlockNumber(15).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch0: {input0}, epoch1: {input1}}, 20)
		s.Require().NoError(err)

		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{Status: []EpochStatus{EpochStatus_Closed}},
			repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(epochs, 1)
		s.Equal(uint64(1), total)
		s.Equal(EpochStatus_Closed, epochs[0].Status)
	})

	s.Run("ReturnsStateProofDataBlocks", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		proof := DummyStateProof()
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *proof,
		})
		s.Require().NoError(err)

		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx,
			seed.App.IApplicationAddress.String(),
			repository.EpochFilter{},
			repository.Pagination{Limit: 10},
			false,
		)
		s.Require().NoError(err)
		s.Equal(uint64(1), total)
		s.Require().Len(epochs, 1)
		s.Require().NotNil(epochs[0].MachineHash)
		s.Require().NotNil(epochs[0].TxBufferDataBlock)
		s.Require().NotNil(epochs[0].IflagsYDataBlock)
		s.Require().NotNil(epochs[0].HtifTohostDataBlock)
		s.Equal(proof.MachineHash, *epochs[0].MachineHash)
		s.Equal(proof.TxBufferDataBlock, *epochs[0].TxBufferDataBlock)
		s.Equal(proof.IflagsYDataBlock, *epochs[0].IflagsYDataBlock)
		s.Equal(proof.HtifTohostDataBlock, *epochs[0].HtifTohostDataBlock)
		s.Nil(epochs[0].TxBufferProof)
		s.Nil(epochs[0].IflagsYProof)
		s.Nil(epochs[0].HtifTohostProof)
	})

	s.Run("FilterByBeforeBlock", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Closed).
			WithBlocks(10, 19).WithInputBounds(1, 1).Build()
		epoch2 := NewEpochBuilder(app.ID).
			WithIndex(2).WithStatus(EpochStatus_Open).
			WithBlocks(20, 29).WithInputBounds(2, 2).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).WithBlockNumber(15).Build()
		input2 := NewInputBuilder().WithIndex(2).WithEpochIndex(2).WithBlockNumber(25).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch0: {input0}, epoch1: {input1}, epoch2: {input2}}, 30)
		s.Require().NoError(err)

		// BeforeBlock=15 means LastBlock < 15, so epoch0 (LastBlock=9) matches
		beforeBlock := uint64(15)
		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{BeforeBlock: &beforeBlock},
			repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(epochs, 1)
		s.Equal(uint64(1), total)
		s.Equal(uint64(0), epochs[0].Index)
	})

	s.Run("Pagination", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epochInputMap := make(map[*Epoch][]*Input)
		for i := range uint64(5) {
			e := NewEpochBuilder(app.ID).
				WithIndex(i).WithStatus(EpochStatus_Closed).
				WithBlocks(i*10, i*10+9).WithInputBounds(i, i).Build()
			inp := NewInputBuilder().WithIndex(i).WithEpochIndex(i).WithBlockNumber(i*10 + 5).Build()
			epochInputMap[e] = []*Input{inp}
		}
		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app, epochInputMap, 50)
		s.Require().NoError(err)

		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{},
			repository.Pagination{Limit: 2, Offset: 0}, false)
		s.Require().NoError(err)
		s.Len(epochs, 2)
		s.Equal(uint64(5), total)
	})

	s.Run("IndexRangeComposesWithPaginationAndDescending", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epochInputMap := make(map[*Epoch][]*Input)
		for i := range uint64(5) {
			epoch := NewEpochBuilder(app.ID).
				WithIndex(i).WithStatus(EpochStatus_Closed).
				WithBlocks(i*10, i*10+9).WithInputBounds(i, i).Build()
			input := NewInputBuilder().WithIndex(i).WithEpochIndex(i).WithBlockNumber(i*10 + 5).Build()
			epochInputMap[epoch] = []*Input{input}
		}
		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app, epochInputMap, 50)
		s.Require().NoError(err)

		indexRange := repository.Range{Start: 1, End: 3}
		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{IndexRange: &indexRange},
			repository.Pagination{Limit: 1, Offset: 1}, true)
		s.Require().NoError(err)
		s.Require().Len(epochs, 1)
		s.Equal(uint64(3), total)
		s.Equal(uint64(2), epochs[0].Index)
	})

	s.Run("Descending", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epochInputMap := make(map[*Epoch][]*Input)
		for i := range uint64(3) {
			e := NewEpochBuilder(app.ID).
				WithIndex(i).WithStatus(EpochStatus_Closed).
				WithBlocks(i*10, i*10+9).WithInputBounds(i, i).Build()
			inp := NewInputBuilder().WithIndex(i).WithEpochIndex(i).
				WithBlockNumber(i*10 + 5).Build()
			epochInputMap[e] = []*Input{inp}
		}
		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app, epochInputMap, 30)
		s.Require().NoError(err)

		epochs, _, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{},
			repository.Pagination{Limit: 10}, true)
		s.Require().NoError(err)
		s.Require().Len(epochs, 3)
		// Descending: highest index first
		s.Equal(uint64(2), epochs[0].Index)
		s.Equal(uint64(1), epochs[1].Index)
		s.Equal(uint64(0), epochs[2].Index)
	})

	s.Run("FilterByMultipleStatuses", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 1).Build()
		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Closed).
			WithBlocks(10, 19).WithInputBounds(1, 2).Build()
		epoch2 := NewEpochBuilder(app.ID).
			WithIndex(2).WithStatus(EpochStatus_Open).
			WithBlocks(20, 29).WithInputBounds(2, 2).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).WithBlockNumber(15).Build()
		input2 := NewInputBuilder().WithIndex(2).WithEpochIndex(2).WithBlockNumber(25).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch0: {input0}, epoch1: {input1}, epoch2: {input2}}, 30)
		s.Require().NoError(err)

		s.storeAdvanceResult(app.ID, epoch0.Index, input0.Index, nil, nil)
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch0, EpochStatus_InputsProcessed)

		// Filter for two distinct non-open statuses.
		epochs, total, err := s.Repo.ListEpochs(
			s.Ctx, app.IApplicationAddress.String(),
			repository.EpochFilter{
				Status: []EpochStatus{EpochStatus_Closed, EpochStatus_InputsProcessed},
			},
			repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(epochs, 2)
		s.Equal(uint64(2), total)
		for _, e := range epochs {
			s.True(
				e.Status == EpochStatus_Closed || e.Status == EpochStatus_InputsProcessed,
				"unexpected status: %s", e.Status)
		}
	})
}

func (s *EpochSuite) TestUpdateEpochStatus() {
	s.Run("UpdatesStatus", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).Build()
		s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, app, map[*Epoch][]*Input{epoch: nil}, epoch.LastBlock))
		epoch.Status = EpochStatus_Closed
		s.Require().NoError(s.Repo.UpdateEpochStatus(s.Ctx, app.Name, epoch))
		got, err := s.Repo.GetEpoch(s.Ctx, app.Name, 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
	})
	s.Run("NotFoundForNonExistentEpoch", func() {
		const missingEpochIndex = 99
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := &Epoch{Index: missingEpochIndex, Status: EpochStatus_Closed}
		s.ErrorIs(s.Repo.UpdateEpochStatus(s.Ctx, app.Name, epoch), repository.ErrNotFound)
	})
}

//nolint:mnd // Numeric values are intentionally explicit repository fixtures.
func (s *EpochSuite) TestUpdateEpochInputsProcessed() {
	s.Run("MarksEpochProcessed", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		proof := DummyStateProof()
		proof.MachineHash = seed.App.TemplateHash

		err := s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, seed.App.ID, seed.App.IApplicationAddress.String(), 0, proof, SnapshotBoundary(0))
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_InputsProcessed, got.Status)
		s.True(got.HasCompleteStateProof())
		s.Equal(proof.MachineHash, *got.MachineHash)
		s.Equal(proof.TxBufferDataBlock, *got.TxBufferDataBlock)
		s.Equal(proofSiblingsToHashes(proof.TxBufferProof), got.TxBufferProof)
		s.Equal(proof.IflagsYDataBlock, *got.IflagsYDataBlock)
		s.Equal(proofSiblingsToHashes(proof.IflagsYProof), got.IflagsYProof)
		s.Equal(proof.HtifTohostDataBlock, *got.HtifTohostDataBlock)
		s.Equal(proofSiblingsToHashes(proof.HtifTohostProof), got.HtifTohostProof)
	})

	s.Run("RejectsIncompleteProofBeforeUpdate", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		err := s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, seed.App.ID, seed.App.IApplicationAddress.String(), 0, &StateProof{}, SnapshotBoundary(0))
		s.Require().ErrorIs(err, repository.ErrInvalidStateProof)

		got, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
		s.False(got.HasCompleteStateProof())
	})

	for _, status := range []ApplicationStatus{
		ApplicationStatus_Failed,
		ApplicationStatus_Diverged,
		ApplicationStatus_Corrupted,
		ApplicationStatus_GuestException,
		ApplicationStatus_MachineHalted,
		ApplicationStatus_McycleOverflow,
		ApplicationStatus_UnexpectedYield,
	} {
		s.Run("RejectsApplicationStatus/"+status.String(), func() {
			seed := Seed(s.Ctx, s.T(), s.Repo)
			reason := "application cannot publish a claimable epoch"
			err := s.Repo.UpdateApplicationStatus(
				s.Ctx, seed.App.ID, status, &reason,
			)
			s.Require().NoError(err)

			proof := DummyStateProof()
			proof.MachineHash = seed.App.TemplateHash
			err = s.Repo.UpdateEpochInputsProcessed(
				s.Ctx, seed.App.ID, seed.App.IApplicationAddress.String(), 0, proof, SnapshotBoundary(0))
			s.Require().ErrorIs(err, repository.ErrApplicationNotRunnable)
			s.Require().ErrorContains(err, status.String())

			got, err := s.Repo.GetEpoch(
				s.Ctx, seed.App.IApplicationAddress.String(), 0)
			s.Require().NoError(err)
			s.Equal(EpochStatus_Closed, got.Status)
			s.False(got.HasCompleteStateProof())
		})
	}

	s.Run("RejectsRemovedApplication", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		address := seed.App.IApplicationAddress.String()
		s.Require().NoError(s.Repo.UpdateApplicationEnabled(s.Ctx, seed.App.ID, false))
		s.Require().NoError(s.Repo.DeleteApplication(s.Ctx, seed.App.ID))

		proof := DummyStateProof()
		proof.MachineHash = seed.App.TemplateHash
		err := s.Repo.UpdateEpochInputsProcessed(s.Ctx, seed.App.ID, address, 0, proof, SnapshotBoundary(0))
		s.Require().ErrorIs(err, repository.ErrApplicationRemoved)
		s.Require().NotErrorIs(err, repository.ErrNoUpdate, "a removal is not a refused epoch state")
	})

	// A publication of a removed application must not write into the rows of
	// an application registered again at the same address. Here the new
	// application has the same template and a closed empty first epoch, so the
	// guarded update by address would match its epoch.
	s.Run("RejectsApplicationRegisteredAgainAtTheAddress", func() {
		removed := Seed(s.Ctx, s.T(), s.Repo)
		address := removed.App.IApplicationAddress
		s.Require().NoError(s.Repo.UpdateApplicationEnabled(s.Ctx, removed.App.ID, false))
		s.Require().NoError(s.Repo.DeleteApplication(s.Ctx, removed.App.ID))
		builder := NewApplicationBuilder().WithAddress(address)
		builder.app.TemplateHash = removed.App.TemplateHash
		registered := builder.Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(registered.ID).WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, registered, map[*Epoch][]*Input{epoch: nil}, 10))

		proof := DummyStateProof()
		proof.MachineHash = removed.App.TemplateHash
		err := s.Repo.UpdateEpochInputsProcessed(s.Ctx, removed.App.ID, address.String(), 0, proof, SnapshotBoundary(0))
		s.Require().ErrorIs(err, repository.ErrApplicationRemoved)
		s.Require().NotErrorIs(err, repository.ErrNoUpdate)

		got, err := s.Repo.GetEpoch(s.Ctx, address.String(), 0)
		s.Require().NoError(err)
		s.Equal(registered.ID, got.ApplicationID)
		s.Equal(EpochStatus_Closed, got.Status)
		s.False(got.HasCompleteStateProof())
	})

	// The update should fail when the previous epoch is still Open
	// (i.e., not yet past Closed). The SQL condition requires that the
	// previous epoch status is NOT IN (Open, Closed).
	s.Run("RejectsWhenPreviousEpochStillOpen", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch0 := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Open).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		epoch1 := NewEpochBuilder(app.ID).
			WithIndex(1).WithStatus(EpochStatus_Closed).
			WithBlocks(10, 19).WithInputBounds(1, 1).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithEpochIndex(1).
			WithBlockNumber(15).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch0: {input0}, epoch1: {input1}}, 20)
		s.Require().NoError(err)

		// Advance the durable cursor in order, while deliberately leaving
		// epoch0's status Open to exercise the previous-epoch gate.
		result0 := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		}
		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result0)
		s.Require().NoError(err)

		result1 := &AdvanceResult{
			EpochIndex: 1,
			InputIndex: 1,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		}
		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result1)
		s.Require().NoError(err)

		// Try to mark epoch1 as InputsProcessed; previous epoch0 is Open
		err = s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, app.ID, app.IApplicationAddress.String(), 1, &result0.StateProof, SnapshotBoundary(epoch1.InputIndexUpperBound))
		s.Require().ErrorIs(err, repository.ErrNoUpdate)

		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 1)
		s.Require().NoError(err)
		// Epoch1 should remain Closed -- not promoted to InputsProcessed
		s.Equal(EpochStatus_Closed, got.Status)
	})

	// The update should fail when the epoch still has pending
	// (unprocessed) inputs. The SQL requires pending_count == 0.
	s.Run("RejectsWhenPendingInputsRemain", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		// Create a single-epoch setup with 2 inputs
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 2).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(3).Build()
		input1 := NewInputBuilder().WithIndex(1).WithBlockNumber(7).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input0, input1}}, 10)
		s.Require().NoError(err)

		// Process only 1 of the 2 inputs
		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		}
		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result)
		s.Require().NoError(err)

		// Try to mark epoch as InputsProcessed; input1 is still pending
		err = s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, app.ID, app.IApplicationAddress.String(), 0, &result.StateProof, SnapshotBoundary(epoch.InputIndexUpperBound))
		s.Require().ErrorIs(err, repository.ErrNoUpdate)

		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		// Epoch should remain Closed since not all inputs are processed
		s.Equal(EpochStatus_Closed, got.Status)
	})

	// The update should fail when not all expected inputs are present.
	// total_count != (upper_bound - lower_bound).
	s.Run("RejectsWhenInputCountDoesNotMatchBounds", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		// Epoch expects 3 inputs (bounds 0..3) but we only provide 1.
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 3).Build()

		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input0}}, 10)
		s.Require().NoError(err)

		// Process the single input we do have
		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		}
		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result)
		s.Require().NoError(err)

		// Try to mark epoch as InputsProcessed
		err = s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, app.ID, app.IApplicationAddress.String(), 0, &result.StateProof, SnapshotBoundary(epoch.InputIndexUpperBound))
		s.Require().ErrorIs(err, repository.ErrNoUpdate)

		got, err := s.Repo.GetEpoch(s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		// Epoch should remain Closed since not all expected inputs are present
		s.Equal(EpochStatus_Closed, got.Status)
	})

	s.Run("RejectsNonExistentEpoch", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		err := s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, app.ID, app.IApplicationAddress.String(), 99, DummyStateProof(), SnapshotBoundary(0))
		s.Require().ErrorIs(err, repository.ErrNoUpdate)
	})
}

// TestUpsertPreservesNonOpenEpoch verifies the CASE/WHEN crash-recovery guard
// in CreateEpochsAndInputs: re-upserting an epoch that has advanced past OPEN
// must preserve the existing row's fields (status, block range, input bounds).
//
//nolint:mnd // Numeric values are intentionally explicit repository fixtures.
func (s *EpochSuite) TestUpsertPreservesNonOpenEpoch() {
	s.Run("PreservesClosedEpochFields", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		// Create and persist an epoch as CLOSED with known field values.
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 99).WithInputBounds(0, 5).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 100)
		s.Require().NoError(err)

		// Re-upsert the same epoch index with DIFFERENT field values.
		// The guard should silently preserve the existing CLOSED row.
		conflicting := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 200).WithInputBounds(0, 10).Build()

		err = s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{conflicting: {}}, 200)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(
			s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
		s.Equal(uint64(99), got.LastBlock,
			"LastBlock should be preserved from original epoch")
		s.Equal(uint64(5), got.InputIndexUpperBound,
			"InputIndexUpperBound should be preserved from original epoch")
	})

	s.Run("PreservesInputsProcessedEpochFields", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 50).WithInputBounds(0, 1).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 51)
		s.Require().NoError(err)
		StoreAdvanceResult(
			s.Ctx, s.T(), s.Repo, app.ID, 0, 0,
			InputCompletionStatus_Accepted, nil, nil,
		)

		// Advance past CLOSED so it is no longer OPEN.
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			app.IApplicationAddress.String(), epoch,
			EpochStatus_InputsProcessed)

		// Re-upsert with different values.
		conflicting := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 999).WithInputBounds(0, 99).Build()

		err = s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{conflicting: {}}, 999)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(
			s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_InputsProcessed, got.Status,
			"status should be preserved, not overwritten")
		s.Equal(uint64(50), got.LastBlock,
			"LastBlock should be preserved from original epoch")
		s.Equal(uint64(1), got.InputIndexUpperBound,
			"InputIndexUpperBound should be preserved from original epoch")
	})

	s.Run("AllowsUpdateOfOpenEpoch", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		// Create an OPEN epoch.
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Open).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		// Upsert with CLOSED status and new LastBlock.
		updated := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 50).WithInputBounds(0, 3).Build()

		err = s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{updated: {}}, 50)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(
			s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status,
			"OPEN epoch should be updated to CLOSED")
		s.Equal(uint64(50), got.LastBlock,
			"LastBlock should be updated for OPEN epoch")
	})
}

// TestEpochStatusTransitionTrigger verifies the database trigger that enforces
// valid epoch status transitions.
func (s *EpochSuite) TestEpochStatusTransitionTrigger() {
	s.Run("RejectsSkippedTransition", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// CLOSED -> CLAIM_COMPUTED skips INPUTS_PROCESSED — must fail.
		seed.Epoch.Status = EpochStatus_ClaimComputed
		err := s.Repo.UpdateEpochStatus(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch)
		s.Require().Error(err)
		s.Contains(err.Error(), "invalid epoch status transition")
	})

	s.Run("RejectsBackwardsTransition", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			seed.App.IApplicationAddress.String(), seed.Epoch,
			EpochStatus_InputsProcessed)

		// INPUTS_PROCESSED -> CLOSED is backwards — must fail.
		seed.Epoch.Status = EpochStatus_Closed
		err := s.Repo.UpdateEpochStatus(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch)
		s.Require().Error(err)
		s.Contains(err.Error(), "invalid epoch status transition")
	})

	s.Run("RequiresEvidenceForStageAcceptAndLoss", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, seed.App.Name, seed.Epoch, EpochStatus_ClaimComputed)
		for _, status := range []EpochStatus{EpochStatus_ClaimStaged, EpochStatus_ClaimAccepted, EpochStatus_ClaimLost} {
			update := *seed.Epoch
			update.Status = status
			s.Require().Error(s.Repo.UpdateEpochStatus(s.Ctx, seed.App.Name, &update))
		}
		stored, err := s.Repo.GetEpoch(s.Ctx, seed.App.Name, seed.Epoch.Index)
		s.Require().NoError(err)
		s.Equal(EpochStatus_ClaimComputed, stored.Status)
	})
	s.Run("AcceptsAndPreservesDistinctLocators", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, seed.App.Name, seed.Epoch, EpochStatus_ClaimAccepted)
		s.Require().NotNil(seed.Epoch.StagedTransactionHash)
		s.Require().NotNil(seed.Epoch.AcceptedTransactionHash)
		s.Equal(seed.Epoch.StagedTransactionHash, seed.Epoch.SubmittedTransactionHash)
		s.NotEqual(seed.Epoch.StagedTransactionHash, seed.Epoch.AcceptedTransactionHash)
		update := *seed.Epoch
		update.Status = EpochStatus_ClaimStaged
		s.Error(s.Repo.UpdateEpochStatus(s.Ctx, seed.App.Name, &update))
	})

	s.Run("AllowsSameStatusUpdate", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// CLOSED -> CLOSED should be allowed (idempotent).
		err := s.Repo.UpdateEpochStatus(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch)
		s.Require().NoError(err)
	})

	// Publication must go through the dedicated proof and snapshot writer.
	s.Run("RejectsInputsProcessedThroughGenericSetter", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		seed.Epoch.Status = EpochStatus_InputsProcessed
		err := s.Repo.UpdateEpochStatus(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch)
		s.Require().ErrorIs(err, repository.ErrSnapshotBoundaryRequired)

		got, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch.Index)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, got.Status)
	})

	// Verify CLAIM_COMPUTED succeeds when all required fields are present.
	s.Run("AllowsClaimComputedWithProofFields", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			seed.App.IApplicationAddress.String(), seed.Epoch,
			EpochStatus_InputsProcessed)

		seed.Epoch.CalculatedOutputsRoot = seed.Epoch.TxBufferDataBlock
		err := s.Repo.StoreClaimAndProofs(s.Ctx, seed.Epoch, nil)
		s.Require().NoError(err)

		got, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_ClaimComputed, got.Status)
	})

	// Verify PRT apps require commitment fields for CLAIM_COMPUTED.
	s.Run("RejectsPRTClaimComputedWithoutCommitment", func() {
		app := NewApplicationBuilder().
			WithConsensus(Consensus_PRT).
			Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		// Publish the machine proof but not the PRT commitment.
		proof := DummyStateProof()
		proof.MachineHash = app.TemplateHash
		err = s.Repo.UpdateEpochInputsProcessed(
			s.Ctx, app.ID, app.IApplicationAddress.String(), epoch.Index, proof, SnapshotBoundary(0),
		)
		s.Require().NoError(err)
		epoch.Status = EpochStatus_InputsProcessed

		// INPUTS_PROCESSED -> CLAIM_COMPUTED without commitment — must fail.
		epoch.CalculatedOutputsRoot = &proof.TxBufferDataBlock
		err = s.Repo.StoreClaimAndProofs(s.Ctx, epoch, nil)
		s.Require().Error(err)
		s.Contains(err.Error(), "PRT")
	})

	newPRTComputedEpoch := func() (*Application, *Epoch) {
		app := NewApplicationBuilder().
			WithConsensus(Consensus_PRT).
			Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 0).
			Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			app.IApplicationAddress.String(), epoch,
			EpochStatus_ClaimComputed)
		return app, epoch
	}

	s.Run("PRTAcceptsWithoutStage", func() {
		app, epoch := newPRTComputedEpoch()
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch, EpochStatus_ClaimAccepted)
		s.Nil(epoch.StagedAtBlock)
		s.Nil(epoch.StagedTransactionHash)
		s.Require().NotNil(epoch.AcceptedAtBlock)
		s.Nil(epoch.SubmittedAtBlock)
		s.Nil(epoch.SubmittedTransactionHash)
		s.True(epoch.OutputsExecutable())
		last, err := s.Repo.GetLastAcceptedEpochIndex(s.Ctx, app.Name)
		s.Require().NoError(err)
		s.Equal(epoch.Index, last)
		epochs, _, err := s.Repo.ListEpochs(s.Ctx, app.Name, repository.EpochFilter{
			Status: []EpochStatus{EpochStatus_ClaimAccepted},
		}, repository.Pagination{}, false)
		s.Require().NoError(err)
		s.Require().Len(epochs, 1)
		s.Nil(epochs[0].SubmittedAtBlock)
		s.Nil(epochs[0].SubmittedTransactionHash)
	})
	s.Run("PRTStageRequiresMatchingResult", func() {
		app, epoch := newPRTComputedEpoch()
		epoch.Status = EpochStatus_ClaimStaged
		s.ErrorContains(s.Repo.UpdateEpochStatus(s.Ctx, app.Name, epoch), "epoch_matching_result_check")
	})
}

func (s *EpochSuite) TestForeclosureDoesNotReplaceLocalProgress() {
	const (
		foreclosureBlock uint64 = 19
		stageBlock       uint64 = 10
	)
	for _, tc := range []struct {
		name          string
		status        EpochStatus
		inputBlock    uint64
		covered       uint64
		accepted      bool
		wantUndrained bool
		wantFlag      bool
	}{
		{"pending input before F", EpochStatus_Open, 4, foreclosureBlock, false, true, true},
		{"pending input in F", EpochStatus_Closed, foreclosureBlock, foreclosureBlock, false, true, true},
		{"pending input after F", EpochStatus_Open, foreclosureBlock + 1, foreclosureBlock, false, false, false},
		{"incomplete fact coverage", EpochStatus_Closed, 6, foreclosureBlock - 1, false, true, false},
		{"computed", EpochStatus_ClaimComputed, 5, foreclosureBlock, false, false, true},
		{"accept observed without local validation", EpochStatus_Closed, 5, foreclosureBlock, true, true, false},
	} {
		s.Run(tc.name, func() {
			app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
			index := tc.inputBlock / app.EpochLength
			first := index * app.EpochLength
			epoch := NewEpochBuilder(app.ID).WithIndex(index).
				WithBlocks(first, first+app.EpochLength-1).WithStatus(EpochStatus_Closed).WithInputBounds(0, 1).Build()
			if tc.status == EpochStatus_Open {
				epoch.Status = EpochStatus_Open
			}
			input := NewInputBuilder().WithEpochIndex(index).WithBlockNumber(tc.inputBlock).Build()
			s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, app, map[*Epoch][]*Input{epoch: {input}},
				max(foreclosureBlock, tc.inputBlock)))
			if tc.status == EpochStatus_ClaimComputed {
				s.storeAdvanceResult(app.ID, epoch.Index, input.Index, nil, nil)
				AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch, tc.status)
			}
			s.Require().NoError(s.Repo.UpdateApplicationForeclosure(s.Ctx, app.ID, foreclosureBlock, UniqueHash(), foreclosureBlock))
			var facts []repository.ClaimFact
			if tc.accepted {
				facts = []repository.ClaimFact{{WindowEnd: epoch.LastBlock,
					Stage:      &repository.EpochEvent{Block: stageBlock, TransactionHash: UniqueHash()},
					Acceptance: &repository.EpochEvent{Block: foreclosureBlock, TransactionHash: UniqueHash()}}}
			}
			s.Require().NoError(s.Repo.StoreClaimFacts(s.Ctx, app.ID, 0, tc.covered, facts))
			result := MarkForeclosedFixture(s.Ctx, s.T(), s.Repo, app, foreclosureBlock)
			s.Equal(tc.covered == foreclosureBlock, result.Ready)
			pending, err := s.Repo.HasUndrainedEpochsBeforeBlock(s.Ctx, app.ID, foreclosureBlock)
			s.Require().NoError(err)
			s.Equal(tc.wantUndrained, pending)
			stored, err := s.Repo.GetEpoch(s.Ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			s.Equal(tc.status, stored.Status)
			s.Equal(tc.wantFlag, stored.Foreclosed)
		})
	}
}
