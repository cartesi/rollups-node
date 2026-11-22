// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var ErrChildOpeningConflict = errors.New("verified child opening conflicts with prior computation")

// ChildOpeningKey binds local computation to the creation of one child on
// one verified parent path. It does not identify a transaction attempt.
type ChildOpeningKey struct {
	ApplicationID int64
	EpochIndex    uint64
	Tournament    common.Address
	Generation    common.Hash
}

type ChildOpening struct {
	Root  common.Hash
	Left  common.Hash
	Right common.Hash
}

func (o ChildOpening) Valid() bool {
	return o.Root != (common.Hash{}) && crypto.Keccak256Hash(o.Left[:], o.Right[:]) == o.Root
}

type DisputeComputationRepository interface {
	// A conflict can return the original verified opening with the error.
	// The caller can use it for a checked timeout on the existing path.
	GetChildOpening(ctx context.Context, key ChildOpeningKey) (*ChildOpening, error)
	StoreChildOpening(ctx context.Context, key ChildOpeningKey, opening ChildOpening) error
}
