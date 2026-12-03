// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

// Package machine exposes the rollups-oriented operations of a Cartesi
// machine and translates emulator stops into a small Go contract.
//
// A request that reaches a deterministic guest completion returns a response
// value with CompletionStatusAccepted, CompletionStatusRejected,
// CompletionStatusException, CompletionStatusHalted,
// CompletionStatusOverflow, or CompletionStatusUnexpectedYield. An accepted
// yield can declare a length other than 32 bytes. Anything that
// prevents completion—including deadlines, local resource limits, backend
// failures, and configured cycle exhaustion—returns an error. Advance then
// returns no response; Inspect may return partial reports with
// CompletionStatusUnknown. In short: terminal
// guest outcomes travel as values; incomplete execution travels as an error.
// Callers decide how a completed outcome affects canonical application state.
//
// Unknown automatic yield reasons do not stop execution. The node reads their
// reason from HTIF and does not receive their payload. Advance and Inspect expose
// counts per reason in IgnoredAutomaticYields. Inspect retains these diagnostics
// on incomplete execution; Advance returns no response on error.
// The node reads output and report payloads up to the TX buffer capacity.
// TruncatedAutomaticYields gives the largest declared length and the count of
// truncated payloads of each kind. A read failure returns an error with its
// backend cause. An invalid header size or a partial payload read is an internal
// error. Callers select application status and replay policy from these errors.
//
// PRT advances return canonical collections, as defined in model/input_hash_collection.go.
// PaddingRepetitions counts entries. Machine is the sole canonicalizer;
// downstream layers preserve this representation without repair.
//
// A configured cycle span of zero means that no operator cap shortens the
// emulator's fixed window. The resolved endpoint mirrors emulator 0.21's
// saturating imcyclemax arithmetic. ErrMcycleOverflow preserves the distinct
// emulator-reported fact that imcyclemax, rather than a node target, stopped the
// machine.
package machine
