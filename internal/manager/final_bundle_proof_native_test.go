// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package manager

import (
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const (
	finalBundleCycleLimit = uint64(1) << model.Log2MaxExecutionCycles
	finalBundleTailCycles = uint64(1) << model.Log2MCyclesPerStateHashEntry
	finalBundleJumpCycles = finalBundleCycleLimit - finalBundleTailCycles
	lastBundleSampleStep  = uint64(1) << 18

	step29                  = 29
	step29SampleCycles      = 512
	step29BundleProofHeight = 15

	manualYieldWord   = emulator.HtifDeviceYield<<emulator.HtifDeviceShift | uint64(emulator.YieldManual)<<emulator.HtifCommandShift
	acceptedYieldWord = manualYieldWord | uint64(emulator.ManualYieldReasonAccepted)<<emulator.HtifReasonShift | machine.HashSize
	rejectedYieldWord = manualYieldWord | uint64(emulator.ManualYieldReasonRejected)<<emulator.HtifReasonShift

	// A guest that stops at lastCycleBeforeLimit fills the last bundle with
	// 63 samples and the final state. One that stops at midBundleCycles has
	// 35 samples and the final state, and the emulator pads the bundle.
	lastCycleBeforeLimit = finalBundleTailCycles - 1
	midBundleCycles      = 35*lastBundleSampleStep + 1
)

type finalBundleJumpBackend struct {
	machine.Backend
	address string
	jumped  bool
	// onJump, if set, receives the backend after the jump and before the run.
	onJump func(jumped machine.Backend, timeout time.Duration) error
}

func (b *finalBundleJumpBackend) ForkServer(timeout time.Duration) (machine.Backend, string, uint32, error) {
	fork, address, pid, err := b.Backend.ForkServer(timeout)
	if err != nil {
		return fork, address, pid, err
	}
	return &finalBundleJumpBackend{Backend: fork, address: address, onJump: b.onJump}, address, pid, nil
}

func (b *finalBundleJumpBackend) RunAndCollectRootHashes(end uint64, state *machine.HashCollectorState,
	timeout time.Duration,
) (machine.BreakReason, error) {
	if b.jumped {
		return b.Backend.RunAndCollectRootHashes(end, state, timeout)
	}
	if len(state.Hashes) != 0 || state.MCyclePhase != 0 || len(state.PartialBundle) != 0 {
		return machine.Failed, errors.New("clock jump requires a fresh collection")
	}
	remote, err := emulator.ConnectServer(b.address, timeout)
	if err != nil {
		return machine.Failed, err
	}
	defer remote.Delete()
	start, err := remote.ReadReg(emulator.REG_MCYCLE)
	if err != nil {
		return machine.Failed, err
	}
	if err := remote.WriteReg(emulator.REG_MCYCLE, start+finalBundleJumpCycles); err != nil {
		return machine.Failed, err
	}
	if b.onJump != nil {
		if err := b.onJump(b.Backend, timeout); err != nil {
			return machine.Failed, err
		}
	}

	// Reserve two slots for the last mixed bundle and the pure fixed-point
	// bundle. The skipped entries only stand for the length of the prefix.
	const entries = model.InputHashCollectionCapacity - 1
	state.Hashes = make([]machine.Hash, entries, entries+2)
	b.jumped = true
	return machine.ReachedTargetMcycle, nil
}

// storeFinalBundleGuest saves a machine at an accepted manual yield. Its
// tx_buffer declares the outputs root of an empty outputs tree, so an accepted
// or a rejected input leaves an epoch that the node can settle. Its guest
// loops forever if cycles is zero. Otherwise its last instruction at cycles
// writes a halt or a manual yield word to HTIF tohost.
func storeFinalBundleGuest(t *testing.T, cycles, tohost uint64) string {
	t.Helper()
	const ramStart = uint64(0x80000000)
	const config = `{
		"processor":{"registers":{"pc":2147483648}},
		"ram":{"length":4096},
		"cmio":{"rx_buffer":{},"tx_buffer":{}}
	}`
	local, err := emulator.CreateMachine(config, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, local.Destroy()); local.Delete() })

	words := []uint32{0x0000006f} // jal zero,0
	if cycles != 0 {
		// Five instructions outside the loop, two per iteration, and
		// one optional nop to select an odd or even stopping cycle.
		odd := (cycles - 5) % 2
		iterations := (cycles - 5 - odd) / 2
		upper := uint32(((iterations + 0x800) >> 12) & 0xfffff)
		lower := uint32(iterations & 0xfff)
		words = []uint32{
			0x400082b7,          // lui t0,0x40008: HTIF MMIO
			0x0002b423,          // sd zero,8(t0): clear fromhost
			upper<<12 | 0x3b7,   // lui t2,upper
			lower<<20 | 0x38393, // addi t2,t2,lower
		}
		if odd != 0 {
			words = append(words, 0x00000013) // nop
		}
		words = append(words,
			0xfff38393, // addi t2,t2,-1
			0xfe039ee3, // bne t2,zero,-4
			0x0132b023, // sd x19,0(t0): write tohost
			0x0000006f, // jal zero,0 (unreachable after the terminal write)
		)
	}
	program := make([]byte, 4*len(words))
	for i, word := range words {
		binary.LittleEndian.PutUint32(program[4*i:], word)
	}
	require.NoError(t, local.WriteMemory(ramStart, program))
	emptyOutputsRoot := merkle.CreatePostContext()[merkle.TREE_DEPTH]
	require.NoError(t, local.WriteMemory(emulator.CmioTxBufferStart, emptyOutputsRoot[:]))
	for _, reg := range []struct {
		id    emulator.RegID
		value uint64
	}{
		{emulator.REG_X19, tohost},
		{emulator.REG_IFLAGS_Y, 1},
		{emulator.REG_HTIF_TOHOST_DEV, emulator.HtifDeviceYield},
		{emulator.REG_HTIF_TOHOST_CMD, uint64(emulator.YieldManual)},
		{emulator.REG_HTIF_TOHOST_REASON, uint64(emulator.ManualYieldReasonAccepted)},
		{emulator.REG_HTIF_TOHOST_DATA, machine.HashSize},
	} {
		require.NoError(t, local.WriteReg(reg.id, reg.value))
	}
	_, err = local.GetRootHash()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "machine")
	require.NoError(t, local.Store(path))
	return path
}

// step29FinalBundleReference samples a second local emulator with plain Run.
// It builds the last bundle from the one periodic root and the terminal root.
func step29FinalBundleReference(t *testing.T, path string, input []byte, checkpoint machine.Hash) (common.Hash, *merkle.Proof) {
	t.Helper()
	oracle, err := emulator.CreateMachine(`{"ram":{"length":4096}}`, "", "")
	require.NoError(t, err)
	defer oracle.Delete()
	require.NoError(t, oracle.Destroy())
	require.NoError(t, oracle.Load(path, ""))
	defer func() { require.NoError(t, oracle.Destroy()) }()
	before, err := oracle.GetRootHash()
	require.NoError(t, err)
	require.Equal(t, checkpoint, before)
	require.NoError(t, oracle.SendCmioResponse(uint16(machine.AdvanceStateRequest), input, &before))
	origin, err := oracle.ReadReg(emulator.REG_MCYCLE)
	require.NoError(t, err)
	start := origin + finalBundleJumpCycles
	require.NoError(t, oracle.WriteReg(emulator.REG_MCYCLE, start))

	sampleCycle := start + step29SampleCycles
	reason, err := oracle.Run(sampleCycle)
	require.NoError(t, err)
	require.Equal(t, emulator.BreakReasonReachedTargetMcycle, reason)
	sample, err := oracle.GetRootHash()
	require.NoError(t, err)
	reason, err = oracle.Run(sampleCycle + 2)
	require.NoError(t, err)
	require.Equal(t, emulator.BreakReasonYieldedManually, reason)
	end, err := oracle.ReadReg(emulator.REG_MCYCLE)
	require.NoError(t, err)
	require.Equal(t, sampleCycle+1, end)
	final, err := oracle.GetRootHash()
	require.NoError(t, err)
	require.NotEqual(t, sample, final)

	tree := merkle.TreeLeaf(common.Hash(sample))
	padding := merkle.TreeLeaf(common.Hash(final))
	for range step29BundleProofHeight {
		tree = tree.Join(padding)
		padding = padding.Join(padding)
	}
	proof, err := tree.ProveLast()
	require.NoError(t, err)
	return tree.RootHash, proof
}

// TestAdvanceNativeFinalBundleWithoutPadding checks that Advance uses the
// real terminal root and rightmost opening when the last sampled bundle is
// the last retained input entry. It jumps the mcycle counter after input
// delivery, substitutes zero roots for the skipped entries, and executes the
// last part with the real emulator. The canonical cases check that the
// emulator result agrees with the manager's fold. The step 29 case also
// checks an independently built tree. TestFinalBundleFullScale (make
// final-bundle-test) checks three of these endings against dense samples and
// takes them through the database, the Validator and the release contract.
func (s *MachineInstanceSuite) TestAdvanceNativeFinalBundleWithoutPadding() {
	const (
		firstRetainedMixedBundle = lastBundleSampleStep + 1
		haltExitZero             = 1
		unsupportedManualReason  = 3
		exceptionWord            = manualYieldWord | uint64(emulator.ManualYieldReasonException)<<emulator.HtifReasonShift
		unexpectedWord           = manualYieldWord | unsupportedManualReason<<emulator.HtifReasonShift
	)
	for _, test := range []struct {
		name        string
		cycles      uint64
		tohost      uint64
		flagsY      uint64
		status      model.InputCompletionStatus
		step        uint64
		proofHeight int
	}{
		// A loop reaches overflow with the accepted tohost word left by the
		// predecessor. Input delivery cleared Y.
		{"overflow at the final mcycle", 0, acceptedYieldWord, 0, model.InputCompletionStatus_Overflow, 38, 6},
		{"halt at first no-padding cycle", firstRetainedMixedBundle, haltExitZero, 0, model.InputCompletionStatus_MachineHalted, 38, 6},
		{"exception at imcyclemax", lastCycleBeforeLimit, exceptionWord, 1, model.InputCompletionStatus_Exception, 38, 6},
		{"unexpected manual yield after retained samples", firstRetainedMixedBundle + 3*lastBundleSampleStep,
			unexpectedWord, 1, model.InputCompletionStatus_UnexpectedYield, 38, 6},
		{"accepted yield at imcyclemax", lastCycleBeforeLimit, acceptedYieldWord, 1, model.InputCompletionStatus_Accepted, 38, 6},
		{"rejected yield in the middle of the last bundle", midBundleCycles, rejectedYieldWord, 1,
			model.InputCompletionStatus_Rejected, 38, 6},
		// The first sample at step 29 is at 512 mcycles. The next cycle
		// yields and the emulator fills the rest of the last bundle.
		{"step 29 accepted yield after first sample", step29SampleCycles + 1, acceptedYieldWord, 1,
			model.InputCompletionStatus_Accepted, step29, step29BundleProofHeight},
	} {
		s.Run(test.name, func() {
			_, _, instance := s.setupAdvance()
			check := s.Require()
			ctx := s.T().Context()
			path := storeFinalBundleGuest(s.T(), test.cycles, test.tohost)
			config := machine.DefaultConfig(path)
			config.BackendFactoryFn = func(address string, timeout time.Duration) (machine.Backend, string, uint32, error) {
				backend, bound, pid, err := machine.NewLibCartesiBackend(address, timeout)
				if err != nil {
					return backend, bound, pid, err
				}
				return &finalBundleJumpBackend{Backend: backend, address: bound}, bound, pid, nil
			}
			rt, err := machine.Load(ctx, instance.logger, config)
			check.NoError(err)
			s.T().Cleanup(func() { check.NoError(rt.Close()) })
			instance.runtime = rt
			s.T().Cleanup(func() { check.NoError(instance.Close()) })
			instance.application.ExecutionParameters = config.ExecutionParameters
			before, err := rt.Hash(ctx)
			check.NoError(err)

			input := instance.ProcessedInputs()
			layout, err := model.NewPRTLayout(test.step)
			check.NoError(err)
			payload := []byte("input")
			result, err := instance.Advance(ctx, payload, 2, input, &layout)
			check.NoError(err)
			check.Equal(test.status, result.Status)
			const (
				iflagsYOffset = 8
				tohostOffset  = 16
			)
			wantTohost := test.tohost
			if test.status == model.InputCompletionStatus_Rejected {
				// A rejected input keeps the predecessor's accepted state.
				wantTohost = acceptedYieldWord
			}
			check.Equal(test.flagsY, binary.LittleEndian.Uint64(result.IflagsYDataBlock[iflagsYOffset:]))
			check.Equal(wantTohost, binary.LittleEndian.Uint64(result.HtifTohostDataBlock[tohostOffset:]))
			check.Zero(result.PaddingRepetitions)
			check.Len(result.PeriodicStateHashes, int(model.InputHashCollectionCapacity))
			check.Len(result.FinalBundleSiblingHashes, test.proofHeight)
			last := common.Hash(result.PeriodicStateHashes[len(result.PeriodicStateHashes)-1])
			check.Equal(last, model.FinalBundleRoot(result.MachineHash, result.FinalBundleSiblingHashes))
			if test.step == step29 {
				root, proof := step29FinalBundleReference(s.T(), path, payload, before)
				check.Equal(root, last, "last bundle root")
				check.Equal(proof.Node, result.MachineHash, "terminal leaf")
				check.Equal(proof.Siblings, result.FinalBundleSiblingHashes, "rightmost siblings")
			}
			check.Equal(input+1, instance.ProcessedInputs())
			switch test.status {
			case model.InputCompletionStatus_Accepted:
				// The instance adopts the machine after the input.
				check.NotEqual(common.Hash(before), result.MachineHash)
				current, err := instance.Hash(ctx)
				check.NoError(err)
				check.Equal(result.MachineHash, common.Hash(current))
			case model.InputCompletionStatus_Rejected:
				// The result and the instance keep the machine before the input.
				// The emulator uses that state as the final leaf of the bundle.
				check.Equal(common.Hash(before), result.MachineHash)
				current, err := instance.Hash(ctx)
				check.NoError(err)
				check.Equal(before, current)
			case model.InputCompletionStatus_Exception, model.InputCompletionStatus_MachineHalted,
				model.InputCompletionStatus_Overflow, model.InputCompletionStatus_UnexpectedYield:
				// A terminal input closes the runtime of the instance.
				check.NotEqual(common.Hash(before), result.MachineHash)
				check.Nil(instance.runtime)
			case model.InputCompletionStatus_None, model.InputCompletionStatus_NotExecuted:
				s.FailNow("an executed input has neither NONE nor NOT_EXECUTED status")
			}
		})
	}
}
