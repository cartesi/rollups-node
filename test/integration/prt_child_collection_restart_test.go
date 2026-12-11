// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"fmt"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

const (
	restartChunkPeriods = 1024
	childCollectionName = "machine.collect_uarch_cycle_root_hashes"
	childRunName        = "machine.run"
	childRootName       = "machine.get_root_hash"
	childRPCFinished    = "finished"
)

func TestPrtChildCollectionResumesPartialReplay(t *testing.T) {
	f, conn, paused := pausePartialCollection(t)
	proof := f.referenceChildCommitment()
	f.r.Equal(proof.origin, paused.origin)
	f.r.Greater(proof.fixedCycle, paused.cut, "the saved prefix must end before the fixed point")

	first := len(f.proxy.events(t))
	f.proxy.configure(t, collectionProxyOptions{})
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	pid := collectionProcess(t).Pid
	f.r.NotEqual(paused.parent, pid, "the former PRT process must have exited")
	f.waitLocalChildJoin()
	f.r.Equal(proof.root, f.local)
	f.requireReferencePeriodRows(proof.periods)

	events := f.proxy.events(t)[first:]
	collection := f.requireRestartCollection(events, pid, paused.cut, paused.origin, proof.fixedCycle)
	f.requireSpliceBeforeCollection(events, collection, paused.cut)
	rows, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Len(rows, 1)
	f.r.Equal(paused.attempt.number, rows[0].number)
	f.r.Equal("INCREMENTAL", rows[0].mode)
	f.r.Equal("NONE", rows[0].failed)
	f.r.Equal(f.childChunkCount(), rows[0].chunks)
	saved := f.readCollectionPrefix(conn, rows[0].number)
	f.r.Len(saved, rows[0].chunks)
	f.r.Equal(paused.prefix, saved[:len(paused.prefix)], "restart must leave all old rows and producers intact")
	f.r.NotEqual(paused.prefix[len(paused.prefix)-1].session, saved[len(paused.prefix)].session,
		"the first resumed chunk must belong to the new runtime session")
	t.Logf("resumed attempt %d from native cycle %d to join %s on PRT pid %d",
		rows[0].number, paused.cut, f.local.Hex(), pid)
}

func TestPrtChildCollectionRestartsAfterFailedSplice(t *testing.T) {
	f, conn, paused := pausePartialCollection(t)
	proof := f.referenceChildCommitment()
	f.r.Equal(proof.origin, paused.origin)
	f.r.Greater(proof.fixedCycle, paused.cut)

	const condition = "prt_child_chain_check_failed"
	f.addError(condition, f.child.address, "", true)
	offset := f.logOffset()
	first := len(f.proxy.events(t))
	// Hold the first continuous retry so the next restart has only the
	// marked prefix as durable evidence.
	f.proxy.configure(t, collectionProxyOptions{AlterSpliceAt: &paused.cut, HoldAfter: new(uint64)})
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	faultParent := collectionProcess(t).Pid
	var fault, held collectionTraceEvent
	f.poll("failed splice and first continuous request after its mark", 2*time.Minute, func() (bool, error) {
		for _, e := range f.proxy.events(t)[first:] {
			if e.Kind == childRPCFinished && e.Method == childRootName && e.Altered {
				fault = e
			}
			if e.Kind == "collection_request_held" && e.Parent == faultParent {
				held = e
			}
		}
		return fault.PID != 0 && held.PID != 0, nil
	})
	f.r.Equal(faultParent, fault.Parent)
	f.r.NotNil(fault.StartCycle)
	f.r.Equal(paused.cut, *fault.StartCycle)
	f.r.NotEqual(fault.PID, held.PID)
	f.r.NotNil(held.StartCycle)
	f.r.Equal(proof.origin, *held.StartCycle, "the retry after a failed splice starts from zero")
	f.requireSpliceBeforeCollection(f.proxy.events(t)[first:], fault, paused.cut)
	for _, e := range collectionCalls(f.proxy.events(t)[first:], "started") {
		f.r.NotEqual(fault.PID, e.PID, "the failed splice must precede all collection in that session")
	}
	rows, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Len(rows, 1, "continuous replay must commit no partial chunks")
	f.r.Equal(paused.attempt.number, rows[0].number)
	f.r.Equal("SPLICE", rows[0].failed)
	f.r.NotEmpty(rows[0].failedSession)
	f.r.NotEqual(paused.prefix[0].session, rows[0].failedSession)
	f.r.Equal(paused.prefix, f.readCollectionPrefix(conn, rows[0].number))
	expected, altered := paused.prefix[len(paused.prefix)-1].end, paused.prefix[len(paused.prefix)-1].end
	altered[0] ^= 1
	f.r.NotEmpty(f.scanLog(offset, condition, "phase=splice", "expected="+expected.Hex(), "actual="+altered.Hex(),
		fmt.Sprintf("attempt=%d ", rows[0].number), fmt.Sprintf("join_close_block=%d", f.child.closes())))
	f.requireNoMove("joinTournament", nil, f.child.descriptor.StartInstant)

	stopCollectionNode(t)
	f.proxy.requireProcessesExited(t)
	first = len(f.proxy.events(t))
	f.proxy.configure(t, collectionProxyOptions{})
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	pid := collectionProcess(t).Pid
	f.r.NotEqual(faultParent, pid)
	f.waitLocalChildJoin()
	f.r.Equal(proof.root, f.local)
	f.requireReferencePeriodRows(proof.periods)
	events := f.proxy.events(t)[first:]
	restarted := f.requireRestartCollection(events, pid, proof.origin, proof.origin, proof.fixedCycle)
	for _, e := range events {
		if e.PID == restarted.PID && e.Method == childRunName && e.Sequence < restarted.Sequence {
			t.Fatalf("continuous recovery must start at the input boundary without positioning: %+v", e)
		}
	}
	after, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Len(after, 2)
	f.r.Equal(rows[0], after[0])
	f.r.Equal("CONTINUOUS", after[1].mode)
	f.r.Equal("NONE", after[1].failed)
	f.r.Equal(f.childChunkCount(), after[1].chunks)
	f.r.Equal(paused.prefix, f.readCollectionPrefix(conn, rows[0].number))
	t.Logf("splice attempt %d remains marked and reused no roots in continuous join %s", rows[0].number, f.local.Hex())
}

type pausedCollection struct {
	attempt     persistedChildAttempt
	prefix      []persistedChildChunk
	parent      int
	origin, cut uint64
}

func pausePartialCollection(t *testing.T) (*collectionFixture, *pgx.Conn, pausedCollection) {
	t.Helper()
	holdAfter := uint64(restartChunkPeriods)
	f := newCollectionFixtureWithProxy(t, 0, collectionProxyOptions{HoldAfter: &holdAfter})
	parent := collectionProcess(t).Pid
	var first, held collectionTraceEvent
	f.poll("collect one chunk and retain the first missing native period", 3*time.Minute, func() (bool, error) {
		events := f.proxy.events(t)
		for _, e := range events {
			if e.Kind == "collection_request_held" && e.Parent == parent {
				held = e
			}
		}
		if held.PID == 0 {
			return false, nil
		}
		for _, e := range collectionCalls(events, "finished") {
			if e.PID == held.PID {
				first = e
				break
			}
		}
		return first.PID != 0, nil
	})
	f.r.NotNil(first.StartCycle)
	f.r.NotNil(held.StartCycle)
	f.r.Equal(*first.StartCycle+restartChunkPeriods, *held.StartCycle)
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	t.Cleanup(func() { _ = conn.Close(t.Context()) })
	rows, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Len(rows, 1)
	f.r.Equal("NONE", rows[0].failed)
	f.r.Equal("INCREMENTAL", rows[0].mode)
	f.r.Equal(1, rows[0].chunks, "the first missing request implies a confirmed dense prefix")
	prefix := f.readCollectionPrefix(conn, rows[0].number)
	f.r.Len(prefix, 1)
	f.r.Zero(prefix[0].index)
	stopCollectionNode(t)
	f.proxy.requireProcessesExited(t)
	afterStop, err := f.collectionAttempts(conn)
	f.r.NoError(err)
	f.r.Equal(rows, afterStop)
	f.r.Equal(prefix, f.readCollectionPrefix(conn, rows[0].number))
	return f, conn, pausedCollection{rows[0], prefix, parent, *first.StartCycle, *held.StartCycle}
}

func (f *collectionFixture) requireSpliceBeforeCollection(events []collectionTraceEvent, first collectionTraceEvent, cut uint64) {
	f.t.Helper()
	var reached, checked bool
	for _, e := range events {
		if e.Kind != childRPCFinished || e.PID != first.PID || e.Sequence > first.Sequence {
			continue
		}
		if e.Method == childRunName && e.Target == cut {
			reached = true
		}
		if reached && e.Method == childRootName && e.StartCycle != nil && *e.StartCycle == cut {
			checked = true
		}
	}
	f.r.True(checked, "the same private machine must reach the exact splice then check the root")
}

func (f *collectionFixture) requireRestartCollection(
	events []collectionTraceEvent, parent int, cut, origin, fixed uint64,
) collectionTraceEvent {
	f.t.Helper()
	starts := collectionCalls(events, "started")
	ends := collectionCalls(events, "finished")
	f.r.NotEmpty(starts, "require proxy-observed collection before the join")
	f.r.Len(ends, len(starts))
	f.r.NotNil(starts[0].StartCycle)
	f.r.Equal(cut, *starts[0].StartCycle)
	collectingPID := starts[0].PID
	for i, call := range starts {
		f.r.Equal(collectingPID, call.PID)
		f.r.Equal(parent, call.Parent)
		f.r.Equal(call.Sequence, ends[i].Sequence)
		f.r.NotNil(call.StartCycle)
		f.r.GreaterOrEqual(*call.StartCycle, cut, "a resume must not recollect a committed native period")
		f.r.LessOrEqual(call.Target, *call.StartCycle+64)
		if cut > origin {
			chunkEnd := origin + ((*call.StartCycle-origin)/restartChunkPeriods+1)*restartChunkPeriods
			f.r.LessOrEqual(call.Target, chunkEnd, "the RPC grid must end at the resumed chunk boundary")
		}
	}
	for _, e := range events {
		if e.Kind != "started" || e.Method != childCollectionName || e.Height == nil || *e.Height != 0 {
			continue
		}
		f.r.NotNil(e.StartCycle)
		isBoundary := e.Target == origin && *e.StartCycle == origin
		isLastPeriod := e.Target == fixed+1 && *e.StartCycle == fixed
		f.r.True(isBoundary || isLastPeriod, "height zero is reserved for the revert tail and last leaf: %+v", e)
	}
	return starts[0]
}

type persistedChildAttempt struct {
	number        int32
	mode, failed  string
	failedSession string
	chunks        int
}

func (f *collectionFixture) childChunkCount() int {
	periods := 1 << (f.child.descriptor.Height - model.Log2MaxUarchCyclesPerMCycle)
	return periods / restartChunkPeriods
}

func (f *collectionFixture) collectionAttempts(conn *pgx.Conn) ([]persistedChildAttempt, error) {
	rows, err := conn.Query(f.ctx, `
		SELECT a.attempt, a.mode::text, a.failed_check::text, coalesce(a.failed_session::text, ''), count(c.chunk_index)
		FROM prt_child_attempt a
		LEFT JOIN prt_child_period_chunk c USING (application_id,epoch_index,base_cycle,attempt)
		WHERE a.application_id=$1 AND a.epoch_index=$2 AND a.base_cycle=$3::text::numeric
		GROUP BY a.attempt,a.mode,a.failed_check,a.failed_session
		ORDER BY a.attempt`, f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var attempts []persistedChildAttempt
	for rows.Next() {
		var a persistedChildAttempt
		if err := rows.Scan(&a.number, &a.mode, &a.failed, &a.failedSession, &a.chunks); err != nil {
			return nil, err
		}
		attempts = append(attempts, a)
	}
	return attempts, rows.Err()
}

type persistedChildChunk struct {
	index     int32
	session   string
	periods   []byte
	span, end common.Hash
}

func (f *collectionFixture) readCollectionPrefix(conn *pgx.Conn, attempt int32) []persistedChildChunk {
	f.t.Helper()
	rows, err := conn.Query(f.ctx, `
		SELECT chunk_index,session::text,periods,span_root::bytea,end_state_hash::bytea
		FROM prt_child_period_chunk
		WHERE application_id=$1 AND epoch_index=$2 AND base_cycle=$3::text::numeric AND attempt=$4
		ORDER BY chunk_index`, f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String(), attempt)
	f.r.NoError(err)
	defer rows.Close()
	var chunks []persistedChildChunk
	for rows.Next() {
		var c persistedChildChunk
		var span, end []byte
		f.r.NoError(rows.Scan(&c.index, &c.session, &c.periods, &span, &end))
		c.span, c.end = common.BytesToHash(span), common.BytesToHash(end)
		chunks = append(chunks, c)
	}
	f.r.NoError(rows.Err())
	return chunks
}
