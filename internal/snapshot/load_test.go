// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package snapshot

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type catalogStub struct {
	references map[uint64]repository.SnapshotReference
	released   bool
	readError  error
}

func (*catalogStub) SnapshotDatabaseID(context.Context) (string, error) { return testDatabaseID, nil }

func (c *catalogStub) SnapshotAtOrBefore(_ context.Context, _ int64, minimum, target uint64) (*repository.SnapshotReference, error) {
	if c.readError != nil {
		return nil, c.readError
	}
	if c.released && minimum == 3 && target == 3 {
		return nil, nil
	}
	var closest repository.SnapshotReference
	for _, reference := range c.references {
		if reference.Position >= minimum && reference.Position <= target && reference.Position > closest.Position {
			closest = reference
		}
	}
	if closest.Position == 0 {
		return nil, nil
	}
	return &closest, nil
}

func TestLoaderChoosesVerifiedBoundariesWithinRange(t *testing.T) {
	testDirectory := t.TempDir()
	app := &model.Application{
		ID: 14, Name: "a", ExecutionParameters: machine.DefaultConfig("").ExecutionParameters,
	}
	area, err := OpenArea(testDirectory, testDatabaseID, app, true)
	require.NoError(t, err)
	defer area.Close()
	source := yieldingSnapshotMachine(t)
	expected, err := source.GetRootHash()
	require.NoError(t, err)
	uri, err := area.Publish(t.Context(), 2, func(_ context.Context, path string) error { return source.Store(path) },
		func(context.Context, string) error { return nil })
	require.NoError(t, err)

	repo := &catalogStub{references: map[uint64]repository.SnapshotReference{
		2: {SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: uri}, MachineHash: expected},
		3: {SnapshotBoundary: repository.SnapshotBoundary{Position: 3, URI: area.URI(3)}, MachineHash: expected},
	}}
	loader := NewLoader(repo, testDirectory, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runtime, position, err := loader.LoadNearest(t.Context(), app, "defense", 1, 4)
	require.NoError(t, err)
	require.Equal(t, uint64(2), position)
	got, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	require.Equal(t, expected, got)
	require.NoError(t, runtime.Close())

	_, _, err = loader.LoadNearest(t.Context(), app, "defense", 3, 4)
	require.ErrorIs(t, err, ErrNoBoundary, "missing directory cannot cause a replay below the epoch start")

	repo.released = true
	_, _, err = loader.LoadNearest(t.Context(), app, "defense", 1, 4)
	require.ErrorIs(t, err, ErrReleased)
	repo.released = false

	ref := repo.references[2]
	ref.MachineHash = common.HexToHash("0xdeadbeef")
	repo.references[2] = ref
	_, _, err = loader.LoadNearest(t.Context(), app, "advance", 0, 4)
	var mismatch *machine.SnapshotRootMismatch
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, machine.Hash(ref.MachineHash), mismatch.Expected)
	require.Equal(t, expected, mismatch.Observed)

	repo.readError = errors.New("catalog unavailable")
	_, _, err = loader.LoadNearest(t.Context(), app, "advance", 0, 4)
	require.ErrorIs(t, err, repo.readError)
}

func TestOpenVerifiedChecksPRTIdentityAfterVerifyingRoot(t *testing.T) {
	source := yieldingSnapshotMachine(t)
	require.NoError(t, source.WriteReg(emulator.REG_UARCH_X1, 1))
	expected, err := source.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "image")
	require.NoError(t, source.Store(path))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := &model.Application{
		ConsensusType: model.Consensus_Quorum, ExecutionParameters: machine.DefaultConfig("").ExecutionParameters,
	}
	runtime, err := OpenVerified(t.Context(), logger, app, path, expected)
	require.NoError(t, err)
	require.NoError(t, runtime.Close())

	app.ConsensusType = model.Consensus_PRT
	runtime, err = OpenVerified(t.Context(), logger, app, path, expected)
	require.ErrorIs(t, err, model.ErrIncompatibleStateTransition)
	require.ErrorContains(t, err, "loaded machine uarch state")
	require.Nil(t, runtime)
}

func TestOpenVerifiedAppliesAdvanceCycleLimit(t *testing.T) {
	source := yieldingSnapshotMachine(t)
	const ramStart = uint64(0x80000000)
	require.NoError(t, source.WriteReg(emulator.REG_PC, ramStart))

	// The guest rejects after three instructions. With the limit copied
	// from the application, the first instruction consumes the local budget.
	instructions := [...]uint32{
		0x400082b7, // lui t0,0x40008: load the HTIF base
		0x0002b423, // sd zero,8(t0): clear fromhost
		0x0132b023, // sd x19,0(t0): write the rejection
	}
	program := make([]byte, 0, 4*len(instructions))
	for _, instruction := range instructions {
		program = binary.LittleEndian.AppendUint32(program, instruction)
	}
	require.NoError(t, source.WriteMemory(ramStart, program))
	reject := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldManual)<<emulator.HtifCommandShift |
		uint64(emulator.ManualYieldReasonRejected)<<emulator.HtifReasonShift
	require.NoError(t, source.WriteReg(emulator.REG_X19, reject))
	expected, err := source.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "image")
	require.NoError(t, source.Store(path))

	params := machine.DefaultConfig(path).ExecutionParameters
	const limit = uint64(1)
	params.AdvanceMaxCycles = limit
	app := &model.Application{ExecutionParameters: params}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime, err := OpenVerified(t.Context(), logger, app, path, expected)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })

	result, err := runtime.Advance(t.Context(), []byte("input"), expected, false)
	var reached *machine.AdvanceCycleLimitError
	require.ErrorAs(t, err, &reached)
	require.Equal(t, limit, reached.Limit)
	require.Nil(t, result)
}

func yieldingSnapshotMachine(t *testing.T) *emulator.Machine {
	t.Helper()
	source, err := emulator.CreateMachine(`{"ram":{"length":4096},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, "", "")
	require.NoError(t, err)
	t.Cleanup(source.Delete)
	require.NoError(t, source.WriteReg(emulator.REG_IFLAGS_Y, 1))
	yield := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldManual)<<emulator.HtifCommandShift |
		uint64(emulator.ManualYieldReasonAccepted)<<emulator.HtifReasonShift | machine.HashSize
	require.NoError(t, source.WriteReg(emulator.REG_HTIF_TOHOST, yield))
	return source
}
