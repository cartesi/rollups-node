// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func storeAnvilReadOnlySnapshot(ctx context.Context, t *testing.T, repo repository.Repository,
	f *deliveryFixture, input *model.Input, validity model.StateProof,
) string {
	t.Helper()
	writerPath, readerPath := os.Getenv("CARTESI_TEST_SNAPSHOT_WRITER_DIR"), os.Getenv("CARTESI_TEST_SNAPSHOT_READER_DIR")
	native := writerPath == "" && readerPath == ""
	if native {
		writerPath = t.TempDir()
		readerPath = writerPath
	} else {
		require.NotEmpty(t, writerPath)
		require.NotEmpty(t, readerPath)
		dir, err := os.MkdirTemp(writerPath, "prt-")
		require.NoError(t, err)
		parent, err := os.OpenRoot(writerPath)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, parent.RemoveAll(filepath.Base(dir)))
			require.NoError(t, parent.Close())
		})
		writerPath, readerPath = dir, filepath.Join(readerPath, filepath.Base(dir))
	}
	runtime, err := machine.Load(ctx, slog.Default(), machine.DefaultConfig(f.app.TemplateURI))
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	result, err := runtime.Advance(ctx, input.RawData, machine.Hash(f.app.TemplateHash), new(canonicalDisputeLayout(t)))
	require.NoError(t, err)
	require.Equal(t, machine.CompletionStatusAccepted, result.Status)
	hash, err := runtime.Hash(ctx)
	require.NoError(t, err)
	require.Equal(t, validity.MachineHash, common.Hash(hash))
	require.NotEqual(t, f.app.TemplateHash, common.Hash(hash))
	writer := snapshot.NewWriter(repo, writerPath, slog.Default())
	require.NoError(t, writer.Prepare(ctx, f.app))
	uri, err := writer.Publish(ctx, f.app, input.Index+1, validity.MachineHash, runtime.Store)
	require.NoError(t, err)
	storeAnvilProcessEpoch(ctx, t, repo, f, input, validity, uri)

	mount, err := os.OpenRoot(readerPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mount.Close()) })
	if native {
		// Remove write access throughout the archive, including its parent directories.
		require.NoError(t, fs.WalkDir(mount.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				t.Cleanup(func() { require.NoError(t, mount.Chmod(path, 0o700)) })
				return mount.Chmod(path, 0o500)
			}
			return mount.Chmod(path, 0o400)
		}))
	}
	image, err := mount.OpenRoot(uri)
	require.NoError(t, err)
	defer func() { require.NoError(t, image.Close()) }()
	_, err = image.Stat("config.json")
	require.NoError(t, err)
	file, err := image.OpenFile("config.json", os.O_WRONLY, 0)
	if err == nil {
		require.NoError(t, file.Close())
		t.Fatalf("PRT can write config.json in snapshot %s", uri)
	}
	require.True(t, errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS), "file write probe: %v", err)
	probe, err := image.OpenFile(".write-probe", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		require.NoError(t, probe.Close())
		t.Fatalf("PRT can write the snapshot directory %s", uri)
	}
	require.True(t, errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS), "write probe: %v", err)
	return readerPath
}

func requireAnvilSnapshotJoin(ctx context.Context, t *testing.T, chain *anvilDefenseChain,
	dsn, snapshots string, child *itournament.ITournament, address common.Address, final common.Hash,
) {
	t.Helper()
	head := anvilDisputeHead(ctx, t, chain.client)
	anvilDisputeMineTo(ctx, t, chain.client, head.Number+4)
	cmd, logPath := startAnvilPRTProcess(ctx, t, dsn, chain.key, "read-only-snapshot", snapshots)
	opts := &bind.CallOpts{Context: ctx}
	require.Eventually(t, func() bool {
		standing, err := child.TournamentStanding(opts)
		return err == nil && standing.HasCandidate
	}, 30*time.Second, 100*time.Millisecond, "the separate PRT process must join the child")
	state, err := child.TournamentStanding(opts)
	require.NoError(t, err)
	commitment, err := child.CommitmentStanding(opts, state.Candidate)
	require.NoError(t, err)
	require.Equal(t, chain.signer.From, commitment.Claimer)
	require.Equal(t, final, common.Hash(commitment.FinalState))
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	require.NoError(t, cmd.Wait())
	logs, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Regexp(t, `phase=snapshot_load[^\n]*source=snapshot boundary_position=1 error=<nil>`, string(logs))
	require.Regexp(t, `phase=prefix_replay[^\n]*boundary_position=1 input_distance=0 error=<nil>`, string(logs))
	t.Logf("PRT pid %d read boundary 1 at root %s and joined child %s", cmd.Process.Pid, final, address)
}
