// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

func (s *EchoPrtSuite) TestPublisherRepostsExpiredRootJoinCancellation() {
	s.requirePublisherPolicy(model.DefaultBlock_Latest)
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	defer cancel()
	t, r := s.T(), s.Require()
	client := s.ethClient
	proxy := s.publisherProxy()
	stopCollectionNode(t)
	s.appName = uniqueAppName("publisher-cancel-join")
	root := deployPublisherRoot(ctx, t, client, s.appName)
	signer := publisherSigner(ctx, t, client)
	joinSelector := publisherSelector(t, "joinTournament")
	setAnvilAutomine(ctx, t, false)

	isJoin := func(tx *types.Transaction) bool {
		return tx != nil && tx.To() != nil && *tx.To() == root.address && bytes.HasPrefix(tx.Data(), joinSelector)
	}
	// Hold the first account read after the join POST. The publisher keeps
	// the join while the test removes its bytes and advances the chain.
	var joinPosted bool // The proxy calls the matcher with its lock held.
	nonces := proxy.hold(func(request publisherRPCRequest) bool {
		if isJoin(publisherPostedTransaction(request)) {
			joinPosted = true
		}
		return joinPosted && request.isNonce(signer)
	})
	defer nonces.release()
	startPublisherNode(t, proxy, "20", "1")
	node := sharedNode
	epoch := root.computed(ctx, t)
	first := proxy.waitRecord(ctx, t, 0, "the original join must reach the Anvil pool", func(record publisherRPCRecord) bool {
		return record.succeeded() && isJoin(publisherPostedTransaction(record.publisherRPCRequest))
	})
	join := publisherPostedTransaction(first.publisherRPCRequest)
	var accepted common.Hash
	r.NoError(json.Unmarshal(first.response.Result, &accepted))
	r.Equal(join.Hash(), accepted)
	requireSentryTransactionSender(t, join, signer)
	requireSentryPending(ctx, t, client, join)
	held := nonces.next(ctx, t)
	r.Greater(held.index, first.index)
	r.NoError(anvilRPC(ctx, "anvil_dropTransaction", join.Hash()))
	_, _, err := client.TransactionByHash(ctx, join.Hash())
	r.ErrorIs(err, ethereum.NotFound)

	// The contract still accepts joins at this head, but the next block is
	// too late. The observer therefore has no tournament closure to report.
	publisherMineTo(ctx, t, client, root.close-1)
	head, err := client.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Equal(root.close-1, head.Number.Uint64())
	opts := &bind.CallOpts{Context: ctx, BlockHash: head.Hash()}
	standing, err := root.root.TournamentStanding(opts)
	r.NoError(err)
	r.True(standing.AcceptsJoins)
	commitment, err := root.root.CommitmentStanding(opts, *epoch.Commitment)
	r.NoError(err)
	r.False(commitment.Joined)
	minedNonce, err := client.NonceAtHash(ctx, signer, head.Hash())
	r.NoError(err)
	r.Equal(join.Nonce(), minedNonce)
	nonces.release()

	firstNeutral := proxy.waitRecord(ctx, t, held.index+1, "publish the cancellation", func(record publisherRPCRecord) bool {
		if !record.succeeded() {
			return false
		}
		tx := publisherPostedTransaction(record.publisherRPCRequest)
		return tx != nil && tx.To() != nil && *tx.To() == signer && tx.Nonce() == join.Nonce()
	})
	neutral := publisherPostedTransaction(firstNeutral.publisherRPCRequest)
	requireSentryTransactionSender(t, neutral, signer)
	r.Equal(uint64(21_000), neutral.Gas())
	r.Zero(neutral.Value().Sign())
	r.Empty(neutral.Data())
	requireSentryPending(ctx, t, client, neutral)

	repostCtx, stopRepost := context.WithTimeout(ctx, 15*time.Second)
	defer stopRepost()
	repost := proxy.waitRecord(repostCtx, t, firstNeutral.index+1, "repost the held cancellation at the same head",
		func(record publisherRPCRecord) bool {
			tx := publisherPostedTransaction(record.publisherRPCRequest)
			return tx != nil && tx.Hash() == neutral.Hash() && len(record.response.ID) != 0 && !bytes.Equal(record.ID, firstNeutral.ID)
		})
	// A transport retry repeats the same RPC request. The next publisher
	// pass reads the account for selection and for the fresh recheck.
	accountReads := 0
	for _, record := range proxy.recordsSince(firstNeutral.index + 1) {
		if record.index >= repost.index {
			break
		}
		if record.succeeded() && record.isNonce(signer) && record.block().Hash == head.Hash() {
			accountReads++
		}
	}
	r.GreaterOrEqual(accountReads, 2, "select and recheck the cancellation at the fixed head")
	r.Equal(firstNeutral.Params[0], repost.Params[0], "the publisher must reuse the signed bytes")
	requireSentryPending(ctx, t, client, neutral)
	still, err := client.HeaderByNumber(ctx, nil)
	r.NoError(err)
	r.Equal(head.Hash(), still.Hash())
	r.Same(node, sharedNode)
	t.Logf("publisher canceled expired join %s and reposted %s at nonce %d, head %d", join.Hash(), neutral.Hash(),
		neutral.Nonce(), head.Number.Uint64())
}

func publisherPostedTransaction(request publisherRPCRequest) *types.Transaction {
	if request.Method != rpcSendRawTransaction || len(request.Params) != 1 {
		return nil
	}
	var wire hexutil.Bytes
	var tx types.Transaction
	if json.Unmarshal(request.Params[0], &wire) != nil || tx.UnmarshalBinary(wire) != nil {
		return nil
	}
	return &tx
}
