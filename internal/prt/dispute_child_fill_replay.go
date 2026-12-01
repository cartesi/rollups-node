// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

type childFillReplaySource interface {
	collectPublishedChildChunks(context.Context, childCollectionWork, childChunkLayout, []int32) (
		[]repository.ChildPeriodChunk, []repository.ChildSession, error)
}

func (r *disputeReplay) collectPublishedChildChunks(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, missing []int32,
) ([]repository.ChildPeriodChunk, []repository.ChildSession, error) {
	var chunks []repository.ChildPeriodChunk
	var sessions []repository.ChildSession
	for len(missing) != 0 {
		n := 1
		for n < len(missing) && missing[n] == missing[n-1]+1 {
			n++
		}
		group, session, err := r.collectPublishedChildChunkGroup(ctx, work, layout, missing[:n])
		if err != nil {
			return nil, nil, err
		}
		chunks = append(chunks, group...)
		sessions = append(sessions, session)
		missing = missing[n:]
	}
	return chunks, sessions, nil
}

func (r *disputeReplay) collectPublishedChildChunkGroup(
	ctx context.Context, work childCollectionWork, layout childChunkLayout, indices []int32,
) (_ []repository.ChildPeriodChunk, _ repository.ChildSession, retErr error) {
	for _, index := range indices {
		if index < 0 || index >= layout.count {
			return nil, repository.ChildSession{}, fmt.Errorf("child chunk %d falls outside the requested span", index)
		}
	}
	point := work.position
	point.mcycle += uint64(indices[0]) * layout.width //nolint:gosec // Indices were checked against the aligned layout.
	runtime, before, tail, err := r.openChildSpanPosition(ctx, work.path.app, work.path.epoch, point)
	if err != nil {
		return nil, repository.ChildSession{}, err
	}
	defer func() { retErr = errors.Join(retErr, runtime.Close()) }()
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, repository.ChildSession{}, err
	}
	session := repository.ChildSession{ID: id, Runtime: childRuntimeEvidence(runtime)}
	if indices[0] == 0 {
		if err := checkChildInitial(ctx, runtime, before, work, session.Runtime); err != nil {
			return nil, session, err
		}
	}
	chunks := make([]repository.ChildPeriodChunk, 0, len(indices))
	var fixed *machine.Hash
	var end machine.Hash
	for _, index := range indices {
		result := machine.DisputePeriodChunk{FixedRoot: fixed, End: end}
		if fixed == nil {
			result, err = machine.CollectDisputePeriodChunk(ctx, runtime, layout.width,
				int32(disputePeriodHeight), machine.Hash(before), tail)
			if errors.Is(err, machine.ErrDeadlineExceeded) {
				return nil, session, fmt.Errorf("%w: %w", errChildCollectionRPCTimeout, err)
			}
			if err != nil {
				return nil, session, err
			}
		} else {
			result.Runs = []machine.DisputePeriodRun{{Root: *fixed, Count: layout.width}}
		}
		if (result.FixedRoot != nil || index == layout.count-1) && common.Hash(result.End) != work.final {
			return nil, session, &childChainCheckError{phase: childCheckPhaseFinal, expected: work.final,
				actual: common.Hash(result.End), runtime: session.Runtime}
		}
		fixed, end = result.FixedRoot, result.End
		runs, err := newDisputeHashRuns(result.Runs, layout.width)
		if err != nil {
			return nil, session, err
		}
		chunk, err := encodeChildChunk(ctx, runs, 0, layout.width)
		if err != nil {
			return nil, session, err
		}
		chunk.Index, chunk.EndStateHash, chunk.Session = index, common.Hash(result.End), id
		chunks = append(chunks, chunk)
	}
	return chunks, session, nil
}
