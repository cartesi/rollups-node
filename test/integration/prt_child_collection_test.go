// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestPrtChildCollectionRestartsFromStoredTree(t *testing.T) {
	const advanceLimit = 30 * time.Second
	f := newCollectionFixture(t, advanceLimit, false)
	f.joinLocal()
	var total, longest time.Duration
	var previousTarget uint64
	for i, e := range f.initial {
		call := time.Duration(e.Nanos)
		total += call
		longest = max(longest, call)
		if i != 0 {
			// A yield can end a request before its target. The next
			// target is at most 64 cycles ahead of the previous one.
			f.r.LessOrEqual(e.Target, previousTarget+64)
		}
		previousTarget = e.Target
	}
	f.r.Greater(total, advanceLimit, "the application advance limit does not cap the whole child collection")
	f.r.Less(longest, 300*time.Second, "each request must fit the dispute collection budget")
	t.Logf("aggregate calls total %s, maximum %s", total, longest)

	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	_, first := f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), time.Minute)
	var front *prt.BisectingMatch
	f.poll("rival's turn after the first local advance", time.Minute, func() (bool, error) {
		view, err := f.snapshot(f.child, id)
		if err != nil {
			return false, err
		}
		if view.Bisecting != nil && view.Bisecting.Responder == model.CommitmentSideTwo {
			front = view.Bisecting
			return true, nil
		}
		return false, nil
	})
	f.r.Greater(front.CurrentHeight, uint64(shallowAdvanceHeight))
	stopCollectionNode(t)
	move := f.advanceEqual(f.child, id, front, f.badState)
	next := f.waitCollectionFrontier(id, model.CommitmentSideOne, front.CurrentHeight-1)
	f.r.GreaterOrEqual(next.CurrentHeight, uint64(shallowAdvanceHeight))
	before := len(collectionCalls(f.proxy.events(t), "started"))
	events := len(f.proxy.events(t))
	restart := time.Now()
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	_, resumed := f.waitNodeTx(f.child, "advanceMatch", &id, move.BlockNumber.Uint64(), 4*time.Minute)
	f.r.Greater(resumed.BlockNumber.Uint64(), first.BlockNumber.Uint64())
	f.r.Len(collectionCalls(f.proxy.events(t), "started"), before,
		"the authenticated shallow move ends the zero-collection observation window")
	f.r.False(slices.ContainsFunc(f.proxy.events(t)[events:], func(e collectionTraceEvent) bool {
		return e.Kind == childProxyStarted
	}), "a cold process answers the shallow move from the stored tree without any machine session")
	t.Logf("restart to shallow advance in %s", time.Since(restart))
}

func TestPrtChildCollectionRereadsLiveTree(t *testing.T) {
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()
	pid := collectionProcess(t).Pid
	trace := len(f.proxy.events(t))
	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), time.Minute)
	front := f.waitCollectionFrontier(id, model.CommitmentSideTwo, f.child.descriptor.Height-1)
	for _, event := range f.proxy.events(t)[trace:] {
		f.r.NotEqual(childProxyStarted, event.Kind, "the healthy advance uses the stored tree")
	}
	before := len(collectionCalls(f.proxy.events(t), "started"))
	log := f.logOffset()
	wrong := f.corruptRow()
	f.addError("prt_dispute_artifact_invalid", f.child.address, "", false)
	f.addError("prt_dispute_artifact_missing", f.child.address, "", false)
	moved := f.advanceEqual(f.child, id, front, f.badState)
	f.poll("invalid row holds the next move", time.Minute, func() (bool, error) {
		return len(f.scanLog(log, "prt_dispute_artifact_invalid")) != 0, nil
	})
	f.requireNoMove("advanceMatch", &id, moved.BlockNumber.Uint64())
	f.r.Equal(pid, collectionProcess(t).Pid)
	f.r.Len(collectionCalls(f.proxy.events(t), "started"), before)
	f.requireRow(wrong)
	operator := childCollectionOperator(f)
	operator.runCollectionOperator("## Incorrect published chunk", operator.childChunkDigest(0), "", "chunk_index=0")
	f.waitNodeTx(f.child, "advanceMatch", &id, moved.BlockNumber.Uint64(), 3*time.Minute)
	f.r.Equal(pid, collectionProcess(t).Pid)
}

func TestPrtChildCollectionRecoversFromCorruptChunk(t *testing.T) {
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()
	stopCollectionNode(t)
	altered := f.corruptRow()
	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	before := len(collectionCalls(f.proxy.events(t), "started"))
	offset := f.logOffset()
	f.addError("prt_dispute_artifact_invalid", f.child.address, "", false)
	f.addError("prt_dispute_artifact_missing", f.child.address, "", false)
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	f.poll("damaged chunk was reported after restart", time.Minute, func() (bool, error) {
		return len(f.scanLog(offset, "prt_dispute_artifact_invalid")) != 0, nil
	})
	f.requireRow(altered)
	f.requireNoMove("advanceMatch", &id, joined.BlockNumber.Uint64())
	f.r.Len(collectionCalls(f.proxy.events(t), "started"), before,
		"a present invalid row may not start a replacement replay")
	operator := childCollectionOperator(f)
	operator.runCollectionOperator("## Incorrect published chunk", operator.childChunkDigest(0), "", "chunk_index=0")
	f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), 3*time.Minute)
	recovered := collectionCalls(f.proxy.events(t), "finished")[before:]
	f.r.NotEmpty(recovered)
	f.r.NotNil(recovered[0].StartCycle)
	f.r.Equal(f.initial[0].StartCycle, recovered[0].StartCycle)
	for _, event := range recovered {
		f.r.Equal(recovered[0].PID, event.PID)
		f.r.LessOrEqual(event.Target, *recovered[0].StartCycle+1024, "replay stays in the missing chunk")
	}
	altered[common.HashLength] ^= 1
	f.requireRow(altered)
	f.requireStanding(f.child, f.local, f.final)
}

func TestPrtChildCollectionRetriesUnreproducibleFinalState(t *testing.T) {
	f := newCollectionFixture(t, 0, true)
	const condition = "prt_child_chain_check_failed"
	f.addError(condition, f.child.address, "", true)
	f.addError("prt_root_no_winner", f.root.address, "", true)
	f.addError("prt_commitment_lost", f.root.address, "deletion_reason=CHILD_TOURNAMENT", true)
	// The fixture and the node advance the root match before the child opens.
	// Anvil can answer the node's match read at its best block from the block
	// that it mines, so the observer can refuse one interval.
	f.logs.SetExpectedLogs(t, append(f.logs.expectedLogs, rootMatchSnapshotRaceLog(f.name, f.root.address))...)
	closes := f.child.closes()
	deadline := fmt.Sprintf("join_close_block=%d", closes)
	altered := f.final
	altered[0] ^= 1

	// Sample independent emulator activity against the chain clock throughout
	// the window. The first aggregate request on a replay PID begins an attempt.
	var closed uint64
	var seen int
	var origin *uint64
	attempts := make(map[int]*collectionAttempt)
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	var marked *persistedChildAttempt
	var lastFrozenHead uint64
	f.poll("observe retries and the first head at or beyond join close", 14*time.Minute, func() (bool, error) {
		rows, err := f.collectionAttempts(conn)
		if err != nil {
			return false, err
		}
		// Read the trace after SQL so the poll that first sees the mark
		// also takes a baseline for counting subsequent starts.
		trace := f.proxy.events(t)
		head := f.head()
		newEvents := trace[seen:]
		seen = len(trace)
		for _, call := range collectionCalls(newEvents, "started") {
			if attempts[call.PID] != nil {
				continue
			}
			f.r.NotNil(call.StartCycle, "the proxy must read the first native cycle of each attempt")
			if origin == nil {
				origin = call.StartCycle
			} else if marked != nil {
				f.r.Equal(*origin, *call.StartCycle, "a retry after the mark must start at the original native cycle")
			}
			attempts[call.PID] = &collectionAttempt{started: head, afterMark: marked != nil}
		}
		for _, call := range newEvents {
			if call.Kind == childRPCFinished && call.Method == "machine.get_root_hash" && call.Altered {
				attempt := attempts[call.PID]
				f.r.NotNil(attempt, "each altered final state belongs to a recorded collection")
				if attempt.failed == 0 {
					attempt.failed = head
				}
			}
		}
		// Check the head after the SQL snapshot. Closing the root
		// without a winner makes this epoch eligible for cleanup.
		if head = f.head(); head >= closes {
			closed = head
			return true, nil
		}
		if marked != nil {
			f.r.Equal([]persistedChildAttempt{*marked}, rows, "the marked attempt must retain a fixed prefix during retries")
			lastFrozenHead = head
		} else if len(rows) != 0 && rows[0].failed == "FINAL" {
			f.r.Len(rows, 1)
			f.r.Equal("INCREMENTAL", rows[0].mode)
			f.r.NotEmpty(rows[0].failedSession)
			f.r.Positive(rows[0].chunks)
			f.r.Less(rows[0].chunks, f.childChunkCount())
			marked = &rows[0]
		}
		return false, nil
	})
	f.requireLateCollectionRetry(attempts, closes)
	lines := f.scanLog(0, condition, deadline, "phase=final", "expected="+f.final.Hex(), "actual="+altered.Hex())
	f.r.GreaterOrEqual(len(lines), 2, "the node must diagnose repeated final-state mismatches")

	f.poll("several post-close planner passes", time.Minute, func() (bool, error) {
		return f.head() >= closed+5, nil
	})
	for _, call := range collectionCalls(f.proxy.events(t), "started") {
		f.r.Contains(attempts, call.PID, "new attempts must stop after the join window")
	}
	f.requireNoMove("joinTournament", nil, f.child.descriptor.StartInstant)
	headers, chunks := f.countStored()
	f.r.Zero(headers, "a failed chain check cannot publish an opening")
	f.r.NotNil(marked, "the first failed final-state check must durably mark its prefix")
	f.r.Positive(lastFrozenHead, "observe the marked prefix again during the join window")
	t.Logf("attempt %d retained %d chunks through block %d before close %d", marked.number, marked.chunks, lastFrozenHead, closes)
	f.r.LessOrEqual(chunks, marked.chunks, "cleanup may remove chunks after the window")
	rows, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Len(rows, 1, "continuous retries cannot publish a new attempt")
	rows[0].chunks = marked.chunks
	f.r.Equal(*marked, rows[0], "the durable attempt retains its original mark and producer")
	f.r.NotEmpty(f.scanLog(0, condition, deadline, "phase=final", fmt.Sprintf("attempt=%d ", marked.number), "stored_chunks_retained=true"))
}

// rootMatchSnapshotRaceLog declares the Tick ERR line of one refused interval
// of the root: the match snapshot read reverts with panic 0x11 because Anvil
// answered it from the block that it mines. The observer joins the failures of
// all applications and tournaments of a pass into one error value, so the
// pattern takes that whole value, from its start to its closing quote. A pass
// that also fails for another reason does not match.
func rootMatchSnapshotRaceLog(application string, root common.Address) ExpectedLog {
	prefix := "observing PRT application " + application + ": tournament " + root.Hex() +
		" interval: projecting tournament " + root.Hex() + " events: reading match "
	cause := " snapshot: execution reverted: panic: arithmetic underflow or overflow (0x11)"
	return ExpectedLog{
		Pattern: regexp.MustCompile(`ERR Tick service=prt .* error="` + regexp.QuoteMeta(prefix) + `0x[0-9a-f]{64}` +
			regexp.QuoteMeta(cause) + `"\s*$`),
		Level:  LevelError,
		Reason: anvilPinnedCallReason,
	}
}

type collectionAttempt struct {
	started, failed uint64 // Heads at first observation of the initial call and altered final reply.
	afterMark       bool
}

func (f *collectionFixture) requireLateCollectionRetry(attempts map[int]*collectionAttempt, closes uint64) {
	f.t.Helper()
	trace := f.proxy.events(f.t)
	startedCalls := collectionCalls(trace, "started")
	finishedCalls := collectionCalls(trace, "finished")
	var longest uint64
	var completed, afterMark int
	for pid, attempt := range attempts {
		if attempt.afterMark {
			afterMark++
		}
		if attempt.failed == 0 {
			continue
		}
		f.r.Greater(attempt.failed, attempt.started)
		longest = max(longest, attempt.failed-attempt.started)
		completed++

		var started, finished []uint64
		for _, call := range startedCalls {
			if call.PID == pid {
				started = append(started, call.Target)
			}
		}
		for _, call := range finishedCalls {
			if call.PID == pid {
				finished = append(finished, call.Target)
			}
		}
		f.r.Greater(len(finished), 1, "a failed-state reply must follow a complete collection")
		f.r.Equal(finished, started, "each completed collection records every call start")
	}
	f.r.GreaterOrEqual(completed, 2, "the emulator must return two independently altered final states")
	// Allow for the planner polling between attempts and replay time variance
	// when a request is still running at close and cannot be measured to completion.
	retryWindow := longest + max(5, longest/5)
	var latestStart uint64
	for _, attempt := range attempts {
		f.r.Less(attempt.started, closes, "no attempt may start at the join-close block")
		latestStart = max(latestStart, attempt.started)
	}
	f.t.Logf("join closes at %d, latest attempt observed at %d, longest completed attempt %d blocks, %d attempts, %d after the mark",
		closes, latestStart, longest, len(attempts), afterMark)
	f.r.GreaterOrEqual(afterMark, 2, "the node must start two retries after SQL confirms the mark")
	f.r.LessOrEqual(closes-latestStart, retryWindow, "the node must start another attempt during the last measured retry window")
}

func collectionTargets(events []collectionTraceEvent) []uint64 {
	targets := make([]uint64, len(events))
	for i, e := range events {
		targets[i] = e.Target
	}
	return targets
}

func TestPrtChildCollectionWithholdsOnlyTreeMovesOnMismatch(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	path := envOrDefault("CARTESI_TEST_REPORT_ECHO_DAPP_PATH", "applications/report-echo-dapp")
	f := newCollectionFixtureWithTemplate(t, 0, collectionProxyOptions{}, path, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	restart := func() {
		startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	}
	f.joinLocal()
	healthyStart := rpc.recordCount()
	one, _ := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	first := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: one}
	ready := f.advanceEqualToSeal(f.child, first, f.badState)
	f.r.Equal(model.CommitmentSideTwo, ready.Responder)
	f.r.Zero(ready.SegmentStartPosition.Sign())
	healthy := rpc.recordsSince(healthyStart)
	firstAdvanceRPC := f.childAdvanceRPC(first)
	for _, method := range []string{rpcEstimateGas, rpcCall, rpcSendRawTransaction} {
		f.r.True(slices.ContainsFunc(healthy, func(record publisherRPCRecord) bool {
			return record.Method == method && firstAdvanceRPC(record.publisherRPCRequest)
		}), "the proxy detects a healthy advance from the node at %s", method)
	}

	// Keep the verified local path to the child's last leaf. An external
	// actor will reuse only these chain-authenticated openings in match two.
	proof := f.joinSiblings()
	rightmost := rightmostCollectionPath{final: f.final, siblings: proof}
	left, right := rightmost.open(f.child.descriptor.Height)
	f.r.Equal(f.local, crypto.Keccak256Hash(left[:], right[:]))

	for _, condition := range []string{
		"prt_dispute_artifact_invalid", "prt_dispute_artifact_missing", "prt_dispute_artifact_check_failed",
	} {
		f.addError(condition, f.child.address, "", false)
	}
	stopCollectionNode(t)
	corrupt := f.corruptRow()
	from := f.head() + 1
	restart()
	f.requireNoMove("advanceMatch", &first, from)
	f.requireNoMove("winLeafMatch", &first, from)

	// This rival agrees with the recorded left half, so match two moves into
	// the right half. The altered period is outside the opening we require.
	other := rightmostCollectionPath{final: f.badState, siblings: proof}
	left, right = other.open(f.child.descriptor.Height)
	two := crypto.Keccak256Hash(left[:], right[:])
	f.r.NotEqual(one, two)
	f.r.NotEqual(f.local, two)
	f.joinTree(f.child, f.actors[1], f.badState, proof, left, right)

	sealed := f.receipt(f.child.contract.SealLeafMatch(f.actors[0], first, f.badState, f.badState, f.begin, nil))
	_, step := f.waitNodeTx(f.child, "winLeafMatch", &first, sealed.BlockNumber.Uint64(), 2*time.Minute)
	f.requireStepReceipt(step, first, model.CommitmentSideOne)
	operator := childCollectionOperator(f)
	epochStatus := func() string {
		var status string
		const query = "SELECT status::text FROM epoch WHERE application_id=$1 AND index=$2"
		f.r.NoError(operator.conn.QueryRow(f.ctx, query, f.app.ID, collectionEpoch).Scan(&status))
		return status
	}
	initialStatus := epochStatus()

	second := itournament.MatchId{CommitmentOne: two, CommitmentTwo: f.local}
	firstMove := f.waitCollectionFrontier(second, model.CommitmentSideOne, f.child.descriptor.Height)
	from = f.head() + 1
	rpcStart := rpc.recordCount()
	secondAdvanceRPC := f.childAdvanceRPC(second)
	requireNoAdvanceRPC := func() {
		for _, record := range rpc.recordsSince(rpcStart) {
			f.r.False(secondAdvanceRPC(record.publisherRPCRequest), "the affected advance cannot reach %s", record.Method)
		}
	}
	offset := f.logOffset()
	before := collectionProcessTraceCount(f.proxy, t)
	firstAdvance := f.relayRightmost(second, f.actors[1], firstMove, other)
	frontier := f.waitCollectionFrontier(second, model.CommitmentSideTwo, f.child.descriptor.Height-1)
	f.r.Positive(frontier.SegmentStartPosition.Sign(), "the dependent opening must exclude the injected period")
	f.r.GreaterOrEqual(frontier.CurrentHeight, uint64(shallowAdvanceHeight))
	f.poll("a wrong row withholds the tree move", time.Minute, func() (bool, error) {
		return len(f.scanLog(offset, "prt_dispute_artifact_invalid")) != 0, nil
	})
	f.requireRow(corrupt)
	requireNoAdvanceRPC()
	f.requireNoMove("advanceMatch", &second, from)
	f.r.Equal(initialStatus, epochStatus(), "refusing a corrupt chunk does not change the epoch status")
	f.r.Equal(before, collectionProcessTraceCount(f.proxy, t), "a bad row cannot be replayed before the operator deletes it")

	stopCollectionNode(t)
	operator.runCollectionOperator("## Incorrect published chunk", operator.childChunkDigest(0), "", "chunk_index=0")
	f.proxy.configure(t, collectionProxyOptions{AlterInterior: true})
	injections := f.interiorInjections()
	offset = f.logOffset()
	restart()
	f.poll("the replacement fails the authenticated fold", 4*time.Minute, func() (bool, error) {
		return len(f.scanLog(offset, "prt_dispute_artifact_check_failed")) != 0 && f.interiorInjections() > injections, nil
	})
	headers, chunks := f.countStored()
	f.r.Equal(1, headers)
	f.r.Equal(255, chunks, "the unreproduced chunk must remain absent")
	afterConflict := f.head()
	f.poll("several planning passes with the divergent tree", time.Minute, func() (bool, error) {
		return f.head() >= afterConflict+3, nil
	})
	f.waitCollectionFrontier(second, model.CommitmentSideTwo, frontier.CurrentHeight)
	requireNoAdvanceRPC()
	f.requireNoMove("advanceMatch", &second, from)
	f.r.Equal(initialStatus, epochStatus(), "refusing a divergent replacement does not change the epoch status")
	relay := f.relayRightmost(second, f.actors[1], frontier, rightmost)
	f.requireNoMove("advanceMatch", &second, from)
	f.r.Greater(relay.BlockNumber.Uint64(), firstAdvance.BlockNumber.Uint64())
	rival := f.waitCollectionFrontier(second, model.CommitmentSideOne, frontier.CurrentHeight-1)
	f.r.Positive(rival.SegmentStartPosition.Sign())
	_, timeout := f.waitNodeTx(f.child, "winMatchByTimeout", &second, relay.BlockNumber.Uint64(), 12*time.Minute)
	f.requireMatchWinner(timeout, second, model.CommitmentSideTwo)
	requireNoAdvanceRPC()
	_, chunks = f.countStored()
	f.r.Equal(255, chunks)
}

func (f *collectionFixture) childAdvanceRPC(id itournament.MatchId) func(publisherRPCRequest) bool {
	f.t.Helper()
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	selector := abi.Methods["advanceMatch"].ID
	return func(request publisherRPCRequest) bool {
		var data []byte
		switch request.Method {
		case rpcEstimateGas, rpcCall:
			call := request.call()
			if call.To != f.child.address || call.From != f.signer {
				return false
			}
			data = call.Input
		case rpcSendRawTransaction:
			data = signedTournamentCall(request, f.signer, f.child.address)
		}
		return len(data) >= 68 && bytes.HasPrefix(data, selector) &&
			common.Hash(data[4:36]) == id.CommitmentOne && common.Hash(data[36:68]) == id.CommitmentTwo
	}
}

type rightmostCollectionPath struct {
	final    common.Hash
	siblings [][32]byte
}

func (p rightmostCollectionPath) open(height uint64) (left, right common.Hash) {
	right = p.final
	for _, sibling := range p.siblings[:height-1] {
		right = crypto.Keccak256Hash(sibling[:], right[:])
	}
	return p.siblings[height-1], right
}

func (f *collectionFixture) joinSiblings() [][32]byte {
	f.t.Helper()
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	args, err := abi.Methods["joinTournament"].Inputs.Unpack(f.join.Data()[4:])
	f.r.NoError(err)
	f.r.Equal([32]byte(f.final), args[0])
	proof, ok := args[1].([][32]byte)
	f.r.True(ok)
	f.r.EqualValues(f.child.descriptor.Height, len(proof))
	return proof
}

func (f *collectionFixture) waitCollectionFrontier(
	id itournament.MatchId, side model.CommitmentSide, height uint64,
) *prt.BisectingMatch {
	f.t.Helper()
	var front *prt.BisectingMatch
	f.poll("exact bisection frontier", time.Minute, func() (bool, error) {
		view, err := f.snapshot(f.child, id)
		if err != nil {
			return false, err
		}
		if view.Bisecting != nil && view.Bisecting.Responder == side && view.Bisecting.CurrentHeight == height {
			front = view.Bisecting
			return true, nil
		}
		return false, nil
	})
	return front
}

func (f *collectionFixture) relayRightmost(
	id itournament.MatchId, actor *bind.TransactOpts, frontier *prt.BisectingMatch, path rightmostCollectionPath,
) *types.Receipt {
	f.t.Helper()
	left, right := path.open(frontier.CurrentHeight)
	f.r.Equal(frontier.RevealingParent, crypto.Keccak256Hash(left[:], right[:]))
	f.r.Equal(frontier.WaitingLeft, left)
	f.r.NotEqual(frontier.WaitingRight, right)
	nextLeft, nextRight := path.open(frontier.CurrentHeight - 1)
	return f.receipt(f.child.contract.AdvanceMatch(actor, id, left, right, nextLeft, nextRight))
}

func (f *collectionFixture) interiorInjections() int {
	count := 0
	for _, e := range collectionCalls(f.proxy.events(f.t), "finished") {
		if e.Altered {
			count++
		}
	}
	return count
}

func (f *collectionFixture) requireMatchWinner(receipt *types.Receipt, id itournament.MatchId, winner model.CommitmentSide) {
	f.t.Helper()
	match := crypto.Keccak256Hash(id.CommitmentOne[:], id.CommitmentTwo[:])
	want := uint8(1)
	if winner == model.CommitmentSideTwo {
		want = 2
	}
	for _, entry := range receipt.Logs {
		event, err := f.child.contract.ParseMatchDeleted(*entry)
		if err == nil && entry.Address == f.child.address && common.Hash(event.MatchIdHash) == match {
			f.r.Equal(want, event.WinnerCommitment)
			return
		}
	}
	f.t.Fatal("successful move did not resolve the expected match")
}
