//go:build !race

// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package validator

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/merkle/merkletest"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestValidatorTickPublishesOpaqueFinalBundle(t *testing.T) {
	if testing.Short() {
		t.Skip("streams a full epoch of state hashes")
	}
	const (
		rowCount          = 1 << 24
		epochHeight       = 54
		bundleHeight      = 6
		bundleLeaves      = 1 << bundleHeight
		repeatedEntries   = rowCount - 2
		compressedEntries = (1 << (epochHeight - bundleHeight)) - repeatedEntries - 1
	)
	r, s, app, epoch := newPagedCommitmentFixture(t, rowCount, rowCount)
	s.pristinePostContext = merkle.CreatePostContext()
	s.pristineRootHash = s.pristinePostContext[merkle.TREE_DEPTH]
	epoch.TxBufferDataBlock = &s.pristineRootHash

	prefixLeaf := common.Hash{0x51}
	repeatedLeaf := common.Hash{0x52}
	bundle := []merkletest.Run{{Hash: common.Hash{0x53}, Count: bundleLeaves - 1}, {Hash: *epoch.MachineHash, Count: 1}}
	prefixRoot := merkletest.Root([]merkletest.Run{{Hash: prefixLeaf, Count: bundleLeaves}}, bundleHeight)
	repeatedRoot := merkletest.Root([]merkletest.Run{{Hash: repeatedLeaf, Count: bundleLeaves}}, bundleHeight)
	bundleRoot := merkletest.Root(bundle, bundleHeight)
	_, bundleSiblings := merkletest.LastProof(bundle, bundleHeight)
	lastInput := &model.Input{
		Index:                    epoch.InputIndexUpperBound - 1,
		MachineHash:              epoch.MachineHash,
		TxBufferDataBlock:        epoch.TxBufferDataBlock,
		FinalBundleSiblingHashes: new([bundleHeight]common.Hash),
	}
	copy(lastInput.FinalBundleSiblingHashes[:], bundleSiblings)

	wantRuns := append([]merkletest.Run{
		{Hash: prefixLeaf, Count: compressedEntries * bundleLeaves},
		{Hash: repeatedLeaf, Count: repeatedEntries * bundleLeaves},
	}, bundle...)
	wantRoot := merkletest.Root(wantRuns, epochHeight)
	_, wantSiblings := merkletest.LastProof(wantRuns, epochHeight)

	// The first row compresses the early inputs and one entry of the last
	// input. The remaining rows each contribute one height-six bundle.
	var rowsRead uint64
	r.pageFn = func(_ context.Context, after *uint64, limit uint64) ([]model.EpochStateHash, error) {
		var start uint64
		if after != nil {
			start = *after + 1
		}
		require.Equal(t, rowsRead, start)
		page := make([]model.EpochStateHash, min(limit, rowCount-start))
		for i := range page {
			index := start + uint64(i)
			row := model.EpochStateHash{Index: index, InputIndex: lastInput.Index, MachineHash: repeatedRoot, Repetitions: 1}
			switch index {
			case 0:
				row.InputIndex = epoch.InputIndexLowerBound
				row.MachineHash = prefixRoot
				row.Repetitions = compressedEntries
			case rowCount - 1:
				row.MachineHash = bundleRoot
			}
			page[i] = row
		}
		rowsRead += uint64(len(page))
		return page, nil
	}

	address := app.IApplicationAddress.Hex()
	r.On("ListApplications", mock.Anything, enabledApplicationsFilter(), repository.Pagination{}, false).
		Return([]*model.Application{app}, uint64(1), nil).Once()
	r.On("ListEpochs", mock.Anything, address, mock.Anything, repository.Pagination{}, false).
		Return([]*model.Epoch{epoch}, uint64(1), nil).Once()
	expectEpochOutputs(r.Mockrepo, app, epoch, nil)
	r.On("GetLastInput", mock.Anything, address, epoch.Index).Return(lastInput, nil).Once()
	r.On("GetEpochByVirtualIndex", mock.Anything, address, epoch.VirtualIndex-1).
		Return(&model.Epoch{TxBufferDataBlock: &s.pristineRootHash, CalculatedOutputsRoot: &s.pristineRootHash}, nil).Once()
	r.On("StoreClaimAndProofs", mock.Anything, epoch, mock.Anything).Return(nil).Once().Run(func(args mock.Arguments) {
		stored := args.Get(1).(*model.Epoch)
		require.Equal(t, &wantRoot, stored.Commitment)
		require.Equal(t, wantSiblings, stored.CommitmentProof)
	})
	allowCommitmentFailureReport(r.Mockrepo, app)

	_, err := s.Tick(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
	require.Equal(t, uint64(rowCount), rowsRead)
	require.Equal(t, int((rowCount+stateHashPageSize-1)/stateHashPageSize), r.pageCalls)
	r.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	r.AssertExpectations(t)
}
