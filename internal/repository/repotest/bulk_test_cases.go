// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"context"
	"fmt"
	"sync"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type BulkOperationsSuite struct {
	BaseSuite
}

func NewBulkOperationsSuite(factory RepositoryFactory) *BulkOperationsSuite {
	return &BulkOperationsSuite{BaseSuite: BaseSuite{factory: factory}}
}

//nolint:mnd // Numeric values are intentionally explicit repository fixtures.
func (s *BulkOperationsSuite) TestStoreAdvanceResult() {
	s.Run("RejectsNilResult", func() {
		err := s.Repo.StoreAdvanceResult(s.Ctx, 0, nil)
		s.Require().EqualError(err, "advance result must not be nil")
	})

	s.Run("AcceptedInput", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		machineHash := crypto.Keccak256Hash([]byte("machine"))
		txBufferDataBlock := crypto.Keccak256Hash([]byte("outputs"))
		proof := DummyStateProof()
		proof.MachineHash = machineHash
		proof.TxBufferDataBlock = txBufferDataBlock

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("output1"), []byte("output2")},
			Reports:    [][]byte{[]byte("report1")},
			StateProof: *proof,
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		// Verify the input was updated
		input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input.Status)
		s.Require().NotNil(input.MachineHash)
		s.Equal(machineHash, *input.MachineHash)
		epoch, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Require().NotNil(epoch.MachineHash)
		s.Equal(machineHash, *epoch.MachineHash)
		s.Require().NotNil(epoch.TxBufferDataBlock)
		s.Equal(txBufferDataBlock, *epoch.TxBufferDataBlock)
		s.True(epoch.HasCompleteStateProof())
		s.Equal(proof.IflagsYDataBlock, *epoch.IflagsYDataBlock)
		s.Equal(proof.HtifTohostDataBlock, *epoch.HtifTohostDataBlock)

		// Verify outputs were created
		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(outputs, 2)
		s.Equal(uint64(2), total)

		// Verify reports were created
		reports, total, err := s.Repo.ListReports(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.ReportFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(reports, 1)
		s.Equal(uint64(1), total)
	})

	s.Run("RejectedInput", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		machineHash := crypto.Keccak256Hash([]byte("machine-rejected"))
		proof := DummyStateProof()
		proof.MachineHash = machineHash

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Rejected,
			Reports:    [][]byte{[]byte("rejection report")},
			StateProof: *proof,
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Rejected, input.Status)
		report, err := s.Repo.GetReport(s.Ctx, seed.App.Name, 0)
		s.Require().NoError(err)
		s.Require().NotNil(report)
		s.Equal(result.Reports[0], report.RawData)
		s.Zero(report.InputIndex)
		s.Zero(report.EpochIndex)
		epoch, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Nil(epoch.MachineHash, "rejection must leave the pre-input epoch state unchanged")
		s.Nil(epoch.TxBufferDataBlock)
	})

	for _, status := range []InputCompletionStatus{
		InputCompletionStatus_Exception,
		InputCompletionStatus_MachineHalted,
		InputCompletionStatus_Overflow,
		InputCompletionStatus_UnexpectedYield,
	} {
		s.Run("CompletedStatus/"+status.String(), func() {
			seed := Seed(s.Ctx, s.T(), s.Repo)
			var exceptionData []byte
			if status == InputCompletionStatus_Exception {
				exceptionData = []byte{0xff, 0x00, 0x80}
			}
			proof := DummyTerminalStateProof()
			result := &AdvanceResult{
				EpochIndex:    0,
				InputIndex:    0,
				Status:        status,
				Reports:       [][]byte{[]byte("terminal report")},
				ExceptionData: exceptionData,
				StateProof:    *proof,
			}

			err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
			s.Require().NoError(err)
			input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
			s.Require().NoError(err)
			s.Equal(status, input.Status)
			s.Equal(exceptionData, input.ExceptionData)
			report, err := s.Repo.GetReport(s.Ctx, seed.App.Name, 0)
			s.Require().NoError(err)
			s.Require().NotNil(report)
			s.Equal(result.Reports[0], report.RawData)
			s.Zero(report.InputIndex)
			s.Zero(report.EpochIndex)
			epoch, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
			s.Require().NoError(err)
			s.Require().NotNil(epoch.MachineHash)
			s.Equal(result.MachineHash, *epoch.MachineHash)
			s.Require().NotNil(epoch.TxBufferDataBlock)
			s.Equal(result.TxBufferDataBlock, *epoch.TxBufferDataBlock)
			s.Equal(proofSiblingsToHashes(proof.TxBufferProof), epoch.TxBufferProof)
			s.Equal(proof.IflagsYDataBlock, *epoch.IflagsYDataBlock)
			s.Equal(proofSiblingsToHashes(proof.IflagsYProof), epoch.IflagsYProof)
			s.Equal(proof.HtifTohostDataBlock, *epoch.HtifTohostDataBlock)
			s.Equal(proofSiblingsToHashes(proof.HtifTohostProof), epoch.HtifTohostProof)
			s.True(epoch.HasCompleteStateProof())

			app, err := s.Repo.GetApplication(s.Ctx, seed.App.IApplicationAddress.String())
			s.Require().NoError(err)
			expectedStatus, ok := status.TerminalApplicationStatus()
			s.Require().True(ok)
			s.Equal(expectedStatus, app.Status)
			s.Require().NotNil(app.Reason)
			s.Contains(*app.Reason, "input 0 completed with "+status.String())
		})
	}

	s.Run("RejectsOutputsForNonacceptedInput", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Rejected,
			Outputs:    [][]byte{[]byte("must-not-be-stored")},
		})
		s.Require().ErrorContains(err, "must not contain outputs")
	})

	s.Run("RejectsCursorAndEpochMismatches", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		base := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 1,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		}
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, base)
		s.Require().ErrorIs(err, repository.ErrAdvanceCursorMismatch)

		base.InputIndex = 0
		base.EpochIndex = 1
		err = s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, base)
		s.Require().ErrorIs(err, repository.ErrAdvanceCursorMismatch)
	})

	s.Run("RejectsResultAfterTerminalInput", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 1).Build()
		input0 := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
		input1 := NewInputBuilder().WithIndex(1).WithBlockNumber(6).Build()
		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx,
			app,
			map[*Epoch][]*Input{epoch: {input0, input1}},
			10,
		)
		s.Require().NoError(err)
		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_MachineHalted,
			StateProof: *DummyTerminalStateProof(),
		})
		s.Require().NoError(err)

		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 1,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *DummyStateProof(),
		})
		s.Require().ErrorIs(err, repository.ErrAdvanceAfterTerminal)
		s.Require().ErrorIs(err, repository.ErrApplicationNotRunnable)
	})

	s.Run("RejectsResultWhileApplicationFailedWithoutPartialWrites", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		reason := "runtime unavailable"
		s.Require().NoError(s.Repo.UpdateApplicationStatus(
			s.Ctx, seed.App.ID, ApplicationStatus_Failed, &reason))

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("must roll back")},
			StateProof: *DummyStateProof(),
		})
		s.Require().ErrorIs(err, repository.ErrApplicationNotRunnable)
		s.NotErrorIs(err, repository.ErrAdvanceAfterTerminal)

		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)
		s.Nil(input.MachineHash)

		epoch, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Nil(epoch.MachineHash)
		s.Nil(epoch.TxBufferDataBlock)

		processed, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Zero(processed)

		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Zero(total)
	})

	for _, test := range []struct {
		name          string
		status        InputCompletionStatus
		exceptionData []byte
	}{
		{"ExceptionWithoutData", InputCompletionStatus_Exception, nil},
		{"AcceptedWithExceptionData", InputCompletionStatus_Accepted, []byte("unexpected")},
	} {
		s.Run("Rejects"+test.name, func() {
			seed := Seed(s.Ctx, s.T(), s.Repo)
			err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, &AdvanceResult{
				EpochIndex:    0,
				InputIndex:    0,
				Status:        test.status,
				ExceptionData: test.exceptionData,
				StateProof: StateProof{
					MachineHash:       UniqueHash(),
					TxBufferDataBlock: UniqueHash(),
				},
			})
			s.Require().ErrorContains(err, "exception data")
		})
	}

	invalidStatuses := []InputCompletionStatus{
		InputCompletionStatus_None,
		"OUTPUTS_LIMIT_EXCEEDED",
		"REPORTS_LIMIT_EXCEEDED",
		"CYCLE_LIMIT_EXCEEDED",
		"TIME_LIMIT_EXCEEDED",
		"PAYLOAD_LENGTH_LIMIT_EXCEEDED",
		"INVALID",
	}
	for _, status := range invalidStatuses {
		s.Run("RejectsNoncompletedStatus/"+status.String(), func() {
			seed := Seed(s.Ctx, s.T(), s.Repo)
			result := &AdvanceResult{
				EpochIndex: 0,
				InputIndex: 0,
				Status:     status,
				Outputs:    [][]byte{[]byte("must-not-be-stored")},
				StateProof: StateProof{
					MachineHash: UniqueHash(),
				},
			}

			err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
			s.Require().ErrorContains(err, "noncompleted status")
			input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
			s.Require().NoError(err)
			s.Equal(InputCompletionStatus_None, input.Status)
		})
	}

	s.Run("WithNoOutputsOrReports", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		machineHash := crypto.Keccak256Hash([]byte("machine-empty"))
		proof := DummyStateProof()
		proof.MachineHash = machineHash

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			StateProof: *proof,
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input.Status)
	})

	// A result for the current input but a different epoch is rejected by the
	// locked-row preflight before any child rows are inserted.
	s.Run("RejectsEpochMismatchBeforeWrites", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		result := &AdvanceResult{
			EpochIndex: 99, // non-existent epoch
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("should-be-rolled-back")},
			Reports:    [][]byte{[]byte("should-be-rolled-back")},
			StateProof: *DummyStateProof(),
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().ErrorIs(err, repository.ErrAdvanceCursorMismatch)

		// Input status should remain unchanged (NONE)
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)

		// No outputs should have been persisted
		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Equal(uint64(0), total)

		// No reports should have been persisted
		reports, total, err := s.Repo.ListReports(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.ReportFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(reports)
		s.Equal(uint64(0), total)

		// ProcessedInputs should remain at 0
		count, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(0), count)
	})

	s.Run("DaveConsensusWithStateHashes", func() {
		seed := SeedWithConsensus(s.Ctx, s.T(), s.Repo, Consensus_PRT)
		machineHash := crypto.Keccak256Hash([]byte("dave-machine"))
		txBufferDataBlock := crypto.Keccak256Hash([]byte("dave-outputs"))
		proof := DummyStateProof()
		proof.MachineHash = machineHash
		proof.TxBufferDataBlock = txBufferDataBlock

		hash1 := [32]byte(crypto.Keccak256Hash([]byte("state-1")))
		hash2 := [32]byte(crypto.Keccak256Hash([]byte("state-2")))
		hash3 := [32]byte(crypto.Keccak256Hash([]byte("state-3")))
		hashes := [][32]byte{hash1, hash2, hash3}

		result := &AdvanceResult{
			EpochIndex:          0,
			InputIndex:          0,
			Status:              InputCompletionStatus_Accepted,
			Outputs:             [][]byte{[]byte("dave-output")},
			PeriodicStateHashes: hashes,
			PaddingRepetitions:  InputHashCollectionCapacity - uint64(len(hashes)),
			IsDaveConsensus:     true,
			StateProof:          *proof,
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		// Verify one row per collected entry plus the padding row.
		epochIdx := uint64(0)
		total, err := s.Repo.CountEpochStateHashes(s.Ctx, seed.App.ID, epochIdx)
		s.Require().NoError(err)
		stateHashes, err := s.Repo.ListEpochStateHashes(s.Ctx, seed.App.ID, epochIdx, nil, 10)
		s.Require().NoError(err)
		expectedStateHashRows := len(hashes) + 1
		s.Len(stateHashes, expectedStateHashRows)
		s.Equal(uint64(expectedStateHashRows), total)

		// Verify intermediate hashes have Repetitions=1
		s.Equal(common.Hash(hash1), stateHashes[0].MachineHash)
		s.Equal(uint64(1), stateHashes[0].Repetitions)
		s.Equal(common.Hash(hash2), stateHashes[1].MachineHash)
		s.Equal(uint64(1), stateHashes[1].Repetitions)
		s.Equal(common.Hash(hash3), stateHashes[2].MachineHash)
		s.Equal(uint64(1), stateHashes[2].Repetitions)

		// Verify the final entry has PaddingRepetitions as Repetitions.
		tail := stateHashes[len(hashes)]
		s.Equal(FinalStateEntry(machineHash, CanonicalPRTBundleHeight), tail.MachineHash)
		s.Equal(result.PaddingRepetitions, tail.Repetitions)

		// Verify outputs were also created
		outputs, _, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(outputs, 1)

		// Verify input was updated
		input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input.Status)
	})

	const resultPageLimit = 10
	const hashesAboveExtendedProtocolParameterLimit = 11_000

	s.Run("DaveConsensusStreamsStateHashesAboveParameterLimit", func() {
		seed := SeedWithConsensus(s.Ctx, s.T(), s.Repo, Consensus_PRT)
		hashes := make([][32]byte, hashesAboveExtendedProtocolParameterLimit)
		machineHash := UniqueHash()
		proof := DummyStateProof()
		proof.MachineHash = machineHash
		result := &AdvanceResult{
			EpochIndex:          0,
			InputIndex:          0,
			Status:              InputCompletionStatus_Accepted,
			PeriodicStateHashes: hashes,
			PaddingRepetitions:  InputHashCollectionCapacity - uint64(len(hashes)),
			IsDaveConsensus:     true,
			StateProof:          *proof,
		}

		s.Require().NoError(s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result))
		epochIndex := uint64(0)
		expectedRows := len(hashes) + 1
		total, err := s.Repo.CountEpochStateHashes(s.Ctx, seed.App.ID, epochIndex)
		s.Require().NoError(err)
		const pageSize = 10_000
		var stateHashes []EpochStateHash
		var cursor *uint64
		for {
			page, err := s.Repo.ListEpochStateHashes(s.Ctx, seed.App.ID, epochIndex, cursor, pageSize)
			s.Require().NoError(err)
			stateHashes = append(stateHashes, page...)
			s.Require().LessOrEqual(len(stateHashes), expectedRows)
			if len(page) < pageSize {
				break
			}
			last := page[len(page)-1].Index
			cursor = &last
		}
		for index, row := range stateHashes {
			s.Equal(uint64(index), row.Index)
		}
		s.Equal(uint64(expectedRows), total)
		s.Require().Len(stateHashes, expectedRows)
		for _, index := range []int{0, len(hashes) / 2, len(hashes) - 1} {
			s.Equal(common.Hash(hashes[index]), stateHashes[index].MachineHash)
			s.Equal(uint64(index), stateHashes[index].Index)
			s.Equal(uint64(1), stateHashes[index].Repetitions)
		}
		tail := stateHashes[len(hashes)]
		s.Equal(FinalStateEntry(machineHash, CanonicalPRTBundleHeight), tail.MachineHash)
		s.Equal(uint64(len(hashes)), tail.Index)
		s.Equal(InputHashCollectionCapacity-uint64(len(hashes)), tail.Repetitions)
	})

	s.Run("DaveConsensusEntriesRemainOrderedAcrossInputs", func() {
		app := NewApplicationBuilder().WithConsensus(Consensus_PRT).Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 2).Build()
		inputs := []*Input{
			NewInputBuilder().WithIndex(0).WithBlockNumber(1).Build(),
			NewInputBuilder().WithIndex(1).WithBlockNumber(2).Build(),
		}
		s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, app, map[*Epoch][]*Input{epoch: inputs}, 10))
		entries := [][][32]byte{
			{[32]byte(UniqueHash()), [32]byte(UniqueHash())},
			{[32]byte(UniqueHash())},
		}
		proof := DummyStateProof()
		statuses := []InputCompletionStatus{InputCompletionStatus_Accepted, InputCompletionStatus_Rejected}
		for inputIndex, inputEntries := range entries {
			// A rejected input retains the preceding canonical state proof.
			s.Require().NoError(s.Repo.StoreAdvanceResult(s.Ctx, app.ID, &AdvanceResult{
				EpochIndex:          epoch.Index,
				InputIndex:          uint64(inputIndex),
				Status:              statuses[inputIndex],
				StateProof:          *proof,
				PeriodicStateHashes: inputEntries,
				PaddingRepetitions:  InputHashCollectionCapacity - uint64(len(inputEntries)),
				IsDaveConsensus:     true,
			}))
		}
		total, err := s.Repo.CountEpochStateHashes(s.Ctx, app.ID, epoch.Index)
		s.Require().NoError(err)
		stored, err := s.Repo.ListEpochStateHashes(s.Ctx, app.ID, epoch.Index, nil, 10)
		s.Require().NoError(err)
		s.Require().Len(stored, 5)
		s.Equal(uint64(len(stored)), total)
		var rowIndex uint64
		for inputIndex, inputEntries := range entries {
			for _, entry := range inputEntries {
				row := stored[rowIndex]
				s.Equal(rowIndex, row.Index)
				s.Equal(uint64(inputIndex), row.InputIndex)
				s.Equal(common.Hash(entry), row.MachineHash)
				s.Equal(uint64(1), row.Repetitions)
				rowIndex++
			}
			paddingRow := stored[rowIndex]
			s.Equal(rowIndex, paddingRow.Index)
			s.Equal(uint64(inputIndex), paddingRow.InputIndex)
			s.Equal(FinalStateEntry(proof.MachineHash, CanonicalPRTBundleHeight), paddingRow.MachineHash)
			s.Equal(InputHashCollectionCapacity-uint64(len(inputEntries)), paddingRow.Repetitions)
			rowIndex++
		}
	})

	s.Run("DaveConsensusRollsBackChildrenOnInvalidHashSpan", func() {
		seed := SeedWithConsensus(s.Ctx, s.T(), s.Repo, Consensus_PRT)
		proof := DummyStateProof()
		proof.TxBufferDataBlock = UniqueHash()
		proof.MachineHash = UniqueHash()
		result := &AdvanceResult{
			EpochIndex:         0,
			InputIndex:         0,
			Status:             InputCompletionStatus_Accepted,
			Outputs:            [][]byte{[]byte("must-roll-back")},
			Reports:            [][]byte{[]byte("must-roll-back")},
			PaddingRepetitions: 0,
			IsDaveConsensus:    true,
			StateProof:         *proof,
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().ErrorContains(err, "does not cover input hash collection capacity")
		// The complete proof and locked rows let this transaction insert the
		// output and report before state-hash shape validation fails. Their
		// absence below is the rollback witness.

		input, err := s.Repo.GetInput(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)
		outputs, outputCount, err := s.Repo.ListOutputs(
			s.Ctx,
			seed.App.IApplicationAddress.String(),
			repository.OutputFilter{},
			repository.Pagination{Limit: resultPageLimit},
			false,
		)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Zero(outputCount)
		reports, reportCount, err := s.Repo.ListReports(
			s.Ctx,
			seed.App.IApplicationAddress.String(),
			repository.ReportFilter{},
			repository.Pagination{Limit: resultPageLimit},
			false,
		)
		s.Require().NoError(err)
		s.Empty(reports)
		s.Zero(reportCount)
		epochIndex := uint64(0)
		stateHashCount, err := s.Repo.CountEpochStateHashes(s.Ctx, seed.App.ID, epochIndex)
		s.Require().NoError(err)
		stateHashes, err := s.Repo.ListEpochStateHashes(s.Ctx, seed.App.ID, epochIndex, nil, resultPageLimit)
		s.Require().NoError(err)
		s.Empty(stateHashes)
		s.Zero(stateHashCount)
		epoch, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), seed.Epoch.Index)
		s.Require().NoError(err)
		s.False(epoch.HasCompleteStateProof())
		app, err := s.Repo.GetApplication(s.Ctx, seed.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(0), app.ProcessedInputs)
		s.Equal(ApplicationStatus_OK, app.Status)
	})
}

func (s *BulkOperationsSuite) TestStoreAdvanceResultPreflight() {
	// The application cursor is locked and checked before any child rows are
	// written, so an unexpected input index is a preflight rejection.
	s.Run("RejectsUnexpectedInputIndex", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 999, // non-existent input index
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("must-not-be-inserted")},
			Reports:    [][]byte{[]byte("must-not-be-inserted")},
			StateProof: *DummyStateProof(),
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().ErrorIs(err, repository.ErrAdvanceCursorMismatch)

		// Verify the preflight rejected the result before inserting outputs.
		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Equal(uint64(0), total)

		// Verify the preflight rejected the result before inserting reports.
		reports, total, err := s.Repo.ListReports(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.ReportFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(reports)
		s.Equal(uint64(0), total)

		// Verify the original input is untouched
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)

		// Verify ProcessedInputs remains 0
		count, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(0), count)
	})

	// A missing application row is a removal. The store finds it while it
	// acquires the aggregate row, before it writes anything.
	s.Run("RejectsUnknownApplication", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("must-not-be-inserted")},
			Reports:    [][]byte{[]byte("must-not-be-inserted")},
			StateProof: *DummyStateProof(),
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, 999999, result)
		s.Require().ErrorIs(err, repository.ErrApplicationRemoved)
		s.Require().NotErrorIs(err, repository.ErrNotFound)

		// Verify the original input is untouched
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)

		// Verify no outputs were persisted
		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Equal(uint64(0), total)
	})

	// The application row exists and its cursor names the result's input, but
	// that input row does not exist. The locked application was not removed,
	// so this is a missing row and not a removal.
	s.Run("RejectsMissingInputRow", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)
		epoch := NewEpochBuilder(app.ID).WithIndex(0).WithStatus(EpochStatus_Closed).
			WithBlocks(0, 9).WithInputBounds(0, 1).Build()
		s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, app, map[*Epoch][]*Input{epoch: nil}, 10))
		cursor, err := s.Repo.GetProcessedInputCount(s.Ctx, app.Name)
		s.Require().NoError(err)
		s.Require().Zero(cursor, "the cursor must name input 0")

		err = s.Repo.StoreAdvanceResult(s.Ctx, app.ID, &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("must-not-be-inserted")},
			Reports:    [][]byte{[]byte("must-not-be-inserted")},
			StateProof: *DummyStateProof(),
		})
		s.Require().ErrorIs(err, repository.ErrNotFound)
		s.Require().NotErrorIs(err, repository.ErrApplicationRemoved)

		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, app.Name, repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Zero(total)
		reports, total, err := s.Repo.ListReports(
			s.Ctx, app.Name, repository.ReportFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(reports)
		s.Zero(total)
		cursor, err = s.Repo.GetProcessedInputCount(s.Ctx, app.Name)
		s.Require().NoError(err)
		s.Zero(cursor)
	})

	// A Dave result that names the wrong epoch is also rejected by locked-row
	// preflight; state-hash insertion is never reached.
	s.Run("DaveConsensusRejectsEpochMismatch", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)
		hashes := [][32]byte{{1}, {2}}

		result := &AdvanceResult{
			EpochIndex:          99, // non-existent epoch
			InputIndex:          0,
			Status:              InputCompletionStatus_Accepted,
			Outputs:             [][]byte{[]byte("must-not-be-inserted")},
			PeriodicStateHashes: hashes,
			PaddingRepetitions:  InputHashCollectionCapacity - uint64(len(hashes)),
			IsDaveConsensus:     true,
			StateProof:          *DummyStateProof(),
		}

		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().ErrorIs(err, repository.ErrAdvanceCursorMismatch)

		// Verify the preflight rejected the result before inserting outputs.
		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Equal(uint64(0), total)

		// Verify the input remains unprocessed
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status)
	})
}

func (s *BulkOperationsSuite) TestStoreClaimAndProofs() {
	s.Run("StoresClaimAndOutputProofs", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// First store an advance result to create outputs.
		machineHash := crypto.Keccak256Hash([]byte("machine"))
		outputData := []byte("output-for-claim")
		txBufferDataBlock := crypto.Keccak256Hash([]byte("outputs-merkle"))
		stateProof := DummyStateProof()
		stateProof.MachineHash = machineHash
		stateProof.TxBufferDataBlock = txBufferDataBlock

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{outputData},
			StateProof: *stateProof,
		}
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		// Publish the final state proof only after all inputs are stored.
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			seed.App.IApplicationAddress.String(), seed.Epoch, EpochStatus_InputsProcessed)

		seed.Epoch.CalculatedOutputsRoot = seed.Epoch.TxBufferDataBlock

		// Now store claim and proofs using Commitment/CommitmentProof fields
		commitmentHash := crypto.Keccak256Hash([]byte("commitment"))
		seed.Epoch.Commitment = &commitmentHash
		seed.Epoch.CommitmentProof = []common.Hash{UniqueHash(), UniqueHash()}

		outputHash := crypto.Keccak256Hash(outputData)
		proof := []common.Hash{UniqueHash(), UniqueHash()}
		out := &Output{
			InputEpochApplicationID: seed.App.ID,
			InputIndex:              0,
			Index:                   0,
			RawData:                 outputData,
			Hash:                    &outputHash,
			OutputHashesSiblings:    proof,
		}

		err = s.Repo.StoreClaimAndProofs(s.Ctx, seed.Epoch, WriteProofs(out))
		s.Require().NoError(err)

		gotEpoch, err := s.Repo.GetEpoch(s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_ClaimComputed, gotEpoch.Status)
		s.Require().NotNil(gotEpoch.Commitment)
		s.Equal(commitmentHash, *gotEpoch.Commitment)
	})
}

func (s *BulkOperationsSuite) TestStoreTournamentEvents() {
	const (
		joinedEventScanEnd   uint64 = 100
		advancedEventScanEnd uint64 = 200
		deletedEventScanEnd  uint64 = 300
	)
	// setupTournamentWithMatch creates a PRT app with a tournament, two
	// commitments, and one match, all stored via StoreTournamentEvents.
	type tournamentSetup struct {
		app        *Application
		tournAddr  common.Address
		tournament *Tournament
		match      *Match
	}
	setupTournamentWithMatch := func() *tournamentSetup {
		s.T().Helper()
		app := NewApplicationBuilder().
			WithConsensus(Consensus_PRT).
			Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		tournAddr := UniqueAddress()
		tournament := NewTournamentBuilder(app.ID).
			WithEpochIndex(0).WithAddress(tournAddr).Build()
		err = s.Repo.CreateTournament(
			s.Ctx, app.IApplicationAddress.String(), tournament)
		s.Require().NoError(err)

		commitment1 := NewCommitmentBuilder(app.ID).
			WithEpochIndex(0).WithTournamentAddress(tournAddr).Build()
		commitment2 := NewCommitmentBuilder(app.ID).
			WithEpochIndex(0).WithTournamentAddress(tournAddr).Build()

		matchIDHash := UniqueHash()
		match := NewMatchBuilder(app.ID).
			WithEpochIndex(0).
			WithTournamentAddress(tournAddr).
			WithIDHash(matchIDHash).
			WithCommitmentOne(commitment1.Commitment).
			WithCommitmentTwo(commitment2.Commitment).
			Build()

		err = StoreTournamentEvents(
			s.Ctx, s.Repo, app.ID,
			[]*repository.TournamentEventBatch{{Tournament: tournament,
				Commitments: []*Commitment{commitment1, commitment2}, Matches: []*Match{match}}}, joinedEventScanEnd)
		s.Require().NoError(err)

		return &tournamentSetup{app: app, tournAddr: tournAddr, tournament: tournament, match: match}
	}

	s.Run("StoresCommitmentsAndMatches", func() {
		ts := setupTournamentWithMatch()

		// Verify commitment was stored
		gotCommitment, err := s.Repo.GetCommitment(
			s.Ctx, ts.app.IApplicationAddress.String(),
			0, ts.tournAddr.String(), ts.match.CommitmentOne.Hex())
		s.Require().NoError(err)
		s.Equal(ts.match.CommitmentOne, gotCommitment.Commitment)

		// Verify match was stored
		gotMatch, err := s.Repo.GetMatch(
			s.Ctx, ts.app.IApplicationAddress.String(),
			0, ts.tournAddr.String(), ts.match.IDHash.Hex())
		s.Require().NoError(err)
		s.Equal(ts.match.IDHash, gotMatch.IDHash)
	})

	s.Run("StoresMatchAdvanced", func() {
		ts := setupTournamentWithMatch()

		// Now store a match advanced event for the existing match
		ma := NewMatchAdvancedBuilder(ts.app.ID).
			WithEpochIndex(0).
			WithTournamentAddress(ts.tournAddr).
			WithIDHash(ts.match.IDHash).
			Build()
		ts.tournament.Snapshot.AsOfBlock = advancedEventScanEnd

		err := StoreTournamentEvents(
			s.Ctx, s.Repo, ts.app.ID,
			[]*repository.TournamentEventBatch{{Tournament: ts.tournament, MatchAdvances: []*MatchAdvanced{ma}}}, advancedEventScanEnd)
		s.Require().NoError(err)

		// Verify match advanced was stored
		gotMA, err := s.Repo.GetMatchAdvanced(
			s.Ctx, ts.app.IApplicationAddress.String(),
			0, ts.tournAddr.String(), ts.match.IDHash.Hex(), ma.TxHash, ma.LogIndex)
		s.Require().NoError(err)
		s.Require().NotNil(gotMA)
		s.Equal(ma.OtherParent, gotMA.OtherParent)
	})

	s.Run("UpdatesDeletedMatches", func() {
		ts := setupTournamentWithMatch()

		// Mark the match as deleted (winner decided)
		deletedMatch := *ts.match
		deletedMatch.Winner = WinnerCommitment_ONE
		deletedMatch.DeletionReason = MatchDeletionReason_TIMEOUT
		deletedMatch.DeletionBlockNumber = advancedEventScanEnd
		deletedMatch.DeletionTxHash = new(UniqueHash())
		deletedMatch.DeletionLogIndex = new(uint64(0))
		deletedMatch.Snapshot = MatchSnapshot{
			AsOfBlock: deletedEventScanEnd, Phase: MatchPhaseUninitialized, TimeoutOutcome: MatchTimeoutNone,
		}
		ts.tournament.Snapshot.AsOfBlock = deletedEventScanEnd

		err := StoreTournamentEvents(
			s.Ctx, s.Repo, ts.app.ID,
			[]*repository.TournamentEventBatch{{Tournament: ts.tournament, Matches: []*Match{&deletedMatch}}}, deletedEventScanEnd)
		s.Require().NoError(err)

		// Verify the match was updated
		gotMatch, err := s.Repo.GetMatch(
			s.Ctx, ts.app.IApplicationAddress.String(),
			0, ts.tournAddr.String(), ts.match.IDHash.Hex())
		s.Require().NoError(err)
		s.Equal(WinnerCommitment_ONE, gotMatch.Winner)
		s.Equal(MatchDeletionReason_TIMEOUT, gotMatch.DeletionReason)
		s.Equal(deletedMatch.DeletionBlockNumber, gotMatch.DeletionBlockNumber)
		s.Equal(deletedMatch.DeletionTxHash, gotMatch.DeletionTxHash)
	})
}

//nolint:mnd // Numeric values are intentionally explicit concurrency fixtures.
func (s *BulkOperationsSuite) TestConcurrentStoreAdvanceResult() {
	// Verify that concurrent StoreAdvanceResult calls for different
	// applications succeed independently without corrupting data.
	s.Run("DifferentApplications", func() {
		seed1 := Seed(s.Ctx, s.T(), s.Repo)
		seed2 := Seed(s.Ctx, s.T(), s.Repo)

		var wg sync.WaitGroup
		errs := make([]error, 2)

		seeds := []*SeedResult{seed1, seed2}
		for i, seed := range seeds {
			wg.Add(1)
			go func() {
				defer wg.Done()
				stateProof := DummyStateProof()
				stateProof.TxBufferDataBlock = crypto.Keccak256Hash(
					[]byte(fmt.Sprintf("outputs-%d", i)))
				stateProof.MachineHash = crypto.Keccak256Hash(
					[]byte(fmt.Sprintf("machine-%d", i)))
				result := &AdvanceResult{
					EpochIndex: 0,
					InputIndex: 0,
					Status:     InputCompletionStatus_Accepted,
					Outputs:    [][]byte{[]byte(fmt.Sprintf("output-%d", i))},
					Reports:    [][]byte{[]byte(fmt.Sprintf("report-%d", i))},
					StateProof: *stateProof,
				}
				errs[i] = s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
			}()
		}
		wg.Wait()

		s.Require().NoError(errs[0], "first app store should succeed")
		s.Require().NoError(errs[1], "second app store should succeed")

		// Verify first application
		input1, err := s.Repo.GetInput(
			s.Ctx, seed1.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input1.Status)

		count1, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed1.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(1), count1)

		outputs1, total1, err := s.Repo.ListOutputs(
			s.Ctx, seed1.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(outputs1, 1)
		s.Equal(uint64(1), total1)

		// Verify second application
		input2, err := s.Repo.GetInput(
			s.Ctx, seed2.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input2.Status)

		count2, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed2.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(1), count2)

		outputs2, total2, err := s.Repo.ListOutputs(
			s.Ctx, seed2.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Len(outputs2, 1)
		s.Equal(uint64(1), total2)
	})

	// Verify that concurrent StoreAdvanceResult calls for the same input
	// do not corrupt data. At least one goroutine must succeed and the
	// final state must be consistent.
	s.Run("SameInputAtomicity", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		const numGoroutines = 5
		var wg sync.WaitGroup
		errs := make([]error, numGoroutines)

		for i := range numGoroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				stateProof := DummyStateProof()
				stateProof.TxBufferDataBlock = crypto.Keccak256Hash(
					[]byte(fmt.Sprintf("outputs-%d", i)))
				stateProof.MachineHash = crypto.Keccak256Hash(
					[]byte(fmt.Sprintf("machine-%d", i)))
				result := &AdvanceResult{
					EpochIndex: 0,
					InputIndex: 0,
					Status:     InputCompletionStatus_Accepted,
					Outputs:    [][]byte{[]byte(fmt.Sprintf("output-%d", i))},
					StateProof: *stateProof,
				}
				errs[i] = s.Repo.StoreAdvanceResult(
					s.Ctx, seed.App.ID, result)
			}()
		}
		wg.Wait()

		successCount := 0
		for _, err := range errs {
			if err == nil {
				successCount++
			}
		}
		s.Equal(1, successCount, "exactly one concurrent store may advance the cursor")

		// Verify data integrity: the input must be in Accepted state
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_Accepted, input.Status)

		// ProcessedInputs must reflect exactly one successful processing
		count, err := s.Repo.GetProcessedInputCount(
			s.Ctx, seed.App.IApplicationAddress.String())
		s.Require().NoError(err)
		s.Equal(uint64(1), count)
	})

	// Input ingestion and advance persistence both touch the current epoch,
	// input rows, and application cursor. They must share a lock order so the
	// event reader can index a later input while the advancer completes the
	// preceding one.
	s.Run("ConcurrentInputIngestion", func() {
		for _, status := range []InputCompletionStatus{
			InputCompletionStatus_Accepted,
			InputCompletionStatus_MachineHalted,
		} {
			s.Run(status.String(), func() {
				const attempts = 10
				for range attempts {
					seed := Seed(s.Ctx, s.T(), s.Repo)
					nextEpoch := NewEpochBuilder(seed.App.ID).
						WithIndex(0).
						WithStatus(EpochStatus_Closed).
						WithBlocks(0, 9).
						WithInputBounds(0, 1).
						Build()
					nextInput := NewInputBuilder().
						WithIndex(1).
						WithBlockNumber(6).
						Build()
					result := &AdvanceResult{
						EpochIndex: 0,
						InputIndex: 0,
						Status:     status,
						StateProof: *DummyStateProof(),
					}

					if status.IsTerminal() {
						result.IflagsYDataBlock = [32]byte{}
					}
					start := make(chan struct{})
					var wg sync.WaitGroup
					errs := make([]error, 2)
					wg.Add(2)
					go func() {
						defer wg.Done()
						<-start
						errs[0] = s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
					}()
					go func() {
						defer wg.Done()
						<-start
						errs[1] = s.Repo.CreateEpochsAndInputs(
							s.Ctx,
							seed.App,
							map[*Epoch][]*Input{nextEpoch: {nextInput}},
							11,
						)
					}()
					close(start)
					wg.Wait()

					s.Require().NoError(errs[0], "store advance result")
					s.Require().NoError(errs[1], "index later input")

					stored, err := s.Repo.GetInput(
						s.Ctx, seed.App.IApplicationAddress.String(), nextInput.Index)
					s.Require().NoError(err)
					s.Equal(InputCompletionStatus_None, stored.Status)
				}
			})
		}
	})
}

func (s *BulkOperationsSuite) TestStoreClaimAndProofsRollback() {
	// When the epoch doesn't exist, updateEpochClaim should fail with
	// RowsAffected == 0 and the whole transaction should be rolled back.
	s.Run("RollbackOnEpochUpdateFailure", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// Store advance result first so the epoch has outputs
		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("output")},
			StateProof: *DummyStateProof(),
		}
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		// Build an epoch that doesn't exist in the DB
		commitmentHash := crypto.Keccak256Hash([]byte("commitment"))
		badEpoch := &Epoch{
			ApplicationID:   seed.App.ID,
			Index:           99, // doesn't exist
			Commitment:      &commitmentHash,
			CommitmentProof: []common.Hash{UniqueHash()},
		}

		err = s.Repo.StoreClaimAndProofs(s.Ctx, badEpoch, nil)
		s.Require().Error(err)

		// Verify the real epoch is untouched
		gotEpoch, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, gotEpoch.Status)
		s.Nil(gotEpoch.Commitment)
	})

	// When updateOutputs fails (output doesn't exist), the epoch status
	// change from updateEpochClaim must also be rolled back.
	s.Run("RollbackOnOutputProofUpdateFailure", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// Store advance result to create one output (index 0)
		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("real-output")},
			StateProof: *DummyStateProof(),
		}
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		// Publish the final state proof only after all inputs are stored.
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo,
			seed.App.IApplicationAddress.String(), seed.Epoch,
			EpochStatus_InputsProcessed)

		seed.Epoch.CalculatedOutputsRoot = seed.Epoch.TxBufferDataBlock

		// Prepare a valid epoch claim (this part would succeed)
		commitmentHash := crypto.Keccak256Hash([]byte("commitment"))
		seed.Epoch.Commitment = &commitmentHash
		seed.Epoch.CommitmentProof = []common.Hash{UniqueHash()}

		// Prepare an output with a non-existent index to trigger failure
		badHash := UniqueHash()
		nonExistentOutput := &Output{
			InputEpochApplicationID: seed.App.ID,
			InputIndex:              0,
			Index:                   999, // doesn't exist
			Hash:                    &badHash,
			OutputHashesSiblings:    []common.Hash{UniqueHash()},
		}

		err = s.Repo.StoreClaimAndProofs(
			s.Ctx, seed.Epoch, WriteProofs(nonExistentOutput))
		s.Require().Error(err)

		// Verify the epoch status was rolled back — still InputsProcessed
		gotEpoch, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_InputsProcessed, gotEpoch.Status,
			"epoch status should be rolled back to InputsProcessed")
		s.Nil(gotEpoch.Commitment,
			"commitment should not have been persisted")

		// Verify the real output's hash was NOT changed
		realOutput, err := s.Repo.GetOutput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Nil(realOutput.Hash,
			"existing output hash should remain nil after rollback")
	})
}

func (s *BulkOperationsSuite) TestStoreTournamentEventsRollback() {
	const failedWindowEnd uint64 = 100
	// Helper: create a PRT application with one closed epoch and a tournament.
	setupPRTApp := func() (app *Application, tournament *Tournament) {
		s.T().Helper()
		app = NewApplicationBuilder().
			WithConsensus(Consensus_PRT).
			Create(s.Ctx, s.T(), s.Repo)

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			s.Ctx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().NoError(err)

		tournAddr := UniqueAddress()
		tournament = NewTournamentBuilder(app.ID).
			WithEpochIndex(0).WithAddress(tournAddr).Build()
		err = s.Repo.CreateTournament(
			s.Ctx, app.IApplicationAddress.String(), tournament)
		s.Require().NoError(err)
		return app, tournament
	}

	// Insert valid commitments + a match that references a non-existent
	// commitment, causing an FK violation. The commitments
	// inserted in the same transaction must be rolled back.
	s.Run("RollbackOnMatchInsertFailure", func() {
		app, tournament := setupPRTApp()
		tournAddr := tournament.Address

		// Valid commitment targeting the real tournament
		commitment := NewCommitmentBuilder(app.ID).
			WithEpochIndex(0).WithTournamentAddress(tournAddr).Build()

		// Match referencing a non-existent second commitment → FK violation
		match := NewMatchBuilder(app.ID).
			WithEpochIndex(0).
			WithTournamentAddress(tournAddr).
			WithCommitmentOne(commitment.Commitment).
			WithCommitmentTwo(UniqueHash()).
			Build()

		err := StoreTournamentEvents(
			s.Ctx, s.Repo, app.ID,
			[]*repository.TournamentEventBatch{{Tournament: tournament,
				Commitments: []*Commitment{commitment}, Matches: []*Match{match}}}, failedWindowEnd)
		s.Require().Error(err)

		// Verify the commitment was rolled back
		got, err := s.Repo.GetCommitment(
			s.Ctx, app.IApplicationAddress.String(),
			0, tournAddr.String(), commitment.Commitment.Hex())
		s.Require().NoError(err)
		s.Nil(got, "commitment should have been rolled back")
	})

	// A newly observed deleted match still needs both joined commitments.
	// Its missing second commitment must roll back the valid first join.
	s.Run("RollbackOnDeletedMatchInsertFailure", func() {
		app, tournament := setupPRTApp()
		tournAddr := tournament.Address

		// Valid new commitment
		newCommitment := NewCommitmentBuilder(app.ID).
			WithEpochIndex(0).WithTournamentAddress(tournAddr).Build()

		deletedMatch := NewMatchBuilder(app.ID).
			WithTournamentAddress(tournAddr).
			WithCommitmentOne(newCommitment.Commitment).
			WithCommitmentTwo(UniqueHash()).
			WithWinner(WinnerCommitment_ONE).
			WithDeletion(MatchDeletionReason_TIMEOUT, failedWindowEnd, UniqueHash()).Build()

		err := StoreTournamentEvents(
			s.Ctx, s.Repo, app.ID,
			[]*repository.TournamentEventBatch{{Tournament: tournament,
				Commitments: []*Commitment{newCommitment}, Matches: []*Match{deletedMatch}}}, failedWindowEnd)
		s.Require().Error(err)

		// Verify the new commitment was rolled back
		got, err := s.Repo.GetCommitment(
			s.Ctx, app.IApplicationAddress.String(),
			0, tournAddr.String(), newCommitment.Commitment.Hex())
		s.Require().NoError(err)
		s.Nil(got, "commitment should have been rolled back")
	})

	// Insert a match advanced event for a match that doesn't exist,
	// causing an FK violation. Commitments in the same tx should roll back.
	s.Run("RollbackOnMatchAdvancedInsertFailure", func() {
		app, tournament := setupPRTApp()
		tournAddr := tournament.Address

		// Valid new commitment
		newCommitment := NewCommitmentBuilder(app.ID).
			WithEpochIndex(0).WithTournamentAddress(tournAddr).Build()

		// Match advanced for a non-existent match → FK violation
		bogusMA := NewMatchAdvancedBuilder(app.ID).
			WithEpochIndex(0).
			WithTournamentAddress(tournAddr).
			WithIDHash(UniqueHash()). // match doesn't exist
			Build()

		err := StoreTournamentEvents(
			s.Ctx, s.Repo, app.ID,
			[]*repository.TournamentEventBatch{{Tournament: tournament,
				Commitments: []*Commitment{newCommitment}, MatchAdvances: []*MatchAdvanced{bogusMA}}}, failedWindowEnd)
		s.Require().Error(err)

		// Verify the commitment was rolled back
		got, err := s.Repo.GetCommitment(
			s.Ctx, app.IApplicationAddress.String(),
			0, tournAddr.String(), newCommitment.Commitment.Hex())
		s.Require().NoError(err)
		s.Nil(got, "commitment should have been rolled back")
	})
}

func (s *BulkOperationsSuite) TestContextCancellation() {
	// Verify that StoreAdvanceResult respects a cancelled context
	// and does not persist any data.
	s.Run("StoreAdvanceResultWithCancelledContext", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		cancelledCtx, cancel := context.WithCancel(s.Ctx)
		cancel() // cancel immediately

		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("should-not-persist")},
			Reports:    [][]byte{[]byte("should-not-persist")},
			StateProof: *DummyStateProof(),
		}

		err := s.Repo.StoreAdvanceResult(cancelledCtx, seed.App.ID, result)
		s.Require().Error(err)
		s.Require().ErrorIs(err, context.Canceled)

		// Data should not have been persisted
		input, err := s.Repo.GetInput(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(InputCompletionStatus_None, input.Status,
			"input should remain unprocessed after context cancellation")

		outputs, total, err := s.Repo.ListOutputs(
			s.Ctx, seed.App.IApplicationAddress.String(),
			repository.OutputFilter{}, repository.Pagination{Limit: 10}, false)
		s.Require().NoError(err)
		s.Empty(outputs)
		s.Equal(uint64(0), total)
	})

	// Verify that CreateEpochsAndInputs respects a cancelled context.
	s.Run("CreateEpochsAndInputsWithCancelledContext", func() {
		app := NewApplicationBuilder().Create(s.Ctx, s.T(), s.Repo)

		cancelledCtx, cancel := context.WithCancel(s.Ctx)
		cancel() // cancel immediately

		epoch := NewEpochBuilder(app.ID).
			WithIndex(0).WithStatus(EpochStatus_Closed).WithBlocks(0, 9).Build()
		input := NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()

		err := s.Repo.CreateEpochsAndInputs(
			cancelledCtx, app,
			map[*Epoch][]*Input{epoch: {input}}, 10)
		s.Require().Error(err)

		// The epoch should not have been persisted
		got, err := s.Repo.GetEpoch(
			s.Ctx, app.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Nil(got, "epoch should not exist after context cancellation")
	})

	// Verify that StoreClaimAndProofs respects a cancelled context.
	s.Run("StoreClaimAndProofsWithCancelledContext", func() {
		seed := Seed(s.Ctx, s.T(), s.Repo)

		// Store an advance result so the epoch has outputs
		result := &AdvanceResult{
			EpochIndex: 0,
			InputIndex: 0,
			Status:     InputCompletionStatus_Accepted,
			Outputs:    [][]byte{[]byte("output")},
			StateProof: *DummyStateProof(),
		}
		err := s.Repo.StoreAdvanceResult(s.Ctx, seed.App.ID, result)
		s.Require().NoError(err)

		cancelledCtx, cancel := context.WithCancel(s.Ctx)
		cancel()

		commitmentHash := crypto.Keccak256Hash([]byte("commitment"))
		seed.Epoch.Commitment = &commitmentHash
		seed.Epoch.CommitmentProof = []common.Hash{UniqueHash()}

		err = s.Repo.StoreClaimAndProofs(cancelledCtx, seed.Epoch, nil)
		s.Require().Error(err)

		// Epoch should remain in Closed state
		gotEpoch, err := s.Repo.GetEpoch(
			s.Ctx, seed.App.IApplicationAddress.String(), 0)
		s.Require().NoError(err)
		s.Equal(EpochStatus_Closed, gotEpoch.Status,
			"epoch status should not change after context cancellation")
	})
}
