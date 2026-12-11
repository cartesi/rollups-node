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
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type advancingJoinBackend struct {
	*deliveryBackendFake
	readHead func() *types.Header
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

func TestPRTRootJoinAcquiresPolicyBeforeActionBlock(t *testing.T) {
	f := newJoinInclusionFixture(t)
	oldHead := f.block
	nextBlock := oldHead.Number + 1
	// The block after nextBlock is the last eligible block for this join.
	f.descriptor.Allowance = nextBlock + 2 - f.descriptor.StartInstant
	root := f.repo.publishedRoots[f.app.IApplicationAddress.Hex()+f.epoch.TournamentAddress.Hex()]
	root.Allowance = f.descriptor.Allowance
	f.epoch.CommitmentProof[0] = common.HexToHash("0x42")
	setFixtureCommitment(f.epoch)
	f.views(true)
	updatePRTView(f.deliveryFixture, nextBlock, daveConsensusSnapshotForJoin(f.epoch))
	require.Equal(t, oldHead.Hash, f.backend.headers[nextBlock].ParentHash)

	f.d.defaultBlock = model.DefaultBlock_Finalized
	var headReads []uint64
	readHead := func() *types.Header {
		number := nextBlock
		// Both tags follow the same chain. Whichever tag is read first sees
		// the parent. The next tag read sees its canonical child.
		if len(headReads) == 0 {
			number = oldHead.Number
		}
		headReads = append(headReads, number)
		return types.CopyHeader(f.backend.headers[number])
	}
	client := &ethClientMock{}
	expectDeliveryHeaders(client, f.backend)
	client.On("HeaderByNumber", mock.Anything, big.NewInt(rpc.FinalizedBlockNumber.Int64())).
		Return(func(context.Context, *big.Int) *types.Header { return readHead() }, nil)
	f.d.client = client
	backend := &advancingJoinBackend{deliveryBackendFake: f.backend, readHead: readHead}
	f.d.deliveryBackend = backend
	sender, err := txsender.New[actionID](backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	f.d.sender = sender
	var preflights []txsender.BlockRef
	f.backend.onPreflight = func(_ context.Context, _ ethereum.CallMsg, ref txsender.BlockRef) error {
		preflights = append(preflights, ref)
		return nil
	}

	err = f.d.tick(t.Context())
	require.GreaterOrEqual(t, len(headReads), 2)
	require.Equal(t, []uint64{oldHead.Number, nextBlock}, headReads[:2])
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
	f.adapter.AssertCalled(t, "BondValue", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == oldHead.Hash && opts.BlockNumber == nil && !opts.Pending
	}))
	f.adapter.AssertNotCalled(t, "BondValue", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.block.Hash
	}))
	f.adapter.AssertCalled(t, "Standing", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.block.Hash && opts.BlockNumber == nil && !opts.Pending
	}))

	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method := contract.Methods["joinTournament"]
	data := tx.Data()
	require.GreaterOrEqual(t, len(data), len(method.ID))
	require.Equal(t, method.ID, data[:len(method.ID)])
	args, err := method.Inputs.Unpack(data[len(method.ID):])
	require.NoError(t, err)
	proof := make([][32]byte, len(f.epoch.CommitmentProof))
	for i, sibling := range f.epoch.CommitmentProof {
		proof[i] = sibling
	}
	last := len(proof) - 1
	right := *f.epoch.MachineHash
	for _, sibling := range proof[:last] {
		right = crypto.Keccak256Hash(sibling[:], right[:])
	}
	require.Equal(t, []any{[32]byte(*f.epoch.MachineHash), proof, proof[last], [32]byte(right)}, args)
}
