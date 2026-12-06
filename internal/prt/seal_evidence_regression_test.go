// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestSealBacklogDoesNotBorrowAnotherRootsAnchor(t *testing.T) {
	for _, test := range []struct {
		name     string
		previous rootSeal
		policy   uint64
	}{
		{
			name:     "grace after replacing an old root",
			previous: rootSeal{root: common.HexToAddress("0x1ff"), firstLatest: new(lateJoinStart - 100)},
			policy:   lateJoinStart + 10,
		},
		{
			name:     "large finality jump while capture is pending",
			previous: rootSeal{root: common.HexToAddress("0x1ff"), firstLatest: new(lateJoinStart - 100)},
			policy:   lateJoinStart + lateJoinBudget + 1,
		},
		{
			name:   "first root after deployment becomes visible",
			policy: lateJoinStart + lateJoinBudget + 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLateRootJoinFixture(t)
			f.service.rootSeals = map[int64]rootSeal{f.app.ID: test.previous}
			facts := lateJoinBlock(test.policy)
			f.latest = test.policy
			f.sealed.InputIndexUpperBound = f.sealed.InputIndexLowerBound
			expectBacklogProtectionReads(f, facts, nil)
			_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment,
				errors.New("could not list observation epochs"), nil)
			require.NoError(t, err)
			require.Contains(t, f.logs.String(), `"level":"DEBUG","msg":"`+sealBacklogMessage)
			require.NotContains(t, f.logs.String(), `"level":"WARN","msg":"`+sealBacklogMessage)
			identified := f.service.rootSeals[f.app.ID]
			require.Equal(t, f.sealed.Tournament, identified.root)
			require.True(t, identified.awaitingAnchor, "discovery failure must leave anchor capture pending")
			require.Nil(t, identified.firstLatest)

			recovered := lateJoinBlock(test.policy + 1)
			f.latest = recovered.Number + 2
			expectBacklogProtectionReads(f, recovered, nil)
			_, _, err = f.service.observeProtection(t.Context(), f.app, nil, f.consensus, recovered, f.deployment, nil, nil)
			require.NoError(t, err)
			anchored := f.service.rootSeals[f.app.ID]
			require.Equal(t, f.sealed.Tournament, anchored.root)
			require.False(t, anchored.awaitingAnchor)
			require.Equal(t, new(f.latest), anchored.firstLatest)
		})
	}
}

func TestSealBacklogWarnsWithIncompleteDeploymentEvidence(t *testing.T) {
	for _, test := range []struct {
		name        string
		candidate   deploymentState
		cause       deploymentCause
		observeErr  error
		description string
	}{
		{
			name: "factory table read before RPC error", candidate: deploymentNone, cause: deploymentCauseNone,
			observeErr: errors.New("state transition read failed"), description: "state transition read failed",
		},
		{
			name: "factory table read before empty reply", candidate: deploymentNone,
			cause: deploymentCauseEmpty, description: string(deploymentCauseEmpty),
		},
		{
			name: "factory table read before malformed reply", candidate: deploymentNone,
			cause: deploymentCauseStaticShape, description: string(deploymentCauseStaticShape),
		},
		{
			name: "noncanonical factory table", candidate: deploymentState("noncanonical_table"),
			cause: deploymentCauseComplete, description: "noncanonical_table",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLateRootJoinFixture(t)
			facts := lateJoinBlock(lateJoinStart)
			expectBacklogProtectionReads(f, facts, nil)
			f.deployment.State, f.deployment.Cause = deploymentNone, test.cause
			f.deployment.Evidence.Candidate = test.candidate
			_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment, nil, test.observeErr)
			require.NoError(t, err)
			require.Contains(t, f.logs.String(), `"level":"WARN","msg":"`+sealBacklogMessage)
			require.Contains(t, f.logs.String(), `"profile_error":`)
			require.Contains(t, f.logs.String(), test.description)
		})
	}
}

func TestSealResponseBudgetRejectsInvalidAdvancerIdentity(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.repo.measuredIdentity = []byte(`{"marchid":22}`)
	snapshot, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, snapshot.Evidence.Candidate)
	require.Equal(t, deploymentCauseIdentityInvalid, snapshot.Cause)
	budget, err := sealResponseBudget(snapshot, nil)
	require.ErrorContains(t, err, string(deploymentCauseIdentityInvalid))
	require.Nil(t, budget)
}

func TestSealBacklogWarnsForDelayWhileAdvancerIdentityIsPending(t *testing.T) {
	f := newLateRootJoinFixture(t)
	facts := lateJoinBlock(lateJoinStart + lateJoinBudget + 1)
	expectBacklogProtectionReads(f, facts, nil)
	f.deployment.State = deploymentNone
	f.deployment.Cause = "advancer_identity_unavailable"
	f.deployment.Admission = nil
	_, _, err := f.service.observeProtection(t.Context(), f.app, nil, f.consensus, facts, f.deployment, nil, nil)
	require.NoError(t, err)
	require.Contains(t, f.logs.String(), `"level":"WARN","msg":"`+sealBacklogMessage)
	require.NotContains(t, f.logs.String(), `"profile_error":`)
}

func TestSealResponseBudgetRejectsInvalidRegisteredLayout(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.app.PRTRootLog2Step = nil
	snapshot, observeErr := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.ErrorContains(t, observeErr, "verify registered PRT geometry")
	require.Equal(t, deploymentCompatible, snapshot.Evidence.Candidate)
	require.Equal(t, deploymentNone, snapshot.State)
	budget, err := sealResponseBudget(snapshot, observeErr)
	require.ErrorIs(t, err, observeErr)
	require.Nil(t, budget)
}
