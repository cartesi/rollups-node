// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestPRTRequeuedJoinKeepsAnchorWhenDiscoveryPolicyCannotFollowHead(t *testing.T) {
	for _, test := range []struct {
		name  string
		ahead bool
	}{
		{name: "discovery height ahead of action replica", ahead: true},
		{name: "discovery hash absent from action branch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, join, view := preparePRTAction(t, joinTournament)
			previous := f.block
			updatePRTView(f, previous.Number+1, view)
			anchor := f.chainRef(100)
			discovery := f.chainRef(105)
			if test.ahead {
				f.backend.advance(f.block.Number + 1)
				previous = f.chainRef(f.block.Number + 1)
				discovery = previous
			} else {
				foreign := types.CopyHeader(f.backend.headers[discovery.Number])
				foreign.Extra = []byte("discovery replica branch")
				discovery.Hash = foreign.Hash()
			}
			f.d.heldAction, f.d.heldPolicy = join.Key, anchor
			current := &txsender.Current[actionID]{Action: join.Key}

			// The previous attempt found a higher priority before it could POST.
			// The pass requeues the held join behind the newly preferred candidate.
			fresh := join
			fresh.Key.ApplicationID++
			fresh.Deadline--
			pass := &deliveryPass{
				delivery: f.d, planned: true, plannedAt: previous, joinInventoryHead: previous,
				planningPolicy: discovery, heldAttempted: true, candidates: []plannedAction{fresh, join},
			}

			decision, err := pass.Next(t.Context(), f.block, current)
			require.NoError(t, err)
			require.ErrorIs(t, pass.planErr, txsender.ErrInconclusive, "the discovery pair must be rejected")
			require.NotNil(t, pass.selected, "the failed discovery pair must leave the held join eligible")
			require.Equal(t, join.Key, pass.selected.Key)
			require.Equal(t, join.Data, pass.selected.Data)
			require.Equal(t, anchor, pass.selectedPolicy)
			require.Equal(t, txsender.Publish(pass.selected.Key, pass.selected.Request), decision)
		})
	}
}
