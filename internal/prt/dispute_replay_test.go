// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type disputeInputsFixture map[uint64]*model.Input

func (f disputeInputsFixture) GetInput(_ context.Context, _ string, index uint64) (*model.Input, error) {
	return f[index], nil
}

type disputeLoaderFixture struct {
	machine  machine.Machine
	position uint64
}

func (f disputeLoaderFixture) LoadNearest(
	context.Context, *model.Application, string, uint64, uint64,
) (machine.Machine, uint64, error) {
	return f.machine, f.position, nil
}

func (f disputeLoaderFixture) OpenTemplate(context.Context, *model.Application) (machine.Machine, error) {
	return f.machine, nil
}

type disputeMachineFixture struct {
	machine.Machine
	current common.Hash
	next    map[byte]common.Hash
	status  map[byte]machine.CompletionStatus
	seen    []byte
	closed  bool
}

func (f *disputeMachineFixture) Hash(context.Context) (machine.Hash, error) {
	return machine.Hash(f.current), nil
}

func (f *disputeMachineFixture) Advance(
	_ context.Context, input []byte, _ machine.Hash, _ bool,
) (*machine.AdvanceResponse, error) {
	f.seen = append(f.seen, input[0])
	f.current = f.next[input[0]]
	status, ok := f.status[input[0]]
	if !ok {
		status = machine.CompletionStatusAccepted
	}
	return &machine.AdvanceResponse{Status: status}, nil
}

func (f *disputeMachineFixture) Close() error {
	f.closed = true
	return nil
}

func TestDisputeReplayChecksTheBoundaryAndCanonicalPrefix(t *testing.T) {
	app := &model.Application{ID: 7}
	epoch := &model.Epoch{ApplicationID: app.ID, Index: 2, InputIndexLowerBound: 4, InputIndexUpperBound: 8}
	start, mid, target := common.HexToHash("0xa1"), common.HexToHash("0xb2"), common.HexToHash("0xc3")
	inputs := disputeInputsFixture{
		3: {EpochApplicationID: app.ID, Index: 3, EpochIndex: 1, MachineHash: &start},
		4: {EpochApplicationID: app.ID, Index: 4, EpochIndex: 2, MachineHash: &mid,
			Status: model.InputCompletionStatus_Accepted, RawData: []byte{4}},
		5: {EpochApplicationID: app.ID, Index: 5, EpochIndex: 2, MachineHash: &mid,
			Status: model.InputCompletionStatus_Rejected, RawData: []byte{5}},
		6: {EpochApplicationID: app.ID, Index: 6, EpochIndex: 2, MachineHash: &target,
			Status: model.InputCompletionStatus_Accepted, RawData: []byte{6}},
	}
	runtime := &disputeMachineFixture{current: start, next: map[byte]common.Hash{4: mid, 6: target}}
	replay := disputeReplay{inputs: inputs, loader: disputeLoaderFixture{runtime, 4},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	result, root, err := replay.openDisputeBoundary(t.Context(), app, epoch, 7)
	require.NoError(t, err)
	require.Same(t, runtime, result)
	require.False(t, runtime.closed)
	require.Equal(t, target, root)
	require.Equal(t, []byte{4, 6}, runtime.seen)
	require.NoError(t, result.Close())
}

func TestDisputeReplayClosesAnUnverifiedMachine(t *testing.T) {
	app := &model.Application{ID: 7}
	epoch := &model.Epoch{ApplicationID: app.ID, Index: 2, InputIndexLowerBound: 4, InputIndexUpperBound: 8}
	root := common.HexToHash("0xa1")
	inputs := disputeInputsFixture{3: {EpochApplicationID: app.ID, Index: 3, EpochIndex: 1, MachineHash: &root}}
	runtime := &disputeMachineFixture{current: common.HexToHash("0xdead")}
	replay := disputeReplay{inputs: inputs, loader: disputeLoaderFixture{runtime, 4},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	result, _, err := replay.openDisputeBoundary(t.Context(), app, epoch, 7)
	require.ErrorContains(t, err, "differs from stored root")
	require.Nil(t, result)
	require.True(t, runtime.closed)
	require.Empty(t, runtime.seen)
}

func TestDisputeReplayReproducesStopBeforeFixedInputs(t *testing.T) {
	for _, test := range []struct {
		status     model.InputCompletionStatus
		completion machine.CompletionStatus
	}{
		{model.InputCompletionStatus_Exception, machine.CompletionStatusException},
		{model.InputCompletionStatus_MachineHalted, machine.CompletionStatusHalted},
		{model.InputCompletionStatus_Overflow, machine.CompletionStatusOverflow},
		{model.InputCompletionStatus_UnexpectedYield, machine.CompletionStatusUnexpectedYield},
	} {
		t.Run(test.status.String(), func(t *testing.T) {
			kind, ok := test.status.TerminalApplicationStatus()
			require.True(t, ok)
			start, stop := common.HexToHash("0xa1"), common.HexToHash("0xb2")
			app := &model.Application{ID: 7, TemplateHash: start, Status: kind,
				MachineStop: &model.ApplicationProblem{Kind: kind, InputIndex: new(uint64), EpochIndex: 2}}
			epoch := &model.Epoch{ApplicationID: app.ID, Index: 2, InputIndexUpperBound: 2, MachineStopped: true}
			inputs := disputeInputsFixture{
				0: {EpochApplicationID: app.ID, Index: 0, EpochIndex: 2, MachineHash: &stop, Status: test.status, RawData: []byte{1}},
				1: {EpochApplicationID: app.ID, Index: 1, EpochIndex: 2, MachineHash: &stop,
					Status: model.InputCompletionStatus_NotExecuted, RawData: []byte{2}},
			}
			runtime := &disputeMachineFixture{
				current: start, next: map[byte]common.Hash{1: stop}, status: map[byte]machine.CompletionStatus{1: test.completion},
			}
			replay := disputeReplay{inputs: inputs, loader: disputeLoaderFixture{runtime, 0},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

			loaded, root, err := replay.openDisputeBoundary(t.Context(), app, epoch, 2)
			require.NoError(t, err)
			require.Same(t, runtime, loaded)
			require.Equal(t, stop, root)
			require.Equal(t, []byte{1}, runtime.seen)
			require.NoError(t, loaded.Close())

			tree, err := replay.openSampleEntry(t.Context(), app, epoch, 1, 0)
			require.NoError(t, err)
			require.Equal(t, model.FinalStateEntry(stop), tree.RootHash)
			inputs[1].MachineHash = &start
			_, err = replay.openSampleEntry(t.Context(), app, epoch, 1, 0)
			require.ErrorContains(t, err, "does not preserve a verified stop boundary")
		})
	}
}
