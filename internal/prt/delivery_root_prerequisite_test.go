// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeliveryRootActionsUseSealWithoutWaitingForProjection(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f := newDeliveryFixture(t)
			f.epoch.LastBlock = 100
			view := resultTestSnapshot(f.epoch, kind == acceptTournament)
			view.stage.IsFinished = kind != joinTournament
			view.accept.IsClaimStagingPeriodOver = true
			f.snapshot(view)
			if kind == joinTournament {
				deliveryJoinAdapter(f, f.epoch, 40)
			}

			for _, cursor := range []uint64{0, 110, 120} {
				t.Run(fmt.Sprint(cursor), func(t *testing.T) {
					f.repo.publishedRoots = nil
					if cursor != 0 {
						f.repo.publishRoot(f.app, f.epoch, cursor)
					}
					facts := observerFacts(100)
					call, err := f.d.planAction(t.Context(), f.app, kind, f.block, facts)
					require.NoError(t, err)
					require.NotNil(t, call)
					retained, err := f.d.planEpochAction(t.Context(), f.app, kind, f.block, facts, &call.Key)
					require.NoError(t, err)
					require.NotNil(t, retained)
					require.Equal(t, call.Key, retained.Key)
				})
			}
		})
	}
}
