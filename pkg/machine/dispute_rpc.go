// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

// A dispute request has one of three time limits. The limit depends on what
// the request does, and for a root read on what the machine did since its last
// root read, not on the name of the request:
//   - A control request runs no guest code: a register read or an input
//     delivery. It uses fast_deadline.
//   - A request that runs guest code or the microarchitecture (Run, RunUarch,
//     a root collection, a logged step, the replay of an accepted input) has
//     no wall-clock limit.
//   - A root read hashes every page that changed after the last root read. It
//     has no limit when guest work or an input delivery came after the last
//     root read, and it uses load_deadline at a clean boundary: after a load
//     or after another root read.
//
// A request with no limit ends only when the context of the job ends: the
// cancellation kills the private child process (PrivateReplay.start).
//
// noTimeLimit marks a request with no limit. The emulator client receives -1
// for it, because a very large timeout overflows its clock and expires at once.
const noTimeLimit = time.Duration(math.MaxInt64)

// emulatorTimeout converts a limit to the milliseconds of the emulator client,
// rounded up, with -1 for no limit.
func emulatorTimeout(limit time.Duration) int64 {
	if limit == noTimeLimit {
		return -1
	}
	return int64(1 + (limit-1)/time.Millisecond)
}

type disputeRPCClient interface {
	SetTimeout(milliseconds int64) error
}

// runDisputeRPC bounds one request by its limit. A deadline of the context does
// not shorten the limit. For a private dispute machine, the end of the context
// kills the child process (PrivateReplay.start), and this ends the request.
// An abandoned request can still change the server's state. Its caller must
// close the private machine on error.
func runDisputeRPC[T any](
	ctx context.Context, source disputeRPCClient, limit time.Duration, call func() (T, error),
) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := source.SetTimeout(emulatorTimeout(limit)); err != nil {
		return zero, err
	}
	value, err := call()
	// The native client reports the socket timeout as error -6. The
	// caller's timer can expire as the SDK returns that error.
	if isEmulatorRPCTimeout(err) {
		return zero, errors.Join(ErrDeadlineExceeded, err)
	}
	if canceled := ctx.Err(); canceled != nil {
		return zero, errors.Join(canceled, err)
	}
	return value, err
}

// disputeControl runs a request that does no guest work.
func disputeControl[T any](ctx context.Context, m *machineImpl, source disputeRPCClient, call func() (T, error)) (T, error) {
	return runDisputeRPC(ctx, source, m.params.FastDeadline, call)
}

// disputeWork runs guest code or the microarchitecture. The pages that it
// changes make the next root read pay their hash.
func disputeWork[T any](ctx context.Context, m *machineImpl, source disputeRPCClient, call func() (T, error)) (T, error) {
	m.hashDebt = true
	return runDisputeRPC(ctx, source, noTimeLimit, call)
}

// disputeRoot reads a root, or runs a request whose result is the root, with
// the limit of a root read.
func disputeRoot[T any](ctx context.Context, m *machineImpl, source disputeRPCClient, call func() (T, error)) (T, error) {
	value, err := runDisputeRPC(ctx, source, m.rootReadLimit(), call)
	if err == nil {
		m.hashDebt = false
	}
	return value, err
}

type disputeRegisterReader interface {
	disputeRPCClient
	ReadReg(emulator.RegID) (uint64, error)
}

func readDisputeRegister(
	ctx context.Context, m *machineImpl, source disputeRegisterReader, register emulator.RegID,
) (uint64, error) {
	return disputeControl(ctx, m, source, func() (uint64, error) { return source.ReadReg(register) })
}
