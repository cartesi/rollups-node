// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package advancer

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cartesi/rollups-node/internal/manager"
	"github.com/cartesi/rollups-node/internal/model"
)

// prtInputWindowLimit is the CMP-3 limit for the advance time of the inputs
// since the last confirmed snapshot of a PRT application. It is half of the
// 300 s response budget of the canonical Dave tables. No configuration
// changes it.
const prtInputWindowLimit = 150 * time.Second

// prtInputWindowLimitOverride is empty in a release build. Only a test build
// sets it, with -ldflags "-X <this package>.prtInputWindowLimitOverride=2s",
// so that a full-node test can cross the limit with a short input.
var prtInputWindowLimitOverride string

func inputWindowLimit() (time.Duration, error) {
	if prtInputWindowLimitOverride == "" {
		return prtInputWindowLimit, nil
	}
	limit, err := time.ParseDuration(prtInputWindowLimitOverride)
	if err != nil {
		return 0, fmt.Errorf("parse the input window limit of the test build: %w", err)
	}
	if limit <= 0 || limit >= prtInputWindowLimit {
		return 0, fmt.Errorf("the input window limit of the test build is %v; it must be positive and below %v",
			limit, prtInputWindowLimit)
	}
	return limit, nil
}

// inputWindow is the advance time since the last confirmed snapshot of one
// application, as one machine instance measured it. A dispute response
// replays these inputs from that snapshot before it can sample the disputed
// input, so the sum shows how near the application is to Dave's per-input
// compute contract.
type inputWindow struct {
	machine manager.MachineInstance
	sum     time.Duration
	inputs  uint64
	// partial tells that the Manager replayed inputs of the window without a
	// measurement before this instance advanced its first input.
	partial bool
	warned  bool
}

// inputWindows gives one CMP-3 warning for each window. The timer of a
// running input reads its window from another goroutine, so the mutex
// protects the map and the windows in it.
type inputWindows struct {
	limit time.Duration
	mu    sync.Mutex
	// windows has one window for each application. A window can keep a
	// closed instance until the next watch starts a new window or, for an
	// application that the node no longer runs, until the process stops.
	windows map[int64]*inputWindow
}

func newInputWindows(limit time.Duration) *inputWindows {
	return &inputWindows{limit: limit, windows: make(map[int64]*inputWindow)}
}

// watch measures one advance of a PRT application. The warning can come
// while the input runs. The returned function ends the measurement and adds
// the time to the window. After a failed advance, the Advancer closes the
// instance, or the service stops, so the Advancer does not use the window
// again. Only the goroutine that advances the applications calls watch, the
// returned function and reset. The returned function stops the timer or
// waits for it, so reset never runs while a timer of the window can still
// run.
func (w *inputWindows) watch(
	logger *slog.Logger, app *model.Application, machine manager.MachineInstance, epoch, index, gap uint64,
) func() {
	if !app.IsDaveConsensus() {
		return func() {}
	}
	w.mu.Lock()
	window := w.windows[app.ID]
	if window == nil || window.machine != machine {
		// A new instance starts from a snapshot or from the template. The
		// Manager replayed the inputs after that point, and their time is not
		// in the sum.
		window = &inputWindow{machine: machine, partial: machine.ProcessedInputs() != machine.LoadedInputs()}
		w.windows[app.ID] = window
	}
	// crossed decides, with w.mu held, whether the sum passes the limit for
	// the first time in the window. It returns the warning, which the caller
	// logs after it releases w.mu.
	crossed := func(sum time.Duration, running bool) func() {
		if window.warned || sum <= w.limit {
			return func() {}
		}
		window.warned = true
		inputs, partial := window.inputs, window.partial
		if running {
			inputs++
		}
		return func() {
			logger.Warn("PRT inputs since the last snapshot take more than half of the dispute response budget",
				"condition", "prt_long_input_window",
				"application", app.Name, "address", app.IApplicationAddress, "epoch", epoch, "index", index,
				"input_running", running, "window_inputs", inputs, "snapshot_gap_inputs", gap,
				slog.Duration("advance_time", sum), slog.Duration("limit", w.limit), "sum_partial", partial,
				"measure", "advance time with hash collection on this host since the last confirmed snapshot, "+
					"an estimate of one dispute response. The section Warning for long PRT inputs of "+
					"docs/execution-parameters.md tells what can make it early or late",
				"effect", "the node keeps executing the input. The status and the admission of the application do not change",
				"developer_action", "make the inputs faster, lower snapshot_gap_inputs, or accept the dispute risk",
			)
		}
	}
	started := time.Now()
	var timer *time.Timer
	fired := make(chan struct{})
	if !window.warned {
		// The timer ends one nanosecond after the remaining time, when the sum
		// passes the limit.
		timer = time.AfterFunc(w.limit-window.sum+time.Nanosecond, func() {
			defer close(fired)
			w.mu.Lock()
			warn := crossed(window.sum+time.Since(started), true)
			w.mu.Unlock()
			warn()
		})
	}
	w.mu.Unlock()

	return func() {
		if timer != nil && !timer.Stop() {
			// The timer started its function: let it decide before the sum
			// changes.
			<-fired
		}
		w.mu.Lock()
		window.sum += time.Since(started)
		window.inputs++
		// The sum can pass the limit and Stop can still cancel the timer, for
		// two reasons. The timer counts from a clock read after started, so it
		// can be not yet due. Or the timer is due, but the runtime runs a due
		// timer only when a P is free. The sum then decides here.
		warn := crossed(window.sum, false)
		w.mu.Unlock()
		warn()
	}
}

// reset starts a complete window after a confirmed snapshot: a dispute
// replay can start from that snapshot.
func (w *inputWindows) reset(app *model.Application, machine manager.MachineInstance) {
	if !app.IsDaveConsensus() {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.windows[app.ID] = &inputWindow{machine: machine}
}
