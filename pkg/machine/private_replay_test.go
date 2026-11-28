// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// A dispute request with no time limit ends when the job context is canceled:
// the cancellation kills the private child, the blocked request returns, the
// child is reaped, the replay slot is free and a second load works. The
// configured advance_inc_deadline of 1 ms would stop each request at once if
// it still applied.
func TestPrivateReplayCancellationReapsBusyServer(t *testing.T) {
	vm, err := emulator.CreateMachine(
		`{"processor":{"registers":{"pc":2147483648,"htif":{"iyield":3}}},"ram":{"length":4096},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`,
		"", "")
	require.NoError(t, err)
	defer vm.Delete()
	// The first instruction writes a newline to the host console. The second
	// instruction loops at the same address until the native target is reached.
	program := []byte{
		0x23, 0xb0, 0x42, 0x01, // sd x20,0(x5)
		0x6f, 0x00, 0x00, 0x00, // jal x0,0
	}
	const (
		ramStart      = 0x80000000
		htifBase      = 0x40008000
		consoleDevice = 1
		putChar       = 1
		consoleMarker = '\n'
	)
	require.NoError(t, vm.WriteMemory(ramStart, program))
	require.NoError(t, vm.WriteReg(emulator.REG_X5, htifBase))
	require.NoError(t, vm.WriteReg(emulator.REG_HTIF_ICONSOLE, 1<<putChar))
	markerWord := uint64(consoleDevice)<<emulator.HtifDeviceShift | uint64(putChar)<<emulator.HtifCommandShift | consoleMarker
	require.NoError(t, vm.WriteReg(emulator.REG_X20, markerWord))
	require.NoError(t, vm.WriteReg(emulator.REG_IFLAGS_Y, 1))
	word := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 | 32
	require.NoError(t, vm.WriteReg(emulator.REG_HTIF_TOHOST, word))
	path := filepath.Join(t.TempDir(), "boundary")
	require.NoError(t, vm.Store(path))
	config := DefaultConfig(path)
	config.ExecutionParameters.AdvanceIncDeadline = time.Millisecond

	for _, test := range []struct {
		name string
		call func(context.Context, Machine, Hash) error
	}{
		{"positioning run", func(ctx context.Context, runtime Machine, before Hash) error {
			_, err := PositionDisputeMachine(ctx, runtime, before, []byte{1}, 1<<55, 0)
			return err
		}},
		{"sample bundle collection", func(ctx context.Context, runtime Machine, before Hash) error {
			_, err := ReadDisputeSamples(ctx, runtime, []byte{1}, before, 0, 30, 6)
			return err
		}},
		{"sample bundle arrival", func(ctx context.Context, runtime Machine, before Hash) error {
			// Collection is one cycle. All the long work is in the offset.
			samples, err := ReadDisputeSamples(ctx, runtime, []byte{1}, before, 1<<55, 0, 0)
			if len(samples) != 0 {
				return fmt.Errorf("canceled arrival returned %d samples", len(samples))
			}
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			owner := new(PrivateReplay)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			marker := filepath.Join(t.TempDir(), "guest-console")
			console, err := json.Marshal(map[string]map[string]string{"console": {
				"output_destination": "to_file",
				"output_filename":    marker,
			}})
			require.NoError(t, err)
			cfg := *config
			cfg.RuntimeConfig = new(string(console))
			old, err := owner.Load(ctx, log, &cfg)
			require.NoError(t, err)
			var returned chan struct{}
			t.Cleanup(func() {
				cancel()
				if returned != nil {
					select {
					case <-returned:
					case <-time.After(replayReapTimeout):
						t.Error("cannot close the replay while its native call is still running")
						return
					}
				}
				require.NoError(t, old.Close())
			})
			loaded, ok := old.(*machineImpl)
			require.True(t, ok)
			require.True(t, loaded.dispute)
			require.False(t, loaded.hashDebt, "a loaded machine is a clean boundary")
			require.Equal(t, noTimeLimit, loaded.params.AdvanceIncDeadline)
			binary := os.Getenv("CARTESI_JSONRPC_MACHINE")
			if binary == "" {
				binary = "cartesi-jsonrpc-machine"
			}
			executablePath, err := exec.LookPath(binary)
			require.NoError(t, err)
			//nolint:gosec // The resolved emulator binary is the input to this test.
			executable, err := os.ReadFile(executablePath)
			require.NoError(t, err)
			wantDigest := common.Hash(sha256.Sum256(executable))
			require.Equal(t, &wantDigest, ReplayExecutableSHA256(old))

			child := owner.child
			_, err = owner.Load(t.Context(), log, &cfg)
			require.ErrorIs(t, err, ErrOrphanServer)

			before, err := old.Hash(ctx)
			require.NoError(t, err)
			done := make(chan error, 1)
			returned = make(chan struct{})
			go func() {
				defer close(returned)
				done <- test.call(ctx, old, before)
			}()
			const markerDeadline = 5 * time.Second
			const markerPoll = 5 * time.Millisecond
			require.Eventually(t, func() bool {
				//nolint:gosec // The test created the console path.
				data, err := os.ReadFile(marker)
				return err == nil && string(data) == string(consoleMarker)
			}, markerDeadline, markerPoll, "the guest must emit the marker while the native call is running")
			select {
			case err := <-done:
				t.Fatalf("looping machine returned before cancellation: %v", err)
			default:
			}
			start := time.Now()
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
				require.NotErrorIs(t, err, ErrDeadlineExceeded)
			case <-time.After(2 * time.Second):
				t.Fatal("the native RPC did not stop when the replay was canceled")
			}
			require.NoError(t, old.Close())
			require.True(t, child.exited())
			require.True(t, owner.Available())
			t.Logf("cancellation and confirmed reaping took %s", time.Since(start))

			next, err := owner.Load(t.Context(), log, &cfg)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, next.Close()) })
			require.NotSame(t, child, owner.child, "a new job must load a new process")
			got, err := next.Hash(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, got)
			require.NoError(t, next.Close())
			require.True(t, owner.Available())
		})
	}
}
