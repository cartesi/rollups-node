// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// Observe the pending action's next assembly against a new, controlled head.
// The proxy holds only the initial POST, so the node faces no artificial read
// delay during the measurement.
func (f *collectionFixture) measurePendingStoredAction(
	rpc *publisherRPCProxy, first *publisherRPCGate, target common.Address, deadline uint64,
) {
	f.t.Helper()
	defer first.release()
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	hit := first.next(ctx, f.t)
	want := signedTournamentCall(hit.query, f.signer, target)
	f.r.NotEmpty(want)

	// The deadline is exclusive. Reserve one preparation block and three
	// publication blocks, the devnet's configured allowance for proof calls.
	const preparation, publication = 1, 3
	f.r.Greater(deadline, uint64(2+preparation+publication))
	lastUsefulHead := deadline - 1 - preparation - publication
	setAnvilIntervalMining(ctx, f.t, 0)
	defer func() {
		reset, release := context.WithTimeout(context.Background(), 10*time.Second)
		defer release()
		setAnvilAutomine(reset, f.t, true)
		setAnvilIntervalMining(reset, f.t, 1)
	}()
	setAnvilAutomine(ctx, f.t, false)
	sampleHead := f.head() + 1
	f.r.Less(sampleHead, lastUsefulHead)
	f.r.NoError(anvilMine(ctx, 1))
	header, err := f.client.HeaderByNumber(ctx, nil)
	f.r.NoError(err)
	f.r.Equal(sampleHead, header.Number.Uint64())
	trace := collectionProcessTraceCount(f.proxy, f.t)

	started := time.Now()
	hit.allow()
	first.release()
	posted := rpc.waitRecord(ctx, f.t, hit.index, "accept initial raw transaction", func(record publisherRPCRecord) bool {
		return record.index == hit.index && len(record.response.Result) != 0 && len(record.response.Error) == 0
	})
	var txHash common.Hash
	f.r.NoError(json.Unmarshal(posted.response.Result, &txHash))
	pending, isPending, err := f.client.TransactionByHash(ctx, txHash)
	f.r.NoError(err)
	f.r.True(isPending)
	f.r.NotNil(pending)
	f.r.Equal(want, pending.Data())
	rpc.waitRecord(ctx, f.t, hit.index+1, "simulate pending action at new head", func(record publisherRPCRecord) bool {
		call := record.call()
		return record.Method == rpcCall && record.block().Hash == header.Hash() && len(record.response.Result) != 0 &&
			len(record.response.Error) == 0 && call.To == target && call.From == f.signer && bytes.Equal(call.Input, want)
	})
	elapsed := time.Since(started)
	f.r.Equal(sampleHead, f.head())
	f.r.Equal(trace, collectionProcessTraceCount(f.proxy, f.t), "a pending move with durable artifacts does not use the emulator")
	f.t.Logf("pending stored action simulated in %s at head %d before last useful head %d and contract deadline %d",
		elapsed, sampleHead, lastUsefulHead, deadline)
	f.r.NoError(anvilMine(ctx, 1))
}
