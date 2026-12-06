// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

func (s *BulkOperationsSuite) TestAcceptedInputWithShortOutputsRoot() {
	const (
		stateHashPageSize = 10
		epochLength       = 10
		inputBlock        = 5
	)
	for _, consensus := range model.ConsensusAllValues {
		s.Run(consensus.String(), func() {
			app := NewApplicationBuilder().WithConsensus(consensus).Create(s.Ctx, s.T(), s.Repo)
			input := NewInputBuilder().WithIndex(0).WithBlockNumber(inputBlock).Build()
			next := NewInputBuilder().WithIndex(1).WithBlockNumber(inputBlock + 1).Build()
			inputs := []*model.Input{input, next}
			epoch := NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).
				WithBlocks(0, epochLength-1).WithInputBounds(0, uint64(len(inputs))).Build()
			s.Require().NoError(s.Repo.CreateEpochsAndInputs(
				s.Ctx, app, map[*model.Epoch][]*model.Input{epoch: inputs}, epochLength))
			proof := DummyStateProof()
			proof.HtifTohostDataBlock[16] = 31
			result := &model.AdvanceResult{
				EpochIndex:      epoch.Index,
				InputIndex:      input.Index,
				Status:          model.InputCompletionStatus_Accepted,
				StateProof:      *proof,
				IsDaveConsensus: consensus == model.Consensus_PRT,
				Outputs:         [][]byte{[]byte("first output")},
			}
			if result.IsDaveConsensus {
				result.PeriodicStateHashes = [][32]byte{UniqueHash()}
				result.PaddingRepetitions = model.InputHashCollectionCapacity - uint64(len(result.PeriodicStateHashes))
			}
			s.Require().NoError(s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result))
			storedInput, err := s.Repo.GetInput(s.Ctx, app.Name, input.Index)
			s.Require().NoError(err)
			s.Equal(model.InputCompletionStatus_Accepted, storedInput.Status)
			s.Equal(&result.MachineHash, storedInput.MachineHash)
			s.Equal(&result.TxBufferDataBlock, storedInput.TxBufferDataBlock)
			s.Nil(storedInput.ExceptionData)
			storedEpoch, err := s.Repo.GetEpoch(s.Ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			storedProof, err := storedEpoch.StateProof()
			s.Require().NoError(err)
			s.Equal(result.StateProof, storedProof)
			storedApp, err := s.Repo.GetApplication(s.Ctx, app.Name)
			s.Require().NoError(err)
			s.Equal(uint64(1), storedApp.ProcessedInputs)
			s.Equal(model.ApplicationStatus_OK, storedApp.Status)
			s.Nil(storedApp.Reason)
			completion, err := s.Repo.GetEpochCompletionState(s.Ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			s.Nil(completion.Problem)
			summary, err := s.Repo.ReplaySummary(s.Ctx, app.IApplicationAddress, repository.ReplayVerificationFull)
			s.Require().NoError(err)
			s.Equal(uint64(1), summary.ProcessedInputs)
			records, err := s.Repo.ReplayPage(s.Ctx, repository.ReplayPageRequest{
				ApplicationID: app.ID, FromInput: 0, ToInputExclusive: 1, Limit: 1,
				Verification: repository.ReplayVerificationFull,
			})
			s.Require().NoError(err)
			s.Require().Len(records, 1)
			s.Equal(result.Status, records[0].Input.Status)
			s.Equal(&result.MachineHash, records[0].Input.MachineHash)
			s.Equal(&result.TxBufferDataBlock, records[0].Input.TxBufferDataBlock)
			if result.IsDaveConsensus {
				total, err := s.Repo.CountEpochStateHashes(s.Ctx, app.ID, epoch.Index)
				s.Require().NoError(err)
				hashes, err := s.Repo.ListEpochStateHashes(s.Ctx, app.ID, epoch.Index, nil, stateHashPageSize)
				s.Require().NoError(err)
				expectedHashRows := len(result.PeriodicStateHashes) + 1
				s.Equal(uint64(expectedHashRows), total)
				s.Require().Len(hashes, expectedHashRows)
				s.Equal(common.Hash(result.PeriodicStateHashes[0]), hashes[0].MachineHash)
				s.Equal(uint64(1), hashes[0].Repetitions)
				s.Equal(model.FinalStateEntry(result.MachineHash, CanonicalPRTBundleHeight), hashes[1].MachineHash)
				s.Equal(result.PaddingRepetitions, hashes[1].Repetitions)
				s.Equal([]model.ReplayStateHash{
					{Index: 0, MachineHash: common.Hash(result.PeriodicStateHashes[0]), Repetitions: 1},
					{Index: 1, MachineHash: model.FinalStateEntry(result.MachineHash, CanonicalPRTBundleHeight),
						Repetitions: result.PaddingRepetitions},
				}, records[0].StateHashes)
			} else {
				s.Empty(records[0].StateHashes)
			}
			s.Require().ErrorIs(s.Repo.StoreAdvanceResult(s.Ctx, app.ID, result), repository.ErrAdvanceCursorMismatch)
			successor := *result
			successor.InputIndex = next.Index
			successor.StateProof = *DummyStateProof()
			successor.Outputs = [][]byte{[]byte("second output")}
			s.Require().NoError(s.Repo.StoreAdvanceResult(s.Ctx, app.ID, &successor))

			storedNext, err := s.Repo.GetInput(s.Ctx, app.Name, next.Index)
			s.Require().NoError(err)
			s.Equal(model.InputCompletionStatus_Accepted, storedNext.Status)
			storedEpoch, err = s.Repo.GetEpoch(s.Ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			storedProof, err = storedEpoch.StateProof()
			s.Require().NoError(err)
			s.Equal(successor.StateProof, storedProof)

			const acceptedInputs = 2
			outputs, total, err := s.Repo.ListOutputs(s.Ctx, app.Name, repository.OutputFilter{}, repository.Pagination{}, false)
			s.Require().NoError(err)
			s.Equal(uint64(acceptedInputs), total)
			s.Require().Len(outputs, acceptedInputs)
			s.Equal(result.Outputs[0], outputs[0].RawData)
			s.Equal(successor.Outputs[0], outputs[1].RawData)
			storedApp, err = s.Repo.GetApplication(s.Ctx, app.Name)
			s.Require().NoError(err)
			s.Equal(uint64(acceptedInputs), storedApp.ProcessedInputs)
			s.Equal(model.ApplicationStatus_OK, storedApp.Status)
			s.Nil(storedApp.Reason)
		})
	}
	s.Run("RejectsStaleResultAfterFailure", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		reason := "another service stopped the application"
		s.Require().NoError(s.Repo.UpdateApplicationStatus(s.Ctx, seed.App.ID, model.ApplicationStatus_Failed, &reason))
		proof := DummyStateProof()
		proof.HtifTohostDataBlock[16] = 31
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, &model.AdvanceResult{
			EpochIndex: seed.Epoch.Index,
			InputIndex: seed.Input.Index,
			Status:     model.InputCompletionStatus_Accepted,
			StateProof: *proof,
		})
		s.Require().ErrorIs(err, repository.ErrApplicationNotRunnable)
		input, err := s.Repo.GetInput(s.Ctx, seed.App.Name, seed.Input.Index)
		s.Require().NoError(err)
		s.Equal(model.InputCompletionStatus_None, input.Status)
		s.Nil(input.MachineHash)
		epoch, err := s.Repo.GetEpoch(s.Ctx, seed.App.Name, seed.Epoch.Index)
		s.Require().NoError(err)
		s.False(epoch.HasCompleteStateProof())
		app, err := s.Repo.GetApplication(s.Ctx, seed.App.Name)
		s.Require().NoError(err)
		s.Zero(app.ProcessedInputs)
		s.Equal(model.ApplicationStatus_Failed, app.Status)
		s.Equal(&reason, app.Reason)
	})
}
