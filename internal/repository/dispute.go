// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

var (
	ErrChildOpeningConflict     = errors.New("verified child opening conflicts with prior computation")
	ErrChildEpochTerminal       = errors.New("child epoch is terminal")
	ErrChildAttemptMarked       = errors.New("child attempt is marked")
	ErrChildAttemptOutdated     = errors.New("child attempt selection is outdated")
	ErrChildAttemptUnconfirmed  = errors.New("child attempt creation is unconfirmed")
	ErrChildChunkConflict       = errors.New("child chunk conflicts with the stored row")
	ErrChildInvalidPrefix       = errors.New("child attempt has an invalid durable chunk sequence")
	ErrChildInvalidRequest      = errors.New("invalid child computation request")
	ErrChildDatabaseUnavailable = errors.New("child attempt database unavailable")
)

// ChildRequestError describes a violation of the caller's repository contract.
type ChildRequestError struct {
	Operation string
	Reason    string
}

func (e *ChildRequestError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrChildInvalidRequest, e.Operation, e.Reason)
}

func (*ChildRequestError) Unwrap() error { return ErrChildInvalidRequest }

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
	ProofSession   uuid.UUID
	Attempt        int32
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
	Index        int32
	Periods      []byte
	SpanRoot     common.Hash
	EndStateHash common.Hash
	Session      uuid.UUID
}

// ValidateChildPrefix checks the stored layout and each chunk's Merkle root.
// It can check an incomplete prefix. A selected attempt must contain at
// least one chunk, because its first write creates the attempt and chunk zero.
func ValidateChildPrefix(ctx context.Context, chunks []ChildPeriodChunk, expectedChunks int32, periodsPerChunk int) error {
	if expectedChunks <= 0 || periodsPerChunk <= 0 || periodsPerChunk&(periodsPerChunk-1) != 0 {
		return &ChildRequestError{Operation: "validate child prefix", Reason: "invalid chunk geometry"}
	}
	if len(chunks) == 0 || len(chunks) > int(expectedChunks) {
		return fmt.Errorf("durable chunk count %d outside [1,%d]: %w", len(chunks), expectedChunks, ErrChildInvalidPrefix)
	}
	for index, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if int(chunk.Index) != index || len(chunk.Periods)%common.HashLength != 0 ||
			len(chunk.Periods)/common.HashLength != periodsPerChunk {
			return fmt.Errorf("durable chunk %d has invalid index or width: %w", index, ErrChildInvalidPrefix)
		}
		var builder merkle.StreamingBuilder
		for offset := 0; offset < len(chunk.Periods); {
			hash := common.Hash(chunk.Periods[offset : offset+common.HashLength])
			end := offset + common.HashLength
			repeat := uint64(1)
			for end < len(chunk.Periods) && common.Hash(chunk.Periods[end:end+common.HashLength]) == hash {
				end += common.HashLength
				repeat++
			}
			if err := builder.AppendRepeated(merkle.OpaqueTree(hash, uint32(model.Log2MaxUarchCyclesPerMCycle)), repeat); err != nil {
				return fmt.Errorf("rebuild root of child chunk %d: %w", index, err)
			}
			offset = end
		}
		span, err := builder.Build()
		if err != nil {
			return fmt.Errorf("rebuild root of child chunk %d: %w", index, err)
		}
		if span.RootHash != chunk.SpanRoot {
			return fmt.Errorf("durable chunk %d has span root %s, expected %s: %w",
				index, span.RootHash, chunk.SpanRoot, ErrChildInvalidPrefix)
		}
	}
	return nil
}

type ChildCollection struct {
	Opening      ChildOpening
	Chunks       []ChildPeriodChunk
	Sessions     []ChildSession
	JoinProof    ChildJoinProof
	ProofSession ChildSession
}

type ChildFacts struct {
	InitialHash    common.Hash
	FinalStateHash common.Hash
}

// ChildSession identifies a private machine. Reuse its ID for retries whose
// commit is unconfirmed. Runtime evidence does not authorize a write or resume.
type ChildSession struct {
	ID      uuid.UUID
	Runtime ChildRuntimeEvidence
}

type ChildAttemptCheck string

const (
	ChildCheckNone           ChildAttemptCheck = "NONE"
	ChildCheckInitial        ChildAttemptCheck = "INITIAL"
	ChildCheckPosition       ChildAttemptCheck = "POSITION"
	ChildCheckSplice         ChildAttemptCheck = "SPLICE"
	ChildCheckFinal          ChildAttemptCheck = "FINAL"
	ChildCheckLastPeriodRoot ChildAttemptCheck = "LAST_PERIOD_ROOT"
	ChildCheckLastLeaf       ChildAttemptCheck = "LAST_LEAF"
	ChildCheckChunkConflict  ChildAttemptCheck = "CHUNK_CONFLICT"
	ChildCheckInvalidPrefix  ChildAttemptCheck = "INVALID_PREFIX"
)

type ChildAttempt struct {
	Number           int32
	FailedCheck      ChildAttemptCheck
	FailedSession    uuid.UUID
	Chunks           []ChildPeriodChunk
	LastChunkRuntime ChildRuntimeEvidence // Producer of the last returned chunk.
}

// ChildAttemptSnapshot is one committed view. An opening, including one with
// different facts, takes priority over an incremental attempt for those facts.
type ChildAttemptSnapshot struct {
	Opening *ChildOpening
	Attempt *ChildAttempt
}

type DisputeComputationRepository interface {
	// GetChildOpening reads the header without loading its period data.
	GetChildOpening(ctx context.Context, key ChildOpeningKey) (*ChildOpening, error)
	// GetChildCollection reads the epoch status, header and chunks from one snapshot.
	// An existing header can have missing chunks. Sessions are not loaded.
	// A terminal epoch gives ErrChildEpochTerminal.
	GetChildCollection(ctx context.Context, key ChildOpeningKey) (*ChildCollection, error)
	// StoreChildCollection writes the header and all chunks in one transaction.
	// The first stored header and chunks remain in place across identical retries and conflicts.
	// A terminal epoch gives ErrChildEpochTerminal, including on retry.
	StoreChildCollection(ctx context.Context, key ChildOpeningKey, collection ChildCollection) error
}

// ChildAttemptRepository persists incremental computation before its opening.
// Workers select the attempt again when a new job starts. A read never
// authorizes a later write. A ChildRequestError requires a caller fix. It
// must never cause a durable mark. ErrChildInvalidPrefix means the stored
// prefix itself failed validation. ErrChildDatabaseUnavailable identifies a
// retryable connection, transaction, or resource failure. Errors retain their
// cause. ErrChildOpeningConflict in an attempt write
// means an opening already exists for the key, including an identical opening
// published by that attempt. A canceled or timed-out client call can leave a
// transaction in flight. Read again before treating an uncertain result as final.
type ChildAttemptRepository interface {
	// GetChildAttempt reads the epoch, opening, attempt and prefix in one
	// snapshot. A marked attempt reports metadata only. A structurally invalid
	// prefix returns the selected attempt with ErrChildInvalidPrefix.
	GetChildAttempt(ctx context.Context, key ChildOpeningKey, facts ChildFacts) (ChildAttemptSnapshot, error)

	// StoreChildProgress confirms a contiguous range in one transaction. Under
	// the attempt lock, reject a hole in the durable prefix or a range that
	// begins after its first missing index. Compare every overlapped chunk by
	// bytes, span root and end hash. Insert only the remaining suffix, below
	// expectedChunks. An empty range records a session of a known attempt.
	//
	// At attempt zero, a new range starts at zero. Create the attempt, session
	// and first range together. An existing attempt for those facts can resolve
	// attempt zero only if it already recorded this session. Return
	// ErrChildAttemptOutdated for a different session so the caller reads again.
	//
	// Success returns the attempt number. A confirmed divergent overlap returns
	// that number and ErrChildChunkConflict after committing its mark, without
	// appending any part of the range. ErrChildAttemptMarked includes the
	// attempt number. A different session resolving attempt zero must end its
	// replay and let a new job select and check the stored prefix.
	StoreChildProgress(ctx context.Context, key ChildOpeningKey, facts ChildFacts, attempt int32,
		session ChildSession, chunks []ChildPeriodChunk, expectedChunks int32) (int32, error)

	// MarkChildAttemptFailed keeps the first verified failure. A nil session is
	// permitted only for a structurally invalid prefix. At attempt zero,
	// resolve only the same session and return ErrChildAttemptUnconfirmed if
	// no committed attempt is visible. Recheck INVALID_PREFIX under the
	// attempt lock against expectedChunks and periodsPerChunk. Other checks
	// can pass zero for periodsPerChunk. A FINAL mark requires an incomplete prefix of
	// expectedChunks. It cannot mark a complete or accepted attempt. Success
	// returns the attempt number and the first durably recorded failure.
	MarkChildAttemptFailed(ctx context.Context, key ChildOpeningKey, facts ChildFacts, attempt int32,
		session *ChildSession, check ChildAttemptCheck, expectedChunks int32, periodsPerChunk int) (int32, ChildAttemptCheck, error)

	// CloseChildAttempt publishes the opening and join proof for a verified attempt with
	// exact facts and a dense prefix of expectedChunks. It preserves its chunks
	// and returns the durable opening, including its runtime and attempt.
	CloseChildAttempt(ctx context.Context, key ChildOpeningKey, opening ChildOpening, expectedChunks int32,
		proof ChildJoinProof, proofSession ChildSession) (ChildOpening, error)

	// StoreChildContinuousCollection writes a verified continuous collection and
	// its opening together. It returns the durable opening, including the
	// winning attempt and runtime on an identical retry.
	StoreChildContinuousCollection(ctx context.Context, key ChildOpeningKey, collection ChildCollection) (ChildOpening, error)
}
