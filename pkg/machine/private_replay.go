// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package machine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/emulator"
	"github.com/ethereum/go-ethereum/common"
)

const (
	replayGracefulExit = 200 * time.Millisecond
	replayReapTimeout  = time.Second
)

// PrivateReplay owns one disposable, read-only emulator process. In contrast
// to SDK spawn, the process is a child of the service and can be reaped by it.
type PrivateReplay struct {
	mu    sync.Mutex
	child *replayProcess
}

type replayProcess struct {
	process          *os.Process
	reaped           chan struct{}
	unwatch          func() bool
	executableSHA256 *common.Hash
}

// ReplayExecutableSHA256 reports the replay server executable measured at
// spawn, when available. It is best-effort evidence about the resolved file.
func ReplayExecutableSHA256(runtime Machine) *common.Hash {
	m, ok := runtime.(*machineImpl)
	if !ok || m == nil {
		return nil
	}
	backend, ok := m.backend.(*LibCartesiBackend)
	if !ok || backend.replay == nil || backend.replay.executableSHA256 == nil {
		return nil
	}
	hash := *backend.replay.executableSHA256
	return &hash
}

func (p *PrivateReplay) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.child == nil || p.child.exited()
}

// Load opens a dispute machine with disputeExecutionParameters.
func (p *PrivateReplay) Load(ctx context.Context, logger *slog.Logger, config *MachineConfig) (Machine, error) {
	private := *config
	private.BackendFactoryFn = func(_ string, timeout time.Duration) (Backend, string, uint32, error) {
		return p.start(ctx, timeout)
	}
	private.ExecutionParameters = disputeExecutionParameters(config.ExecutionParameters)
	// A dispute machine runs without an execution deadline, so each run
	// needs no PRT mcycle limit (ConfigureApplication).
	private.advanceLayout = nil
	runtime, err := Load(ctx, logger, &private)
	if m, ok := runtime.(*machineImpl); ok {
		m.dispute = true
	}
	return runtime, err
}

// disputeExecutionParameters gives a dispute machine no wall-clock limit on
// execution and no per-input limit of the current execution parameters. It
// replays inputs that the Advancer accepted and does the work of a dispute:
// the acceptance bounds that work, and the caller checks the status and the
// root of each replayed input. The load and the control requests keep
// load_deadline and fast_deadline (dispute_rpc.go).
func disputeExecutionParameters(params model.ExecutionParameters) model.ExecutionParameters {
	params.AdvanceIncDeadline = noTimeLimit
	params.AdvanceMaxDeadline = 0
	params.AdvanceMaxCycles = 0
	return params
}

func (p *PrivateReplay) start(ctx context.Context, timeout time.Duration) (Backend, string, uint32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.child != nil && !p.child.exited() {
		return nil, "", 0, ErrOrphanServer
	}
	if err := ctx.Err(); err != nil {
		return nil, "", 0, err
	}

	binary := os.Getenv("CARTESI_JSONRPC_MACHINE")
	if binary == "" {
		binary = "cartesi-jsonrpc-machine"
	}
	// Bind loopback in the parent. Passing the socket avoids a bind race or
	// connecting to a server that the replay service does not own.
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		return nil, "", 0, fmt.Errorf("listen for the private replay server: %w", err)
	}
	defer listener.Close()
	socket, err := listener.File()
	if err != nil {
		return nil, "", 0, fmt.Errorf("duplicate the private replay socket: %w", err)
	}
	defer socket.Close()

	address := listener.Addr().String()
	//nolint:gosec // The executable is the configured emulator, as in SDK spawn.
	cmd := exec.Command(binary, "--server-fd=3")
	// Both the SDK and this launcher pass descriptor 3. Mark the
	// private child so test wrappers can distinguish the launches.
	cmd.Env = []string{"CARTESI_PRIVATE_REPLAY=1"}
	for _, key := range []string{"PATH", "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH", "TMPDIR", "CARTESI_JSONRPC_MACHINE_LOG_LEVEL"} {
		if value, set := os.LookupEnv(key); set {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.ExtraFiles = []*os.File{socket}
	cmd.Stderr = os.Stderr
	var executableSHA256 *common.Hash
	if cmd.Err == nil {
		executableSHA256 = hashReplayExecutable(cmd.Path)
	}
	if err := cmd.Start(); err != nil {
		return nil, "", 0, fmt.Errorf("start the private replay server: %w", err)
	}
	// Only the child must retain the socket during the RPC handshake.
	_ = socket.Close()
	_ = listener.Close()
	child := &replayProcess{process: cmd.Process, reaped: make(chan struct{}), executableSHA256: executableSHA256}
	p.child = child
	go func() {
		_ = cmd.Wait()
		if cmd.ProcessState != nil {
			close(child.reaped)
		}
	}()
	// Do not call the C API from the watcher. Terminating the child interrupts
	// an in-flight local RPC without racing its use of the C client object.
	child.unwatch = context.AfterFunc(ctx, func() { _ = child.process.Kill() })

	remote, err := emulator.ConnectServer(address, timeout)
	if err != nil {
		return nil, "", 0, errors.Join(fmt.Errorf("connect to the private replay server: %w", err), child.close())
	}
	return &LibCartesiBackend{inner: remote, replay: child}, address, 0, nil
}

func hashReplayExecutable(path string) *common.Hash {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return nil
	}
	hash := common.BytesToHash(digest.Sum(nil))
	return &hash
}

func (p *replayProcess) exited() bool {
	select {
	case <-p.reaped:
		return true
	default:
		return false
	}
}

func (p *replayProcess) close() error {
	p.unwatch()
	if p.exited() {
		return nil
	}
	signalErr := p.process.Signal(syscall.SIGTERM)
	grace := time.NewTimer(replayGracefulExit)
	defer grace.Stop()
	select {
	case <-p.reaped:
		return nil
	case <-grace.C:
	}
	killErr := p.process.Kill()
	reap := time.NewTimer(replayReapTimeout)
	defer reap.Stop()
	select {
	case <-p.reaped:
		return nil
	case <-reap.C:
		return errors.Join(fmt.Errorf("%w: private replay server exit is unconfirmed", ErrOrphanServer), signalErr, killErr)
	}
}
