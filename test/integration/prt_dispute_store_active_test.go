// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func buildActiveCollectionTemplate(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	started := time.Now()
	path := filepath.Join(t.TempDir(), "prt-store-active-linux-dapp")
	report := hex.EncodeToString([]byte(collectionReportInput))
	// Keep native activity after the first CMIO receive. The reference
	// collector below verifies that the disputed child contains no fixed tail.
	guest := fmt.Sprintf("rollup accept && i=0; while [ \"$i\" -lt 16384 ]; do i=$((i+1)); done; "+
		"echo '{\"payload\":\"0x%s\"}' | rollup report && rollup accept", report)
	cmd := exec.CommandContext(ctx, "cartesi-machine", //nolint:gosec // The command uses a private test path and fixed guest script.
		"--ram-length=128Mi", "--store="+path, "--assert-rolling-template", "--", guest)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	t.Logf("dense Linux fixture built in %s", time.Since(started))
	return path
}

func TestPrtDisputeStoreCountsColdReplay(t *testing.T) {
	testPrtDisputeStoreColdReplay(t, canonicalPRTRootLog2Step, 256)
}

func TestPrtDisputeStoreCountsColdReplaySmallTable(t *testing.T) {
	testPrtDisputeStoreColdReplay(t, 32, 4)
}

func testPrtDisputeStoreColdReplay(t *testing.T, rootStep uint64, wantChunks int) {
	t.Helper()
	testStart := time.Now()
	path := buildActiveCollectionTemplate(t)
	manual := rootStep == canonicalPRTRootLog2Step
	f := startCollectionFixture(t, collectionProxyOptions{}, manual)
	var deploymentFlags []string
	if !manual {
		factory := deployTestPRTFactory(f.ctx, t, f.client,
			[]testTournamentLevel{{Log2Step: rootStep, Height: 92 - rootStep}, {Height: rootStep}})
		deploymentFlags = []string{testPRTFactoryFlag, factory.Hex()}
	}
	f.deployCollectionApplication(path, 0, deploymentFlags...)
	root := f.finishCollectionDeployment(f.sendCollectionInput(), 0)
	f.r.Equal(&rootStep, f.app.PRTRootLog2Step)
	f.r.Equal(rootStep, f.root.descriptor.Log2Stride)
	f.r.Equal(92-rootStep, f.root.descriptor.Height)
	f.openCollectionChild(root, true)
	if manual {
		// The release-table child takes about 80 minutes to collect, and its join
		// window is about 690 blocks. Nine-second blocks make that window about
		// 100 minutes. A small table collects in seconds at the devnet block rate.
		f.r.NoError(f.client.Client().CallContext(f.ctx, nil, "anvil_setIntervalMining", 9))
		t.Cleanup(func() { _ = f.client.Client().CallContext(context.Background(), nil, "anvil_setIntervalMining", 1) })
	}
	started := time.Now()
	at := f.waitLocalChildJoin()
	t.Logf("dense child join in %s at block %d", time.Since(started), at)
	joinTrace := f.proxy.events(t)
	collection := collectionCalls(joinTrace, childRPCFinished)
	f.r.NotEmpty(collection)
	from, through := collection[0].StartCycle, collection[len(collection)-1].Target
	f.r.NotNil(from)
	f.r.EqualValues(1<<(f.child.descriptor.Height-model.Log2MaxUarchCyclesPerMCycle), through-*from)
	next := *from
	for _, call := range collection {
		f.r.Equal(collection[0].PID, call.PID, "the complete active span is collected in one private session")
		f.r.NotNil(call.StartCycle)
		f.r.Equal(next, *call.StartCycle, "successive dense reads must cover adjacent ranges")
		f.r.Greater(call.Target, *call.StartCycle)
		next = call.Target
	}
	var proofSessions []collectionTraceEvent
	for _, event := range joinTrace {
		if event.Kind == childRPCFinished && event.Method == "machine.collect_uarch_cycle_root_hashes" &&
			event.Height != nil && *event.Height == 0 && event.Target == through {
			proofSessions = append(proofSessions, event)
		}
	}
	f.r.Len(proofSessions, 1, "one separate session opens the final period for the final-period proof")
	f.r.NotEqual(collection[0].PID, proofSessions[0].PID)
	f.r.NotNil(proofSessions[0].StartCycle)
	f.r.Equal(through-1, *proofSessions[0].StartCycle)

	peer, joined := f.joinEqual(f.child, f.actors[0], f.badState, f.badState)
	id := itournament.MatchId{CommitmentOne: f.local, CommitmentTwo: peer}
	front := f.waitCollectionFrontier(id, model.CommitmentSideTwo, f.child.descriptor.Height-1)
	oldPID := collectionProcess(t).Pid
	stopCollectionNode(t)
	f.proxy.requireProcessesExited(t)
	move := f.advanceEqual(f.child, id, front, f.badState)
	standing, err := f.child.contract.CommitmentStanding(&bind.CallOpts{Context: f.ctx, BlockNumber: move.BlockNumber}, f.local)
	f.r.NoError(err)
	f.r.True(standing.ClockRunning, "the rival passes the turn to the node")
	before := len(f.proxy.events(t))
	f.r.False(slices.ContainsFunc(f.proxy.events(t)[len(joinTrace):before], func(event collectionTraceEvent) bool {
		return event.Kind == childProxyStarted
	}), "no replay session may start between child join and node stop")
	restart := time.Now()
	startSharedNodeWithEnv(t, "CARTESI_JSONRPC_MACHINE="+f.proxy.path)
	f.r.NotEqual(oldPID, collectionProcess(t).Pid)
	_, receipt := f.waitNodeTx(f.child, "advanceMatch", &id, move.BlockNumber.Uint64(), 5*time.Minute)
	f.r.Greater(receipt.BlockNumber.Uint64(), joined.BlockNumber.Uint64())
	f.r.Less(receipt.BlockNumber.Uint64(), standing.ClockDeadline)
	after := f.proxy.events(t)[before:]
	f.r.False(slices.ContainsFunc(after, func(event collectionTraceEvent) bool { return event.Kind == childProxyStarted }),
		"a cold process uses the durable upper tree without a replay")
	t.Logf("dense tree cold read and defense in %s", time.Since(restart))

	if manual {
		// Restore ordinary devnet mining for the remaining bisection, which needs several blocks per response.
		f.r.NoError(f.client.Client().CallContext(f.ctx, nil, "anvil_setIntervalMining", 1))
	}
	ready := f.advanceEqualToSealWithin(f.child, id, f.badState, 7*time.Minute)
	f.r.Zero(ready.SegmentStartPosition.Sign())
	f.r.Equal(model.CommitmentSideTwo, ready.Responder)
	seal := f.receipt(f.child.contract.SealLeafMatch(f.actors[0], id, f.badState, f.badState, f.begin, nil))
	deadline := f.requireInitialLeafSeal(id, seal)
	_, step := f.waitNodeTx(f.child, "winLeafMatch", &id, seal.BlockNumber.Uint64(), 2*time.Minute)
	f.r.Less(step.BlockNumber.Uint64(), deadline)
	f.requireStepReceipt(step, id, model.CommitmentSideOne)
	finalTrace := f.proxy.events(t)[before:]
	stopCollectionNode(t)
	reference := f.referenceChildCommitment()
	f.requireDenseReplaySessions(joinTrace, finalTrace, reference.origin)
	f.r.Equal(f.local, reference.root)
	f.r.Zero(reference.fixedCycle)
	f.r.Equal(*from, reference.origin)
	f.r.NotEqual(reference.periods[0], reference.periods[len(reference.periods)-1])
	f.r.Len(reference.periods, wantChunks*1024)
	f.requireReferencePeriodRows(reference.periods)
	f.requireReferenceJoinSiblings(reference.joinSiblings)
	t.Logf("dense case since child creation %s, total %s (s=%d)", time.Since(started), time.Since(testStart), rootStep)
}

func (f *collectionFixture) requireReferencePeriodRows(expected []common.Hash) {
	f.t.Helper()
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	rows, err := conn.Query(f.ctx, `
		SELECT c.chunk_index, c.periods
		FROM prt_child_opening o
		JOIN prt_child_period_chunk c USING (application_id,epoch_index,base_cycle,attempt)
		WHERE o.application_id=$1 AND o.epoch_index=$2 AND o.base_cycle=$3::text::uint256
		ORDER BY c.chunk_index`, f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String())
	f.r.NoError(err)
	defer rows.Close()
	const width = 1024
	var index int
	for rows.Next() {
		var storedIndex int
		var payload []byte
		f.r.NoError(rows.Scan(&storedIndex, &payload))
		f.r.Equal(index, storedIndex)
		f.r.Len(payload, width*common.HashLength)
		f.r.LessOrEqual((index+1)*width, len(expected))
		for i, hash := range expected[index*width : (index+1)*width] {
			f.r.True(bytes.Equal(hash[:], payload[i*common.HashLength:(i+1)*common.HashLength]), "period %d", index*width+i)
		}
		index++
	}
	f.r.NoError(rows.Err())
	f.r.Equal(len(expected), index*width)
}

func (f *collectionFixture) requireReferenceJoinSiblings(expected []common.Hash) {
	f.t.Helper()
	const storedSiblings = int(model.Log2MaxUarchCyclesPerMCycle)
	chain := f.joinSiblings()
	f.r.Len(expected, len(chain))
	for i, hash := range expected {
		f.r.Equal(hash, common.Hash(chain[i]), "contract join sibling %d", i)
	}
	f.r.True(slices.ContainsFunc(expected[1:storedSiblings], func(hash common.Hash) bool {
		return hash != expected[0]
	}), "the final-period proof must include distinct siblings")
	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	var payload []byte
	err = conn.QueryRow(f.ctx, `SELECT payload FROM prt_child_join_proof WHERE `+collectionChildWhere,
		f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()).Scan(&payload)
	f.r.NoError(err)
	f.r.Len(payload, storedSiblings*common.HashLength)
	for i, hash := range expected[:storedSiblings] {
		f.r.True(bytes.Equal(hash[:], payload[i*common.HashLength:(i+1)*common.HashLength]), "stored join sibling %d", i)
	}
}

type coldReplayCoordinate struct {
	purpose      string
	input, cycle uint64
	base         string
}

const (
	denseRootSample = "root sample"
	denseChildSpan  = "child span"
	denseJoinProof  = "final-period proof"
	densePeriod     = "opened period"
	denseWitness    = "STEP"
)

func (f *collectionFixture) requireDenseReplaySessions(before, after []collectionTraceEvent, origin uint64) {
	f.t.Helper()
	const input = uint64(0) // referenceInputBytes requires the one InputAdded at index zero.
	base := f.child.descriptor.BaseCycle.String()
	end := origin + 1<<(f.child.descriptor.Height-model.Log2MaxUarchCyclesPerMCycle)
	expect := map[coldReplayCoordinate]int{
		{denseRootSample, input, origin, base}: 1,
		{denseChildSpan, input, origin, base}:  1,
		{denseJoinProof, input, end - 1, base}: 1,
		{densePeriod, input, origin, base}:     1,
		{denseWitness, input, origin, base}:    1,
	}
	coords := func(oldEvents, newEvents []collectionTraceEvent) map[coldReplayCoordinate]int {
		return f.denseReplayCoordinates(oldEvents, newEvents, origin, end)
	}
	got := coords(before, after)
	f.r.Equal(expect, got)

	// Remove the whole final-period proof session, then replace it with a second STEP
	// session at the same coordinate as the real STEP. The record count
	// alone would accept the replacement.
	isProof := func(event collectionTraceEvent) bool {
		return event.Kind == childRPCFinished && event.Method == childCollectionName &&
			event.Height != nil && *event.Height == 0 && event.StartCycle != nil && *event.StartCycle < event.Target
	}
	isWitness := func(event collectionTraceEvent) bool {
		return event.Kind == childRPCFinished && event.Method == childWitnessName && event.StartCycle != nil
	}
	proofIndex := slices.IndexFunc(before, isProof)
	stepIndex := slices.IndexFunc(after, isWitness)
	f.r.NotEqual(-1, proofIndex)
	f.r.NotEqual(-1, stepIndex)
	proofPID, stepPID := before[proofIndex].PID, after[stepIndex].PID
	noProof := slices.DeleteFunc(slices.Clone(before), func(event collectionTraceEvent) bool { return event.PID == proofPID })
	missing := coords(noProof, after)
	f.r.False(maps.Equal(expect, missing), "the trace must include the final-period proof")

	duplicate := slices.Clone(after)
	for _, event := range after {
		if event.PID == stepPID {
			event.PID = proofPID
			duplicate = append(duplicate, event)
		}
	}
	repeated := coords(noProof, duplicate)
	sessions := func(positions map[coldReplayCoordinate]int) int {
		total := 0
		for _, count := range positions {
			total += count
		}
		return total
	}
	f.r.Equal(sessions(expect), sessions(repeated))
	f.r.False(maps.Equal(expect, repeated), "a second STEP cannot take the place of the final-period proof")
	f.t.Log("cold replay controls rejected a missing final-period proof and a duplicate STEP with the same session count")
}

func (f *collectionFixture) denseReplayCoordinates(
	before, after []collectionTraceEvent, origin, end uint64,
) map[coldReplayCoordinate]int {
	f.t.Helper()
	const input = uint64(0)
	base := f.child.descriptor.BaseCycle.String()
	actual := make(map[coldReplayCoordinate]int)
	oldPIDs := make(map[int]coldReplayCoordinate)
	for _, event := range before {
		if event.Kind != childRPCFinished || event.StartCycle == nil {
			continue
		}
		var purpose string
		switch {
		case event.Method == childBundleName:
			purpose = denseRootSample
		case event.Method == childCollectionName && event.Height != nil && *event.Height == int(model.Log2MaxUarchCyclesPerMCycle):
			purpose = denseChildSpan
		case event.Method == childCollectionName && event.Height != nil && *event.Height == 0 && event.Target != *event.StartCycle:
			f.r.Equal(end, event.Target)
			purpose = denseJoinProof
		default:
			continue
		}
		if prior, seen := oldPIDs[event.PID]; seen {
			f.r.Equal(denseChildSpan, prior.purpose)
			f.r.Equal(denseChildSpan, purpose, "only the span has multiple collection calls in one session")
			continue
		}
		key := coldReplayCoordinate{purpose, input, *event.StartCycle, base}
		oldPIDs[event.PID] = key
		actual[key]++
	}
	newPIDs := make(map[int]coldReplayCoordinate)
	for _, event := range after {
		if event.Kind != childRPCFinished || event.StartCycle == nil {
			continue
		}
		var purpose string
		switch {
		case event.Method == childCollectionName && event.Height != nil && *event.Height == 0 && event.Target != *event.StartCycle:
			f.r.Equal(origin+1, event.Target)
			purpose = densePeriod
		case event.Method == childWitnessName:
			purpose = denseWitness
		default:
			continue
		}
		f.r.NotContains(oldPIDs, event.PID, "the restarted process must use new machine sessions")
		key := coldReplayCoordinate{purpose, input, *event.StartCycle, base}
		f.r.NotContains(newPIDs, event.PID, "opening a period and making STEP each take one recorded call")
		newPIDs[event.PID] = key
		actual[key]++
	}
	for _, window := range []struct {
		events []collectionTraceEvent
		pids   map[int]coldReplayCoordinate
	}{
		{before, oldPIDs}, {after, newPIDs},
	} {
		var opened []int
		for _, event := range window.events {
			if event.Kind == childProxyStarted {
				opened = append(opened, event.PID)
			}
		}
		f.r.ElementsMatch(opened, slices.Collect(maps.Keys(window.pids)))
	}
	return actual
}
