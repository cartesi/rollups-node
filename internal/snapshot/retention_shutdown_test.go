// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

// cancelAtLoadDeadline cancels when a verified load derives its load deadline,
// just before it rebuilds the image hash. The load then returns the same
// cancellation as for a shutdown during the rebuild.
type cancelAtLoadDeadline struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelAtLoadDeadline) Deadline() (time.Time, bool) {
	c.cancel()
	return c.Context.Deadline()
}

func TestReleaseVerificationCancellationLogging(t *testing.T) {
	const (
		published = "published"
		missing   = "registered without a directory"

		before       = "canceled before release"
		whileHashing = "canceled while hashing"
		expired      = "deadline expired"
	)
	for _, tc := range []struct {
		name     string
		image    string // The replacement image, or "" when no replacement is registered.
		stop     string // How the context ends, or "" when it stays active.
		cause    error  // A failure that the returned error keeps with the cancellation.
		errorLog string // The ERROR message when Release reports the failure itself.
	}{
		{name: "shutdown during verification", image: published, stop: before},
		{name: "shutdown while hashing the image", image: published, stop: whileHashing},
		{name: "missing image during shutdown", image: missing, stop: before, cause: ErrMissingDirectory},
		{name: "shutdown with no replacement", stop: before},
		{name: "different machine root", image: published, errorLog: "Accepted epoch snapshot could not be verified"},
		{name: "no registered replacement", errorLog: "Accepted epoch has no matching registered snapshot"},
		{name: "verification deadline", image: published, stop: expired, errorLog: "Accepted epoch snapshot could not be verified"},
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
			if tc.image == published {
				source := yieldingSnapshotMachine(t)
				observed, err := source.GetRootHash()
				require.NoError(t, err)
				require.NotEqual(t, machine.Hash(ref.MachineHash), observed)
				_, err = area.Publish(t.Context(), ref.Position,
					func(_ context.Context, path string) error { return source.Store(path) },
					func(context.Context, string) error { return nil })
				require.NoError(t, err)
			}
			if tc.image != "" {
				catalog.references = map[uint64]repository.SnapshotReference{ref.Position: ref}
			}

			ctx := t.Context()
			switch tc.stop {
			case before:
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case whileHashing:
				inner, cancel := context.WithCancel(ctx)
				defer cancel()
				ctx = cancelAtLoadDeadline{Context: inner, cancel: cancel}
			case expired:
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Time{})
				defer cancel()
			}
			var logs bytes.Buffer
			writer := NewWriter(catalog, dir, slog.New(slog.NewTextHandler(&logs, nil)))

			err = writer.Release(ctx, app)
			switch {
			case tc.errorLog != "":
				require.NoError(t, err)
				require.Contains(t, logs.String(), "level=ERROR msg=\""+tc.errorLog+"\"")
			case tc.cause != nil:
				// The Advancer tick logs this error because it has a cause other than the cancellation.
				require.ErrorIs(t, err, tc.cause, "shutdown must not hide a verification failure")
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, errutil.IsOnlyCancellation(err))
				require.NotContains(t, logs.String(), "level=ERROR")
			default:
				require.True(t, errutil.IsOnlyCancellation(err), "a shutdown alone must stay quiet: %v", err)
				require.NotContains(t, logs.String(), "level=ERROR")
			}
			require.Zero(t, catalog.releases)
		})
	}
}
