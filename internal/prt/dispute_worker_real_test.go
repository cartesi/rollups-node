// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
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
	case result := <-w.active.done:
		w.active.done <- result
		t.Fatalf("the first replay finished before being preempted: %v", result.err)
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

func TestDisputeWitnessOpensInputAfterMachineStop(t *testing.T) {
	const config = `{
		"processor":{"registers":{"pc":2147483648,"htif":{"iyield":3}}},
		"ram":{"length":4096},
		"cmio":{"rx_buffer":{},"tx_buffer":{}}
	}`
	vm, err := emulator.CreateMachine(config, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, vm.Destroy()); vm.Delete() })

	accepted := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 | 32
	exception := uint64(emulator.HtifDeviceYield)<<56 | uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonException)<<32
	program := make([]byte, 32)
	for i, word := range []uint32{0x400082b7, 0x00000317, 0x01433383, 0x0072b023, 0x0000006f} {
		binary.LittleEndian.PutUint32(program[4*i:], word)
	}
	binary.LittleEndian.PutUint64(program[24:], exception)
	require.NoError(t, vm.WriteMemory(0x80000000, program))
	require.NoError(t, vm.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, vm.WriteReg(emulator.REG_HTIF_TOHOST, accepted))
	path := filepath.Join(t.TempDir(), "boundary")
	require.NoError(t, vm.Store(path))
	start, err := vm.GetRootHash()
	require.NoError(t, err)
	stopInput, fixedInput := []byte("stop"), []byte("unexecuted input")
	require.NoError(t, vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), stopInput, &start))
	reason, err := vm.Run(1 << 12)
	require.NoError(t, err)
	require.Equal(t, emulator.BreakReasonYieldedManually, reason)
	final, err := vm.GetRootHash()
	require.NoError(t, err)
	require.NotEqual(t, start, final)

	// The on-chain input remains part of the opening proof even though CMIO
	// leaves the stopped state unchanged.
	require.NoError(t, vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), fixedInput, &final))
	same, err := vm.GetRootHash()
	require.NoError(t, err)
	require.Equal(t, final, same)
	require.NoError(t, vm.RunUarch(1))
	next, err := vm.GetRootHash()
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	owner := new(machine.PrivateReplay)
	runtime, err := owner.Load(t.Context(), log, machine.DefaultConfig(path))
	require.NoError(t, err)
	app := &model.Application{ID: 1, TemplateHash: common.Hash(start), Status: model.ApplicationStatus_GuestException,
		MachineStop: &model.ApplicationProblem{Kind: model.ApplicationStatus_GuestException, InputIndex: new(uint64)}}
	epoch := &model.Epoch{ApplicationID: app.ID, InputIndexUpperBound: 2, MachineStopped: true}
	stoppedState := common.Hash(final)
	replay := disputeReplay{
		inputs: disputeInputsFixture{
			0: {EpochApplicationID: app.ID, MachineHash: &stoppedState, Status: model.InputCompletionStatus_Exception, RawData: stopInput},
			1: {EpochApplicationID: app.ID, Index: 1, MachineHash: &stoppedState,
				Status: model.InputCompletionStatus_NotExecuted, RawData: fixedInput},
		},
		loader: disputeLoaderFixture{machine: runtime},
		logger: log,
	}
	firstLaterInput := new(big.Int).Lsh(big.NewInt(1), uint(model.Log2MaxUarchCyclesPerMCycle+model.Log2MaxExecutionCycles))
	cycle, err := model.Uint256FromBig(firstLaterInput)
	require.NoError(t, err)
	local := common.HexToHash("0xa1")
	tournament := &model.Tournament{Kind: model.TournamentKindLeaf, Height: childDisputeHeight, BaseCycle: cycle}
	match := &model.Match{CommitmentOne: local, Snapshot: model.MatchSnapshot{Sealed: &model.MatchSealedSnapshot{
		AgreeState: stoppedState, FinalStateOne: common.Hash(next), DivergenceCycle: cycle,
	}}}
	proof, err := replay.buildLeafWitness(t.Context(), app, epoch, tournament, match, local)
	require.NoError(t, err)
	require.Greater(t, len(proof), 8+len(fixedInput))
	require.Equal(t, uint64(len(fixedInput)), binary.BigEndian.Uint64(proof))
	require.Equal(t, fixedInput, proof[8:8+len(fixedInput)])
	require.True(t, owner.Available())
}
