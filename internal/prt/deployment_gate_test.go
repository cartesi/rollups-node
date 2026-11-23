// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/require"
)

func TestDeploymentGateKeepsPatchOnlyChangeEligible(t *testing.T) {
	f, action, _ := preparePRTAction(t, joinTournament)
	f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID, 22009)
	eligibility, err := f.d.Recheck(t.Context(), f.block, action.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, eligibility)
}

func TestDeploymentGateRequiresBothProcessAndDatabaseEvidence(t *testing.T) {
	for _, missing := range []string{"process", "record"} {
		t.Run(missing, func(t *testing.T) {
			f, action, _ := preparePRTAction(t, stageTournament)
			if missing == "process" {
				f.d.deployments.removeInactive(nil)
			} else {
				delete(f.repo.verificationRows, f.app.ID)
			}
			_, err := f.d.checkDeploymentAction(t.Context(), f.app, action.Key.Epoch, stageTournament, f.block)
			var refusal *model.DeploymentRefusal
			require.ErrorAs(t, err, &refusal)
			require.False(t, refusal.Conclusive)
		})
	}
}

func TestDeploymentCompletionDoesNotRetryUnexpectedRepositoryErrors(t *testing.T) {
	f, action, _ := preparePRTAction(t, stageTournament)
	cause := errors.New("completion query failed")
	reads := 0
	f.repo.deploymentCompletion = func(context.Context, repository.DeploymentIdentity, uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		reads++
		return nil, cause
	}
	_, err := f.d.deploymentCompletion(t.Context(), f.app, action.Key.Epoch, stageTournament)
	require.ErrorIs(t, err, cause)
	require.Equal(t, 1, reads)
}

func TestDeploymentGateRequiresFreshMajorAndMinorRelease(t *testing.T) {
	for _, version := range []model.EmulatorVersion{23000, 1022000} {
		t.Run(version.String(), func(t *testing.T) {
			f, action, _ := preparePRTAction(t, joinTournament)
			f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID, version)
			_, err := f.d.checkDeploymentAction(t.Context(), f.app, action.Key.Epoch, joinTournament, f.block)
			var refusal *model.DeploymentRefusal
			require.ErrorAs(t, err, &refusal)
			require.False(t, refusal.Conclusive)
			require.True(t, f.d.deployments.capture(deploymentIdentity(f.app)).snapshot.Recheck)
		})
	}
}

func TestCandidateInventoryDistinguishesConclusiveAndUnresolvedJoin(t *testing.T) {
	for _, state := range []deploymentState{deploymentGeneration, deploymentNone} {
		t.Run(string(state), func(t *testing.T) {
			f := newDeliveryFixture(t)
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			calls, unresolved, err := f.d.candidates(t.Context(), f.block, observerFacts(100))
			require.NoError(t, err)
			require.Empty(t, calls)
			require.Equal(t, state == deploymentNone, unresolved)
		})
	}
}
