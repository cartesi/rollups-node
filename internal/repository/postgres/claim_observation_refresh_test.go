// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

func TestEpochStageRefreshRemainsScopedToApplicationAndConsensus(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app, staged := stagedClaimFixture(t, r, model.Consensus_Quorum)
	prt, prtEpoch := seedEpochPublication(t, r)
	fact := replaceStageFixture(staged, 12)
	require.NoError(t, r.SaveNodeConfigRaw(t.Context(), "claimer", []byte("{\"DefaultBlock\":\"SAFE\"}")))
	require.ErrorIs(t, r.RefreshEpochStage(t.Context(), prt.ID, prtEpoch.Index, fact), repository.ErrNoUpdate)
	require.ErrorIs(t, r.RefreshEpochStage(t.Context(), app.ID, staged.Index+1, fact), repository.ErrNoUpdate)
	require.ErrorIs(t, r.RefreshEpochStage(t.Context(), -1, staged.Index, fact), repository.ErrNoUpdate)
	unchanged, err := r.GetEpoch(t.Context(), app.Name, staged.Index)
	require.NoError(t, err)
	require.Equal(t, staged, unchanged)
	require.Equal(t, model.Consensus_PRT, prt.ConsensusType)
}
