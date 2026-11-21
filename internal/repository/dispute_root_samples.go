// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"
)

var (
	ErrDisputeArtifactOccupied      = errors.New("dispute artifact position is occupied")
	ErrDisputeArtifactTransport     = errors.New("dispute artifact INSERT returned different data")
	ErrDisputeArtifactEpochTerminal = errors.New("dispute artifact epoch is terminal")
)

type RootSampleKey struct {
	ApplicationID int64
	EpochIndex    uint64
	InputIndex    uint64
	BundleIndex   uint64
}

// DisputeArtifactReceipt identifies bytes checked before COMMIT. A commit
// error can leave the outcome unknown. A new read must resolve it before use.
type DisputeArtifactReceipt struct {
	Digest   [32]byte
	Inserted bool
}

// RootSampleRepository stores one complete height-six sample per entry.
// A nil payload with no error means the key is absent. A failed read
// does not authorize a write.
type RootSampleRepository interface {
	GetRootSample(ctx context.Context, key RootSampleKey) ([]byte, error)
	RootSampleDigest(ctx context.Context, key RootSampleKey) (*[32]byte, error)
	StoreRootSample(ctx context.Context, key RootSampleKey, payload []byte) (DisputeArtifactReceipt, error)
}

// DisputeRelationReadError identifies the relation named by a database read
// error after its current catalog path and filenode have both been checked.
type DisputeRelationReadError struct {
	Name  string
	Kind  string
	Owner string
	Cause error
}

func (e *DisputeRelationReadError) Error() string { return e.Cause.Error() }
func (e *DisputeRelationReadError) Unwrap() error { return e.Cause }
