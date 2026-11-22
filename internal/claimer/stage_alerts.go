// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
)

// A stage can be visible before the input reader covers the block that emitted
// it. Compare only windows with a complete local result and covered inputs.
func (o *independentClaimObserver) observeStageAlerts(
	ctx context.Context, app *model.Application, state *claimObservation, head uint64,
) error {
	cursor, previous := app.LastInputCheckBlock, state.alertRead
	if previous != nil && previous.At.Number >= cursor && previous.At.Number <= head {
		cursor = previous.At.Number
	} else {
		previous = nil
	}
	if state.alertRead != nil && state.alertRead.At.Number > head {
		state.alertRead, state.alertPending = nil, nil
	}
	if len(state.alertPending) < int(claimScanEventTarget) {
		batch, err := o.blockchain.scanClaimAlerts(ctx, app, cursor, previous, o.maxRange)
		if err != nil {
			return err
		}
		if batch != nil {
			adoptStageAlerts(state, batch)
		}
	} else if err := o.blockchain.checkClaimRead(ctx, state.alertRead.At); err != nil {
		return err
	}
	var alertErr error
	for key, claim := range state.alertPending {
		done, err := o.checkStageAlert(ctx, app, claim, head)
		alertErr = errors.Join(alertErr, err)
		if txsender.HardFailure(err) || errors.Is(err, txsender.ErrNonCanonical) || ctx.Err() != nil {
			return errors.Join(alertErr, ctx.Err())
		}
		if done {
			delete(state.alertPending, key)
		}
	}
	return alertErr
}

func adoptStageAlerts(state *claimObservation, batch *claimScan) {
	if state.alertPending == nil {
		state.alertPending = make(map[observedClaimKey]observedClaim)
	}
	for _, claim := range batch.Claims {
		switch {
		case claim.Acceptance != nil:
			delete(state.alertPending, claim.Key)
		case claim.Stage != nil:
			state.alertPending[claim.Key] = claim
		}
	}
	state.alertRead = &batch.Read
}

func (o *independentClaimObserver) checkStageAlert(
	ctx context.Context, app *model.Application, claim observedClaim, head uint64,
) (bool, error) {
	if claim.Stage.BlockNumber <= app.LastInputCheckBlock {
		return true, nil // The durable observer owns this stage now.
	}
	covered, err := strconv.ParseUint(claim.Key.Covered, claimDecimalRadix, 64)
	if err != nil {
		return false, fmt.Errorf("reading stage alert window: %w", err)
	}
	if covered > app.LastInputCheckBlock {
		return false, nil
	}
	epoch, err := o.readEpoch(ctx, app, covered)
	if err != nil {
		return false, err
	}
	if epoch == nil { // A covered empty window has no local epoch to compare.
		return true, nil
	}
	if epoch.LastBlock != covered || epoch.CalculatedOutputsRoot == nil || epoch.MachineHash == nil ||
		epoch.TxBufferDataBlock == nil {
		return false, nil
	}
	different := *epoch.MachineHash != claim.Key.Machine || *epoch.TxBufferDataBlock != claim.Outputs
	if epoch.AcceptedAtBlock != nil || !different && !epoch.MachineStopped && !epoch.HasInvalidOutputsRoot() {
		return true, nil
	}
	at, err := o.blockchain.claimReference(ctx, head)
	if err != nil {
		return false, err
	}
	open, err := o.blockchain.claimStageOpenAt(ctx, app, epoch, claim, at)
	if err != nil || !open {
		return err == nil, err
	}
	o.logger.Error("A stage needs review while the input reader catches up. The guardian must foreclose before acceptance.",
		"condition", "claim_stage_ahead_of_input_coverage", "application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", epoch.Index, "covered_block", covered, "staged_at_block", claim.Stage.BlockNumber,
		"stage_transaction", claim.Stage.TxHash, "chain_machine_hash", claim.Key.Machine, "chain_outputs_root", claim.Outputs,
		"local_machine_hash", epoch.MachineHash, "local_declared_outputs_root", epoch.TxBufferDataBlock,
		"machine_stopped", epoch.MachineStopped, "invalid_outputs_root", epoch.InvalidOutputsRootCause(),
		"acceptance_from_contract_block", claim.acceptanceFrom(), "observation_policy", o.policy,
		"observation_block", at.Number, "observation_hash", at.Hash, "input_coverage", app.LastInputCheckBlock)
	return true, nil
}

func (cb *claimerBlockchain) claimStageOpenAt(
	ctx context.Context, app *model.Application, epoch *model.Epoch, claim observedClaim, at txsender.BlockRef,
) (bool, error) {
	foreclosed, err := cb.claimForeclosedAt(ctx, app, at)
	if err != nil || foreclosed {
		return false, err
	}
	chain, err := iconsensus.NewIConsensusCaller(app.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return false, err
	}
	window := new(big.Int).SetUint64(epoch.LastBlock)
	opts := claimScanCallOpts(ctx, at)
	// For an equal IOR result, the relevant risk is the loss of refunds.
	// A covering accept can end that risk while a different stage stays open.
	equalIOR := epoch.HasInvalidOutputsRoot() && *epoch.MachineHash == claim.Key.Machine && *epoch.TxBufferDataBlock == claim.Outputs
	if equalIOR {
		covered, err := chain.WasInputFinalized(opts, app.IApplicationAddress, new(big.Int), window)
		if err != nil {
			return false, err
		}
		if covered {
			return false, cb.checkClaimReference(ctx, at)
		}
	}
	current, err := chain.GetClaim(opts, app.IApplicationAddress, window, claim.Key.Machine)
	if err != nil {
		return false, err
	}
	if current.Status == claimStatusAccepted {
		return false, cb.checkClaimReference(ctx, at)
	}
	if current.Status != claimStatusStaged || current.StagedOutputsMerkleRoot != claim.Outputs ||
		current.StagingBlockNumber == nil || !current.StagingBlockNumber.IsUint64() ||
		current.StagingBlockNumber.Uint64() != claim.Stage.BlockNumber {
		return false, txsender.ErrInconclusive
	}
	return true, cb.checkClaimReference(ctx, at)
}

func (cb *claimerBlockchain) claimForeclosedAt(ctx context.Context, app *model.Application, at txsender.BlockRef) (bool, error) {
	contract, err := iapplication.NewIApplicationCaller(app.IApplicationAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return false, err
	}
	foreclosed, err := contract.IsForeclosed(claimScanCallOpts(ctx, at))
	if err != nil {
		return false, err
	}
	return foreclosed, cb.checkClaimReference(ctx, at)
}
