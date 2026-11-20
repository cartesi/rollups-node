// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"errors"
	"flag"
	"fmt"

	"github.com/cartesi/rollups-node/pkg/emulator"
)

func runRejectedTemplate(args []string) error {
	flags := flag.NewFlagSet("rejected-template", flag.ContinueOnError)
	output := flags.String("output", "", "snapshot output directory")
	marker := flags.Uint64("marker", 0, "register value that distinguishes the template root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *output == "" {
		return errors.New("rejected-template requires --output")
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

	request := emulator.HtifDeviceYield<<emulator.HtifDeviceShift |
		uint64(emulator.YieldManual)<<emulator.HtifCommandShift |
		uint64(emulator.ManualYieldReasonRejected)<<emulator.HtifReasonShift
	for _, register := range []struct {
		id    emulator.RegID
		value uint64
	}{
		{emulator.REG_X1, *marker},
		{emulator.REG_IFLAGS_Y, 1},
		{emulator.REG_HTIF_TOHOST, request},
	} {
		if err := machine.WriteReg(register.id, register.value); err != nil {
			return fmt.Errorf("initialize register %d: %w", register.id, err)
		}
	}
	command, reason, _, err := machine.ReceiveCmioRequest()
	if err != nil {
		return fmt.Errorf("read initial CMIO request: %w", err)
	}
	if command != uint8(emulator.YieldManual) || reason != uint16(emulator.ManualYieldReasonRejected) {
		return fmt.Errorf("expected manual rejected yield, got command %d reason %d", command, reason)
	}
	return store(machine, *output)
}
