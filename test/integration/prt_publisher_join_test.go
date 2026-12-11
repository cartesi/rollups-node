// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
)

func (s *EchoPrtSuite) TestPublisherJoinsWithoutRootProjection() {
	s.requirePublisherPolicy(model.DefaultBlock_Latest)
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	s.appName = uniqueAppName("publisher-no-root")
	f := deployPublisherRoot(ctx, t, s.ethClient, s.appName)
	counter := publisherSelector(t, "getCommitmentJoinedCount")
	projection := proxy.hold(func(request publisherRPCRequest) bool { return request.isCall(f.address, counter) })
	repo := publisherRepository(ctx, t)
	startPublisherNode(t, proxy, "0.75", "1")
	epoch := f.computed(ctx, t)
	// The first observation can reach the blocked projection before the
	// Advancer records its identity. Restart with the persisted identity
	// and keep the projection blocked across both processes.
	startPublisherNode(t, proxy, "0.75", "1")
	receipt := f.requireJoin(ctx, t, s.ethClient, proxy, 0, epoch)
	row, err := repo.GetTournament(ctx, f.name, f.address.Hex())
	r.NoError(err)
	r.Nil(row, "the root projection must still be absent after the mined join")
	t.Logf("publisher joined %s before root projection, tx=%s block=%d", f.address, receipt.TxHash, receipt.BlockNumber)
	projection.release()
}

func (s *EchoPrtSuite) TestPublisherJoinsWhileChainAdvances() {
	s.requirePublisherPolicy(model.DefaultBlock_Latest)
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	client := s.ethClient
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	s.appName = uniqueAppName("publisher-moving-chain")
	f := deployPublisherRoot(ctx, t, client, s.appName)
	r.NoError(anvilMine(ctx, 1))
	head, err := client.HeaderByNumber(ctx, nil)
	r.NoError(err)
	signer := publisherSigner(ctx, t, client)
	nonces := proxy.hold(func(request publisherRPCRequest) bool { return request.isNonce(signer) })

	startPublisherNode(t, proxy, "20", "1")
	node := sharedNode
	round := waitPublisherSenderRound(ctx, t, signer, head.Hash(), nonces)
	epoch := f.computed(ctx, t)
	repo := publisherRepository(ctx, t)
	publisherCursor(ctx, t, repo, f.name, f.address, head.Number.Uint64())
	standing, err := f.root.CommitmentStanding(&bind.CallOpts{Context: ctx, BlockHash: head.Hash()}, *epoch.Commitment)
	r.NoError(err)
	r.False(standing.Joined, "the first turn must have a fresh root join to send")

	// The publisher already read its action head when it requested this
	// nonce. Let a real block elapse before it finishes reading the account.
	// If it fetches the policy head afterwards, that head is too new for
	// this turn. Leave interval mining on through the receipt.
	setAnvilAutomine(ctx, t, false)
	setAnvilIntervalMining(ctx, t, 1)
	var advanced uint64
	r.NoError(pollUntil(ctx, 50*time.Millisecond, func() (bool, error) {
		var err error
		advanced, err = client.BlockNumber(ctx)
		return advanced > head.Number.Uint64(), err
	}))
	r.Less(advanced+1, f.close, "the tournament must still admit an inclusion")
	round.first.allow()

	// Require the original turn to reach exact preflight before the fresh
	// account check. A join from a later retry would hide the lost turn.
	simulation := round.allowRecheck(ctx, t, proxy, f.address, publisherSelector(t, "joinTournament"))
	receipt := f.requireJoin(ctx, t, client, proxy, simulation.index, epoch)
	block := receipt.BlockNumber.Uint64()
	r.Greater(block, advanced)
	canonical, err := client.HeaderByNumber(ctx, receipt.BlockNumber)
	r.NoError(err)
	r.Equal(receipt.BlockHash, canonical.Hash())

	joins, err := f.root.FilterCommitmentJoined(&bind.FilterOpts{Start: block, End: &block, Context: ctx},
		[][32]byte{*epoch.Commitment}, []common.Address{signer})
	r.NoError(err)
	defer joins.Close()
	r.True(joins.Next(), "the local commitment must join in the canonical receipt")
	r.Equal(receipt.TxHash, joins.Event.Raw.TxHash)
	r.Equal(receipt.BlockHash, joins.Event.Raw.BlockHash)
	r.False(joins.Event.Raw.Removed)
	r.False(joins.Next())
	r.NoError(joins.Error())
	r.Same(node, sharedNode, "the node stays up while the chain advances and the join lands")
	t.Logf("publisher sampled block %d, waited through %d, and joined at %d before close %d",
		head.Number.Uint64(), advanced, block, f.close)
}
