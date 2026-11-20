// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

func TestReleaseVerificationCancellationLogging(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered bool
		ctxErr     error
	}{
		{"shutdown during verification", true, context.Canceled},
		{"shutdown with no replacement", false, context.Canceled},
		{"different machine root", true, nil},
		{"no registered replacement", false, nil},
		{"verification deadline", true, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			app := &model.Application{ID: 1, Name: "retention", ExecutionParameters: machine.DefaultConfig("").ExecutionParameters}
			area, err := OpenArea(dir, testDatabaseID, app, true)
			require.NoError(t, err)
			defer area.Close()

			ref := repository.SnapshotReference{
				SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: area.URI(2)},
				EpochIndex:       1,
				MachineHash:      machine.Hash{1},
			}
			catalog := &retentionCatalog{accepted: ref}
			if tc.registered {
				source := yieldingSnapshotMachine(t)
				observed, err := source.GetRootHash()
				require.NoError(t, err)
				require.NotEqual(t, machine.Hash(ref.MachineHash), observed)
				_, err = area.Publish(t.Context(), ref.Position,
					func(_ context.Context, path string) error { return source.Store(path) },
					func(context.Context, string) error { return nil })
				require.NoError(t, err)
				catalog.references = map[uint64]repository.SnapshotReference{ref.Position: ref}
			}

			ctx := t.Context()
			switch tc.ctxErr {
			case context.Canceled:
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case context.DeadlineExceeded:
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Time{})
				defer cancel()
			}
			var logs bytes.Buffer
			writer := NewWriter(catalog, dir, slog.New(slog.NewTextHandler(&logs, nil)))

			err = writer.Release(ctx, app)
			switch {
			case tc.ctxErr == context.Canceled:
				require.NotContains(t, logs.String(), "level=ERROR")
				require.ErrorIs(t, err, context.Canceled)
			case tc.registered:
				require.NoError(t, err)
				require.Contains(t, logs.String(), "level=ERROR msg=\"Accepted epoch snapshot could not be verified\"")
			default:
				require.NoError(t, err)
				require.Contains(t, logs.String(), "level=ERROR msg=\"Accepted epoch has no matching registered snapshot\"")
			}
			require.Zero(t, catalog.releases)
		})
	}
}
