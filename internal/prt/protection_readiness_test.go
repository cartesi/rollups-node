// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestProtectionLocallyReadyRequiresCompactProof(t *testing.T) {
	hash := common.HexToHash("0x1234")
	listed := model.Epoch{
		Status:                model.EpochStatus_ClaimComputed,
		Commitment:            &hash,
		MachineHash:           &hash,
		TxBufferDataBlock:     &hash,
		CalculatedOutputsRoot: &hash,
		IflagsYDataBlock:      &hash,
		HtifTohostDataBlock:   &hash,
	}
	require.True(t, protectionLocallyReady(&listed))
	uncomputed := listed
	uncomputed.Status = model.EpochStatus_InputsProcessed
	require.False(t, protectionLocallyReady(&uncomputed))
	for _, status := range []model.EpochStatus{
		model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted, model.EpochStatus_ClaimWon, model.EpochStatus_ClaimStaged,
	} {
		t.Run(status.String(), func(t *testing.T) {
			for _, submission := range []*uint64{nil, new(uint64(25))} {
				epoch := listed
				epoch.Status, epoch.SubmittedAtBlock = status, submission
				require.True(t, protectionLocallyReady(&epoch))
				epoch.IflagsYDataBlock = nil
				require.False(t, protectionLocallyReady(&epoch), "missing iflags leaf with submission %v", submission)
				epoch.IflagsYDataBlock, epoch.HtifTohostDataBlock = &hash, nil
				require.False(t, protectionLocallyReady(&epoch), "missing tohost leaf with submission %v", submission)
			}
		})
	}
}
