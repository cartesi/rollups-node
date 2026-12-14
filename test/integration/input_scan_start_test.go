// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/config"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/cartesi/rollups-node/pkg/contracts/iinputbox"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"
)

const (
	inputScanStartRowTimeout = 10 * time.Minute
	inputScanStartPayload    = "input-in-the-deployment-block"
)

// TestInputScanStartsAtApplicationDeployment covers the first input scan of a
// new Authority or Quorum application. The InputBox refuses an input for an
// address that has no code, so the scan can start at the deployment block of
// the application. Each row sends input 0 in that block, in a transaction
// after the deployment, and then registers the application. The node must
// store input 0, and its state reads about the application must not be older
// than the deployment block, with two exceptions. A read of the application
// account itself can be older: there the account has no code, so the read only
// shows that the deployment is not visible yet. The admission check reads the
// input count at the block before the deployment: input 0 is not before the
// scan start, so the node admits the application. Under the finalized policy
// the node lists the application before the deployment is visible, and the
// input scan must wait.
func TestInputScanStartsAtApplicationDeployment(t *testing.T) {
	if !isNodeSelfManaged() {
		t.Skip("the test restarts the test-managed node to make it read the chain through a proxy")
	}
	proxy := startNodeRPCProxy(t)

	for _, row := range []struct {
		name   string
		quorum bool // a Quorum with one validator: the claimer account of the node
	}{
		{name: "authority"},
		{name: "quorum_1_of_1", quorum: true},
	} {
		t.Run(row.name, func(t *testing.T) { runInputScanStart(t, proxy, row.quorum) })
	}
}

func runInputScanStart(t *testing.T, proxy *nodeRPCProxy, quorum bool) {
	ctx, cancel := context.WithTimeout(t.Context(), inputScanStartRowTimeout)
	defer cancel()
	r := require.New(t)
	var logs LogChecker
	logs.StartLogCapture()
	t.Cleanup(func() { logs.CheckLogs(t) })
	client := newIntegrationEthClient(ctx, t)
	defer client.Close()
	policy, err := config.ToDefaultBlockFromString(envOrDefault(config.BLOCKCHAIN_DEFAULT_BLOCK, "latest"))
	r.NoError(err, "read the observation policy")

	const epochLength = 10
	var consensusArgs []string
	if quorum {
		consensusArgs = append(consensusArgs, "--consensus", deployNodeQuorum(ctx, t, epochLength))
	} else {
		consensusArgs = append(consensusArgs, "--epoch-length", fmt.Sprint(epochLength))
	}
	dappPath := envOrDefault("CARTESI_TEST_DAPP_PATH", "applications/echo-dapp")
	name := uniqueAppName("input-scan-start")

	t.Log("The deployment and input 0 go into one block, in this order")
	pauseAnvilMining(ctx, t)
	address, deploymentHash := broadcastApplicationDeployment(ctx, t, name, dappPath, consensusArgs...)
	inputTx := sendInputAfterDeployment(ctx, t, client, address, deploymentHash)
	r.NoError(anvilMine(ctx, 1), "mine the deployment and input 0")
	deploymentReceipt, err := client.TransactionReceipt(ctx, deploymentHash)
	r.NoError(err, "read the receipt of the deployment")
	inputReceipt := waitReceipt(ctx, t, client, inputTx)
	r.Equal(types.ReceiptStatusSuccessful, deploymentReceipt.Status, "status of the deployment")
	r.Equal(types.ReceiptStatusSuccessful, inputReceipt.Status, "status of input 0")
	r.Equal(deploymentReceipt.BlockNumber.Uint64(), inputReceipt.BlockNumber.Uint64(), "block of input 0")
	r.Less(deploymentReceipt.TransactionIndex, inputReceipt.TransactionIndex, "input 0 comes after the deployment")
	deploymentBlock := deploymentReceipt.BlockNumber.Uint64()
	inputAdded := requireOneInputAdded(t, client, inputReceipt)
	r.Zero(inputAdded.Index.Uint64(), "InputBox index of the input in the deployment block")
	application, err := iapplication.NewIApplication(address, client)
	r.NoError(err, "bind the application")
	reported, err := application.GetDeploymentBlockNumber(&bind.CallOpts{Context: ctx})
	r.NoError(err, "read the deployment block of the application")
	r.Equal(deploymentBlock, reported.Uint64(), "deployment block that the application reports")

	r.NoError(registerApplication(ctx, name, address.Hex(), dappPath), "register %s", name)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		require.NoError(t, disableApplication(cleanupCtx, name))
	})
	reads := newStateReadLog(client, address)
	if policy != model.DefaultBlock_Latest {
		t.Logf("The %s block is before block %d: the node must wait for the deployment", policy, deploymentBlock)
		waitForApplicationReadBefore(ctx, t, proxy, reads, deploymentBlock)
	}
	_, err = advanceFixtureFinality(ctx, client, policy)
	r.NoError(err, "make the deployment visible under the %s policy", policy)

	inputCtx, inputCancel := context.WithTimeout(ctx, inputProcessingTimeout)
	defer inputCancel()
	input, err := waitForInputProcessed(inputCtx, t, name, 0)
	r.NoError(err, "wait for input 0 of %s", name)
	r.Equal(model.InputCompletionStatus_Accepted, input.Status, "status of input 0")
	r.Equal(deploymentBlock, input.BlockNumber, "block of input 0")
	r.Equal(inputTx.Hash(), input.TransactionHash, "transaction of input 0")
	r.Equal(inputAdded.Input, input.RawData, "bytes of input 0")

	requireNoStateReadBefore(ctx, t, proxy, reads, deploymentBlock)
}

// deployNodeQuorum deploys a Quorum with one validator, the claimer account
// of the node, and returns its address.
func deployNodeQuorum(ctx context.Context, t testing.TB, epochLength uint64) string {
	t.Helper()
	key, err := ethutil.MnemonicToPrivateKey(ethutil.FoundryMnemonic, quorumNodeValidatorIndex)
	require.NoError(t, err, "derive the node validator key")
	out, err := runCLI(ctx, deployCommand, "quorum", jsonFlag, terminalFixtureSaltFlag, uniqueSalt(),
		"--epoch-length", fmt.Sprint(epochLength), "--validator", crypto.PubkeyToAddress(key.PublicKey).Hex())
	require.NoError(t, err, "deploy quorum")
	var quorum struct {
		Address string `json:"address"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &quorum), "parse quorum deployment")
	require.NotEmpty(t, quorum.Address, "quorum deployment has no address")
	return quorum.Address
}

// pauseAnvilMining stops automine and interval mining until the test ends, so
// that the test mines each block itself.
func pauseAnvilMining(ctx context.Context, t testing.TB) {
	t.Helper()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Restore the interval last: enabling automine can replace its mode.
		if err := anvilRPC(cleanupCtx, "evm_setAutomine", true); err != nil {
			t.Errorf("restore Anvil automine: %v", err)
		}
		if err := anvilRPC(cleanupCtx, "evm_setIntervalMining", 1); err != nil {
			t.Errorf("restore Anvil interval mining: %v", err)
		}
	})
	setAnvilAutomine(ctx, t, false)
	setAnvilIntervalMining(ctx, t, 0)
}

// broadcastApplicationDeployment sends the deployment transaction of an
// application with the CLI and returns its predicted address and transaction
// hash without waiting for a block. The CLI does not register the application.
func broadcastApplicationDeployment(
	ctx context.Context, t testing.TB, name, dappPath string, extraArgs ...string,
) (common.Address, common.Hash) {
	t.Helper()
	args, err := applicationDeployArgs(name, dappPath,
		slices.Concat([]string{"--register=false", "--no-wait", terminalFixtureSaltFlag, uniqueSalt()}, extraArgs)...)
	require.NoError(t, err, "build the deployment arguments of %s", name)
	out, err := runCLI(ctx, args...)
	require.NoError(t, err, "broadcast the deployment of %s", name)
	var broadcast struct {
		TransactionHash  common.Hash    `json:"transaction_hash"`
		PredictedAddress common.Address `json:"predicted_address"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &broadcast), "parse the deployment broadcast: %s", out)
	require.NotEqual(t, common.Address{}, broadcast.PredictedAddress, "predicted address of %s", name)
	return broadcast.PredictedAddress, broadcast.TransactionHash
}

// sendInputAfterDeployment sends input 0 of address with the next nonce of the
// account of the pending deployment, so that a block with both transactions
// runs the deployment first. The gas limit is fixed: a gas estimate runs
// before the deployment, where the InputBox refuses the input.
func sendInputAfterDeployment(
	ctx context.Context, t testing.TB, client *ethclient.Client, address common.Address, deploymentHash common.Hash,
) *types.Transaction {
	t.Helper()
	deployment, pending, err := client.TransactionByHash(ctx, deploymentHash)
	require.NoError(t, err, "read the deployment transaction")
	require.True(t, pending, "the deployment must wait for a block")
	sender, err := types.Sender(types.LatestSignerForChainID(deployment.ChainId()), deployment)
	require.NoError(t, err, "recover the sender of the deployment")
	opts := transactorForMnemonicIndex(ctx, t, client, integrationCLIAccountIndex)
	require.Equal(t, sender, opts.From, "the CLI and the test send from one account")
	opts.Nonce = new(big.Int).SetUint64(deployment.Nonce() + 1)
	opts.GasLimit = 1_000_000
	inputBox, err := iinputbox.NewIInputBox(inputBoxAddress(t), client)
	require.NoError(t, err, "bind the InputBox")
	tx, err := inputBox.AddInput(opts, address, []byte(inputScanStartPayload))
	require.NoError(t, err, "send input 0")
	return tx
}

func requireOneInputAdded(t testing.TB, client *ethclient.Client, receipt *types.Receipt) *iinputbox.IInputBoxInputAdded {
	t.Helper()
	inputBox, err := iinputbox.NewIInputBox(inputBoxAddress(t), client)
	require.NoError(t, err, "bind the InputBox")
	require.Len(t, receipt.Logs, 1, "logs of the input transaction")
	event, err := inputBox.ParseInputAdded(*receipt.Logs[0])
	require.NoError(t, err, "decode the InputAdded log")
	return event
}

// waitForApplicationReadBefore waits until the node reads the application
// account at a block before its deployment. That read shows that a pass of the
// node lists the application while the deployment is not visible.
func waitForApplicationReadBefore(
	ctx context.Context, t testing.TB, proxy *nodeRPCProxy, reads *stateReadLog, deploymentBlock uint64,
) {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := pollUntil(waitCtx, time.Second, func() (bool, error) {
		for _, read := range reads.update(waitCtx, t, proxy.recorded()) {
			if read.to == reads.application && read.block < deploymentBlock {
				return true, nil
			}
		}
		return false, nil
	})
	require.NoError(t, err, "wait for a read of the application before block %d", deploymentBlock)
}

// requireNoStateReadBefore checks each state read of the node about the
// application. A read of the application account itself can be at an earlier
// block: there it only finds out that the deployment is not visible. The
// admission check must read the input count at the block before the
// deployment. Each other read must be at the deployment block or later, and
// the input scan must have read the input count of the application.
func requireNoStateReadBefore(
	ctx context.Context, t testing.TB, proxy *nodeRPCProxy, reads *stateReadLog, deploymentBlock uint64,
) {
	t.Helper()
	inputBox := inputBoxAddress(t)
	inputBoxABI, err := iinputbox.IInputBoxMetaData.GetAbi()
	require.NoError(t, err, "parse the InputBox ABI")
	inputCount := inputBoxABI.Methods["getNumberOfInputs"].ID
	admissionReads, inputCountReads := 0, 0
	for _, read := range reads.update(ctx, t, proxy.recorded()) {
		if read.to == reads.application {
			continue
		}
		isInputCount := read.method == stateReadCall && read.to == inputBox && bytes.HasPrefix(read.data, inputCount)
		if isInputCount && read.block == deploymentBlock-1 {
			admissionReads++
			continue
		}
		require.GreaterOrEqual(t, read.block, deploymentBlock,
			"state read about the application before its deployment block: %s", read)
		if isInputCount {
			inputCountReads++
		}
	}
	require.Positive(t, admissionReads, "the admission must read the input count before the deployment block")
	require.Positive(t, inputCountReads, "the input scan must read the input count of the application")
}

// stateRead is one request of the node that reads the state of the
// application at a known block.
type stateRead struct {
	method string
	to     common.Address
	data   []byte
	block  uint64
}

func (read stateRead) String() string {
	return fmt.Sprintf("%s to %s data %s at block %d", read.method, read.to, hexutil.Encode(read.data), read.block)
}

// JSON-RPC method names that other files of this package also use.
const (
	stateReadCall             = "eth_call"
	stateReadEstimateGas      = "eth_estimateGas"
	stateReadTransactionCount = "eth_getTransactionCount"
)

// stateReadBlockParam gives the position of the block parameter of each
// JSON-RPC method that reads the state of a block.
var stateReadBlockParam = map[string]int{
	stateReadCall:             1,
	stateReadEstimateGas:      1,
	"eth_createAccessList":    1,
	"eth_getBalance":          1,
	"eth_getCode":             1,
	stateReadTransactionCount: 1,
	"eth_getStorageAt":        2,
	"eth_getProof":            2,
}

// stateReadLog decodes the requests of the node into the state reads of one
// application. A read names its block by number, by hash or by tag. A latest
// or pending read is at the head, which is after the deployment once the node
// lists the application; the log does not keep it. Another tag fails the test,
// because its block is unknown.
type stateReadLog struct {
	client      *ethclient.Client
	application common.Address
	decoded     int                    // the number of requests already decoded
	reads       []stateRead            // the reads of the application, in request order
	hashes      map[common.Hash]uint64 // the number of each block hash that a read names
}

func newStateReadLog(client *ethclient.Client, application common.Address) *stateReadLog {
	return &stateReadLog{client: client, application: application, hashes: map[common.Hash]uint64{}}
}

// update decodes the request bodies after the ones that it decoded before and
// returns all the reads of the application.
func (readLog *stateReadLog) update(ctx context.Context, t testing.TB, bodies [][]byte) []stateRead {
	t.Helper()
	for _, body := range bodies[readLog.decoded:] {
		for _, request := range decodeJSONRPCRequests(body) {
			if read, ok := readLog.decode(ctx, t, request); ok {
				readLog.reads = append(readLog.reads, read)
			}
		}
	}
	readLog.decoded = len(bodies)
	return readLog.reads
}

type jsonRPCRequest struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

// decodeJSONRPCRequests decodes one request body: a request or a batch.
func decodeJSONRPCRequests(body []byte) []jsonRPCRequest {
	body = bytes.TrimSpace(body)
	var batch []jsonRPCRequest
	if bytes.HasPrefix(body, []byte("[")) {
		// A body that is not a JSON-RPC batch reads no state.
		_ = json.Unmarshal(body, &batch)
		return batch
	}
	var single jsonRPCRequest
	if json.Unmarshal(body, &single) != nil {
		return nil
	}
	return []jsonRPCRequest{single}
}

func (readLog *stateReadLog) decode(ctx context.Context, t testing.TB, request jsonRPCRequest) (stateRead, bool) {
	t.Helper()
	position, isStateRead := stateReadBlockParam[request.Method]
	if !isStateRead || len(request.Params) == 0 {
		return stateRead{}, false
	}
	read := stateRead{method: request.Method}
	var account common.Address
	if json.Unmarshal(request.Params[0], &account) == nil {
		read.to = account // eth_getBalance, eth_getCode and the other account reads
	} else {
		var message struct {
			To    *common.Address `json:"to"`
			Input hexutil.Bytes   `json:"input"`
			Data  hexutil.Bytes   `json:"data"`
		}
		require.NoError(t, json.Unmarshal(request.Params[0], &message), "decode the call of %s", request.Method)
		if message.To != nil {
			read.to = *message.To
		}
		read.data = message.Input
		if read.data == nil {
			read.data = message.Data
		}
	}
	if read.to != readLog.application && !bytes.Contains(read.data, readLog.application.Bytes()) {
		return stateRead{}, false
	}
	if len(request.Params) <= position {
		return stateRead{}, false // the latest block
	}
	block, atHead := readLog.block(ctx, t, request.Params[position])
	if atHead {
		return stateRead{}, false
	}
	read.block = block
	return read, true
}

// block returns the number of the block that a block parameter names, or
// atHead for the latest or pending block.
func (readLog *stateReadLog) block(ctx context.Context, t testing.TB, param json.RawMessage) (number uint64, atHead bool) {
	t.Helper()
	var tag string
	if json.Unmarshal(param, &tag) == nil {
		switch tag {
		case "latest", "pending":
			return 0, true
		}
		number, err := hexutil.DecodeUint64(tag)
		require.NoError(t, err, "a state read of the application at block %q: the block is unknown", tag)
		return number, false
	}
	var selector struct {
		BlockNumber *hexutil.Uint64 `json:"blockNumber"`
		BlockHash   *common.Hash    `json:"blockHash"`
	}
	require.NoError(t, json.Unmarshal(param, &selector), "decode the block parameter %s", param)
	if selector.BlockNumber != nil {
		return uint64(*selector.BlockNumber), false
	}
	require.NotNil(t, selector.BlockHash, "the block parameter %s names no block", param)
	if number, ok := readLog.hashes[*selector.BlockHash]; ok {
		return number, false
	}
	header, err := readLog.client.HeaderByHash(ctx, *selector.BlockHash)
	require.NoError(t, err, "read the block %s of a state read", selector.BlockHash)
	readLog.hashes[*selector.BlockHash] = header.Number.Uint64()
	return header.Number.Uint64(), false
}
