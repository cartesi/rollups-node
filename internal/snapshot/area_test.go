// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const testDatabaseID = "f3b9bea6-3e74-47e9-a9dd-4607dc22b56e"

func TestPublishDoesNotReplaceOccupiedPosition(t *testing.T) {
	app := &model.Application{ID: 7, IApplicationAddress: common.HexToAddress("0xdd")}
	a, err := OpenArea(t.TempDir(), testDatabaseID, app, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })

	machine, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, machine.Destroy()); machine.Delete() })
	store := func(_ context.Context, path string) error { return machine.Store(path) }
	verify := func(_ context.Context, path string) error {
		_, err := os.Stat(filepath.Join(path, "config.json")) //nolint:gosec // The test writer owns this directory.
		return err
	}

	uri, err := a.Publish(t.Context(), 8, store, verify)
	require.NoError(t, err)
	require.Equal(t, "boundaries/"+testDatabaseID+"/7-"+app.IApplicationAddress.Hex()+"/8", uri)
	_, err = a.Image(8, uri)
	require.NoError(t, err)
	require.NoError(t, a.root.Mkdir("9", 0o750))
	_, err = a.Publish(t.Context(), 9, store, verify)
	require.ErrorIs(t, err, fs.ErrExist)
	info, err := a.root.Stat("9")
	require.NoError(t, err)
	require.True(t, info.IsDir())
	_, err = a.root.Stat("9/config.json")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestReconcilePreservesReferencesAndUnknownEntries(t *testing.T) {
	a, err := OpenArea(t.TempDir(), testDatabaseID, &model.Application{ID: 7}, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	outside := t.TempDir()
	require.NoError(t, a.root.Symlink(outside, "3"))
	for _, name := range []string{"2", "4", "invalid", "temp-ZMWJP5OQWUTUXRRD2UMQCBGECZ"} {
		require.NoError(t, a.root.Mkdir(name, 0o750))
	}

	var ignored []string
	trash, err := a.Reconcile(t.Context(), map[uint64]string{4: a.URI(4)}, func(name string) {
		ignored = append(ignored, name)
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"3", "invalid"}, ignored)
	require.Len(t, trash, 2)
	for _, dir := range trash {
		require.NoError(t, a.RemoveTrash(dir))
	}
	_, err = a.root.Stat("4")
	require.NoError(t, err)
	_, err = a.Image(2, a.URI(2))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = a.Image(3, a.URI(3))
	require.ErrorContains(t, err, "is not a directory")
	require.DirExists(t, outside)
}

func TestPublicationVerificationReturnsShutdownCancellation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		shutdown    bool
		verifierErr error
	}{
		{"canceled verifier", true, errors.New("could not load the machine: context canceled")},
		{"reconstruction deadline", false, context.DeadlineExceeded},
		{"verification failure", false, errors.New("cannot verify stored hash tree")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := OpenArea(t.TempDir(), testDatabaseID, &model.Application{ID: 7}, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, a.Close()) })
			source := yieldingSnapshotMachine(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.verifierErr == context.DeadlineExceeded {
				var finish context.CancelFunc
				ctx, finish = context.WithDeadline(ctx, time.Time{})
				defer finish()
			}

			uri, err := a.Publish(ctx, 1,
				func(_ context.Context, path string) error { return source.Store(path) },
				func(context.Context, string) error {
					if tc.shutdown {
						cancel()
					}
					return tc.verifierErr
				})
			if tc.shutdown {
				require.Equal(t, context.Canceled, err, "the advancer tick must see only shutdown cancellation")
			} else {
				require.ErrorIs(t, err, tc.verifierErr)
			}
			require.Empty(t, uri)
		})
	}
}

func TestReconcileStopsBetweenEntriesWhenTheContextEnds(t *testing.T) {
	a, err := OpenArea(t.TempDir(), testDatabaseID, &model.Application{ID: 7}, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	// A complete scan sets aside each directory, because the catalog has no
	// reference, and reports each file.
	for _, name := range []string{"2", "3", "5", "temp-ZMWJP5OQWUTUXRRD2UMQCBGECZ"} {
		require.NoError(t, a.root.Mkdir(name, 0o750))
	}
	for _, name := range []string{"note-a", "note-b"} {
		require.NoError(t, a.root.WriteFile(name, nil, 0o600))
	}
	entries := func() []string {
		listing, err := fs.ReadDir(a.root.FS(), ".")
		require.NoError(t, err)
		names := make([]string, 0, len(listing))
		for _, entry := range listing {
			names = append(names, entry.Name())
		}
		return names
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reported, atCancel []string
	_, err = a.Reconcile(ctx, nil, func(name string) {
		reported = append(reported, name)
		cancel()
		atCancel = entries()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, reported, 1, "the scan must stop before the entry after the cancellation")
	require.Equal(t, atCancel, entries(), "the scan must not set aside an entry after the cancellation")
}
