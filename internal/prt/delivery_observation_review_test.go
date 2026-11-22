// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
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

func TestPRTPendingRootJoinKeepsPolicyWhenReplicaRemainsBehind(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	ctx := t.Context()
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.raw, 1, "publish the join with a certified policy")

	next := f.block.Number + 1
	f.backend.advance(next)
	f.backend.latest = f.block.Number
	laterPolicy := f.chainRef(next)
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(f.backend.headers[next], nil).Twice()
	f.d.client = client

	for pass := 1; pass <= 2; pass++ {
		err := f.d.tick(ctx)
		require.Equal(t, laterPolicy, f.d.observedFacts, "the later policy is valid but ahead of the action block")
		require.NoError(t, err, "rebroadcast in lagging pass %d", pass)
		require.Len(t, f.backend.raw, pass+1, "rebroadcast in lagging pass %d", pass)
		require.Equal(t, f.backend.raw[0], f.backend.raw[pass], "keep the same signed join")
	}
	client.AssertExpectations(t)
}
