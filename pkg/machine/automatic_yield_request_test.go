// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"testing"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func automaticTohostTestValue(reason uint16, data uint32) uint64 {
	return emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldAutomatic)<<emulator.HtifCommandShift | uint64(reason)<<emulator.HtifReasonShift | uint64(data)
}

func TestAutomaticYieldRequestSkipsUnknownPayload(t *testing.T) {
	for _, reason := range []uint16{0, 8, 127, math.MaxUint16} {
		for _, length := range []uint32{0, 7, 1 << 21, 1<<21 + 1, math.MaxUint32} {
			t.Run(fmt.Sprintf("reason=%d/length=%d", reason, length), func(t *testing.T) {
				backend := NewMockBackend()
				backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
					Return(binary.LittleEndian.AppendUint64(nil, automaticTohostTestValue(reason, length)), nil).Once()
				machine := &machineImpl{backend: backend}
				gotReason, data, declaredLength, err := machine.readAutomaticYieldRequest(t.Context())
				require.NoError(t, err)
				require.Equal(t, reason, gotReason)
				require.Nil(t, data)
				require.Zero(t, declaredLength)
				backend.AssertNumberOfCalls(t, "ReadMemory", 1)
				backend.AssertNotCalled(t, "ReceiveCmioRequest", mock.Anything)
				backend.AssertExpectations(t)
			})
		}
	}
}

func TestAutomaticYieldRequestReceivesKnownData(t *testing.T) {
	for _, reason := range []automaticYieldReason{AutomaticYieldReasonProgress, AutomaticYieldReasonOutput, AutomaticYieldReasonReport} {
		for _, value := range []uint32{0, 7, 1 << 21, 1<<21 + 1, math.MaxUint32} {
			t.Run(fmt.Sprintf("reason=%d/value=%d", reason, value), func(t *testing.T) {
				backend := NewMockBackend()
				backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
					Return(binary.LittleEndian.AppendUint64(nil, automaticTohostTestValue(uint16(reason), value)), nil).Once()
				operations := 1
				var want []byte
				var declaredLength uint64
				if reason == AutomaticYieldReasonProgress {
					want = binary.LittleEndian.AppendUint32(nil, value)
				} else {
					declaredLength = uint64(value)
					const capacity = 2_097_152
					length := min(declaredLength, capacity)
					want = bytes.Repeat([]byte{0x7b}, int(length))
					if length != 0 {
						operations++
						backend.On("ReadMemory", TxBufferAddress, length, mock.Anything).Return(want, nil).Once()
					}
				}
				machine := &machineImpl{backend: backend}
				gotReason, data, gotLength, err := machine.readAutomaticYieldRequest(t.Context())
				require.NoError(t, err)
				require.Equal(t, uint16(reason), gotReason)
				require.Equal(t, declaredLength, gotLength)
				require.Equal(t, want, data)
				backend.AssertNumberOfCalls(t, "ReadMemory", operations)
				backend.AssertNotCalled(t, "ReceiveCmioRequest", mock.Anything)
				backend.AssertExpectations(t)
			})
		}
	}
}

func TestAutomaticYieldRequestReceivesProgressLiteral(t *testing.T) {
	backend := NewMockBackend()
	backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
		Return(binary.LittleEndian.AppendUint64(nil,
			automaticTohostTestValue(uint16(AutomaticYieldReasonProgress), 0x01020304)), nil).Once()
	machine := &machineImpl{backend: backend}
	reason, data, declaredLength, err := machine.readAutomaticYieldRequest(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint16(AutomaticYieldReasonProgress), reason)
	require.Equal(t, []byte{4, 3, 2, 1}, data)
	require.Zero(t, declaredLength)
	backend.AssertNumberOfCalls(t, "ReadMemory", 1)
	backend.AssertNotCalled(t, "ReceiveCmioRequest", mock.Anything)
	backend.AssertExpectations(t)
}

func TestAutomaticYieldRequestPreservesReadErrors(t *testing.T) {
	readErr := errors.New("memory read failed")
	internalReadErr := errors.Join(readErr, ErrMachineInternal)
	outputHeader := binary.LittleEndian.AppendUint64(nil,
		automaticTohostTestValue(uint16(AutomaticYieldReasonOutput), 7))
	for _, test := range []struct {
		name         string
		header       []byte
		headerErr    error
		payload      []byte
		payloadErr   error
		wantInternal bool
	}{
		{name: "header failure", headerErr: readErr},
		{name: "header internal failure", headerErr: internalReadErr, wantInternal: true},
		{name: "short header", header: make([]byte, 7), wantInternal: true},
		{name: "long header", header: make([]byte, 9), wantInternal: true},
		{name: "payload failure", header: outputHeader, payloadErr: readErr},
		{name: "payload internal failure", header: outputHeader, payloadErr: internalReadErr, wantInternal: true},
		{name: "short payload", header: outputHeader, payload: make([]byte, 6), wantInternal: true},
		{name: "long payload", header: outputHeader, payload: make([]byte, 8), wantInternal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := NewMockBackend()
			backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).Return(test.header, test.headerErr).Once()
			if test.payloadErr != nil || test.payload != nil {
				backend.On("ReadMemory", TxBufferAddress, uint64(7), mock.Anything).Return(test.payload, test.payloadErr).Once()
			}
			machine := &machineImpl{backend: backend}
			_, data, _, err := machine.readAutomaticYieldRequest(t.Context())
			require.Error(t, err)
			require.Nil(t, data)
			if test.headerErr != nil || test.payloadErr != nil {
				require.ErrorIs(t, err, readErr)
			}
			if test.wantInternal {
				require.ErrorIs(t, err, ErrMachineInternal)
			} else {
				require.NotErrorIs(t, err, ErrMachineInternal)
			}
			backend.AssertNotCalled(t, "ReceiveCmioRequest", mock.Anything)
			backend.AssertExpectations(t)
		})
	}
}

func TestAutomaticYieldReadFailurePreservesRequestErrorClass(t *testing.T) {
	readErr := errors.New("memory read failed")
	for _, request := range []requestType{AdvanceStateRequest, InspectStateRequest} {
		for _, test := range []struct {
			name         string
			header       []byte
			headerErr    error
			payloadErr   error
			wantInternal bool
		}{
			{name: "header I/O", headerErr: readErr},
			{name: "payload I/O", header: binary.LittleEndian.AppendUint64(nil,
				automaticTohostTestValue(uint16(AutomaticYieldReasonOutput), 7)), payloadErr: readErr},
			{name: "short header", header: make([]byte, 7), wantInternal: true},
		} {
			t.Run(request.String()+"/"+test.name, func(t *testing.T) {
				backend := NewMockBackend()
				backend.On("CmioRxBufferSize").Return(uint64(1024))
				backend.On("ReadMCycle", mock.Anything).Return(uint64(0), nil).Once()
				backend.SetupRequestYield()
				backend.On("SendCmioResponse", uint16(request), []byte("request"), mock.Anything, mock.Anything).
					Return(nil).Once()
				backend.On("Run", mock.Anything, mock.Anything).Return(YieldedAutomatically, nil).Once()
				backend.On("ReadMCycle", mock.Anything).Return(uint64(1), nil).Once()
				backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
					Return(test.header, test.headerErr).Once()
				if test.payloadErr != nil {
					backend.On("ReadMemory", TxBufferAddress, uint64(7), mock.Anything).Return(nil, test.payloadErr).Once()
				}
				machine := &machineImpl{backend: backend, params: DefaultConfig("").ExecutionParameters,
					logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
				var err error
				if request == AdvanceStateRequest {
					var got *AdvanceResponse
					got, err = machine.Advance(t.Context(), []byte("request"), Hash{}, false)
					require.Nil(t, got)
				} else {
					var got *InspectResponse
					got, err = machine.Inspect(t.Context(), []byte("request"))
					require.NotNil(t, got)
					require.Equal(t, CompletionStatusUnknown, got.Status)
				}
				require.Error(t, err)
				if test.headerErr != nil || test.payloadErr != nil {
					require.ErrorIs(t, err, readErr)
				}
				if test.wantInternal {
					require.ErrorIs(t, err, ErrMachineInternal)
				} else {
					require.NotErrorIs(t, err, ErrMachineInternal)
				}
				require.NotErrorIs(t, err, ErrDeadlineExceeded)
				require.False(t, IsExecutionLimitError(err))
				backend.AssertExpectations(t)
			})
		}
	}
}

func TestAutomaticYieldsTruncateAndContinue(t *testing.T) {
	const capacity = 2_097_152
	output := bytes.Repeat([]byte{0xa5}, capacity)
	report := bytes.Repeat([]byte{0x24}, capacity)
	secondOutput := bytes.Repeat([]byte{0x36}, capacity)
	exactOutput := bytes.Repeat([]byte{0x71}, capacity)
	output[capacity-1], report[capacity-1] = 0x5a, 0x42
	yields := []struct {
		reason         automaticYieldReason
		data           []byte
		declaredLength uint32
	}{
		{AutomaticYieldReasonOutput, []byte("before"), 6},
		{AutomaticYieldReasonOutput, output, capacity + 1},
		{AutomaticYieldReasonReport, report, capacity + 19},
		{AutomaticYieldReasonOutput, secondOutput, capacity + 3},
		{AutomaticYieldReasonOutput, exactOutput, capacity},
		{AutomaticYieldReasonOutput, []byte("after"), 5},
		{AutomaticYieldReasonReport, []byte("last report"), 11},
	}
	wantTruncation := AutomaticYieldTruncation{MaxDeclaredLength: capacity + 19, OutputCount: 2, ReportCount: 1}
	for _, request := range []requestType{AdvanceStateRequest, InspectStateRequest} {
		t.Run(request.String(), func(t *testing.T) {
			backend := NewMockBackend()
			backend.On("CmioRxBufferSize").Return(uint64(1024))
			backend.On("ReadMCycle", mock.Anything).Return(uint64(0), nil).Once()
			backend.SetupRequestYield()
			backend.On("SendCmioResponse", uint16(request), []byte("request"), mock.Anything, mock.Anything).
				Return(nil).Once()
			for i, event := range yields {
				backend.On("Run", mock.Anything, mock.Anything).Return(YieldedAutomatically, nil).Once()
				backend.On("ReadMCycle", mock.Anything).Return(uint64(i+1), nil).Once()
				header := automaticTohostTestValue(uint16(event.reason), event.declaredLength)
				backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).
					Return(binary.LittleEndian.AppendUint64(nil, header), nil).Once()
				backend.On("ReadMemory", TxBufferAddress, uint64(len(event.data)), mock.Anything).Return(event.data, nil).Once()
			}
			backend.On("Run", mock.Anything, mock.Anything).Return(YieldedManually, nil).Once()
			backend.On("ReadMCycle", mock.Anything).Return(uint64(len(yields)+1), nil).Once()
			backend.SetupManualYield(ManualYieldReasonAccepted, HashSize)
			machine := &machineImpl{backend: backend, params: DefaultConfig("").ExecutionParameters,
				logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
			wantReports := []Report{report, []byte("last report")}
			if request == AdvanceStateRequest {
				got, err := machine.Advance(t.Context(), []byte("request"), Hash{}, false)
				require.NoError(t, err)
				require.Equal(t, CompletionStatusAccepted, got.Status)
				require.Equal(t, []Output{[]byte("before"), output, secondOutput, exactOutput, []byte("after")}, got.Outputs)
				require.Equal(t, wantReports, got.Reports)
				require.Equal(t, wantTruncation, got.TruncatedAutomaticYields)
			} else {
				got, err := machine.Inspect(t.Context(), []byte("request"))
				require.NoError(t, err)
				require.Equal(t, CompletionStatusAccepted, got.Status)
				require.Equal(t, wantReports, got.Reports)
				require.Equal(t, wantTruncation, got.TruncatedAutomaticYields)
			}
			backend.AssertExpectations(t)
		})
	}
}

func TestReadTohostClassifiesReadFailureAsInternal(t *testing.T) {
	readErr := errors.New("memory read failed")
	backend := NewMockBackend()
	backend.On("ReadMemory", htifTohostAddress, uint64(8), mock.Anything).Return(nil, readErr).Once()
	machine := &machineImpl{backend: backend}
	_, err := machine.readTohost()
	require.ErrorIs(t, err, readErr)
	require.ErrorIs(t, err, ErrMachineInternal)
	backend.AssertExpectations(t)
}
