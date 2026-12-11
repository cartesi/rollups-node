// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const (
	predecessorBundleLeaves = 1 << model.Log2StateHashesPerEntry
	predecessorRootPeriod   = 1 << model.Log2MCycleComputationHashPeriod
	predecessorPrefixLeaves = 2 * predecessorBundleLeaves
	predecessorChildBase    = predecessorPrefixLeaves * predecessorRootPeriod
	predecessorChildLeaf    = 1 << model.Log2MaxUarchCyclesPerMCycle
)

// The rival joins first in each tournament, so the node seals each match. A
// divergence at the first leaf of a bundle or period needs a second replay.
func TestPrtDisputeStoreReadsColdPredecessors(t *testing.T) {
	endpoint := os.Getenv("CARTESI_BLOCKCHAIN_HTTP_ENDPOINT")
	require.NotEmpty(t, endpoint)
	rpc := newPublisherRPCProxy(t, endpoint)
	f := startCollectionFixture(t, collectionProxyOptions{}, false, "CARTESI_BLOCKCHAIN_HTTP_ENDPOINT="+rpc.URL)
	path := filepath.Join(t.TempDir(), "finite-predecessor-guest")
	// The guest takes two mcycles per iteration. Keep a small active part of
	// the child after the root's bundle boundary, followed by fixed padding.
	buildFiniteLoopGuest(f.ctx, t, path, predecessorChildBase/2+32)
	f.deployCollectionApplication(path, 0)
	empty := waitForTournamentAndCommitment(f.ctx, t, f.r, f.name, 0)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	f.r.NoError(err)
	joinSelector := abi.Methods["joinTournament"].ID
	localJoin := func(request publisherRPCRequest) bool {
		call := request.call()
		return request.Method == "eth_estimateGas" && call.From == f.signer && bytes.HasPrefix(call.Input, joinSelector)
	}
	rootGate := rpc.hold(func(request publisherRPCRequest) bool {
		return localJoin(request) && request.call().To != empty.Address
	})
	t.Cleanup(rootGate.release)
	index := f.sendCollectionInput()
	f.waitForCollectionInput(index, 0)
	f.poll("contested root is visible", time.Minute, func() (bool, error) {
		rows, err := readTournaments(f.ctx, f.name)
		if err != nil {
			return false, err
		}
		root := findRootTournament(rows.Data, collectionEpoch)
		if root == nil {
			return false, nil
		}
		f.root = f.tournament(root.Address)
		return true, nil
	})
	f.r.Equal(f.begin, common.Hash(f.root.descriptor.InitialHash))
	ref := f.referencePredecessors()
	f.final = ref.childFinal
	f.badState = crypto.Keccak256Hash([]byte("cold predecessor rival"))
	rootRival, rivalJoinedRoot := f.joinPredecessorRival(f.root, ref.rootPrefix)
	rootGate.release()
	_, localJoinedRoot := f.waitNodeTx(f.root, "joinTournament", nil, rivalJoinedRoot.BlockNumber.Uint64()+1, time.Minute)
	localRoot := f.predecessorLocalCommitment(f.root, localJoinedRoot)
	epoch, err := readEpoch(f.ctx, f.name, collectionEpoch)
	f.r.NoError(err)
	f.r.Equal(&localRoot, epoch.Commitment)
	rootID := itournament.MatchId{CommitmentOne: rootRival.root(), CommitmentTwo: localRoot}

	conn, err := pgx.Connect(f.ctx, f.dsn)
	f.r.NoError(err)
	defer conn.Close(f.ctx)
	const rootBundles = `SELECT COALESCE(array_agg(bundle_index::bigint ORDER BY bundle_index), '{}')
		FROM prt_root_entry_samples WHERE application_id=$1 AND epoch_index=$2 AND input_index=0`
	readRootBundles := func() []int64 {
		var bundles []int64
		f.r.NoError(conn.QueryRow(f.ctx, rootBundles, f.app.ID, collectionEpoch).Scan(&bundles))
		return bundles
	}
	rootSealSelector := abi.Methods["sealInnerMatchAndCreateInnerTournament"].ID
	rootSealGate := rpc.hold(func(request publisherRPCRequest) bool {
		call := request.call()
		return request.Method == rpcEstimateGas && call.From == f.signer &&
			call.To == f.root.address && bytes.HasPrefix(call.Input, rootSealSelector)
	})
	t.Cleanup(rootSealGate.release)
	childGate := rpc.hold(localJoin)
	t.Cleanup(childGate.release)
	rootLastMove := f.playFirstRivalToSeal(f.root, rootID, rootRival, predecessorPrefixLeaves, func() {
		f.r.Empty(readRootBundles(), "the divergent bundle consists entirely of the final state")
	})
	rootSealEstimate := rootSealGate.next(f.ctx, t)
	f.r.Equal([]int64{1}, readRootBundles(), "the predecessor root sample must be durable before the first seal estimate")
	const predecessorPayload = `SELECT payload FROM prt_root_entry_samples
		WHERE application_id=$1 AND epoch_index=$2 AND input_index=0 AND bundle_index=1`
	var payload []byte
	f.r.NoError(conn.QueryRow(f.ctx, predecessorPayload, f.app.ID, collectionEpoch).Scan(&payload))
	wantPayload := make([]byte, 0, predecessorBundleLeaves*common.HashLength)
	for _, leaf := range ref.rootPrefix[predecessorBundleLeaves:] {
		wantPayload = append(wantPayload, leaf.hash[:]...)
	}
	f.r.Equal(wantPayload, payload, "bundle 1 must contain the independently executed leaves")
	rootSealEstimate.allow()
	rootSealGate.release()
	_, rootSeal := f.waitNodeTx(f.root, "sealInnerMatchAndCreateInnerTournament", &rootID, rootLastMove, time.Minute)
	f.r.Equal([]int64{1}, readRootBundles(), "the root seal must use the nonuniform predecessor bundle")
	for _, log := range rootSeal.Logs {
		event, err := f.root.contract.ParseNewInnerTournament(*log)
		if err == nil && log.Address == f.root.address {
			f.r.Equal(crypto.Keccak256Hash(rootID.CommitmentOne[:], rootID.CommitmentTwo[:]), common.Hash(event.MatchIdHash))
			f.r.Equal(f.badState, common.Hash(event.ContestedFinalStateOne))
			f.r.Equal(f.final, common.Hash(event.ContestedFinalStateTwo))
			f.child = f.tournament(event.ChildTournament)
			break
		}
	}
	f.r.NotNil(f.child.contract)
	f.r.Equal(ref.rootAgree, common.Hash(f.child.descriptor.InitialHash))
	f.r.Equal(new(big.Int).SetUint64(predecessorChildBase<<model.Log2MaxUarchCyclesPerMCycle), f.child.descriptor.BaseCycle)
	f.r.Equal(model.Log2RootTournamentStride, f.child.descriptor.Height)
	f.r.Zero(f.child.descriptor.Log2Stride)

	childPrefix := []leafRun{{end: predecessorChildLeaf, level: model.Log2MaxUarchCyclesPerMCycle, hash: ref.periodRoot}}
	childRival, rivalJoinedChild := f.joinPredecessorRival(f.child, childPrefix)
	childGate.release()
	f.r.Greater(f.waitLocalChildJoin(), rivalJoinedChild.BlockNumber.Uint64())
	childID := itournament.MatchId{CommitmentOne: childRival.root(), CommitmentTwo: f.local}
	const childPeriods = `
		SELECT COALESCE(array_agg(period_index::bigint ORDER BY period_index), '{}')
		FROM prt_opened_child_period WHERE ` + collectionChildWhere
	readChildPeriods := func() []int64 {
		var periods []int64
		f.r.NoError(conn.QueryRow(f.ctx, childPeriods, f.app.ID, collectionEpoch, f.child.descriptor.BaseCycle.String()).Scan(&periods))
		return periods
	}
	childSealSelector := abi.Methods["sealLeafMatch"].ID
	childSealGate := rpc.hold(func(request publisherRPCRequest) bool {
		call := request.call()
		return request.Method == rpcEstimateGas && call.From == f.signer &&
			call.To == f.child.address && bytes.HasPrefix(call.Input, childSealSelector)
	})
	t.Cleanup(childSealGate.release)
	childLastMove := f.playFirstRivalToSeal(f.child, childID, childRival, predecessorChildLeaf, func() {
		f.r.Equal([]int64{1}, readChildPeriods(), "only the divergent period is durable before the leaf seal")
	})
	childSealEstimate := childSealGate.next(f.ctx, t)
	f.r.Equal([]int64{0, 1}, readChildPeriods(), "the predecessor child period must be durable before the first leaf seal estimate")
	childSealEstimate.allow()
	childSealGate.release()
	_, childSeal := f.waitNodeTx(f.child, "sealLeafMatch", &childID, childLastMove, time.Minute)
	f.r.Equal([]int64{0, 1}, readChildPeriods(), "the leaf seal first stores the predecessor period")
	matchHash := crypto.Keccak256Hash(childID.CommitmentOne[:], childID.CommitmentTwo[:])
	view, err := f.child.contract.SealedMatch(&bind.CallOpts{Context: f.ctx, BlockNumber: childSeal.BlockNumber}, matchHash)
	f.r.NoError(err)
	const contractSealed = 3
	f.r.EqualValues(contractSealed, view.ActualPhase)
	f.r.Equal(ref.childAgree, common.Hash(view.Value.AgreeState))
	position := new(big.Int).Add(f.child.descriptor.BaseCycle, big.NewInt(predecessorChildLeaf))
	f.r.Equal(position, view.Value.DivergenceCycle)

	var deadline uint64
	for _, log := range childSeal.Logs {
		event, err := f.child.contract.ParseLeafMatchSealed(*log)
		if err == nil && log.Address == f.child.address {
			f.r.Equal(matchHash, common.Hash(event.MatchIdHash))
			f.r.EqualValues(predecessorChildLeaf, event.DivergencePosition.Uint64())
			f.r.Equal(ref.childAgree, common.Hash(event.AgreeState))
			f.r.Equal(f.badState, common.Hash(event.FinalStateOne))
			f.r.Equal(ref.childFirst, common.Hash(event.FinalStateTwo))
			deadline = min(event.DeadlineOne, event.DeadlineTwo)
			break
		}
	}
	f.r.Greater(deadline, childSeal.BlockNumber.Uint64())
	_, won := f.waitNodeTx(f.child, "winLeafMatch", &childID, childSeal.BlockNumber.Uint64(), 2*time.Minute)
	f.r.Less(won.BlockNumber.Uint64(), deadline)
	f.requireStepReceipt(won, childID, model.CommitmentSideTwo)
	f.requirePredecessorSessions(ref)
}

func (f *collectionFixture) joinPredecessorRival(tournament collectionTournament, prefix []leafRun) (*runRivalTree, *types.Receipt) {
	f.t.Helper()
	divergence := prefix[len(prefix)-1].end
	runs := append(append([]leafRun(nil), prefix...), leafRun{start: divergence, end: 1 << tournament.descriptor.Height, hash: f.badState})
	rival := &runRivalTree{tree: &leafRunTree{r: f.r, height: tournament.descriptor.Height, runs: runs}, divergence: divergence}
	state, siblings := rival.leafProof()
	proof := make([][32]byte, len(siblings))
	for i, hash := range siblings {
		proof[i] = hash
	}
	left, right := rival.pairAt(0, tournament.descriptor.Height)
	return rival, f.joinTree(tournament, f.actors[0], state, proof, left, right)
}

func (f *collectionFixture) predecessorLocalCommitment(tournament collectionTournament, receipt *types.Receipt) common.Hash {
	f.t.Helper()
	for _, log := range receipt.Logs {
		event, err := tournament.contract.ParseCommitmentJoined(*log)
		if err == nil && log.Address == tournament.address {
			f.r.Equal(f.signer, event.Submitter)
			f.r.Equal(f.final, common.Hash(event.FinalStateHash))
			return common.Hash(event.Commitment)
		}
	}
	f.t.Fatal("local root join did not emit CommitmentJoined")
	return common.Hash{}
}

func (f *collectionFixture) playFirstRivalToSeal(
	tournament collectionTournament, id itournament.MatchId, rival *runRivalTree, divergence uint64, beforeSeal func(),
) uint64 {
	f.t.Helper()
	var lastMove uint64
	var finalRivalMove bool
	f.poll("first rival drives the match to the node's seal", 5*time.Minute, func() (bool, error) {
		if f.head() <= lastMove+1 {
			return false, nil
		}
		view, err := f.snapshot(tournament, id)
		if err != nil {
			return false, err
		}
		front := view.Bisecting
		if front == nil || front.Responder != model.CommitmentSideOne {
			return false, nil
		}
		h, start := front.CurrentHeight, front.SegmentStartPosition.Uint64()
		left, right := rival.pairAt(start, h)
		f.r.Equal(front.RevealingParent, crypto.Keccak256Hash(left[:], right[:]))
		if left == front.WaitingLeft {
			f.r.NotEqual(right, front.WaitingRight)
			start += 1 << (h - 1)
		}
		f.r.Equal(divergence>>uint(h-1)<<uint(h-1), start)
		if h == 2 {
			beforeSeal()
			finalRivalMove = true
		}
		nextLeft, nextRight := rival.pairAt(start, h-1)
		lastMove = f.receipt(tournament.contract.AdvanceMatch(f.actors[0], id, left, right, nextLeft, nextRight)).BlockNumber.Uint64()
		return finalRivalMove, nil
	})
	return lastMove
}

type predecessorReference struct {
	origin, fixed          uint64
	rootPrefix             []leafRun
	rootAgree, periodRoot  common.Hash
	childAgree, childFirst common.Hash
	childFinal             common.Hash
}

// Use InputAdded and the release C API to construct the rival's common prefix
// and the expected seal values. No rows written by the node enter this oracle.
func (f *collectionFixture) referencePredecessors() predecessorReference {
	f.t.Helper()
	vm, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	f.r.NoError(err)
	defer vm.Delete()
	f.r.NoError(vm.Destroy())
	f.r.NoError(vm.Load(f.app.TemplateURI, ""))
	defer func() { f.r.NoError(vm.Destroy()) }()
	before, err := vm.GetRootHash()
	f.r.NoError(err)
	f.r.Equal(f.begin, common.Hash(before))
	_, revert := f.referenceRevertTail(vm)
	f.r.NoError(vm.SendCmioResponse(uint16(machine.AdvanceStateRequest), f.referenceInputBytes(), &before))
	origin, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)
	ref := predecessorReference{origin: origin, rootPrefix: make([]leafRun, 0, predecessorPrefixLeaves)}
	for leaf := uint64(0); leaf < predecessorPrefixLeaves; leaf++ {
		reason, err := vm.Run(origin + (leaf+1)*predecessorRootPeriod)
		f.r.NoError(err)
		f.r.Equal(emulator.BreakReasonReachedTargetMcycle, reason)
		hash, err := vm.GetRootHash()
		f.r.NoError(err)
		ref.rootPrefix = append(ref.rootPrefix, leafRun{start: leaf, end: leaf + 1, hash: common.Hash(hash)})
	}
	ref.rootAgree = ref.rootPrefix[len(ref.rootPrefix)-1].hash
	base := origin + predecessorChildBase
	readPeriod := func(target uint64, height int32) []string {
		raw, err := vm.CollectUarchCycleRootHashes(target, height, revert)
		f.r.NoError(err)
		var result referencePeriods
		f.r.NoError(json.Unmarshal(raw, &result))
		f.r.Equal("reached_target_mcycle", result.Reason)
		f.r.Len(result.Offsets, 2)
		f.r.EqualValues(0, result.Offsets[0])
		f.r.EqualValues(len(result.Hashes), result.Offsets[1])
		return result.Hashes
	}
	readHash := func(encoded string) common.Hash {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		f.r.NoError(err)
		f.r.Len(raw, common.HashLength)
		return common.BytesToHash(raw)
	}
	period := readPeriod(base+1, int32(model.Log2MaxUarchCyclesPerMCycle))
	f.r.NotEmpty(period)
	// The last hash in this offset is the full period root. The SDK
	// can also return hashes at lower levels for the same interval.
	ref.periodRoot = readHash(period[len(period)-1])
	agree, err := vm.GetRootHash()
	f.r.NoError(err)
	ref.childAgree = common.Hash(agree)
	first := readPeriod(base+2, 0)
	f.r.Greater(len(first), 2)
	ref.childFirst = readHash(first[0])
	reason, err := vm.Run(base + 1024)
	f.r.NoError(err)
	f.r.Equal(emulator.BreakReasonYieldedManually, reason, "only the first chunk has active periods")
	fixed, err := vm.ReadReg(emulator.REG_MCYCLE)
	f.r.NoError(err)
	f.r.Less(fixed, base+predecessorRootPeriod, "the first sample of the divergent bundle already sees the final state")
	final, err := vm.GetRootHash()
	f.r.NoError(err)
	ref.fixed, ref.childFinal = fixed, common.Hash(final)
	return ref
}

func (f *collectionFixture) requirePredecessorSessions(ref predecessorReference) {
	f.t.Helper()
	const sample, span, proof = "root predecessor", "child span", "final-period proof"
	const period, predecessor, witness = "opened period", "opened predecessor", "STEP"
	const input = uint64(0)
	base := f.child.descriptor.BaseCycle.String()
	nativeBase := ref.origin + predecessorChildBase
	want := map[coldReplayCoordinate]int{
		{sample, input, ref.origin, "0"}:       1,
		{span, input, nativeBase, base}:        1,
		{proof, input, ref.fixed, base}:        1,
		{period, input, nativeBase + 1, base}:  1,
		{predecessor, input, nativeBase, base}: 1,
		{witness, input, nativeBase + 1, base}: 1,
	}
	classify := func(events []collectionTraceEvent, logSessions bool) (map[coldReplayCoordinate]int, int, int) {
		found := make(map[coldReplayCoordinate]int)
		coordinates := make(map[int]coldReplayCoordinate)
		var launched, classified []int
		var proofPID, stepPID int
		for _, event := range events {
			if event.Kind == childProxyStarted {
				launched = append(launched, event.PID)
				continue
			}
			if event.Kind != childRPCFinished || event.StartCycle == nil {
				continue
			}
			coordinate := coldReplayCoordinate{input: input, cycle: *event.StartCycle, base: base}
			switch {
			case event.Method == childBundleName:
				coordinate.purpose, coordinate.base = sample, "0"
			case event.Method == childCollectionName && event.Height != nil && *event.Height == int(model.Log2MaxUarchCyclesPerMCycle):
				coordinate.purpose = span
			case event.Method == childCollectionName && event.Height != nil && *event.Height == 0 && event.Target > *event.StartCycle:
				switch *event.StartCycle {
				case ref.fixed:
					coordinate.purpose = proof
					proofPID = event.PID
				case nativeBase + 1:
					coordinate.purpose = period
				case nativeBase:
					coordinate.purpose = predecessor
				default:
					f.t.Fatalf("unexpected unbundled period at %d", *event.StartCycle)
				}
			case event.Method == "machine.log_step_uarch":
				coordinate.purpose = witness
				stepPID = event.PID
			default:
				continue
			}
			if previous, ok := coordinates[event.PID]; ok {
				f.r.Equal(span, previous.purpose)
				f.r.Equal(span, coordinate.purpose)
				continue
			}
			coordinates[event.PID] = coordinate
			classified = append(classified, event.PID)
			found[coordinate]++
			if logSessions {
				f.t.Logf("predecessor replay pid=%d purpose=%s input=%d base=%s mcycle=%d target=%d",
					event.PID, coordinate.purpose, coordinate.input, coordinate.base, coordinate.cycle, event.Target)
			}
		}
		f.r.ElementsMatch(launched, classified)
		return found, proofPID, stepPID
	}
	events := f.proxy.events(f.t)
	found, proofPID, stepPID := classify(events, true)
	f.r.Equal(want, found)
	f.r.NotZero(proofPID)
	f.r.NotZero(stepPID)

	noProof := slices.DeleteFunc(slices.Clone(events), func(event collectionTraceEvent) bool { return event.PID == proofPID })
	missing, _, _ := classify(noProof, false)
	f.r.False(maps.Equal(want, missing), "the predecessor trace must include the final-period proof")

	duplicate := slices.Clone(noProof)
	for _, event := range events {
		if event.PID == stepPID {
			event.PID = proofPID
			duplicate = append(duplicate, event)
		}
	}
	repeated, _, _ := classify(duplicate, false)
	sessions := func(positions map[coldReplayCoordinate]int) int {
		total := 0
		for _, count := range positions {
			total += count
		}
		return total
	}
	f.r.Equal(sessions(want), sessions(repeated))
	f.r.False(maps.Equal(want, repeated), "a second STEP cannot take the place of the final-period proof")
}
