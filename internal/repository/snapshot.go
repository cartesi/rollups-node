// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrSnapshotReferenceChanged = errors.New("snapshot reference changed")
	ErrSnapshotBoundaryRequired = errors.New("epoch requires a registered snapshot boundary")
	ErrSnapshotReleaseUncertain = errors.New("snapshot release commit outcome is unknown")
)

// SnapshotProofRootMismatch reports disagreement with the canonical input or template.
type SnapshotProofRootMismatch struct {
	Position  uint64
	Proof     common.Hash
	Canonical common.Hash
}

func (e *SnapshotProofRootMismatch) Error() string {
	return fmt.Sprintf("epoch proof machine Merkle root %s differs from the canonical machine Merkle root %s at position %d",
		e.Proof, e.Canonical, e.Position)
}

type SnapshotBoundary struct {
	// Position is the index of the next input the image can execute.
	Position uint64
	// URI identifies the verified image. It is empty only for the template.
	URI string
}

type SnapshotReference struct {
	SnapshotBoundary
	EpochIndex  uint64
	MachineHash common.Hash
}

type SnapshotCadence struct {
	EpochStart uint64
	Gap        uint64
	Frozen     bool
}

func (c SnapshotCadence) Due(index uint64) bool {
	return c.Gap > 0 && index >= c.EpochStart && (index-c.EpochStart+1)%c.Gap == 0
}

type SnapshotReader interface {
	SnapshotDatabaseID(ctx context.Context) (string, error)
	SnapshotAtOrBefore(ctx context.Context, appID int64, minimum, target uint64) (*SnapshotReference, error)
}

type SnapshotRepository interface {
	SnapshotReader
	// SnapshotCadence returns ErrApplicationRemoved if the application no longer exists.
	SnapshotCadence(ctx context.Context, appID int64, epochIndex uint64) (SnapshotCadence, error)
	// WithSnapshotReferences calls reconcile while it holds the application
	// lock. reconcile gets the bounded operation context and must stop when
	// that context ends, so that the lock is not held after the deadline.
	WithSnapshotReferences(ctx context.Context, appID int64, reconcile func(context.Context, map[uint64]string) error) error
	SnapshotReleaseReference(ctx context.Context, appID int64) (*SnapshotReference, error)
	ReleaseSnapshots(ctx context.Context, appID int64, reference SnapshotReference) ([]SnapshotBoundary, error)
}
