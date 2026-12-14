// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDeploymentObserverReadsOutsideCacheLock(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		require.True(t, f.s.deployments.mu.TryLock(), "read-only RPC must not hold the publisher mutex")
		f.s.deployments.mu.Unlock()
		return compatibleDeploymentEvidence(head), nil
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.NotNil(t, next.Admission)
}

func TestDeploymentObserverRejectsNoncanonicalObservation(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Finalized, model.DefaultBlock_Latest} {
		t.Run(policy.String(), func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.defaultBlock, f.s.deployments = policy, deploymentCache{}
			f.repo.deploymentWrite = func(context.Context, repository.DisputeDeploymentVerification) error {
				t.Fatal("invalid block supplied a durable verification")
				return nil
			}
			facts := observerFacts(100)
			facts.Hash[0] ^= 1
			next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, facts)
			if policy == model.DefaultBlock_Finalized {
				require.ErrorIs(t, err, txsender.ErrFinality)
			} else {
				require.ErrorIs(t, err, txsender.ErrStale)
			}
			require.Nil(t, next.Admission)
		})
	}
}

func TestDeploymentMismatchDoesNotRequireAdvancerIdentity(t *testing.T) {
	for _, identity := range [][]byte{nil, []byte("invalid")} {
		t.Run(fmt.Sprintf("identity %q", identity), func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.deployments = deploymentCache{}
			f.repo.measuredIdentity = identity
			f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
				evidence := compatibleDeploymentEvidence(head)
				evidence.Candidate, evidence.Cause = deploymentMismatch, deploymentCauseUnsupportedTable
				return evidence, nil
			}
			next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
			require.NoError(t, err)
			require.Equal(t, deploymentMismatch, next.State)
			require.True(t, next.Evidence.Alpha6Shape)
			require.NotNil(t, next.Admission)
			require.Nil(t, next.Admission.MachineIdentity)
			require.Equal(t, model.VerificationMismatch, f.repo.verificationRows[f.app.ID].Result)
			require.Equal(t, new(string(deploymentCauseUnsupportedTable)), f.repo.verificationRows[f.app.ID].Cause)
		})
	}
}

func TestDeploymentObservationSkipsDisabledApplicationBeforeRPC(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.app.Enabled = false
	f.s.adapterFactory = nil
	require.NoError(t, f.s.observeApplication(t.Context(), f.app, observerFacts(100)))
}

func TestDeploymentIncompleteReadLeavesHistoricalVerification(t *testing.T) {
	for _, cause := range []deploymentCause{deploymentCauseEmpty, deploymentCauseStaticShape} {
		t.Run(string(cause), func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.deployments = deploymentCache{}
			f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
				return DeploymentEvidence{Head: head, Candidate: deploymentNone, Cause: cause}, nil
			}
			f.repo.deploymentWrite = func(context.Context, repository.DisputeDeploymentVerification) error {
				t.Fatal("an incomplete reply must not store a deployment verdict")
				return nil
			}
			previous := f.repo.verificationRows[f.app.ID]
			next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
			require.NoError(t, err)
			require.Nil(t, next.Admission)
			require.Equal(t, deploymentNone, next.State)
			require.Equal(t, cause, next.Cause)
			require.Equal(t, previous, f.repo.verificationRows[f.app.ID])
		})
	}
}

func TestDeploymentSameHeadCanRecoverFromReadError(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	cause := errors.New("provider deadline")
	head := observerFacts(100)
	calls := 0
	f.consensus.deploymentRead = func(_ context.Context, ref txsender.BlockRef) (DeploymentEvidence, error) {
		calls++
		if calls == 1 {
			return DeploymentEvidence{Head: ref}, cause
		}
		return compatibleDeploymentEvidence(ref), nil
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, head)
	require.ErrorIs(t, err, cause)
	require.Nil(t, next.Admission)
	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, head)
	require.NoError(t, err)
	require.NotNil(t, next.Admission)
}

func TestDeploymentIdentityDependentMismatchKeepsMeasuredIdentity(t *testing.T) {
	for _, test := range []struct {
		cause  deploymentCause
		change func(*DeploymentEvidence)
	}{
		{deploymentCauseMarchID, func(e *DeploymentEvidence) { e.MarchID++ }},
		{deploymentCausePristine, func(e *DeploymentEvidence) { e.Pristine = common.Hash{1} }},
	} {
		t.Run(string(test.cause), func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.deployments = deploymentCache{}
			f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
				evidence := compatibleDeploymentEvidence(head)
				test.change(&evidence)
				return evidence, nil
			}
			writes := 0
			f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
				require.Equal(t, f.repo.measuredIdentity, []byte(req.MachineIdentity))
				require.Equal(t, model.VerificationMismatch, req.Result)
				require.Equal(t, new(string(test.cause)), req.Cause)
				require.Equal(t, uint64(100), req.Block)
				writes++
				return nil
			}
			next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
			require.NoError(t, err)
			require.Equal(t, deploymentMismatch, next.State)
			require.Equal(t, 1, writes)
		})
	}
}

func TestDeploymentIdentityIndependentMismatchSkipsASecondChainRead(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		evidence := compatibleDeploymentEvidence(head)
		evidence.Candidate, evidence.Cause = deploymentMismatch, deploymentCauseUnsupportedTable
		return evidence, nil
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.NotNil(t, next.Admission)
	require.Nil(t, next.Admission.MachineIdentity)
	f.app.Verification.DisputeDeployment = f.repo.verificationRows[f.app.ID]
	f.repo.measuredIdentity = []byte("invalid")
	f.consensus.deploymentRead = func(context.Context, txsender.BlockRef) (DeploymentEvidence, error) {
		t.Fatal("a stored, identity-independent MISMATCH must not read the immutable factory again")
		return DeploymentEvidence{}, nil
	}
	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(101))
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.Equal(t, deploymentCauseUnsupportedTable, next.Cause)
	require.Equal(t, uint64(100), next.Evidence.Head.Number)
}

func TestDeploymentCachedObservationDoesNotRereadAtEachHead(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.consensus.deploymentRead = func(context.Context, txsender.BlockRef) (DeploymentEvidence, error) {
		t.Fatal("immutable verified facts were read again for another head")
		return DeploymentEvidence{}, nil
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(101))
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, next.State)
}

func TestDeploymentObservedCancellationDoesNotAuthorizeWrite(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		return DeploymentEvidence{Head: head}, context.Canceled
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, next.Admission)
}

func TestDeploymentPatchRefreshDoesNotClosePublisherGate(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID, 22007)
	f.consensus.deploymentRead = func(context.Context, txsender.BlockRef) (DeploymentEvidence, error) {
		t.Fatal("patch-only change walked the contract again")
		return DeploymentEvidence{}, nil
	}
	f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
		require.Equal(t, model.VerificationVerified, req.Result)
		require.Equal(t, f.repo.measuredIdentity, []byte(req.MachineIdentity))
		require.Equal(t, deploymentCompatible, f.s.deployments.capture(deploymentIdentity(f.app)).snapshot.State)
		return nil
	}
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(101))
	require.NoError(t, err)
	require.EqualValues(t, 22007, next.Measured.Version)
}

func TestDeploymentForcedPolicyRecheckReplacesPriorMismatch(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	setTestDeployment(f.s, f.repo, f.app, deploymentMismatch)
	key := deploymentIdentity(f.app)
	f.s.deployments.requestRecheck(key, f.s.deployments.capture(key))
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(101))
	require.NoError(t, err)
	require.Equal(t, deploymentCompatible, next.State)
	require.Equal(t, model.VerificationVerified, f.repo.verificationRows[f.app.ID].Result)
}

func TestDeploymentMalformedIdentityDoesNotWriteMismatch(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.repo.measuredIdentity = []byte(`{"marchid":22}`)
	previous := f.repo.verificationRows[f.app.ID]
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentCauseIdentityInvalid, next.Cause)
	require.Nil(t, next.Admission)
	require.Equal(t, previous, f.repo.verificationRows[f.app.ID])
}

const (
	missingLinkCodeCase         = "missing code"
	linkReadErrorCase           = "RPC error"
	contraryDaveApplicationCase = "contrary Dave application"
)

func TestDeploymentObserverChecksDaveApplicationBeforeAdmission(t *testing.T) {
	for _, test := range []string{"Dave application matches", missingLinkCodeCase, linkReadErrorCase, contraryDaveApplicationCase} {
		t.Run(test, func(t *testing.T) {
			f := newObserverCheckpointFixture(t)
			f.s.deployments = deploymentCache{}
			adapter, backend := newDeploymentViewRPC(t, canonicalDeploymentRows(), 2)
			head := observerFacts(100)
			backend.head = head
			f.app.IConsensusAddress = backend.consensus
			app := f.app.IApplicationAddress
			appRequest := testDeploymentRequest(backend.consensus, testDeploymentSelector("getApplicationContract()"))
			backend.overrides[appRequest] = deploymentRPCReply{data: testDeploymentAddress(app)}
			switch test {
			case missingLinkCodeCase:
				backend.absent[backend.consensus] = true
			case linkReadErrorCase:
				backend.overrides[appRequest] = deploymentRPCReply{err: deploymentRPCError{code: -32000, message: "link unavailable"}}
			case contraryDaveApplicationCase:
				backend.overrides[appRequest] = deploymentRPCReply{data: testDeploymentAddress(common.Address{9})}
			}
			updates := 0
			f.repo.deploymentWrite = func(_ context.Context, req repository.DisputeDeploymentVerification) error {
				require.Equal(t, model.VerificationVerified, req.Result)
				require.Equal(t, head.Number, req.Block)
				updates++
				return nil
			}
			next, err := f.s.observeDeployment(t.Context(), f.app, adapter, head)
			if test == "Dave application matches" {
				require.NoError(t, err)
				require.NotNil(t, next.Admission)
				require.Equal(t, 1, updates)
				return
			}
			require.Error(t, err)
			require.Empty(t, backend.rowCalls)
			require.Nil(t, next.Admission)
			require.Error(t, next.actionRefusal())
			require.Zero(t, updates)
		})
	}
}

func TestDeploymentObserverAdmitsIdentityThatArrivesOnSameHead(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.repo.measuredIdentity = nil
	head := observerFacts(100)
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, head)
	require.NoError(t, err)
	require.Equal(t, deploymentCause("advancer_identity_unavailable"), next.Cause)
	require.Nil(t, next.Admission)
	f.repo.measuredIdentity = testedMachineIdentityJSON
	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, head)
	require.NoError(t, err)
	require.NotNil(t, next.Admission)
	require.Equal(t, head, next.Evidence.Head)
}

type unavailableDeploymentIdentityRepo struct {
	prtRepository
}

func (r unavailableDeploymentIdentityRepo) LoadNodeConfigRaw(context.Context, string) ([]byte, time.Time, time.Time, error) {
	return nil, time.Time{}, time.Time{}, repository.ErrLockTimeout
}

func TestDeploymentObserverReportsReadFailureAsWait(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.s.repository = unavailableDeploymentIdentityRepo{f.repo}
	var logs bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Nil(t, next.Admission)
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "reason=advancer_identity_read_unavailable")
	require.NotContains(t, logs.String(), "identity_invalid")
}

// An identity-dependent MISMATCH is reused only while the Advancer keeps the
// measured identity. A new identity makes the observer read the contracts again.
func TestIdentityDependentMismatchRereadsAfterIdentityChange(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	reads := 0
	f.consensus.deploymentRead = func(_ context.Context, head txsender.BlockRef) (DeploymentEvidence, error) {
		reads++
		return compatibleDeploymentEvidence(head), nil
	}
	f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID+1, testedMachineIdentity.Version)
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.Equal(t, deploymentCauseMarchID, next.Cause)
	require.Equal(t, 1, reads)
	f.app.Verification.DisputeDeployment = f.repo.verificationRows[f.app.ID]

	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(101))
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.Equal(t, 1, reads, "the same measured identity reuses the stored verdict")

	f.repo.measuredIdentity = testedMachineIdentityJSON
	next, err = f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(102))
	require.NoError(t, err)
	require.Equal(t, 2, reads, "a new Advancer identity must not reuse the stored verdict")
	require.Equal(t, deploymentCompatible, next.State)
	require.Equal(t, model.VerificationVerified, f.repo.verificationRows[f.app.ID].Result)
}

func TestPRTDeploymentRejectsRegisteredLog2StepMismatch(t *testing.T) {
	f := newObserverCheckpointFixture(t)
	f.s.deployments = deploymentCache{}
	f.app.PRTRootLog2Step = new(uint64(30))
	f.repo.measuredIdentity = []byte("invalid")
	f.consensus.deploymentRead = func(_ context.Context, facts txsender.BlockRef) (DeploymentEvidence, error) {
		evidence := compatibleDeploymentEvidence(facts)
		evidence.Rows[0].Log2Step, evidence.Rows[0].Height = 29, 63
		evidence.Rows[1].Height = 29
		return evidence, nil
	}
	var captured bytes.Buffer
	f.s.Logger = slog.New(slog.NewTextHandler(&captured, nil))
	next, err := f.s.observeDeployment(t.Context(), f.app, f.consensus, observerFacts(100))
	require.NoError(t, err)
	require.Equal(t, deploymentMismatch, next.State)
	require.Equal(t, deploymentCauseRootLog2StepMismatch, next.Cause)
	require.Equal(t, new(string(deploymentCauseRootLog2StepMismatch)), f.repo.verificationRows[f.app.ID].Cause)
	require.Nil(t, next.Admission.MachineIdentity)
	require.Contains(t, captured.String(), "registered_root_log2step=30")
	require.Contains(t, captured.String(), "factory_root_log2step=29")
	require.Contains(t, captured.String(), "register the application again")
}
