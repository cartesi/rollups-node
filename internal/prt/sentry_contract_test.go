// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestSentryContractReadsFullSlotAtExactBlock(t *testing.T) {
	adapter, rpc := newDeploymentViewRPC(t, nil, 0)
	signer := common.HexToAddress("0x780")
	manager := common.HexToAddress("0x910")
	slot := common.HexToHash("0x100000000000000001")
	idInput := append(testDeploymentSelector("getSentryId(address)"), testDeploymentAddress(signer)...)
	claimedInput := append(testDeploymentSelector("hasSentryClaimedInEpoch(uint256,uint256)"), testDeploymentWords(21)...)
	claimedInput = append(claimedInput, slot[:]...)
	countInput := testDeploymentSelector("getNumberOfSentries()")
	managerInput := testDeploymentSelector("getSentryManager()")
	periodInput := testDeploymentSelector("getClaimStagingPeriod()")
	for _, view := range []struct {
		input, result []byte
	}{
		{idInput, slot[:]},
		{claimedInput, testDeploymentWords(1)},
		{countInput, testDeploymentWords(42)},
		{managerInput, testDeploymentAddress(manager)},
		{periodInput, testDeploymentWords(32)},
	} {
		rpc.overrides[testDeploymentRequest(rpc.consensus, view.input)] = deploymentRPCReply{data: view.result}
	}

	id, err := adapter.SentryID(t.Context(), signer, rpc.head)
	require.NoError(t, err)
	require.Equal(t, slot.Big(), id)
	claimed, err := adapter.SentryClaimed(t.Context(), 21, id, rpc.head)
	require.NoError(t, err)
	require.True(t, claimed)
	count, gotManager, err := adapter.SentryRoster(t.Context(), rpc.head)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(42), count)
	require.Equal(t, manager, gotManager)
	period, err := adapter.ClaimStagingPeriod(t.Context(), rpc.head)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(32), period)

	inputs := [][]byte{idInput, claimedInput, countInput, managerInput, periodInput}
	require.Len(t, rpc.records, len(inputs))
	for i, input := range inputs {
		require.Equal(t, rpc.consensus, rpc.records[i].address)
		require.Equal(t, input, rpc.records[i].input)
		require.Equal(t, &rpc.head.Hash, rpc.records[i].block.BlockHash)
		require.True(t, rpc.records[i].block.RequireCanonical)
		require.Nil(t, rpc.records[i].block.BlockNumber)
	}
}

func TestSentryContractRejectsUnpinnedReads(t *testing.T) {
	adapter, rpc := newDeploymentViewRPC(t, nil, 0)
	head := txsender.BlockRef{Number: rpc.head.Number}
	signer := common.HexToAddress("0x780")
	id, err := adapter.SentryID(t.Context(), signer, head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Nil(t, id)
	_, err = adapter.SentryClaimed(t.Context(), 21, big.NewInt(1), head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	_, _, err = adapter.SentryRoster(t.Context(), head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	_, err = adapter.ClaimStagingPeriod(t.Context(), head)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Empty(t, rpc.records)
}

func TestSentryContractDistinguishesUnknownRoleFromNonmember(t *testing.T) {
	adapter, rpc := newDeploymentViewRPC(t, nil, 0)
	signer := common.HexToAddress("0x780")
	input := append(testDeploymentSelector("getSentryId(address)"), testDeploymentAddress(signer)...)
	key := testDeploymentRequest(rpc.consensus, input)
	rpc.overrides[key] = deploymentRPCReply{err: errors.New("role read unavailable")}

	id, err := adapter.SentryID(t.Context(), signer, rpc.head)
	require.ErrorContains(t, err, "role read unavailable")
	require.Nil(t, id)

	rpc.overrides[key] = deploymentRPCReply{data: testDeploymentWords(0)}
	id, err = adapter.SentryID(t.Context(), signer, rpc.head)
	require.NoError(t, err)
	require.NotNil(t, id)
	require.Zero(t, id.Sign())
}

func TestPackSentryClaimUsesExactEpochAndMachineHash(t *testing.T) {
	machineHash := common.HexToHash("0x010203")
	data, err := packSentryClaim(math.MaxUint64, machineHash)
	require.NoError(t, err)
	expected := append(testDeploymentSelector("submitSentryClaim(uint256,bytes32)"), testDeploymentWords(math.MaxUint64)...)
	expected = append(expected, machineHash[:]...)
	require.Equal(t, expected, data)
}
