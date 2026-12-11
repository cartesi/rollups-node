// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	Log2MCycleComputationHashPeriod = 18
	MCycleComputationHashPeriod     = uint64(1) << Log2MCycleComputationHashPeriod
	Log2StateHashesPerEntry         = 6
	mcycleComputationHashChunkSize  = MCycleComputationHashPeriod << log2SamplesPerCollection
)

var canonicalTestPRTLayout = func() *model.PRTLayout {
	layout, err := model.NewPRTLayout(38)
	if err != nil {
		panic(err)
	}
	return &layout
}()

func testAdvanceLayout(collect bool) *model.PRTLayout {
	if collect {
		return canonicalTestPRTLayout
	}
	return nil
}

func TestComputationHashDimensions(t *testing.T) {
	require.Equal(t, uint64(20), Log2MaxUarchCyclesPerMCycle)
	require.Equal(t, uint64(48), Log2MaxMCyclesPerAdvanceState)
	require.Equal(t, uint64(24), Log2MaxAdvanceStatesPerEpoch)
	require.Equal(t, uint64(38), canonicalTestPRTLayout.RootLog2Step())
	require.Equal(t, uint64(68), Log2UarchCyclesPerAdvanceState)
	require.Equal(t, uint64(1)<<20-1, MaxUarchCycle)
	require.Equal(t, uint64(1)<<48-1, MaxMCycleDeltaPerAdvanceState)
	require.Equal(t, uint64(1)<<24-1, MaxAdvanceStateIndexPerEpoch)

	require.Equal(t, uint64(18), canonicalTestPRTLayout.PeriodLog2())
	require.Equal(t, uint64(1)<<18, uint64(1)<<canonicalTestPRTLayout.PeriodLog2())
	require.Equal(t, uint64(24), model.Log2InputHashCollectionCapacity)
	require.Equal(t, uint64(1)<<24, model.InputHashCollectionCapacity)
	require.Equal(t, uint64(54), canonicalTestPRTLayout.RootHeight())
	require.Equal(t, uint64(1)<<54, uint64(1)<<canonicalTestPRTLayout.RootHeight())
	require.Equal(t, uint64(1)<<24, MaxAdvanceStatesPerEpoch)
	require.Equal(
		t,
		canonicalTestPRTLayout.RootHeight()-Log2MaxAdvanceStatesPerEpoch,
		Log2MaxMCyclesPerAdvanceState-Log2MCycleComputationHashPeriod,
		"the execution window and sampling period derive the sample count",
	)
	require.Equal(t, model.Log2InputHashCollectionCapacity,
		canonicalTestPRTLayout.RootHeight()-Log2MaxAdvanceStatesPerEpoch-canonicalTestPRTLayout.BundleHeight())
	require.Equal(t, uint64(6), canonicalTestPRTLayout.BundleHeight())
}

func TestPRTAdvanceCycleIncrement(t *testing.T) {
	for _, test := range []struct {
		name      string
		increment uint64
		period    uint64
		want      uint64
	}{
		{"just below the cap", (1 << 22) - 1, 1 << 14, (1 << 22) - 1},
		{"at the cap", 1 << 22, 1 << 14, 1 << 22},
		{"one cycle above the cap", (1 << 22) + 1, 1 << 14, 1 << 22},
		{"last cycle in the same sampling period", (1 << 22) + 255, 1 << 14, 1 << 22},
		{"collection span exceeds uint64", 1 << 22, 1 << 56, 1 << 22},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, prtAdvanceCycleIncrement(test.increment, test.period))
		})
	}
}

func TestComputationHashCollectionChunkBoundsSamplesPerCall(t *testing.T) {
	for _, test := range []struct {
		step, period, chunk uint64
		height              int32
	}{
		{29, 512, 1 << 17, 15},
		{30, 1024, 1 << 18, 14},
		{38, 1 << 18, 1 << 22, 6},
	} {
		layout, err := model.NewPRTLayout(test.step)
		require.NoError(t, err)
		backend := NewMockBackend()
		stopped := errors.New("stop after first collection call")
		backend.On("RunAndCollectRootHashes", test.chunk, mock.Anything, 60*time.Second).
			Run(func(args mock.Arguments) {
				state := args.Get(1).(*HashCollectorState)
				require.Equal(t, test.period, state.MCycleSamplingPeriod)
				require.Equal(t, test.height, state.Log2BundleMCycleCount)
			}).Return(Failed, stopped).Once()
		machine := &machineImpl{
			backend: backend,
			logger:  slog.Default(),
			params:  model.ExecutionParameters{AdvanceIncCycles: 1 << 22, AdvanceIncDeadline: 60 * time.Second},
		}
		_, err = machine.run(t.Context(), AdvanceStateRequest, &layout, testExecutionBounds(0, 1<<23))
		require.ErrorIs(t, err, stopped, "root log2step %d", test.step)
		backend.AssertExpectations(t)
	}
}

func TestCanonicalReplayUsesConfiguredPRTIncrement(t *testing.T) {
	for _, tc := range []struct {
		name              string
		consensus         model.Consensus
		step              *uint64
		increment, target uint64
	}{
		{"step 29", model.Consensus_PRT, new(uint64(29)), 1 << 24, 1 << 17},
		{"step 38", model.Consensus_PRT, new(uint64(38)), 1 << 27, 1 << 26},
		{"smaller configured increment", model.Consensus_PRT, new(uint64(29)), 1 << 16, 1 << 16},
		{"quorum", model.Consensus_Quorum, nil, 1 << 27, 1 << 27},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const deadline = time.Second
			config := DefaultConfig("template")
			params := config.ExecutionParameters
			params.AdvanceIncCycles = tc.increment
			params.AdvanceIncDeadline = deadline
			app := &model.Application{
				ConsensusType: tc.consensus, PRTRootLog2Step: tc.step, ExecutionParameters: params,
			}
			require.NoError(t, config.ConfigureApplication(app))

			backend := NewMockBackend()
			backend.SetupForLoad()
			backend.SetupForCleanup()
			if app.IsDaveConsensus() {
				pristine := Hash(model.UarchPristineStateHash())
				backend.On("MachineIdentity", params.FastDeadline).Return(Identity{
					MarchID: model.CartesiMachineMarchID, UarchStateHash: pristine, UarchPristineStateHash: pristine,
				}, nil).Once()
			}
			forkBackend := NewMockBackend()
			forkBackend.SetupForCleanup()
			backend.On("ForkServer", params.FastDeadline).Return(forkBackend, testMachineAddress, uint32(0), nil).Once()
			config.BackendFactoryFn = MockBackendFactory(backend)
			runtime, err := Load(t.Context(), slog.New(slog.DiscardHandler), config)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, runtime.Close())
				backend.AssertExpectations(t)
			})
			fork, err := runtime.Fork(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, fork.Close())
				forkBackend.AssertExpectations(t)
			})

			input, before := []byte("input"), Hash{1}
			forkBackend.On("CmioRxBufferSize").Return(uint64(TxBufferSize)).Once()
			forkBackend.On("ReadMCycle", params.FastDeadline).Return(uint64(0), nil).Once()
			forkBackend.SetupRequestYield()
			forkBackend.On("SendCmioResponse", uint16(AdvanceStateRequest), input, before, params.FastDeadline).
				Return(nil).Once()
			forkBackend.On("Run", tc.target, deadline).Return(YieldedManually, nil).Once()
			forkBackend.On("ReadMCycle", params.FastDeadline).Return(tc.target, nil).Once()
			forkBackend.SetupManualYield(ManualYieldReasonAccepted, HashSize)

			result, err := fork.Advance(t.Context(), input, before, nil)
			require.NoError(t, err)
			require.Equal(t, CompletionStatusAccepted, result.Status)
			require.Empty(t, result.PeriodicStateHashes)
		})
	}
}
