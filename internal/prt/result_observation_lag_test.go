// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestResultPublicationMakesProgressWithContinuousObserverLag(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	// Keep observing the submitter's own pending bond while this test advances heads.
	f.s.submissionEnabled = true
	f.s.txOptsFactory = ethutil.NewStaticTransactOptsFactory(&bind.TransactOpts{From: common.HexToAddress("0x777")})
	epoch := checkpointEpoch(0, "0x100")
	tournament := resultBoundaryTournament(f, epoch, *epoch.Commitment)
	var logs bytes.Buffer
	f.s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	epoch.HtifTohostDataBlock[16] = 31
	// The commitment of the node won the root, but the policy view has no join
	// locator: the first pass checks for a late root join.
	expectJoinedAtLatest(t, f.repo, f.factory, f.client, f.app, epoch, 120)

	for _, published := range []uint64{99, 100, 101} {
		configured := published + 1
		f.app.LastEpochCheckBlock = published
		f.expectResultBoundaryWindow(epoch, tournament, published)
		staged := published >= 100
		snapshot := resultTestSnapshot(epoch, staged)
		if staged {
			snapshot.sealed.StagingBlockNumber = 100
		} else {
			snapshot.stage.IsFinished = false
			snapshot.stage.WinnerCommitment = common.Hash{}
			snapshot.stage.WinnerPostEpochMachineStateHash = common.Hash{}
		}
		// Bind every result read to the block that was actually published. A
		// read at the moving configured head cannot establish this checkpoint.
		f.expectResultBoundarySnapshot(epoch, snapshot, published)
		expectProtectionReads(t, &f.repo.Mock, f.factory, f.consensus, observerFacts(published), epoch)
		require.NoError(t, f.s.delivery.observeApplication(t.Context(), f.app, observerFacts(published)))
		require.Equal(t, published, f.app.LastTournamentCheckBlock)
		require.Equal(t, published, tournament.Snapshot.AsOfBlock)
		require.Less(t, f.app.LastTournamentCheckBlock, configured, "the observer never catches the configured head")
		require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
		require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
		require.Nil(t, epoch.StagedAtBlock)
		records := prtIORRecords(t, &logs, stagedIORCondition)
		if staged {
			require.Len(t, records, 1)
			require.Equal(t, float64(100), records[0]["observation_block"])
			require.Equal(t, float64(100), records[0]["staged_at_block"])
		} else {
			require.Empty(t, records)
		}
	}
	require.Nil(t, f.s.delivery.sender, "observation never needs a publication owner")
	f.client.AssertNotCalled(t, "BlockNumber", mock.Anything)
	f.repo.AssertNotCalled(t, "UpdateApplicationStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}
