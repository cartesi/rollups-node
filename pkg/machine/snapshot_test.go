// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/errutil"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestVerifiedSnapshotLoadDetectsChangedMachineBytes(t *testing.T) {
	const yieldMask = 3 // Enable manual and automatic HTIF yields.
	path := storeAutomaticYieldProgram(t, MCycleComputationHashPeriod+32, 9, 0, yieldMask)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	first, err := Load(t.Context(), logger, DefaultConfig(path))
	require.NoError(t, err)
	expected, err := first.Hash(t.Context())
	require.NoError(t, err)
	require.NoError(t, first.Close())

	config := DefaultConfig(path)
	config.ExpectedSnapshotRoot = &expected
	verified, err := Load(t.Context(), logger, config)
	require.NoError(t, err)
	root, err := verified.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, expected, root)
	require.NoError(t, verified.Close())

	backing, err := os.OpenFile(filepath.Join(path, "0000000080000000-1000.bin"), os.O_RDWR, 0)
	require.NoError(t, err)
	const offset = 4095
	var original [1]byte
	_, err = backing.ReadAt(original[:], offset)
	require.NoError(t, err)
	original[0] ^= 1
	_, err = backing.WriteAt(original[:], offset)
	require.NoError(t, err)
	require.NoError(t, backing.Close())

	got, err := Load(t.Context(), logger, config)
	require.Nil(t, got)
	var mismatch *SnapshotRootMismatch
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, expected, mismatch.Expected)
	require.NotEqual(t, expected, mismatch.Observed)
}

func TestVerifiedSnapshotLoadDiscardsCachedHashes(t *testing.T) {
	const yieldMask = 3
	path := storeAutomaticYieldProgram(t, MCycleComputationHashPeriod+32, 9, 0, yieldMask)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	first, err := Load(t.Context(), logger, DefaultConfig(path))
	require.NoError(t, err)
	expected, err := first.Hash(t.Context())
	require.NoError(t, err)
	require.NoError(t, first.Close())

	image, err := os.OpenRoot(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, image.Close()) })
	const cache = "hash_tree.sht"
	tree, err := image.ReadFile(cache)
	require.NoError(t, err)
	// In archive version 9, the root hash follows the root node metadata.
	const rootOffset = 0x5c
	require.Greater(t, len(tree), rootOffset)
	tree[rootOffset] ^= 1
	require.NoError(t, image.WriteFile(cache, tree, 0o600))

	config := DefaultConfig(path)
	config.ExpectedSnapshotRoot = &expected
	verified, err := Load(t.Context(), logger, config)
	require.NoError(t, err)
	actual, err := verified.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	require.NoError(t, verified.Close())

	after, err := image.ReadFile(cache)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(tree), sha256.Sum256(after), "private load must preserve the source cache")

	require.NoError(t, image.WriteFile(cache, []byte{0}, 0o600))
	invalid, err := Load(t.Context(), logger, config)
	require.ErrorContains(t, err, "load private snapshot archive")
	require.Nil(t, invalid)
	require.NotErrorAs(t, err, new(*SnapshotRootMismatch))
}

func TestVerifiedSnapshotLoadCalculatesRootBeforeMachineIdentity(t *testing.T) {
	const runtime = `{"no_reserve":true,"console":{"output_destination":"null"}}`
	const verifiedRuntime = `{"clear_hash_tree":true,"console":{"output_destination":"null"},"no_reserve":true}`
	config := DefaultConfig("/snapshot")
	config.RuntimeConfig = new(runtime)
	config.RequirePrtMachineIdentity = true
	config.ExpectedSnapshotRoot = new(Hash{1})

	remote := new(MockRemoteMachine)
	config.BackendFactoryFn = func(string, time.Duration) (Backend, string, uint32, error) {
		return &LibCartesiBackend{inner: remote}, "", 0, nil
	}
	loadTimeout := mock.MatchedBy(func(ms int64) bool {
		return ms > config.ExecutionParameters.FastDeadline.Milliseconds() &&
			ms <= config.ExecutionParameters.LoadDeadline.Milliseconds()
	})
	fastTimeout := config.ExecutionParameters.FastDeadline.Milliseconds()
	identityErr := errors.New("stop after recording the first identity read")
	mock.InOrder(
		remote.On("SetTimeout", loadTimeout).Return(nil).Once(),
		remote.On("Load", config.Path, verifiedRuntime).Return(nil).Once(),
		remote.On("SetTimeout", loadTimeout).Return(nil).Once(),
		remote.On("GetRootHash").Return(*config.ExpectedSnapshotRoot, nil).Once(),
		remote.On("SetTimeout", fastTimeout).Return(nil).Once(),
		remote.On("GetInitialConfig").Return(`{"hash_tree":{"hash_function":"keccak256"}}`, nil).Once(),
		remote.On("SetTimeout", fastTimeout).Return(nil).Once(),
		remote.On("ReadReg", emulator.REG_MARCHID).Return(uint64(0), identityErr).Once(),
		remote.On("SetTimeout", fastTimeout).Return(nil).Once(),
		remote.On("ShutdownServer").Return(nil).Once(),
		remote.On("Delete").Once(),
	)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	loaded, err := Load(t.Context(), logger, config)
	require.ErrorIs(t, err, identityErr)
	require.Nil(t, loaded)
	require.Equal(t, runtime, *config.RuntimeConfig)
	remote.AssertExpectations(t)
}

func TestVerifiedSnapshotLoadReportsCallerCancellation(t *testing.T) {
	archiveErr := errors.New("read archive: I/O error")
	for _, test := range []struct {
		name    string
		loadErr error // The archive load result. The caller cancels during the load.
	}{
		{"canceled", nil},
		{"failed while canceled", archiveErr},
		{"backend reports cancellation and a read failure", errors.Join(context.Canceled, archiveErr)},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := DefaultConfig("/snapshot")
			config.RuntimeConfig = new(`{}`)
			config.ExpectedSnapshotRoot = new(Hash{1})
			remote := new(MockRemoteMachine)
			config.BackendFactoryFn = func(string, time.Duration) (Backend, string, uint32, error) {
				return &LibCartesiBackend{inner: remote}, "", 0, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			remote.On("SetTimeout", mock.Anything).Return(nil)
			remote.On("Load", config.Path, mock.Anything).Run(func(mock.Arguments) { cancel() }).Return(test.loadErr).Once()
			remote.On("ShutdownServer").Return(nil).Once()
			remote.On("Delete").Once()

			loaded, err := Load(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), config)
			require.Nil(t, loaded)
			if test.loadErr == nil {
				require.ErrorIs(t, err, ErrCanceled)
				require.True(t, errutil.IsOnlyCancellation(err), "a canceled load is not a machine fault: %v", err)
			} else {
				require.ErrorIs(t, err, test.loadErr)
				require.ErrorIs(t, err, archiveErr)
				require.ErrorIs(t, err, ErrMachineInternal)
				require.False(t, errutil.IsOnlyCancellation(err))
			}
			remote.AssertExpectations(t)
		})
	}
}
