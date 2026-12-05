// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPollUntilReportsItsDeadline(t *testing.T) {
	// A wait that reaches its deadline during a check must say so. Otherwise the
	// failure shows only the error of the cut check, as if the node had failed it.
	t.Run("the deadline cuts a check", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			// The error of a cut check need not wrap the context error, as for a
			// command that the deadline kills. The poll must add the deadline.
			cut := errors.New("signal: killed")
			err := pollUntil(ctx, time.Second, func() (bool, error) {
				<-ctx.Done() // The check ends when the deadline comes.
				return false, cut
			})
			require.ErrorContains(t, err, "poll timed out")
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, cut, "the error of the cut check stays in the chain")
		})
	})
	// A check that fails before the deadline is a real failure, not a timeout.
	t.Run("a check fails before the deadline", func(t *testing.T) {
		failed := errors.New("check failed")
		err := pollUntil(t.Context(), time.Second, func() (bool, error) { return false, failed })
		require.Same(t, failed, err)
	})
}
