// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"log/slog"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
)

const advanceProgressInterval = time.Minute

func warnAdvanceLimits(logger *slog.Logger, app *model.Application) {
	params := app.ExecutionParameters
	shorterCycles := params.AdvanceMaxCycles > 0 && params.AdvanceMaxCycles < model.MaxExecutionCycleSpan
	if params.AdvanceMaxDeadline == 0 && !shorterCycles {
		return
	}

	setDeadline := "set a positive advance_max_deadline"
	if params.AdvanceMaxDeadline > 0 {
		setDeadline = "set a smaller positive advance_max_deadline"
	}
	operatorAction := keepApplicationEnabled + " Set limits from measured normal inputs." +
		" To stop a running input sooner, " + setDeadline + ", stop the Advancer and then start it."

	attrs := []any{
		"condition", "advance_execution_limit_configured",
		"effect", "An input that exceeds the local limit leaves the application in FAILED",
		"operator_action", operatorAction,
	}
	if params.AdvanceMaxDeadline > 0 {
		attrs = append(attrs, slog.Duration("advance_max_deadline", params.AdvanceMaxDeadline))
	}
	if shorterCycles {
		attrs = append(attrs, slog.Uint64("advance_max_cycles", params.AdvanceMaxCycles),
			slog.Uint64("protocol_max_cycles", model.MaxExecutionCycleSpan))
	}
	if app.IsDaveConsensus() {
		attrs = append(attrs, "protection_effect", prtAdvanceLimitEffect)
	}
	logger.Warn("Application advance uses a local execution limit", attrs...)
}

// watchAdvance logs while the execution call is outstanding. Its goroutine
// only reads the clock and the immutable configuration of this instance.
func (m *MachineInstanceImpl) watchAdvance(ctx context.Context, epoch, input uint64, interval time.Duration) func() {
	if !m.logger.Enabled(ctx, slog.LevelInfo) {
		return func() {}
	}
	logger := m.logger.With("epoch", epoch, "index", input)
	params := m.application.ExecutionParameters
	if params.AdvanceMaxDeadline > 0 {
		logger = logger.With(slog.Duration("advance_max_deadline", params.AdvanceMaxDeadline))
	}
	if params.AdvanceMaxCycles > 0 {
		logger = logger.With(slog.Uint64("advance_max_cycles", params.AdvanceMaxCycles))
	}

	started := time.Now()
	finished, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticks := time.NewTicker(interval)
		defer ticks.Stop()
		for {
			select {
			case <-finished:
				return
			case <-ticks.C:
				logger.LogAttrs(ctx, slog.LevelInfo, "Application input advance is still running",
					slog.Duration("elapsed", time.Since(started)))
			}
		}
	}()
	return func() {
		close(finished)
		<-stopped
	}
}
