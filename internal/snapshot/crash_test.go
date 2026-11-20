// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/stretchr/testify/require"
)

const snapshotCrashPhase = "CARTESI_TEST_SNAPSHOT_CRASH_PHASE"
const snapshotCrashDirectory = "CARTESI_TEST_SNAPSHOT_CRASH_DIR"
const snapshotCrashApplication = "CARTESI_TEST_SNAPSHOT_CRASH_APP"

func TestSnapshotCrashRecovery(t *testing.T) {
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	release, err := db.LockTestPostgres(ctx, endpoint)
	require.NoError(t, err)
	defer release()
	require.NoError(t, db.SetupTestPostgres(endpoint))
	repo, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	require.NoError(t, err)
	defer repo.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, phase := range []string{"before-rename", "before-register", "after-register"} {
		t.Run(phase, func(t *testing.T) {
			directory := t.TempDir()
			app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			app, err := repo.GetApplication(ctx, app.Name)
			require.NoError(t, err)
			epoch := repotest.NewEpochBuilder(app.ID).WithInputBounds(0, 1).Build()
			require.NoError(t, repo.CreateEpochsAndInputs(ctx, app.Name,
				map[*model.Epoch][]*model.Input{epoch: {repotest.NewInputBuilder().Build()}}, 10))

			binary, err := os.Executable()
			require.NoError(t, err)
			childCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(childCtx, binary, "-test.run=^TestSnapshotCrashChild$")
			cmd.Env = append(os.Environ(), snapshotCrashPhase+"="+phase, snapshotCrashDirectory+"="+directory,
				snapshotCrashApplication+"="+app.Name)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			require.NoError(t, cmd.Start())
			defer func() {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			require.Eventually(t, func() bool {
				_, err := os.Stat(filepath.Join(directory, "ready"))
				return err == nil
			}, 10*time.Second, 20*time.Millisecond)
			require.NoError(t, cmd.Process.Kill())
			require.Error(t, cmd.Wait())

			writer := NewWriter(repo, directory, logger)
			require.NoError(t, writer.Prepare(ctx, app))
			catalog, err := repo.SnapshotAtOrBefore(ctx, app.ID, 1, 1)
			require.NoError(t, err)
			area, err := writer.openArea(ctx, app, false)
			require.NoError(t, err)
			defer area.Close()
			file, err := area.root.Open(".")
			require.NoError(t, err)
			names, err := file.Readdirnames(-1)
			require.NoError(t, err)
			require.NoError(t, file.Close())
			if phase == "after-register" {
				require.NotNil(t, catalog)
				require.Equal(t, []string{"1"}, names)
				require.NoError(t, writer.Verify(ctx, app, *catalog))
			} else {
				require.Nil(t, catalog)
				require.Empty(t, names)
			}
		})
	}
}

func TestSnapshotCrashChild(t *testing.T) {
	phase := os.Getenv(snapshotCrashPhase)
	if phase == "" {
		t.Skip("subprocess of TestSnapshotCrashRecovery")
	}
	ctx := t.Context()
	endpoint, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, endpoint)
	require.NoError(t, err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, os.Getenv(snapshotCrashApplication))
	require.NoError(t, err)
	directory := os.Getenv(snapshotCrashDirectory)
	waitForCrash := func() {
		// The parent test supplies a fresh temporary directory.
		require.NoError(t, os.WriteFile(filepath.Join(directory, "ready"), []byte(phase), 0o600)) //nolint:gosec
		<-ctx.Done()
	}
	databaseID, err := repo.SnapshotDatabaseID(ctx)
	require.NoError(t, err)
	area, err := OpenArea(directory, databaseID, app, true)
	require.NoError(t, err)
	defer area.Close()
	source := yieldingSnapshotMachine(t)
	root, err := source.GetRootHash()
	require.NoError(t, err)
	uri, err := area.Publish(ctx, 1, func(_ context.Context, path string) error {
		if err := source.Store(path); err != nil {
			return err
		}
		if phase == "before-rename" {
			waitForCrash()
		}
		return nil
	}, func(context.Context, string) error { return nil })
	require.NoError(t, err)
	if phase == "before-register" {
		waitForCrash()
	}
	proof := repotest.DummyStateProof()
	proof.MachineHash = root
	require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
		Status: model.InputCompletionStatus_Accepted, SnapshotURI: &uri, StateProof: *proof,
	}))
	waitForCrash()
}
