// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestAdvanceTimeLimits(t *testing.T) {
	const (
		increment = uint64(20)
		step      = time.Second
		local     = 5 * time.Second
		short     = 250 * time.Millisecond
	)
	rpcFailure := errors.New("test RPC error")
	nativeTimeout := emulator.Error{
		Code: emulator.ErrCodeRuntimeError,
		Msg:  "jsonrpc error: post error contacting 127.0.0.1:9999 (jsonrpc error: timeout)",
	}
	changedTimeout := emulator.Error{
		Code: emulator.ErrCodeRuntimeError,
		Msg:  "jsonrpc error: post error contacting 127.0.0.1:9999 (request timed out)",
	}
	nativeFailure := emulator.Error{
		Code: emulator.ErrCodeRuntimeError,
		Msg:  "jsonrpc error: post error contacting 127.0.0.1:9999 (connection reset)",
	}
	for _, tt := range []struct {
		name          string
		local         time.Duration
		parent        time.Duration
		rpcBudget     time.Duration
		rpcError      error
		beforeGoTimer bool
		wantLocal     bool
		wantParent    bool
		wantIncrement bool
	}{
		{name: "local deadline", local: short, rpcBudget: short, rpcError: nativeTimeout, wantLocal: true},
		{name: "local deadline with changed SDK message", local: short, rpcBudget: short, rpcError: changedTimeout, wantLocal: true},
		{name: "increment deadline", local: local, rpcBudget: step},
		{name: "earlier parent deadline", local: local, parent: short, rpcBudget: short, rpcError: nativeTimeout, wantParent: true},
		{name: "parent deadline without a local cap", parent: short, rpcBudget: short,
			rpcError: nativeTimeout, wantParent: true},
		{name: "native timeout before Go timer", local: short, rpcBudget: short,
			rpcError: nativeTimeout, beforeGoTimer: true, wantLocal: true},
		{name: "native timeout from the smaller increment limit", local: local, rpcBudget: step,
			rpcError: nativeTimeout, beforeGoTimer: true, wantIncrement: true},
		{name: "unrelated runtime error before Go timer", local: short, rpcBudget: short,
			rpcError: nativeFailure, beforeGoTimer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tt.parent > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.parent)
					defer cancel()
				}
				backend := NewMockBackend()
				backend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
				backend.On("ReadMCycle", step).Return(uint64(0), nil).Once()
				backend.SetupRequestYield()
				backend.On("SendCmioResponse", uint16(AdvanceStateRequest), []byte("input"), Hash{}, step).
					Return(nil).Once()
				rpcErr := tt.rpcError
				if rpcErr == nil {
					rpcErr = rpcFailure
				}
				returnAfter := tt.rpcBudget + time.Millisecond
				if tt.beforeGoTimer {
					returnAfter = tt.rpcBudget - time.Millisecond
				}
				backend.On("Run", increment, tt.rpcBudget).
					Run(func(mock.Arguments) { time.Sleep(returnAfter) }).
					Return(Failed, rpcErr).Once()
				runtime := &machineImpl{
					backend: backend,
					logger:  slog.New(slog.DiscardHandler),
					params: model.ExecutionParameters{
						FastDeadline:       step,
						AdvanceIncCycles:   increment,
						AdvanceIncDeadline: step,
						AdvanceMaxDeadline: tt.local,
					},
				}
				result, err := runtime.Advance(ctx, []byte("input"), Hash{}, false)
				require.Nil(t, result)
				require.ErrorIs(t, err, rpcErr)
				var localLimit *AdvanceDeadlineError
				if tt.wantLocal {
					require.ErrorAs(t, err, &localLimit)
					require.Equal(t, tt.local, localLimit.Limit)
				} else {
					require.NotErrorAs(t, err, &localLimit)
				}
				if tt.wantLocal || tt.wantParent {
					require.ErrorIs(t, err, ErrDeadlineExceeded)
				} else {
					require.NotErrorIs(t, err, ErrDeadlineExceeded)
				}
				if tt.wantIncrement {
					require.ErrorContains(t, err, "run call exceeded the increment deadline (advance_inc_deadline=1s)")
				} else {
					require.NotContains(t, err.Error(), "advance_inc_deadline")
				}
				backend.AssertExpectations(t)
			})
		})
	}
}

func TestAdvanceKeepsTheSeparateReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			fast      = 5 * time.Second
			total     = 20 * time.Second
			increment = uint64(20)
		)
		nativeTimeout := emulator.Error{
			Code: emulator.ErrCodeRuntimeError,
			Msg:  "jsonrpc error: post error contacting 127.0.0.1:9999 (jsonrpc error: timeout)",
		}
		backend := NewMockBackend()
		backend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
		backend.On("ReadMCycle", fast).Return(uint64(0), nil).Once()
		backend.SetupRequestYield()
		backend.On("SendCmioResponse", uint16(AdvanceStateRequest), []byte("input"), Hash{}, fast).Return(nil).Once()
		backend.On("Run", increment, total).Return(ReachedTargetMcycle, nil).Once()
		backend.On("ReadMCycle", fast).Run(func(mock.Arguments) { time.Sleep(fast) }).Return(uint64(0), nativeTimeout).Once()
		runtime := &machineImpl{backend: backend, logger: slog.New(slog.DiscardHandler), params: model.ExecutionParameters{
			FastDeadline: fast, AdvanceIncCycles: increment, AdvanceIncDeadline: time.Minute, AdvanceMaxDeadline: total,
		}}
		start := time.Now()
		result, err := runtime.Advance(t.Context(), []byte("input"), Hash{}, false)
		require.Nil(t, result)
		require.ErrorIs(t, err, nativeTimeout)
		require.ErrorIs(t, err, ErrMachineInternal)
		require.NotErrorIs(t, err, ErrDeadlineExceeded)
		require.Equal(t, fast, time.Since(start), "return after the read deadline rather than the total deadline")
		backend.AssertExpectations(t)
	})
}

func TestAdvanceDiscardsResultReadAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			increment = uint64(20)
			fast      = time.Second
			total     = 250 * time.Millisecond
		)
		backend := NewMockBackend()
		backend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
		backend.On("ReadMCycle", fast).Return(uint64(0), nil).Once()
		backend.SetupRequestYield()
		backend.On("SendCmioResponse", uint16(AdvanceStateRequest), []byte("input"), Hash{}, fast).Return(nil).Once()
		backend.On("Run", increment, total).Run(func(mock.Arguments) { time.Sleep(240 * time.Millisecond) }).
			Return(YieldedManually, nil).Once()
		backend.On("ReadMCycle", fast).Return(increment, nil).Once()
		header := backend.SetupManualYield(ManualYieldReasonException, 1)
		backend.On("ReadMemory", TxBufferAddress, uint64(1), fast).Run(func(mock.Arguments) { time.Sleep(20 * time.Millisecond) }).
			Return([]byte("x"), nil).Once().NotBefore(header)
		runtime := &machineImpl{backend: backend, logger: slog.New(slog.DiscardHandler), params: model.ExecutionParameters{
			FastDeadline: fast, AdvanceIncCycles: increment, AdvanceIncDeadline: time.Second, AdvanceMaxDeadline: total,
		}}

		result, err := runtime.Advance(t.Context(), []byte("input"), Hash{}, false)
		require.Nil(t, result)
		var deadline *AdvanceDeadlineError
		require.ErrorAs(t, err, &deadline)
		require.Equal(t, total, deadline.Limit)
		backend.AssertExpectations(t)
	})
}

func TestInspectKeepsItsIncrementDeadlineWithShortCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			increment = uint64(20)
			step      = time.Second
			caller    = 250 * time.Millisecond
		)
		ctx, cancel := context.WithTimeout(t.Context(), caller)
		defer cancel()
		backend := NewMockBackend()
		backend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
		backend.On("ReadMCycle", step).Return(uint64(0), nil).Once()
		backend.SetupRequestYield()
		backend.On("SendCmioResponse", uint16(InspectStateRequest), []byte("query"), nil, step).Return(nil).Once()
		backend.On("Run", increment, step).Run(func(mock.Arguments) { time.Sleep(caller + time.Millisecond) }).
			Return(YieldedManually, nil).Once()
		runtime := &machineImpl{backend: backend, logger: slog.New(slog.DiscardHandler), params: model.ExecutionParameters{
			FastDeadline: step, InspectIncCycles: increment, InspectIncDeadline: step, InspectMaxDeadline: 2 * step,
		}}

		_, err := runtime.Inspect(ctx, []byte("query"))
		require.ErrorIs(t, err, ErrDeadlineExceeded)
		var deadline *AdvanceDeadlineError
		require.NotErrorAs(t, err, &deadline)
		backend.AssertExpectations(t)
	})
}

func TestAdvanceWithoutDeadlineCompletesPastFormerDefault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			increment = uint64(20)
			step      = 2 * time.Minute
		)
		backend := NewMockBackend()
		backend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
		backend.On("ReadMCycle", step).Return(uint64(0), nil).Once()
		backend.SetupRequestYield()
		backend.On("SendCmioResponse", uint16(AdvanceStateRequest), []byte("input"), Hash{}, step).Return(nil).Once()
		backend.On("Run", increment, step).Run(func(mock.Arguments) { time.Sleep(step) }).Return(ReachedTargetMcycle, nil).Once()
		backend.On("ReadMCycle", step).Return(increment, nil).Once()
		backend.On("Run", increment*2, step).Run(func(mock.Arguments) { time.Sleep(step) }).Return(Halted, nil).Once()
		backend.On("ReadMCycle", step).Return(increment*2, nil).Once()
		runtime := &machineImpl{
			backend: backend,
			logger:  slog.New(slog.DiscardHandler),
			params: model.ExecutionParameters{
				FastDeadline:       step,
				AdvanceIncCycles:   increment,
				AdvanceIncDeadline: step,
			},
		}
		result, err := runtime.Advance(t.Context(), []byte("input"), Hash{}, false)
		require.NoError(t, err)
		require.Equal(t, CompletionStatusHalted, result.Status)
		backend.AssertExpectations(t)
	})
}

func TestAdvanceCycleLimitErrorCarriesEffectiveCap(t *testing.T) {
	const localCap = uint64(17)
	bounds := executionBounds{start: 10, limit: 10 + localCap, span: localCap, configured: true}
	tests := []struct {
		name    string
		request requestType
		current uint64
		origin  error
		typed   bool
	}{
		{name: "shorter local target", request: AdvanceStateRequest, current: bounds.limit, origin: ErrReachedLimitMcycle, typed: true},
		{name: "earlier machine overflow", request: AdvanceStateRequest, current: bounds.limit - 1, origin: ErrMcycleOverflow},
		{name: "matching protocol overflow", request: AdvanceStateRequest, current: bounds.limit, origin: ErrMcycleOverflow},
		{name: "inspect target", request: InspectStateRequest, current: bounds.limit, origin: ErrReachedLimitMcycle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := executionLimitError(tt.request, bounds, tt.current, tt.origin)
			require.ErrorIs(t, err, tt.origin)
			var local *AdvanceCycleLimitError
			if tt.typed {
				require.ErrorAs(t, err, &local)
				require.Equal(t, localCap, local.Limit)
			} else {
				require.NotErrorAs(t, err, &local)
			}
		})
	}
}

func TestAdvanceCycleLimitErrorWithoutCause(t *testing.T) {
	err := &AdvanceCycleLimitError{Limit: 1}
	require.EqualError(t, err, "advance cycle limit exceeded (advance_max_cycles=1)")
}
