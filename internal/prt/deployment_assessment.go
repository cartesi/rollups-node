// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import "github.com/cartesi/rollups-node/internal/model"

// classifyDeployment compares the measured values with one policy observation.
func classifyDeployment(evidence DeploymentEvidence, identity model.AdvancerMachineIdentity) (deploymentState, deploymentCause) {
	if evidence.Candidate == deploymentGeneration {
		return deploymentGeneration, evidence.Cause
	}
	if evidence.Candidate != deploymentCompatible && evidence.Candidate != deploymentTable {
		return deploymentNone, evidence.Cause
	}
	if identity.Validate() != nil {
		return deploymentNone, "advancer_identity_unavailable"
	}
	if identity.MarchID != evidence.MarchID {
		return deploymentGeneration, deploymentCauseMarchID
	}
	if identity.PristineHash != evidence.Pristine {
		return deploymentGeneration, deploymentCausePristine
	}
	return evidence.Candidate, evidence.Cause
}
