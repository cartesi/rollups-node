// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

var (
	ErrChildAttemptMetadataMissing = errors.New("child attempt metadata is missing")
	ErrChildArtifactTransport      = errors.New("child artifact INSERT did not return the expected key and digest")
	ErrChildCommitUncertain        = errors.New("child transaction COMMIT was not confirmed")
)

type ChildAttemptMetadataMissingError struct {
	Key      ChildOpeningKey
	Attempts []int32
}

func (e *ChildAttemptMetadataMissingError) Error() string {
	return fmt.Sprintf("%s for application %d epoch %d base cycle %s: attempts %v",
		ErrChildAttemptMetadataMissing, e.Key.ApplicationID, e.Key.EpochIndex, e.Key.BaseCycle.ToBig(), e.Attempts)
}

func (*ChildAttemptMetadataMissingError) Unwrap() error { return ErrChildAttemptMetadataMissing }

// ChildJoinProof contains the siblings within the last period, in leaf-to-root order.
type ChildJoinProof [model.Log2MaxUarchCyclesPerMCycle]common.Hash

type PublishedChildQuery struct {
	JoinProof       bool
	JoinProofDigest bool
	Sessions        bool

	// ChunkCount is the number of chunk positions in the checked child layout.
	// With a count, diagnose a chunk read failure position by position. A zero
	// count returns the relation error with no list of positions.
	ChunkCount int32

	// Inspect can read only the periods the move actually uses. Each fetch is
	// part of this snapshot and is valid only until Inspect returns.
	Inspect func(*PublishedChildSnapshot, func(uint64) ([]byte, error)) error

	// NeedCollectionDigest runs on the read snapshot after its data is loaded.
	// Ask for the inventory only when its collection needs diagnosis.
	NeedCollectionDigest func(*PublishedChildSnapshot) bool
	// ChunkDigests selects invalid chunks with a writer receipt. Run it
	// after Inspect so that the server hashes the same snapshot.
	ChunkDigests func() []int32
	// PeriodDigest selects an invalid period with a writer receipt. A move
	// stops at its first unreadable or invalid period.
	PeriodDigest func() *uint64
}

type PublishedChildSnapshot struct {
	Opening               ChildOpening
	Chunks                []ChildPeriodChunk
	JoinProof             []byte
	JoinProofDigest       []byte
	Sessions              []uuid.UUID
	CollectionDigest      [sha256.Size]byte
	CollectionDigestError error
	ChunkDigests          map[int32][sha256.Size]byte
	ChunkDigestError      error
	PeriodDigest          []byte
	PeriodDigestError     error
}

type ChildChunkReceipt struct {
	Index   int32
	Session uuid.UUID
	Digest  [sha256.Size]byte
}

type ChildPeriodReceipt struct {
	Index  uint64
	Digest [sha256.Size]byte
}

func ChildChunkDigest(chunk ChildPeriodChunk) [sha256.Size]byte {
	digest := sha256.New()
	_, _ = digest.Write(chunk.Periods)
	_, _ = digest.Write(chunk.SpanRoot[:])
	_, _ = digest.Write(chunk.EndStateHash[:])
	_, _ = digest.Write(chunk.Session[:])
	return [sha256.Size]byte(digest.Sum(nil))
}

// ChildArtifactRepository exposes the published rows used by a defense.
// A read does not require the attempt or its sessions for authentication.
// A fill writes only a complete candidate already verified by its caller.
type ChildArtifactRepository interface {
	CheckChildAttemptCreation(ctx context.Context, key ChildOpeningKey) error
	CheckPublishedChildAttempt(ctx context.Context, key ChildOpeningKey, opening ChildOpening) error
	GetPublishedChild(ctx context.Context, key ChildOpeningKey, query PublishedChildQuery) (*PublishedChildSnapshot, error)
	StorePublishedChildChunks(ctx context.Context, key ChildOpeningKey, opening ChildOpening,
		chunks []ChildPeriodChunk, sessions []ChildSession) ([]ChildChunkReceipt, error)
	StoreOpenedChildPeriod(ctx context.Context, key ChildOpeningKey, opening ChildOpening,
		index uint64, payload []byte) (ChildPeriodReceipt, error)
}

// ChildChunkReadError reports incomplete reads without classifying any
// unreadable position as absent. Unchecked lists the rest of the diagnostic
// range if its snapshot could not finish.
type ChildChunkReadError struct {
	Cause     error
	Failed    map[int32]error
	Unchecked []int32
}

func (e *ChildChunkReadError) Error() string {
	return fmt.Sprintf("read published child chunks: %v (%d failed, %d unchecked)", e.Cause, len(e.Failed), len(e.Unchecked))
}

func (e *ChildChunkReadError) Unwrap() error { return e.Cause }
