// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type disputeInputReader interface {
	GetInput(context.Context, string, uint64) (*model.Input, error)
}

type disputeBoundaryLoader interface {
	LoadNearest(context.Context, *model.Application, string, uint64, uint64) (machine.Machine, uint64, error)
	OpenTemplate(context.Context, *model.Application) (machine.Machine, error)
}

type disputeReplaySource interface {
	openSampleEntry(context.Context, *model.Application, *model.Epoch, uint64, uint64) (*merkle.Tree, error)
	buildChildTree(context.Context, *model.Application, *model.Epoch, *model.Tournament, common.Hash) (*childDisputeTree, error)
	openChildPrefix(context.Context, childCollectionWork, []repository.ChildPeriodChunk, childChunkLayout,
		func(repository.ChildRuntimeEvidence) error) (
		machine.Machine, common.Hash, emulator.RevertUarchTail, repository.ChildRuntimeEvidence, error)
	openChildPeriod(context.Context, *model.Application, *model.Epoch, disputePosition, uint64,
		func(repository.ChildRuntimeEvidence) error) (
		disputeHashRuns, repository.ChildRuntimeEvidence, error)
	buildLeafWitness(context.Context, *model.Application, *model.Epoch, *model.Tournament, *model.Match, common.Hash) ([]byte, error)
}

type disputeReplay struct {
	inputs      disputeInputReader
	loader      disputeBoundaryLoader
	logger      *slog.Logger
	readContext func(context.Context) (context.Context, context.CancelFunc)
}

// openDisputeBoundary opens a private machine at the boundary immediately
// before target. A target equal to the upper bound denotes epoch padding.
func (r *disputeReplay) openDisputeBoundary(
	ctx context.Context, app *model.Application, epoch *model.Epoch, target uint64,
) (_ machine.Machine, _ common.Hash, err error) {
	if app.ID != epoch.ApplicationID || target < epoch.InputIndexLowerBound || target > epoch.InputIndexUpperBound {
		return nil, common.Hash{}, fmt.Errorf("dispute boundary %d is outside the assigned epoch", target)
	}
	log := r.logger.With("application", app.IApplicationAddress, "epoch", epoch.Index, "target_input", target)
	if epoch.TournamentAddress != nil {
		log = log.With("tournament", *epoch.TournamentAddress)
	}
	started := time.Now()
	runtime, position, err := r.load(ctx, app, epoch.InputIndexLowerBound, target)
	source := "unknown"
	if err == nil {
		source = "snapshot"
		if position == 0 {
			source = "template"
		}
	}
	log.Info("Dispute preparation", "phase", "snapshot_load", "elapsed", time.Since(started),
		"source", source, "boundary_position", position, "error", err)
	if err != nil {
		return nil, common.Hash{}, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, runtime.Close())
		}
	}()

	started = time.Now()
	root, err := r.verifyDisputeBoundary(ctx, app, runtime, position)
	if err == nil {
		root, err = r.replayDisputePrefix(ctx, app, epoch, runtime, position, target, root)
	}
	log.Info("Dispute preparation", "phase", "prefix_replay", "elapsed", time.Since(started),
		"boundary_position", position, "input_distance", target-position, "error", err)
	if err != nil {
		return nil, common.Hash{}, err
	}
	return runtime, root, nil
}

func (r *disputeReplay) load(
	ctx context.Context, app *model.Application, minimum, target uint64,
) (machine.Machine, uint64, error) {
	runtime, position, err := r.loader.LoadNearest(ctx, app, "prt dispute", minimum, target)
	if errors.Is(err, snapshot.ErrReleased) {
		// A release and catalog lookup can race. Consult the updated catalog.
		runtime, position, err = r.loader.LoadNearest(ctx, app, "prt dispute", minimum, target)
	}
	if errors.Is(err, snapshot.ErrNoBoundary) && minimum > 0 {
		runtime, position, err = r.loader.LoadNearest(ctx, app, "prt dispute fallback", 0, minimum-1)
	}
	if errors.Is(err, snapshot.ErrNoBoundary) {
		runtime, err = r.loader.OpenTemplate(ctx, app)
		position = 0
	}
	if err != nil {
		return nil, 0, fmt.Errorf("load private machine for boundary %d: %w", target, err)
	}
	if position > target {
		return nil, 0, errors.Join(fmt.Errorf("snapshot boundary %d exceeds target %d", position, target), runtime.Close())
	}
	return runtime, position, nil
}

func (r *disputeReplay) input(ctx context.Context, app *model.Application, index uint64) (*model.Input, error) {
	input, err := r.inputs.GetInput(ctx, app.IApplicationAddress.Hex(), index)
	if err != nil {
		return nil, fmt.Errorf("read dispute input %d: %w", index, err)
	}
	if input == nil || input.EpochApplicationID != app.ID || input.Index != index || input.MachineHash == nil {
		return nil, fmt.Errorf("dispute input %d does not have a verified stored state", index)
	}
	return input, nil
}

func (r *disputeReplay) verifyDisputeBoundary(
	ctx context.Context, app *model.Application, runtime machine.Machine, position uint64,
) (common.Hash, error) {
	want := app.TemplateHash
	if position > 0 {
		prior, err := r.input(ctx, app, position-1)
		if err != nil {
			return common.Hash{}, err
		}
		want = *prior.MachineHash
	}
	return verifyReplayRoot(ctx, runtime, position, want)
}

func verifyReplayRoot(
	ctx context.Context, runtime machine.Machine, position uint64, expected common.Hash,
) (common.Hash, error) {
	actual, err := runtime.Hash(ctx)
	if err != nil {
		return common.Hash{}, fmt.Errorf("read replay root at boundary %d: %w", position, err)
	}
	if common.Hash(actual) != expected {
		return common.Hash{}, fmt.Errorf("dispute boundary %d root %x differs from stored root %s", position, actual, expected)
	}
	return common.Hash(actual), nil
}

func (r *disputeReplay) replayDisputePrefix(
	ctx context.Context, app *model.Application, epoch *model.Epoch, runtime machine.Machine,
	start, target uint64, root common.Hash,
) (common.Hash, error) {
	for index := start; index < target; index++ {
		if err := ctx.Err(); err != nil {
			return common.Hash{}, err
		}
		input, err := r.input(ctx, app, index)
		if err != nil {
			return common.Hash{}, err
		}
		if index >= epoch.InputIndexLowerBound && input.EpochIndex != epoch.Index {
			return common.Hash{}, fmt.Errorf("input %d belongs to epoch %d instead of %d", index, input.EpochIndex, epoch.Index)
		}
		switch input.Status { //nolint:exhaustive // Only canonical completed results may appear in the prefix.
		case model.InputCompletionStatus_Rejected:
			// Rejection leaves the canonical machine at its prior boundary.
			if *input.MachineHash != root {
				return common.Hash{}, fmt.Errorf("rejected input %d changes the canonical root from %s to %s",
					index, root, input.MachineHash)
			}
		case model.InputCompletionStatus_NotExecuted:
			if err := checkDisputeFixedInput(app, input, root); err != nil {
				return common.Hash{}, err
			}
		case model.InputCompletionStatus_Accepted, model.InputCompletionStatus_Exception, model.InputCompletionStatus_MachineHalted,
			model.InputCompletionStatus_Overflow, model.InputCompletionStatus_UnexpectedYield:
			want := machine.CompletionStatusAccepted
			if input.Status.IsTerminal() {
				stop := app.MachineStop
				kind, _ := input.Status.TerminalApplicationStatus()
				if stop == nil || stop.InputIndex == nil || *stop.InputIndex != index || stop.EpochIndex != input.EpochIndex ||
					stop.Kind != kind {
					return common.Hash{}, fmt.Errorf("terminal input %d has no matching machine stop", index)
				}
				want = disputeStopCompletion(input.Status)
			}
			result, err := runtime.Advance(ctx, input.RawData, machine.Hash(root), nil)
			if err != nil {
				return common.Hash{}, fmt.Errorf("replay dispute prefix input %d: %w", index, err)
			}
			if result == nil || result.Status != want {
				return common.Hash{}, fmt.Errorf("replay input %d did not reproduce its stored %s result", index, input.Status)
			}
			root, err = verifyReplayRoot(ctx, runtime, index+1, *input.MachineHash)
			if err != nil {
				return common.Hash{}, err
			}
		default:
			return common.Hash{}, fmt.Errorf("input %d with completion %s cannot precede a runnable dispute boundary", index, input.Status)
		}
	}
	return root, nil
}

func disputeStopCompletion(status model.InputCompletionStatus) machine.CompletionStatus {
	switch status { //nolint:exhaustive // The replay has already checked for a terminal result.
	case model.InputCompletionStatus_Exception:
		return machine.CompletionStatusException
	case model.InputCompletionStatus_MachineHalted:
		return machine.CompletionStatusHalted
	case model.InputCompletionStatus_Overflow:
		return machine.CompletionStatusOverflow
	case model.InputCompletionStatus_UnexpectedYield:
		return machine.CompletionStatusUnexpectedYield
	default:
		return machine.CompletionStatusUnknown
	}
}

func (r *disputeReplay) openSampleEntry(
	ctx context.Context, app *model.Application, epoch *model.Epoch, index, bundle uint64,
) (_ *merkle.Tree, err error) {
	layout, err := app.PRTLayout()
	if err != nil {
		return nil, err
	}
	input, err := r.input(ctx, app, index)
	if err != nil {
		return nil, err
	}
	if input.EpochIndex != epoch.Index || index >= epoch.InputIndexUpperBound || bundle >= model.InputHashCollectionCapacity {
		return nil, fmt.Errorf("dispute sample entry is outside epoch %d", epoch.Index)
	}
	if input.Status == model.InputCompletionStatus_NotExecuted {
		if index == 0 {
			return nil, fmt.Errorf("not executed input %d has no preceding boundary", index)
		}
		prior, err := r.input(ctx, app, index-1)
		if err != nil {
			return nil, err
		}
		if err := checkDisputeFixedInput(app, input, *prior.MachineHash); err != nil {
			return nil, err
		}
		return merkle.TreeLeaf(*input.MachineHash).Iterated(layout.BundleHeight()), nil
	}
	runtime, root, err := r.openDisputeBoundary(ctx, app, epoch, index)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, runtime.Close()) }()
	started := time.Now()
	bundleHeight := int32(layout.BundleHeight()) //nolint:gosec // A supported bundle has at most 15 levels.
	hashes, err := machine.ReadDisputeSamples(ctx, runtime, input.RawData, machine.Hash(root), bundle, layout.PeriodLog2(), bundleHeight)
	r.logger.Info("Dispute preparation", "phase", "disputed_input", "elapsed", time.Since(started),
		"application", app.IApplicationAddress, "epoch", epoch.Index, "input", index, "bundle", bundle, "error", err)
	if err != nil {
		return nil, err
	}
	nodes := make([]*merkle.Tree, len(hashes))
	for i, hash := range hashes {
		nodes[i] = merkle.TreeLeaf(common.Hash(hash))
	}
	for len(nodes) > 1 {
		for i := range len(nodes) / 2 {
			nodes[i] = nodes[2*i].Join(nodes[2*i+1])
		}
		nodes = nodes[:len(nodes)/2]
	}
	return nodes[0], nil
}
