// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import (
	"encoding/binary"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestEpochOutputsRootPresenceAndComparison(t *testing.T) {
	zero := common.Hash{}
	other := common.HexToHash("0xcafe")
	var yieldFlag, acceptedHeader, shortHeader, autoHeader common.Hash
	yieldFlag[15] = 1
	binary.LittleEndian.PutUint64(acceptedHeader[16:], 0x0201000100000020)
	binary.LittleEndian.PutUint64(shortHeader[16:], 0x020100010000001f)
	binary.LittleEndian.PutUint64(autoHeader[16:], 0x0200000100000020)
	for _, test := range []struct {
		name       string
		declared   *common.Hash
		calculated *common.Hash
		iflags     *common.Hash
		tohost     *common.Hash
		settles    bool
		matching   bool
		cause      string
	}{
		{name: "neither present"},
		{name: "declared absent", calculated: &zero, iflags: &yieldFlag, tohost: &acceptedHeader, settles: true},
		{name: "calculated absent", declared: &zero, iflags: &yieldFlag, tohost: &acceptedHeader, settles: true},
		{
			name: "present zero roots", declared: &zero, calculated: &zero, iflags: &yieldFlag, tohost: &acceptedHeader,
			settles: true, matching: true,
		},
		{
			name: "matching roots", declared: &other, calculated: &other, iflags: &yieldFlag, tohost: &acceptedHeader,
			settles: true, matching: true,
		},
		{
			name: "unequal roots", declared: &other, calculated: &zero, iflags: &yieldFlag, tohost: &acceptedHeader,
			settles: true, cause: "value",
		},
		{
			name: "matching roots with wrong length", declared: &other, calculated: &other, iflags: &yieldFlag, tohost: &shortHeader,
			settles: true, cause: "length",
		},
		{
			name: "wrong length takes precedence", declared: &other, calculated: &zero, iflags: &yieldFlag, tohost: &shortHeader,
			settles: true, cause: "length",
		},
		{name: "automatic yield", declared: &zero, calculated: &zero, iflags: &yieldFlag, tohost: &autoHeader},
		{name: "stale accepted header", declared: &zero, calculated: &zero, iflags: &zero, tohost: &acceptedHeader},
		{name: "undefined header", declared: &zero, calculated: &zero, iflags: &yieldFlag},
	} {
		t.Run(test.name, func(t *testing.T) {
			epoch := &Epoch{
				TxBufferDataBlock: test.declared, CalculatedOutputsRoot: test.calculated,
				IflagsYDataBlock: test.iflags, HtifTohostDataBlock: test.tohost,
			}
			require.Equal(t, test.settles, epoch.Settles())
			require.Equal(t, test.matching, epoch.HasMatchingOutputsRoot())
			require.Equal(t, test.cause, epoch.InvalidOutputsRootCause())
			require.Equal(t, test.cause != "", epoch.HasInvalidOutputsRoot())
			encoded, err := json.Marshal(epoch)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &fields))
			require.Contains(t, fields, "invalid_outputs_root")
			expected := "null"
			if test.cause != "" {
				expected = strconv.Quote(test.cause)
			}
			require.JSONEq(t, expected, string(fields["invalid_outputs_root"]))
		})
	}
}

func TestEpochJSONPreservesAbsentCalculatedOutputsRoot(t *testing.T) {
	original := Epoch{}
	encoded, err := json.Marshal(&original)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.Contains(t, fields, "calculated_outputs_root")
	require.JSONEq(t, "null", string(fields["calculated_outputs_root"]))
	var decoded Epoch
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Nil(t, decoded.CalculatedOutputsRoot)
	require.False(t, decoded.HasMatchingOutputsRoot())
	require.False(t, decoded.HasInvalidOutputsRoot())
}
