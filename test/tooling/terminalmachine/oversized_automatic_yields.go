// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	fixtureRootAddress   = ramStart + 0x100
	fixtureTxCapacity    = 2_097_152
	fixtureOutputLength  = fixtureTxCapacity + 7
	fixtureReportLength  = fixtureTxCapacity + 11
	fixtureBeforeOutput  = "before!!"
	fixtureBoundedOutput = "oversize"
	fixtureBoundedReport = "report!!"
	fixtureAfterOutput   = "after!!!"
)

var fixtureTxTail = [3]byte{0x9d, 0xe7, 0x51}

// The guest writes an output, an oversized output, an oversized report and
// a final short output. It then issues the manual accepted yield.
var oversizedAutomaticYieldProgram = []uint32{
	0x400082b7, // lui t0,0x40008: HTIF base address
	0x017a3023, // sd x23,0(x20): write the first output
	0x0162b023, // sd x22,0(t0): issue a short output yield
	0x019a3023, // sd x25,0(x20): write the oversized output prefix
	0x000a3423, // sd zero,8(x20): clear the remainder of the initial root
	0x000a3823, // sd zero,16(x20)
	0x000a3c23, // sd zero,24(x20)
	0x0182b023, // sd x24,0(t0): issue the oversized output yield
	0x01ba3023, // sd x27,0(x20): write the oversized report prefix
	0x01a2b023, // sd x26,0(t0): issue the oversized report yield
	0x01ca3023, // sd x28,0(x20): write the last output
	0x0162b023, // sd x22,0(t0): issue a short output yield
}

var oversizedFixtureAcceptProgram = []uint32{
	0x000ab283, // ld t0,0(x21)
	0x005a3023, // sd t0,0(x20)
	0x008ab283, // ld t0,8(x21)
	0x005a3423, // sd t0,8(x20)
	0x010ab283, // ld t0,16(x21)
	0x005a3823, // sd t0,16(x20)
	0x018ab283, // ld t0,24(x21)
	0x005a3c23, // sd t0,24(x20)
	0x400082b7, // lui t0,0x40008: HTIF base address
	0x0002b423, // sd zero,8(t0): clear fromhost
	0x0132b023, // sd x19,0(t0): issue the accepted yield
	0xfd5ff06f, // jal zero,-44: repeat the correct declaration
}

func runOversizedAutomaticYields(args []string) error {
	flags := flag.NewFlagSet("oversized-automatic-yields", flag.ContinueOnError)
	output := flags.String("output", "", "snapshot output directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *output == "" {
		return errors.New("oversized-automatic-yields requires --output")
	}
	if err := requireAbsent(*output); err != nil {
		return err
	}
	config := fmt.Sprintf(`{
		"processor":{"registers":{"pc":%d,"htif":{"iyield":3}}},
		"ram":{"length":%d},
		"cmio":{"rx_buffer":{},"tx_buffer":{}}
	}`, ramStart, unexpectedYieldRAMSize)
	machine, err := emulator.CreateMachine(config, "", "")
	if err != nil {
		return fmt.Errorf("create machine: %w", err)
	}
	defer machine.Delete()
	defer func() { _ = machine.Destroy() }()

	program := make([]byte, 0, 4*(len(oversizedAutomaticYieldProgram)+len(oversizedFixtureAcceptProgram)))
	for _, instructions := range [][]uint32{oversizedAutomaticYieldProgram, oversizedFixtureAcceptProgram} {
		for _, word := range instructions {
			program = binary.LittleEndian.AppendUint32(program, word)
		}
	}
	if err := machine.WriteMemory(ramStart, program); err != nil {
		return fmt.Errorf("write guest program: %w", err)
	}
	emptyRoot := merkle.CreatePostContext()[merkle.TREE_DEPTH]
	if err := machine.WriteMemory(txBufferStart, emptyRoot[:]); err != nil {
		return fmt.Errorf("write initial outputs root: %w", err)
	}
	if err := machine.WriteMemory(txBufferStart+fixtureTxCapacity-uint64(len(fixtureTxTail)), fixtureTxTail[:]); err != nil {
		return fmt.Errorf("write TX buffer tail: %w", err)
	}
	declaredRoot := oversizedFixtureRoot()
	if err := machine.WriteMemory(fixtureRootAddress, declaredRoot[:]); err != nil {
		return fmt.Errorf("write declared outputs root: %w", err)
	}

	accepted := fixtureYieldHeader(uint64(emulator.YieldManual), uint64(emulator.ManualYieldReasonAccepted), outputsRootSize)
	automatic := uint64(emulator.YieldAutomatic)
	outputReason, reportReason := uint64(emulator.AutomaticYieldReasonOutput), uint64(emulator.AutomaticYieldReasonReport)
	for _, register := range []struct {
		id    emulator.RegID
		value uint64
	}{
		{emulator.REG_X19, accepted},
		{emulator.REG_X20, txBufferStart},
		{emulator.REG_X21, fixtureRootAddress},
		{emulator.REG_X22, fixtureYieldHeader(automatic, outputReason, uint64(len(fixtureBeforeOutput)))},
		{emulator.REG_X23, binary.LittleEndian.Uint64([]byte(fixtureBeforeOutput))},
		{emulator.REG_X24, fixtureYieldHeader(automatic, outputReason, fixtureOutputLength)},
		{emulator.REG_X25, binary.LittleEndian.Uint64([]byte(fixtureBoundedOutput))},
		{emulator.REG_X26, fixtureYieldHeader(automatic, reportReason, fixtureReportLength)},
		{emulator.REG_X27, binary.LittleEndian.Uint64([]byte(fixtureBoundedReport))},
		{emulator.REG_X28, binary.LittleEndian.Uint64([]byte(fixtureAfterOutput))},
		{emulator.REG_IFLAGS_Y, 1},
		{emulator.REG_HTIF_TOHOST, accepted},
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

func fixtureYieldHeader(command, reason, data uint64) uint64 {
	return htifYieldDevice<<56 | command<<48 | reason<<32 | data
}

func oversizedFixtureRoot() common.Hash {
	output := make([]byte, fixtureTxCapacity)
	copy(output, fixtureBoundedOutput)
	copy(output[len(output)-len(fixtureTxTail):], fixtureTxTail[:])
	return merkletest.NewOutputHistory([]common.Hash{
		crypto.Keccak256Hash([]byte(fixtureBeforeOutput)),
		crypto.Keccak256Hash(output),
		crypto.Keccak256Hash([]byte(fixtureAfterOutput)),
	}).Root()
}
