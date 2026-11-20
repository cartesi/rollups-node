// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

// endedOperation gives reconcile a context that has ended, as the repository
// does when the operation deadline passes during the scan. Prepare uses no
// other catalog method.
type endedOperation struct {
	repository.SnapshotRepository
}

func (endedOperation) SnapshotDatabaseID(context.Context) (string, error) { return testDatabaseID, nil }

func (endedOperation) WithSnapshotReferences(
	ctx context.Context, _ int64, reconcile func(context.Context, map[uint64]string) error,
) error {
	ended, cancel := context.WithTimeout(ctx, 0)
	defer cancel()
	return reconcile(ended, nil)
}

func TestPrepareStopsTheScanWhenTheOperationEnds(t *testing.T) {
	directory := t.TempDir()
	app := &model.Application{ID: 9, Name: "prepared"}
	area, err := OpenArea(directory, testDatabaseID, app, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, area.Close()) })
	require.NoError(t, area.root.Mkdir("2", 0o750)) // The catalog has no reference to it.

	writer := NewWriter(endedOperation{}, directory, slog.New(slog.NewTextHandler(io.Discard, nil)))
	err = writer.Prepare(t.Context(), app)
	require.ErrorIs(t, err, context.DeadlineExceeded, "the scan must use the operation context, not the caller context")
	require.DirExists(t, filepath.Join(area.root.Name(), "2"), "the scan must not set aside an entry after the operation ends")
}
