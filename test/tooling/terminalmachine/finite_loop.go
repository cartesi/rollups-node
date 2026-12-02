// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/pkg/emulator"
)

const (
	finiteLoopIterationsOffset = uint64(0x40)
	finiteLoopRequestOffset    = uint64(0x48)
)

// finiteLoopProgram loads the count at finiteLoopIterationsOffset into a
// register for each input and counts it down to zero, so each input runs the
// same count. It then accepts the input with the empty outputs root and waits
// for the next input. Each iteration takes two instructions.
var finiteLoopProgram = []uint32{
	0x00000397, // auipc t2,0: the program start
	0x0403b283, // ld t0,64(t2): the iteration count
	0xfff28293, // addi t0,t0,-1
	0xfe029ee3, // bnez t0,-4
	0x0483b303, // ld t1,72(t2): the accepted-yield request
	0x40008e37, // lui t3,0x40008: the HTIF base address
	0x000e3423, // sd zero,8(t3): clear fromhost
	0x006e3023, // sd t1,0(t3): write the request to tohost
	0xfe1ff06f, // j -32: wait at the program start for the next input
}

func runFiniteLoop(args []string) error {
	flags := flag.NewFlagSet("finite-loop", flag.ContinueOnError)
	output := flags.String("output", "", "snapshot output directory")
	iterations := flags.Uint64("iterations", 0, "loop iterations for each input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *output == "" || *iterations == 0 {
		return errors.New("finite-loop requires --output and a positive --iterations")
	}
	if err := requireAbsent(*output); err != nil {
		return err
	}
	machine, err := createFiniteLoopMachine(*iterations)
	if err != nil {
		return err
	}
	defer machine.Delete()
	defer func() { _ = machine.Destroy() }()
	return store(machine, *output)
}

// createFiniteLoopMachine returns a template at a valid RX_ACCEPTED boundary.
func createFiniteLoopMachine(iterations uint64) (*emulator.Machine, error) {
	machine, err := createMinimalCMIOMachine()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*emulator.Machine, error) {
		_ = machine.Destroy()
		machine.Delete()
		return nil, err
	}

	image := make([]byte, finiteLoopRequestOffset+8)
	for i, instruction := range finiteLoopProgram {
		binary.LittleEndian.PutUint32(image[4*i:], instruction)
	}
	accepted := htifYieldDevice<<56 |
		uint64(emulator.YieldManual)<<48 |
		uint64(emulator.ManualYieldReasonAccepted)<<32 |
		outputsRootSize
	binary.LittleEndian.PutUint64(image[finiteLoopIterationsOffset:], iterations)
	binary.LittleEndian.PutUint64(image[finiteLoopRequestOffset:], accepted)
	if err := machine.WriteMemory(ramStart, image); err != nil {
		return fail(fmt.Errorf("write finite loop program: %w", err))
	}
	root := merkle.CreatePostContext()[merkle.TREE_DEPTH]
	if err := machine.WriteMemory(txBufferStart, root[:]); err != nil {
		return fail(fmt.Errorf("write initial outputs root: %w", err))
	}
	for _, register := range []struct {
		id    emulator.RegID
		value uint64
	}{
		{emulator.REG_IFLAGS_Y, 1},
		{emulator.REG_HTIF_TOHOST_DEV, htifYieldDevice},
		{emulator.REG_HTIF_TOHOST_CMD, uint64(emulator.YieldManual)},
		{emulator.REG_HTIF_TOHOST_REASON, uint64(emulator.ManualYieldReasonAccepted)},
		{emulator.REG_HTIF_TOHOST_DATA, outputsRootSize},
	} {
		if err := machine.WriteReg(register.id, register.value); err != nil {
			return fail(fmt.Errorf("initialize register %d: %w", register.id, err))
		}
	}
	if err := requireAcceptedYield(machine); err != nil {
		return fail(fmt.Errorf("generated template: %w", err))
	}
	return machine, nil
}
