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

func TestDeploymentStartupRequiresFreshVerification(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	require.NotNil(t, f.app.Verification.DisputeDeployment)
	cause := errors.New("policy RPC unavailable")
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		return DeploymentEvidence{Head: head}, cause
	}
	state, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.ErrorIs(t, err, cause)
	require.Nil(t, state.Admission)
}

func TestDeploymentObservedDisableRequiresFreshPolicy(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	key := deploymentIdentity(f.app)
	captured := f.s.deployments.capture(key)
	f.s.deployments.removeInactive(nil)
	require.False(t, f.s.deployments.same(key, captured))
	reads := 0
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		reads++
		return compatibleDeploymentEvidence(head), nil
	}
	state, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, state.State)
	require.Equal(t, 1, reads)
}

func TestDeploymentFailedVerificationDoesNotPublishCandidate(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	cause := errors.New("application verification row locked")
	f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
		require.Equal(t, model.VerificationVerified, req.Result)
		require.Nil(t, req.Cause)
		require.Equal(t, testedMachineIdentityJSON, []byte(req.MachineIdentity))
		return cause
	}
	state, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.ErrorIs(t, err, cause)
	require.Equal(t, deploymentNone, state.State)
	require.Nil(t, f.s.deployments.capture(deploymentIdentity(f.app)).snapshot.Admission)
}

func TestDeploymentMissingVerificationRefreshesExistingAssessment(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.app.Verification.DisputeDeployment = nil
	delete(f.repo.verificationRows, f.app.ID)
	state, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, state.State)
	require.Equal(t, model.VerificationVerified, f.repo.verificationRows[f.app.ID].Result)
}
