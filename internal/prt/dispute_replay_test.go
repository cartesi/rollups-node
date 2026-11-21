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
	return &machine.AdvanceResponse{Status: machine.CompletionStatusAccepted}, nil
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
