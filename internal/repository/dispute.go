// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	ErrChildOpeningConflict = errors.New("verified child opening conflicts with prior computation")
	ErrChildEpochTerminal   = errors.New("child epoch is terminal")
)

// PRTDisputeLoss is a loss in a covered tournament interval.
type PRTDisputeLoss struct {
	Epoch, Level, Block      uint64
	Root, Tournament         common.Address
	Match, Commitment        common.Hash
	Transaction              common.Hash
	LogIndex                 uint64
	Reason                   model.MatchDeletionReason
	RootStanding             model.TournamentStandingState
	Accepted                 bool
	RootStart, RootAllowance uint64
	EqualRootCompetes        bool
}

// ChildOpeningKey identifies local computation for one position in a canonical
// two-level tournament. The caller must verify each tournament's own evidence.
type ChildOpeningKey struct {
	ApplicationID int64
	EpochIndex    uint64
	BaseCycle     model.Uint256
}

// ChildRuntimeEvidence records the runtime that supplied the period roots.
// An unavailable value is nil.
type ChildRuntimeEvidence struct {
	ServerSHA256   *common.Hash
	PristineHash   *common.Hash
	LibraryVersion *uint64
}

type ChildOpening struct {
	Root           common.Hash
	Left           common.Hash
	Right          common.Hash
	InitialHash    common.Hash
	FinalStateHash common.Hash
	Runtime        ChildRuntimeEvidence
}

func (o ChildOpening) Valid() bool {
	return o.Root != (common.Hash{}) && crypto.Keccak256Hash(o.Left[:], o.Right[:]) == o.Root
}

type ChildPeriodChunk struct {
	Index    int32
	Periods  []byte
	SpanRoot common.Hash
}

type ChildCollection struct {
	Opening ChildOpening
	Chunks  []ChildPeriodChunk
}

type DisputeComputationRepository interface {
	// GetChildOpening reads the header without loading its period data.
	GetChildOpening(ctx context.Context, key ChildOpeningKey) (*ChildOpening, error)
	// GetChildCollection reads the epoch status, header and chunks from one snapshot.
	// An existing header can have missing chunks. A terminal epoch gives ErrChildEpochTerminal.
	GetChildCollection(ctx context.Context, key ChildOpeningKey) (*ChildCollection, error)
	// StoreChildCollection writes the header and all chunks in one transaction.
	// The first stored header and chunks remain in place across identical retries and conflicts.
	// A terminal epoch gives ErrChildEpochTerminal, including on retry.
	StoreChildCollection(ctx context.Context, key ChildOpeningKey, collection ChildCollection) error
}
