// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDeploymentAssessmentUsesMeasuredMachineValues(t *testing.T) {
	for _, test := range []struct {
		name   string
		adjust func(*model.AdvancerMachineIdentity)
		want   deploymentState
		cause  deploymentCause
	}{
		{"matches", func(*model.AdvancerMachineIdentity) {}, deploymentCompatible, deploymentCauseComplete},
		{"missing", func(i *model.AdvancerMachineIdentity) { *i = model.AdvancerMachineIdentity{} },
			deploymentNone, "advancer_identity_unavailable"},
		{"marchid", func(i *model.AdvancerMachineIdentity) { i.MarchID++ }, deploymentGeneration, deploymentCauseMarchID},
		{"uarch", func(i *model.AdvancerMachineIdentity) { i.PristineHash = common.Hash{1} },
			deploymentGeneration, deploymentCausePristine},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := testedMachineIdentity
			test.adjust(&identity)
			state, cause := classifyDeployment(compatibleDeploymentEvidence(observerFacts(100)), identity)
			require.Equal(t, test.want, state)
			require.Equal(t, test.cause, cause)
		})
	}
}

func TestDeploymentAssessmentKeepsNoncanonicalGeometryDistinct(t *testing.T) {
	evidence := compatibleDeploymentEvidence(observerFacts(100))
	evidence.Candidate = deploymentTable
	state, cause := classifyDeployment(evidence, testedMachineIdentity)
	require.Equal(t, deploymentTable, state)
	require.Equal(t, deploymentCauseComplete, cause)
	require.True(t, deploymentAllowsVerdict(state))
	require.Error(t, deploymentRefusal(state, cause, joinTournament))
	require.NoError(t, deploymentRefusal(state, cause, recoverBond))
}

func TestDeploymentAssessmentRejectsOnlyAffirmativeStaticMismatch(t *testing.T) {
	for _, cause := range []deploymentCause{deploymentCauseStaticShape, deploymentCauseCount, deploymentCauseGeometry} {
		evidence := DeploymentEvidence{Head: observerFacts(100), Candidate: deploymentGeneration, Cause: cause}
		state, why := classifyDeployment(evidence, model.AdvancerMachineIdentity{})
		require.Equal(t, deploymentGeneration, state)
		require.Equal(t, cause, why)
	}
	evidence := DeploymentEvidence{Head: observerFacts(100), Candidate: deploymentNone, Cause: deploymentCauseEmpty}
	state, cause := classifyDeployment(evidence, testedMachineIdentity)
	require.Equal(t, deploymentNone, state)
	require.Equal(t, deploymentCauseEmpty, cause)
}

func TestDeploymentRefusalDoesNotDependOnProviderErrorText(t *testing.T) {
	err := deploymentRefusal(deploymentNone, deploymentCauseEmpty, joinTournament)
	var refusal *model.DeploymentRefusal
	require.ErrorAs(t, err, &refusal)
	require.False(t, refusal.Conclusive)
	require.Contains(t, refusal.Cause, string(deploymentCauseEmpty))
}
