// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestIORScanMultiBlockAdvanceDetectsInteriorEvent(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream, iorStagedStream} {
		t.Run(phase, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			o, r, _, _ := observerFixture(t)
			o.blockchain = chain
			r.apps = []*model.Application{app}
			r.roots[29] = readyRoots(api.machine, api.roots)
			_, err := o.observe(t.Context(), 100)
			require.NoError(t, err)

			advanceIORHead(chain, api, app, 132)
			covered := uint64(29)
			var interior types.Log
			if phase == iorSubmittedStream {
				covered = 39
				interior = watchLog(api, watchStageTopic, new(big.Int).SetUint64(covered), 102, 0)
				api.logs = append(api.logs, interior)
				api.counterAt = func(block uint64) (*big.Int, *big.Int, error) {
					staged := big.NewInt(1)
					if block >= 102 {
						staged.SetUint64(2)
					}
					return staged, new(big.Int), nil
				}
				api.clock = big.NewInt(102)
			} else {
				interior = watchAcceptedAfterStage(api, 102)
			}
			r.roots[covered] = readyRoots(common.HexToHash("0xa"), api.roots)
			_, err = o.observe(t.Context(), 132)
			require.NoError(t, err)
			require.Equal(t, model.ApplicationStatus_Diverged, app.Status)
			requireIORRange(t, api.filters[len(api.filters)-1], 101, 132)
			require.Len(t, r.facts[app.ID], 2)
			got := r.facts[app.ID][1]
			require.Equal(t, covered, got.WindowEnd)
			if phase == iorSubmittedStream {
				require.Equal(t, claimEvent(&interior), got.Stage)
			} else {
				require.Equal(t, claimEvent(&interior), got.Acceptance)
			}
		})
	}
}

func TestIORScanFailureDoesNotForecloseFromLocalAbsence(t *testing.T) {
	for _, phase := range []string{computedVisibilityPath, iorSubmittedStream} {
		t.Run(phase, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			chain.defaultBlock, app.ForecloseBlock = model.DefaultBlock_Finalized, 80
			if phase == computedVisibilityPath {
				watchAcceptedAfterStage(api, 79)
			}
			failure := errors.New("history incomplete")
			api.getLogs = func(uint64, uint64) ([]types.Log, error) { return nil, failure }
			o, r, _, _ := observerFixture(t)
			o.blockchain, r.apps = chain, []*model.Application{app}
			_, err := o.observe(t.Context(), 100)
			require.NoError(t, err, "a transient observation error is isolated")
			require.Zero(t, r.factCoverage[app.ID])
			require.Zero(t, r.safe[app.ID])
			require.Empty(t, r.facts[app.ID])
			require.Nil(t, o.apps[app.ID].read)
			require.Len(t, r.closureCalls, 1, "the foreclosure probe is harmless without certified coverage")
		})
	}
}

func TestIORScanIdentityChangeRescansBeforeReuse(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	o, r, _, _ := observerFixture(t)
	o.blockchain, r.apps = chain, []*model.Application{app}
	r.roots[29] = readyRoots(api.machine, api.roots)
	_, err := o.observe(t.Context(), 100)
	require.NoError(t, err)
	require.EqualValues(t, 100, r.safe[app.ID])
	require.NotNil(t, o.apps[app.ID].read)

	replacement := *app
	replacement.ID++
	r.apps = []*model.Application{&replacement}
	r.roots[29] = readyRoots(common.HexToHash("0xbad"), api.roots)
	_, err = o.observe(t.Context(), 100)
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Diverged, replacement.Status)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Len(t, api.filters, 2)
	requireIORRange(t, api.filters[1], 1, 100)
	require.Len(t, r.facts[replacement.ID], 1)
}
