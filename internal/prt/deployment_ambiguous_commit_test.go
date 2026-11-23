// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/stretchr/testify/require"
)

func TestDeploymentAmbiguousCommitKeepsClosedAdmissionUntilRechecked(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID+1, 22000)
	uncertain := errors.New("verification commit response lost")
	write := 0
	f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
		write++
		require.Equal(t, model.VerificationMismatch, req.Result)
		require.Equal(t, new("marchid"), req.Cause)
		require.EqualValues(t, 100, req.Block)
		require.Equal(t, deploymentNone, f.s.deployments.capture(deploymentIdentity(f.app)).snapshot.State)
		if write == 1 {
			return uncertain
		}
		return nil
	}
	first, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.ErrorIs(t, err, uncertain)
	require.Nil(t, first.Admission)
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentGeneration, next.State)
	require.Equal(t, 2, write)
}
