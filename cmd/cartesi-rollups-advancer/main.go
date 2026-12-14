// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"log/slog"
	"os"

	"github.com/cartesi/rollups-node/cmd/cartesi-rollups-advancer/root"
	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/cartesi/rollups-node/pkg/service"
)

var validateEmulatorVersion = machine.ValidateEmulatorVersion

func main() {
	if err := validateEmulatorVersion(); err != nil {
		logger := service.NewLogger(config.ServiceAdvancer, slog.LevelError, false)
		logger.Error("Incompatible emulator library", "error", err,
			"affected_applications", "all applications served by this process",
			"clock_available", false, "clock_reason", "application discovery has not run",
			"action", "run a binary linked to a compatible emulator library")
		os.Exit(1)
	}
	err := root.Cmd.Execute()
	if err != nil {
		os.Exit(1)
	}
}
