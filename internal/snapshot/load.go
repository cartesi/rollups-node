// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
)

var (
	ErrNoBoundary       = errors.New("no saved snapshot in the requested range")
	ErrReleased         = errors.New("snapshot reference was released during load")
	ErrMissingDirectory = errors.New("snapshot directory is missing")
)

// Loader opens private snapshots from a read-only filesystem and repository.
type Loader struct {
	reader    repository.SnapshotReader
	directory string
	logger    *slog.Logger
}

func NewLoader(reader repository.SnapshotReader, directory string, logger *slog.Logger) *Loader {
	return &Loader{reader: reader, directory: directory, logger: logger}
}

// LoadNearest opens the nearest registered boundary in [minimum, target].
// The caller owns the machine and can replay from the returned position.
func (l *Loader) LoadNearest(
	ctx context.Context, app *model.Application, purpose string, minimum, target uint64,
) (machine.Machine, uint64, error) {
	for minimum <= target && target != 0 {
		ref, err := l.reader.SnapshotAtOrBefore(ctx, app.ID, minimum, target)
		if err != nil {
			return nil, 0, fmt.Errorf("read snapshot catalog: %w", err)
		}
		if ref == nil {
			break
		}
		if ref.Position < max(1, minimum) || ref.Position > target {
			return nil, 0, fmt.Errorf("catalog returned snapshot position %d outside [%d, %d]", ref.Position, minimum, target)
		}
		runtime, err := l.loadReference(ctx, app, purpose, *ref)
		if errors.Is(err, ErrMissingDirectory) {
			target = ref.Position - 1
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		l.logger.Info("Loaded verified snapshot boundary", "application", app.Name, "address", app.IApplicationAddress,
			"position", ref.Position, "purpose", purpose)
		return runtime, ref.Position, nil
	}
	return nil, 0, ErrNoBoundary
}

func (l *Loader) loadReference(
	ctx context.Context, app *model.Application, purpose string, reference repository.SnapshotReference,
) (machine.Machine, error) {
	databaseID, err := l.reader.SnapshotDatabaseID(ctx)
	if err != nil {
		return nil, fmt.Errorf("read snapshot database identity: %w", err)
	}
	area, err := OpenArea(l.directory, databaseID, app, false)
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("%w: %w", ErrMissingDirectory, err)
	}
	var runtime machine.Machine
	var image string
	if err == nil {
		defer area.Close()
		image, err = area.Image(reference.Position, reference.URI)
		if err == nil {
			runtime, err = OpenVerified(ctx, l.logger, app, image, reference.MachineHash)
		}
	}
	if err == nil {
		return runtime, nil
	}
	if ctx.Err() != nil || errors.Is(err, machine.ErrOrphanServer) {
		return nil, errors.Join(ctx.Err(), err)
	}

	// The archive can disappear during loading, after its URI was selected.
	// Recheck before classifying the file error or falling back to an older image.
	current, readErr := l.reader.SnapshotAtOrBefore(ctx, app.ID, reference.Position, reference.Position)
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	if readErr != nil {
		return nil, fmt.Errorf("recheck snapshot catalog: %w", readErr)
	}
	if current == nil || *current != reference {
		return nil, fmt.Errorf("%w: application %s at position %d", ErrReleased, app.Name, reference.Position)
	}
	logger := l.logger.With("application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", reference.EpochIndex, "position", reference.Position, "snapshot_uri", reference.URI,
		"path", image, "purpose", purpose, "expected_machine_root", reference.MachineHash)
	var mismatch *machine.SnapshotRootMismatch
	switch {
	case errors.As(err, &mismatch):
		logger.Error("Snapshot machine root differs from its registered root", "observed_machine_root", common.Hash(mismatch.Observed),
			"action", "restore a verified image or reconstruct the application from its canonical inputs", "error", err)
	case errors.Is(err, ErrMissingDirectory):
		logger.Error("Registered snapshot directory is missing", "action", "try an earlier saved boundary", "error", err)
	default:
		logger.Error("Could not open registered snapshot", "action", "defer load", "error", err)
	}
	return nil, fmt.Errorf("load snapshot for epoch %d position %d from %q: %w", reference.EpochIndex, reference.Position, image, err)
}

func OpenVerified(
	ctx context.Context, logger *slog.Logger, app *model.Application, path string, expected common.Hash,
) (machine.Machine, error) {
	config := machine.DefaultConfig(path)
	config.ExecutionParameters = app.ExecutionParameters
	config.RequirePrtMachineIdentity = app.IsDaveConsensus()
	config.ExpectedSnapshotRoot = new([32]byte(expected))
	return machine.Load(ctx, logger, config)
}
