// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestIORPublicationPagesFilterBeforeApplicationAndEpochLimits(t *testing.T) {
	for _, status := range []model.EpochStatus{model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted,
		model.EpochStatus_ClaimStaged} {
		t.Run(status.String(), func(t *testing.T) {
			r := newEpochPublicationRepository(t).(*PostgresRepository)
			blocked, _ := seedProblemEpochs(t, r)
			blockedEpochs := []*model.Epoch{storeTestIORClaim(t, r, blocked, 0), storeTestIORClaim(t, r, blocked, 1)}
			app, epochs := seedProblemEpochs(t, r)
			first := storeTestIORClaim(t, r, app, 0)
			require.NoError(t, r.StoreClaimAndProofs(t.Context(), epochs[1], nil))
			query := r.SelectClaimsToSubmitPage
			// Submitted IOR is a defensive consumer fixture; fresh local submission is vetoed.
			for _, item := range []struct {
				app    *model.Application
				epochs []*model.Epoch
			}{
				{blocked, blockedEpochs}, {app, []*model.Epoch{first, epochs[1]}},
			} {
				for _, epoch := range item.epochs {
					if status == model.EpochStatus_ClaimSubmitted || status == model.EpochStatus_ClaimStaged {
						require.NoError(t, r.UpdateEpochWithSubmittedClaim(t.Context(), item.app.ID, epoch.Index, *epoch.TxBufferDataBlock))
					}
					if status == model.EpochStatus_ClaimStaged {
						require.NoError(t, r.UpdateEpochToStaged(t.Context(), item.app.ID, epoch.Index, 100))
					}
				}
			}
			if status == model.EpochStatus_ClaimSubmitted {
				query = r.SelectClaimsToStagePage
			}
			if status == model.EpochStatus_ClaimStaged {
				query = r.SelectClaimsToAcceptPage
			}
			page, err := query(t.Context(), repository.ClaimCursor{PublishableOnly: true}, 2)
			require.NoError(t, err)
			require.Equal(t, app.ID, page.ApplicationID, "an application with only IOR rows must consume no publisher turn")
			require.Len(t, page.Work, 1)
			require.Equal(t, uint64(1), page.Work[0].Epoch.Index, "the older IOR must not consume the epoch window")
			require.True(t, page.Work[0].Epoch.HasMatchingOutputsRoot())
			observed, err := query(t.Context(), repository.ClaimCursor{AfterApplicationID: blocked.ID}, 2)
			require.NoError(t, err)
			require.Equal(t, app.ID, observed.ApplicationID)
			require.Len(t, observed.Work, 2)
			require.True(t, observed.Work[0].Epoch.HasInvalidOutputsRoot(), "observation keeps the IOR source")
			require.True(t, observed.Work[1].Epoch.HasMatchingOutputsRoot())
		})
	}
}

func TestEpochOutputsRootCertificateMatchesQueries(t *testing.T) {
	const lengthCause = "length"
	ctx := t.Context()
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().Create(ctx, t, r)

	accepted := [8]byte{32, 0, 0, 0, 1, 0, 1, 2}
	short := [8]byte{31, 0, 0, 0, 1, 0, 1, 2}
	zero := common.Hash{}
	other := common.Hash{1}
	cases := []struct {
		name       string
		iflags     byte
		tohost     [8]byte
		calculated *common.Hash
		matching   bool
		cause      string
	}{
		{name: "wrong length, matching roots", iflags: 1, tohost: short, calculated: &zero, cause: lengthCause},
		{name: "valid zero roots", iflags: 1, tohost: accepted, calculated: &zero, matching: true},
		{name: "missing calculation", iflags: 1, tohost: accepted},
		{name: "wrong length pending calculation", iflags: 1, tohost: short},
		{name: "wrong value", iflags: 1, tohost: accepted, calculated: &other, cause: "value"},
		{name: "wrong length and value", iflags: 1, tohost: short, calculated: &other, cause: lengthCause},
		{name: "wrong high byte of length", iflags: 1, tohost: [8]byte{32, 0, 1, 0, 1, 0, 1, 2},
			calculated: &zero, cause: lengthCause},
		{name: "stopped with stale accepted tohost", tohost: accepted, calculated: &zero},
		{name: "stopped with stale unequal root", tohost: accepted, calculated: &other},
		{name: "manual exception", iflags: 1, tohost: [8]byte{32, 0, 0, 0, 4, 0, 1, 2}, calculated: &other},
		{name: "wrong high byte of reason", iflags: 1, tohost: [8]byte{32, 0, 0, 0, 1, 1, 1, 2}, calculated: &other},
		{name: "automatic command", iflags: 1, tohost: [8]byte{32, 0, 0, 0, 1, 0, 0, 2}, calculated: &other},
		{name: "wrong device", iflags: 1, tohost: [8]byte{32, 0, 0, 0, 1, 0, 1, 1}, calculated: &other},
		{name: "wrong command, matching roots", iflags: 1, tohost: [8]byte{32, 0, 0, 0, 1, 0, 2, 2}, calculated: &zero},
		{name: "valid later epoch", iflags: 128, tohost: accepted, calculated: &zero, matching: true},
	}
	rows := make(map[*model.Epoch][]*model.Input, len(cases))
	epochs := make([]*model.Epoch, len(cases))
	for i := range cases {
		index := uint64(i)
		epochs[i] = repotest.NewEpochBuilder(app.ID).WithIndex(index).WithStatus(model.EpochStatus_Closed).
			WithBlocks(index*10, index*10+9).WithInputBounds(index, index+1).Build()
		rows[epochs[i]] = []*model.Input{
			repotest.NewInputBuilder().WithIndex(index).WithBlockNumber(index*10 + 5).Build(),
		}
	}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app.Name, rows, uint64(len(epochs))*10))
	for i, test := range cases {
		epoch := epochs[i]
		proof := repotest.DummyStateProof()
		proof.TxBufferDataBlock = zero
		// Only bytes 8 to 15 belong to iflags_Y. A high byte alone is sufficient.
		proof.IflagsYDataBlock = common.Hash{7: 1, 15: test.iflags, 16: 1}
		proof.HtifTohostDataBlock = common.Hash{15: 0xff, 24: 0xff}
		copy(proof.HtifTohostDataBlock[16:24], test.tohost[:])
		require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
			EpochIndex: epoch.Index, InputIndex: epoch.Index, Status: model.InputCompletionStatus_Accepted, StateProof: *proof,
		}), test.name)
		require.NoError(t, r.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof,
			repotest.SnapshotBoundary(epoch.InputIndexUpperBound)), test.name)
		if test.calculated != nil {
			epoch.CalculatedOutputsRoot = test.calculated
			require.NoError(t, r.StoreClaimAndProofs(ctx, epoch, nil), test.name)
		}
	}

	all, total, err := r.ListEpochs(ctx, app.Name, repository.EpochFilter{}, repository.Pagination{}, false)
	require.NoError(t, err)
	require.EqualValues(t, len(cases), total)
	require.Len(t, all, len(cases))
	var wantPublish, wantInvalid []uint64
	for i, test := range cases {
		epoch := all[i]
		require.Equal(t, uint64(i), epoch.Index)
		require.Equal(t, test.calculated, epoch.CalculatedOutputsRoot, test.name)
		require.Equal(t, test.matching, epoch.HasMatchingOutputsRoot(), test.name)
		require.Equal(t, test.cause != "", epoch.HasInvalidOutputsRoot(), test.name)
		require.Equal(t, test.cause, epoch.InvalidOutputsRootCause(), test.name)
		if test.matching {
			wantPublish = append(wantPublish, epoch.Index)
		}
		if test.cause != "" {
			wantInvalid = append(wantInvalid, epoch.Index)
		}
	}

	page, err := r.SelectClaimsToSubmitPage(ctx, repository.ClaimCursor{PublishableOnly: true}, uint64(len(cases)))
	require.NoError(t, err)
	published := make([]uint64, 0, len(page.Work))
	for _, work := range page.Work {
		published = append(published, work.Epoch.Index)
	}
	require.Equal(t, wantPublish, published)

	checkInvalid := func() {
		t.Helper()
		rows, total, err := r.ListEpochs(ctx, app.Name, repository.EpochFilter{InvalidOutputsRoot: true},
			repository.Pagination{}, false)
		require.NoError(t, err)
		require.EqualValues(t, len(wantInvalid), total)
		invalid := make([]uint64, 0, len(rows))
		for _, epoch := range rows {
			invalid = append(invalid, epoch.Index)
		}
		require.Equal(t, wantInvalid, invalid)
	}
	checkInvalid()
	// The chain can accept a wrong length. The local verdict remains visible.
	require.NoError(t, r.UpdateEpochWithAcceptedClaim(ctx, app.ID, wantInvalid[0], nil))
	checkInvalid()
}
