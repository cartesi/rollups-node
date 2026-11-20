// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

type cancelAfterCatalogRead struct {
	catalogStub
	cancel context.CancelFunc
}

func (c *cancelAfterCatalogRead) SnapshotAtOrBefore(
	ctx context.Context, id int64, minimum, target uint64,
) (*repository.SnapshotReference, error) {
	ref, err := c.catalogStub.SnapshotAtOrBefore(ctx, id, minimum, target)
	c.cancel()
	return ref, err
}

func TestSnapshotLoadRecheckCancellationLogging(t *testing.T) {
	const shutdownAfterRecheck = "shutdown after recheck"
	for _, name := range []string{shutdownAfterRecheck, "missing image"} {
		t.Run(name, func(t *testing.T) {
			app := &model.Application{ID: 1, Name: "loading"}
			dir := t.TempDir()
			area, err := OpenArea(dir, testDatabaseID, app, true)
			require.NoError(t, err)
			defer area.Close()
			ref := repository.SnapshotReference{SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: area.URI(2)}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			catalog := &catalogStub{references: map[uint64]repository.SnapshotReference{ref.Position: ref}}
			var reader repository.SnapshotReader = catalog
			if name == shutdownAfterRecheck {
				reader = &cancelAfterCatalogRead{catalogStub: *catalog, cancel: cancel}
			}
			var logs bytes.Buffer
			loader := NewLoader(reader, dir, slog.New(slog.NewTextHandler(&logs, nil)))

			_, err = loader.loadReference(ctx, app, "advance", ref)
			if name == shutdownAfterRecheck {
				require.NotContains(t, logs.String(), "level=ERROR")
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.Contains(t, logs.String(), "level=ERROR msg=\"Registered snapshot directory is missing\"")
				require.ErrorIs(t, err, ErrMissingDirectory)
			}
		})
	}
}
