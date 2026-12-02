// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// buildFiniteLoopGuest writes a template whose guest counts down the
// iterations for each input and then accepts the input.
func buildFiniteLoopGuest(ctx context.Context, t *testing.T, guest string, iterations int) {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "terminalmachine")
	buildTestBinary(ctx, t, tool, "./test/tooling/terminalmachine")
	out, err := exec.CommandContext(ctx, tool, "finite-loop",
		"--iterations", strconv.Itoa(iterations), "--output", guest).CombinedOutput()
	require.NoError(t, err, "finite-loop: %s", out)
}

// buildTestBinary builds a package of this module.
func buildTestBinary(ctx context.Context, t *testing.T, output, pkg string, ldflags ...string) {
	t.Helper()
	// A build that links the emulator library outside the default paths needs
	// its directory as the run path, as the Makefile gives with PREFIX.
	for _, field := range strings.Fields(os.Getenv("CGO_LDFLAGS")) {
		if dir, ok := strings.CutPrefix(field, "-L"); ok {
			ldflags = append(ldflags, "-r", dir)
		}
	}
	// The run paths come from the build environment of the developer.
	cmd := exec.CommandContext(ctx, "go", "build", "-ldflags", strings.Join(ldflags, " "), "-o", output, pkg) //nolint:gosec
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build %s: %s", pkg, out)
}
