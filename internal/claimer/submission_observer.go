// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

var errEqualVoteFound = errors.New("first equal Quorum vote found")

type countedVoteBlock struct {
	reference txsender.BlockRef
	count     *big.Int
}

// firstEqualVote covers the complete counted prefix from the first possible
// vote or an earlier certified negative lookup. Equality is independent of signer.
func (cb *claimerBlockchain) firstEqualVote(
	ctx context.Context, app *model.Application, epoch *model.Epoch, from uint64, through txsender.BlockRef,
) (*repository.EpochEvent, error) {
	if from == 0 || from > through.Number || epoch.MachineHash == nil || epoch.TxBufferDataBlock == nil {
		return nil, txsender.ErrInconclusive
	}
	protected := txsender.ProtectedClient{Client: cb.client}
	application, err := iapplication.NewIApplicationCaller(app.IApplicationAddress, protected)
	if err != nil {
		return nil, err
	}
	addr, err := application.GetOutputsMerkleRootValidator(claimScanCallOpts(ctx, through))
	if err != nil {
		return nil, err
	}
	if addr != app.IConsensusAddress {
		return nil, txsender.ErrInconclusive
	}
	caller, err := iconsensus.NewIConsensusCaller(app.IConsensusAddress, protected)
	if err != nil {
		return nil, err
	}
	length, err := caller.GetEpochLength(claimScanCallOpts(ctx, through))
	if err != nil {
		return nil, err
	}
	if length == nil || !length.IsUint64() || length.Uint64() != app.EpochLength {
		return nil, fmt.Errorf("%w: Quorum epoch length changed", repository.ErrEpochEvidenceConflict)
	}
	filter, err := iconsensus.NewIConsensusFilterer(app.IConsensusAddress, cb.client)
	if err != nil {
		return nil, err
	}
	reads := make(map[uint64]countedVoteBlock)
	oracle := func(ctx context.Context, block uint64) (*big.Int, error) {
		if value, ok := reads[block]; ok {
			return value.count, nil
		}
		ref, err := cb.claimReference(ctx, block)
		if err != nil {
			return nil, err
		}
		if block == through.Number && through != ref {
			return nil, txsender.ErrNonCanonical
		}
		value, err := caller.GetNumberOfSubmittedClaims(claimScanCallOpts(ctx, ref), app.IApplicationAddress)
		if err != nil {
			return nil, err
		}
		if !claimUint256(value) {
			return nil, txsender.ErrInconclusive
		}
		reads[block] = countedVoteBlock{reference: ref, count: value}
		return value, nil
	}
	previous, err := oracle(ctx, from-1)
	if err != nil {
		return nil, err
	}
	var first *repository.EpochEvent
	var different []*iconsensus.IConsensusClaimSubmitted
	total := new(big.Int)
	onHit := func(block uint64) error {
		before, err := oracle(ctx, block-1)
		if err != nil {
			return err
		}
		after, err := oracle(ctx, block)
		if err != nil {
			return err
		}
		delta := new(big.Int).Sub(after, before)
		if !delta.IsUint64() || delta.Sign() == 0 {
			return txsender.ErrInconclusive
		}
		logs, err := filter.FilterClaimSubmitted(&bind.FilterOpts{Context: ctx, Start: block, End: &block},
			nil, []common.Address{app.IApplicationAddress})
		if err != nil {
			return err
		}
		defer logs.Close()
		count, match, foreign, err := firstMatchingVote(logs, reads[block].reference, app, epoch)
		if err != nil {
			return err
		}
		if count != delta.Uint64() {
			return fmt.Errorf("%w: claim vote logs do not match counter at block %d", txsender.ErrInconclusive, block)
		}
		if err := cb.checkClaimReference(ctx, reads[block-1].reference); err != nil {
			return err
		}
		if err := cb.checkClaimReference(ctx, reads[block].reference); err != nil {
			return err
		}
		different = append(different, foreign...)
		total.Add(total, delta)
		if match != nil {
			first = match
			return errEqualVoteFound
		}
		return nil
	}
	_, err = ethutil.FindTransitions(ctx, from, through.Number, previous, oracle, onHit)
	if err != nil && !errors.Is(err, errEqualVoteFound) {
		return nil, err
	}
	throughCount := through.Number
	if first != nil {
		throughCount = first.Block
	}
	tip, err := oracle(ctx, throughCount)
	if err != nil {
		return nil, err
	}
	if new(big.Int).Sub(tip, previous).Cmp(total) != 0 {
		return nil, fmt.Errorf("%w: vote intervals do not cover the pinned counter delta", txsender.ErrInconclusive)
	}
	for _, read := range reads {
		if err := cb.checkClaimReference(ctx, read.reference); err != nil {
			return nil, err
		}
	}
	if err := cb.checkClaimReference(ctx, through); err != nil {
		return nil, err
	}
	for _, vote := range different {
		cb.reportDifferentVote(app, epoch, vote)
	}
	return first, nil
}

const ownSignerDifferentVoteCondition = "quorum_own_signer_voted_different_claim"

func (cb *claimerBlockchain) reportDifferentVote(app *model.Application, epoch *model.Epoch, vote *iconsensus.IConsensusClaimSubmitted) {
	message := "A different Quorum claim received a vote. The node does not defend this claim."
	condition := "quorum_different_claim_voted"
	if cb.txOptsFactory != nil && vote.Submitter != (common.Address{}) && vote.Submitter == cb.txOptsFactory.From() {
		condition = ownSignerDifferentVoteCondition
		message = "The configured Quorum signer voted for a claim that differs from the local result. Check the signer and local state."
	}
	if epoch.MachineStopped {
		message += stoppedClaimStageNotice(app)
	} else if !app.IsForeclosed() {
		message += " The guardian must foreclose before acceptance."
	}
	cb.logger.Error(message, "condition", condition, "application", app.Name,
		"address", app.IApplicationAddress, "validator", vote.Submitter, "epoch_index", epoch.Index, "covered_block", epoch.LastBlock,
		"vote_block", vote.Raw.BlockNumber, "vote_tx", vote.Raw.TxHash, "machine_stopped", epoch.MachineStopped,
		"local_machine_hash", epoch.MachineHash, "local_declared_outputs_root", epoch.TxBufferDataBlock,
		"voted_machine_hash", common.Hash(vote.MachineMerkleRoot), "voted_outputs_root", common.Hash(vote.OutputsMerkleRoot))
}

type voteLogIdentity struct {
	transaction common.Hash
	index       uint
}

func firstMatchingVote(logs *iconsensus.IConsensusClaimSubmittedIterator, at txsender.BlockRef,
	app *model.Application, epoch *model.Epoch,
) (uint64, *repository.EpochEvent, []*iconsensus.IConsensusClaimSubmitted, error) {
	seen := make(map[voteLogIdentity]*types.Log)
	var prior *types.Log
	var first *repository.EpochEvent
	var different []*iconsensus.IConsensusClaimSubmitted
	for logs.Next() {
		event := logs.Event
		raw := &event.Raw
		if raw.Address != app.IConsensusAddress || event.AppContract != app.IApplicationAddress || raw.Removed ||
			raw.BlockNumber != at.Number || raw.BlockHash != at.Hash || raw.TxHash == (common.Hash{}) {
			return 0, nil, nil, txsender.ErrInconclusive
		}
		key := voteLogIdentity{transaction: raw.TxHash, index: raw.Index}
		if saved := seen[key]; saved != nil {
			if !sameClaimLog(*saved, *raw) {
				return 0, nil, nil, txsender.ErrInconclusive
			}
			continue
		}
		if prior != nil && !orderedClaimLog(*prior, *raw) {
			return 0, nil, nil, txsender.ErrInconclusive
		}
		seen[key], prior = raw, raw
		if event.LastProcessedBlockNumber == nil || !event.LastProcessedBlockNumber.IsUint64() ||
			event.LastProcessedBlockNumber.Uint64() != epoch.LastBlock {
			continue
		}
		if event.MachineMerkleRoot != *epoch.MachineHash || event.OutputsMerkleRoot != *epoch.TxBufferDataBlock {
			different = append(different, event)
		} else if first == nil {
			first = claimEvent(raw)
		}
	}
	return uint64(len(seen)), first, different, logs.Error()
}

func sameClaimLog(a, b types.Log) bool {
	return a.BlockHash == b.BlockHash && a.TxIndex == b.TxIndex && a.Address == b.Address &&
		slices.Equal(a.Topics, b.Topics) && bytes.Equal(a.Data, b.Data)
}
