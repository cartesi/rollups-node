// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/machine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestPrtDynamicTableReplaysAcceptedInputWithAdvanceIncrement(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("startup replay needs a test-managed node")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	const (
		step              = 29
		advanceIncrement  = 1 << 24
		maximumReplaySpan = 1 << 17
	)
	// The guest executes two mcycles per iteration, plus the accept yield.
	template := filepath.Join(t.TempDir(), "finite-loop")
	buildFiniteLoopGuest(ctx, t, template, advanceIncrement/2)
	factory := deployTestPRTFactory(ctx, t, client, []testTournamentLevel{{Log2Step: step, Height: 92 - step}, {Height: step}})
	params := machine.DefaultConfig(template).ExecutionParameters
	params.SnapshotGapInputs = model.PrtDefaultSnapshotGapInputs
	params.AdvanceIncCycles = advanceIncrement
	params.AdvanceIncDeadline = 5 * time.Second
	params.MaxConcurrentInspects = 1
	data, err := json.Marshal(&params)
	require.NoError(t, err)
	paramsPath := filepath.Join(t.TempDir(), "execution.json")
	require.NoError(t, os.WriteFile(paramsPath, data, 0600))
	name := uniqueAppName("prt-startup-replay")
	_, err = deployApplication(ctx, name, template, prtFlag, terminalFixtureSaltFlag, uniqueSalt(),
		testPRTFactoryFlag, factory.Hex(), "--execution-parameters-file", paramsPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		require.NoError(t, disableApplication(cleanup, name))
	})
	accept := func(index uint64) *model.Input {
		t.Helper()
		got, _, err := sendInput(ctx, name, "finite-loop input")
		require.NoError(t, err)
		require.Equal(t, index, got)
		input, err := waitForInputProcessed(ctx, t, name, index)
		require.NoError(t, err)
		require.Equal(t, model.InputCompletionStatus_Accepted, input.Status)
		require.NotNil(t, input.MachineHash)
		return input
	}
	first := accept(0)
	repo := publisherRepository(ctx, t)
	stored, err := repo.GetInput(ctx, name, 0)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Nil(t, stored.SnapshotURI, "startup must replay the accepted input")
	// The SDK forks the running machine onto its own connection. Use the
	// run requests in the Advancer log, bounded by this application's
	// template load and the start of its next input.
	logPath := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	stopSharedNode(t)
	info, err := os.Stat(logPath) //nolint:gosec // The node log of this test run.
	require.NoError(t, err)
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
		startSharedNode(t)
	})
	startSharedNodeWithEnv(t, "CARTESI_LOG_LEVEL=debug")
	accept(1)
	log, err := os.ReadFile(logPath) //nolint:gosec // The node log of this test run.
	require.NoError(t, err)
	require.Greater(t, int64(len(log)), info.Size())
	startup := replayLogBeforeNextInput(t, stripANSI(string(log[info.Size():])), name)
	requireCappedReplay(t, startup, maximumReplaySpan, advanceIncrement/maximumReplaySpan, "node startup")

	cmd := exec.CommandContext(ctx, "cartesi-rollups-machine-tool", "replay", "--log-level", "debug",
		"--application", name, "--template", template, "--to-input-index", "0", "--store", filepath.Join(t.TempDir(), "tool-replay"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "%s", stderr.String())
	var replayed struct {
		Processed uint64      `json:"processed_inputs"`
		Root      common.Hash `json:"machine_root"`
	}
	require.NoError(t, json.Unmarshal(out, &replayed))
	require.EqualValues(t, 1, replayed.Processed)
	require.Equal(t, *first.MachineHash, replayed.Root)
	requireCappedReplay(t, stderr.String(), maximumReplaySpan, advanceIncrement/maximumReplaySpan, "machine tool")
}

func replayLogBeforeNextInput(t *testing.T, log, app string) string {
	t.Helper()
	var replay strings.Builder
	var loaded bool
	for line := range strings.SplitSeq(log, "\n") {
		if strings.Contains(line, "Loading machine runtime from template") && strings.Contains(line, " application="+app+" ") {
			loaded = true
		}
		if loaded && strings.Contains(line, "Processing input ") && strings.Contains(line, " application="+app+" ") {
			require.Contains(t, line, " index=1", "the input after the cold replay")
			return replay.String()
		}
		if loaded {
			replay.WriteString(line)
			replay.WriteByte('\n')
		}
	}
	t.Fatalf("no template load followed by processing input 1 for %s after restart", app)
	return ""
}

var replayIncrementLine = regexp.MustCompile(`machine step before run[^\n]+ increment=(\d+)`)

func requireCappedReplay(t *testing.T, log string, limit uint64, minimumCalls int, phase string) {
	t.Helper()
	var full int
	for _, match := range replayIncrementLine.FindAllStringSubmatch(log, -1) {
		increment, err := strconv.ParseUint(match[1], 10, 64)
		require.NoError(t, err)
		require.LessOrEqual(t, increment, limit, "%s run span", phase)
		if increment == limit {
			full++
		}
	}
	require.GreaterOrEqual(t, full, minimumCalls, "%s must replay the long input", phase)
	t.Logf("%s: %d run calls of %d mcycles", phase, full, limit)
}
