// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/test/tooling/nodeports"
)

// multiService describes one service subprocess and the telemetry port
// whose /readyz endpoint reports its health. The read APIs use the ports of
// the base port, as the standalone node does by default, so the tests reach
// both topologies at the same URLs. Each telemetry port has its own offset to
// avoid collisions on localhost. The addresses of a service replace an API or
// telemetry address that the environment names.
type multiService struct {
	name          string
	telemetryAddr string
	extraEnv      []string
}

// multiNodeServices is the full deployment the multiprocess topology runs on
// the host — every service the standalone node embeds. prt is included so the
// prt shard's Dave-consensus tests run; it idles for authority/quorum apps.
// The ports come from the base port of the test node.
func multiNodeServices() []multiService {
	service := func(name, telemetryKey string, offset int, extraEnv ...string) multiService {
		address := nodeListenAddress(offset)
		return multiService{name: name, telemetryAddr: address,
			extraEnv: append([]string{telemetryKey + "=" + address}, extraEnv...)}
	}
	return []multiService{
		service("cartesi-rollups-evm-reader", "CARTESI_EVM_READER_TELEMETRY_ADDRESS", nodeports.EvmReaderTelemetry),
		service("cartesi-rollups-advancer", "CARTESI_ADVANCER_TELEMETRY_ADDRESS", nodeports.AdvancerTelemetry,
			"CARTESI_INSPECT_ADDRESS="+nodeListenAddress(nodeports.InspectAPI),
			"CARTESI_FEATURE_INSPECT_ENABLED=true"),
		service("cartesi-rollups-validator", "CARTESI_VALIDATOR_TELEMETRY_ADDRESS", nodeports.ValidatorTelemetry),
		service("cartesi-rollups-claimer", "CARTESI_CLAIMER_TELEMETRY_ADDRESS", nodeports.ClaimerTelemetry),
		service("cartesi-rollups-jsonrpc-api", "CARTESI_JSONRPC_TELEMETRY_ADDRESS", nodeports.JSONRPCTelemetry,
			"CARTESI_JSONRPC_API_ADDRESS="+nodeListenAddress(nodeports.JSONRPCAPI)),
		service("cartesi-rollups-prt", "CARTESI_PRT_TELEMETRY_ADDRESS", nodeports.PrtTelemetry),
	}
}

// multiNodeListenAddresses are the addresses that must be free before the
// services start: the telemetry of a stale standalone node, and each port of
// the base port.
func multiNodeListenAddresses() []string {
	addresses := []string{nodeTelemetryAddress()}
	for _, offset := range nodeports.Offsets {
		if offset != nodeports.NodeTelemetry {
			addresses = append(addresses, "localhost"+nodeListenAddress(offset))
		}
	}
	return addresses
}

// multiNode is a running host multiprocess deployment.
type multiNode struct {
	procs    []*nodeSubprocess
	services []multiService
	logFile  *os.File
	tail     *nodeSubprocess // tail -f process streaming the log to the terminal
	tty      *os.File        // /dev/tty FD used by tail; closed in stop()
}

// startMultiNode starts each service binary as a host subprocess sharing the
// inherited environment (DB connection, blockchain endpoint, contracts,
// mnemonic, snapshot dir) plus per-service telemetry/address overrides and the
// fast polling intervals used for test responsiveness. All output is appended
// to logPath and streamed to the terminal, the same way the standalone node is.
// On any failure the already-started processes are stopped.
func startMultiNode(logPath string, extraEnv ...string) (*multiNode, error) {
	if err := preflightMultiNodePorts(); err != nil {
		return nil, err
	}

	logFile, err := os.OpenFile( //nolint:gosec
		logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644) //nolint:mnd
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", logPath, err)
	}

	mn := &multiNode{logFile: logFile}

	// Stream the combined service log to the terminal via a separate tail
	// process writing to /dev/tty, bypassing go test / gotestsum output
	// capture (same approach as the standalone node). Started before the
	// services so their startup output is visible. Falls back silently when
	// /dev/tty is unavailable (CI, compose).
	if tty, ttyErr := os.OpenFile("/dev/tty", os.O_WRONLY, 0); ttyErr == nil {
		tail := exec.Command("tail", "-f", logPath) //nolint:gosec
		tail.Stdout = tty
		tail.Stderr = tty
		tailProcess, err := startNodeSubprocess("node-log-tail", tail)
		if err != nil {
			tty.Close()
		} else {
			mn.tail = tailProcess
			mn.tty = tty
		}
	}

	base := append(os.Environ(),
		"CARTESI_ADVANCER_POLLING_INTERVAL=1",
		"CARTESI_VALIDATOR_POLLING_INTERVAL=1",
		"CARTESI_CLAIMER_POLLING_INTERVAL=1",
		"CARTESI_EVM_READER_POLLING_INTERVAL=1",
		"CARTESI_PRT_POLLING_INTERVAL=1",
	)

	base = append(base, developmentDeliveryEnv()...)
	for _, svc := range multiNodeServices() {
		if _, err := exec.LookPath(svc.name); err != nil {
			mn.stop(nil)
			return nil, fmt.Errorf("%s not found on PATH: %w", svc.name, err)
		}
		cmd := exec.Command(svc.name) //nolint:gosec
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.Env = append(append(append([]string{}, base...), svc.extraEnv...), extraEnv...)
		if workDir := os.Getenv("CARTESI_TEST_NODE_WORKDIR"); workDir != "" {
			if err := os.MkdirAll(workDir, 0755); err != nil { //nolint:mnd
				mn.stop(nil)
				return nil, fmt.Errorf("create node workdir %s: %w", workDir, err)
			}
			cmd.Dir = workDir
		}
		proc, err := startNodeSubprocess(svc.name, cmd)
		if err != nil {
			mn.stop(nil)
			return nil, fmt.Errorf("start %s: %w", svc.name, err)
		}
		fmt.Fprintf(os.Stderr, "  started %s (telemetry %s, pid %d)\n",
			svc.name, svc.telemetryAddr, cmd.Process.Pid)
		mn.procs = append(mn.procs, proc)
		mn.services = append(mn.services, svc)
	}
	return mn, nil
}

func preflightMultiNodePorts() error {
	for _, addr := range multiNodeListenAddresses() {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			return fmt.Errorf("cannot start multiprocess node: %s is already in use", addr)
		}
	}
	return nil
}

// waitForHealth polls every service's /readyz until all respond 200 OK or the
// context is cancelled.
func (mn *multiNode) waitForHealth(ctx context.Context, _ testing.TB) error {
	client := &http.Client{Timeout: 2 * time.Second}
	for _, service := range mn.services {
		svc := service.name
		url := "http://localhost" + service.telemetryAddr + "/readyz"
		err := pollUntil(ctx, 2*time.Second, func() (bool, error) {
			if err := mn.exitedProcessError(); err != nil {
				return false, err
			}
			req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
			if err != nil {
				return false, nil
			}
			resp, err := client.Do(req)
			if err != nil {
				return false, nil
			}
			defer resp.Body.Close()
			return resp.StatusCode == http.StatusOK, nil
		})
		if err != nil {
			return fmt.Errorf("%s did not become healthy at %s: %w", svc, url, err)
		}
		fmt.Fprintf(os.Stderr, "  %s healthy\n", svc)
	}
	return nil
}

func (mn *multiNode) exitedProcessError() error {
	for _, proc := range mn.procs {
		if err := proc.exitedProcessError(); err != nil {
			return err
		}
	}
	return nil
}

// stop sends SIGTERM in reverse start order before waiting for the services.
func (mn *multiNode) stop(t testing.TB) {
	mn.tail.signalTermination(t)
	mn.tail.waitForTermination(t, logTailStopGrace)
	if mn.tty != nil {
		mn.tty.Close()
	}
	for i := len(mn.procs) - 1; i >= 0; i-- {
		mn.procs[i].signalTermination(t)
	}
	for _, proc := range mn.procs {
		proc.waitForTermination(t, nodeStopGrace)
	}
	if mn.logFile != nil {
		mn.logFile.Close()
	}
}
