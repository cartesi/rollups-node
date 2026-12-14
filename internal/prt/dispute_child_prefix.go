// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type childReplayPath uint8

const (
	reuseChildOpening childReplayPath = iota + 1
	refuseChildOpening
	replayChildContinuously
	resumeChildPrefix
	proveCompleteChildPrefix
	startChildPrefix
)

func (w childCollectionWork) facts() repository.ChildFacts {
	return repository.ChildFacts{InitialHash: w.child.InitialHash, FinalStateHash: w.final}
}

// Select the path from the snapshot read by this job. A snapshot can also
// identify a corrupt attempt. The caller handles that error before positioning.
func selectChildReplay(
	snapshot repository.ChildAttemptSnapshot, facts repository.ChildFacts, layout childChunkLayout,
) childReplayPath {
	switch {
	case snapshot.Opening != nil:
		opening := snapshot.Opening
		if opening.InitialHash != facts.InitialHash || opening.FinalStateHash != facts.FinalStateHash {
			return refuseChildOpening
		}
		return reuseChildOpening
	case snapshot.Attempt == nil:
		return startChildPrefix
	case snapshot.Attempt.FailedCheck != repository.ChildCheckNone:
		return replayChildContinuously
	case len(snapshot.Attempt.Chunks) == int(layout.count):
		return proveCompleteChildPrefix
	default:
		return resumeChildPrefix
	}
}

type childSplicePositionError struct {
	target, reached uint64
	reason          string
}

func (e *childSplicePositionError) Error() string {
	return fmt.Sprintf("child splice requires native cycle %d, reached %d (%s)", e.target, e.reached, e.reason)
}

func (r *disputeReplay) openChildPrefix(
	ctx context.Context, work childCollectionWork, prefix []repository.ChildPeriodChunk, layout childChunkLayout,
	recordSession func(repository.ChildRuntimeEvidence) error,
) (_ machine.Machine, before common.Hash, tail emulator.RevertUarchTail, evidence repository.ChildRuntimeEvidence, err error) {
	if len(prefix) == 0 {
		runtime, before, tail, err := r.openChildSpanPosition(ctx, work.path.app, work.path.epoch, work.position)
		if err != nil {
			return nil, before, tail, evidence, err
		}
		evidence = childRuntimeEvidence(runtime)
		if err := checkChildInitial(ctx, runtime, before, work, evidence); err != nil {
			return nil, before, tail, evidence, errors.Join(err, runtime.Close())
		}
		return runtime, before, tail, evidence, nil
	}

	app, epoch, point := work.path.app, work.path.epoch, work.position
	index, input, err := r.inputAtChildPosition(ctx, app, epoch, point)
	if err != nil {
		return nil, before, nil, evidence, err
	}
	runtime, before, err := r.openDisputeBoundary(ctx, app, epoch, index)
	if err != nil {
		return nil, before, nil, evidence, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, runtime.Close())
		}
	}()
	evidence = childRuntimeEvidence(runtime)
	if err := recordSession(evidence); err != nil {
		return nil, before, nil, evidence, err
	}
	if input == nil {
		return nil, before, nil, evidence, &childSplicePositionError{reason: "epoch padding"}
	}
	if err := checkChildReplayInput(app, epoch, input, before); err != nil {
		return nil, before, nil, evidence, err
	}
	if input.Status == model.InputCompletionStatus_NotExecuted {
		return nil, before, nil, evidence, &childSplicePositionError{reason: "unexecuted input"}
	}
	tail, err = machine.ReadDisputeRevertTail(ctx, runtime, machine.Hash(before))
	if err != nil {
		return nil, before, nil, evidence, err
	}
	start, err := machine.PositionDisputeInput(ctx, runtime, machine.Hash(before), input.RawData, point.mcycle)
	if err != nil {
		return nil, before, nil, evidence, err
	}
	target, err := childSpliceTarget(start.Origin, point.mcycle, uint64(len(prefix))*layout.width, start.Cycle)
	if err != nil {
		return nil, before, nil, evidence, err
	}
	if start.Cycle != start.Origin+point.mcycle || start.Rejected {
		return nil, before, nil, evidence, &childSplicePositionError{target, start.Cycle, start.Reason.String()}
	}
	if err := checkChildInitial(ctx, runtime, before, work, evidence); err != nil {
		return nil, before, nil, evidence, err
	}
	reached, reason, err := machine.ReachDisputeMCycle(ctx, runtime, target)
	if err != nil {
		return nil, before, nil, evidence, err
	}
	if reached != target {
		return nil, before, nil, evidence, &childSplicePositionError{target, reached, reason.String()}
	}
	got, err := runtime.Hash(ctx)
	if err != nil {
		return nil, before, nil, evidence, fmt.Errorf("read machine state at child splice cycle %d: %w", target, err)
	}
	expected := prefix[len(prefix)-1].EndStateHash
	if common.Hash(got) != expected {
		return nil, before, nil, evidence, &childChainCheckError{
			phase: childCheckPhaseSplice, expected: expected, actual: common.Hash(got), runtime: evidence,
		}
	}
	return runtime, before, tail, evidence, nil
}

func childSpliceTarget(origin, base, span, reached uint64) (uint64, error) {
	if base > math.MaxUint64-origin || span > math.MaxUint64-origin-base {
		return 0, &childSplicePositionError{math.MaxUint64, reached, "native cycle overflow"}
	}
	return origin + base + span, nil
}

func checkChildReplayInput(app *model.Application, epoch *model.Epoch, input *model.Input, root common.Hash) error {
	if input.EpochIndex != epoch.Index {
		return fmt.Errorf("child input %d is outside epoch %d", input.Index, epoch.Index)
	}
	if input.Status == model.InputCompletionStatus_NotExecuted {
		return checkDisputeFixedInput(app, input, root)
	}
	return nil
}

func checkChildInitial(
	ctx context.Context, runtime machine.Machine, before common.Hash, work childCollectionWork, evidence repository.ChildRuntimeEvidence,
) error {
	initial := before
	if work.position.mcycle != 0 {
		root, err := runtime.Hash(ctx)
		if err != nil {
			return fmt.Errorf("read child start at cycle %d: %w", work.position.mcycle, err)
		}
		initial = common.Hash(root)
	}
	if initial != work.child.InitialHash {
		return &childChainCheckError{phase: childCheckPhaseInitial, expected: work.child.InitialHash, actual: initial, runtime: evidence}
	}
	return nil
}
