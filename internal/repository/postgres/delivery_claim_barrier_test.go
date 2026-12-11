// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

func TestDeliveryClaimSelectorsAreIndependentOfOtherEpochStates(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_Quorum).Create(t.Context(), t, r)
	epochs := seedClaimPageEpochs(t, r, app,
		model.EpochStatus_ClaimStaged, model.EpochStatus_ClaimAccepted, model.EpochStatus_ClaimComputed)
	candidates, _, err := claimPageMaps(r.SelectClaimsToPublishPage)(t.Context(), 0, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(0), candidates[app.ID].Index)
	observed, _, err := claimPageMaps(r.SelectQuorumSubmissionsPage)(t.Context(), 0, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(2), observed[app.ID].Index, "an older staged and later accepted epoch do not hide a missing submission")
	repotest.AdvanceEpochStatus(t.Context(), t, r, app.Name, epochs[0], model.EpochStatus_ClaimAccepted)
	candidates, _, err = claimPageMaps(r.SelectClaimsToPublishPage)(t.Context(), 0, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(2), candidates[app.ID].Index)
	observed, _, err = claimPageMaps(r.SelectQuorumSubmissionsPage)(t.Context(), 0, 16)
	require.NoError(t, err)
	require.Equal(t, uint64(2), observed[app.ID].Index)
}
