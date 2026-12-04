// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

const (
	missingReplacement  = "missing replacement"
	changedRAM          = "changed RAM"
	uncertainCommit     = "uncertain release commit"
	privateRemovalFails = "private removal fails"
)

type retentionCatalog struct {
	catalogStub
	accepted   repository.SnapshotReference
	onRelease  func(repository.SnapshotReference)
	releaseErr error
	prepares   int
	releases   int
}

func (*retentionCatalog) SnapshotCadence(context.Context, int64, uint64) (repository.SnapshotCadence, error) {
	return repository.SnapshotCadence{}, errors.New("unexpected cadence query")
}

func (c *retentionCatalog) WithSnapshotReferences(ctx context.Context, _ int64, reconcile func(context.Context, map[uint64]string) error) error {
	c.prepares++
	references := make(map[uint64]string, len(c.references))
	for position, ref := range c.references {
		references[position] = ref.URI
	}
	return reconcile(ctx, references)
}

func (c *retentionCatalog) SnapshotReleaseReference(context.Context, int64) (*repository.SnapshotReference, error) {
	ref := c.accepted
	ref.URI = ""
	return &ref, nil
}

func (c *retentionCatalog) ReleaseSnapshots(
	_ context.Context, _ int64, reference repository.SnapshotReference,
) ([]repository.SnapshotBoundary, error) {
	c.releases++
	c.onRelease(reference)
	var released []repository.SnapshotBoundary
	for position, ref := range c.references {
		if position < reference.Position {
			released = append(released, ref.SnapshotBoundary)
			delete(c.references, position)
		}
	}
	return released, c.releaseErr
}

func TestWriterRepublishesAfterApplicationAreaDisappears(t *testing.T) {
	ctx := t.Context()
	directory := t.TempDir()
	app := &model.Application{ID: 1, ExecutionParameters: machine.DefaultConfig("").ExecutionParameters}
	source := yieldingSnapshotMachine(t)
	root, err := source.GetRootHash()
	require.NoError(t, err)
	catalog := &retentionCatalog{catalogStub: catalogStub{references: make(map[uint64]repository.SnapshotReference)}}
	writer := NewWriter(catalog, directory, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, writer.Prepare(ctx, app))
	store := func(_ context.Context, path string) error { return source.Store(path) }
	uri, err := writer.Publish(ctx, app, 1, root, store)
	require.NoError(t, err)
	ref := repository.SnapshotReference{
		SnapshotBoundary: repository.SnapshotBoundary{Position: 1, URI: uri},
		MachineHash:      root,
	}
	catalog.references[1] = ref
	require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Join(directory, uri))))
	require.ErrorIs(t, writer.Verify(ctx, app, ref), ErrMissingDirectory)

	republished, err := writer.Publish(ctx, app, 1, root, store)
	require.NoError(t, err)
	require.Equal(t, uri, republished)
	require.Equal(t, 2, catalog.prepares)
	require.NoError(t, writer.Verify(ctx, app, ref))
}

func TestSnapshotVolumeRejectsOverlappingWriters(t *testing.T) {
	directory := t.TempDir()
	lock, err := LockWriter(directory)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Close() })

	overlap, err := LockWriter(directory)
	require.Error(t, err)
	require.Nil(t, overlap)

	require.NoError(t, lock.Close())
	replacement, err := LockWriter(directory)
	require.NoError(t, err)
	require.NoError(t, replacement.Close())
}

func TestWriterOnlyReleasesAfterVerifyingReplacementBytes(t *testing.T) {
	for _, scenario := range []string{missingReplacement, changedRAM, "verified replacement", privateRemovalFails, uncertainCommit} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == privateRemovalFails && os.Geteuid() == 0 {
				t.Skip("superuser can remove files in the read-only directory")
			}
			ctx := t.Context()
			directory := t.TempDir()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			app := &model.Application{
				ID: 9, Name: "retained", ConsensusType: model.Consensus_Quorum,
				ExecutionParameters: machine.DefaultConfig("").ExecutionParameters,
			}
			area, err := OpenArea(directory, testDatabaseID, app, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, area.Close()) })
			source := yieldingSnapshotMachine(t)
			expected, err := source.GetRootHash()
			require.NoError(t, err)

			catalog := &retentionCatalog{catalogStub: catalogStub{references: make(map[uint64]repository.SnapshotReference)}}
			for _, position := range []uint64{1, 2, 3} {
				uri := area.URI(position)
				if position != 2 || scenario != missingReplacement {
					published, err := area.Publish(ctx, position,
						func(_ context.Context, path string) error { return source.Store(path) },
						func(context.Context, string) error { return nil })
					require.NoError(t, err)
					require.Equal(t, uri, published)
				}
				catalog.references[position] = repository.SnapshotReference{
					SnapshotBoundary: repository.SnapshotBoundary{Position: position, URI: uri},
					MachineHash:      expected,
				}
			}
			older, replacement, later := catalog.references[1], catalog.references[2], catalog.references[3]
			catalog.accepted = replacement
			catalog.accepted.EpochIndex = 4
			catalog.onRelease = func(ref repository.SnapshotReference) {
				require.Equal(t, catalog.accepted, ref)
				_, err := area.Image(older.Position, older.URI)
				require.NoError(t, err, "the earlier file must still exist when the catalog confirms its release")
			}
			writer := NewWriter(catalog, directory, logger)
			require.NoError(t, writer.Prepare(ctx, app))

			if scenario == changedRAM {
				image, err := area.Image(replacement.Position, replacement.URI)
				require.NoError(t, err)
				changeSnapshotRAM(t, area, replacement.Position)

				cached, err := machine.Load(ctx, logger, machine.DefaultConfig(image))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, cached.Close()) })
				got, err := cached.Hash(ctx)
				require.NoError(t, err)
				require.Equal(t, expected, got, "the stored hash tree must still report the root in PostgreSQL")
			}
			if scenario == privateRemovalFails {
				require.NoError(t, area.root.Chmod("1", 0o500))
				t.Cleanup(func() {
					entries, err := os.ReadDir(area.root.Name())
					require.NoError(t, err)
					for _, entry := range entries {
						if entry.Name() == "1" || privateName(entry.Name(), "trash-") {
							require.NoError(t, area.root.Chmod(entry.Name(), 0o750))
						}
					}
				})
			}

			if scenario == uncertainCommit {
				catalog.releaseErr = repository.ErrSnapshotReleaseUncertain
				require.ErrorIs(t, writer.Release(ctx, app), catalog.releaseErr)
				require.NotContains(t, catalog.references, older.Position, "the release committed but its reply was lost")
				_, err := area.Image(older.Position, older.URI)
				require.NoError(t, err, "do not rename until a fresh catalog read confirms the release")
				require.NoError(t, writer.Prepare(ctx, app))
				require.Equal(t, 2, catalog.prepares)
				_, err = area.Image(older.Position, older.URI)
				require.ErrorIs(t, err, ErrMissingDirectory)
				return
			}
			require.NoError(t, writer.Release(ctx, app))
			if scenario == missingReplacement || scenario == changedRAM {
				require.Zero(t, catalog.releases)
				require.Equal(t, older, catalog.references[1])
				_, err := area.Image(older.Position, older.URI)
				require.NoError(t, err)
			} else {
				require.Equal(t, 1, catalog.releases)
				require.NotContains(t, catalog.references, uint64(1))
				_, err := area.Image(older.Position, older.URI)
				require.ErrorIs(t, err, ErrMissingDirectory)
			}
			require.Equal(t, replacement, catalog.references[2])
			require.Equal(t, later, catalog.references[3])
			_, err = area.Image(later.Position, later.URI)
			require.NoError(t, err)
			if scenario != missingReplacement {
				_, err = area.Image(replacement.Position, replacement.URI)
				require.NoError(t, err)
			}
			entries, err := os.ReadDir(area.root.Name())
			require.NoError(t, err)
			var trash []string
			for _, entry := range entries {
				if privateName(entry.Name(), "trash-") {
					trash = append(trash, entry.Name())
				}
			}
			if scenario == privateRemovalFails {
				require.Len(t, trash, 1)
				require.NoError(t, writer.Prepare(ctx, app))
				require.Equal(t, 1, catalog.prepares, "private removal must not invalidate reconciliation")

				restarted := NewWriter(catalog, directory, logger)
				require.NoError(t, restarted.Prepare(ctx, app), "private cleanup must not stop startup")
				uri, err := restarted.Publish(ctx, app, 4, expected,
					func(_ context.Context, image string) error { return source.Store(image) })
				require.NoError(t, err, "private cleanup must not stop a later publication")
				require.Equal(t, area.URI(4), uri)
			} else {
				require.Empty(t, trash)
			}
		})
	}
}

func changeSnapshotRAM(t *testing.T, area *Area, position uint64) {
	t.Helper()
	name := filepath.Join(strconv.FormatUint(position, 10), "0000000080000000-1000.bin")
	ram, err := area.root.OpenFile(name, os.O_RDWR, 0)
	require.NoError(t, err)
	defer ram.Close()
	const offset = 4095
	var original [1]byte
	_, err = ram.ReadAt(original[:], offset)
	require.NoError(t, err)
	original[0] ^= 1
	_, err = ram.WriteAt(original[:], offset)
	require.NoError(t, err)
}

type slowRetentionCatalog struct {
	retentionCatalog
	lookups int
}

func (c *slowRetentionCatalog) SnapshotAtOrBefore(
	ctx context.Context, appID int64, minimum, target uint64,
) (*repository.SnapshotReference, error) {
	c.lookups++
	time.Sleep(2 * retentionRetryInterval)
	return c.catalogStub.SnapshotAtOrBefore(ctx, appID, minimum, target)
}

func TestRetentionWaitsAfterSlowFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := &model.Application{ID: 3, Name: "retention"}
		directory := t.TempDir()
		area, err := OpenArea(directory, testDatabaseID, app, true)
		require.NoError(t, err)
		catalog := &slowRetentionCatalog{}
		catalog.references = map[uint64]repository.SnapshotReference{
			2: {SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: area.URI(2)}, EpochIndex: 1},
			3: {SnapshotBoundary: repository.SnapshotBoundary{Position: 3, URI: area.URI(3)}, EpochIndex: 2},
		}
		require.NoError(t, area.Close())
		catalog.accepted = catalog.references[2]
		writer := NewWriter(catalog, directory, slog.New(slog.NewTextHandler(io.Discard, nil)))

		require.NoError(t, writer.Release(t.Context(), app))
		time.Sleep(retentionRetryInterval - time.Nanosecond)
		require.NoError(t, writer.Release(t.Context(), app))
		require.Equal(t, 1, catalog.lookups, "the full interval starts when the failed attempt ends")

		time.Sleep(time.Nanosecond)
		require.NoError(t, writer.Release(t.Context(), app))
		require.Equal(t, 2, catalog.lookups, "the same reference can be checked when the interval ends")

		catalog.accepted = catalog.references[3]
		require.NoError(t, writer.Release(t.Context(), app))
		require.Equal(t, 3, catalog.lookups, "a different accepted epoch can be checked immediately")
		require.Zero(t, catalog.releases)
	})
}
