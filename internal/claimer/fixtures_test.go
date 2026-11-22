// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"os"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/pkg/contracts/iconsensus"
	"github.com/cartesi/rollups-node/pkg/service"
	"github.com/lmittmann/tint"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type chainIDRPC struct {
	chainID uint64
}

func (s *chainIDRPC) ChainId(_ context.Context) (*hexutil.Big, error) {
	chainID := hexutil.Big(*new(big.Int).SetUint64(s.chainID))
	return &chainID, nil
}

func newTestEthClient(t *testing.T, chainID uint64) *ethclient.Client {
	server := rpc.NewServer()
	t.Cleanup(server.Stop)

	err := server.RegisterName("eth", &chainIDRPC{chainID: chainID})
	require.NoError(t, err)

	rpcClient := rpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)

	client := ethclient.NewClient(rpcClient)
	t.Cleanup(client.Close)
	return client
}

func newServiceMock() (*Service, *claimerBlockchainMock) {
	opts := &tint.Options{
		Level:     slog.LevelDebug,
		AddSource: true,
		// RFC3339 with milliseconds and without timezone
		TimeFormat: "2006-01-02T15:04:05.000",
	}
	handler := tint.NewTextHandler(os.Stdout, opts)
	blockchain := &claimerBlockchainMock{}

	claimer := &Service{
		submissionEnabled: true,
		blockchain:        blockchain,
	}
	service.InitTickServiceTemplate(
		&claimer.TickServiceTemplate,
		&service.TickServiceConfigs{
			BaseConfigs: service.BaseConfigs{
				Logger: slog.New(handler),
			},
		},
		claimer,
	)
	return claimer, blockchain
}

func makeApplication() *model.Application {
	return repotest.NewApplicationBuilder().
		WithEpochLength(10).
		Build()
}

func makeEpoch(id int64, status model.EpochStatus, i uint64) *model.Epoch {
	outputsMerkleRoot := common.HexToHash("0x01")
	proof := repotest.KeccakStateProof(outputsMerkleRoot)
	txHash := common.HexToHash("0x02")
	e := repotest.NewEpochBuilder(id).
		WithIndex(i).
		WithBlocks(i*10, i*10+9).
		WithStatus(status).
		WithTxBufferDataBlock(outputsMerkleRoot).
		WithMachineHash(proof.MachineHash).
		Build()
	e.CalculatedOutputsRoot = e.TxBufferDataBlock
	e.TxBufferProof = stateProofHashes(proof.TxBufferProof)
	e.IflagsYDataBlock = model.Pointer(proof.IflagsYDataBlock)
	e.IflagsYProof = stateProofHashes(proof.IflagsYProof)
	e.HtifTohostDataBlock = model.Pointer(proof.HtifTohostDataBlock)
	e.HtifTohostProof = stateProofHashes(proof.HtifTohostProof)
	if status == model.EpochStatus_ClaimSubmitted || status == model.EpochStatus_ClaimStaged ||
		status == model.EpochStatus_ClaimAccepted {
		e.SubmittedAtBlock = new(e.LastBlock + 1)
		e.SubmittedTransactionHash = &txHash
	}
	if status == model.EpochStatus_ClaimStaged || status == model.EpochStatus_ClaimAccepted {
		e.StagedAtBlock = new(e.LastBlock + 1)
		e.StagedTransactionHash = &txHash
		e.ChainMachineHash, e.ChainOutputsRoot = e.MachineHash, e.TxBufferDataBlock
	}
	if status == model.EpochStatus_ClaimAccepted {
		e.AcceptedAtBlock = new(e.LastBlock + 2)
		e.AcceptedTransactionHash = &txHash
	}
	return e
}

func stateProofHashes(proof [][32]byte) []common.Hash {
	result := make([]common.Hash, len(proof))
	for i := range proof {
		result[i] = proof[i]
	}
	return result
}

func makeAcceptedEpoch(app *model.Application, i uint64) *model.Epoch {
	return makeEpoch(app.ID, model.EpochStatus_ClaimAccepted, i)
}

func makeSubmittedEpoch(app *model.Application, i uint64) *model.Epoch {
	return makeEpoch(app.ID, model.EpochStatus_ClaimSubmitted, i)
}

func makeComputedEpoch(app *model.Application, i uint64) *model.Epoch {
	return makeEpoch(app.ID, model.EpochStatus_ClaimComputed, i)
}
func makeStagedEpoch(app *model.Application, i uint64, stagedAtBlock uint64) *model.Epoch {
	e := makeEpoch(app.ID, model.EpochStatus_ClaimStaged, i)
	e.StagedAtBlock = &stagedAtBlock
	return e
}

func buildClaimStagedLog(app *model.Application, epoch *model.Epoch,
	outputs common.Hash, machine common.Hash) types.Log {
	parsed, err := iconsensus.IConsensusMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	event := parsed.Events["ClaimStaged"]
	data, err := event.Inputs.NonIndexed().Pack(
		new(big.Int).SetUint64(epoch.LastBlock),
		[32]byte(outputs),
		[32]byte(machine),
	)
	if err != nil {
		panic(err)
	}
	return types.Log{
		Address: app.IConsensusAddress,
		Topics: []common.Hash{
			event.ID,
			common.BytesToHash(app.IApplicationAddress.Bytes()),
		},
		Data: data,
	}
}

const claimSubmittedEventName = "ClaimSubmitted"

func claimEventLog(app *model.Application, epoch *model.Epoch, name string) *types.Log {
	parsed, err := iconsensus.IConsensusMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	event := parsed.Events[name]
	args := []any{new(big.Int).SetUint64(epoch.LastBlock), [32]byte(*epoch.TxBufferDataBlock), [32]byte(*epoch.MachineHash)}
	topics := []common.Hash{event.ID, common.BytesToHash(app.IApplicationAddress.Bytes())}
	if name == claimSubmittedEventName {
		topics = []common.Hash{event.ID, common.BytesToHash(common.HexToAddress("0x1").Bytes()),
			common.BytesToHash(app.IApplicationAddress.Bytes())}
	}
	data, err := event.Inputs.NonIndexed().Pack(args...)
	if err != nil {
		panic(err)
	}
	return &types.Log{Address: app.IConsensusAddress, Topics: topics, Data: data, BlockNumber: 99}
}

func failClaimObservation(t *testing.T, s *Service) {
	t.Helper()
	chain := s.blockchain.(*claimerBlockchainMock)
	cause := errors.New("observation provider unavailable")
	chain.On("getDefaultBlockNumber", mock.Anything).Return((*big.Int)(nil), cause).Once()
	_, err := s.Tick(t.Context())
	require.ErrorIs(t, err, cause)
	require.Nil(t, s.failure.Load())
}
