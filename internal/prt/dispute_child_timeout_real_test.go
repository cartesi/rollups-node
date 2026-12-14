// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package prt

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/snapshot"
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
	proxy := filepath.Join(t.TempDir(), "proxy")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", proxy, "./test/tooling/prtchildproxy")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Setenv("CARTESI_JSONRPC_MACHINE", proxy)
	const fastDeadline = 2 * time.Second

	// The planner selects the path from the stored attempt (selectChildReplay):
	// No attempt starts incremental collection, a marked attempt starts
	// continuous replay, and a published opening fills only missing chunks.
	for _, tc := range []struct {
		name    string
		attempt *repository.ChildAttempt
		fill    bool
	}{
		{name: "incremental collection"},
		{
			name:    "continuous replay after a marked attempt",
			attempt: &repository.ChildAttempt{Number: 1, FailedCheck: repository.ChildCheckFinal},
		},
		{name: "fill a missing published chunk", fill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "trace.jsonl")
			configure := func(hold time.Duration) {
				raw, err := json.Marshal(map[string]any{"server": server, "trace": trace, "hold_register_ms": hold.Milliseconds()})
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(proxy+".json", raw, 0600))
			}
			configure(2 * fastDeadline)

			f := newChildPlannerFixture()
			child := f.batch.Tournament
			child.Snapshot.AcceptsJoins = true
			path, root := storeDisputeAnvilMachine(t, emulator.ManualYieldReasonAccepted, 0)
			child.InitialHash, f.end, f.path.app.TemplateHash = root, root, root
			owner := new(machine.PrivateReplay)
			cfg := machine.DefaultConfig(path)
			cfg.ExecutionParameters.FastDeadline = fastDeadline
			f.path.app.TemplateURI = path
			f.path.app.ExecutionParameters = cfg.ExecutionParameters
			store := new(timeoutChildAttemptStore)
			store.snapshot.Attempt = tc.attempt
			f.d.childAttempts = store
			if tc.fill {
				f.seedPublishedChild(t)
				f.store.saved.Chunks = f.store.saved.Chunks[1:]
				f.d.childAttempts = f.store
			}
			f.d.disputeReplay = &disputeReplay{
				loader: anvilTemplateLoader{snapshot.NewPrivateLoader(nil, "", f.d.Logger, owner)},
				logger: f.d.Logger,
			}

			worker := f.d.disputeWorker
			worker.runtime = owner
			worker.retryDelay = 10 * time.Millisecond
			t.Cleanup(func() {
				for _, w := range f.d.disputeWorkers() {
					require.NoError(t, w.stop())
				}
			})
			prepare := func() error {
				t.Helper()
				pass := &deliveryPass{delivery: f.d, disputeDeliveries: make(map[disputeWorkKey]disputePreparation)}
				f.d.disputePass = pass
				defer func() { f.d.disputePass = nil }()
				for _, w := range f.d.disputeWorkers() {
					w.beginPass()
					if result := w.handoff; result != nil {
						pass.disputeDeliveries[result.key] = result.data
						w.handoff = nil
					}
				}
				calls, err := f.d.planDisputeChild(t.Context(), f.path, f.root, f.parent,
					recentTournament{batch: f.batch}, disputeOpening{}, f.parent.CommitmentOne, nil)
				require.NoError(t, err)
				require.Empty(t, calls)
				for _, w := range f.d.disputeWorkers() {
					w.finishPass(t.Context())
				}
				active := worker
				if active.active == nil {
					active = f.d.storedDisputeWorker
				}
				require.NotNil(t, active.active)
				select {
				case result := <-active.active.done:
					// Put the result back so receive applies it as in a normal delivery pass.
					active.active.done <- result
					active.receive()
					return result.err
				case <-time.After(20 * time.Second):
					t.Fatal("child preparation did not finish")
					return nil
				}
			}

			if tc.fill {
				require.NoError(t, prepare(), "the durable read discovers the missing chunk")
				require.Nil(t, worker.active)
			}
			err := prepare()
			raw, readErr := os.ReadFile(trace)
			require.NoError(t, readErr)
			require.Regexp(t, `"kind":"register_reply_held"[^\n]*"method":"machine.read_reg"`, string(raw))
			require.Contains(t, string(raw), `"kind":"upstream_exited"`)
			require.ErrorIs(t, err, machine.ErrDeadlineExceeded)
			var native emulator.Error
			require.ErrorAs(t, err, &native)
			require.Equal(t, emulator.ErrCodeRuntimeError, native.Code)
			require.Contains(t, native.Msg, "jsonrpc error: timeout")
			require.ErrorIs(t, err, errChildCollectionRPCTimeout)
			require.Contains(t, f.logs.String(), "condition=prt_child_collection_rpc_timeout")
			require.NotContains(t, f.logs.String(), "condition=prt_replay_failed")
			require.Empty(t, store.calls, "the timed-out chunk is not written")
			require.Zero(t, store.marks)
			require.Nil(t, f.d.childCollections[f.key].pending)
			require.True(t, owner.Available(), "the timed-out replay is gone")
			if tc.fill {
				require.Zero(t, f.store.chunkWrites, "the timeout leaves the gap in the published tree")
			}
			if tc.fill || tc.attempt != nil {
				return // The recovery below covers the incremental attempt only.
			}

			configure(0)
			time.Sleep(worker.retryDelay)
			require.NoError(t, prepare(), "a new machine must reproduce the collection")
			layout, err := childPeriodLayout(childDisputeHeight)
			require.NoError(t, err)
			require.Len(t, store.durable, int(layout.count))
			store.snapshot.Attempt = &repository.ChildAttempt{
				Number: 1, FailedCheck: repository.ChildCheckNone, Chunks: store.durable,
				LastChunkRuntime: store.sessions[len(store.sessions)-1].Runtime,
			}
			require.NoError(t, prepare(), "a separate job must prove the stored prefix")
			require.NoError(t, prepare(), "the checked result must close")
			require.True(t, owner.Available())
			require.NotNil(t, store.closed)
			require.EqualValues(t, 1, store.closed.Attempt)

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
			require.Equal(t, want, store.closed.Root)
		})
	}
}

type timeoutChildAttemptStore struct {
	childProgressProbe
	closed *repository.ChildOpening
}

func (s *timeoutChildAttemptStore) CloseChildAttempt(
	_ context.Context, _ repository.ChildOpeningKey, opening repository.ChildOpening, _ int32,
	_ repository.ChildJoinProof, _ repository.ChildSession,
) (repository.ChildOpening, error) {
	s.closed = &opening
	return opening, nil
}
