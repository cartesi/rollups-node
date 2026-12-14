// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"encoding/json"
	"math/big"
	"sort"
	"testing"

	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

// An epoch position counts uarch steps: input<<68 | mcycle<<20 | ucycle.
// An epoch has 2^24 inputs, an input 2^48 mcycles and an mcycle 2^20 uarch steps.
// The root tree of step s has 2^(92−s) leaves of 2^s steps; the child tree has 2^s leaves.
const (
	dynamicInputBits  = 68
	dynamicUArchBits  = 20
	dynamicEpochBits  = 92
	dynamicUArchSteps = 1 << dynamicUArchBits
)

const automaticYieldRPCBreak = "yielded_automatically"

type dynamicDisputeTarget uint8

const (
	dynamicFirstStep     dynamicDisputeTarget = iota // the first uarch step of the input; its STEP proof carries the input
	dynamicInteriorYield                             // the last uarch step before the first automatic yield
	dynamicOutputsRoot                               // the first mcycle step between the last automatic yield and the end of the input
	dynamicRejectedTail                              // the last uarch step of a rejected input
)

// before is the machine state before the input. start is the machine mcycle
// when the input arrives. end and each automatic yield count mcycles from start.
type dynamicDisputeInputTrace struct {
	before     common.Hash
	start, end uint64
	automatic  []uint64
	rejected   bool
}

type dynamicDisputeTrace struct {
	template   string
	rawInputs  [][]byte
	inputs     []dynamicDisputeInputTrace
	step       uint64
	Initial    common.Hash
	FinalState common.Hash
	Root       *dynamicDisputeTree
	Outputs    [][][]byte
}

func (trace *dynamicDisputeTrace) HonestRoot() common.Hash {
	return trace.Root.root()
}

// dynamicDisputeOracle locates one divergence. Cycle counts uarch steps from the
// epoch start. RootPosition = Cycle >> step is the root leaf that the rival
// changes and ChildBase = RootPosition << step is the first step of the child.
// LeafPosition = Cycle − ChildBase is the child leaf that the rival changes.
// MCycle and UCycle locate Cycle in input InputIndex from the start of that input.
// Root and Child are the rival trees. HonestChild is the node's child.
type dynamicDisputeOracle struct {
	Root, Child, HonestChild   *dynamicDisputeTree
	Cycle, ChildBase           *big.Int
	RootPosition, LeafPosition uint64
	InputIndex                 int
	MCycle, UCycle             uint64
	ChildInitial, ChildFinal   common.Hash
	ChildActiveMCycles         uint64
	ChildHasAutomaticYield     bool
}

type dynamicHashRun struct {
	end  uint64
	hash common.Hash
}

type dynamicTreeNode struct {
	start, height uint64
}

// dynamicDisputeTree is an independent Merkle tree with 2^height leaves. runs
// holds the roots of consecutive subtrees of 2^unit leaves as (exclusive end
// in subtrees, hash), with equal neighbours merged. open gives the leaves of
// one subtree when a fold needs a height below unit. changes replaces single
// leaves of a rival tree. cache keeps folded nodes.
type dynamicDisputeTree struct {
	t       testing.TB
	height  uint64
	unit    uint64
	runs    []dynamicHashRun
	open    func(uint64) *dynamicDisputeTree
	changes map[uint64]common.Hash
	cache   map[dynamicTreeNode]common.Hash
}

func (tree *dynamicDisputeTree) add(end uint64, hash common.Hash) {
	last := len(tree.runs) - 1
	if last >= 0 {
		tree.t.Helper()
		require.Greater(tree.t, end, tree.runs[last].end)
		if tree.runs[last].hash == hash {
			tree.runs[last].end = end
			return
		}
	}
	tree.runs = append(tree.runs, dynamicHashRun{end: end, hash: hash})
}

func (tree *dynamicDisputeTree) changed(changes map[uint64]common.Hash) *dynamicDisputeTree {
	return &dynamicDisputeTree{
		t: tree.t, height: tree.height, unit: tree.unit, runs: tree.runs, open: tree.open, changes: changes,
	}
}

func dynamicHashPair(left, right common.Hash) common.Hash {
	return crypto.Keccak256Hash(left[:], right[:])
}

func (tree *dynamicDisputeTree) subtree(start, height uint64) common.Hash {
	if tree.cache == nil {
		tree.cache = make(map[dynamicTreeNode]common.Hash)
	}
	key := dynamicTreeNode{start: start, height: height}
	if hash, ok := tree.cache[key]; ok {
		return hash
	}
	hash := tree.fold(start, height)
	tree.cache[key] = hash
	return hash
}

func (tree *dynamicDisputeTree) fold(start, height uint64) common.Hash {
	tree.t.Helper()
	end := start + (uint64(1) << height)
	for index, hash := range tree.changes {
		if index >= start && index < end {
			if height == 0 {
				return hash
			}
			left, right := tree.pairAt(start, height)
			return dynamicHashPair(left, right)
		}
	}
	if height < tree.unit {
		period := start >> tree.unit
		offset := start & ((uint64(1) << tree.unit) - 1)
		return tree.open(period).subtree(offset, height)
	}
	index := sort.Search(len(tree.runs), func(i int) bool { return tree.runs[i].end > start>>tree.unit })
	require.Less(tree.t, index, len(tree.runs), "subtree begins past the trace")
	if (end >> tree.unit) <= tree.runs[index].end {
		hash := tree.runs[index].hash
		for level := tree.unit; level < height; level++ {
			hash = dynamicHashPair(hash, hash)
		}
		return hash
	}
	left, right := tree.pairAt(start, height)
	return dynamicHashPair(left, right)
}

func (tree *dynamicDisputeTree) pairAt(pos, height uint64) (common.Hash, common.Hash) {
	tree.t.Helper()
	require.Positive(tree.t, height)
	require.LessOrEqual(tree.t, height, tree.height)
	width := uint64(1) << (height - 1)
	require.Zero(tree.t, pos%(2*width), "frontier must begin at a subtree boundary")
	return tree.subtree(pos, height-1), tree.subtree(pos+width, height-1)
}

func (tree *dynamicDisputeTree) proof(pos uint64) (common.Hash, []common.Hash) {
	tree.t.Helper()
	require.Less(tree.t, pos, uint64(1)<<tree.height)
	siblings := make([]common.Hash, 0, tree.height)
	for height := uint64(0); height < tree.height; height++ {
		siblings = append(siblings, tree.subtree(((pos>>height)^1)<<height, height))
	}
	return tree.subtree(pos, 0), siblings
}

func (tree *dynamicDisputeTree) root() common.Hash {
	return tree.subtree(0, tree.height)
}

func (tree *dynamicDisputeTree) final() common.Hash {
	return tree.subtree((uint64(1)<<tree.height)-1, 0)
}

func loadDynamicDisputeMachine(t testing.TB, template string) *emulator.Machine {
	t.Helper()
	// The local C API needs a handle before Load can open a private image.
	machine, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	require.NoError(t, err)
	require.NoError(t, machine.Destroy())
	require.NoError(t, machine.Load(template, ""))
	return machine
}

func closeDynamicDisputeMachine(t testing.TB, machine *emulator.Machine) {
	t.Helper()
	defer machine.Delete()
	require.NoError(t, machine.Destroy())
}

func dynamicMachineHash(t testing.TB, machine *emulator.Machine) common.Hash {
	t.Helper()
	hash, err := machine.GetRootHash()
	require.NoError(t, err)
	return common.Hash(hash)
}

func dynamicMCycle(t testing.TB, machine *emulator.Machine) uint64 {
	t.Helper()
	cycle, err := machine.ReadReg(emulator.REG_MCYCLE)
	require.NoError(t, err)
	return cycle
}

func dynamicDeliver(t testing.TB, machine *emulator.Machine, input []byte, before common.Hash) uint64 {
	t.Helper()
	start := dynamicMCycle(t, machine)
	hash := emulator.Hash(before)
	require.NoError(t, machine.SendCmioResponse(uint16(emulator.YieldReasonAdvanceState), input, &hash))
	require.Equal(t, start, dynamicMCycle(t, machine), "CMIO delivery preserves mcycle")
	return start
}

func (trace *dynamicDisputeTrace) openBoundary(t testing.TB, index int, expected common.Hash) *emulator.Machine {
	t.Helper()
	machine := loadDynamicDisputeMachine(t, trace.template)
	for previous := 0; previous < index; previous++ {
		input := trace.inputs[previous]
		if input.rejected {
			continue
		}
		start := dynamicDeliver(t, machine, trace.rawInputs[previous], input.before)
		for {
			reason, err := machine.Run(start + 1<<(dynamicInputBits-dynamicUArchBits))
			require.NoError(t, err)
			if reason == emulator.BreakReasonYieldedManually {
				command, reason, _, err := machine.ReceiveCmioRequest()
				require.NoError(t, err)
				require.Equal(t, uint8(emulator.YieldManual), command)
				require.Equal(t, uint16(emulator.ManualYieldReasonAccepted), reason)
				break
			}
			require.Equal(t, emulator.BreakReasonYieldedAutomatically, reason)
		}
	}
	require.Equal(t, expected, dynamicMachineHash(t, machine), "independent input boundary %d", index)
	return machine
}

func readDynamicDisputeTrace(t testing.TB, template string, rawInputs [][]byte, step uint64) *dynamicDisputeTrace {
	t.Helper()
	require.Contains(t, []uint64{29, 30}, step)
	require.Equal(t, uint64(23000), emulator.GetVersion())
	trace := &dynamicDisputeTrace{
		template: template, rawInputs: rawInputs, step: step,
		Root: &dynamicDisputeTree{t: t, height: dynamicEpochBits - step},
	}
	machine := loadDynamicDisputeMachine(t, template)
	defer func() {
		if machine != nil {
			closeDynamicDisputeMachine(t, machine)
		}
	}()
	march, err := machine.ReadReg(emulator.REG_MARCHID)
	require.NoError(t, err)
	require.Equal(t, uint64(23), march)
	trace.Initial = dynamicMachineHash(t, machine)
	trace.FinalState = trace.Initial

	leavesPerInput := uint64(1) << (dynamicInputBits - step)
	for index, rawInput := range rawInputs {
		position := uint64(index) * leavesPerInput
		var input dynamicDisputeInputTrace
		input.before = trace.FinalState
		start := dynamicDeliver(t, machine, rawInput, input.before)
		input.start = start
		var phase uint64
		var outputs [][]byte
		for {
			raw, err := machine.CollectMCycleRootHashes(start+1<<(dynamicInputBits-dynamicUArchBits),
				step-dynamicUArchBits, phase, 0, nil)
			require.NoError(t, err)
			var reply struct {
				Encoded [][]byte `json:"hashes"`
				Phase   uint64   `json:"mcycle_phase"`
				Break   string   `json:"break_reason"`
			}
			require.NoError(t, json.Unmarshal(raw, &reply))
			phase = reply.Phase
			cycle := dynamicMCycle(t, machine) - start
			command, reason, data, err := machine.ReceiveCmioRequest()
			require.NoError(t, err)
			for _, decoded := range reply.Encoded {
				require.Len(t, decoded, common.HashLength)
				position++
				trace.Root.add(position, common.BytesToHash(decoded))
			}
			if reply.Break == automaticYieldRPCBreak {
				require.Equal(t, uint8(emulator.YieldAutomatic), command)
				input.automatic = append(input.automatic, cycle)
				if reason == uint16(emulator.AutomaticYieldReasonOutput) {
					outputs = append(outputs, data)
				}
				continue
			}
			require.Equal(t, "yielded_manually", reply.Break, "oracle expects an input that finishes in the fixture")
			require.Equal(t, uint8(emulator.YieldManual), command)
			input.end = cycle
			input.rejected = reason == uint16(emulator.ManualYieldReasonRejected)
			if !input.rejected {
				require.Equal(t, uint16(emulator.ManualYieldReasonAccepted), reason)
				trace.FinalState = dynamicMachineHash(t, machine)
			}
			break
		}
		end := uint64(index+1) * leavesPerInput
		require.Less(t, position, end, "fixture leaves room for fixed-point padding")
		require.Equal(t, trace.FinalState, trace.Root.runs[len(trace.Root.runs)-1].hash,
			"the fixed-point sample must equal the committed input boundary")
		trace.Root.add(end, trace.FinalState)
		trace.inputs = append(trace.inputs, input)
		trace.Outputs = append(trace.Outputs, outputs)
		if input.rejected && index+1 < len(rawInputs) {
			closeDynamicDisputeMachine(t, machine)
			machine = nil
			machine = trace.openBoundary(t, index+1, input.before)
		}
	}
	trace.Root.add(uint64(1)<<trace.Root.height, trace.FinalState)
	return trace
}

type dynamicPeriods struct {
	Hashes  [][]byte `json:"hashes"`
	Offsets []int    `json:"mcycle_hash_offsets"`
	Break   string   `json:"break_reason"`
}

func collectDynamicPeriods(
	t testing.TB, machine *emulator.Machine, target uint64, height int32, tail emulator.RevertUarchTail,
) dynamicPeriods {
	t.Helper()
	raw, err := machine.CollectUarchCycleRootHashes(target, height, tail)
	require.NoError(t, err)
	var periods dynamicPeriods
	require.NoError(t, json.Unmarshal(raw, &periods))
	require.NotEmpty(t, periods.Offsets)
	require.Zero(t, periods.Offsets[0])
	require.Equal(t, len(periods.Hashes), periods.Offsets[len(periods.Offsets)-1])
	return periods
}

func (trace *dynamicDisputeTrace) openPeriodMachine(
	t testing.TB, index int, mcycle uint64,
) (*emulator.Machine, emulator.RevertUarchTail) {
	t.Helper()
	machine := trace.openBoundary(t, index, trace.inputs[index].before)
	start := dynamicMCycle(t, machine)
	revert := collectDynamicPeriods(t, machine, start, 0, nil)
	require.Len(t, revert.Offsets, 2)
	require.Equal(t, trace.inputs[index].before, dynamicMachineHash(t, machine))
	tail, err := json.Marshal(revert.Hashes)
	require.NoError(t, err)
	if trace.inputs[index].rejected && mcycle >= trace.inputs[index].end {
		return machine, tail
	}
	dynamicDeliver(t, machine, trace.rawInputs[index], trace.inputs[index].before)
	for {
		current := dynamicMCycle(t, machine)
		if current == start+mcycle {
			break
		}
		require.Less(t, current, start+mcycle)
		reason, err := machine.Run(start + mcycle)
		require.NoError(t, err)
		if reason == emulator.BreakReasonYieldedManually {
			break
		}
		require.Contains(t, []emulator.BreakReason{
			emulator.BreakReasonReachedTargetMcycle, emulator.BreakReasonYieldedAutomatically,
		}, reason)
	}
	return machine, tail
}

func (trace *dynamicDisputeTrace) openNativePeriod(t testing.TB, index int, mcycle uint64) *dynamicDisputeTree {
	t.Helper()
	machine, tail := trace.openPeriodMachine(t, index, mcycle)
	defer closeDynamicDisputeMachine(t, machine)
	current := dynamicMCycle(t, machine)
	periods := collectDynamicPeriods(t, machine, current+1, 0, tail)
	require.GreaterOrEqual(t, len(periods.Offsets), 2)
	first := periods.Offsets[1]
	require.GreaterOrEqual(t, first, 2)
	require.LessOrEqual(t, first, dynamicUArchSteps)
	tree := &dynamicDisputeTree{t: t, height: dynamicUArchBits}
	for i, decoded := range periods.Hashes[:first] {
		require.Len(t, decoded, common.HashLength)
		through := uint64(i + 1)
		if i >= first-2 {
			// The halted uarch is fixed until the final leaf closes its period.
			through = dynamicUArchSteps - uint64(first-1-i) //nolint:gosec // i is within the first period.
		}
		tree.add(through, common.BytesToHash(decoded))
	}
	return tree
}

func (trace *dynamicDisputeTrace) honestChild(t testing.TB, index int, start uint64) *dynamicDisputeTree {
	t.Helper()
	machine, tail := trace.openPeriodMachine(t, index, start)
	defer closeDynamicDisputeMachine(t, machine)
	count := uint64(1) << (trace.step - dynamicUArchBits)
	current := dynamicMCycle(t, machine)
	finish := current + count
	tree := &dynamicDisputeTree{t: t, height: trace.step, unit: dynamicUArchBits}
	var period uint64
	for period < count {
		reply := collectDynamicPeriods(t, machine, finish, dynamicUArchBits, tail)
		for i, through := range reply.Offsets[1:] {
			if period == count {
				break
			}
			require.Equal(t, 2, through-reply.Offsets[i], "native period carries padding and complete roots")
			decoded := reply.Hashes[through-1]
			require.Len(t, decoded, common.HashLength)
			period++
			tree.add(period, common.BytesToHash(decoded))
		}
		reached := dynamicMCycle(t, machine)
		if reply.Break == "yielded_manually" {
			require.Positive(t, period)
			if period < count {
				tree.add(count, tree.runs[len(tree.runs)-1].hash)
			}
			break
		}
		require.Contains(t, []string{automaticYieldRPCBreak, "reached_target_mcycle"}, reply.Break)
		require.Greater(t, reached, current)
		current = reached
	}
	opened := make(map[uint64]*dynamicDisputeTree)
	tree.open = func(slot uint64) *dynamicDisputeTree {
		leaves := opened[slot]
		if leaves == nil {
			leaves = trace.openNativePeriod(t, index, start+slot)
			opened[slot] = leaves
			require.Equal(t, tree.subtree(slot<<dynamicUArchBits, dynamicUArchBits), leaves.root(),
				"detailed leaves must fold to native period %d", slot)
		}
		return leaves
	}
	return tree
}

func (trace *dynamicDisputeTrace) Dispute(t testing.TB, index int, target dynamicDisputeTarget) dynamicDisputeOracle {
	t.Helper()
	require.Less(t, index, len(trace.inputs))
	input := trace.inputs[index]
	periodLength := uint64(1) << (trace.step - dynamicUArchBits)
	var mcycle, ucycle uint64
	switch target {
	case dynamicFirstStep:
	case dynamicInteriorYield:
		require.NotEmpty(t, input.automatic)
		yield := input.automatic[0]
		require.NotZero(t, yield%periodLength, "yield must be strictly inside the child period")
		mcycle = yield - 1
		ucycle = dynamicUArchSteps - 1
	case dynamicOutputsRoot:
		require.NotEmpty(t, input.automatic)
		lastYield := input.automatic[len(input.automatic)-1]
		require.Greater(t, input.end, lastYield+1)
		mcycle = lastYield + (input.end-lastYield)/2
	case dynamicRejectedTail:
		require.True(t, input.rejected)
		require.Positive(t, input.end)
		mcycle, ucycle = input.end-1, dynamicUArchSteps-1
	}

	cycle := new(big.Int).Lsh(big.NewInt(int64(index)), dynamicInputBits)
	cycle.Or(cycle, new(big.Int).SetUint64(mcycle<<dynamicUArchBits|ucycle))
	rootPosition := new(big.Int).Rsh(new(big.Int).Set(cycle), uint(trace.step)).Uint64()
	childBase := new(big.Int).Lsh(new(big.Int).SetUint64(rootPosition), uint(trace.step))
	leafPosition := new(big.Int).Sub(new(big.Int).Set(cycle), childBase).Uint64()
	initial := trace.Initial
	if rootPosition > 0 {
		initial = trace.Root.subtree(rootPosition-1, 0)
	}
	final := trace.Root.subtree(rootPosition, 0)
	periodStart := mcycle / periodLength * periodLength
	periodEnd := periodStart + periodLength
	child := trace.honestChild(t, index, periodStart)
	var containsYield bool
	for _, cycle := range input.automatic {
		containsYield = containsYield || periodStart < cycle && cycle < periodEnd
	}
	require.Equal(t, final, child.final(), "the independent child ends at the honest root sample")
	last := (uint64(1) << trace.step) - 1
	fakeFinal := crypto.Keccak256Hash([]byte("rival endpoint"), final[:])
	leaf := child.subtree(leafPosition, 0)
	changes := map[uint64]common.Hash{leafPosition: crypto.Keccak256Hash([]byte("rival divergence"), leaf[:])}
	changes[last] = fakeFinal
	root := trace.Root.changed(map[uint64]common.Hash{rootPosition: fakeFinal})
	require.Equal(t, trace.FinalState, root.final(), "the rival changes an interior sample, not the epoch final state")
	t.Logf("independent dispute trace: input=%d mcycle=%d ucycle=%d root=%d leaf=%d", index, mcycle, ucycle,
		rootPosition, leafPosition)
	return dynamicDisputeOracle{
		Root: root, Child: child.changed(changes), HonestChild: child, Cycle: cycle, ChildBase: childBase,
		RootPosition: rootPosition, LeafPosition: leafPosition, InputIndex: index, MCycle: mcycle, UCycle: ucycle,
		ChildInitial: initial, ChildFinal: final,
		ChildActiveMCycles: min(input.end, periodEnd) - periodStart, ChildHasAutomaticYield: containsYield,
	}
}
