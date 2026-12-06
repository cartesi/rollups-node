// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/mock"
)

func (s *ImplementationSuite) TestAdvanceOutputsRootLength() {
	// The standard CMIO TX buffer holds 2^21 bytes. Test the declaration,
	// including lengths that ReceiveCmioRequest would reject before retrieval.
	for _, length := range []uint32{0, 31, HashSize, 33, 1 << 21, 1<<21 + 1, math.MaxUint32} {
		for _, collect := range []bool{false, true} {
			s.Run(fmt.Sprintf("length=%d/collect=%t", length, collect), func() {
				backend := NewMockBackend()
				backend.On("CmioRxBufferSize").Return(uint64(1024))
				backend.SetupRequestYield()
				backend.On("SendCmioResponse", uint16(AdvanceStateRequest), []byte("input"), Hash{}, mock.Anything).
					Return(nil).Once()
				backend.On("ReadMCycle", mock.Anything).Return(uint64(0), nil).Once()
				backend.On("ReadMCycle", mock.Anything).Return(uint64(1), nil).Once()
				periodic := Hash{0x11}
				if collect {
					backend.On("RunAndCollectRootHashes", mock.Anything, mock.Anything, mock.Anything).
						Run(func(args mock.Arguments) {
							collector := args.Get(1).(*HashCollectorState)
							collectTestEntries(collector, 1, true, periodic, Hash{0x22})
						}).Return(YieldedManually, nil).Once()
				} else {
					backend.On("Run", mock.Anything, mock.Anything).Return(YieldedManually, nil).Once()
				}
				backend.SetupManualYield(ManualYieldReasonAccepted, length)
				machine := &machineImpl{backend: backend, logger: s.logger, params: model.ExecutionParameters{
					FastDeadline: time.Second, AdvanceIncCycles: 10,
					AdvanceIncDeadline: time.Second, AdvanceMaxDeadline: time.Second,
				}}

				result, err := machine.Advance(context.Background(), []byte("input"), Hash{}, testAdvanceLayout(collect))
				s.Require().NoError(err)
				s.Require().NotNil(result)
				s.Equal(CompletionStatusAccepted, result.Status)
				s.Nil(result.ExceptionData)
				if collect {
					s.Empty(result.PeriodicStateHashes)
					s.Equal(model.InputHashCollectionCapacity, result.PaddingRepetitions)
					s.Equal(Hash(model.FinalStateEntry(Hash{0x22}, 6)), result.FinalStateEntry)
				} else {
					s.Empty(result.PeriodicStateHashes)
					s.Zero(result.PaddingRepetitions)
				}
				backend.AssertNotCalled(s.T(), "ReceiveCmioRequest", mock.Anything)
				backend.AssertExpectations(s.T())
			})
		}
	}
}

func (s *ImplementationSuite) TestAdvanceOutputsRootReadErrorsStayOperational() {
	readErr := errors.New("machine memory read failed")
	for _, test := range []struct {
		name string
		data []byte
		err  error
	}{
		{name: "read failed", err: readErr},
		{name: "short read", data: make([]byte, 7)},
		{name: "long read", data: make([]byte, 9)},
	} {
		s.Run(test.name, func() {
			backend := NewMockBackend()
			backend.On("IsAtManualYield", mock.Anything).Return(true, nil).Once()
			backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
				Return(test.data, test.err).Once()
			machine := &machineImpl{backend: backend, logger: s.logger}
			result, err := machine.readManualYieldResult(context.Background())
			s.Require().ErrorIs(err, ErrMachineInternal)
			if test.err != nil {
				s.ErrorIs(err, readErr)
			}
			s.Equal(CompletionStatusUnknown, result.status)
			backend.AssertNotCalled(s.T(), "ReceiveCmioRequest", mock.Anything)
			backend.AssertExpectations(s.T())
		})
	}
}

func (s *ImplementationSuite) TestManualYieldChecksDeviceCommandAndReason() {
	const oversized uint64 = 1<<21 + 1
	for _, test := range []struct {
		name   string
		tohost uint64
		want   CompletionStatus
	}{
		{"wrong device", uint64(3)<<56 | uint64(1)<<48 | uint64(1)<<32, CompletionStatusUnexpectedYield},
		{"wrong command", uint64(2)<<56 | uint64(2)<<48 | uint64(1)<<32, CompletionStatusUnexpectedYield},
		{"unknown reason", uint64(2)<<56 | uint64(1)<<48 | uint64(0x7f)<<32, CompletionStatusUnexpectedYield},
		{"rejected", uint64(2)<<56 | uint64(1)<<48 | uint64(2)<<32, CompletionStatusRejected},
	} {
		s.Run(test.name, func() {
			backend := NewMockBackend()
			backend.On("IsAtManualYield", mock.Anything).Return(true, nil).Once()
			backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
				Return(binary.LittleEndian.AppendUint64(nil, test.tohost|oversized), nil).Once()
			machine := &machineImpl{backend: backend, logger: s.logger}
			result, err := machine.readManualYieldResult(context.Background())
			s.Require().NoError(err)
			s.Equal(test.want, result.status)
			s.Nil(result.data)
			backend.AssertNotCalled(s.T(), "ReceiveCmioRequest", mock.Anything)
			backend.AssertNumberOfCalls(s.T(), "ReadMemory", 1)
			backend.AssertExpectations(s.T())
		})
	}
}

func (s *ImplementationSuite) TestManualYieldRequiresIflagsY() {
	backend := NewMockBackend()
	backend.On("IsAtManualYield", mock.Anything).Return(false, nil).Once()
	machine := &machineImpl{backend: backend, logger: s.logger}
	result, err := machine.readManualYieldResult(context.Background())
	s.Require().ErrorIs(err, ErrNotAtManualYield)
	s.Require().ErrorIs(err, ErrMachineInternal)
	s.Equal(CompletionStatusUnknown, result.status)
	backend.AssertNumberOfCalls(s.T(), "ReadMemory", 0)
	backend.AssertExpectations(s.T())
}

func (s *ImplementationSuite) TestInspectAcceptedPayloadDoesNotDeclareOutputsRoot() {
	backend := NewMockBackend()
	backend.On("CmioRxBufferSize").Return(uint64(1024))
	admissionRead := backend.SetupRequestYield()
	backend.On("SendCmioResponse", uint16(InspectStateRequest), []byte("query"), nil, mock.Anything).
		Return(nil).Once().NotBefore(admissionRead)
	backend.On("ReadMCycle", mock.Anything).Return(uint64(0), nil)
	backend.On("Run", mock.Anything, mock.Anything).Return(YieldedManually, nil).Once()
	backend.SetupManualYield(ManualYieldReasonAccepted, 1<<21+1)
	machine := &machineImpl{backend: backend, logger: s.logger, params: model.ExecutionParameters{
		FastDeadline: time.Second, InspectIncCycles: 10,
		InspectIncDeadline: time.Second, InspectMaxDeadline: time.Second,
	}}
	result, err := machine.Inspect(context.Background(), []byte("query"))
	s.Require().NoError(err)
	s.Equal(CompletionStatusAccepted, result.Status)
	s.Nil(result.ExceptionData)
	backend.AssertNotCalled(s.T(), "ReceiveCmioRequest", mock.Anything)
	backend.AssertNumberOfCalls(s.T(), "ReadMemory", 2)
	backend.AssertExpectations(s.T())
}
