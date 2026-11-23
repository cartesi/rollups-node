// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func (r *Service) observeDaveStages(ctx context.Context, app appContracts, head uint64) error {
	if app.daveConsensus == nil || app.application.Status == model.ApplicationStatus_Corrupted {
		return nil
	}
	id := app.application.ID
	store := func(stage *repository.PRTEpochStage) error {
		if stage == nil {
			return nil
		}
		return r.repository.StorePRTEpochStage(ctx, id, *stage)
	}
	stage, err := app.daveConsensus.ReadCurrentStage(ctx, head)
	if err == nil {
		err = store(stage)
	}
	windows, readErr := r.repository.ListAcceptedPRTStageWindows(ctx, id, head, r.stageSearchFrom[id])
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if len(windows) != 0 && r.stageSearchFrom == nil {
		r.stageSearchFrom = make(map[int64]uint64)
	}
	if len(windows) == 0 {
		delete(r.stageSearchFrom, id)
	}
	for _, window := range windows {
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		stage, readErr := app.daveConsensus.ReadStageWindow(ctx, window)
		if readErr == nil {
			readErr = store(stage)
		}
		if readErr != nil {
			err = errors.Join(err, fmt.Errorf("stage of accepted epoch %d: %w", window.Index, readErr))
		}
		// Accepted epochs have a successor, so their indexes are below MaxUint64.
		r.stageSearchFrom[id] = window.Index + 1
	}
	return err
}

func (d *DaveConsensusAdapterImpl) ReadCurrentStage(ctx context.Context, head uint64) (*repository.PRTEpochStage, error) {
	hash, err := d.stageBlockHash(ctx, head)
	if err != nil {
		return nil, err
	}
	view, err := d.daveConsensus.GetCurrentSealedEpoch(&bind.CallOpts{Context: ctx, BlockHash: hash})
	if err != nil || !view.IsTournamentResultStaged {
		return nil, err
	}
	if view.EpochNumber == nil || !view.EpochNumber.IsUint64() || view.StagingBlockNumber == nil ||
		!view.StagingBlockNumber.IsUint64() || view.StagingBlockNumber.Sign() == 0 || view.StagingBlockNumber.Uint64() > head {
		return nil, fmt.Errorf("%w: invalid Dave staged epoch identity", errInconclusiveEpochView)
	}
	block := view.StagingBlockNumber.Uint64()
	stage, err := d.ReadStageWindow(ctx, repository.PRTStageWindow{Index: view.EpochNumber.Uint64(), From: block, Through: block})
	if err != nil {
		return nil, err
	}
	if stage.Machine != view.StagedPostEpochMachineStateHash || stage.Outputs != view.StagedPostEpochOutputsMerkleRoot {
		return nil, fmt.Errorf("%w: EpochStaged differs from the staged state of epoch %d", errInconclusiveEpochView, stage.Index)
	}
	actual, err := d.stageBlockHash(ctx, head)
	if err != nil {
		return nil, err
	}
	if actual != hash {
		return nil, fmt.Errorf("%w: Dave stage observation block %d changed", errInconclusiveEpochView, head)
	}
	return stage, nil
}

func (d *DaveConsensusAdapterImpl) ReadStageWindow(ctx context.Context, window repository.PRTStageWindow) (
	*repository.PRTEpochStage, error,
) {
	if window.From == 0 || window.Through < window.From {
		return nil, fmt.Errorf("%w: invalid stage window for epoch %d", errInconclusiveEpochView, window.Index)
	}
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	last, err := d.stageBlockHash(ctx, window.Through)
	if err != nil {
		return nil, err
	}
	epoch := new(big.Int).SetUint64(window.Index)
	query := ethereum.FilterQuery{
		Addresses: []common.Address{d.daveConsensusAddress},
		FromBlock: new(big.Int).SetUint64(window.From),
		ToBlock:   new(big.Int).SetUint64(window.Through),
		Topics:    [][]common.Hash{{contract.Events["EpochStaged"].ID}, {common.BigToHash(epoch)}},
	}
	logs, err := d.filter.ChunkedFilterLogs(ctx, d.client, query)
	if err != nil {
		return nil, err
	}
	var stage *repository.PRTEpochStage
	for raw, err := range logs {
		if err != nil {
			return nil, err
		}
		if stage != nil || raw == nil || raw.Removed || raw.Address != d.daveConsensusAddress || raw.TxHash == (common.Hash{}) ||
			raw.BlockNumber < window.From || raw.BlockNumber > window.Through {
			return nil, fmt.Errorf("%w: conflicting EpochStaged logs for epoch %d", errInconclusiveEpochView, window.Index)
		}
		hash, err := d.stageBlockHash(ctx, raw.BlockNumber)
		if err != nil {
			return nil, err
		}
		if raw.BlockHash != hash {
			return nil, fmt.Errorf("%w: EpochStaged is not in the canonical block for epoch %d", errInconclusiveEpochView, window.Index)
		}
		event, err := d.daveConsensus.ParseEpochStaged(*raw)
		if err != nil {
			return nil, err
		}
		if event.EpochNumber == nil || event.EpochNumber.Cmp(epoch) != 0 {
			return nil, fmt.Errorf("%w: wrong EpochStaged identity for epoch %d", errInconclusiveEpochView, window.Index)
		}
		stage = &repository.PRTEpochStage{Index: window.Index,
			Event:   repository.EpochEvent{Block: raw.BlockNumber, TransactionHash: raw.TxHash},
			Machine: event.StagedPostEpochMachineStateHash, Outputs: event.StagedPostEpochOutputsMerkleRoot}
	}
	if stage == nil {
		return nil, fmt.Errorf("%w: missing EpochStaged for epoch %d", errInconclusiveEpochView, window.Index)
	}
	if window.AcceptanceTx != (common.Hash{}) {
		if err := d.verifyStageAcceptance(ctx, window, last, stage); err != nil {
			return nil, err
		}
	}
	hash, err := d.stageBlockHash(ctx, window.Through)
	if err != nil {
		return nil, err
	}
	if hash != last {
		return nil, fmt.Errorf("%w: EpochStaged window end %d changed", errInconclusiveEpochView, window.Through)
	}
	return stage, nil
}

func (d *DaveConsensusAdapterImpl) verifyStageAcceptance(ctx context.Context, window repository.PRTStageWindow,
	hash common.Hash, stage *repository.PRTEpochStage,
) error {
	receipt, err := d.client.TransactionReceipt(ctx, window.AcceptanceTx)
	if err != nil {
		return err
	}
	if receipt == nil || receipt.Status != types.ReceiptStatusSuccessful || receipt.TxHash != window.AcceptanceTx ||
		receipt.BlockHash != hash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() ||
		receipt.BlockNumber.Uint64() != window.Through {
		return fmt.Errorf("%w: Dave acceptance is not in the canonical block for epoch %d", errInconclusiveEpochView, window.Index)
	}
	successor := new(big.Int).Add(new(big.Int).SetUint64(window.Index), common.Big1)
	for _, raw := range receipt.Logs {
		if raw == nil || raw.Removed || raw.Address != d.daveConsensusAddress || raw.TxHash != window.AcceptanceTx ||
			raw.BlockHash != hash || raw.BlockNumber != window.Through {
			continue
		}
		event, err := d.daveConsensus.ParseEpochSealed(*raw)
		if err == nil && event.EpochNumber != nil && event.EpochNumber.Cmp(successor) == 0 &&
			event.InitialMachineStateHash == stage.Machine && event.OutputsMerkleRoot == stage.Outputs {
			return nil
		}
	}
	return fmt.Errorf("%w: no successor seal matches the EpochStaged result for epoch %d", errInconclusiveEpochView, window.Index)
}

func (d *DaveConsensusAdapterImpl) stageBlockHash(ctx context.Context, block uint64) (common.Hash, error) {
	header, err := d.client.HeaderByNumber(ctx, new(big.Int).SetUint64(block))
	if err != nil {
		return common.Hash{}, err
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != block {
		return common.Hash{}, fmt.Errorf("%w: invalid header at stage observation block %d", errInconclusiveEpochView, block)
	}
	return header.Hash(), nil
}
