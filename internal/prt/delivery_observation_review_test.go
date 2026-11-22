// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTStageAndAcceptRequirePolicyAncestry(t *testing.T) {
	for _, kind := range []actionKind{stageTournament, acceptTournament} {
		for _, path := range []string{"discovery", "revalidation"} {
			t.Run(actionName(kind)+"/"+path, func(t *testing.T) {
				f, pending, _ := preparePRTAction(t, kind)
				ctx := t.Context()
				plan := func(policy txsender.BlockRef) (*plannedAction, error) {
					if path == "discovery" {
						return f.d.planAction(ctx, f.app, kind, f.block, policy)
					}
					return f.d.planEpochAction(ctx, f.app, kind, f.block, policy, &pending.Key)
				}
				policy := f.chainRef(100)
				require.Less(t, policy.Number, f.block.Number)
				valid, err := plan(policy)
				require.NoError(t, err)
				require.NotNil(t, valid, "this path otherwise has a useful action")
				require.Equal(t, pending.Key, valid.Key)

				foreign := types.CopyHeader(f.backend.headers[policy.Number])
				foreign.Extra = []byte("another block at the policy height")
				wrong := txsender.BlockRef{Number: policy.Number, Hash: foreign.Hash()}
				invalid, err := plan(wrong)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Nil(t, invalid)
			})
		}
	}
}
