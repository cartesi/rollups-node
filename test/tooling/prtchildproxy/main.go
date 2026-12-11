// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const (
	collect = "machine.collect_uarch_cycle_root_hashes"
	bundle  = "machine.collect_mcycle_bundle"
	getRoot = "machine.get_root_hash"
	run     = "machine.run"

	bundledHeight = 20

	privateServerFD = 3
	ownerPipeFD     = 4
	traceFileMode   = 0o600
	loopback        = "127.0.0.1"
)

type config struct {
	Server             string  `json:"server"`
	Trace              string  `json:"trace"`
	AlterInterior      bool    `json:"alter_interior"`
	AlterEnd           bool    `json:"alter_end"`
	HoldRegisterMillis int64   `json:"hold_register_ms"`
	TraceStarts        bool    `json:"trace_starts"`
	HoldAfter          *uint64 `json:"hold_after"`
	AlterSpliceAt      *uint64 `json:"alter_splice_at"`
	// HoldBundleMillis holds each root sample bundle reply for this time, then
	// releases it. Zero forwards the reply at once.
	HoldBundleMillis int64 `json:"hold_bundle_ms"`
}

type event struct {
	Kind       string  `json:"kind"`
	PID        int     `json:"pid"`
	Parent     int     `json:"parent,omitempty"`
	Server     int     `json:"server,omitempty"`
	Arg        string  `json:"arg,omitempty"`
	Method     string  `json:"method,omitempty"`
	Height     *int    `json:"height,omitempty"`
	Target     uint64  `json:"target,omitempty"`
	StartCycle *uint64 `json:"start_cycle,omitempty"`
	Sequence   uint64  `json:"sequence,omitempty"`
	Altered    bool    `json:"altered,omitempty"`
	Nanos      int64   `json:"nanos,omitempty"`
}

type replayTrace struct {
	mu                              sync.Mutex
	sequence                        uint64
	origin                          *uint64
	ran, alterEnd, alteredInterior  bool
	alteredSplice, collectedPeriods bool
}

func (c config) record(e event) {
	e.PID, e.Parent = os.Getpid(), os.Getppid()
	encoded, err := json.Marshal(e)
	if err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile(c.Trace, os.O_WRONLY|os.O_APPEND|os.O_CREATE, traceFileMode)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := f.Write(append(encoded, '\n')); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}

func main() {
	executable, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	raw, err := os.ReadFile(executable + ".json")
	if err != nil {
		log.Fatal(err)
	}
	var c config
	if err := json.Unmarshal(raw, &c); err != nil {
		log.Fatal(err)
	}
	switch {
	case len(os.Args) == 2 && os.Args[1] == "--guard":
		err = runGuard(c)
	case len(os.Args) == 2 && os.Args[1] == "--server-fd=3" && os.Getenv("CARTESI_PRIVATE_REPLAY") == "1":
		err = runProxy(executable, c)
	default:
		c.record(event{Kind: "exec_direct", Arg: fmt.Sprint(os.Args[1:])})
		//nolint:gosec // The test supplies the local emulator executable.
		err = syscall.Exec(c.Server, append([]string{c.Server}, os.Args[1:]...), os.Environ())
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runProxy(executable string, c config) error {
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM)
	defer signal.Stop(stopped)

	fd := os.NewFile(privateServerFD, "client-listener")
	listener, err := net.FileListener(fd)
	_ = fd.Close()
	if err != nil {
		return err
	}
	defer listener.Close()
	if addr, ok := listener.Addr().(*net.TCPAddr); !ok || !addr.IP.IsLoopback() {
		return fmt.Errorf("expected inherited loopback listener, got %s", listener.Addr())
	}
	upstream, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP(loopback)})
	if err != nil {
		return err
	}
	address := upstream.Addr().String()
	peer, err := upstream.File()
	_ = upstream.Close()
	if err != nil {
		return err
	}
	defer peer.Close()
	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer pipeReader.Close()
	defer pipeWriter.Close()

	guard := exec.Command(executable, "--guard")
	guard.ExtraFiles = []*os.File{peer, pipeReader}
	guard.Stderr = os.Stderr
	if err := guard.Start(); err != nil {
		return err
	}
	_ = peer.Close()
	_ = pipeReader.Close()
	guardDone := make(chan error, 1)
	go func() { guardDone <- guard.Wait() }()
	c.record(event{Kind: "proxy_started", Arg: os.Args[1], Server: guard.Process.Pid})

	transport := &http.Transport{DisableCompression: true}
	defer transport.CloseIdleConnections()
	var trace replayTrace
	const readHeadersWithin = 5 * time.Second
	server := &http.Server{
		ReadHeaderTimeout: readHeadersWithin,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.forward(transport, address, w, r, &trace)
		}),
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	select {
	case <-stopped:
	case err := <-guardDone:
		_ = server.Close()
		return err
	case err := <-serveDone:
		_ = pipeWriter.Close()
		return errors.Join(err, <-guardDone)
	}
	_ = server.Close()
	_ = pipeWriter.Close()
	err = <-guardDone
	c.record(event{Kind: "proxy_exited"})
	return err
}

// The guard holds only the pipe reader. EOF from the proxy is available even
// if the proxy process cannot run its signal handler.
func runGuard(c config) error {
	fd := os.NewFile(privateServerFD, "upstream-listener")
	defer fd.Close()
	owner := os.NewFile(ownerPipeFD, "proxy-owner")
	defer owner.Close()
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM)
	defer signal.Stop(stopped)
	//nolint:gosec // The test supplies the local emulator executable.
	server := exec.Command(c.Server, "--server-fd=3")
	server.ExtraFiles = []*os.File{fd}
	server.Stderr = os.Stderr
	if err := server.Start(); err != nil {
		return err
	}
	_ = fd.Close()
	c.record(event{Kind: "upstream_started", Server: server.Process.Pid})
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	ownerDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, owner)
		close(ownerDone)
	}()
	select {
	case <-stopped:
	case <-ownerDone:
	case err := <-done:
		c.record(event{Kind: "upstream_exited", Server: server.Process.Pid})
		return err
	}
	_ = server.Process.Signal(syscall.SIGTERM)
	err := <-done
	c.record(event{Kind: "upstream_exited", Server: server.Process.Pid})
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil // A signal exit is expected after requesting shutdown.
	}
	return err
}

type request struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func (c config) forward(
	transport http.RoundTripper, address string, w http.ResponseWriter, r *http.Request, trace *replayTrace,
) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var q request
	if err := json.Unmarshal(body, &q); err != nil || q.Method == "" {
		http.Error(w, "invalid test request", http.StatusBadRequest)
		return
	}
	// Keep the observed native position and the subsequent upstream
	// collection in the same serialized machine session.
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.sequence++
	e := event{Kind: "started", Method: q.Method, Sequence: trace.sequence}
	if q.Method == run && len(q.Params) >= 1 {
		_ = json.Unmarshal(q.Params[0], &e.Target)
	}
	if q.Method == collect && len(q.Params) >= 2 {
		var h int
		if json.Unmarshal(q.Params[0], &e.Target) == nil && json.Unmarshal(q.Params[1], &h) == nil {
			e.Height = &h
		}
	}
	if err := c.observePosition(transport, address, r, &e, trace); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	c.record(e)
	start := time.Now()
	if c.holdAtBoundary(&e, trace) {
		held := e
		held.Kind = "collection_request_held"
		c.record(held)
		<-r.Context().Done()
		return
	}
	err = c.forwardRequest(transport, address, w, r, body, &e, trace)
	e.Kind, e.Nanos = "finished", time.Since(start).Nanoseconds()
	if err != nil {
		e.Kind = "failed"
		http.Error(w, err.Error(), http.StatusBadGateway)
	}
	c.record(e)
}

func (c config) observePosition(
	transport http.RoundTripper, address string, in *http.Request, e *event, trace *replayTrace,
) error {
	collecting := e.Height != nil && (c.TraceStarts || c.HoldAfter != nil)
	checkingSplice := e.Method == getRoot && trace.ran && (c.TraceStarts || c.AlterSpliceAt != nil && !trace.alteredSplice)
	openingOrWitness := c.TraceStarts && (e.Method == bundle || e.Method == "machine.log_send_cmio_response" ||
		e.Method == "machine.log_step_uarch" || e.Method == "machine.log_reset_uarch")
	if !collecting && !checkingSplice && !openingOrWitness {
		return nil
	}
	//nolint:gosec // address is the loopback listener created by runProxy.
	out, err := http.NewRequestWithContext(in.Context(), http.MethodPost, "http://"+address+in.URL.RequestURI(),
		bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"machine.read_reg","params":["mcycle"]}`))
	if err != nil {
		return err
	}
	out.Header.Set("Content-Type", "application/json")
	resp, err := transport.RoundTrip(out)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var reply struct {
		Result *uint64 `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return fmt.Errorf("decode native collection start: %w", err)
	}
	if resp.StatusCode != http.StatusOK || reply.Result == nil {
		return errors.New("cannot read native collection start")
	}
	e.StartCycle = reply.Result
	if e.Height != nil && *e.Height == bundledHeight && trace.origin == nil {
		trace.origin = e.StartCycle
	}
	return nil
}

func (c config) holdAtBoundary(e *event, trace *replayTrace) bool {
	return c.HoldAfter != nil && e.Height != nil && *e.Height == bundledHeight &&
		*e.StartCycle >= *trace.origin && *e.StartCycle-*trace.origin >= *c.HoldAfter
}

func (c config) forwardRequest(
	transport http.RoundTripper, address string, w http.ResponseWriter, in *http.Request, body []byte, e *event, trace *replayTrace,
) error {
	//nolint:gosec // address is the loopback listener created by runProxy.
	out, err := http.NewRequestWithContext(in.Context(), in.Method, "http://"+address+in.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	out.Header.Set("Content-Type", in.Header.Get("Content-Type"))
	resp, err := transport.RoundTrip(out)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	result, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	switch {
	case e.Method == run:
		trace.ran = true
	case e.Height != nil && *e.Height == bundledHeight:
		trace.collectedPeriods = true
		if c.AlterEnd {
			ended, err := terminalCollection(result)
			if err != nil {
				return err
			}
			trace.alterEnd = ended
		}
		if c.AlterInterior && !trace.alteredInterior {
			result, err = replaceInteriorRoot(result)
			e.Altered, trace.alteredInterior = true, true
		}
	case e.Method == "machine.read_reg" && c.HoldRegisterMillis > 0 && trace.collectedPeriods:
		// Opening and positioning have finished. Hold the register reply that
		// the collector uses to check progress in its current chunk.
		held := *e
		held.Kind = "register_reply_held"
		c.record(held)
		timer := time.NewTimer(time.Duration(c.HoldRegisterMillis) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-in.Context().Done():
			return in.Context().Err()
		}
	case e.Method == bundle && c.HoldBundleMillis > 0:
		held := *e
		held.Kind = "bundle_reply_held"
		c.record(held)
		// The emulator did the work. Release the reply after the hold, or stop
		// when the client closes the request first.
		timer := time.NewTimer(time.Duration(c.HoldBundleMillis) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-in.Context().Done():
			return in.Context().Err()
		}
	case e.Method == getRoot && trace.alterEnd:
		result, err = replaceRoot(result)
		e.Altered, trace.alterEnd = true, false
	case e.Method == getRoot && !trace.alteredSplice && c.AlterSpliceAt != nil && e.StartCycle != nil && *e.StartCycle == *c.AlterSpliceAt:
		result, err = replaceRoot(result)
		e.Altered, trace.alteredSplice = true, true
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Content-Length", fmt.Sprint(len(result)))
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(result)
	return err
}

func replaceInteriorRoot(raw []byte) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(envelope["result"], &result); err != nil {
		return nil, err
	}
	var offsets []int
	var hashes []string
	if err := json.Unmarshal(result["mcycle_hash_offsets"], &offsets); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(result["hashes"], &hashes); err != nil {
		return nil, err
	}
	if len(offsets) < 4 || offsets[1] != 2 || offsets[2] != 4 || offsets[2] >= len(hashes) {
		return nil, errors.New("expected at least three complete bundled native periods")
	}
	const interiorFullRoot = 3
	root, err := base64.StdEncoding.DecodeString(hashes[interiorFullRoot])
	if err != nil || len(root) != 32 {
		return nil, errors.New("expected a 32-byte full period root")
	}
	root[0] ^= 1
	hashes[interiorFullRoot] = base64.StdEncoding.EncodeToString(root)
	result["hashes"], err = json.Marshal(hashes)
	if err != nil {
		return nil, err
	}
	envelope["result"], err = json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func terminalCollection(raw []byte) (bool, error) {
	var envelope struct {
		Result struct {
			Reason string `json:"break_reason"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return false, err
	}
	switch envelope.Result.Reason {
	case "yielded_manually", "halted", "mcycle_overflow":
		return true, nil
	default:
		return false, nil
	}
}

func replaceRoot(raw []byte) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	var encoded string
	if err := json.Unmarshal(envelope["result"], &encoded); err != nil {
		return nil, err
	}
	hash, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(hash) != 32 {
		return nil, errors.New("expected a 32-byte final state root")
	}
	hash[0] ^= 1
	envelope["result"], err = json.Marshal(base64.StdEncoding.EncodeToString(hash))
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}
