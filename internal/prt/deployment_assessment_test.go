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
		{"marchid", func(i *model.AdvancerMachineIdentity) { i.MarchID++ }, deploymentMismatch, deploymentCauseMarchID},
		{"uarch", func(i *model.AdvancerMachineIdentity) { i.PristineHash = common.Hash{1} },
			deploymentMismatch, deploymentCausePristine},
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

func TestDeploymentAssessmentWithholdsAllActionsForUnsupportedTable(t *testing.T) {
	evidence := compatibleDeploymentEvidence(observerFacts(100))
	evidence.Candidate, evidence.Cause = deploymentMismatch, deploymentCauseUnsupportedTable
	state, cause := classifyDeployment(evidence, model.AdvancerMachineIdentity{})
	require.Equal(t, deploymentMismatch, state)
	require.Equal(t, deploymentCauseUnsupportedTable, cause)
	require.False(t, deploymentAllowsVerdict(state))
	assertIncompatibleAction(t, (deploymentSnapshot{State: state, Cause: cause}).actionRefusal())
}

func TestDeploymentAssessmentRejectsOnlyAffirmativeStaticMismatch(t *testing.T) {
	for _, cause := range []deploymentCause{deploymentCauseUnsupportedTable, deploymentCauseMarchID, deploymentCausePristine} {
		evidence := DeploymentEvidence{Head: observerFacts(100), Candidate: deploymentMismatch, Cause: cause}
		state, why := classifyDeployment(evidence, model.AdvancerMachineIdentity{})
		require.Equal(t, deploymentMismatch, state)
		require.Equal(t, cause, why)
	}
	evidence := DeploymentEvidence{Head: observerFacts(100), Candidate: deploymentNone, Cause: deploymentCauseEmpty}
	state, cause := classifyDeployment(evidence, testedMachineIdentity)
	require.Equal(t, deploymentNone, state)
	require.Equal(t, deploymentCauseEmpty, cause)
}

func TestDeploymentRefusalDoesNotDependOnProviderErrorText(t *testing.T) {
	err := deploymentRefusal(deploymentNone, deploymentCauseEmpty)
	var refusal *model.DeploymentRefusal
	require.ErrorAs(t, err, &refusal)
	require.False(t, refusal.Conclusive)
	require.Contains(t, refusal.Cause, string(deploymentCauseEmpty))
}
