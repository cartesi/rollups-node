// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestUnsupportedTableWithholdsFreshAndHeldSentryDeclaration(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx, facts := t.Context(), f.chainRef(100)
	ready, err := f.d.planSentryDeclaration(ctx, f.app, f.block, facts, nil)
	require.NoError(t, err)
	require.NotNil(t, ready.call, ready.reason)
	require.Equal(t, sentryClaim, ready.call.Key.Kind)
	dave.roleHeads = nil

	setUnsupportedTableVerification(f)
	fresh, err := f.d.planSentryDeclaration(ctx, f.app, f.block, facts, nil)
	require.NoError(t, err)
	require.Nil(t, fresh.call)
	require.Equal(t, sentryDeploymentRefused, fresh.reason)
	require.Empty(t, dave.roleHeads, "the fresh request stops at the deployment gate")

	adapter, err := f.factory.CreateTournamentAdapter(*f.epoch.TournamentAddress)
	require.NoError(t, err)
	root, ok := adapter.(*tournamentAdapterMock)
	require.True(t, ok, "the fixture must use the same root adapter for both plans")
	root.Calls = nil

	held, err := f.d.planSentryDeclaration(ctx, f.app, f.block, facts, &ready.call.Key)
	require.NoError(t, err)
	require.Nil(t, held.call)
	require.Equal(t, sentryDeploymentRefused, held.reason)
	root.AssertNotCalled(t, "Descriptor", mock.Anything)

	pass := &deliveryPass{delivery: f.d}
	eligibility, err := pass.recheckSentryForTest(ctx, f.block, ready.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, eligibility, "a refusal withholds a repost without proving the vote obsolete")
	require.Empty(t, f.backend.published)
}

func TestUnsupportedTableWithholdsBondRecovery(t *testing.T) {
	f := newRecoveryPortFixture(t)
	ready, err := f.plan(t.Context())
	require.NoError(t, err)
	require.NotNil(t, ready)
	require.Equal(t, recoverBond, ready.Key.Kind)

	setUnsupportedTableVerification(f.deliveryFixture)
	refused, err := f.plan(t.Context())
	var mismatch *model.DeploymentRefusal
	require.ErrorAs(t, err, &mismatch)
	require.True(t, mismatch.Conclusive)
	require.Contains(t, mismatch.Cause, string(deploymentCauseUnsupportedTable))
	require.Nil(t, refused)

	refused, err = f.d.childRecoveryCall(t.Context(), f.app, f.epoch.Index, common.Address{0xca}, f.block, f.chainRef(100), false)
	require.ErrorAs(t, err, &mismatch)
	require.True(t, mismatch.Conclusive)
	require.Contains(t, mismatch.Cause, string(deploymentCauseUnsupportedTable))
	require.Nil(t, refused)
	require.Empty(t, f.backend.published)
}

func setUnsupportedTableVerification(f *deliveryFixture) {
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentMismatch)
	key := deploymentIdentity(f.app)
	snapshot := f.d.deployments.capture(key).snapshot
	snapshot.Cause = deploymentCauseUnsupportedTable
	snapshot.Evidence.Head = f.chainRef(100)
	snapshot.Evidence.Cause = deploymentCauseUnsupportedTable
	snapshot.Evidence.Count = 3
	snapshot.Evidence.Rows = []DeploymentParameters{
		{Levels: 3, Log2Step: 44, Height: 48},
		{Levels: 3, Log2Step: 27, Height: 17},
		{Levels: 3, Log2Step: 0, Height: 27},
	}
	f.app.Verification.DisputeDeployment.Cause = new(string(snapshot.Cause))
	f.d.deployments.publish(key, snapshot)
}
