// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
)

// Writer reconciles and publishes images. The Advancer calls it from its
// serial tick loop, including preparation during machine startup.
type Writer struct {
	directory  string
	databaseID string
	repository repository.SnapshotRepository
	logger     *slog.Logger
	prepared   map[int64]struct{}
	retry      map[int64]retentionRetry
}

type retentionRetry struct {
	reference repository.SnapshotReference
	after     time.Time
}

const retentionRetryInterval = time.Minute

func NewWriter(repo repository.SnapshotRepository, directory string, logger *slog.Logger) *Writer {
	return &Writer{directory: directory, repository: repo, logger: logger,
		prepared: make(map[int64]struct{}), retry: make(map[int64]retentionRetry)}
}

func (w *Writer) openArea(ctx context.Context, app *model.Application, create bool) (*Area, error) {
	if w.databaseID == "" {
		id, err := w.repository.SnapshotDatabaseID(ctx)
		if err != nil {
			return nil, fmt.Errorf("read snapshot database identity: %w", err)
		}
		w.databaseID = id
	}
	return OpenArea(w.directory, w.databaseID, app, create)
}

func (w *Writer) Prepare(ctx context.Context, app *model.Application) error {
	if _, ready := w.prepared[app.ID]; ready {
		return nil
	}
	area, err := w.openArea(ctx, app, true)
	if err != nil {
		return err
	}
	defer area.Close()
	var trash []string
	err = w.repository.WithSnapshotReferences(ctx, app.ID, func(ctx context.Context, references map[uint64]string) error {
		var reconcileErr error
		trash, reconcileErr = area.Reconcile(ctx, references, func(name string) {
			w.logger.Warn("Ignoring unexpected snapshot entry", "application", app.Name, "entry", name)
		})
		return reconcileErr
	})
	if err != nil {
		return fmt.Errorf("reconcile snapshot area for %s: %w", app.Name, err)
	}
	w.prepared[app.ID] = struct{}{}
	w.removeTrash(app, area, trash)
	return nil
}

func (w *Writer) removeTrash(app *model.Application, area *Area, trash []string) {
	for _, name := range trash {
		if err := area.RemoveTrash(name); err != nil {
			w.logger.Warn("Could not remove private snapshot directory", "application", app.Name,
				"address", app.IApplicationAddress, "path", area.root.Name(), "entry", name, "error", err)
		}
	}
}

func (w *Writer) Invalidate(appID int64) {
	delete(w.prepared, appID)
}

func (w *Writer) Publish(
	ctx context.Context, app *model.Application, position uint64, expected common.Hash,
	store func(context.Context, string) error,
) (string, error) {
	if _, ready := w.prepared[app.ID]; !ready {
		return "", fmt.Errorf("snapshot area for %s needs reconciliation before publication", app.Name)
	}
	area, err := w.openArea(ctx, app, false)
	if errors.Is(err, fs.ErrNotExist) {
		w.Invalidate(app.ID)
		if err := w.Prepare(ctx, app); err != nil {
			return "", err
		}
		area, err = w.openArea(ctx, app, false)
	}
	if err != nil {
		return "", err
	}
	defer area.Close()
	uri, err := area.Publish(ctx, position, store, func(ctx context.Context, path string) error {
		return w.verifyArchive(ctx, app, path, expected)
	})
	if err != nil {
		// A rename may have reached its destination before failing to sync.
		w.Invalidate(app.ID)
	}
	return uri, err
}

func (w *Writer) Verify(ctx context.Context, app *model.Application, reference repository.SnapshotReference) error {
	area, err := w.openArea(ctx, app, false)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrMissingDirectory, err)
	}
	if err != nil {
		return err
	}
	defer area.Close()
	path, err := area.Image(reference.Position, reference.URI)
	if err != nil {
		return err
	}
	if err := w.verifyArchive(ctx, app, path, reference.MachineHash); err != nil {
		return fmt.Errorf("verify snapshot %q: %w", path, err)
	}
	return nil
}

func (w *Writer) verifyArchive(ctx context.Context, app *model.Application, path string, expected common.Hash) error {
	runtime, err := OpenVerified(ctx, w.logger, app, path, expected)
	if err != nil {
		return err
	}
	return runtime.Close()
}

func (w *Writer) Release(ctx context.Context, app *model.Application) error {
	reference, err := w.repository.SnapshotReleaseReference(ctx, app.ID)
	if err != nil || reference == nil {
		return err
	}
	if retry, exists := w.retry[app.ID]; exists && retry.reference == *reference && time.Now().Before(retry.after) {
		return nil
	}
	accepted := *reference
	retryLater := func() {
		w.retry[app.ID] = retentionRetry{reference: accepted, after: time.Now().Add(retentionRetryInterval)}
	}
	logger := w.logger.With("application", app.Name, "address", app.IApplicationAddress,
		"epoch_index", reference.EpochIndex, "position", reference.Position, "expected_machine_root", reference.MachineHash)
	replacement, err := w.repository.SnapshotAtOrBefore(ctx, app.ID, reference.Position, reference.Position)
	if err != nil {
		return err
	}
	if replacement == nil || replacement.MachineHash != reference.MachineHash {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		retryLater()
		logger.Error("Accepted epoch has no matching registered snapshot", "action", "keep all snapshots")
		return nil
	}
	reference.URI = replacement.URI
	area, err := w.openArea(ctx, app, false)
	if err != nil {
		retryLater()
		return err
	}
	defer area.Close()
	path, err := area.Image(reference.Position, reference.URI)
	if err == nil {
		err = w.verifyArchive(ctx, app, path, reference.MachineHash)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		retryLater()
		logger.Error("Accepted epoch snapshot could not be verified", "path", path, "snapshot_uri", reference.URI,
			"action", "keep all snapshots", "error", err)
		return nil
	}

	delete(w.retry, app.ID)
	released, err := w.repository.ReleaseSnapshots(ctx, app.ID, *reference)
	switch {
	case errors.Is(err, repository.ErrSnapshotReferenceChanged), errors.Is(err, repository.ErrApplicationNotRunnable):
		// The next pass selects the current accepted epoch again.
		return nil
	case err != nil:
		if errors.Is(err, repository.ErrSnapshotReleaseUncertain) {
			// Re-read the catalog under the application lock before advancing.
			w.Invalidate(app.ID)
		}
		retryLater()
		return err
	}
	var removalErrors []error
	var trash []string
	for _, boundary := range released {
		if boundary.URI != area.URI(boundary.Position) {
			removalErrors = append(removalErrors, fmt.Errorf("unexpected released URI %q", boundary.URI))
			continue
		}
		name, err := area.Retire(boundary.Position)
		if err != nil {
			removalErrors = append(removalErrors, err)
		} else if name != "" {
			trash = append(trash, name)
		}
	}
	w.removeTrash(app, area, trash)
	if len(removalErrors) != 0 {
		w.Invalidate(app.ID)
	}
	return errors.Join(removalErrors...)
}
