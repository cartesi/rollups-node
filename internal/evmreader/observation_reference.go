// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

import (
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func blockCallOpts(ctx context.Context, number uint64, hash common.Hash) *bind.CallOpts {
	return &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(number), BlockHash: hash}
}

func (r *Service) observationBlockHash(ctx context.Context, block uint64) (common.Hash, error) {
	header, err := r.client.HeaderByNumber(ctx, new(big.Int).SetUint64(block))
	if err != nil {
		return common.Hash{}, fmt.Errorf("reading observation header at block %d: %w", block, err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != block {
		return common.Hash{}, fmt.Errorf("%w: invalid observation header at block %d", errInconclusiveEpochView, block)
	}
	return header.Hash(), nil
}

func (r *Service) requireObservationBlock(ctx context.Context, block uint64, expected common.Hash) error {
	hash, err := r.observationBlockHash(ctx, block)
	if err != nil {
		return err
	}
	if hash != expected {
		return fmt.Errorf("%w: observation block %d changed from %s to %s", errInconclusiveEpochView, block, expected, hash)
	}
	return nil
}

func (r *Service) requireSelectedObservationHead(ctx context.Context, selected *types.Header) error {
	if selected == nil {
		return nil
	}
	return r.requireObservationBlock(ctx, selected.Number.Uint64(), selected.Hash())
}
