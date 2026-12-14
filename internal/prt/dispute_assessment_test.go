// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

// A defense plan takes the tournament factory and the budget rows from the
// capture of the deployment assessment that its completion read was checked
// against. The completion gate checks the revision of that capture after the
// read, so a publication during the read refuses the plan. The publication
// repeats the current assessment: only the revision changes.
func TestDisputeDefenseRefusesAssessmentPublishedDuringItsCompletionRead(t *testing.T) {
	t.Parallel()
	const (
		none       = "no publication"
		duringRead = "publication during the completion read"
	)
	for _, publication := range []string{none, duringRead} {
		t.Run(publication, func(t *testing.T) {
			t.Parallel()
			f := newTimeoutDefense(t)
			key := deploymentIdentity(f.app)
			f.repo.deploymentCompletion = func(ctx context.Context, identity repository.DeploymentIdentity, index uint64) (
				*repository.DeploymentCompletionState, error,
			) {
				completion, err := f.repo.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), index)
				if publication == duringRead {
					f.d.deployments.publish(key, f.d.deployments.capture(key).snapshot)
				}
				return f.repo.deploymentView(completion), err
			}

			calls, err := f.d.disputeCalls(t.Context(), f.app, f.block, f.block, nil)
			if publication == none {
				require.NoError(t, err)
				f.requireTimeoutClaim(t, calls)
				return
			}
			var refusal *model.DeploymentRefusal
			require.ErrorAs(t, err, &refusal, "the completion gate refuses its changed capture")
			require.Empty(t, calls)
		})
	}
}
