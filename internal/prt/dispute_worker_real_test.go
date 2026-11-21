// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

func TestDisputeWorkerTransfersBusyEmulatorToUrgentApplication(t *testing.T) {
	const config = `{"processor":{"registers":{"pc":2147483648,"htif":{"iyield":3}}},"ram":{"length":4096},` +
		`"cmio":{"rx_buffer":{},"tx_buffer":{}}}`
	emulated, err := emulator.CreateMachine(config, "", "")
	require.NoError(t, err)
	defer emulated.Delete()
	require.NoError(t, emulated.WriteMemory(0x80000000, []byte{0x6f, 0, 0, 0}))
	require.NoError(t, emulated.WriteReg(emulator.REG_IFLAGS_Y, 1))
	accepted := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 | 32
	require.NoError(t, emulated.WriteReg(emulator.REG_HTIF_TOHOST, accepted))
	path := filepath.Join(t.TempDir(), "boundary")
	require.NoError(t, emulated.Store(path))
	want, err := emulated.GetRootHash()
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	owner := new(machine.PrivateReplay)
	w := &disputeWorker{logger: log, runtime: owner, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	t.Cleanup(func() { require.NoError(t, w.stop()) })
	busy := make(chan struct{})
	slow := disputeWorkRequest{key: disputeWorkKey{application: 1}, expiresAt: 202,
		prepare: func(ctx context.Context) (_ disputePreparation, err error) {
			runtime, err := owner.Load(ctx, log, machine.DefaultConfig(path))
			if err != nil {
				return disputePreparation{}, err
			}
			defer func() { err = errors.Join(err, runtime.Close()) }()
			close(busy)
			_, err = machine.PositionDisputeMachine(ctx, runtime, want, []byte{1}, 1<<55, 0)
			return disputePreparation{}, err
		}}
	urgent := disputeWorkRequest{key: disputeWorkKey{application: 2}, expiresAt: 103,
		prepare: func(ctx context.Context) (_ disputePreparation, err error) {
			runtime, err := owner.Load(ctx, log, machine.DefaultConfig(path))
			if err != nil {
				return disputePreparation{}, err
			}
			defer func() { err = errors.Join(err, runtime.Close()) }()
			hash, err := runtime.Hash(ctx)
			return disputePreparation{data: hash[:]}, err
		}}
	_, _, err = w.offer(slow)
	require.NoError(t, err)
	w.finishPass(t.Context())
	select {
	case <-busy:
	case <-time.After(2 * time.Second):
		t.Fatal("the first replay did not reach the long position call")
	}
	select {
	case <-w.active.done:
		t.Fatal("the first replay finished before being preempted")
	case <-time.After(100 * time.Millisecond):
	}
	require.False(t, owner.Available())
	started := time.Now()
	w.observeHead(txsender.BlockRef{Number: 100})
	_, _, err = w.offer(urgent)
	require.NoError(t, err)
	require.Equal(t, slow.key, w.active.request.key)
	select {
	case got := <-w.active.done:
		w.active.done <- got
		require.Error(t, got.err)
	case <-time.After(2 * time.Second):
		t.Fatal("a busy emulator did not yield the replay slot")
	}
	require.True(t, owner.Available(), "the first process has been reaped")
	w.beginPass()
	_, _, err = w.offer(urgent)
	require.NoError(t, err)
	w.finishPass(t.Context())
	select {
	case got := <-w.active.done:
		w.active.done <- got
		require.NoError(t, got.err)
		require.Equal(t, want[:], got.data.data)
	case <-time.After(2 * time.Second):
		t.Fatal("the successor did not finish its preparation")
	}
	w.beginPass()
	require.True(t, owner.Available())
	t.Logf("handoff from a running emulator to verified successor preparation took %s", time.Since(started))
}
