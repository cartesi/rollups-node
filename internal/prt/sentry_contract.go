// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math/big"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

// sentryDaveConsensus adds the reads for declarations and historical slot diagnostics.
type sentryDaveConsensus interface {
	DaveConsensusAdapter
	SentryID(ctx context.Context, signer common.Address, head txsender.BlockRef) (*big.Int, error)
	SentryClaimed(ctx context.Context, epoch uint64, slot *big.Int, head txsender.BlockRef) (bool, error)
	SentryRoster(ctx context.Context, head txsender.BlockRef) (count *big.Int, manager common.Address, err error)
	ClaimStagingPeriod(ctx context.Context, head txsender.BlockRef) (*big.Int, error)
}

var _ sentryDaveConsensus = (*DaveConsensusAdapterImpl)(nil)

func sentryCallOpts(ctx context.Context, head txsender.BlockRef) (*bind.CallOpts, error) {
	if head.Hash == (common.Hash{}) {
		return nil, fmt.Errorf("sentry read requires an explicit block hash: %w", txsender.ErrInconclusive)
	}
	return &bind.CallOpts{Context: ctx, BlockHash: head.Hash}, nil
}

func (a *DaveConsensusAdapterImpl) SentryID(ctx context.Context, signer common.Address, head txsender.BlockRef) (*big.Int, error) {
	opts, err := sentryCallOpts(ctx, head)
	if err != nil {
		return nil, err
	}
	slot, err := a.consensus.GetSentryId(opts, signer)
	if err != nil {
		return nil, fmt.Errorf("reading Dave sentry ID: %w", err)
	}
	return slot, nil
}

func (a *DaveConsensusAdapterImpl) SentryClaimed(ctx context.Context, epoch uint64, slot *big.Int, head txsender.BlockRef) (bool, error) {
	opts, err := sentryCallOpts(ctx, head)
	if err != nil {
		return false, err
	}
	claimed, err := a.consensus.HasSentryClaimedInEpoch(opts, new(big.Int).SetUint64(epoch), slot)
	if err != nil {
		return false, fmt.Errorf("reading Dave sentry slot use: %w", err)
	}
	return claimed, nil
}

func (a *DaveConsensusAdapterImpl) SentryRoster(ctx context.Context, head txsender.BlockRef) (*big.Int, common.Address, error) {
	opts, err := sentryCallOpts(ctx, head)
	if err != nil {
		return nil, common.Address{}, err
	}
	count, err := a.consensus.GetNumberOfSentries(opts)
	if err != nil {
		return nil, common.Address{}, fmt.Errorf("reading Dave sentry count: %w", err)
	}
	manager, err := a.consensus.GetSentryManager(opts)
	if err != nil {
		return nil, common.Address{}, fmt.Errorf("reading Dave sentry manager: %w", err)
	}
	return count, manager, nil
}

func (a *DaveConsensusAdapterImpl) ClaimStagingPeriod(ctx context.Context, head txsender.BlockRef) (*big.Int, error) {
	opts, err := sentryCallOpts(ctx, head)
	if err != nil {
		return nil, err
	}
	period, err := a.consensus.GetClaimStagingPeriod(opts)
	if err != nil {
		return nil, fmt.Errorf("reading Dave claim staging period: %w", err)
	}
	return period, nil
}

func packSentryClaim(epoch uint64, machineHash common.Hash) ([]byte, error) {
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("reading Dave ABI: %w", err)
	}
	return contract.Pack("submitSentryClaim", new(big.Int).SetUint64(epoch), machineHash)
}
