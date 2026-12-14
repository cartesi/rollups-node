// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnsetPRTLayoutRejectsTournamentLevelGeometry(t *testing.T) {
	t.Parallel()
	var layout PRTLayout
	for level := range TournamentLevelCount {
		_, _, err := layout.TournamentLevelGeometry(level)
		require.ErrorContains(t, err, "PRT layout is unset")
		require.False(t, layout.MatchesTournamentLevel(level, 0, 0))
	}
}

func TestRootTreeLayout(t *testing.T) {
	t.Parallel()
	require.Equal(t, uint64(2), TournamentLevelCount)
	for _, test := range []struct {
		step, root, period, bundle uint64
	}{
		{29, 63, 9, 15},
		{30, 62, 10, 14},
		{38, 54, 18, 6},
	} {
		layout, err := NewPRTLayout(test.step)
		require.NoError(t, err)
		require.Equal(t, test.root, layout.RootHeight())
		require.Equal(t, test.period, layout.PeriodLog2())
		require.Equal(t, test.bundle, layout.BundleHeight())
		require.True(t, layout.MatchesTournamentLevel(0, test.step, test.root))
		require.False(t, layout.MatchesTournamentLevel(0, test.step+1, test.root))
		require.True(t, layout.MatchesTournamentLevel(1, 0, test.step))
		require.False(t, layout.MatchesTournamentLevel(1, 0, test.step+1))
		for _, invalid := range []uint64{2, math.MaxUint64} {
			_, _, err := layout.TournamentLevelGeometry(invalid)
			require.Error(t, err)
			require.False(t, layout.MatchesTournamentLevel(invalid, 0, test.step))
		}
	}
	for _, invalid := range []uint64{28, 39, 44} {
		_, err := NewPRTLayout(invalid)
		require.Error(t, err)
	}
	app := Application{Name: "missing", ConsensusType: Consensus_PRT}
	_, err := app.PRTLayout()
	require.ErrorContains(t, err, app.Name)
}
