// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package machine

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/stretchr/testify/require"
)

const (
	gateBundleHeight = int32(model.Log2MaxUarchCyclesPerMCycle)
	gateCallTimeout  = 10 * time.Second
)

type gateReplay struct {
	periods   disputePeriods
	tail      emulator.RevertUarchTail
	opened    []DisputePeriodRun
	witness   []byte
	final     Hash
	lastCycle uint64
}

type gateEnding struct {
	runs         []DisputePeriodRun
	collectedEnd Hash
	nativeEnd    Hash
}

// TestDisputeProxyMatchesRealEmulator checks the proxy against the real SDK
// with the replay and witness calls that the node uses.
func TestDisputeProxyMatchesRealEmulator(t *testing.T) {
	// Only the private launcher marks its child.
	t.Setenv("CARTESI_PRIVATE_REPLAY", "")
	server := os.Getenv("CARTESI_JSONRPC_MACHINE")
	if server == "" {
		server = "cartesi-jsonrpc-machine"
	}
	resolved, err := exec.LookPath(server)
	require.NoError(t, err)
	server, err = filepath.Abs(resolved)
	require.NoError(t, err)
	proxy := filepath.Join(t.TempDir(), "prt-child-proxy")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", proxy, "./test/tooling/prtchildproxy")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	marchID, err := emulator.DefaultMarchID()
	require.NoError(t, err)
	require.Equal(t, emulator.MarchID, marchID)
	t.Logf("SDK runtime=%#x marchid=%d", emulator.GetVersion(), marchID)
	const reportCycle = 20
	path := storeAutomaticYieldProgram(t, reportCycle, uint16(emulator.AutomaticYieldReasonReport), 7, 3)
	input := []byte("PRT collection proxy")
	transition := gateOpeningTransition(t, path, input)
	baseline := runGateReplay(t, path, transition, true)
	require.Greater(t, len(baseline.periods.Hashes), 5)
	require.NotEmpty(t, baseline.opened)
	require.NotEmpty(t, baseline.witness)
	wantEnd := runGateEnding(t, path, transition, baseline.lastCycle)
	require.Equal(t, baseline.final, wantEnd.collectedEnd)
	require.Equal(t, baseline.final, wantEnd.nativeEnd)

	for _, test := range []struct {
		name     string
		interior bool
		private  bool
		trace    gateTrace
	}{
		{name: "neutral", private: true, trace: gateTrace{bundled: 1, opened: 2, upstreams: 2}},
		{name: "interior", private: true, interior: true, trace: gateTrace{bundled: 1, opened: 2, interior: 1, upstreams: 2}},
		{name: "sdk_passthrough", interior: true, trace: gateTrace{sdkExecutions: 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			trace := setGateProxy(t, proxy, server, test.interior, false)
			got := runGateReplay(t, path, transition, test.private)
			want := baseline
			if test.interior && test.private {
				// Each native period occupies two hashes. The second period's
				// full root is the only value this case expects to change.
				const fullRoot = 3
				want.periods.Hashes = append([]string(nil), want.periods.Hashes...)
				root, err := base64.StdEncoding.DecodeString(want.periods.Hashes[fullRoot])
				require.NoError(t, err)
				require.Len(t, root, emulator.HashSize)
				root[0] ^= 1
				want.periods.Hashes[fullRoot] = base64.StdEncoding.EncodeToString(root)
			}
			require.Equal(t, want, got)
			checkGateTrace(t, trace, test.trace)
			t.Logf("offsets=%d hashes=%d native cycle=%d final=%x witness bytes=%d",
				len(got.periods.Offsets), len(got.periods.Hashes), got.lastCycle, got.final, len(got.witness))
		})
	}

	for _, alter := range []bool{false, true} {
		name := "neutral_ending"
		if alter {
			name = "altered_ending"
		}
		t.Run(name, func(t *testing.T) {
			trace := setGateProxy(t, proxy, server, false, alter)
			got := runGateEnding(t, path, transition, baseline.lastCycle)
			want, counts := wantEnd, gateTrace{bundled: 1, opened: 1, upstreams: 1}
			if alter {
				want.collectedEnd[0] ^= 1
				counts.final = 1
			}
			require.Equal(t, want, got)
			checkGateTrace(t, trace, counts)
			t.Logf("native end=%x collected end=%x period runs=%d", got.nativeEnd, got.collectedEnd, len(got.runs))
		})
	}
}

func gateOpeningTransition(t *testing.T, path string, input []byte) DisputeTransition {
	t.Helper()
	oracle, _, _, err := emulator.SpawnServer("127.0.0.1:0", gateCallTimeout)
	require.NoError(t, err)
	defer oracle.Delete()
	defer func() { require.NoError(t, oracle.ShutdownServer()) }()
	require.NoError(t, oracle.Load(path, ""))
	before, err := oracle.GetRootHash()
	require.NoError(t, err)
	require.NoError(t, oracle.SendCmioResponse(uint16(AdvanceStateRequest), input, &before))
	require.NoError(t, oracle.RunUarch(1))
	after, err := oracle.GetRootHash()
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	return DisputeTransition{Before: before, After: after, Opening: true, Input: input}
}

func loadGateMachine(t *testing.T, path string, private bool) Machine {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	load := Load
	if private {
		load = new(PrivateReplay).Load
	}
	runtime, err := load(t.Context(), logger, DefaultConfig(path))
	require.NoError(t, err)
	return runtime
}

func positionGateMachine(t *testing.T, runtime Machine, transition DisputeTransition, start uint64) emulator.RevertUarchTail {
	t.Helper()
	tail, err := ReadDisputeRevertTail(t.Context(), runtime, transition.Before)
	require.NoError(t, err)
	rejected, err := PositionDisputeMachine(t.Context(), runtime, transition.Before, transition.Input, start, 0)
	require.NoError(t, err)
	require.False(t, rejected)
	return tail
}

func runGateReplay(t *testing.T, path string, transition DisputeTransition, private bool) gateReplay {
	t.Helper()
	runtime := loadGateMachine(t, path, private)
	defer func() { require.NoError(t, runtime.Close()) }()
	tail := positionGateMachine(t, runtime, transition, 0)
	loaded, source, err := disputePeriodSource(runtime)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), gateCallTimeout)
	defer cancel()
	const firstNativePeriods = 10 // Before the report that the native run observes.
	periods, err := readDisputePeriods(ctx, loaded, source, firstNativePeriods, gateBundleHeight, tail)
	require.NoError(t, err)
	opened, err := OpenDisputePeriod(t.Context(), runtime, 1<<gateBundleHeight, tail)
	require.NoError(t, err)

	reason, err := loaded.backend.Run(math.MaxUint64, gateCallTimeout)
	require.NoError(t, err)
	require.Equal(t, YieldedAutomatically, reason)
	reason, err = loaded.backend.Run(math.MaxUint64, gateCallTimeout)
	require.NoError(t, err)
	require.Equal(t, YieldedManually, reason)
	lastCycle, err := loaded.backend.ReadMCycle(gateCallTimeout)
	require.NoError(t, err)
	final, err := runtime.Hash(t.Context())
	require.NoError(t, err)

	witnessMachine := loadGateMachine(t, path, private)
	defer func() { require.NoError(t, witnessMachine.Close()) }()
	witness, err := BuildDisputeWitness(t.Context(), witnessMachine, transition)
	require.NoError(t, err)
	return gateReplay{periods: periods, tail: tail, opened: opened, witness: witness, final: final, lastCycle: lastCycle}
}

func runGateEnding(t *testing.T, path string, transition DisputeTransition, lastCycle uint64) gateEnding {
	t.Helper()
	runtime := loadGateMachine(t, path, true)
	defer func() { require.NoError(t, runtime.Close()) }()
	const activePeriods, span = 3, 4
	require.GreaterOrEqual(t, lastCycle, uint64(activePeriods))
	tail := positionGateMachine(t, runtime, transition, lastCycle-activePeriods)
	runs, end, err := CollectDisputePeriodRoots(t.Context(), runtime, span, gateBundleHeight, transition.Before, tail)
	require.NoError(t, err)
	require.Len(t, runs, span)
	actual, err := runtime.Hash(t.Context())
	require.NoError(t, err)
	return gateEnding{runs: runs, collectedEnd: end, nativeEnd: actual}
}

func setGateProxy(t *testing.T, proxy, server string, interior, final bool) string {
	t.Helper()
	trace := filepath.Join(t.TempDir(), "emulator.jsonl")
	raw, err := json.Marshal(map[string]any{
		"server": server, "trace": trace, "alter_interior": interior, "alter_end": final,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(proxy+".json", raw, 0600))
	t.Setenv("CARTESI_JSONRPC_MACHINE", proxy)
	return trace
}

type gateTrace struct {
	bundled, opened, interior, final, upstreams, sdkExecutions int
}

func checkGateTrace(t *testing.T, path string, want gateTrace) {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	scan := bufio.NewScanner(file)
	var got gateTrace
	pids := map[int]bool{}
	exited := map[int]bool{}
	for scan.Scan() {
		var e struct {
			Kind    string `json:"kind"`
			PID     int    `json:"pid"`
			Server  int    `json:"server"`
			Arg     string `json:"arg"`
			Method  string `json:"method"`
			Height  *int32 `json:"height"`
			Altered bool   `json:"altered"`
		}
		require.NoError(t, json.Unmarshal(scan.Bytes(), &e))
		switch e.Kind {
		case "proxy_started":
			require.Equal(t, "--server-fd=3", e.Arg)
			pids[e.PID], pids[e.Server] = true, true
		case "upstream_started":
			pids[e.PID], pids[e.Server] = true, true
			got.upstreams++
		case "upstream_exited":
			exited[e.Server] = true
		case "exec_direct":
			// Emulator 0.23 passes FD 3 for SDK launches too.
			require.Equal(t, "[--server-fd=3]", e.Arg)
			pids[e.PID] = true
			got.sdkExecutions++
		case "finished":
			if e.Height != nil {
				switch *e.Height {
				case gateBundleHeight:
					got.bundled++
					if e.Altered {
						got.interior++
					}
				case 0:
					got.opened++
					require.False(t, e.Altered)
				}
			} else if e.Altered {
				require.Equal(t, "machine.get_root_hash", e.Method)
				got.final++
			}
		}
	}
	require.NoError(t, scan.Err())
	require.Equal(t, want, got)
	require.Len(t, exited, want.upstreams)
	for pid := range pids {
		require.Positive(t, pid)
		require.Eventually(t, func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH },
			gateCallTimeout, 50*time.Millisecond, "owned emulator process %d must exit", pid)
	}
	t.Logf("bundled=%d height0=%d interior changes=%d final changes=%d upstreams reaped=%d sdk exec=%d",
		got.bundled, got.opened, got.interior, got.final, len(exited), got.sdkExecutions)
}
