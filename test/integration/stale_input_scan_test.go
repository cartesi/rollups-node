// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	// A processes inputs 0 to 2. The pass of A that reads input 3 waits in the
	// proxy during the removal of A, and input 4 goes to application B.
	staleScanHeldInput  = 3
	staleScanInputs     = staleScanHeldInput + 2
	staleScanRowTimeout = 10 * time.Minute
)

type staleScanRow struct {
	name        string
	epochLength uint64
	quorum      bool // a Quorum with one validator: the claimer account of the node
	// The claim of A for the epoch of input 2 is accepted on chain before the
	// removal. B then has an earlier claim of the address to agree with.
	// Without it, inputs 0 to 3 of A are in one open epoch at the removal.
	claimBeforeRemoval bool
}

// TestStaleInputScanAfterReregistration covers an operator change during one
// input pass of the EVM Reader. The pass lists the enabled applications, reads
// the chain and then writes. While the pass of application A waits for its
// InputAdded logs, the operator disables and removes A and registers
// application B at the same address. The late write of A must not reach B: B
// must store each input of the address from the chain, as any new
// registration does, and B and the node must stay healthy. What a wrong write
// does to B depends on the consensus and on an earlier claim of A on chain, so
// each row uses another combination.
func TestStaleInputScanAfterReregistration(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test restarts the test-managed node to make it read the chain through a proxy")
	}
	proxy := startInputAddedHoldProxy(t, envOrDefault(config.BLOCKCHAIN_HTTP_ENDPOINT, "http://localhost:8545"))
	// Only the node reads through the proxy; the test and the CLI read Anvil
	// directly. Cleanup runs in reverse order: stop, restart with the default
	// endpoint, then close the proxy.
	t.Cleanup(func() { startSharedNode(t) })
	t.Cleanup(func() {
		if sharedNode != nil {
			stopSharedNode(t)
		}
	})
	stopSharedNode(t)
	startSharedNodeWithEnv(t, config.BLOCKCHAIN_HTTP_ENDPOINT+"="+proxy.server.URL)

	for _, row := range []staleScanRow{
		{name: "authority_epoch_10", epochLength: 10, claimBeforeRemoval: true},
		{name: "authority_epoch_1000", epochLength: 1000},
		{name: "quorum_1_of_1_epoch_10", epochLength: 10, quorum: true, claimBeforeRemoval: true},
	} {
		t.Run(row.name, func(t *testing.T) { runStaleInputScan(t, proxy, row) })
	}
}

func runStaleInputScan(t *testing.T, proxy *inputAddedHoldProxy, row staleScanRow) {
	ctx, cancel := context.WithTimeout(t.Context(), staleScanRowTimeout)
	defer cancel()
	r := require.New(t)
	var logs LogChecker
	logs.StartLogCapture()
	t.Cleanup(func() { logs.CheckLogs(t) })
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()

	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	nameA, nameB := uniqueAppName("stale-scan-a"), uniqueAppName("stale-scan-b")
	address := deployStaleScanApplication(ctx, t, nameA, dappPath, row)
	enabled := nameA
	t.Cleanup(func() {
		if enabled == "" {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		require.NoError(t, disableApplication(cleanupCtx, enabled))
	})
	// A row without an earlier claim mines up to one epoch of blocks, one at a time.
	logs.SetExpectedLogs(t, refusedStaleInputWrite(nameA, address), anvilBlockOutOfRangeAllowlist)

	if !row.claimBeforeRemoval {
		// Epochs are absolute (block / L), so a boundary after input 0 can close
		// an epoch of A before the removal. Input 0 goes to a fresh epoch, and a
		// check before the release enforces the precondition of this row.
		head, err := client.BlockNumber(ctx)
		r.NoError(err, "read the head block")
		r.NoError(anvilMine(ctx, int(row.epochLength-head%row.epochLength)), //nolint:gosec // At most one epoch.
			"mine to the first block of the next epoch")
	}

	t.Logf("A stores and processes inputs 0 to %d", staleScanHeldInput-1)
	blocks := make([]uint64, 0, staleScanHeldInput+1) // the block of each input of A
	for index := range uint64(staleScanHeldInput) {
		blocks = append(blocks, sendStaleScanInput(ctx, t, nameA, index))
		waitForProcessedInputs(ctx, t, nameA, index+1)
	}
	// Authority and Quorum epoch k holds blocks k*L to (k+1)*L-1.
	claimedEpoch := blocks[staleScanHeldInput-1] / row.epochLength
	if row.claimBeforeRemoval {
		t.Logf("A gets an accepted claim for epoch %d, the epoch of input %d", claimedEpoch, staleScanHeldInput-1)
		waitForAcceptedClaim(ctx, t, nameA, claimedEpoch)
	}

	// The pass of A that finds input 3 has read the stored input count of A
	// (3). It reads the log of input 3 with a request for the block of that
	// input only, and the request stays in the proxy.
	hold := proxy.holdNextInputRead(t, address)
	blocks = append(blocks, sendStaleScanInput(ctx, t, nameA, staleScanHeldInput))
	held := hold.waitUntilHeld(ctx, t)
	inputBlock := hexutil.EncodeUint64(blocks[staleScanHeldInput])
	r.Equal(inputBlock, held.FromBlock, "first block of the held request (the block of input %d)", staleScanHeldInput)
	r.Equal(inputBlock, held.ToBlock, "last block of the held request (the block of input %d)", staleScanHeldInput)

	t.Log("The operator replaces A with B at the same address, with the CLI only")
	r.NoError(disableApplication(ctx, nameA))
	r.NoError(removeApplication(ctx, nameA))
	enabled = ""
	r.NoError(registerApplication(ctx, nameB, address.Hex(), dappPath))
	enabled = nameB
	_, err := readApplicationStatus(ctx, nameA)
	r.True(isCLIExitError(err), "A must be removed while its pass waits for its logs: %v", err)
	requireApplicationOK(ctx, t, nameB)
	if !row.claimBeforeRemoval {
		// A pass closes an epoch when its most recent block reaches the last
		// block of the epoch. No pass of A has seen a block after this head.
		head, err := client.BlockNumber(ctx)
		r.NoError(err, "read the head block")
		lastBlock := (blocks[0]/row.epochLength+1)*row.epochLength - 1
		r.Less(head, lastBlock, "inputs 0 to %d of A and the removal must be in the epoch that ends at block %d",
			staleScanHeldInput, lastBlock)
	}
	hold.release(t)

	t.Logf("B reads the inputs of the address from the chain; then it gets input %d", staleScanHeldInput+1)
	waitForProcessedInputs(ctx, t, nameB, staleScanHeldInput+1)
	sendStaleScanInput(ctx, t, nameB, staleScanHeldInput+1)
	waitForProcessedInputs(ctx, t, nameB, staleScanInputs)

	requireEchoOfChainInputs(ctx, t, client, nameB, address)
	if row.claimBeforeRemoval {
		// B computes the epoch from the same inputs, so it accepts the claim of A.
		waitForAcceptedClaim(ctx, t, nameB, claimedEpoch)
	}
	requireApplicationOK(ctx, t, nameB)
	// The EVM Reader is not ready after consecutive failed input scans.
	readyCtx, readyCancel := context.WithTimeout(ctx, 10*time.Second)
	defer readyCancel()
	r.NoError(sharedNode.waitForHealth(readyCtx, t), "the node must be ready")
}

func waitForAcceptedClaim(ctx context.Context, t testing.TB, name string, epochIndex uint64) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, claimAcceptedTimeout)
	defer cancel()
	_, err := waitForEpochStatus(waitCtx, t, name, epochIndex, model.EpochStatus_ClaimAccepted)
	require.NoError(t, err, "wait for the accepted claim of epoch %d of %s", epochIndex, name)
}

// refusedStaleInputWrite is the one ERROR line of the late pass of A. The pass
// writes for the application that it listed, which no longer exists, so the
// repository refuses the write and the reader reports the interrupted scan.
// The line also shows that the hold was inside the window: a pass that read
// the stored input count of B (0) stops at its count check and does not write.
//
// Keep the pattern exact, with its error text: it is the one check of the test
// that does not depend on what a wrong write does to B. A write into B can also
// fail for another reason, for example a database rule on the input sequence
// (input 3 is not the next input of B, which has none). B then ends correct,
// and only this line fails.
func refusedStaleInputWrite(name string, address common.Address) ExpectedLog {
	return ExpectedLog{
		Pattern: regexp.MustCompile(`^\S+ ERR Application input scan interrupted service=evm-reader application=` +
			regexp.QuoteMeta(name) + ` address=` + regexp.QuoteMeta(strings.ToLower(address.Hex())) +
			` last_processed_block=[0-9]+ most_recent_block=[0-9]+ error="store inputs and epochs: not found"$`),
		Level:       LevelError,
		Required:    true,
		ExactlyOnce: true,
		Reason:      "the input pass of the removed application A must not write into B, which has the address of A",
	}
}

func deployStaleScanApplication(
	ctx context.Context, t testing.TB, name, dappPath string, row staleScanRow,
) common.Address {
	t.Helper()
	epochLength := strconv.FormatUint(row.epochLength, 10)
	args := []string{terminalFixtureSaltFlag, uniqueSalt()}
	if row.quorum {
		key, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, quorumNodeValidatorIndex)
		require.NoError(t, err, "derive the node validator key")
		out, err := runCLI(ctx, deployCommand, "quorum", jsonFlag, terminalFixtureSaltFlag, uniqueSalt(), "--epoch-length", epochLength,
			"--validator", crypto.PubkeyToAddress(key.PublicKey).Hex())
		require.NoError(t, err, "deploy quorum")
		var quorum struct {
			Address string `json:"address"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &quorum), "parse quorum deployment")
		require.NotEmpty(t, quorum.Address, "quorum deployment has no address")
		args = append(args, "--consensus", quorum.Address)
	} else {
		args = append(args, "--epoch-length", epochLength)
	}
	address, _, err := deployApplicationWithConsensus(ctx, name, dappPath, args...)
	require.NoError(t, err, "deploy %s", name)
	return common.HexToAddress(address)
}

func staleScanPayload(index uint64) string {
	return fmt.Sprintf("stale-scan-input-%d", index)
}

// sendStaleScanInput sends input index with the CLI and returns its block. The
// InputBox gives the index, which must be the next one of the address.
func sendStaleScanInput(ctx context.Context, t testing.TB, name string, index uint64) uint64 {
	t.Helper()
	sent, block, err := sendInput(ctx, name, staleScanPayload(index))
	require.NoError(t, err, "send input %d to %s", index, name)
	require.Equal(t, index, sent, "InputBox index of the input sent to %s", name)
	return block
}

// waitForProcessedInputs waits until the application has processed inputs 0 to
// count-1. It stops early when the application leaves the OK status, because
// the node then processes no more inputs of that application.
func waitForProcessedInputs(ctx context.Context, t testing.TB, name string, count uint64) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer cancel()
	next := uint64(0)
	err := pollUntil(waitCtx, 2*time.Second, func() (bool, error) {
		status, err := readApplicationStatus(waitCtx, name)
		if err != nil {
			return false, err
		}
		if firstStatusLine(status) != "OK" {
			return false, fmt.Errorf("%s left the OK status: %s", name, strings.TrimSpace(status))
		}
		for ; next < count; next++ {
			input, err := readInput(waitCtx, name, next)
			if isCLIExitError(err) {
				return false, nil // not stored yet
			}
			if err != nil {
				return false, err
			}
			if input.Status == model.InputCompletionStatus_None {
				return false, nil
			}
		}
		return true, nil
	})
	require.NoError(t, err, "wait until %s processes inputs 0 to %d", name, count-1)
}

func requireApplicationOK(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	status, err := readApplicationStatus(ctx, name)
	require.NoError(t, err, "read the status of %s", name)
	require.Equal(t, "OK", firstStatusLine(status), "status of %s: %s", name, status)
}

// requireEchoOfChainInputs compares what the node stored for the application
// with the chain and with the echo application. The InputBox gives each input.
// The echo-dapp template (ioctl-echo-loop with one voucher, one delegate-call
// voucher, one notice and one report for each input) repeats the payload of
// the input in each output and report.
func requireEchoOfChainInputs(
	ctx context.Context, t testing.TB, client *ethclient.Client, name string, address common.Address,
) {
	t.Helper()
	r := require.New(t)
	inputBoxAddr := inputBoxAddress(t)
	r.Equal(uint64(staleScanInputs), inputBoxInputCount(ctx, t, client, inputBoxAddr, address),
		"InputBox input count of the address")
	inputBox, err := iinputbox.NewIInputBox(inputBoxAddr, client)
	r.NoError(err, "bind the InputBox")
	events, err := inputBox.FilterInputAdded(&bind.FilterOpts{Context: ctx}, []common.Address{address}, nil)
	r.NoError(err, "read the InputAdded logs of the address")
	defer events.Close()
	index := uint64(0)
	for ; events.Next(); index++ {
		event := events.Event
		r.Equal(index, event.Index.Uint64(), "InputAdded logs in index order")
		input, err := readInput(ctx, name, index)
		r.NoError(err, "read input %d of %s", index, name)
		r.Equal(model.InputCompletionStatus_Accepted, input.Status, "status of input %d", index)
		r.Equal(event.Raw.BlockNumber, input.BlockNumber, "block of input %d", index)
		r.Equal(event.Raw.TxHash, input.TransactionHash, "transaction of input %d", index)
		r.Equal(event.Input, input.RawData, "bytes of input %d", index)
	}
	r.NoError(events.Error(), "iterate the InputAdded logs")
	r.Equal(uint64(staleScanInputs), index, "InputAdded logs of the address")

	outputs, err := readOutputs(ctx, name)
	r.NoError(err, "read the outputs of %s", name)
	r.Equal(uint64(staleScanInputs*echoOutputsPerInput), outputs.Pagination.TotalCount, "outputs of %s", name)
	r.Len(outputs.Data, staleScanInputs*echoOutputsPerInput)
	outputsPerInput := map[uint64]int{}
	for _, output := range outputs.Data {
		r.NotNil(output.DecodedData, "decoded data of output %d", output.Index)
		r.Equal(hexutil.Encode([]byte(staleScanPayload(output.InputIndex))), output.DecodedData.Payload,
			"payload of output %d (%s of input %d)", output.Index, output.DecodedData.Type, output.InputIndex)
		outputsPerInput[output.InputIndex]++
	}
	reports, err := readReports(ctx, name)
	r.NoError(err, "read the reports of %s", name)
	r.Equal(uint64(staleScanInputs*echoReportsPerInput), reports.Pagination.TotalCount, "reports of %s", name)
	r.Len(reports.Data, staleScanInputs*echoReportsPerInput)
	for _, report := range reports.Data {
		r.Equal([]byte(staleScanPayload(report.InputIndex)), report.RawData, "payload of report %d", report.Index)
	}
	for input := range uint64(staleScanInputs) {
		r.Equal(echoOutputsPerInput, outputsPerInput[input], "outputs of input %d", input)
	}
}

// inputAddedHoldProxy is a JSON-RPC proxy between the node and Anvil. It sends
// each request to Anvil unchanged. After holdNextInputRead, it keeps the next
// eth_getLogs request for the InputAdded logs of one application until the
// test releases it.
//
// The EVM Reader sends that request in the middle of an input pass: after it
// reads the stored input count of the application and before it writes the
// new inputs. So a hold keeps one pass open while the test runs operator
// commands, and the release lets the pass continue to its write. If the node
// gives up the held request, the pass fails with another error, which the log
// rule of the test does not accept.
type inputAddedHoldProxy struct {
	server     *httptest.Server
	inputAdded common.Hash // topic 0 of the InputAdded event of the InputBox

	mu      sync.Mutex
	pending *inputReadHold // the armed hold; nil when no request is to be held
}

// inputReadHold is one armed hold of the proxy.
type inputReadHold struct {
	app         common.Hash    // topic 1 of the request: the application address, left-padded
	held        chan logFilter // receives the filter of the held request
	released    chan struct{}  // closed once, by release or by cleanup
	releaseOnce sync.Once
}

func startInputAddedHoldProxy(t *testing.T, upstream string) *inputAddedHoldProxy {
	t.Helper()
	target, err := url.Parse(upstream)
	require.NoError(t, err, "parse the endpoint %s", upstream)
	inputBoxABI, err := iinputbox.IInputBoxMetaData.GetAbi()
	require.NoError(t, err, "parse the InputBox ABI")
	proxy := &inputAddedHoldProxy{inputAdded: inputBoxABI.Events["InputAdded"].ID}
	forward := httputil.NewSingleHostReverseProxy(target)
	proxy.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if hold, filter := proxy.takeHold(body); hold != nil {
			hold.held <- filter
			select {
			case <-hold.released:
			case <-r.Context().Done():
				return
			}
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.server.Close)
	return proxy
}

// holdNextInputRead arms the proxy for the InputAdded logs of app. Cleanup
// releases the hold, so that a failed test does not leave the reader waiting.
func (p *inputAddedHoldProxy) holdNextInputRead(t testing.TB, app common.Address) *inputReadHold {
	hold := &inputReadHold{
		app:      common.BytesToHash(app.Bytes()),
		held:     make(chan logFilter, 1),
		released: make(chan struct{}),
	}
	p.mu.Lock()
	p.pending = hold
	p.mu.Unlock()
	t.Cleanup(func() {
		p.mu.Lock()
		if p.pending == hold {
			p.pending = nil
		}
		p.mu.Unlock()
		hold.release(t)
	})
	return hold
}

// waitUntilHeld returns the filter of the held request. It waits as long as
// the test waits for the node to process a new input.
func (h *inputReadHold) waitUntilHeld(ctx context.Context, t testing.TB) logFilter {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer cancel()
	select {
	case filter := <-h.held:
		t.Logf("%s the proxy holds eth_getLogs InputAdded from=%s to=%s",
			time.Now().Format(time.TimeOnly+".000"), filter.FromBlock, filter.ToBlock)
		return filter
	case <-ctx.Done():
		require.FailNow(t, "the EVM Reader did not read the InputAdded logs of the application", "%v", ctx.Err())
		return logFilter{}
	}
}

// release sends the held request to Anvil, so that the pass gets its logs.
func (h *inputReadHold) release(t testing.TB) {
	h.releaseOnce.Do(func() {
		t.Logf("%s the test releases the held request", time.Now().Format(time.TimeOnly+".000"))
		close(h.released)
	})
}

// logFilter is the filter object of eth_getLogs as go-ethereum sends it.
type logFilter struct {
	FromBlock string          `json:"fromBlock"`
	ToBlock   string          `json:"toBlock"`
	Topics    [][]common.Hash `json:"topics"`
}

// takeHold returns the armed hold and disarms it when request is an
// eth_getLogs call for its InputAdded logs. A batch never matches.
func (p *inputAddedHoldProxy) takeHold(request []byte) (*inputReadHold, logFilter) {
	var call struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	var filter logFilter
	if json.Unmarshal(request, &call) != nil || call.Method != "eth_getLogs" || len(call.Params) != 1 ||
		json.Unmarshal(call.Params[0], &filter) != nil || len(filter.Topics) < 2 ||
		!slices.Contains(filter.Topics[0], p.inputAdded) {
		return nil, logFilter{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	hold := p.pending
	if hold == nil || !slices.Contains(filter.Topics[1], hold.app) {
		return nil, logFilter{}
	}
	p.pending = nil
	return hold, filter
}
