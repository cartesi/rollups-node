// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

func TestDeploymentMissingIdentityCreatesNoVerification(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.repo.measuredIdentity = nil
	f.repo.deploymentWrite = func(context.Context, repository.DisputeDeploymentVerification) error {
		t.Fatal("missing Advancer measurement must not create a verification")
		return nil
	}
	state, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentNone, state.State)
	require.Nil(t, state.Admission)
	require.True(t, state.Evidence.Alpha6Shape, "independent raw reads retain the verified ABI shape")
}
