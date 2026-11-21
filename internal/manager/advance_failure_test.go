// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"errors"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/stretchr/testify/require"
)

func TestAdvanceLimitFailureReasonUsesTheRunningLimit(t *testing.T) {
	app := &model.Application{
		ConsensusType:       model.Consensus_PRT,
		ExecutionParameters: model.ExecutionParameters{AdvanceMaxDeadline: 7 * time.Second},
	}
	err := errors.Join(&machine.AdvanceDeadlineError{Limit: 2 * time.Second}, errors.New("fork close also failed"))
	reason := AdvanceLimitFailureReason(app, err)
	require.Contains(t, reason, "advance_max_deadline=2s")
	require.Contains(t, reason, "Keep the application enabled.")
	require.NotContains(t, reason, "restart the Advancer")
	require.Contains(t, reason,
		"While the application is FAILED, this version of the node sends no new root join, stage or accept for any epoch.")
	require.Contains(t, reason, "do not clear FAILED")
	require.Contains(t, reason, "Ask the guardian to foreclose before a false result is accepted.")

	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		app.ConsensusType = consensus
		reason = AdvanceLimitFailureReason(app, err)
		require.Contains(t, reason, "Keep the application enabled.")
		require.Contains(t, reason, "the node does not submit claims for it")
		require.NotContains(t, reason, "restart the Advancer")
		require.Contains(t, reason, "do not clear FAILED")
		require.Contains(t, reason, "Ask the guardian to foreclose before a false result is accepted.")
	}
	require.Empty(t, AdvanceLimitFailureReason(app, machine.ErrDeadlineExceeded))
	require.Empty(t, AdvanceLimitFailureReason(app, machine.ErrMcycleOverflow))
	cycleReason := AdvanceLimitFailureReason(app, &machine.AdvanceCycleLimitError{Limit: 12000})
	require.Contains(t, cycleReason, "advance_max_cycles=12000")
}
