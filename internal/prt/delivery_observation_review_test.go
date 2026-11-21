// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTIdleTickDoesNotReadPolicyAncestry(t *testing.T) {
	for _, test := range []struct {
		blockPolicy model.DefaultBlock
		tag         rpc.BlockNumber
	}{
		{model.DefaultBlock_Safe, rpc.SafeBlockNumber},
		{model.DefaultBlock_Finalized, rpc.FinalizedBlockNumber},
	} {
		t.Run(test.tag.String(), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.repo.apps = nil
			f.d.defaultBlock = test.blockPolicy
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			fixed := f.chainRef(100)
			client := &ethClientMock{}
			client.On("HeaderByNumber", mock.Anything, big.NewInt(test.tag.Int64())).
				Return(f.backend.headers[fixed.Number], nil)
			var reads []uint64
			client.On("HeaderByNumber", mock.Anything, mock.MatchedBy(func(number *big.Int) bool {
				return number != nil && number.IsUint64()
			})).Return(func(_ context.Context, number *big.Int) *types.Header {
				height := number.Uint64()
				reads = append(reads, height)
				return f.backend.headers[height]
			}, nil)
			f.d.client = client

			for range 2 {
				reads = nil
				require.NoError(t, f.d.tick(t.Context()))
				require.NotEmpty(t, reads, "the policy header must still be verified by number")
				for _, height := range reads {
					require.Equal(t, fixed.Number, height, "idle tick read ancestry at heights %v", reads)
				}
				f.backend.advance(f.backend.latest + 2)
			}
			require.Empty(t, f.backend.published)
		})
	}
}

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

func TestPRTPublisherFinalityContradictionCancelsActiveReplay(t *testing.T) {
	f := newDeliveryFixture(t)
	f.repo.apps = nil
	ctx := t.Context()
	valid, err := f.d.observationReference(ctx)
	require.NoError(t, err)
	require.Equal(t, f.chainRef(100), valid)

	runtime, cancelRuntime := context.WithCancel(ctx)
	defer cancelRuntime()
	stored, cancelStored := context.WithCancel(ctx)
	defer cancelStored()
	f.d.disputeWorker = &disputeWorker{active: &activeDisputeWork{cancel: cancelRuntime}}
	f.d.storedDisputeWorker = &disputeWorker{active: &activeDisputeWork{cancel: cancelStored}}
	f.backend.advance(111)
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(f.backend.headers[111], nil).Once()
	f.d.client = client
	conflict := types.CopyHeader(f.backend.headers[valid.Number])
	conflict.Extra = []byte("inconsistent finalized history")
	f.backend.headers[valid.Number] = conflict

	require.ErrorIs(t, f.d.tick(ctx), txsender.ErrFinality)
	require.True(t, f.d.publicationStopped())
	require.Empty(t, f.backend.headerReads, "finality fails during policy capture, before account lookup")
	require.Empty(t, f.backend.published)
	require.ErrorIs(t, runtime.Err(), context.Canceled, "cancel the machine replay")
	require.ErrorIs(t, stored.Err(), context.Canceled, "cancel the stored replay")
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
