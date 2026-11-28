// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type disputeHashRun struct {
	hash common.Hash
	end  uint64
}

type disputeHashRuns []disputeHashRun

func newDisputeHashRuns(runs []machine.DisputePeriodRun, want uint64) (disputeHashRuns, error) {
	result := make(disputeHashRuns, 0, len(runs))
	var pos uint64
	for _, run := range runs {
		if run.Count == 0 || run.Count > want-pos {
			return nil, fmt.Errorf("dispute hash run exceeds the expected span of %d", want)
		}
		pos += run.Count
		result = result.appendRoot(common.Hash(run.Root), pos)
	}
	if pos != want {
		return nil, fmt.Errorf("dispute hashes cover %d positions, expected %d", pos, want)
	}
	return result, nil
}

func (runs disputeHashRuns) rangeRoot(ctx context.Context, start, end uint64, baseHeight uint32) (common.Hash, error) {
	if start >= end || len(runs) == 0 || end > runs[len(runs)-1].end {
		return common.Hash{}, fmt.Errorf("dispute range [%d,%d) is outside collected hashes", start, end)
	}
	var builder merkle.StreamingBuilder
	index := sort.Search(len(runs), func(i int) bool { return runs[i].end > start })
	for start < end {
		if err := ctx.Err(); err != nil {
			return common.Hash{}, err
		}
		run := runs[index]
		through := min(run.end, end)
		if err := builder.AppendRepeated(merkle.OpaqueTree(run.hash, baseHeight), through-start); err != nil {
			return common.Hash{}, err
		}
		start = through
		index++
	}
	tree, err := builder.Build()
	if err != nil {
		return common.Hash{}, err
	}
	return tree.RootHash, nil
}

const childDisputeHeight = model.Log2RootTournamentStride
const disputePeriodHeight = model.Log2MaxUarchCyclesPerMCycle
const disputePeriodsPerChild = 1 << (childDisputeHeight - disputePeriodHeight)

type childDisputeTree struct {
	runtime    repository.ChildRuntimeEvidence
	periods    disputeHashRuns
	open       func(context.Context, uint64) (disputeHashRuns, error)
	cached     disputeHashRuns
	cachedSlot uint64
}

func (t *childDisputeTree) openPeriod(ctx context.Context, period uint64) (disputeHashRuns, error) {
	if t.cached != nil && t.cachedSlot == period {
		return t.cached, nil
	}
	if t.open == nil {
		return nil, errDisputeReplayRequired
	}
	runs, err := t.open(ctx, period)
	if err != nil {
		return nil, err
	}
	expected, err := t.periods.rangeRoot(ctx, period, period+1, uint32(disputePeriodHeight))
	if err != nil {
		return nil, err
	}
	got, err := runs.rangeRoot(ctx, 0, 1<<disputePeriodHeight, 0)
	if err != nil {
		return nil, err
	}
	if got != expected {
		return nil, fmt.Errorf("opened dispute period %d differs from the child commitment", period)
	}
	t.cached, t.cachedSlot = runs, period
	return runs, nil
}

func (t *childDisputeTree) subtree(ctx context.Context, start, height uint64) (common.Hash, error) {
	if height > childDisputeHeight || start >= 1<<childDisputeHeight || start&((1<<height)-1) != 0 {
		return common.Hash{}, fmt.Errorf("invalid child subtree position %d at height %d", start, height)
	}
	if height >= disputePeriodHeight {
		return t.periods.rangeRoot(
			ctx, start>>disputePeriodHeight, (start+(1<<height))>>disputePeriodHeight, uint32(disputePeriodHeight))
	}
	period, err := t.openPeriod(ctx, start>>disputePeriodHeight)
	if err != nil {
		return common.Hash{}, err
	}
	offset := start & ((1 << disputePeriodHeight) - 1)
	return period.rangeRoot(ctx, offset, offset+(1<<height), 0)
}

func (t *childDisputeTree) proof(ctx context.Context, position uint64) (*merkle.Proof, error) {
	node, err := t.subtree(ctx, position, 0)
	if err != nil {
		return nil, err
	}
	proof := merkle.Leaf(node, new(big.Int).SetUint64(position))
	for height := uint64(0); height < childDisputeHeight; height++ {
		hash, err := t.subtree(ctx, (position>>height^1)<<height, height)
		if err != nil {
			return nil, err
		}
		proof.PushHash(hash)
	}
	return proof, nil
}

func (r *disputeReplay) buildChildTree(
	ctx context.Context, app *model.Application, epoch *model.Epoch, child *model.Tournament, expectedEnd common.Hash,
) (*childDisputeTree, error) {
	position, err := childDisputePosition(child)
	if err != nil {
		return nil, err
	}
	runs, evidence, err := r.collectChildSpan(ctx, app, epoch, child, position, expectedEnd)
	if err != nil {
		return nil, err
	}
	tree := r.restoreChildTree(app, epoch, position, runs)
	tree.runtime = evidence
	return tree, nil
}

func childDisputePosition(child *model.Tournament) (disputePosition, error) {
	baseCycle := child.BaseCycle.ToBig()
	misaligned := baseCycle.Sign() != 0 && baseCycle.TrailingZeroBits() < uint(childDisputeHeight)
	if child.Level != 1 || child.Kind != model.TournamentKindLeaf || child.Height != childDisputeHeight || child.Log2Step != 0 ||
		baseCycle.BitLen() > int(deploymentRulerBits) || misaligned {
		return disputePosition{}, fmt.Errorf("unsupported child tournament coordinates")
	}
	return decodeDisputeCycle(baseCycle)
}

func (r *disputeReplay) restoreChildTree(
	app *model.Application, epoch *model.Epoch, position disputePosition, runs disputeHashRuns,
) *childDisputeTree {
	return &childDisputeTree{periods: runs, open: func(ctx context.Context, period uint64) (disputeHashRuns, error) {
		point := position
		point.mcycle += period
		runtime, _, tail, err := r.openChildSpanPosition(ctx, app, epoch, point)
		if err != nil {
			return nil, err
		}
		raw, err := machine.OpenDisputePeriod(ctx, runtime, 1<<disputePeriodHeight, tail)
		if closeErr := runtime.Close(); err != nil || closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
		return newDisputeHashRuns(raw, 1<<disputePeriodHeight)
	}}
}

var errChildCollectionRPCTimeout = errors.New("child collection RPC deadline exceeded")

type childChainCheckError struct {
	phase            string
	expected, actual common.Hash
	runtime          repository.ChildRuntimeEvidence
}

func (e *childChainCheckError) Error() string {
	return fmt.Sprintf("child %s is %s, expected %s", e.phase, e.actual, e.expected)
}

func (r *disputeReplay) collectChildSpan(
	ctx context.Context, app *model.Application, epoch *model.Epoch, child *model.Tournament,
	position disputePosition, expectedEnd common.Hash,
) (_ disputeHashRuns, evidence repository.ChildRuntimeEvidence, err error) {
	runtime, before, tail, err := r.openChildSpanPosition(ctx, app, epoch, position)
	if err != nil {
		return nil, evidence, err
	}
	defer func() { err = errors.Join(err, runtime.Close()) }()
	evidence.ServerSHA256 = machine.ReplayExecutableSHA256(runtime)
	// Preserve partial identity evidence even if the complete identity is unavailable.
	identity, _ := machine.LoadedIdentity(runtime)
	if identity.PristineHash != (common.Hash{}) {
		evidence.PristineHash = &identity.PristineHash
	}
	if identity.Version != 0 {
		evidence.LibraryVersion = new(uint64(identity.Version))
	}
	initial := before
	if position.mcycle != 0 {
		root, err := runtime.Hash(ctx)
		if err != nil {
			return nil, evidence, fmt.Errorf("read child start at cycle %d: %w", position.mcycle, err)
		}
		initial = common.Hash(root)
	}
	if initial != child.InitialHash {
		return nil, evidence, &childChainCheckError{"initial", child.InitialHash, initial, evidence}
	}
	started := time.Now()
	raw, end, err := machine.CollectDisputePeriodRoots(ctx, runtime, disputePeriodsPerChild, int32(disputePeriodHeight),
		machine.Hash(before), tail)
	r.logger.Info("Dispute preparation", "phase", "disputed_input", "elapsed", time.Since(started),
		"application", app.IApplicationAddress, "epoch", epoch.Index, "tournament", child.Address, "error", err)
	if errors.Is(err, machine.ErrDeadlineExceeded) {
		return nil, evidence, fmt.Errorf("%w: %w", errChildCollectionRPCTimeout, err)
	}
	if err != nil {
		return nil, evidence, err
	}
	if common.Hash(end) != expectedEnd {
		return nil, evidence, &childChainCheckError{"final", expectedEnd, common.Hash(end), evidence}
	}
	runs, err := newDisputeHashRuns(raw, disputePeriodsPerChild)
	return runs, evidence, err
}

// Start from a checked boundary so a localized rejected replay can reopen it
// without holding a second process. The returned machine is at the first
// microarchitecture step of the requested native cycle.
func (r *disputeReplay) openChildSpanPosition(
	ctx context.Context, app *model.Application, epoch *model.Epoch, position disputePosition,
) (_ machine.Machine, _ common.Hash, _ emulator.RevertUarchTail, err error) {
	if epoch.InputIndexUpperBound < epoch.InputIndexLowerBound || position.ucycle != 0 {
		return nil, common.Hash{}, nil, fmt.Errorf("invalid child position")
	}
	inputCount := epoch.InputIndexUpperBound - epoch.InputIndexLowerBound
	index := epoch.InputIndexLowerBound + min(position.inputOffset, inputCount)
	runtime, root, err := r.openDisputeBoundary(ctx, app, epoch, index)
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	defer func() {
		if err != nil && runtime != nil {
			err = errors.Join(err, runtime.Close())
		}
	}()
	if position.inputOffset >= inputCount {
		return runtime, root, nil, nil
	}

	input, err := r.input(ctx, app, index)
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	if input.EpochIndex != epoch.Index {
		return nil, common.Hash{}, nil, fmt.Errorf("child input %d is outside epoch %d", index, epoch.Index)
	}
	if input.Status == model.InputCompletionStatus_NotExecuted {
		if err := checkDisputeFixedInput(app, input, root); err != nil {
			return nil, common.Hash{}, nil, err
		}
		return runtime, root, nil, nil
	}
	tail, err := machine.ReadDisputeRevertTail(ctx, runtime, machine.Hash(root))
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	payload := append([]byte{}, input.RawData...)
	rejected, err := machine.PositionDisputeMachine(ctx, runtime, machine.Hash(root), payload, position.mcycle, 0)
	if err != nil {
		return nil, common.Hash{}, nil, err
	}
	if rejected {
		closeErr := runtime.Close()
		runtime = nil
		if closeErr != nil {
			return nil, common.Hash{}, nil, closeErr
		}
		runtime, root, err = r.openDisputeBoundary(ctx, app, epoch, index)
		if err != nil {
			return nil, common.Hash{}, nil, err
		}
	}
	return runtime, root, tail, nil
}
