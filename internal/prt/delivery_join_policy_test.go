// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (f *deliveryFixture) chainRef(number uint64) txsender.BlockRef {
	return txsender.BlockRef{Number: number, Hash: f.backend.headers[number].Hash()}
}

func expectDeliveryHeaders(client *ethClientMock, backend *deliveryBackendFake) {
	client.On("HeaderByNumber", mock.Anything,
		mock.MatchedBy(func(number *big.Int) bool { return number != nil && number.IsUint64() })).
		Return(func(_ context.Context, number *big.Int) *types.Header {
			return backend.headers[number.Uint64()]
		}, nil).Maybe()
}

type advancingJoinBackend struct {
	*deliveryBackendFake
	policyBlock txsender.BlockRef
	headReads   []uint64
}

func (b *advancingJoinBackend) readHead() *types.Header {
	number := b.latest
	// The first tag sees the parent. The next tag sees its canonical child.
	if len(b.headReads) == 0 {
		number = b.policyBlock.Number
	}
	b.headReads = append(b.headReads, number)
	return types.CopyHeader(b.headers[number])
}

func (b *advancingJoinBackend) Header(_ context.Context, _ string) (*types.Header, error) {
	return b.readHead(), nil
}

func (b *advancingJoinBackend) Nonce(_ context.Context, _ common.Address, ref txsender.BlockRef) (uint64, error) {
	if ref.Number == b.latest {
		return b.nonce + 1, nil
	}
	return b.nonce, nil
}

func (f *joinInclusionFixture) advanceDuringObservation(t *testing.T) *advancingJoinBackend {
	t.Helper()
	oldHead := f.block
	next := oldHead.Number + 1
	// The block after next is the last eligible block for this join.
	f.descriptor.Allowance = next + 2 - f.descriptor.StartInstant
	root := f.repo.publishedRoots[f.app.IApplicationAddress.Hex()+f.epoch.TournamentAddress.Hex()]
	root.Allowance = f.descriptor.Allowance
	f.views(true)
	updatePRTView(f.deliveryFixture, next, daveConsensusSnapshotForJoin(f.epoch))
	f.backend.headers[next].ParentHash = oldHead.Hash
	f.block = f.chainRef(next)

	backend := &advancingJoinBackend{deliveryBackendFake: f.backend, policyBlock: oldHead}
	f.d.defaultBlock = model.DefaultBlock_Finalized
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(func(context.Context, *big.Int) *types.Header { return backend.readHead() }, nil)
	f.d.client = client
	f.d.deliveryBackend = backend
	sender, err := txsender.New[actionID](backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	f.d.sender = sender
	return backend
}

func TestPRTRootJoinAcquiresPolicyBeforeActionBlock(t *testing.T) {
	f := newJoinInclusionFixture(t)
	backend := f.advanceDuringObservation(t)
	var preflights []txsender.BlockRef
	f.backend.onPreflight = func(_ context.Context, _ ethereum.CallMsg, ref txsender.BlockRef) error {
		preflights = append(preflights, ref)
		return nil
	}

	err := f.d.tick(t.Context())
	require.GreaterOrEqual(t, len(backend.headReads), 2)
	require.Equal(t, []uint64{backend.policyBlock.Number, f.block.Number}, backend.headReads[:2])
	require.NoError(t, err)
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, f.epoch.TournamentAddress, tx.To())
	require.Equal(t, big.NewInt(50), tx.Value())
	require.Equal(t, f.backend.nonce+1, tx.Nonce())
	require.NotEmpty(t, preflights)
	for _, ref := range preflights {
		require.Equal(t, f.block, ref, "simulate the join at the fresh action block")
	}
}

func TestPRTPendingRootJoinKeepsPolicyWhenReplicaRemainsBehind(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	ctx := t.Context()
	originalPolicy := f.chainRef(100)
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	tag := big.NewInt(rpc.FinalizedBlockNumber.Int64())
	client.On("HeaderByNumber", mock.Anything, tag).Return(f.backend.headers[originalPolicy.Number], nil).Once()
	f.d.client = client
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.raw, 1, "publish the join with a certified policy")

	next := f.block.Number + 1
	f.backend.advance(next)
	f.backend.latest = f.block.Number
	laterPolicy := f.chainRef(next)
	client.On("HeaderByNumber", mock.Anything, tag).Return(f.backend.headers[next], nil).Twice()
	for pass := 1; pass <= 2; pass++ {
		err := f.d.tick(ctx)
		require.Equal(t, laterPolicy, f.d.observedFacts, "the later policy is valid but ahead of the action block")
		require.NoError(t, err, "rebroadcast in lagging pass %d", pass)
		require.Len(t, f.backend.raw, pass+1, "rebroadcast in lagging pass %d", pass)
		require.Equal(t, f.backend.raw[0], f.backend.raw[pass], "keep the same signed join")
		require.Equal(t, originalPolicy, f.d.heldPolicy, "keep the certified policy for the current join")
	}
	client.AssertExpectations(t)
}

func TestPRTPendingNeutralRootJoinKeepsOriginalPolicy(t *testing.T) {
	f, join, view := preparePRTAction(t, joinTournament)
	require.False(t, view.stage.IsFinished, "the tournament remains open")
	f.backend.advance(101)
	f.backend.latest = f.block.Number
	assertPRTNeutralContinuation(t, f, view, join.To, "joinTournament", 100, func() {
		updatePRTView(f, join.Deadline, view)
	})
}

func assertPRTNeutralContinuation(
	t *testing.T, f *deliveryFixture, view daveConsensusSnapshot, target common.Address, method string,
	policyHeight uint64, makeObsolete func(),
) {
	t.Helper()
	ctx := t.Context()
	originalPolicy, laterPolicy := f.chainRef(policyHeight), f.chainRef(policyHeight+1)
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	tag := big.NewInt(rpc.FinalizedBlockNumber.Int64())
	client.On("HeaderByNumber", mock.Anything, tag).Return(f.backend.headers[originalPolicy.Number], nil).Once()
	client.On("HeaderByNumber", mock.Anything, tag).Return(f.backend.headers[laterPolicy.Number], nil)
	f.d.client = client

	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 1, "publish the ordinary action")
	ordinary := f.backend.published[0]
	require.Equal(t, &target, ordinary.To())
	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(ordinary.Data()), 4)
	require.Equal(t, contract.Methods[method].ID, ordinary.Data()[:4])
	require.Equal(t, originalPolicy, f.d.heldPolicy)
	action := f.d.heldAction
	require.Equal(t, target, action.Target)

	makeObsolete()
	// The watermark advances. A neutral POST must keep the action's own anchor.

	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 2, "publish the first neutral cancellation")
	neutral := f.backend.published[1]
	checkNeutral := func(tx *types.Transaction) {
		t.Helper()
		recipient := f.d.txOptsFactory.From()
		require.Equal(t, &recipient, tx.To())
		require.Equal(t, ordinary.Nonce(), tx.Nonce())
		require.Empty(t, tx.Data())
		require.Zero(t, tx.Value().Sign())
	}
	checkNeutral(neutral)

	require.NoError(t, f.d.tick(ctx), "recheck obsolescence and retransmit the pending neutral cancellation")
	require.Len(t, f.backend.published, 3)
	require.Equal(t, f.backend.raw[1], f.backend.raw[2], "an unchanged quote retransmits the same signed bytes")

	// A higher base fee makes the pending quote unusable and requires a fee replacement.
	next := f.block.Number + 1
	updatePRTView(f, next, view)
	f.backend.headers[next].BaseFee = big.NewInt(10)
	f.block = f.chainRef(next)
	require.NoError(t, f.d.tick(ctx), "recheck obsolescence before replacing the neutral quote")
	require.Len(t, f.backend.published, 4)
	bumped := f.backend.published[3]
	checkNeutral(bumped)
	require.Positive(t, bumped.GasFeeCap().Cmp(neutral.GasFeeCap()))
	require.Positive(t, bumped.GasTipCap().Cmp(neutral.GasTipCap()))
	require.Equal(t, laterPolicy, f.d.observedFacts)
	require.Equal(t, action, f.d.heldAction)
	require.Equal(t, originalPolicy, f.d.heldPolicy, "a neutral POST must not record a new anchor")
}
