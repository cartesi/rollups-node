// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/test/tooling/nodeports"
)

const nodeBinary = "cartesi-rollups-node"

// nodeHandle is a running test-managed node: either the standalone all-in-one
// process or the multiprocess set of service subprocesses. Both can be stopped
// and restarted, so the node-lifecycle tests run under either topology.
type nodeHandle interface {
	stop(t testing.TB)
	waitForHealth(ctx context.Context, t testing.TB) error
}

type nodeExitChecker interface {
	exitedProcessError() error
}

// sharedNode is the test-managed node, started by TestMain unless an external
// node is already running on its configured telemetry address. All suites share it; lifecycle tests stop
// and restart it via stopSharedNode/startSharedNode. nil when externally
// managed. Its concrete type follows nodeTopology.
var sharedNode nodeHandle

// nodeTopology is the deployment TestMain manages ("standalone" or
// "multiprocess"); it selects what startSharedNode(WithEnv) restarts.
var nodeTopology string

// isNodeSelfManaged returns true if TestMain started the node (so it can be
// restarted). False when an external node is already running.
func isNodeSelfManaged() bool {
	return sharedNode != nil
}

// stopSharedNode stops the test-managed node. Panics if the node is
// externally managed.
func stopSharedNode(t testing.TB) {
	t.Helper()
	if sharedNode == nil {
		t.Fatal("cannot stop node: not managed by tests (running in compose?)")
	}
	h := sharedNode
	var exitErr error
	if checker, ok := sharedNode.(nodeExitChecker); ok {
		exitErr = checker.exitedProcessError()
	}
	h.stop(t)
	sharedNode = nil
	if exitErr != nil {
		t.Fatalf("cannot stop node: managed node already exited unexpectedly: %v", exitErr)
	}
}

// startSharedNode starts a new test-managed node, reusing the existing log
// file. Call this after stopSharedNode to restart the node.
func startSharedNode(t testing.TB) {
	startSharedNodeWithEnv(t)
}

// startSharedNodeWithEnv is like startSharedNode but also lets the caller
// inject extra environment variables. Values must agree with saved settings;
// use startReaderNode for isolated reader-mode fixtures. Under the multiprocess
// topology this starts/stops the whole service set.
func startSharedNodeWithEnv(t testing.TB, extraEnv ...string) {
	if sharedNode != nil {
		t.Fatal("cannot start node: already running")
	}

	logPath := os.Getenv("CARTESI_TEST_NODE_LOG_FILE")
	var (
		h   nodeHandle
		err error
	)
	if nodeTopology == "multiprocess" {
		h, err = startMultiNode(logPath, extraEnv...)
	} else {
		h, err = startNodeWithLog(logPath, extraEnv...)
	}
	if err != nil {
		t.Fatalf("failed to start node: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := h.waitForHealth(ctx, t); err != nil {
		h.stop(t)
		t.Fatalf("node failed to become healthy: %v", err)
	}
	sharedNode = h
}

// nodeTelemetryAddress follows the base port of the test node. An explicit
// CARTESI_NODE_TELEMETRY_ADDRESS keeps its meaning.
func nodeTelemetryAddress() string {
	address := envOrDefault("CARTESI_NODE_TELEMETRY_ADDRESS", nodeListenAddress(nodeports.NodeTelemetry))
	if strings.HasPrefix(address, ":") {
		return "localhost" + address
	}
	return address
}

// nodePortAvailable returns true if the node's configured telemetry address is free.
func nodePortAvailable() bool {
	conn, err := net.DialTimeout("tcp", nodeTelemetryAddress(), time.Second)
	if err != nil {
		return true
	}
	conn.Close()
	return false
}

// nodeProcess represents a running node subprocess managed by the test.
type nodeProcess struct {
	*nodeSubprocess
	logFile *os.File
	tail    *nodeSubprocess // tail -f process for live log streaming
	tty     *os.File        // /dev/tty FD used by tail; closed in stop()
}

// startNodeWithLog starts the node binary as a subprocess, appending output
// to the given log file path. The node inherits the current environment
// (database connection, blockchain endpoint, etc.) and additionally sets
// fast polling intervals for test responsiveness. Any extraEnv entries are
// appended last, so they win against the suite defaults. Saved service settings
// must also match; environment changes alone cannot change submission mode.
//
// A background `tail -f` process streams the log file to the terminal so
// the user can see node output in real time. This must be a separate process
// because `go test` captures the test process's stdout/stderr.
func startNodeWithLog(logPath string, extraEnv ...string) (*nodeProcess, error) {
	if _, err := exec.LookPath(nodeBinary); err != nil {
		return nil, fmt.Errorf("%s not found on PATH: %w", nodeBinary, err)
	}

	logFile, err := os.OpenFile( //nolint:gosec
		logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", logPath, err)
	}

	cmd := exec.Command(nodeBinary)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if workDir := os.Getenv("CARTESI_TEST_NODE_WORKDIR"); workDir != "" {
		if err := os.MkdirAll(workDir, 0755); err != nil { //nolint:mnd
			logFile.Close()
			return nil, fmt.Errorf("create node workdir %s: %w", workDir, err)
		}
		cmd.Dir = workDir
	}
	cmd.Env = append(os.Environ(),
		"CARTESI_ADVANCER_POLLING_INTERVAL=1",
		"CARTESI_VALIDATOR_POLLING_INTERVAL=1",
		"CARTESI_CLAIMER_POLLING_INTERVAL=1",
		"CARTESI_PRT_POLLING_INTERVAL=1",
	)
	cmd.Env = append(append(append(cmd.Env, standaloneNodeListenEnv()...), developmentDeliveryEnv()...), extraEnv...)

	proc, err := startNodeSubprocess(nodeBinary, cmd)
	if err != nil {
		logFile.Close()
		return nil, fmt.Errorf("start node: %w", err)
	}

	// Stream the log file to the terminal via a separate tail process.
	// We write to /dev/tty to bypass go test and gotestsum's output capture,
	// so the user sees node logs in real time just like the old Makefile did.
	// Falls back silently if /dev/tty is not available (e.g., CI, compose).
	tty, ttyErr := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	if ttyErr != nil {
		return &nodeProcess{nodeSubprocess: proc, logFile: logFile}, nil
	}

	tail := exec.Command("tail", "-f", logPath) //nolint:gosec
	tail.Stdout = tty
	tail.Stderr = tty
	tailProcess, err := startNodeSubprocess("node-log-tail", tail)
	if err != nil {
		tty.Close()
		return &nodeProcess{nodeSubprocess: proc, logFile: logFile}, nil
	}

	return &nodeProcess{nodeSubprocess: proc, logFile: logFile, tail: tailProcess, tty: tty}, nil
}

// waitForHealth polls the node's readyz endpoint until it responds 200 OK
// or the context is cancelled.
func (n *nodeProcess) waitForHealth(ctx context.Context, t testing.TB) error {
	client := &http.Client{Timeout: 2 * time.Second}
	return pollUntil(ctx, 2*time.Second, func() (bool, error) {
		if err := n.exitedProcessError(); err != nil {
			return false, err
		}
		req, err := http.NewRequestWithContext(
			ctx, "GET", "http://"+nodeTelemetryAddress()+"/readyz", nil)
		if err != nil {
			return false, nil
		}
		resp, err := client.Do(req)
		if err != nil {
			if t != nil {
				t.Log("    waiting for node health...")
			}
			return false, nil
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK, nil
	})
}

const (
	nodeStopGrace    = 30 * time.Second
	logTailStopGrace = time.Second
)

func (p *nodeSubprocess) signalTermination(t testing.TB) {
	if p == nil || p.cmd.Process == nil || p.isDone() {
		return
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		reportNodeStopError(t, "send SIGTERM to %s: %v", p.name, err)
	}
}

func (p *nodeSubprocess) waitForTermination(t testing.TB, grace time.Duration) {
	if p == nil || p.cmd.Process == nil {
		return
	}
	if !p.wait(grace) {
		reportNodeStopError(t, "%s (pid %d) still running %s after SIGTERM", p.name, p.cmd.Process.Pid, grace)
	}
}

func reportNodeStopError(t testing.TB, format string, args ...any) {
	if t != nil {
		t.Helper()
		t.Errorf(format, args...)
		return
	}
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// stop terminates the node and its log tail with SIGTERM and waits for exit.
func (n *nodeProcess) stop(t testing.TB) {
	if n.cmd.Process == nil {
		return
	}
	pid := n.cmd.Process.Pid
	if t != nil {
		t.Logf("    stopping node (pid=%d)...", pid)
	}
	n.tail.signalTermination(t)
	n.tail.waitForTermination(t, logTailStopGrace)
	if n.tty != nil {
		n.tty.Close()
	}
	n.signalTermination(t)
	n.waitForTermination(t, nodeStopGrace)
	n.logFile.Close()
	if t != nil && n.isDone() {
		t.Logf("    node stopped (pid=%d)", pid)
	}
}
