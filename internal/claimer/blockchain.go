// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
)

type claimHeadReader interface {
	getDefaultBlockNumber(ctx context.Context) (*big.Int, error)
}

// The same vote transaction can be re-included without the stage it once caused.
func (cb *claimerBlockchain) claimStageLocatorCanonical(ctx context.Context, app *model.Application,
	epoch *model.Epoch, head uint64,
) (bool, error) {
	if epoch.StagedAtBlock == nil || epoch.StagedTransactionHash == nil || epoch.ChainMachineHash == nil || epoch.ChainOutputsRoot == nil {
		return false, txsender.ErrInconclusive
	}
	block, tx := *epoch.StagedAtBlock, *epoch.StagedTransactionHash
	receipt, err := cb.client.TransactionReceipt(ctx, tx)
	if errors.Is(err, ethereum.NotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if receipt == nil || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() ||
		receipt.TxHash != tx || receipt.BlockHash == (common.Hash{}) || receipt.Status > types.ReceiptStatusSuccessful {
		return false, txsender.ErrInconclusive
	}
	if receipt.BlockNumber.Uint64() != block || receipt.Status == types.ReceiptStatusFailed {
		return false, nil
	}
	if block > head {
		return false, txsender.ErrInconclusive
	}
	canonical, err := cb.backend.Canonical(ctx, txsender.BlockRef{Number: block, Hash: receipt.BlockHash})
	if err != nil || !canonical {
		return false, err
	}
	binding, err := iconsensus.NewIConsensusFilterer(app.IConsensusAddress, cb.client)
	if err != nil {
		return false, err
	}
	for _, raw := range receipt.Logs {
		if raw == nil || raw.Removed || raw.Address != app.IConsensusAddress || raw.TxHash != tx ||
			raw.BlockNumber != block || raw.BlockHash != receipt.BlockHash {
			continue
		}
		event, err := binding.ParseClaimStaged(*raw)
		if err == nil && event.AppContract == app.IApplicationAddress &&
			event.LastProcessedBlockNumber != nil && event.LastProcessedBlockNumber.IsUint64() &&
			event.LastProcessedBlockNumber.Uint64() == epoch.LastBlock &&
			event.MachineMerkleRoot == *epoch.ChainMachineHash && event.OutputsMerkleRoot == *epoch.ChainOutputsRoot {
			return true, nil
		}
	}
	return false, nil
}

type claimerBlockchain struct {
	client        *ethclient.Client
	txOptsFactory ethutil.TransactOptsFactory
	logger        *slog.Logger
	defaultBlock  config.DefaultBlock
	observed      txsender.BlockRef
	backend       txsender.Backend
	fault         error
}

type eventIterator interface {
	Next() bool
	Close() error
	Error() error
}

// newOracle adapts a contract counter getter to the function shape expected by
// ethutil.FindTransitions. The getter is called for one app at one block.
func (cb *claimerBlockchain) newOracle(
	addr common.Address,
	nr func(*bind.CallOpts, common.Address) (*big.Int, error),
) func(ctx context.Context, block uint64) (*big.Int, error) {
	return func(ctx context.Context, block uint64) (*big.Int, error) {
		opts := cb.callOpts(ctx, new(big.Int).SetUint64(block))
		if opts.BlockHash == (common.Hash{}) {
			header, err := cb.client.HeaderByNumber(ctx, new(big.Int).SetUint64(block))
			if err != nil {
				return nil, err
			}
			if header == nil || header.Number == nil || header.Number.Uint64() != block {
				return nil, txsender.ErrInconclusive
			}
			opts = &bind.CallOpts{Context: ctx, BlockHash: header.Hash()}
		}
		return nr(opts, addr)
	}
}

// priorCounter reads the counter at the block before fromBlock. That value is
// used as the previous value for ethutil.FindTransitions.
//
// When fromBlock is zero, there is no earlier block to read. In that case this
// returns nil, and FindTransitions starts without a previous value.
//
// FindTransitions needs the counter value from just before the scan starts.
// That is why this uses oracle(fromBlock-1).
//
// Do not use epoch.LastBlock here. For scans that start after a previous
// epoch, epoch.LastBlock can be after events that are inside the scan window.
// Reading the counter there would make the previous value too high.
func priorCounter(
	ctx context.Context,
	oracle func(ctx context.Context, block uint64) (*big.Int, error),
	fromBlock uint64,
) (*big.Int, error) {
	if fromBlock == 0 {
		return nil, nil
	}
	return oracle(ctx, fromBlock-1)
}

func newOnHit[IT eventIterator](
	ctx context.Context,
	address common.Address,
	filter func(*bind.FilterOpts, []common.Address, []common.Address) (IT, error),
	oracle func(context.Context, uint64) (*big.Int, error),
	onEvent func(IT) error,
) func(block uint64) error {
	return func(block uint64) (err error) {
		before := new(big.Int)
		if block > 0 {
			before, err = oracle(ctx, block-1)
			if err != nil {
				return err
			}
		}
		after, err := oracle(ctx, block)
		if err != nil {
			return err
		}
		if before == nil || after == nil || after.Cmp(before) < 0 {
			return txsender.ErrInconclusive
		}
		expected := new(big.Int).Sub(after, before)
		filterOpts := &bind.FilterOpts{
			Context: ctx,
			Start:   block,
			End:     &block,
		}
		it, err := filter(filterOpts, nil, []common.Address{address})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, it.Close()) }()
		var count uint64
		for it.Next() {
			count++
			if err := onEvent(it); err != nil {
				return err
			}
		}
		if err := it.Error(); err != nil {
			return err
		}
		if expected.Cmp(new(big.Int).SetUint64(count)) != 0 {
			return fmt.Errorf("%w: event window at block %d returned %d logs, counter advanced %s",
				txsender.ErrInconclusive, block, count, expected)
		}
		return nil
	}
}

// findClaimSubmittedEventAndSucc scans for ClaimSubmitted events for this
// epoch. It returns the matching event and later events in the same stream.
// The caller then decides whether each event is our claim or a different one.
func (cb *claimerBlockchain) findClaimSubmittedEventAndSucc(
	ctx context.Context,
	application *model.Application,
	epoch *model.Epoch,
	fromBlock uint64,
	toBlock uint64,
) (
	*iconsensus.IConsensus,
	[]*iconsensus.IConsensusClaimSubmitted,
	error,
) {
	ic, err := iconsensus.NewIConsensus(application.IConsensusAddress, cb.client)
	if err != nil {
		return nil, nil, fmt.Errorf("creating IConsensus binding for submitted events of application: %v, epoch: %v (%v): %w",
			application.IApplicationAddress, epoch.Index, epoch.VirtualIndex, err)
	}
	caller, err := iconsensus.NewIConsensusCaller(application.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return nil, nil, err
	}
	oracle := cb.newOracle(application.IApplicationAddress, caller.GetNumberOfSubmittedClaims)
	events := []*iconsensus.IConsensusClaimSubmitted{}
	onHit := newOnHit(ctx, application.IApplicationAddress, ic.FilterClaimSubmitted, oracle,
		func(it *iconsensus.IConsensusClaimSubmittedIterator) error {
			event := it.Event
			if err := cb.validateObservedLog(ctx, event.Raw, toBlock); err != nil {
				return err
			}
			if (len(events) > 0) || claimSubmittedEventMatchesEpoch(application, epoch, event) {
				events = append(events, event)
			}
			return nil
		},
	)

	prevValue, err := priorCounter(ctx, oracle, fromBlock)
	if err != nil {
		return nil, nil, fmt.Errorf("querying number of submitted claims for epoch %v (%v) before block %d: %w",
			epoch.Index, epoch.VirtualIndex, fromBlock, err)
	}
	_, err = ethutil.FindTransitions(ctx, fromBlock, toBlock, prevValue, oracle, onHit)
	if err != nil {
		return nil, nil, fmt.Errorf("walking ClaimSubmitted transitions for application: %v, epoch %v (%v): %w",
			application.IApplicationAddress, epoch.Index, epoch.VirtualIndex, err)
	}

	return ic, events, nil
}

// findClaimStagedEventAndSucc scans for a ClaimStaged event for this epoch.
// It returns the first matching event and the next event after it, if any.
//
// The scan matches only app and lastProcessedBlockNumber. It does not require
// the Merkle roots to match. This is intentional: the caller must still see a
// staged event for this epoch even when the event contains different roots.
func (cb *claimerBlockchain) findClaimStagedEventAndSucc(
	ctx context.Context,
	application *model.Application,
	epoch *model.Epoch,
	fromBlock uint64,
	toBlock uint64,
) (
	*iconsensus.IConsensus,
	*iconsensus.IConsensusClaimStaged,
	*iconsensus.IConsensusClaimStaged,
	error,
) {
	ic, err := iconsensus.NewIConsensus(application.IConsensusAddress, cb.client)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("creating IConsensus binding for staged events: %w", err)
	}

	caller, err := iconsensus.NewIConsensusCaller(application.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return nil, nil, nil, err
	}
	oracle := cb.newOracle(application.IApplicationAddress, caller.GetNumberOfStagedClaims)
	events := []*iconsensus.IConsensusClaimStaged{}
	filter := func(
		opts *bind.FilterOpts,
		_ []common.Address,
		appContract []common.Address,
	) (*iconsensus.IConsensusClaimStagedIterator, error) {
		return ic.FilterClaimStaged(opts, appContract)
	}
	onHit := newOnHit(ctx, application.IApplicationAddress, filter, oracle,
		func(it *iconsensus.IConsensusClaimStagedIterator) error {
			event := it.Event
			if err := cb.validateObservedLog(ctx, event.Raw, toBlock); err != nil {
				return err
			}
			if (len(events) > 0) || claimStagedEventMatchesEpoch(application, epoch, event) {
				events = append(events, event)
			}
			return nil
		},
	)

	prevValue, err := priorCounter(ctx, oracle, fromBlock)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("querying number of staged claims before block %d: %w", fromBlock, err)
	}
	_, err = ethutil.FindTransitions(ctx, fromBlock, toBlock, prevValue, oracle, onHit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("walking ClaimStaged transitions for application: %v, epoch %v (%v): %w",
			application.IApplicationAddress, epoch.Index, epoch.VirtualIndex, err)
	}

	switch len(events) {
	case 0:
		return ic, nil, nil, nil
	case 1:
		return ic, events[0], nil, nil
	default:
		return ic, events[0], events[1], nil
	}
}

// findClaimAcceptedEventAndSucc finds the first accept of the epoch and
// the first accept of a later epoch that covers its inputs. It confirms the
// observation head after the scan independently of the epoch's getClaim read.
// The caller compares roots before treating an accept as a matching result.
func (cb *claimerBlockchain) findClaimAcceptedEventAndSucc(
	ctx context.Context,
	application *model.Application,
	epoch *model.Epoch,
	fromBlock uint64,
	toBlock uint64,
) (
	*iconsensus.IConsensus,
	*iconsensus.IConsensusClaimAccepted,
	*iconsensus.IConsensusClaimAccepted,
	error,
) {
	head, err := cb.claimReference(ctx, toBlock)
	if err != nil {
		return nil, nil, nil, err
	}
	ic, err := iconsensus.NewIConsensus(application.IConsensusAddress, cb.client)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("creating IConsensus binding for accepted events: %w", err)
	}

	caller, err := iconsensus.NewIConsensusCaller(application.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return nil, nil, nil, err
	}
	oracle := cb.newOracle(application.IApplicationAddress, caller.GetNumberOfAcceptedClaims)
	lastBlock := new(big.Int).SetUint64(epoch.LastBlock)
	var current, covering *iconsensus.IConsensusClaimAccepted
	filter := func(
		opts *bind.FilterOpts,
		_ []common.Address,
		appContract []common.Address,
	) (*iconsensus.IConsensusClaimAcceptedIterator, error) {
		return ic.FilterClaimAccepted(opts, appContract)
	}
	onHit := newOnHit(ctx, application.IApplicationAddress, filter, oracle,
		func(it *iconsensus.IConsensusClaimAcceptedIterator) error {
			event := it.Event
			if err := cb.validateObservedLog(ctx, event.Raw, toBlock); err != nil {
				return err
			}
			if event.AppContract != application.IApplicationAddress {
				return txsender.ErrInconclusive
			}
			switch event.LastProcessedBlockNumber.Cmp(lastBlock) {
			case 0:
				if current == nil {
					current = event
				}
			case 1:
				if covering == nil {
					covering = event
				}
			}
			return nil
		},
	)

	prevValue, err := priorCounter(ctx, oracle, fromBlock)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("querying number of accepted claims before block %d: %w", fromBlock, err)
	}
	_, err = ethutil.FindTransitions(ctx, fromBlock, toBlock, prevValue, oracle, onHit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("walking ClaimAccepted transitions for application: %v, epoch %v (%v): %w",
			application.IApplicationAddress, epoch.Index, epoch.VirtualIndex, err)
	}

	if err := errors.Join(cb.checkClaimReference(ctx, head), ctx.Err()); err != nil {
		return nil, nil, nil, err
	}
	return ic, current, covering, nil
}

// A covering accept can refer to a window with no local epoch row.
func (cb *claimerBlockchain) findCoveringAcceptance(ctx context.Context, app *model.Application,
	epoch *model.Epoch, from uint64, at txsender.BlockRef,
) (*repository.CoveringClaimAcceptance, error) {
	_, own, later, err := cb.findClaimAcceptedEventAndSucc(ctx, app, epoch, from, at.Number)
	if err != nil {
		return nil, err
	}
	if err := cb.checkClaimReference(ctx, at); err != nil {
		return nil, err
	}
	event := own
	if event == nil {
		event = later
	}
	if event == nil {
		return nil, nil
	}
	if !event.LastProcessedBlockNumber.IsUint64() {
		return nil, txsender.ErrInconclusive
	}
	return &repository.CoveringClaimAcceptance{
		WindowEnd: event.LastProcessedBlockNumber.Uint64(), EpochEvent: *claimEvent(&event.Raw),
	}, nil
}

// getClaimStatus reads the on-chain Claim record for this app, last processed
// block, and machine root.
//
// The caller passes the tick's configured observation block. That makes all chain
// reads in the same tick use the same block.
func (cb *claimerBlockchain) getClaimStatus(
	ctx context.Context,
	application *model.Application,
	epoch *model.Epoch,
	blockNumber *big.Int,
) (iconsensus.IConsensusClaim, error) {
	var zero iconsensus.IConsensusClaim
	if epoch.MachineHash == nil {
		return zero, fmt.Errorf(
			"epoch %d (%d) has no machine_hash; cannot query getClaim",
			epoch.Index, epoch.VirtualIndex)
	}
	ic, err := iconsensus.NewIConsensusCaller(application.IConsensusAddress, txsender.ProtectedClient{Client: cb.client})
	if err != nil {
		return zero, fmt.Errorf("creating IConsensus caller for getClaim: %w", err)
	}
	opts := cb.callOpts(ctx, blockNumber)
	return ic.GetClaim(opts, application.IApplicationAddress,
		new(big.Int).SetUint64(epoch.LastBlock), *epoch.MachineHash)
}

/* Retrieve the block number for the configured commitment level in ethereum terms,
 * that is: `latest`, `safe`, `finalized`, etc. Which may be many blocks behind. */
func (cb *claimerBlockchain) getDefaultBlockNumber(ctx context.Context) (*big.Int, error) {
	if cb.fault != nil {
		return nil, cb.fault
	}
	var nr int64
	switch cb.defaultBlock {
	case model.DefaultBlock_Pending:
		nr = rpc.PendingBlockNumber.Int64()
	case model.DefaultBlock_Latest:
		nr = rpc.LatestBlockNumber.Int64()
	case model.DefaultBlock_Finalized:
		nr = rpc.FinalizedBlockNumber.Int64()
	case model.DefaultBlock_Safe:
		nr = rpc.SafeBlockNumber.Int64()
	default:
		return nil, fmt.Errorf("default block '%v' not supported", cb.defaultBlock)
	}

	hdr, err := cb.client.HeaderByNumber(ctx, big.NewInt(nr))
	if err != nil {
		return nil, fmt.Errorf("fetching header for block %v: %w", nr, err)
	}
	if hdr == nil || hdr.Number == nil || !hdr.Number.IsUint64() {
		return nil, fmt.Errorf("returned header for block %v is invalid", nr)
	}
	candidate := txsender.BlockRef{Number: hdr.Number.Uint64(), Hash: hdr.Hash()}
	canonical, err := cb.backend.Canonical(ctx, candidate)
	if err != nil {
		return nil, err
	}
	if !canonical {
		return nil, txsender.ErrInconclusive
	}
	if cb.observed.Hash != (common.Hash{}) && cb.defaultBlock == model.DefaultBlock_Finalized {
		if hdr.Number.Uint64() < cb.observed.Number {
			return nil, txsender.ErrInconclusive
		}
		savedHeader, err := cb.client.HeaderByNumber(ctx, new(big.Int).SetUint64(cb.observed.Number))
		if err != nil {
			return nil, err
		}
		if savedHeader == nil || savedHeader.Number == nil || savedHeader.Number.Uint64() != cb.observed.Number {
			return nil, txsender.ErrInconclusive
		}
		if savedHeader.Hash() != cb.observed.Hash {
			cb.fault = fmt.Errorf("%w: finalized block %d saved %s now %s",
				txsender.ErrFinality, cb.observed.Number, cb.observed.Hash, savedHeader.Hash())
			return nil, cb.fault
		}
	}
	cb.observed = candidate
	return hdr.Number, nil
}

// Current observations use the exact header selected at the start of Observe.
// The protected adapter requires that hash to remain canonical on this backend.
func (cb *claimerBlockchain) callOpts(ctx context.Context, block *big.Int) *bind.CallOpts {
	if block != nil && block.IsUint64() && block.Uint64() == cb.observed.Number && cb.observed.Hash != (common.Hash{}) {
		return &bind.CallOpts{Context: ctx, BlockHash: cb.observed.Hash}
	}
	return &bind.CallOpts{Context: ctx, BlockNumber: block}
}

func (cb *claimerBlockchain) validateObservedLog(ctx context.Context, log types.Log, end uint64) error {
	if log.Removed || log.BlockNumber > end || log.BlockHash == (common.Hash{}) {
		return txsender.ErrInconclusive
	}
	canonical, err := cb.backend.Canonical(ctx, txsender.BlockRef{Number: log.BlockNumber, Hash: log.BlockHash})
	if err != nil {
		return err
	}
	if !canonical {
		return txsender.ErrNonCanonical
	}
	return nil
}
