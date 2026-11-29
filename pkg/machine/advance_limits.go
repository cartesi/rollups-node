// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

// AdvanceDeadlineError gives the application limit that expired during an advance.
type AdvanceDeadlineError struct {
	Limit time.Duration
}

func (e *AdvanceDeadlineError) Error() string {
	return fmt.Sprintf("advance time limit exceeded (advance_max_deadline=%s)", e.Limit)
}

func (e *AdvanceDeadlineError) Unwrap() error {
	return ErrDeadlineExceeded
}

// AdvanceCycleLimitError gives the application cycle limit reached by an advance.
type AdvanceCycleLimitError struct {
	Limit uint64
	cause error
}

func (e *AdvanceCycleLimitError) Error() string {
	if e.cause == nil {
		return fmt.Sprintf("advance cycle limit exceeded (advance_max_cycles=%d)", e.Limit)
	}
	return e.cause.Error()
}

func (e *AdvanceCycleLimitError) Unwrap() error {
	return e.cause
}

// withAdvanceDeadline applies the configured total advance limit. Zero uses the
// caller's context and an earlier caller deadline keeps its original cause.
func withAdvanceDeadline(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit == 0 {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, limit, &AdvanceDeadlineError{Limit: limit})
}

// boundAdvanceIncrement returns the smaller budget as sent to the emulator,
// which uses milliseconds. It returns the context deadline only when that
// deadline supplies the budget. Round up to avoid an early RPC timeout.
func boundAdvanceIncrement(ctx context.Context, stepTimeout time.Duration) (time.Duration, time.Time) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return stepTimeout, time.Time{}
	}
	remaining := time.Until(deadline)
	if remaining >= stepTimeout.Truncate(time.Millisecond) {
		return stepTimeout, time.Time{}
	}
	return ((max(time.Nanosecond, remaining)-1)/time.Millisecond + 1) * time.Millisecond, deadline
}

// Emulator 0.23 reports a JSON-RPC transport timeout as a runtime error.
// Other runtime errors can have the same code.
func isEmulatorRPCTimeout(err error) bool {
	native, ok := errors.AsType[emulator.Error](err)
	return ok && native.Code == emulator.ErrCodeRuntimeError &&
		strings.HasPrefix(native.Msg, "jsonrpc error: post error contacting ") &&
		strings.HasSuffix(native.Msg, " (jsonrpc error: timeout)")
}
