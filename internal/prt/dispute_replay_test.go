// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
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
	_ context.Context, input []byte, _ machine.Hash, _ *model.PRTLayout,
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
				ConsensusType: model.Consensus_PRT, PRTRootLog2Step: new(uint64(29)),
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
			require.Equal(t, merkle.TreeLeaf(stop).Iterated(15).RootHash, tree.RootHash)
			inputs[1].MachineHash = &start
			_, err = replay.openSampleEntry(t.Context(), app, epoch, 1, 0)
			require.ErrorContains(t, err, "does not preserve a verified stop boundary")
		})
	}
}

func TestDisputeReplayKeepsWriteAlertRateLimitAcrossRecoveries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		d := &delivery{Service: &Service{Logger: logger}}
		work := childCollectionWork{path: disputePath{app: &model.Application{}}, child: &model.Tournament{}, closes: 190}
		pending := preparedChildReplay{attempt: 1, notice: newChildWriteNotice(work)}
		for range 5 {
			pending.unwritten = []repository.ChildPeriodChunk{{Index: 1}}
			pending.writeFailure(repository.ErrChildDatabaseUnavailable).report(logger, true)
			pending.unwritten = nil
			d.reportChildWriteRecovered(pending.notice, pending.attempt, 1)
		}
		errorsLogged := regexp.MustCompile(`level=ERROR[^\n]*condition=prt_child_chunk_write_failed[^\n]*`).FindAllString(logs.String(), -1)
		require.Len(t, errorsLogged, 1, "the warning interval spans every recovery of the same material")
	})
}

func TestDisputeReplayAppliesReadLimitOnlyAtChildPosition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readLimit = 50 * time.Millisecond
		d := &delivery{Service: &Service{disputeReadTimeout: readLimit}}
		replay := disputeReplay{inputs: blockingDisputeInputs{}, readContext: d.disputeReadContext}
		app := &model.Application{ID: 1}
		epoch := &model.Epoch{ApplicationID: app.ID, InputIndexLowerBound: 4, InputIndexUpperBound: 6}

		job, cancelJob := context.WithCancel(t.Context())
		defer cancelJob()
		// Bound the child read even if it gets the job context without a read limit.
		guard := time.AfterFunc(2*readLimit, cancelJob)
		_, _, err := replay.inputAtChildPosition(job, app, epoch, disputePosition{inputOffset: 1})
		guard.Stop()
		require.NoError(t, job.Err(), "the child input read must end before the job guard cancels it")
		require.ErrorIs(t, err, context.DeadlineExceeded, "the child input read reports expiry at the dispute read limit")
		require.NotErrorIs(t, err, context.Canceled)

		done := make(chan error, 1)
		go func() {
			_, err := replay.input(job, app, 5)
			done <- err
		}()
		time.Sleep(2 * readLimit)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the shared input read ended before its job was canceled: %v", err)
		default:
		}
		cancelJob()
		err = <-done
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})
}

type blockingDisputeInputs struct{}

func (blockingDisputeInputs) GetInput(ctx context.Context, _ string, _ uint64) (*model.Input, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
