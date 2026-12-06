// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

const (
	inputWindowCondition = "prt_long_input_window"
	inputWindowApp       = "window-app"
)

// lockedLog keeps the JSON records that the timer goroutine and the test
// goroutine write.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) records(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(l.buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		records = append(records, record)
	}
	return records
}

func windowWarnings(records []map[string]any) []map[string]any {
	var warnings []map[string]any
	for _, record := range records {
		if record["condition"] == inputWindowCondition {
			warnings = append(warnings, record)
		}
	}
	return warnings
}

type inputWindowEnv struct {
	service  *Service
	machines *MockMachineManager
	machine  *MockMachineImpl
	repo     *MockRepository
	app      *model.Application
	log      *lockedLog
}

func newInputWindowEnv(t *testing.T, consensus model.Consensus, gap uint64) inputWindowEnv {
	t.Helper()
	mm := newMockMachineManager()
	machine := newMockMachine(1)
	machine.Application.Name = inputWindowApp
	machine.Application.ConsensusType = consensus
	if machine.Application.IsDaveConsensus() {
		machine.Application.PRTRootLog2Step = new(uint64(38))
	}
	mm.Map[1] = newMockInstance(machine)
	repo := &MockRepository{TestSnapshotCadence: repository.SnapshotCadence{Gap: gap}}
	svc, err := newMockAdvancerServiceWithBatchSize(mm, repo, defaultBatchSize)
	require.NoError(t, err)
	log := &lockedLog{}
	svc.Logger = slog.New(slog.NewJSONHandler(log, nil))
	return inputWindowEnv{service: svc, machines: mm, machine: machine, repo: repo, app: machine.Application, log: log}
}

// run advances the inputs first..first+len(delays)-1 of epoch 0; each input
// runs for its delay on the fake clock of synctest.
func (e inputWindowEnv) run(t *testing.T, first uint64, delays ...time.Duration) {
	t.Helper()
	e.machine.AdvanceDelays = append(e.machine.AdvanceDelays, delays...)
	inputs := make([]*model.Input, 0, len(delays))
	for i := range delays {
		index := first + uint64(i)
		inputs = append(inputs, newInput(e.app.ID, 0, index, marshal(randomAdvanceResult(index))))
	}
	processed, terminal, err := e.service.processInputs(t.Context(), e.app, inputs)
	require.NoError(t, err)
	require.False(t, terminal)
	require.Equal(t, uint64(len(delays)), processed)
}

func TestPRTInputWindowWarnsOnlyAboveTheLimit(t *testing.T) {
	for _, test := range []struct {
		name    string
		delays  []time.Duration
		warning bool
		index   float64
		inputs  float64
	}{
		{name: "before the limit", delays: []time.Duration{149 * time.Second}},
		{name: "at the limit", delays: []time.Duration{150 * time.Second}},
		{name: "after the limit", delays: []time.Duration{151 * time.Second}, warning: true, index: 0, inputs: 1},
		{name: "sum of two inputs", delays: []time.Duration{100 * time.Second, 60 * time.Second},
			warning: true, index: 1, inputs: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newInputWindowEnv(t, model.Consensus_PRT, 0)
				env.run(t, 0, test.delays...)
				records := env.log.records(t)
				warnings := windowWarnings(records)
				if !test.warning {
					require.Empty(t, warnings)
					return
				}
				require.Len(t, warnings, 1)
				warning := warnings[0]
				require.Equal(t, "WARN", warning["level"])
				require.Equal(t, "PRT inputs since the last snapshot take more than half of the dispute response budget",
					warning["msg"])
				require.Equal(t, true, warning["input_running"], "the timer warns while the input runs")
				require.Equal(t, test.index, warning["index"])
				require.Equal(t, test.inputs, warning["window_inputs"])
				// The warning comes as soon as the sum passes the limit.
				require.Greater(t, warning["advance_time"], float64(150*time.Second))
				require.Less(t, warning["advance_time"], float64(151*time.Second))
				require.Equal(t, float64(150*time.Second), warning["limit"])
				require.Equal(t, false, warning["sum_partial"])
				require.Equal(t, env.app.Name, warning["application"])

				// The warning comes before the result of the running input.
				position := func(match func(map[string]any) bool) int {
					for i, record := range records {
						if match(record) {
							return i
						}
					}
					return -1
				}
				warned := position(func(r map[string]any) bool { return r["condition"] == inputWindowCondition })
				finished := position(func(r map[string]any) bool {
					return r["msg"] == "Processing input finished" && r["index"] == test.index
				})
				require.Less(t, warned, finished)
				require.Len(t, env.repo.StoredResults, len(test.delays), "the warning does not stop the advance")
			})
		})
	}
}

func TestPRTInputWindowTimerDecidesWhenTheInputEndsAtTheSameTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The input ends at the instant of the timer. The end of the
		// measurement waits for the timer, so the warning comes once and
		// tells that the input was running.
		env := newInputWindowEnv(t, model.Consensus_PRT, 0)
		env.run(t, 0, 150*time.Second+time.Nanosecond)
		warnings := windowWarnings(env.log.records(t))
		require.Len(t, warnings, 1)
		require.Equal(t, true, warnings[0]["input_running"])
		require.Equal(t, float64(150*time.Second+time.Nanosecond), warnings[0]["advance_time"])
	})
}

// blockingWarnHandler holds the first WARN until the test releases it.
type blockingWarnHandler struct {
	slog.Handler
	entered chan struct{}
	release chan struct{}
}

func (h blockingWarnHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		close(h.entered)
		<-h.release
	}
	return h.Handler.Handle(ctx, r)
}

// The end of the measurement returns only after the timer has logged its
// warning. So the warning of a running input comes before its result.
func TestPRTInputWindowEndWaitsForTheTimerWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = time.Second
		log := &lockedLog{}
		handler := blockingWarnHandler{slog.NewJSONHandler(log, nil), make(chan struct{}), make(chan struct{})}
		logger := slog.New(handler)
		app := &model.Application{ID: 1, Name: inputWindowApp, ConsensusType: model.Consensus_PRT}
		instance := newMockInstance(&MockMachineImpl{Application: app})
		windows := newInputWindows(limit)

		end := windows.watch(logger, app, instance, 0, 0, 0)
		time.Sleep(2 * limit)
		<-handler.entered
		done := make(chan struct{})
		go func() { end(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("the end of the measurement returned before the timer logged its warning")
		default:
		}
		close(handler.release)
		<-done
		warnings := windowWarnings(log.records(t))
		require.Len(t, warnings, 1)
		require.Equal(t, true, warnings[0]["input_running"])
	})
}

// The input ends after the limit, but the runtime has not run the due timer:
// Stop cancels it, and the end of the measurement must give the warning.
// synctest cannot make this order: its clock runs every due timer before a
// goroutine continues. With one P, the runtime runs a due timer only at a
// scheduling point, and this goroutine makes none before it calls end.
func TestPRTInputWindowEndWarnsWhenStopCancelsADueTimer(t *testing.T) {
	previousProcs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })
	previousGC := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(previousGC) })

	const limit = 50 * time.Microsecond
	var endDecided int
	for attempt := range 20 {
		log := &lockedLog{}
		logger := slog.New(slog.NewJSONHandler(log, nil))
		app := &model.Application{ID: 1, Name: inputWindowApp, ConsensusType: model.Consensus_PRT}
		instance := newMockInstance(&MockMachineImpl{Application: app})
		windows := newInputWindows(limit)

		// A new scheduler slice: sysmon preempts a goroutine only after 10 ms.
		runtime.Gosched()
		end := windows.watch(logger, app, instance, 0, uint64(attempt), 0)
		// Busy wait past the limit without a scheduling point.
		deadline := time.Now().Add(time.Millisecond)
		for now := time.Now(); now.Before(deadline); {
			now = time.Now()
		}
		end()

		warnings := windowWarnings(log.records(t))
		require.Len(t, warnings, 1, "a window above the limit gets one warning when its input ends")
		if warnings[0]["input_running"] == false {
			endDecided++
		}
	}
	t.Logf("the end of the measurement decided in %d of 20 attempts", endDecided)
	require.Positive(t, endDecided, "the test did not reach the path where Stop cancels a due timer")
}

func TestPRTInputWindowWarnsOnceForEachWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newInputWindowEnv(t, model.Consensus_PRT, 0)
		env.run(t, 0, 100*time.Second, 100*time.Second, 100*time.Second)
		require.Len(t, windowWarnings(env.log.records(t)), 1)
	})
}

func TestPRTInputWindowStartsAgainAtAConfirmedSnapshot(t *testing.T) {
	t.Run("periodic snapshot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// The gap of 3 stores a snapshot with the results of inputs 2 and 5.
			env := newInputWindowEnv(t, model.Consensus_PRT, 3)
			env.run(t, 0, 100*time.Second, 60*time.Second, 10*time.Second, 70*time.Second, 70*time.Second)
			warnings := windowWarnings(env.log.records(t))
			require.Len(t, warnings, 1, "inputs 3 and 4 take 140 s in a new window")
			require.Equal(t, float64(1), warnings[0]["index"])
			require.NotNil(t, env.repo.StoredResults[2].SnapshotURI)

			env.run(t, 5, 20*time.Second)
			warnings = windowWarnings(env.log.records(t))
			require.Len(t, warnings, 2)
			require.Equal(t, float64(5), warnings[1]["index"])
			require.Equal(t, float64(3), warnings[1]["window_inputs"])
			require.Equal(t, float64(3), warnings[1]["snapshot_gap_inputs"])
			require.Equal(t, false, warnings[1]["sum_partial"])
		})
	})
	t.Run("epoch boundary", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newInputWindowEnv(t, model.Consensus_PRT, 0)
			env.run(t, 0, 100*time.Second)
			env.app.ProcessedInputs, env.machine.processedInputs = 1, 1
			epoch := &model.Epoch{ApplicationID: env.app.ID, Index: 0, Status: model.EpochStatus_Closed,
				InputIndexLowerBound: 0, InputIndexUpperBound: 1}
			require.NoError(t, env.service.finalizeEpoch(t.Context(), env.app, epoch))
			require.NotEmpty(t, env.repo.TestPublishedBoundary[0].URI)

			env.run(t, 1, 100*time.Second)
			require.Empty(t, windowWarnings(env.log.records(t)), "the epoch snapshot starts a new window")
		})
	})
}

func TestPRTInputWindowIsPartialAfterARestart(t *testing.T) {
	for _, test := range []struct {
		name    string
		loaded  uint64
		partial bool
	}{
		// The Manager loads the snapshot at input 3 and replays inputs 3 and
		// 4 without a measurement.
		{name: "replayed inputs", loaded: 3, partial: true},
		{name: "replay from the template", loaded: 0, partial: true},
		// The snapshot is at input 5: the window starts at the snapshot.
		{name: "nothing to replay", loaded: 5, partial: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newInputWindowEnv(t, model.Consensus_PRT, 0)
				env.machine.processedInputs, env.machine.loadedInputs = 5, test.loaded
				env.run(t, 5, 151*time.Second)
				warnings := windowWarnings(env.log.records(t))
				require.Len(t, warnings, 1)
				require.Equal(t, test.partial, warnings[0]["sum_partial"])
			})
		})
	}
}

func TestPRTInputWindowIsCompleteAfterTheFirstSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The Manager loaded the snapshot at input 3 and replayed input 3, so
		// the first window is partial. The gap of 3 stores a snapshot with
		// input 5, and the window after it is complete.
		env := newInputWindowEnv(t, model.Consensus_PRT, 3)
		env.machine.processedInputs, env.machine.loadedInputs = 4, 3
		env.run(t, 4, time.Second, time.Second)
		require.NotNil(t, env.repo.StoredResults[1].SnapshotURI, "the gap of 3 stores a snapshot with input 5")
		require.Empty(t, windowWarnings(env.log.records(t)))

		env.run(t, 6, 151*time.Second)
		warnings := windowWarnings(env.log.records(t))
		require.Len(t, warnings, 1)
		require.Equal(t, float64(6), warnings[0]["index"])
		require.Equal(t, false, warnings[0]["sum_partial"], "the window after the snapshot is complete")
	})
}

func TestPRTInputWindowStartsAgainWithANewInstance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newInputWindowEnv(t, model.Consensus_PRT, 0)
		env.run(t, 0, 100*time.Second)
		// The Manager replaces the instance with one that loads the snapshot
		// at input 1.
		next := &MockMachineImpl{Application: env.app, processedInputs: 1, loadedInputs: 1}
		env.machines.Map[env.app.ID] = newMockInstance(next)
		env.machine = next
		env.run(t, 1, 100*time.Second)
		require.Empty(t, windowWarnings(env.log.records(t)), "a new instance does not carry the sum of the old one")
	})
}

func TestInputWindowIsOnlyForPRT(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newInputWindowEnv(t, consensus, 0)
				env.run(t, 0, 200*time.Second, 200*time.Second)
				require.Empty(t, windowWarnings(env.log.records(t)))
				require.Empty(t, env.service.inputWindows.windows)
			})
		})
	}
}

func TestInputWindowLimitIsFixed(t *testing.T) {
	limit, err := inputWindowLimit()
	require.NoError(t, err)
	require.Equal(t, 150*time.Second, limit)

	for _, test := range []struct {
		override string
		limit    time.Duration
		valid    bool
	}{
		{"2s", 2 * time.Second, true},
		{"0s", 0, false},
		{"150s", 0, false},
		{"soon", 0, false},
	} {
		t.Run(test.override, func(t *testing.T) {
			saved := prtInputWindowLimitOverride
			t.Cleanup(func() { prtInputWindowLimitOverride = saved })
			prtInputWindowLimitOverride = test.override
			limit, err := inputWindowLimit()
			if !test.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.limit, limit)
		})
	}
}
