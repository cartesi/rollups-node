// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prt"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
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
	restart := time.Now()
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	_, resumed := f.waitNodeTx(f.child, "advanceMatch", &id, move.BlockNumber.Uint64(), 4*time.Minute)
	f.r.Greater(resumed.BlockNumber.Uint64(), first.BlockNumber.Uint64())
	f.r.Len(collectionCalls(f.proxy.events(t), "started"), before,
		"the authenticated shallow move ends the zero-collection observation window")
	t.Logf("restart to shallow advance in %s", time.Since(restart))
}

func TestPrtChildCollectionKeepsIdleLiveTree(t *testing.T) {
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()
	process := collectionProcess(t)
	f.r.NoError(process.Signal(syscall.SIGSTOP))
	stopped := true
	t.Cleanup(func() {
		if stopped {
			f.r.NoError(process.Signal(syscall.SIGCONT))
		}
	})
	started := time.Now()
	altered := f.corruptRow()
	before := len(collectionCalls(f.proxy.events(t), "started"))
	idle, cancel := context.WithTimeout(f.ctx, 62*time.Second)
	defer cancel()
	<-idle.Done()
	f.r.NoError(f.ctx.Err(), "test context must outlive the idle window")
	f.r.Greater(time.Since(started), time.Minute)
	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	frontier := f.waitCollectionFrontier(id, model.CommitmentSideOne, f.child.descriptor.Height)
	f.r.GreaterOrEqual(frontier.CurrentHeight, uint64(shallowAdvanceHeight))
	f.r.NoError(process.Signal(syscall.SIGCONT))
	stopped = false
	f.r.Equal(process.Pid, collectionProcess(t).Pid)

	f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), 4*time.Minute)
	f.r.Len(collectionCalls(f.proxy.events(t), "started"), before,
		"a cold load of the damaged row would start a recovery collection")
	f.requireRow(altered)
}

func TestPrtChildCollectionRecoversFromCorruptChunk(t *testing.T) {
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()
	stopCollectionNode(t)
	altered := f.corruptRow()
	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	previous := f.proxy.events(t)
	startedBefore := len(collectionCalls(previous, "started"))
	finishedBefore := len(collectionCalls(previous, "finished"))
	offset := f.logOffset()
	f.addError("prt_child_chunk_invalid", f.child.address, "", false)
	started := time.Now()
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	f.waitNodeTx(f.child, "advanceMatch", &id, joined.BlockNumber.Uint64(), 7*time.Minute)
	events := f.proxy.events(t)
	recovered := collectionCalls(events, "finished")[finishedBefore:]
	recoveryStarts := collectionCalls(events, "started")[startedBefore:]
	f.r.Equal(collectionTargets(f.initial), collectionTargets(recoveryStarts), "recovery must have no extra interrupted collection")
	f.r.Equal(collectionTargets(f.initial), collectionTargets(recovered),
		"a single continuous recovery must replay the same target sequence")
	f.r.NotEqual(f.initial[0].PID, recovered[0].PID)
	for _, e := range recovered {
		f.r.Equal(recovered[0].PID, e.PID)
		f.r.False(e.Altered)
	}
	f.r.NotEmpty(f.scanLog(offset, "prt_child_opening_confirmed", f.local.Hex()))
	f.requireRow(altered)
	f.requireStanding(f.child, f.local, f.final)
	t.Logf("verified continuous recovery and shallow move took %s", time.Since(started))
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
	attempts := make(map[int]*collectionAttempt)
	f.poll("observe retries and the first head at or beyond join close", 14*time.Minute, func() (bool, error) {
		trace := f.proxy.events(t)
		head := f.head()
		newEvents := trace[seen:]
		seen = len(trace)
		for _, call := range collectionCalls(newEvents, "started") {
			if attempts[call.PID] == nil {
				attempts[call.PID] = &collectionAttempt{started: head}
			}
		}
		for _, call := range newEvents {
			if call.Kind == "finished" && call.Method == "machine.get_root_hash" && call.Altered {
				attempt := attempts[call.PID]
				f.r.NotNil(attempt, "each altered final state belongs to a recorded collection")
				if attempt.failed == 0 {
					attempt.failed = head
				}
			}
		}
		if head < closes {
			return false, nil
		}
		closed = head
		return true, nil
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
	f.r.Zero(chunks, "a failed chain check cannot persist partial roots")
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
}

func (f *collectionFixture) requireLateCollectionRetry(attempts map[int]*collectionAttempt, closes uint64) {
	f.t.Helper()
	trace := f.proxy.events(f.t)
	startedCalls := collectionCalls(trace, "started")
	finishedCalls := collectionCalls(trace, "finished")
	var longest uint64
	var completed int
	for pid, attempt := range attempts {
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
	f.t.Logf("join closes at %d, latest attempt observed at %d, longest completed attempt %d blocks, %d attempts",
		closes, latestStart, longest, len(attempts))
	f.r.GreaterOrEqual(len(attempts), 3, "the node must retry after two failed chain checks")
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
	f := newCollectionFixture(t, 0, false)
	f.joinLocal()
	one, _ := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	first := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: one}
	ready := f.advanceEqualToSeal(f.child, first, f.badState)
	f.r.Equal(model.CommitmentSideTwo, ready.Responder)
	f.r.Zero(ready.SegmentStartPosition.Sign())

	// Keep the verified local path to the child's last leaf. An external
	// actor will reuse only these chain-authenticated openings in match two.
	proof := f.joinSiblings()
	rightmost := rightmostCollectionPath{final: f.final, siblings: proof}
	left, right := rightmost.open(f.child.descriptor.Height)
	f.r.Equal(f.local, crypto.Keccak256Hash(left[:], right[:]))

	const condition = "prt_child_opening_conflict"
	f.addError(condition, f.child.address, "", true)
	f.addError("prt_child_chunk_invalid", f.child.address, "", false)
	stopCollectionNode(t)
	corrupt := f.corruptRow()
	f.proxy.configure(t, true, false)
	from := f.head() + 1
	offset := f.logOffset()
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	f.waitOpeningConflict(offset, 0)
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
	f.requireMatchWinner(step, first, model.CommitmentSideOne)

	second := itournament.MatchId{CommitmentOne: two, CommitmentTwo: f.local}
	firstMove := f.waitCollectionFrontier(second, model.CommitmentSideOne, f.child.descriptor.Height)
	from = f.head() + 1
	offset = f.logOffset()
	injections := f.interiorInjections()
	firstAdvance := f.relayRightmost(second, f.actors[1], firstMove, other)
	frontier := f.waitCollectionFrontier(second, model.CommitmentSideTwo, f.child.descriptor.Height-1)
	f.r.Positive(frontier.SegmentStartPosition.Sign(), "the dependent opening must exclude the injected period")
	f.r.GreaterOrEqual(frontier.CurrentHeight, uint64(shallowAdvanceHeight))
	f.waitOpeningConflict(offset, injections)
	afterConflict := f.head()
	f.poll("several planning passes with the divergent tree", time.Minute, func() (bool, error) {
		return f.head() >= afterConflict+3, nil
	})
	f.waitCollectionFrontier(second, model.CommitmentSideTwo, frontier.CurrentHeight)
	f.requireNoMove("advanceMatch", &second, from)
	relay := f.relayRightmost(second, f.actors[1], frontier, rightmost)
	f.requireNoMove("advanceMatch", &second, from)
	f.r.Greater(relay.BlockNumber.Uint64(), firstAdvance.BlockNumber.Uint64())
	rival := f.waitCollectionFrontier(second, model.CommitmentSideOne, frontier.CurrentHeight-1)
	f.r.Positive(rival.SegmentStartPosition.Sign())
	_, timeout := f.waitNodeTx(f.child, "winMatchByTimeout", &second, relay.BlockNumber.Uint64(), 12*time.Minute)
	f.requireMatchWinner(timeout, second, model.CommitmentSideTwo)
	f.requireRow(corrupt)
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

func (f *collectionFixture) waitOpeningConflict(from int64, initialInjections int) {
	f.t.Helper()
	f.poll("replay completes but disagrees with the stored opening", 7*time.Minute, func() (bool, error) {
		lines := f.scanLog(from, "prt_child_opening_conflict", "retained_root="+f.local.Hex(), "recalculated_root=")
		for _, line := range lines {
			_, suffix, _ := strings.Cut(line, "recalculated_root=")
			fields := strings.Fields(suffix)
			if len(fields) == 0 || len(fields[0]) != 2+2*common.HashLength {
				continue
			}
			root := common.HexToHash(fields[0])
			if root != (common.Hash{}) && root != f.local && f.interiorInjections() > initialInjections {
				return true, nil
			}
		}
		return false, nil
	})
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
