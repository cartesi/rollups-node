// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTRejectsFreshChildJoinForRestOfPassAfterPolicyAheadOfAction(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
	live := newLiveChildFixture(t, f, 15)
	tree := merkle.TreeLeaf(live.end).Iterated(childDisputeHeight)
	left, right, err := tree.Subtrees.Children()
	require.NoError(t, err)
	store := &childPlannerStore{saved: &repository.ChildCollection{Opening: repository.ChildOpening{
		Attempt: 1, Root: tree.RootHash, Left: left.RootHash, Right: right.RootHash,
		InitialHash: live.desc.InitialHash, FinalStateHash: live.end,
	}}}
	f.d.childOpenings, f.d.childArtifacts, f.d.childAttempts = store, store, store
	f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
	seedRoot := func() {
		parent := *live.parent
		parent.Snapshot.AsOfBlock = f.block.Number
		live.child.Snapshot.AsOfBlock = f.block.Number
		key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: live.root.Address, head: f.block}
		f.d.recentDisputeRoots[key] = recentTournament{
			generation: common.Hash{0x51}, children: []*itournament.ITournamentNewInnerTournament{live.event},
			batch: &repository.TournamentEventBatch{
				Tournament: live.root, Matches: []*model.Match{&parent},
				Commitments: []*model.Commitment{{Commitment: live.local, FinalStateHash: *f.epoch.MachineHash},
					{Commitment: live.rival}},
			},
		}
	}
	seedRoot()

	// The policy endpoint has a canonical block the action endpoint has yet to provide.
	original := f.block
	f.backend.advance(original.Number + 1)
	policy := f.chainRef(original.Number + 1)
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(f.backend.headers[policy.Number], nil).Once()
	f.d.client = client

	ctx := t.Context()
	pass := &deliveryPass{delivery: f.d}
	pass.capturePolicy(ctx)
	_, firstErr := pass.Next(ctx, original, nil)
	require.ErrorIs(t, firstErr, txsender.ErrInconclusive)
	require.ErrorContains(t, firstErr, "is ahead of action block")
	require.Equal(t, policy, f.d.observedFacts, "the policy tag itself was valid")
	require.Equal(t, original, f.d.defensesScannedAt)
	require.Nil(t, f.d.storedDisputeWorker.best)

	updatePRTView(f, policy.Number, live.view)
	seedRoot()
	_, laterErr := pass.Next(ctx, f.block, nil)
	require.ErrorIs(t, laterErr, txsender.ErrInconclusive)
	require.ErrorContains(t, laterErr, firstErr.Error())
	require.Equal(t, policy, f.d.defensesScannedAt, "scan again when the action head catches up")
	require.Nil(t, f.d.storedDisputeWorker.best, "the watermark cannot authorize preparing a first child join")

	// At this same head a scan with valid policy can prepare the child join.
	_, err = f.d.scanDisputeCandidates(ctx, f.block, policy, nil)
	require.NoError(t, err)
	require.NotNil(t, f.d.storedDisputeWorker.best)
	require.Equal(t, live.child.Address, f.d.storedDisputeWorker.best.key.tournament)
}
