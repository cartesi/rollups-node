// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"encoding/binary"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type dynamicCollection struct {
	proxy        collectionProxy
	restartTrace int
}

func startDynamicCollectionFixture(t *testing.T) *dynamicCollection {
	t.Helper()
	if !isNodeSelfManaged() {
		t.Skip("collection tracing needs a test-managed node")
	}
	proxy := buildCollectionProxy(t)
	proxy.configure(t, collectionProxyOptions{})
	startNodeWithProxy(t, proxy)
	return &dynamicCollection{proxy: proxy}
}

func (d *dynamicGame) restartFromStoredChild(oracle dynamicDisputeOracle, nodeChild common.Hash) {
	d.t.Helper()
	dsn, err := config.GetDatabaseConnection()
	d.r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(d.ctx, dsn.Raw())
	d.r.NoError(err)
	defer repo.Close()
	app, err := repo.GetApplication(d.ctx, d.appName)
	d.r.NoError(err)
	base, err := model.Uint256FromBig(oracle.ChildBase)
	d.r.NoError(err)
	key := repository.ChildOpeningKey{ApplicationID: app.ID, EpochIndex: d.epoch.Index, BaseCycle: base}
	saved, err := repo.GetPublishedChild(d.ctx, key, repository.PublishedChildQuery{ChunkCount: 1, JoinProof: true})
	d.r.NoError(err)
	d.r.NotNil(saved)
	d.r.True(saved.Opening.Valid())
	d.r.Equal(nodeChild, saved.Opening.Root, "committed header must be durable before the node restarts")
	d.r.Equal(oracle.ChildInitial, saved.Opening.InitialHash)
	d.r.Equal(oracle.ChildFinal, saved.Opening.FinalStateHash)
	d.r.Len(saved.Chunks, 1, "one chunk contains the entire small child")
	chunk := saved.Chunks[0]
	d.r.Zero(chunk.Index)
	d.r.Equal(nodeChild, chunk.SpanRoot)
	d.r.Equal(oracle.ChildFinal, chunk.EndStateHash)
	count := uint64(1) << (d.step - dynamicUArchBits)
	d.r.EqualValues(count*common.HashLength, len(chunk.Periods))
	d.r.Equal(nodeChild, oracle.HonestChild.root(), "the node must join the independently calculated child")
	for i := range count {
		offset := i * common.HashLength
		d.r.Equal(oracle.HonestChild.subtree(i<<dynamicUArchBits, dynamicUArchBits),
			common.Hash(chunk.Periods[offset:offset+common.HashLength]), "stored native period %d", i)
	}
	final, siblings := oracle.HonestChild.proof((uint64(1) << d.step) - 1)
	d.r.Equal(oracle.ChildFinal, final)
	d.r.Len(saved.JoinProof, dynamicUArchBits*common.HashLength)
	for i, sibling := range siblings[:dynamicUArchBits] {
		offset := i * common.HashLength
		d.r.Equal(sibling, common.Hash(saved.JoinProof[offset:offset+common.HashLength]), "stored final-period sibling %d", i)
	}

	owner := collectionProcess(d.t).Pid
	events := d.collection.proxy.events(d.t)
	started := slices.DeleteFunc(collectionCalls(events, "started"), func(e collectionTraceEvent) bool { return e.Parent != owner })
	finished := slices.DeleteFunc(collectionCalls(events, childRPCFinished), func(e collectionTraceEvent) bool { return e.Parent != owner })
	// The emulator collects at most 64 mcycles per request and an automatic
	// yield ends a request early.
	d.r.GreaterOrEqual(len(started), 2, "one durable row must need multiple emulator requests")
	d.r.Len(finished, len(started), "all requested native periods must have been collected")
	d.r.True(oracle.ChildActiveMCycles > 64 || oracle.ChildHasAutomaticYield)
	input := d.trace.inputs[oracle.InputIndex]
	// Root samples restart at each input: the child starts at the input start
	// plus MCycle rounded down to count.
	periodStart := input.start + oracle.MCycle/count*count
	current := periodStart
	var total time.Duration
	for i, e := range finished {
		d.r.Equal(started[0].PID, e.PID, "all native periods must come from the same private replay")
		d.r.Equal(e.PID, started[i].PID)
		d.r.Equal(e.Sequence, started[i].Sequence)
		d.r.False(e.Altered)
		d.r.NotNil(e.StartCycle)
		d.r.Equal(current, *e.StartCycle, "aggregate RPC %d must resume at the previous cycle or yield", i)
		target := min(current+64, periodStart+count)
		d.r.Equal(target, e.Target, "aggregate RPC %d must cover up to 64 native cycles", i)
		d.r.Equal(target, started[i].Target)
		total += time.Duration(e.Nanos)
		reached := target
		for _, yield := range input.automatic {
			absolute := input.start + yield
			if current < absolute && absolute <= target {
				reached = min(reached, absolute)
			}
		}
		current = reached
	}
	d.t.Logf("step %d saved %d native hashes after %d aggregate RPCs in %s", d.step, count, len(finished), total)
	d.restartCollectionNode()
}

func (d *dynamicGame) restartCollectionNode() {
	d.t.Helper()
	before := collectionProcess(d.t).Pid
	stopCollectionNode(d.t)
	d.collection.proxy.requireProcessesExited(d.t)
	d.collection.restartTrace = len(d.collection.proxy.events(d.t))
	startSharedNodeWithEnv(d.t, "CARTESI_JSONRPC_MACHINE="+d.collection.proxy.path)
	d.r.NotEqual(before, collectionProcess(d.t).Pid, "the next move must come from a restarted process")
}

func (d *dynamicGame) logDynamicCollectionTimes(oracle dynamicDisputeOracle) {
	d.t.Helper()
	var rootCalls []time.Duration
	for _, event := range d.collection.proxy.events(d.t) {
		if event.Kind == childRPCFinished && event.Method == childBundleName {
			rootCalls = append(rootCalls, time.Duration(event.Nanos))
		}
	}
	d.r.NotEmpty(rootCalls, "the disputed root sample must open through the emulator")
	d.t.Logf("step %d, agree cycle %s, root CollectMCycleBundle RPC times: %s", d.step, oracle.Cycle, rootCalls)
}

func (d *dynamicGame) requireFirstStoredAdvance(
	child common.Address, id itournament.MatchId, oracle dynamicDisputeOracle, from uint64,
) {
	d.t.Helper()
	tx := d.waitDynamicMove(child, id, "advanceMatch", from)
	meta, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	args, err := meta.Methods["advanceMatch"].Inputs.Unpack(tx.Data()[4:])
	d.r.NoError(err)
	d.r.Len(args, 5)

	segment := oracle.LeafPosition >> (d.step - 1) << (d.step - 1)
	left, right := oracle.HonestChild.pairAt(0, d.step)
	divergentLeft, divergentRight := oracle.HonestChild.pairAt(segment, d.step-1)
	d.r.Equal([32]byte(left), args[1])
	d.r.Equal([32]byte(right), args[2])
	d.r.Equal([32]byte(divergentLeft), args[3], "first descendant at height %d", d.step-2)
	d.r.Equal([32]byte(divergentRight), args[4], "second descendant at height %d", d.step-2)

	view := d.matchView(child, id)
	d.r.Equal(model.MatchPhaseBisecting, view.Phase)
	d.r.NotNil(view.Bisecting)
	d.r.Equal(d.step-1, view.Bisecting.CurrentHeight)
	d.r.True(view.Bisecting.SegmentStartPosition.IsUint64())
	d.r.Equal(segment, view.Bisecting.SegmentStartPosition.Uint64())
	d.r.Equal(model.CommitmentSideTwo, view.Bisecting.Responder)
	events := d.collection.proxy.events(d.t)
	d.r.GreaterOrEqual(len(events), d.collection.restartTrace)
	d.r.Empty(collectionCalls(events[d.collection.restartTrace:], "started"),
		"the first signed move after the restart must reach the chain without a new native period collection")
}

func (d *dynamicGame) requireDynamicOpeningWitness(
	child common.Address, id itournament.MatchId, from uint64, input []byte,
) {
	d.t.Helper()
	tx := d.waitDynamicMove(child, id, "winLeafMatch", from)
	meta, err := itournament.ITournamentMetaData.GetAbi()
	d.r.NoError(err)
	args, err := meta.Methods["winLeafMatch"].Inputs.Unpack(tx.Data()[4:])
	d.r.NoError(err)
	d.r.Len(args, 4)
	witness, ok := args[3].([]byte)
	d.r.True(ok)
	d.r.Greater(len(witness), 8+len(input), "opening includes the input and the state transition evidence")
	d.r.Equal(uint64(len(input)), binary.BigEndian.Uint64(witness))
	d.r.Equal(input, witness[8:8+len(input)])
}

func (d *dynamicGame) waitDynamicMove(
	child common.Address, id itournament.MatchId, method string, from uint64,
) *types.Transaction {
	d.t.Helper()
	f := collectionFixture{t: d.t, r: d.r, ctx: d.ctx, client: d.client, signer: d.nodeSigner}
	tx, _ := f.waitNodeTx(collectionTournament{address: child}, method, &id, from, time.Minute)
	return tx
}
