// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

var testDisputeRPCTimeout = emulator.Error{
	Code: emulator.ErrCodeRuntimeError,
	Msg:  "jsonrpc error: post error contacting 127.0.0.1:1 (jsonrpc error: timeout)",
}

// positionMachine is a dispute machine with an increment of three cycles.
func positionMachine(source *positionSource) *machineImpl {
	return &machineImpl{
		backend: &LibCartesiBackend{inner: source},
		params:  model.ExecutionParameters{AdvanceIncCycles: 3, FastDeadline: time.Second},
		dispute: true,
	}
}

func TestDisputePositionRejectsYieldBeyondCurrentStep(t *testing.T) {
	source := &positionSource{yieldAt: 4}
	_, err := reachDisputeMCycle(t.Context(), positionMachine(source), source, 10)
	require.ErrorContains(t, err, "automatic yield did not advance within dispute step")
	require.Equal(t, []uint64{3}, source.targets)
}

func TestDisputePositionSaturatesTheAbsoluteTarget(t *testing.T) {
	source := &positionSource{cycle: math.MaxUint64 - 4}
	_, err := reachDisputeMCycle(t.Context(), positionMachine(source), source, 10)
	require.NoError(t, err)
	require.Equal(t, []uint64{math.MaxUint64 - 1, math.MaxUint64}, source.targets)
}

func TestDisputePositionFailsOnSoftYieldAndConsoleBreaks(t *testing.T) {
	for _, reason := range []emulator.BreakReason{
		emulator.BreakReasonYieldedSoftly, emulator.BreakReasonConsoleOutput, emulator.BreakReasonConsoleInput,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			source := &positionSource{breakReason: reason}
			_, err := reachDisputeMCycle(t.Context(), positionMachine(source), source, 10)
			require.ErrorContains(t, err, "unexpected break reason")
			require.Equal(t, []uint64{3}, source.targets)
		})
	}
}

func TestDisputeRPCClassifiesOnlyTheSDKTransportTimeout(t *testing.T) {
	source := &positionSource{}
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{"transport timeout", testDisputeRPCTimeout, ErrDeadlineExceeded},
		{"other runtime error", emulator.Error{Code: emulator.ErrCodeRuntimeError, Msg: "machine died"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := runDisputeRPC(t.Context(), source, time.Second, func() (struct{}, error) { return struct{}{}, test.err })
			require.ErrorIs(t, err, test.err)
			require.Equal(t, test.want != nil, errors.Is(err, ErrDeadlineExceeded))
		})
	}
}

func TestDisputeRPCRejectsResultAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := &positionSource{}
	got, err := runDisputeRPC(ctx, source, time.Second, func() (uint64, error) {
		cancel()
		return 7, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, got)
	_, err = runDisputeRPC(ctx, source, time.Second, func() (struct{}, error) {
		t.Fatal("request started after cancellation")
		return struct{}{}, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []int64{1000}, source.timeouts)
}

// positionSource is an emulator server for positioning: Run reaches its
// target, yields at yieldAt, or returns breakReason.
type positionSource struct {
	RemoteMachineInterface
	cycle, yieldAt uint64
	breakReason    emulator.BreakReason
	targets        []uint64
	timeouts       []int64
}

func (s *positionSource) SetTimeout(milliseconds int64) error {
	s.timeouts = append(s.timeouts, milliseconds)
	return nil
}

func (s *positionSource) ReadReg(emulator.RegID) (uint64, error) {
	return s.cycle, nil
}

func (s *positionSource) SendCmioResponse(uint16, []byte, *emulator.Hash) error {
	return nil
}

func (s *positionSource) Run(target uint64) (emulator.BreakReason, error) {
	s.targets = append(s.targets, target)
	if s.yieldAt != 0 {
		s.cycle = s.yieldAt
		return emulator.BreakReasonYieldedAutomatically, nil
	}
	if s.breakReason != 0 {
		return s.breakReason, nil
	}
	s.cycle = target
	return emulator.BreakReasonReachedTargetMcycle, nil
}
