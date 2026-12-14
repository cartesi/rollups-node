// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

type disputePosition struct {
	inputOffset, mcycle, ucycle uint64
}

func decodeDisputeCycle(cycle *big.Int) (disputePosition, error) {
	const uarchBits = model.Log2MaxUarchCyclesPerMCycle
	const mcycleBits = model.Log2MaxExecutionCycles
	const windowBits = uarchBits + mcycleBits
	if cycle == nil || cycle.Sign() < 0 || cycle.BitLen() > int(windowBits+model.Log2MaxAdvanceStatesPerEpoch) {
		return disputePosition{}, fmt.Errorf("dispute cycle is outside the epoch ruler")
	}
	return disputePosition{
		inputOffset: new(big.Int).Rsh(cycle, uint(windowBits)).Uint64(),
		mcycle:      new(big.Int).Rsh(cycle, uint(uarchBits)).Uint64() & ((1 << mcycleBits) - 1),
		ucycle:      cycle.Uint64() & ((1 << uarchBits) - 1),
	}, nil
}

func (r *disputeReplay) buildLeafWitness(
	ctx context.Context, app *model.Application, epoch *model.Epoch, tournament *model.Tournament,
	match *model.Match, local common.Hash,
) (_ []byte, err error) {
	sealed := match.Snapshot.Sealed
	if sealed == nil || tournament.Kind != model.TournamentKindLeaf || tournament.Log2Step != 0 {
		return nil, fmt.Errorf("leaf proof requires a sealed stride-one leaf tournament")
	}
	divergence := sealed.DivergencePosition.ToBig()
	if !divergence.IsUint64() || tournament.Height >= 64 || divergence.Uint64() >= 1<<tournament.Height ||
		disputeCycle(tournament, divergence.Uint64()).Cmp(sealed.DivergenceCycle.ToBig()) != 0 {
		return nil, fmt.Errorf("sealed divergence is outside the tournament coordinates")
	}
	after := sealed.FinalStateOne
	switch matchSide(match, local) {
	case model.CommitmentSideOne:
	case model.CommitmentSideTwo:
		after = sealed.FinalStateTwo
	default:
		return nil, fmt.Errorf("local commitment does not own either sealed state")
	}
	position, err := decodeDisputeCycle(sealed.DivergenceCycle.ToBig())
	if err != nil {
		return nil, err
	}
	if epoch.InputIndexUpperBound < epoch.InputIndexLowerBound {
		return nil, fmt.Errorf("epoch %d has inverted input bounds", epoch.Index)
	}
	inputCount := epoch.InputIndexUpperBound - epoch.InputIndexLowerBound
	index := epoch.InputIndexLowerBound + min(position.inputOffset, inputCount)
	var payload []byte
	var fixedInput *model.Input
	if position.inputOffset < inputCount {
		input, err := r.input(ctx, app, index)
		if err != nil {
			return nil, err
		}
		if input.EpochIndex != epoch.Index {
			return nil, fmt.Errorf("disputed input %d does not belong to epoch %d", index, epoch.Index)
		}
		// nil denotes absent data in the witness. An assigned empty input
		// still goes through the machine's CMIO transition.
		payload = append([]byte{}, input.RawData...)
		if input.Status == model.InputCompletionStatus_NotExecuted {
			fixedInput = input
		}
	}
	runtime, root, err := r.openDisputeBoundary(ctx, app, epoch, index)
	if err != nil {
		return nil, err
	}
	defer func() {
		if runtime != nil {
			err = errors.Join(err, runtime.Close())
		}
	}()
	started := time.Now()
	defer func() {
		r.logger.Info("Dispute preparation", "phase", "disputed_input", "elapsed", time.Since(started),
			"application", app.IApplicationAddress, "epoch", epoch.Index, "tournament", tournament.Address,
			"match", match.IDHash, "input", index, "error", err)
	}()
	if fixedInput != nil {
		if err := checkDisputeFixedInput(app, fixedInput, root); err != nil {
			return nil, err
		}
	}
	opening := position.mcycle == 0 && position.ucycle == 0
	if !opening {
		if fixedInput != nil {
			payload = nil
		}
		rejected, err := machine.PositionDisputeMachine(ctx, runtime, machine.Hash(root), payload, position.mcycle, position.ucycle)
		if err != nil {
			return nil, err
		}
		if rejected {
			closeErr := runtime.Close()
			runtime = nil
			if closeErr != nil {
				return nil, closeErr
			}
			runtime, root, err = r.openDisputeBoundary(ctx, app, epoch, index)
			if err != nil {
				return nil, err
			}
			if _, err := machine.PositionDisputeMachine(ctx, runtime, machine.Hash(root), nil, 0, position.ucycle); err != nil {
				return nil, err
			}
		}
		payload = nil
	}
	return machine.BuildDisputeWitness(ctx, runtime, machine.DisputeTransition{
		Before: machine.Hash(sealed.AgreeState), After: machine.Hash(after), Opening: opening,
		Closing: position.ucycle == (1<<model.Log2MaxUarchCyclesPerMCycle)-1, Input: payload,
	})
}
