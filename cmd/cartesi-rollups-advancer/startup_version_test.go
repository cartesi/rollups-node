// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/cmd/cartesi-rollups-advancer/root"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestStartupVersionGate(t *testing.T) {
	const (
		modeKey  = "ROLLUPS_TEST_STARTUP_VERSION"
		reached  = "startup command dispatched"
		mismatch = "emulator version mismatch: header 0.22.0, runtime 0.23.0"
	)
	if mode := os.Getenv(modeKey); mode != "" {
		validateEmulatorVersion = func() error {
			if mode == "incompatible" {
				return errors.New(mismatch)
			}
			return nil
		}
		root.Cmd = &cobra.Command{Use: "startup-probe", Run: func(*cobra.Command, []string) { fmt.Println(reached) }}
		root.Cmd.SetArgs([]string{})
		main()
		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)
	for _, mode := range []string{"compatible", "incompatible"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, executable, "-test.run=^TestStartupVersionGate$")
			child.Env = append(os.Environ(), modeKey+"="+mode)
			output, err := child.CombinedOutput()
			require.NoError(t, ctx.Err())
			if mode == "compatible" {
				require.NoError(t, err, "%s", output)
				require.Contains(t, string(output), reached)
				return
			}
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", output)
			require.Equal(t, 1, exitErr.ExitCode())
			require.NotContains(t, string(output), reached)
			for _, text := range []string{
				"ERR Incompatible emulator library", "service=advancer", mismatch,
				`affected_applications="all applications served by this process"`,
				`clock_available=false`, `clock_reason="application discovery has not run"`,
				`action="run a binary linked to a compatible emulator library"`,
			} {
				require.Contains(t, string(output), text)
			}
		})
	}
}
