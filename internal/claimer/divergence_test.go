// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"

	"github.com/ethereum/go-ethereum/common"

	"github.com/stretchr/testify/require"
)

func TestVerifyClaimOutputsMismatch(t *testing.T) {
	observer, repo, chain, app := observerFixture(t)
	epoch := makeStagedEpoch(app, 3, 43)
	projectAcceptedEpoch(t, observer, repo, chain, app, epoch, true)
}

func TestReconciliationHonorsAtomicVerdictResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		health model.ApplicationStatus
		result repository.EpochClaimResult
	}{
		{name: "only epoch loss added to existing divergence", health: model.ApplicationStatus_Diverged,
			result: repository.EpochClaimResult{Status: model.EpochStatus_ClaimLost, Changed: true}},
		{name: "concurrent ineligible state retains epoch status", health: model.ApplicationStatus_Corrupted,
			result: repository.EpochClaimResult{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			o, repo, _, app := observerFixture(t)
			app.Status, app.Reason = test.health, new("first integrity diagnosis")
			epoch := makeSubmittedEpoch(app, 3)
			foreign := common.HexToHash("0xbad")
			epoch.ChainOutputsRoot = &foreign

			repo.verdict = func(req repository.EpochClaimRequest) (repository.EpochClaimResult, error) {
				require.Equal(t, app.ID, req.ApplicationID)
				require.Equal(t, epoch.Index, req.Index)
				require.EqualValues(t, 50, req.ObservedBlock)
				require.Contains(t, req.Reason, "different on-chain result")
				return test.result, nil
			}
			state := &claimObservation{}
			result, err := o.observeEpoch(t.Context(), app, epoch, state, observerBatch(50).Read.At)

			require.NoError(t, err)
			require.Equal(t, test.result, result)
			require.Equal(t, test.health, app.Status)
			require.Equal(t, new("first integrity diagnosis"), app.Reason)
			require.Equal(t, model.EpochStatus_ClaimSubmitted, epoch.Status)
			require.Zero(t, repo.statusCalls)
		})
	}
}
