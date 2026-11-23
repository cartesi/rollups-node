// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDeploymentPublicationChangeDuringCompletionBlocksUsefulAction(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	f.repo.deploymentCompletion = func(ctx context.Context, identity repository.DeploymentIdentity, index uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		completion, err := f.repo.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), index)
		require.NoError(t, err)
		setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentNone)
		return f.repo.deploymentView(completion), nil
	}
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, eligibility)
}
func TestDeploymentChangeDuringProtocolReadsBlocksUsefulAction(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	for _, expected := range f.consensus.ExpectedCalls {
		if expected.Method == "GetCurrentSealedEpoch" {
			expected.Run(func(mock.Arguments) {
				f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID+1, 22000)
			})
		}
	}
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, eligibility)
}
