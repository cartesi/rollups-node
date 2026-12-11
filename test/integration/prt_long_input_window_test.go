// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/factory"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

const (
	// The release build has the fixed CMP-3 limit of 150 s. The node of this
	// test is built with a limit that a short input crosses.
	longInputTestLimit = "250ms"
	// Each iteration of the guest loop takes two machine cycles. One input
	// takes about 2^30 cycles with hash collection: some seconds on a
	// development host.
	longInputIterations = 1 << 29
)

// The node warns while the input runs, completes the input, and stores the
// result of an independent run of the same input.
func TestPrtLongInputWindowWarning(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test runs the node from a test build")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	r := require.New(t)
	binaries, guest := t.TempDir(), filepath.Join(t.TempDir(), "finite-loop")
	buildLongInputFixtures(ctx, t, binaries, guest)

	var logs LogChecker
	logs.StartLogCapture()
	name := uniqueAppName("prt-long-input")
	warning := ExpectedLog{
		Pattern: regexp.MustCompile(`PRT inputs since the last snapshot take more than half of the dispute response budget.*` +
			`condition=prt_long_input_window application=` + regexp.QuoteMeta(name) + ` .*index=0 ` +
			`.*input_running=true .*limit=` + longInputTestLimit + ` sum_partial=false`),
		Level: LevelWarn, Required: true, ExactlyOnce: true,
		Reason: "the input runs longer than the limit of the test build",
	}
	logs.SetExpectedLogs(t, prtBlockOutOfRangeAllowlist, warning)
	t.Cleanup(func() { logs.CheckLogs(t) })

	// Cleanups run in reverse order: the PATH comes back before the release
	// node starts again.
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		startSharedNode(t)
	})
	t.Setenv("PATH", binaries+string(os.PathListSeparator)+os.Getenv("PATH"))
	stopSharedNode(t)
	startSharedNode(t)

	_, err := deployApplication(ctx, name, guest, "--salt", uniqueSalt(), prtFlag)
	r.NoError(err)
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, disableApplication(cleanupCtx, name))
	})
	index, _, err := sendInput(ctx, name, "0x01")
	r.NoError(err)
	r.Zero(index)
	processCtx, stop := context.WithTimeout(ctx, inputProcessingTimeout)
	defer stop()
	processed, err := waitForInputProcessed(processCtx, t, name, index)
	r.NoError(err)
	r.Equal(model.InputCompletionStatus_Accepted, processed.Status, "the warning does not stop the advance")

	warned, finished := longInputLogOrder(t, name)
	r.GreaterOrEqual(warned, 0, "the node must warn")
	r.Greater(finished, warned, "the warning comes before the result")

	dsn, err := config.GetDatabaseConnection()
	r.NoError(err)
	repo, err := factory.NewRepositoryFromConnectionString(ctx, dsn.Raw())
	r.NoError(err)
	defer repo.Close()
	app, err := repo.GetApplication(ctx, name)
	r.NoError(err)
	stored, err := repo.GetInput(ctx, name, index)
	r.NoError(err)
	r.NotNil(stored.MachineHash)
	r.Equal(independentAdvance(ctx, t, guest, app.TemplateHash, stored.RawData), *stored.MachineHash,
		"the node stores the result of the same input without the warning")
}

// buildLongInputFixtures builds the two binaries that can run the Advancer
// with the short limit, and the finite guest.
func buildLongInputFixtures(ctx context.Context, t *testing.T, binaries, guest string) {
	t.Helper()
	for _, binary := range []string{"cartesi-rollups-node", "cartesi-rollups-advancer"} {
		buildTestBinary(ctx, t, filepath.Join(binaries, binary), "./cmd/"+binary,
			"-X", "github.com/cartesi/rollups-node/internal/advancer.prtInputWindowLimitOverride="+longInputTestLimit)
	}
	buildFiniteLoopGuest(ctx, t, guest, longInputIterations)
}

// longInputLogOrder returns the node log lines of the warning and of the end
// of input 0 of the application, or -1.
func longInputLogOrder(t *testing.T, name string) (warned, finished int) {
	t.Helper()
	file, err := os.Open(os.Getenv("CARTESI_TEST_NODE_LOG_FILE")) //nolint:gosec // The node log of this test run.
	require.NoError(t, err)
	defer file.Close()
	application := regexp.MustCompile(`\bapplication=` + regexp.QuoteMeta(name) + `\s`)
	warned, finished = -1, -1
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for line := 0; scanner.Scan(); line++ {
		text := stripANSI(scanner.Text())
		if !application.MatchString(text) {
			continue
		}
		if warned < 0 && strings.Contains(text, "condition=prt_long_input_window") {
			warned = line
		}
		if finished < 0 && strings.Contains(text, "Processing input finished") && strings.Contains(text, " index=0 ") {
			finished = line
		}
	}
	require.NoError(t, scanner.Err())
	return warned, finished
}

// independentAdvance runs the input on a new machine of the template, outside
// the node.
func independentAdvance(ctx context.Context, t *testing.T, template string, start common.Hash, input []byte) common.Hash {
	t.Helper()
	runtime, err := machine.Load(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), machine.DefaultConfig(template))
	require.NoError(t, err)
	defer func() { require.NoError(t, runtime.Close()) }()
	result, err := runtime.Advance(ctx, input, machine.Hash(start), false)
	require.NoError(t, err)
	require.Equal(t, machine.CompletionStatusAccepted, result.Status)
	proof, err := runtime.StateProof(ctx)
	require.NoError(t, err)
	return common.Hash(proof.MachineHash)
}
