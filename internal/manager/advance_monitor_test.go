// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"bytes"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/require"
)

func TestWarnAdvanceLimits(t *testing.T) {
	const deadline = 48 * time.Hour
	for _, test := range []struct {
		name        string
		consensus   model.Consensus
		maxDeadline time.Duration
		maxCycles   uint64
		warn        bool
	}{
		{name: "no limits", consensus: model.Consensus_PRT},
		{name: "protocol cycles", consensus: model.Consensus_PRT, maxCycles: model.MaxExecutionCycleSpan},
		{name: "deadline only", consensus: model.Consensus_PRT, maxDeadline: deadline, warn: true},
		{name: "both limits", consensus: model.Consensus_PRT, maxDeadline: deadline, maxCycles: 50, warn: true},
		{name: "authority cycles", consensus: model.Consensus_Authority, maxCycles: 50, warn: true},
		{name: "quorum deadline", consensus: model.Consensus_Quorum, maxDeadline: deadline, warn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			app := &model.Application{
				ConsensusType: test.consensus,
				ExecutionParameters: model.ExecutionParameters{
					AdvanceMaxDeadline: test.maxDeadline,
					AdvanceMaxCycles:   test.maxCycles,
				},
			}

			warnAdvanceLimits(slog.New(slog.NewTextHandler(&output, nil)), app)
			if !test.warn {
				require.Empty(t, output.String())
				return
			}
			line := output.String()
			require.Contains(t, line, "level=WARN")
			require.Contains(t, line, "condition=advance_execution_limit_configured")
			require.Contains(t, line, "application in FAILED")
			if test.maxDeadline > 0 {
				require.Contains(t, line, "advance_max_deadline=48h0m0s")
			} else {
				require.NotContains(t, line, "advance_max_deadline=")
			}
			if test.maxCycles > 0 {
				require.Contains(t, line, "advance_max_cycles=50")
				require.Contains(t, line, "protocol_max_cycles=281474976710655")
			} else {
				require.NotContains(t, line, "advance_max_cycles=")
			}
			require.Contains(t, line, "Keep the application enabled.")
			if test.maxDeadline > 0 {
				require.Contains(t, line, "set a smaller positive advance_max_deadline")
			} else {
				require.Contains(t, line, "set a positive advance_max_deadline")
			}
			require.Contains(t, line, "stop the Advancer and then start it")
			if test.consensus == model.Consensus_PRT {
				require.Contains(t, line, "the node does not join, stage or accept any epoch")
			} else {
				require.NotContains(t, line, "protection_effect=")
			}
		})
	}
}

type advanceLogLines chan string

func (c advanceLogLines) Write(data []byte) (int, error) {
	c <- string(data)
	return len(data), nil
}

func TestAdvanceProgressStopsWithExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := make(advanceLogLines, 8)
		instance := &MachineInstanceImpl{
			application: &model.Application{},
			logger:      slog.New(slog.NewTextHandler(output, nil)).With("application", "test-app"),
		}

		stopWatch := sync.OnceFunc(instance.watchAdvance(t.Context(), 7, 42, advanceProgressInterval))
		t.Cleanup(stopWatch)
		time.Sleep(advanceProgressInterval - time.Second)
		synctest.Wait()
		require.Empty(t, output)

		time.Sleep(time.Second * 2)
		synctest.Wait()
		require.Len(t, output, 1)
		line := <-output
		require.Contains(t, line, "level=INFO")
		require.Contains(t, line, "Application input advance is still running")
		require.Contains(t, line, "application=test-app epoch=7 index=42 elapsed=1m0s")
		require.NotContains(t, line, "advance_max_deadline=")
		require.NotContains(t, line, "advance_max_cycles=")

		time.Sleep(advanceProgressInterval)
		synctest.Wait()
		require.Len(t, output, 1)
		require.Contains(t, <-output, "elapsed=2m0s")

		stopWatch()
		time.Sleep(advanceProgressInterval * 2)
		synctest.Wait()
		require.Empty(t, output)
	})
}

func (s *MachineInstanceSuite) TestAdvanceLogsProgressWhileRunning() {
	synctest.Test(s.T(), func(t *testing.T) {
		inner, fork, instance := s.setupAdvance()
		output := make(advanceLogLines, 8)
		instance.logger = slog.New(slog.NewTextHandler(output, nil))
		inner.ForkReturn = delayedAdvance{Machine: fork, delay: advanceProgressInterval + time.Second}

		result, err := instance.Advance(t.Context(), []byte("input"), 7, instance.ProcessedInputs(), false)
		require.NoError(t, err)
		require.Equal(t, model.InputCompletionStatus_Accepted, result.Status)
		require.Len(t, output, 1)
		line := <-output
		require.Contains(t, line, "level=INFO")
		require.Contains(t, line, "Application input advance is still running")
		require.Contains(t, line, "epoch=7 index=5 advance_max_deadline=100ms elapsed=1m0s")

		time.Sleep(advanceProgressInterval)
		synctest.Wait()
		require.Empty(t, output)
	})
}
