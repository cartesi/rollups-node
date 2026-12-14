// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestPrtDisputeStoreWithholdsUnreproducedArtifact(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	a := startCollectionFixture(t, collectionProxyOptions{}, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	b := *a
	// Deploy both applications before advancing either empty epoch. Finish the
	// later root first so the second finish cannot mine into a live epoch.
	bInput := b.addCollectionApplication(path, 0)
	aInput := a.addCollectionApplication(path, 0)
	aEmpty := waitForTournamentAndCommitment(a.ctx, t, a.r, a.name, 0)
	bEmpty := waitForTournamentAndCommitment(b.ctx, t, b.r, b.name, 0)
	var aRoot, bRoot common.Hash
	if a.tournament(aEmpty.Address).closes() >= b.tournament(bEmpty.Address).closes() {
		aRoot = a.finishCollectionDeployment(aInput, 0)
		bRoot = b.finishCollectionDeployment(bInput, 0)
	} else {
		bRoot = b.finishCollectionDeployment(bInput, 0)
		aRoot = a.finishCollectionDeployment(aInput, 0)
	}

	// Let B's rival join late while A prepares its child. A then waits on its
	// rival's turn while B reaches its last response. B's child window must
	// stay open through both child collections, so the chain waits for each.
	b.openCollectionChild(bRoot, false)
	b.waitLocalChildJoinOnHeldChain()
	a.openCollectionChild(aRoot, false)
	a.waitLocalChildJoinOnHeldChain()
	aRival, _ := a.joinEqual(a.child, a.actors[0], a.badState, a.badState)
	aMatch := itournament.MatchId{CommitmentOne: a.local, CommitmentTwo: aRival}
	aTurn := a.waitCollectionFrontier(aMatch, model.CommitmentSideTwo, a.child.descriptor.Height-1)

	bRival, _ := b.joinEqual(b.child, b.actors[0], b.badState, b.badState)
	bMatch := itournament.MatchId{CommitmentOne: b.local, CommitmentTwo: bRival}
	bSeal := b.advanceEqualToSeal(b.child, bMatch, b.badState)
	b.r.Zero(bSeal.SegmentStartPosition.Sign())
	b.r.Equal(model.CommitmentSideTwo, bSeal.Responder)

	owner := collectionProcess(t).Pid

	operator := childCollectionOperator(a)
	operator.runCollectionOperator("## Incorrect published chunk", operator.childChunkDigest(0), "", "chunk_index=0")
	var initialStatus string
	const epoch = "SELECT status::text FROM epoch WHERE application_id=$1 AND index=$2"
	a.r.NoError(operator.conn.QueryRow(a.ctx, epoch, a.app.ID, collectionEpoch).Scan(&initialStatus))
	for _, condition := range []string{"prt_dispute_artifact_missing", "prt_dispute_artifact_check_failed"} {
		a.addError(condition, a.child.address, "", false)
	}
	a.proxy.configure(t, collectionProxyOptions{AlterInterior: true})
	before := len(a.proxy.events(t))
	logStart := a.logOffset()
	rpcStart := rpc.recordCount()
	aMove := a.advanceEqual(a.child, aMatch, aTurn, a.badState)
	aStanding, err := a.child.contract.CommitmentStanding(&bind.CallOpts{Context: a.ctx, BlockNumber: aMove.BlockNumber}, a.local)
	a.r.NoError(err)
	a.r.True(aStanding.ClockRunning, "the rival passed the active turn to A's node commitment")
	var firstA int
	a.poll("A withholds the unreproduced period roots", 3*time.Minute, func() (bool, error) {
		if len(a.scanLog(logStart, "prt_dispute_artifact_check_failed")) == 0 {
			return false, nil
		}
		firstA = unreproducedCollectionSession(a.proxy.events(t)[before:], owner, 0)
		return firstA != 0, nil
	})

	beforeB := len(a.proxy.events(t))
	sealed := b.receipt(b.child.contract.SealLeafMatch(b.actors[0], bMatch, b.badState, b.badState, b.begin, nil))
	bDeadline := b.requireInitialLeafSeal(bMatch, sealed)
	b.r.Less(bDeadline, aStanding.ClockDeadline, "B's step window ends while A can still replay")
	_, won := b.waitNodeTx(b.child, "winLeafMatch", &bMatch, sealed.BlockNumber.Uint64(), 2*time.Minute)
	b.r.Less(won.BlockNumber.Uint64(), bDeadline)
	b.requireStepReceipt(won, bMatch, model.CommitmentSideOne)
	a.r.Equal(owner, collectionProcess(t).Pid, "the same PRT owns both workers")
	trace := a.proxy.events(t)
	b.r.True(slices.ContainsFunc(trace[beforeB:], func(event collectionTraceEvent) bool {
		return event.Parent == owner && event.PID != firstA && event.Kind == childRPCFinished &&
			event.Method == childWitnessName
	}), "B needs a new machine witness while A is unresolved")
	// A can retry while B is being sealed. Require a fresh session after the
	// receipt, even if there was another retry while B's transaction was pending.
	afterB := len(trace)
	var secondA int
	a.poll("A remains eligible for a separate retry after B", 3*time.Minute, func() (bool, error) {
		secondA = unreproducedCollectionSession(a.proxy.events(t)[afterB:], owner, firstA)
		return secondA != 0, nil
	})
	a.r.Less(a.head(), aStanding.ClockDeadline, "A's second replay was still eligible when B won and afterward")
	t.Logf("PRT %d rejected A replay %d, won B's step at block %d before %d, then retried A in %d before %d",
		owner, firstA, won.BlockNumber.Uint64(), bDeadline, secondA, aStanding.ClockDeadline)

	abi, err := itournament.ITournamentMetaData.GetAbi()
	a.r.NoError(err)
	selector := abi.Methods["advanceMatch"].ID
	for _, record := range rpc.recordsSince(rpcStart) {
		var call []byte
		switch record.Method {
		case rpcEstimateGas, rpcCall:
			request := record.call()
			if request.To == a.child.address && request.From == a.signer {
				call = request.Input
			}
		case rpcSendRawTransaction:
			call = signedTournamentCall(record.publisherRPCRequest, a.signer, a.child.address)
		}
		affected := len(call) >= 68 && bytes.HasPrefix(call, selector) &&
			common.Hash(call[4:36]) == aMatch.CommitmentOne && common.Hash(call[36:68]) == aMatch.CommitmentTwo
		a.r.False(affected, "A's unverifiable opening cannot reach %s", record.Method)
	}
	a.requireNoMove("advanceMatch", &aMatch, aMove.BlockNumber.Uint64())
	headers, chunks := a.countStored()
	a.r.Equal(1, headers)
	a.r.Equal(255, chunks)
	var status string
	a.r.NoError(operator.conn.QueryRow(a.ctx, epoch, a.app.ID, collectionEpoch).Scan(&status))
	a.r.Equal(initialStatus, status)
}

// waitLocalChildJoinOnHeldChain waits for the node's join in the child while
// Anvil mines only transactions. A child join window counts blocks. The devnet
// deploys the tournaments with clocks for 12-second blocks, but it mines a
// block each second, so a child window lasts about 11 minutes. The node
// collects one child at a time, and on a slow host a collection uses half of
// that window. With the chain held, the collection uses no blocks. Interval
// mining starts again after the join. Anvil cannot go back to its startup
// mode, which also mined each transaction immediately.
func (f *collectionFixture) waitLocalChildJoinOnHeldChain() {
	f.t.Helper()
	setAnvilIntervalMining(f.ctx, f.t, 0)
	defer func() {
		restore, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		setAnvilIntervalMining(restore, f.t, 1)
	}()
	setAnvilAutomine(f.ctx, f.t, true)
	started := time.Now()
	joined := f.waitLocalChildJoin()
	f.t.Logf("node joined child %s at block %d, %d blocks after its creation, after %s on the held chain",
		f.child.address, joined, joined-f.child.descriptor.StartInstant, time.Since(started))
}

func unreproducedCollectionSession(events []collectionTraceEvent, owner, previous int) int {
	for _, event := range collectionCalls(events, childRPCFinished) {
		if event.Parent != owner || !event.Altered || event.PID == previous {
			continue
		}
		if slices.ContainsFunc(events, func(other collectionTraceEvent) bool {
			return other.PID == event.PID && other.Kind == childProxyStarted
		}) && slices.ContainsFunc(events, func(other collectionTraceEvent) bool {
			return other.PID == event.PID && other.Kind == "proxy_exited"
		}) {
			return event.PID
		}
	}
	return 0
}

func (f *collectionFixture) requireInitialLeafSeal(id itournament.MatchId, receipt *types.Receipt) uint64 {
	f.t.Helper()
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	view, err := f.child.contract.SealedMatch(&bind.CallOpts{Context: f.ctx, BlockNumber: receipt.BlockNumber}, match)
	f.r.NoError(err)
	const contractSealed = 3
	f.r.EqualValues(contractSealed, view.ActualPhase)
	f.r.Equal(f.begin, common.Hash(view.Value.AgreeState))
	f.r.Equal(f.child.descriptor.BaseCycle, view.Value.DivergenceCycle)
	for _, log := range receipt.Logs {
		if log.Address != f.child.address {
			continue
		}
		event, err := f.child.contract.ParseLeafMatchSealed(*log)
		if err == nil && common.Hash(event.MatchIdHash) == match {
			f.r.Equal(f.begin, common.Hash(event.AgreeState))
			f.r.Zero(event.DivergencePosition.Sign())
			return min(event.DeadlineOne, event.DeadlineTwo)
		}
	}
	f.t.Fatal("leaf seal receipt did not contain the expected match")
	return 0
}
