// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"fmt"
	"log/slog"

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
}

func NewWriter(repo repository.SnapshotRepository, directory string, logger *slog.Logger) *Writer {
	return &Writer{directory: directory, repository: repo, logger: logger,
		prepared: make(map[int64]struct{})}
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
