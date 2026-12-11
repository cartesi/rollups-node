// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

type delayedAdvance struct {
	machine.Machine
	delay time.Duration
}

func (m delayedAdvance) Advance(ctx context.Context, input []byte, checkpoint machine.Hash, layout *model.PRTLayout) (
	*machine.AdvanceResponse, error,
) {
	timer := time.NewTimer(m.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return m.Machine.Advance(ctx, input, checkpoint, layout)
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (s *MachineInstanceSuite) TestAdvancePassesContextToMachine() {
	for _, parentDeadline := range []time.Duration{0, time.Second} {
		s.Run(parentDeadline.String(), func() {
			synctest.Test(s.T(), func(t *testing.T) {
				inner, fork, instance := s.setupAdvance()
				// The manager must pass only the parent context. The real
				// machine enforces the application's limit inside Advance.
				instance.application.ExecutionParameters.AdvanceMaxDeadline = time.Minute
				inner.ForkReturn = delayedAdvance{Machine: fork, delay: 4 * time.Minute}
				ctx := t.Context()
				if parentDeadline != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, parentDeadline)
					defer cancel()
				}

				inputIndex := instance.ProcessedInputs()
				result, err := instance.Advance(ctx, []byte("input"), 7, inputIndex, nil)
				if parentDeadline == 0 {
					require.NoError(t, err)
					require.Equal(t, model.InputCompletionStatus_Accepted, result.Status)
					require.Equal(t, inputIndex+1, instance.ProcessedInputs())
					return
				}
				require.Nil(t, result)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				var deadline *machine.AdvanceDeadlineError
				require.NotErrorAs(t, err, &deadline)
				require.Equal(t, inputIndex, instance.ProcessedInputs())
				require.Same(t, inner, instance.runtime)
				require.EqualValues(t, 1, fork.CloseCalls.Load())
			})
		})
	}
}
