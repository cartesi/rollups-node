// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (s *MachineInstanceSuite) TestNonstandardRootLengthPreservesFinalEvidence() {
	for _, collect := range []bool{false, true} {
		name := "authority"
		var expectedPadding uint64
		if collect {
			name = "prt"
			expectedPadding = model.InputHashCollectionCapacity - 1
		}
		s.Run(name, func() {
			inner, fork, instance := s.setupAdvance()
			fork.CloseError = nil
			preProof := acceptedStateProof(newHash(0x11), newHash(0x12))
			postProof := acceptedStateProof(newHash(0x21), newHash(0x22))
			// Retain the actual declaration, not a repaired 32-byte length.
			const tohostOffset = 16
			binary.LittleEndian.PutUint64(postProof.HtifTohostProof.DataBlock[tohostOffset:],
				uint64(2)<<56|uint64(1)<<48|uint64(1)<<32|31)
			proofCalls := 0
			fork.StateProofFunc = func(context.Context) (*machine.StateProof, error) {
				proofCalls++
				if proofCalls == 1 {
					return preProof, nil
				}
				return postProof, nil
			}
			if collect {
				finalEntry := machine.Hash(model.FinalStateEntry(postProof.MachineHash, 6))
				fork.AdvanceFinalStateEntryReturn = &finalEntry
				fork.AdvanceLeafsReturn = []machine.Hash{newHash(0x31)}
			}

			var layout *model.PRTLayout
			if collect {
				layout = canonicalTestPRTLayout
			}
			result, err := instance.Advance(context.Background(), []byte("input"), 3, 5, layout)
			s.Require().NoError(err)
			s.Require().NotNil(result)
			s.Equal(model.InputCompletionStatus_Accepted, result.Status)
			wantProof, err := stateProofFromMachine(postProof)
			s.Require().NoError(err)
			s.Equal(*wantProof, result.StateProof)
			s.NotEqual(preProof.MachineHash, postProof.MachineHash)
			s.Equal(fork.AdvanceLeafsReturn, result.PeriodicStateHashes)
			s.Equal(expectedPadding, result.PaddingRepetitions)
			s.Equal(collect, result.IsDaveConsensus)
			s.Equal(expectedOutputs, result.Outputs)
			s.Equal(expectedReports1, result.Reports)
			s.Nil(result.ExceptionData)
			s.Equal(2, proofCalls)
			s.Equal(uint64(6), instance.ProcessedInputs())
			s.Same(fork, instance.runtime)
			s.Equal(int64(1), inner.CloseCalls.Load())
			s.Zero(fork.CloseCalls.Load())
		})
	}
}

func (s *MachineInstanceSuite) TestAcceptedAdvanceNeedsFinalProof() {
	inner, fork, instance := s.setupAdvance()
	fork.CloseError = nil
	proofErr := errors.New("could not read final machine proof")
	proofCalls := 0
	fork.StateProofFunc = func(context.Context) (*machine.StateProof, error) {
		proofCalls++
		if proofCalls == 1 {
			return fork.StateProofReturn, nil
		}
		return nil, proofErr
	}

	result, err := instance.Advance(context.Background(), []byte("input"), 3, 5, nil)
	s.ErrorIs(err, proofErr)
	s.Nil(result)
	s.Equal(uint64(5), instance.ProcessedInputs())
	s.Same(inner, instance.runtime)
	s.Equal(int64(1), fork.CloseCalls.Load())
	s.Zero(inner.CloseCalls.Load())
}

func TestMachineWorkAndDrainSelectHealthyApplications(t *testing.T) {
	repo := &MockMachineRepository{}
	queries := 0
	repo.On("ListApplications", mock.Anything, mock.Anything, mock.Anything, false).
		Run(func(args mock.Arguments) {
			filter := args.Get(1).(repository.ApplicationFilter)
			require.NotNil(t, filter.Status)
			require.Equal(t, model.ApplicationStatus_OK, *filter.Status)
			queries++
		}).Return([]*model.Application{}, uint64(0), nil).Twice()

	apps, err := getMachineApplications(context.Background(), repo)
	require.NoError(t, err)
	require.Empty(t, apps)
	require.Equal(t, 2, queries, "normal execution and foreclosure drain use healthy application filters")
	repo.AssertNotCalled(t, "HasUndrainedEpochsBeforeBlock", mock.Anything, mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}
