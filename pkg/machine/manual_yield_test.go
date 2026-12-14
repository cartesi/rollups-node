// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestManualExceptionRead(t *testing.T) {
	const capacity = 1 << 21
	fullBuffer := make([]byte, capacity)
	fullBuffer[0], fullBuffer[capacity-1] = 0x55, 0xaa
	readErr := errors.New("exception memory read failed")
	for _, test := range []struct {
		name     string
		declared uint32
		length   uint64
		data     []byte
		readErr  error
		wantErr  error
	}{
		{name: "empty", data: []byte{}},
		{name: "exact capacity", declared: capacity, length: capacity, data: fullBuffer},
		{name: "above capacity", declared: capacity + 1, length: capacity, data: fullBuffer},
		{name: "I/O failure", declared: capacity + 1, length: capacity, readErr: readErr, wantErr: readErr},
		{name: "short read", declared: 2, length: 2, data: []byte{1}, wantErr: ErrMachineInternal},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := NewMockBackend()
			header := backend.SetupManualYield(ManualYieldReasonException, test.declared)
			if test.length != 0 {
				backend.On("ReadMemory", TxBufferAddress, test.length, mock.Anything).
					Return(test.data, test.readErr).Once().NotBefore(header)
			}
			machine := &machineImpl{backend: backend}
			result, err := machine.readManualYieldResult(t.Context())
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				require.Nil(t, result.data)
			} else {
				require.NoError(t, err)
				require.Equal(t, CompletionStatusException, result.status)
				require.EqualValues(t, test.declared, result.declaredLength)
				require.Equal(t, test.data, result.data)
			}
			backend.AssertNotCalled(t, "ReceiveCmioRequest", mock.Anything)
			backend.AssertExpectations(t)
		})
	}
}

func TestLoadAcceptedYieldPreservesStateWithAnyDeclaredLength(t *testing.T) {
	require.NoError(t, ValidateEmulatorComputationHashLimits())
	for _, length := range []uint64{32, 31, 1<<21 + 1} {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			header := acceptedTohostTestValue() | length
			declaredRoot := Hash{0x71}
			path, wantRoot := storeManualYieldArchive(t, header, declaredRoot[:])
			config := DefaultConfig(path)
			config.RequirePrtMachineIdentity = true

			// Read the snapshot through the SDK before running the Node's admission check.
			oracle := &machineImpl{backend: collectorBackend(t, path), params: config.ExecutionParameters}
			wantProof, err := oracle.StateProof(t.Context())
			require.NoError(t, err)
			require.Equal(t, wantRoot, wantProof.MachineHash)
			require.Equal(t, header, readMachineWord(wantProof.HtifTohostProof.DataBlock, htifTohostAddress))
			require.Equal(t, declaredRoot, wantProof.TxBufferProof.DataBlock)

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			for _, mode := range []struct {
				name         string
				expectedRoot *Hash
			}{
				{name: "plain"},
				{name: "verified", expectedRoot: &wantRoot},
			} {
				t.Run(mode.name, func(t *testing.T) {
					loadConfig := config
					loadConfig.ExpectedSnapshotRoot = mode.expectedRoot
					loaded, err := Load(t.Context(), logger, loadConfig)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, loaded.Close()) })
					gotRoot, err := loaded.Hash(t.Context())
					require.NoError(t, err)
					require.Equal(t, wantRoot, gotRoot)
					gotProof, err := loaded.StateProof(t.Context())
					require.NoError(t, err)
					require.Equal(t, wantProof, gotProof)
					require.NoError(t, ValidateAcceptedState(gotProof))
				})
			}
		})
	}
}

func TestManualYieldDecoderUsesBoundedDataWithNativeSDK(t *testing.T) {
	const capacity = 1 << 21
	const length = capacity + 1
	payload := make([]byte, capacity)
	payload[0], payload[capacity-2], payload[capacity-1] = 0x66, 0xaa, 0xf1

	for _, tc := range []struct {
		name    string
		reason  uint64
		status  CompletionStatus
		loadErr error
	}{
		{"rejected", 2, CompletionStatusRejected, ErrRejected},
		{"exception", 4, CompletionStatusException, ErrException},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := uint64(2)<<56 | uint64(1)<<48 | tc.reason<<32 | length
			path, wantRoot := storeManualYieldArchive(t, header, payload)
			config := DefaultConfig(path)
			backend := collectorBackend(t, path)
			command, reason, nativePayload, err := backend.ReceiveCmioRequest(2 * time.Second)
			require.NoError(t, err)
			require.EqualValues(t, emulator.YieldManual, command)
			require.EqualValues(t, tc.reason, reason)
			require.Len(t, nativePayload, capacity)
			require.Equal(t, payload, nativePayload)

			decoder := &machineImpl{backend: backend, params: config.ExecutionParameters}
			result, err := decoder.readManualYieldResult(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.status, result.status)
			if tc.status == CompletionStatusException {
				require.EqualValues(t, length, result.declaredLength)
				require.Len(t, result.data, capacity)
				require.Equal(t, payload, result.data)
				require.Equal(t, []byte{0xaa, 0xf1}, result.data[capacity-2:])
			} else {
				require.Nil(t, result.data)
			}
			gotRoot, err := decoder.Hash(t.Context())
			require.NoError(t, err)
			require.Equal(t, wantRoot, gotRoot)

			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			loaded, err := Load(t.Context(), logger, config)
			require.ErrorIs(t, err, tc.loadErr)
			require.Nil(t, loaded)
		})
	}
}

func storeManualYieldArchive(t *testing.T, header uint64, payload []byte) (string, Hash) {
	t.Helper()
	local, err := emulator.CreateMachine(`{"ram":{"length":4096},"cmio":{"rx_buffer":{},"tx_buffer":{}}}`, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Destroy()); local.Delete() })
	require.NoError(t, local.WriteReg(emulator.REG_IFLAGS_Y, 1))
	require.NoError(t, local.WriteReg(emulator.REG_HTIF_TOHOST, header))
	require.NoError(t, local.WriteMemory(TxBufferAddress, payload))
	root, err := local.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "machine")
	require.NoError(t, local.Store(path))
	return path, Hash(root)
}
