// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package evmreader

// BC probe (review only): exercise the real Dave stage reader against an
// in-process JSON-RPC backend. It models a provider that lags between calls.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

type stageTestChain struct {
	consensus common.Address
	headers   map[uint64]*types.Header
	// staged view returned by eth_call
	epoch, stagingBlock uint64
	staged              bool
	machine, outputs    common.Hash
	logs                []types.Log
	receipts            map[common.Hash]*types.Receipt
	// fault knobs
	dropLogs       bool // lagging backend answers eth_getLogs with an empty list
	headerCalls    int
	changeHeadAt   int    // after this many header calls, the head header changes (0 = never)
	changeHeadFrom uint64 // block whose header changes
}

type stageTestRPC struct{ c *stageTestChain }

//nolint:revive // The method name must match the eth_chainId RPC method.
func (s *stageTestRPC) ChainId() hexutil.Big { return hexutil.Big(*big.NewInt(1)) }

func (s *stageTestRPC) GetBlockByNumber(number string, _ bool) (json.RawMessage, error) {
	n, err := hexutil.DecodeUint64(number)
	if err != nil {
		return nil, err
	}
	s.c.headerCalls++
	h, ok := s.c.headers[n]
	if !ok {
		return json.RawMessage("null"), nil
	}
	if s.c.changeHeadAt != 0 && s.c.headerCalls > s.c.changeHeadAt && n == s.c.changeHeadFrom {
		other := types.CopyHeader(h)
		other.Extra = []byte("other branch")
		h = other
	}
	return json.Marshal(h)
}

func (s *stageTestRPC) Call(_ json.RawMessage, _ json.RawMessage) (hexutil.Bytes, error) {
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	var block uint64
	if s.c.staged {
		block = s.c.stagingBlock
	}
	return contract.Methods["getCurrentSealedEpoch"].Outputs.Pack(new(big.Int).SetUint64(s.c.epoch), big.NewInt(0), big.NewInt(0),
		common.HexToAddress("0x7070"), s.c.staged, new(big.Int).SetUint64(block), [32]byte(s.c.machine), [32]byte(s.c.outputs))
}

func (s *stageTestRPC) GetLogs(query map[string]any) ([]types.Log, error) {
	if s.c.dropLogs {
		return []types.Log{}, nil
	}
	from, _ := hexutil.DecodeUint64(query["fromBlock"].(string))
	to, _ := hexutil.DecodeUint64(query["toBlock"].(string))
	out := []types.Log{}
	for _, l := range s.c.logs {
		if l.BlockNumber >= from && l.BlockNumber <= to {
			out = append(out, l)
		}
	}
	return out, nil
}

func (s *stageTestRPC) GetTransactionReceipt(hash common.Hash) (*types.Receipt, error) {
	return s.c.receipts[hash], nil
}

func newStageTestChain(t *testing.T, head uint64) (*stageTestChain, DaveConsensusAdapter) {
	t.Helper()
	c := &stageTestChain{
		consensus: common.HexToAddress("0xdc"),
		headers:   map[uint64]*types.Header{},
		receipts:  map[common.Hash]*types.Receipt{},
	}
	for n := uint64(1); n <= head; n++ {
		c.headers[n] = &types.Header{Number: new(big.Int).SetUint64(n), Difficulty: big.NewInt(0), Extra: []byte(fmt.Sprint(n))}
	}
	server := rpc.NewServer()
	require.NoError(t, server.RegisterName("eth", &stageTestRPC{c}))
	t.Cleanup(server.Stop)
	client := ethclient.NewClient(rpc.DialInProc(server))
	adapter, err := NewDaveConsensusAdapter(c.consensus, client, ethutil.Filter{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	return c, adapter
}

func (c *stageTestChain) stageLog(t *testing.T, epoch, block uint64, tx common.Hash, machine, outputs common.Hash) types.Log {
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	data, err := contract.Events["EpochStaged"].Inputs.NonIndexed().Pack([32]byte(machine), [32]byte(outputs))
	require.NoError(t, err)
	return types.Log{Address: c.consensus, Topics: []common.Hash{contract.Events["EpochStaged"].ID,
		common.BigToHash(new(big.Int).SetUint64(epoch))}, Data: data, BlockNumber: block, TxHash: tx,
		BlockHash: c.headers[block].Hash()}
}

func (c *stageTestChain) sealLog(t *testing.T, epoch, block uint64, tx common.Hash, machine, outputs common.Hash) *types.Log {
	contract, err := idaveconsensus.IDaveConsensusMetaData.GetAbi()
	require.NoError(t, err)
	data, err := contract.Events["EpochSealed"].Inputs.NonIndexed().Pack(big.NewInt(0), big.NewInt(0),
		[32]byte(machine), [32]byte(outputs), common.HexToAddress("0x7171"))
	require.NoError(t, err)
	return &types.Log{Address: c.consensus, Topics: []common.Hash{contract.Events["EpochSealed"].ID,
		common.BigToHash(new(big.Int).SetUint64(epoch))}, Data: data, BlockNumber: block, TxHash: tx,
		BlockHash: c.headers[block].Hash()}
}

func TestDaveStageReaderVerifiesCanonicalEvidence(t *testing.T) {
	machine, outputs := common.HexToHash("0xaa"), common.HexToHash("0xbb")
	stageTx, acceptTx := common.HexToHash("0x51"), common.HexToHash("0x52")

	t.Run("current stage happy path", func(t *testing.T) {
		c, a := newStageTestChain(t, 120)
		c.epoch, c.staged, c.stagingBlock, c.machine, c.outputs = 4, true, 110, machine, outputs
		c.logs = []types.Log{c.stageLog(t, 4, 110, stageTx, machine, outputs)}
		stage, err := a.ReadCurrentStage(t.Context(), 120)
		require.NoError(t, err)
		require.Equal(t, uint64(110), stage.Event.Block)
		require.Equal(t, stageTx, stage.Event.TransactionHash)
	})
	t.Run("lagging log backend is inconclusive, not a conflict", func(t *testing.T) {
		c, a := newStageTestChain(t, 120)
		c.epoch, c.staged, c.stagingBlock, c.machine, c.outputs = 4, true, 110, machine, outputs
		c.logs = []types.Log{c.stageLog(t, 4, 110, stageTx, machine, outputs)}
		c.dropLogs = true
		_, err := a.ReadCurrentStage(t.Context(), 120)
		require.ErrorIs(t, err, errInconclusiveEpochView)
		require.False(t, errors.Is(err, repository.ErrEpochEvidenceConflict))
	})
	t.Run("stage log from another fork", func(t *testing.T) {
		c, a := newStageTestChain(t, 120)
		c.epoch, c.staged, c.stagingBlock, c.machine, c.outputs = 4, true, 110, machine, outputs
		log := c.stageLog(t, 4, 110, stageTx, machine, outputs)
		log.BlockHash = common.HexToHash("0xdead")
		c.logs = []types.Log{log}
		_, err := a.ReadCurrentStage(t.Context(), 120)
		require.ErrorIs(t, err, errInconclusiveEpochView)
	})
	t.Run("lagging header backend is an error, not a conflict", func(t *testing.T) {
		c, a := newStageTestChain(t, 119)
		c.epoch, c.staged, c.stagingBlock, c.machine, c.outputs = 4, true, 110, machine, outputs
		_, err := a.ReadCurrentStage(t.Context(), 120)
		require.Error(t, err)
		require.False(t, errors.Is(err, repository.ErrEpochEvidenceConflict))
	})
	t.Run("head changes during the read", func(t *testing.T) {
		c, a := newStageTestChain(t, 120)
		c.epoch, c.staged, c.stagingBlock, c.machine, c.outputs = 4, true, 110, machine, outputs
		c.logs = []types.Log{c.stageLog(t, 4, 110, stageTx, machine, outputs)}
		c.changeHeadAt, c.changeHeadFrom = 1, 120
		_, err := a.ReadCurrentStage(t.Context(), 120)
		require.ErrorIs(t, err, errInconclusiveEpochView)
	})
	t.Run("two stage logs are refused", func(t *testing.T) {
		c, a := newStageTestChain(t, 140)
		c.logs = []types.Log{c.stageLog(t, 4, 110, stageTx, machine, outputs), c.stageLog(t, 4, 111, acceptTx, machine, outputs)}
		_, err := a.ReadStageWindow(t.Context(), repository.PRTStageWindow{Index: 4, From: 100, Through: 130})
		require.ErrorIs(t, err, errInconclusiveEpochView)
	})
	for _, test := range []struct {
		name            string
		sealMachine     common.Hash
		sealOutputs     common.Hash
		sealEpoch       uint64
		receiptBlock    uint64
		wantInconclusve bool
	}{
		{"successor seal equals stage", machine, outputs, 5, 130, false},
		{"successor seal has other outputs", machine, common.HexToHash("0xcc"), 5, 130, true},
		{"successor seal has other machine", common.HexToHash("0xdd"), outputs, 5, 130, true},
		{"seal of another epoch", machine, outputs, 6, 130, true},
		{"receipt in another block", machine, outputs, 5, 129, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, a := newStageTestChain(t, 140)
			c.logs = []types.Log{c.stageLog(t, 4, 110, stageTx, machine, outputs)}
			raw := c.sealLog(t, test.sealEpoch, test.receiptBlock, acceptTx, test.sealMachine, test.sealOutputs)
			c.receipts[acceptTx] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: acceptTx,
				BlockNumber: new(big.Int).SetUint64(test.receiptBlock), BlockHash: c.headers[test.receiptBlock].Hash(),
				Logs: []*types.Log{raw}}
			stage, err := a.ReadStageWindow(t.Context(),
				repository.PRTStageWindow{Index: 4, From: 100, Through: 130, AcceptanceTx: acceptTx})
			if test.wantInconclusve {
				require.ErrorIs(t, err, errInconclusiveEpochView)
				require.False(t, errors.Is(err, repository.ErrEpochEvidenceConflict))
				return
			}
			require.NoError(t, err)
			require.Equal(t, uint64(110), stage.Event.Block)
		})
	}
}
