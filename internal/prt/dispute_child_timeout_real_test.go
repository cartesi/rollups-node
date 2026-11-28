// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

func TestChildCollectionRetriesAfterRPCTimeout(t *testing.T) {
	server := os.Getenv("CARTESI_JSONRPC_MACHINE")
	if server == "" {
		server = "cartesi-jsonrpc-machine"
	}
	server, err := exec.LookPath(server)
	require.NoError(t, err)
	server, err = filepath.Abs(server)
	require.NoError(t, err)
	dir := t.TempDir()
	proxy, trace := filepath.Join(dir, "proxy"), filepath.Join(dir, "trace.jsonl")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", proxy, "./test/tooling/prtchildproxy")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	configure := func(hold bool) {
		raw, err := json.Marshal(map[string]any{"server": server, "trace": trace, "hold_collection": hold})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(proxy+".json", raw, 0600))
	}
	configure(true)
	t.Setenv("CARTESI_JSONRPC_MACHINE", proxy)

	f := newChildPlannerFixture()
	child := f.batch.Tournament
	child.Snapshot.AcceptsJoins = true
	path, root := storeDisputeAnvilMachine(t, emulator.ManualYieldReasonAccepted, 0)
	child.InitialHash, f.end, f.path.app.TemplateHash = root, root, root
	owner := new(machine.PrivateReplay)
	cfg := machine.DefaultConfig(path)
	f.d.disputeReplay = &disputeReplay{
		loader: timeoutChildLoader{owner, f.d.Logger, cfg},
		logger: f.d.Logger,
	}

	worker := f.d.disputeWorker
	worker.runtime = owner
	worker.retryDelay = 10 * time.Millisecond
	t.Cleanup(func() { require.NoError(t, worker.stop()) })
	prepare := func(ctx context.Context) error {
		worker.beginPass()
		calls, err := f.d.planDisputeChild(t.Context(), f.path, f.root, f.parent,
			recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, nil)
		require.NoError(t, err)
		require.Empty(t, calls)
		worker.finishPass(ctx)
		require.NotNil(t, worker.active)
		select {
		case result := <-worker.active.done:
			// Put the result back so receive applies it as in a normal delivery pass.
			worker.active.done <- result
			worker.receive()
			return result.err
		case <-time.After(20 * time.Second):
			t.Fatal("child preparation did not finish")
			return nil
		}
	}

	rpcCtx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = prepare(rpcCtx)
	require.ErrorIs(t, err, machine.ErrDeadlineExceeded)
	var native emulator.Error
	require.ErrorAs(t, err, &native)
	require.Equal(t, emulator.ErrCodeRuntimeError, native.Code)
	require.Contains(t, native.Msg, "jsonrpc error: timeout")
	require.ErrorIs(t, err, errChildCollectionRPCTimeout)
	require.Contains(t, f.logs.String(), "condition=prt_child_collection_rpc_timeout")
	require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")
	require.Zero(t, f.store.writes)
	require.Nil(t, f.d.childCollections[f.key].pending)
	require.True(t, owner.Available(), "the timed-out replay is gone")
	raw, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"kind":"collection_reply_held"`)
	require.Contains(t, string(raw), `"kind":"upstream_exited"`)

	configure(false)
	time.Sleep(worker.retryDelay)
	require.NoError(t, prepare(t.Context()), "a new machine must reproduce the collection")
	require.NoError(t, prepare(t.Context()), "the checked result must close")
	require.True(t, owner.Available())
	require.Equal(t, 1, f.store.writes)
	require.NotNil(t, f.store.saved)

	// Expand one fixed period independently of the bundled collector. The
	// remaining periods repeat it because this epoch has no input.
	oracle, err := owner.Load(t.Context(), f.d.Logger, cfg)
	require.NoError(t, err)
	rawPeriod, err := machine.OpenDisputePeriod(t.Context(), oracle, 1<<disputePeriodHeight, nil)
	closeErr := oracle.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	runs, err := newDisputeHashRuns(rawPeriod, 1<<disputePeriodHeight)
	require.NoError(t, err)
	period, err := runs.rangeRoot(t.Context(), 0, 1<<disputePeriodHeight, 0)
	require.NoError(t, err)
	want := merkle.OpaqueTree(period, uint32(disputePeriodHeight)).Iterated(childDisputeHeight - disputePeriodHeight).RootHash
	require.Equal(t, want, f.store.saved.Opening.Root)
}

type timeoutChildLoader struct {
	owner  *machine.PrivateReplay
	logger *slog.Logger
	config *machine.MachineConfig
}

func (l timeoutChildLoader) LoadNearest(
	ctx context.Context, app *model.Application, _ string, _, _ uint64,
) (machine.Machine, uint64, error) {
	runtime, err := l.OpenTemplate(ctx, app)
	return runtime, 0, err
}

func (l timeoutChildLoader) OpenTemplate(ctx context.Context, _ *model.Application) (machine.Machine, error) {
	// Let the SDK timeout terminate this request. The real collection
	// cleanup closes the abandoned machine before the worker retries.
	return l.owner.Load(context.WithoutCancel(ctx), l.logger, l.config)
}
