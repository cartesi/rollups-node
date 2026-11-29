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

func runAdvanceLoop(args []string) error {
	flags := flag.NewFlagSet("advance-loop", flag.ContinueOnError)
	output := flags.String("output", "", "snapshot output directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *output == "" {
		return errors.New("advance-loop requires --output")
	}
	if err := requireAbsent(*output); err != nil {
		return err
	}

	machine, err := createMinimalCMIOMachine()
	if err != nil {
		return err
	}
	defer machine.Delete()
	defer func() { _ = machine.Destroy() }()

	// The template is at a valid RX_ACCEPTED boundary. Once it receives
	// an input, the first instruction branches to itself indefinitely.
	const jumpToSelf uint32 = 0x0000006f // jal zero, 0
	program := binary.LittleEndian.AppendUint32(nil, jumpToSelf)
	if err := machine.WriteMemory(ramStart, program); err != nil {
		return fmt.Errorf("write looping guest program: %w", err)
	}
	root := merkle.CreatePostContext()[merkle.TREE_DEPTH]
	if err := machine.WriteMemory(txBufferStart, root[:]); err != nil {
		return fmt.Errorf("write initial outputs root: %w", err)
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
			return fmt.Errorf("initialize register %d: %w", register.id, err)
		}
	}
	if err := requireAcceptedYield(machine); err != nil {
		return fmt.Errorf("generated snapshot: %w", err)
	}
	return store(machine, *output)
}
