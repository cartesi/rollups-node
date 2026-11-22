// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// A compatible stage can move behind the fact cursor after a provisional reorganization.
func (cb *claimerBlockchain) findReplacementStage(ctx context.Context, app *model.Application,
	epoch *model.Epoch, at txsender.BlockRef,
) (*repository.EpochEvent, error) {
	if epoch.ChainMachineHash == nil || epoch.ChainOutputsRoot == nil || epoch.StagedAtBlock == nil ||
		epoch.StagedTransactionHash == nil || *epoch.StagedAtBlock > at.Number {
		return nil, nil
	}
	old := repository.EpochEvent{Block: *epoch.StagedAtBlock, TransactionHash: *epoch.StagedTransactionHash}
	canonical, err := cb.claimStageLocatorCanonical(ctx, app, epoch, at.Number)
	if err != nil {
		return nil, err
	}
	if canonical {
		return &old, cb.checkClaimReference(ctx, at)
	}
	caller, err := iconsensus.NewIConsensusCaller(app.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return nil, err
	}
	window := new(big.Int).SetUint64(epoch.LastBlock)
	state, err := caller.GetClaim(claimScanCallOpts(ctx, at), app.IApplicationAddress, window, *epoch.ChainMachineHash)
	if err != nil {
		return nil, err
	}
	if state.Status == claimStatusUnstaged {
		return nil, nil
	}
	if state.StagedOutputsMerkleRoot != *epoch.ChainOutputsRoot || state.StagingBlockNumber == nil ||
		!state.StagingBlockNumber.IsUint64() || state.StagingBlockNumber.Uint64() <= epoch.LastBlock ||
		state.StagingBlockNumber.Uint64() > at.Number {
		return nil, txsender.ErrInconclusive
	}
	block := state.StagingBlockNumber.Uint64()
	ref, err := cb.claimReference(ctx, block)
	if err != nil {
		return nil, err
	}
	filter, err := iconsensus.NewIConsensusFilterer(app.IConsensusAddress, cb.client)
	if err != nil {
		return nil, err
	}
	iter, err := filter.FilterClaimStaged(&bind.FilterOpts{Context: ctx, Start: block, End: &block},
		[]common.Address{app.IApplicationAddress})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	var replacement *repository.EpochEvent
	for iter.Next() {
		event := iter.Event
		if event.LastProcessedBlockNumber == nil || event.Raw.Removed || event.Raw.Address != app.IConsensusAddress ||
			event.Raw.BlockNumber != block ||
			event.Raw.BlockHash != ref.Hash || event.Raw.TxHash == (common.Hash{}) || event.AppContract != app.IApplicationAddress {
			return nil, txsender.ErrInconclusive
		}
		if event.LastProcessedBlockNumber.Cmp(window) != 0 || event.MachineMerkleRoot != *epoch.ChainMachineHash ||
			event.OutputsMerkleRoot != *epoch.ChainOutputsRoot {
			continue
		}
		if replacement != nil {
			return nil, fmt.Errorf("%w: multiple replacement stage logs for epoch %d", txsender.ErrInconclusive, epoch.Index)
		}
		replacement = claimEvent(&event.Raw)
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	if replacement == nil {
		return nil, fmt.Errorf("%w: no replacement stage log for epoch %d", txsender.ErrInconclusive, epoch.Index)
	}
	if err := cb.checkClaimReference(ctx, ref); err != nil {
		return nil, err
	}
	if err := cb.checkClaimReference(ctx, at); err != nil {
		return nil, err
	}
	return replacement, nil
}
