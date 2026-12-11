// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

type hashBindingRPC struct{ blocks []rpc.BlockNumberOrHash }

func (s *hashBindingRPC) GetCode(_ context.Context, _ common.Address, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.blocks = append(s.blocks, block)
	return []byte{1}, nil
}
func (s *hashBindingRPC) Call(_ context.Context, _ map[string]any, block rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	s.blocks = append(s.blocks, block)
	return []byte{2}, nil
}

func TestReadOnlyBindingBackendRequiresCanonicalHashAndCannotPublish(t *testing.T) {
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	api := &hashBindingRPC{}
	require.NoError(t, server.RegisterName("eth", api))
	client := ethclient.NewClient(rpc.DialInProc(server))
	t.Cleanup(client.Close)
	backend := readOnlyBackend{Client: client}
	hash := common.HexToHash("0x123")
	address := common.HexToAddress("0xabc")
	code, err := backend.CodeAtHash(t.Context(), address, hash)
	require.NoError(t, err)
	require.Equal(t, []byte{1}, code)
	result, err := backend.CallContractAtHash(t.Context(), ethereum.CallMsg{To: &address}, hash)
	require.NoError(t, err)
	require.Equal(t, []byte{2}, result)
	require.Len(t, api.blocks, 2)
	for _, block := range api.blocks {
		require.True(t, block.RequireCanonical)
		require.Equal(t, &hash, block.BlockHash)
	}
	require.ErrorContains(t, backend.SendTransaction(t.Context(), types.NewTx(&types.LegacyTx{})), "cannot publish")
}

func TestFinalizedDeliveryReferenceNeverSubstitutesLatest(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.defaultBlock = "FINALIZED"
	client := &ethClientMock{}
	f.d.client = client
	header := &types.Header{Number: big.NewInt(100)}
	client.On("HeaderByNumber", t.Context(), big.NewInt(rpc.FinalizedBlockNumber.Int64())).Return(header, nil).Once()
	client.On("HeaderByNumber", t.Context(), big.NewInt(100)).Return(header, nil).Once()
	reference, err := f.d.observationReference(t.Context())
	require.NoError(t, err)
	require.Equal(t, txsender.BlockRef{Number: 100, Hash: header.Hash()}, reference)
	client.AssertExpectations(t)
}

func TestDaveApplicationForeclosureReadsBothContractsAtCanonicalHash(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stateWord  uint64
		foreclosed bool
	}{
		{name: "open", stateWord: 0, foreclosed: false},
		{name: foreclosedCase, stateWord: 1, foreclosed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, rpc := newDeploymentViewRPC(t, nil, 0)
			app := common.HexToAddress("0x123")
			linkSelector := testDeploymentSelector("getApplicationContract()")
			stateSelector := testDeploymentSelector("isForeclosed()")
			rpc.overrides[testDeploymentRequest(rpc.consensus, linkSelector)] = deploymentRPCReply{data: testDeploymentAddress(app)}
			rpc.overrides[testDeploymentRequest(app, stateSelector)] = deploymentRPCReply{data: testDeploymentWords(tc.stateWord)}

			foreclosed, err := adapter.IsApplicationForeclosed(t.Context(), app, rpc.head)
			require.NoError(t, err)
			require.Equal(t, tc.foreclosed, foreclosed)
			require.Len(t, rpc.records, 2)
			require.Equal(t, rpc.consensus, rpc.records[0].address)
			require.Equal(t, linkSelector, rpc.records[0].input)
			require.Equal(t, app, rpc.records[1].address)
			require.Equal(t, stateSelector, rpc.records[1].input)
			for _, record := range rpc.records {
				require.True(t, record.block.RequireCanonical)
				require.Equal(t, &rpc.head.Hash, record.block.BlockHash)
				require.Nil(t, record.block.BlockNumber)
			}
		})
	}
}

func TestDaveApplicationForeclosureRequiresRegisteredLinkAndHash(t *testing.T) {
	adapter, rpc := newDeploymentViewRPC(t, nil, 0)
	app, other := common.HexToAddress("0x123"), common.HexToAddress("0x456")
	selector := testDeploymentSelector("getApplicationContract()")
	rpc.overrides[testDeploymentRequest(rpc.consensus, selector)] = deploymentRPCReply{data: testDeploymentAddress(other)}

	foreclosed, err := adapter.IsApplicationForeclosed(t.Context(), app, txsender.BlockRef{Number: rpc.head.Number})
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.False(t, foreclosed)
	require.Empty(t, rpc.records)

	foreclosed, err = adapter.IsApplicationForeclosed(t.Context(), app, rpc.head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.False(t, foreclosed)
	require.Len(t, rpc.records, 1)
	require.Equal(t, rpc.consensus, rpc.records[0].address)
	require.Equal(t, selector, rpc.records[0].input)
}
