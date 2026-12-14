// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestPrtLeafWitnessRetriesAfterFundingWithoutReplay(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	f := newCollectionFixtureWithTemplate(t, 0, collectionProxyOptions{}, path, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	f.joinLocal()
	peer, _ := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	frontier := f.advanceEqualToSeal(f.child, id, f.badState)
	f.r.Equal(model.CommitmentSideTwo, frontier.Responder)
	f.r.Zero(frontier.SegmentStartPosition.Sign())

	balance, err := f.client.BalanceAt(f.ctx, f.signer, nil)
	f.r.NoError(err)
	f.r.Positive(balance.Sign())
	restore := func(ctx context.Context) error {
		return anvilSetBalance(ctx, f.signer.Hex(), hexutil.EncodeBig(balance))
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, restore(ctx))
	})
	f.r.NoError(anvilSetBalance(f.ctx, f.signer.Hex(), "0x0"))
	f.addError("prt_dispute_insufficient_funds", f.child.address, "", false)
	before := len(f.proxy.events(t))
	offset := f.logOffset()
	mark := rpc.recordCount()
	sealed := f.receipt(f.child.contract.SealLeafMatch(f.actors[0], id, f.badState, f.badState, f.begin, nil))
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	var sawSeal bool
	for _, log := range sealed.Logs {
		event, err := f.child.contract.ParseLeafMatchSealed(*log)
		if err == nil && log.Address == f.child.address {
			f.r.Equal(match, common.Hash(event.MatchIdHash))
			f.r.Equal(f.begin, common.Hash(event.AgreeState))
			sawSeal = true
		}
	}
	f.r.True(sawSeal)
	f.poll("sealed leaf reaches the balance refusal", time.Minute, func() (bool, error) {
		view, err := f.snapshot(f.child, id)
		if err != nil || view.Phase != model.MatchPhaseSealed {
			return false, err
		}
		lines := f.scanLog(offset, "prt_dispute_insufficient_funds", "match="+match.Hex(), "signer="+f.signer.Hex(), "available_wei=0")
		return len(lines) != 0, nil
	})
	f.requireNoMove("winLeafMatch", &id, sealed.BlockNumber.Uint64())
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	selector := abi.Methods["winLeafMatch"].ID
	step := func(request publisherRPCRequest) bool {
		data := signedTournamentCall(request, f.signer, f.child.address)
		return len(data) >= 68 && bytes.HasPrefix(data, selector) &&
			bytes.Equal(data[4:36], id.CommitmentOne[:]) && bytes.Equal(data[36:68], id.CommitmentTwo[:])
	}
	for _, record := range rpc.recordsSince(mark) {
		f.r.False(step(record.publisherRPCRequest), "the refused transaction never reached eth_sendRawTransaction")
	}
	f.r.NoError(restore(f.ctx))
	_, receipt := f.waitNodeTx(f.child, "winLeafMatch", &id, sealed.BlockNumber.Uint64(), time.Minute)
	f.r.True(slices.ContainsFunc(rpc.recordsSince(mark), func(record publisherRPCRecord) bool {
		return step(record.publisherRPCRequest)
	}), "the proxy observes the funded step")
	f.requireStepReceipt(receipt, id, model.CommitmentSideOne)
	var sessions []int
	for _, event := range f.proxy.events(t)[before:] {
		if event.Kind == childProxyStarted {
			sessions = append(sessions, event.PID)
		}
	}
	f.r.Len(sessions, 1, "the funded retry uses the witness from the first refusal")
}

func TestPrtLeafWitnessDiscardedOnMatchEvent(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	f := newCollectionFixtureWithTemplate(t, 0, collectionProxyOptions{}, path, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	f.joinLocal()

	peer, _ := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	frontier := f.advanceEqualToSeal(f.child, id, f.badState)
	f.r.Equal(model.CommitmentSideTwo, frontier.Responder)
	f.r.Zero(frontier.SegmentStartPosition.Sign())

	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	method := abi.Methods["winLeafMatch"]
	gate := rpc.hold(func(request publisherRPCRequest) bool {
		call := request.call()
		return request.Method == rpcEstimateGas && call.From == f.signer && call.To == f.child.address &&
			len(call.Input) >= 68 && bytes.HasPrefix(call.Input, method.ID) &&
			common.Hash(call.Input[4:36]) == id.CommitmentOne && common.Hash(call.Input[36:68]) == id.CommitmentTwo
	})
	t.Cleanup(gate.release)
	firstTrace := len(f.proxy.events(t))
	seal := f.receipt(f.child.contract.SealLeafMatch(f.actors[0], id, f.badState, f.badState, f.begin, nil))
	ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
	defer cancel()
	hit := gate.next(ctx, t)
	args, err := method.Inputs.Unpack(hit.query.call().Input[len(method.ID):])
	f.r.NoError(err)
	f.r.Len(args, 4)
	left := args[1].([32]byte)
	right := args[2].([32]byte)
	proof := args[3].([]byte)
	f.r.NotEmpty(proof)
	f.r.Equal(f.local, crypto.Keccak256Hash(left[:], right[:]))
	f.r.NotEqual(f.signer, f.actors[1].From)
	// The test deletes a match that the node observes. Anvil can answer the node's
	// match read at its best block from the block that it mines, so the observer
	// can refuse one interval.
	anvilDeletionRead := ExpectedLog{
		Pattern: regexp.MustCompile(`ERR Tick service=prt .*observing PRT application ` + regexp.QuoteMeta(f.name) +
			`: tournament ` + regexp.QuoteMeta(f.child.address.Hex()) + ` interval: projecting tournament ` +
			regexp.QuoteMeta(f.child.address.Hex()) + ` events: match 0x[0-9a-f]{64}: ` +
			regexp.QuoteMeta("uninitialized match has no matching deletion or has live payload")),
		Level:  LevelError,
		Reason: anvilPinnedCallReason,
	}
	f.logs.SetExpectedLogs(t, append(f.logs.expectedLogs, anvilDeletionRead)...)
	settled := f.receipt(f.child.contract.WinLeafMatch(f.actors[1], id, left, right, proof))
	f.requireStepReceipt(settled, id, model.CommitmentSideOne)
	f.r.Greater(settled.BlockNumber.Uint64(), seal.BlockNumber.Uint64())
	first := f.witnessSessions(firstTrace)
	f.r.Len(first, 1, "the held estimate came from a completed witness")
	gate.release()

	// The same local commitment can meet a new rival with the same initial
	// state. This is a different obligation and requires its own witness.
	other := crypto.Keccak256Hash([]byte("different leaf rival"))
	peer, joined := f.joinEqual(f.child, f.actors[0], other, f.badState)
	second := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	f.r.NotEqual(id, second)
	frontier = f.advanceEqualToSeal(f.child, second, other)
	f.r.Equal(model.CommitmentSideTwo, frontier.Responder)
	f.r.Zero(frontier.SegmentStartPosition.Sign())
	secondTrace := len(f.proxy.events(t))
	seal = f.receipt(f.child.contract.SealLeafMatch(f.actors[0], second, other, other, f.begin, nil))
	_, won := f.waitNodeTx(f.child, "winLeafMatch", &second, seal.BlockNumber.Uint64(), time.Minute)
	f.requireStepReceipt(won, second, model.CommitmentSideOne)
	f.r.Greater(won.BlockNumber.Uint64(), joined.BlockNumber.Uint64())
	sessions := f.witnessSessions(secondTrace)
	f.r.Len(sessions, 1)
	f.r.NotEqual(first[0], sessions[0])
	f.requireNoMove("winLeafMatch", &id, settled.BlockNumber.Uint64())
}

func (f *collectionFixture) witnessSessions(from int) []int {
	f.t.Helper()
	var result []int
	for _, event := range f.proxy.events(f.t)[from:] {
		if event.Kind == childRPCFinished && event.Method == childWitnessName {
			result = append(result, event.PID)
		}
	}
	return result
}

func (f *collectionFixture) requireStepReceipt(receipt *types.Receipt, id itournament.MatchId, winner model.CommitmentSide) {
	f.t.Helper()
	f.requireMatchWinner(receipt, id, winner)
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	for _, entry := range receipt.Logs {
		event, err := f.child.contract.ParseMatchDeleted(*entry)
		if err == nil && entry.Address == f.child.address && match == common.Hash(event.MatchIdHash) {
			const contractSTEP = 0
			f.r.EqualValues(contractSTEP, event.Reason)
			return
		}
	}
	f.t.Fatal("receipt must include STEP for the requested match")
}
