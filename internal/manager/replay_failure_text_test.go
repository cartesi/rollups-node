// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/replay"
	"github.com/stretchr/testify/require"
)

func TestPRTReplayContradictionExplainsDisputeEffect(t *testing.T) {
	err := fmt.Errorf("replay after snapshot: %w", replay.ErrContradiction)
	reason, message, fence := classifyReplayFailure(err, true)
	require.True(t, fence)
	for _, text := range []string{reason, message} {
		require.Contains(t, text, "stored input result and the result of its re-execution differ")
		require.Contains(t, text, "Dispute moves that use stored rows can continue")
		require.Contains(t, text, "child join requires dispute replay to reproduce the stored hash")
		require.Contains(t, text, "identify which result is wrong")
	}
	otherReason, otherMessage, otherFence := classifyReplayFailure(err, false)
	require.True(t, otherFence)
	require.NotContains(t, otherReason, "child join")
	require.NotContains(t, otherMessage, "child join")
}
