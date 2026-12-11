// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestReview59InitialVerificationWriteKeepsSealBudget(t *testing.T) {
	f, facts := firstVerificationSeal(t)
	writeErr := errors.New("verification storage unavailable")
	f.repo.deploymentWrite = func(_ context.Context, request repository.DisputeDeploymentVerification) error {
		f.client.AssertCalled(t, "HeaderByNumber", mock.Anything, new(big.Int).SetUint64(facts.Number))
		require.Equal(t, model.VerificationVerified, request.Result)
		return writeErr
	}

	snapshot, err := f.service.observeDeployment(t.Context(), f.app, f.consensus, facts)
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, deploymentCompatible, snapshot.Evidence.Candidate)
	require.EqualValues(t, "verification_write_unconfirmed", snapshot.Cause)
	require.Nil(t, snapshot.Admission)
	require.Nil(t, f.service.deployments.capture(deploymentIdentity(f.app)).snapshot.Admission)
	require.Nil(t, f.repo.verificationRows[f.app.ID])
	require.Contains(t, f.logs.String(), `"reason":"verification_write_unconfirmed"`)
	require.Contains(t, f.logs.String(), writeErr.Error())

	reportReview59SealBacklog(f, facts, snapshot, nil, err)
	logs := f.logs.String()
	t.Logf("candidate=%s cause=%s profile_warning=%t", snapshot.Evidence.Candidate, snapshot.Cause,
		containsSealBacklogWarning(f))
	require.Contains(t, logs, `"level":"DEBUG","msg":"`+sealBacklogMessage)
	require.NotContains(t, logs, `"profile_error":`)
	require.Contains(t, logs, `"pending_execution_inputs":0`)

	f.repo.deploymentWrite = nil
	confirmed, err := f.service.observeDeployment(t.Context(), f.app, f.consensus, facts)
	require.NoError(t, err)
	require.NotNil(t, confirmed.Admission)
	require.Equal(t, model.VerificationVerified, f.repo.verificationRows[f.app.ID].Result)
}

func TestReview59UnconfirmedVerificationKeepsProfileError(t *testing.T) {
	headErr := errors.New("verification block read failed")
	writeErr := errors.New("verification storage unavailable")
	readErr := errors.New("state transition read failed")
	for _, name := range []string{"block validation failed", "incompatible identity", "incomplete profile"} {
		t.Run(name, func(t *testing.T) {
			f, facts := firstVerificationSeal(t)
			expectedErr := writeErr
			f.repo.deploymentWrite = func(_ context.Context, request repository.DisputeDeploymentVerification) error {
				require.Equal(t, "incompatible identity", name, "other failed checks must stop before writing")
				require.Equal(t, model.VerificationMismatch, request.Result)
				return writeErr
			}
			switch name {
			case "block validation failed":
				expectedErr = headErr
				f.client.ExpectedCalls = nil
				f.client.On("HeaderByNumber", mock.Anything, new(big.Int).SetUint64(facts.Number)).
					Return((*types.Header)(nil), headErr).Once()
			case "incompatible identity":
				f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID-1, testedMachineIdentity.Version)
			case "incomplete profile":
				expectedErr = readErr
				f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
					evidence := compatibleDeploymentEvidence(head)
					evidence.Candidate = deploymentNone
					return evidence, readErr
				}
			}

			snapshot, err := f.service.observeDeployment(t.Context(), f.app, f.consensus, facts)
			require.ErrorIs(t, err, expectedErr)
			require.Nil(t, snapshot.Admission)
			reportReview59SealBacklog(f, facts, snapshot, nil, err)
			require.True(t, containsSealBacklogWarning(f))
			require.Contains(t, f.logs.String(), `"profile_error":"`+expectedErr.Error()+`"`)
		})
	}
}

func firstVerificationSeal(t *testing.T) (*lateRootJoinFixture, txsender.BlockRef) {
	t.Helper()
	f := newLateRootJoinFixture(t)
	f.service.deployments = deploymentCache{}
	f.app.Verification.DisputeDeployment = nil
	delete(f.repo.verificationRows, f.app.ID)
	f.consensus = newCompatibleDaveConsensusAdapterMock(f.app.IConsensusAddress)
	f.sealed.InputIndexUpperBound = f.sealed.InputIndexLowerBound
	return f, lateJoinBlock(lateJoinStart + 1)
}

func TestReview59NewSealOutageIsMeasuredDuringDiscoveryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLateRootJoinFixture(t)
		oldRoot := common.HexToAddress("0x1ff")
		f.service.rootSeals = map[int64]rootSeal{f.app.ID: {
			root: oldRoot, firstLatest: new(lateJoinStart - 100), latestFailure: time.Now().Add(-2 * publicationWarningInterval),
		}}
		f.sealed.InputIndexUpperBound = f.sealed.InputIndexLowerBound
		policy := lateJoinStart + lateJoinBudget + 1
		facts := lateJoinBlock(policy)
		discoveryErr := errors.New("could not list observation epochs")
		latestErr := errors.New("latest header unavailable")
		setHeader := func(header *types.Header, err error) {
			f.client.ExpectedCalls = nil
			f.client.On("HeaderByNumber", mock.Anything, (*big.Int)(nil)).Return(header, err).Once()
		}
		report := func(facts txsender.BlockRef) {
			f.logs.Reset()
			reportReview59SealBacklog(f, facts, f.deployment, discoveryErr, nil)
		}

		setHeader(nil, latestErr)
		report(facts)
		require.Contains(t, f.logs.String(), `"level":"DEBUG","msg":"`+sealBacklogMessage)
		require.False(t, containsSealBacklogWarning(f), "a new root cannot borrow the old root's anchor or outage timer")
		require.Contains(t, f.logs.String(), discoveryErr.Error())

		time.Sleep(publicationWarningInterval - time.Nanosecond)
		setHeader(nil, latestErr)
		report(facts)
		require.False(t, containsSealBacklogWarning(f), "D11 lasts until the full 30 seconds")
		require.NotContains(t, f.logs.String(), "latest_block_error")

		time.Sleep(time.Nanosecond)
		setHeader(nil, latestErr)
		report(facts)
		t.Logf("new_root_has_D12_after_discovery_and_latest_errors=%t", containsSealBacklogWarning(f))
		require.True(t, containsSealBacklogWarning(f), "D12 is due even while discovery still fails")
		require.Contains(t, f.logs.String(), `"latest_block_error":"read latest block: latest header unavailable"`)
		require.Contains(t, f.logs.String(), `"join_window_closed":false`)

		setHeader(lateJoinHeader(policy+2), nil)
		report(facts)
		require.False(t, containsSealBacklogWarning(f), "a valid latest sample ends the outage")
		require.NotContains(t, f.logs.String(), "latest_block_error")

		setHeader(nil, latestErr)
		report(facts)
		require.False(t, containsSealBacklogWarning(f), "a fresh failure starts another interval")

		time.Sleep(publicationWarningInterval)
		setHeader(nil, latestErr)
		report(facts)
		require.True(t, containsSealBacklogWarning(f))
		require.Contains(t, f.logs.String(), "latest_block_error")

		f.client.ExpectedCalls = nil
		report(lateJoinBlock(lateJoinClose))
		require.True(t, containsSealBacklogWarning(f), "D08 remains immediate during the failed read sequence")
		require.Contains(t, f.logs.String(), `"join_window_closed":true`)
		require.NotContains(t, f.logs.String(), "latest_block_error")
	})
}

func reportReview59SealBacklog(f *lateRootJoinFixture, facts txsender.BlockRef, snapshot deploymentSnapshot,
	discoveryErr, deploymentErr error,
) {
	f.t.Helper()
	expectBacklogProtectionReads(f, facts, nil)
	ctx := f.service.withObservationLatest(f.t.Context(), f.app.ID, facts)
	_, _, err := f.service.observeProtection(ctx, f.app, nil, f.consensus, facts, snapshot, discoveryErr, deploymentErr)
	require.NoError(f.t, err)
}

func containsSealBacklogWarning(f *lateRootJoinFixture) bool {
	return strings.Contains(f.logs.String(), `"level":"WARN","msg":"`+sealBacklogMessage)
}
