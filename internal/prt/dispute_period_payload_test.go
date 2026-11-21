// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"encoding/binary"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestOpenedDisputePeriodAuthenticatesTheWholePayload(t *testing.T) {
	left, right := common.Hash{1}, common.Hash{2}
	at := uint64(periodSamples / 2)
	runs := disputeHashRuns{{hash: left, end: at}, {hash: right, end: periodSamples}}
	a := model.RepeatedStateHashRoot(left, disputePeriodHeight-1)
	b := model.RepeatedStateHashRoot(right, disputePeriodHeight-1)
	root := crypto.Keccak256Hash(a[:], b[:])
	payload, err := encodeDisputePeriod(runs)
	require.NoError(t, err)
	require.Equal(t, uint32(periodRuns), binary.BigEndian.Uint32(payload[4:8]))
	got, err := decodeDisputePeriod(t.Context(), payload, root)
	require.NoError(t, err)
	require.Equal(t, runs, got)
	payload[len(payload)-1] ^= 1 // The other half fails even if the move needs only the first half.
	_, err = decodeDisputePeriod(t.Context(), payload, root)
	require.ErrorContains(t, err, "folds to")
}
