// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestDeploymentActionPolicyUsesFreshAndDurableState(t *testing.T) {
	for _, state := range []deploymentState{
		deploymentNone, deploymentGeneration, deploymentTable, deploymentCompatible,
	} {
		for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
			t.Run(string(state)+"/"+actionName(kind), func(t *testing.T) {
				f, call, _ := preparePRTAction(t, kind)
				setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
				eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
				switch {
				case state == deploymentNone:
					require.NoError(t, err)
					require.Equal(t, txsender.ProtocolWait, eligibility)
				case state == deploymentGeneration || state == deploymentTable && kind == joinTournament:
					require.NoError(t, err)
					require.Equal(t, txsender.ProtocolWait, eligibility)
				default:
					require.NoError(t, err)
					require.Equal(t, txsender.Useful, eligibility)
				}
			})
		}
	}
}

func TestDeploymentRecheckRejectsPublicationABAAndUsesCurrentEligibility(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "current disabled state", true: "equal publication ABA"}[changed], func(t *testing.T) {
			f, call, _ := preparePRTAction(t, stageTournament)
			f.repo.deploymentCompletion = func(ctx context.Context, identity repository.DeploymentIdentity, index uint64) (
				*repository.DeploymentCompletionState, error,
			) {
				state, err := f.repo.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), index)
				require.NoError(t, err)
				owned := *state.Application
				if !changed {
					owned.Enabled = false
				}
				completion := *state
				completion.Application = &owned
				if changed {
					key := deploymentIdentity(f.app)
					captured := f.d.deployments.capture(key)
					f.d.deployments.publish(key, captured.snapshot)
				}
				return f.repo.deploymentView(&completion), nil
			}
			eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
			if changed {
				require.NoError(t, err)
				require.Equal(t, txsender.ProtocolWait, eligibility)
			} else {
				require.NoError(t, err)
				require.Equal(t, txsender.ProtocolWait, eligibility)
				require.True(t, f.app.Enabled, "earlier planning metadata remains enabled")
			}
			require.Empty(t, f.backend.published)
		})
	}
}

func TestDeploymentPreparedBytesSurviveResetAfterSnapshotAndAmbiguousPOST(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentCompatible)
	preflights := 0
	f.backend.onPreflight = func(context.Context, ethereum.CallMsg, txsender.BlockRef) error {
		preflights++
		if preflights == 2 {
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentCompatible)
		}
		return nil
	}
	cause := errors.New("lost POST acknowledgment")
	f.backend.publishError = cause
	report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, call})
	require.ErrorIs(t, err, cause)
	require.Equal(t, txsender.Uncertain, report.Class)
	require.NotNil(t, f.repo.verificationRows[f.app.ID])
	require.Equal(t, call.Data, f.backend.published[0].Data())
	require.Equal(t, call.To, *f.backend.published[0].To())
	require.Equal(t, call.Value, f.backend.published[0].Value())
}

func TestDeploymentLatestLinkWaitDoesNotAuthorizeNeutral(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(map[bool]string{true: "absent latest bytecode", false: "contrary link"}[missing], func(t *testing.T) {
			f, call, _ := preparePRTAction(t, joinTournament)
			before := submitPRTAction(t, f, call)
			if missing {
				f.backend.code[f.app.IConsensusAddress] = nil
			} else {
				f.backend.wrongConsensus = true
			}
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.False(t, report.Attempted)
			require.Equal(t, before.Current, report.Current)
			require.Len(t, f.backend.published, 1)
		})
	}
}

func TestDeploymentUnknownRetainsSignedRequestWithoutCancellation(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentGeneration} {
		t.Run(string(state), func(t *testing.T) {
			f, call, _ := preparePRTAction(t, stageTournament)
			before := submitPRTAction(t, f, call)
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			report, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.False(t, report.Attempted)
			require.False(t, report.Current.Neutral)
			require.Equal(t, before.Current, report.Current)
			require.Len(t, f.backend.published, 1)
		})
	}
}

func TestDeploymentTablePublishesTrueAlternateFinalResult(t *testing.T) {
	for _, kind := range []actionKind{stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, _, view := preparePRTAction(t, kind)
			view.stage.WinnerCommitment = common.HexToHash("0xdead")
			updatePRTView(f, 110, view)
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentTable)
			call, err := f.d.planAction(t.Context(), f.app, kind, f.block, f.chainRef(100))
			require.NoError(t, err)
			require.NotNil(t, call)
			report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, *call})
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, kind, report.Current.Action.Kind)
			require.Equal(t, call.Data, f.backend.published[0].Data())
			require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
		})
	}
}

func TestDeploymentVerdictGatePreservesTrueResultPolicyAndConsensusBounds(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentGeneration, deploymentTable} {
		t.Run(string(state), func(t *testing.T) {
			f, _, _ := preparePRTAction(t, stageTournament)
			f.epoch.ChainMachineHash = new(common.HexToHash("0xbad"))
			if state == deploymentTable {
				expectPRTVerdict(f.repo.prtRepositoryMock, f.app, f.epoch, 100, repository.EpochClaimResult{
					Changed: true, Status: model.EpochStatus_ClaimLost, ApplicationDiverged: true,
				}, nil)
				expectStoredProtection(t, f.repo.prtRepositoryMock, f.app)
			}
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			err := f.d.reconcileAcceptedEpochs(t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, 100, false)
			require.NoError(t, err)
			if state == deploymentTable {
				require.Equal(t, model.ApplicationStatus_Diverged, f.app.Status)
				require.Equal(t, model.EpochStatus_ClaimLost, f.epoch.Status)
			} else {
				require.Equal(t, model.ApplicationStatus_OK, f.app.Status)
				require.Equal(t, model.EpochStatus_ClaimComputed, f.epoch.Status)
			}
			f.repo.AssertExpectations(t)
		})
	}
}

func TestDeploymentFinalCheckDoesNotAuthorizeCancellationFromOldApplicationMetadata(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	f.app.Enabled = false
	f.repo.deploymentCompletion = func(ctx context.Context, identity repository.DeploymentIdentity, index uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		completion, err := f.repo.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), index)
		require.NoError(t, err)
		current := *completion.Application
		current.Enabled = true
		owned := *completion
		owned.Application = &current
		return f.repo.deploymentView(&owned), nil
	}
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, eligibility)
	require.False(t, f.app.Enabled)
}

func TestDeploymentRefusalDistinguishesMissingMalformedAndMeasuredMismatch(t *testing.T) {
	for _, test := range []struct {
		name       string
		raw        []byte
		conclusive bool
	}{
		{name: "missing"},
		{name: "malformed", raw: []byte(`{"marchid":114}`)},
		{name: "measured mismatch", raw: encodeMeasuredIdentity(t, testedMachineIdentity.MarchID+1, 22000), conclusive: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, call, _ := preparePRTAction(t, joinTournament)
			before := submitPRTAction(t, f, call)
			f.repo.measuredIdentity = test.raw
			_, err := f.d.checkDeploymentAction(t.Context(), f.app, call.Key.Epoch, joinTournament, f.block)
			var refusal *model.DeploymentRefusal
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, test.conclusive, refusal.Conclusive)
			result, err := f.d.sender.PublishNext(t.Context(), f.d)
			require.NoError(t, err)
			require.Equal(t, before.Current, result.Current)
			require.Len(t, f.backend.published, 1)
		})
	}
}

func encodeMeasuredIdentity(t *testing.T, march uint64, version model.EmulatorVersion) []byte {
	t.Helper()
	identity := testedMachineIdentity
	identity.MarchID, identity.Version = march, version
	raw, err := json.Marshal(identity)
	require.NoError(t, err)
	return raw
}

func TestDeploymentRecoveryRequiresAdmission(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentGeneration, deploymentTable, deploymentCompatible} {
		t.Run(string(state), func(t *testing.T) {
			f := newRecoveryPortFixture(t)
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
			call, err := f.plan(t.Context())
			if !deploymentAllowsVerdict(state) {
				var refusal *model.DeploymentRefusal
				require.ErrorAs(t, err, &refusal)
				require.Nil(t, call)
				require.Equal(t, state == deploymentGeneration, refusal.Conclusive)
				require.Empty(t, f.backend.published)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, call)
			report, err := f.d.sender.PublishNext(t.Context(), singleAction{f.d, *call})
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, recoverBond, report.Current.Action.Kind)
			require.Equal(t, call.Data, f.backend.published[0].Data())
		})
	}
}

func TestDeploymentDurableMismatchPrecedesCachePublication(t *testing.T) {
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, call, _ := preparePRTAction(t, kind)
			f.repo.verificationRows[f.app.ID] = &model.ApplicationVerification{
				Result: model.VerificationMismatch, Cause: new("marchid"),
			}
			require.Equal(t, deploymentCompatible, f.d.deployments.capture(deploymentIdentity(f.app)).snapshot.State)
			eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, eligibility)
		})
	}
}

func TestDeploymentCompletionSnapshotAppliesToOneRead(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	reads := 0
	f.repo.deploymentCompletion = func(ctx context.Context, key repository.DeploymentIdentity, index uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		completion, err := f.repo.GetEpochCompletionState(ctx, key.ApplicationAddress.Hex(), index)
		require.NoError(t, err)
		snapshot := f.repo.deploymentView(completion)
		reads++
		if reads == 2 {
			f.repo.measuredIdentity = encodeMeasuredIdentity(t, testedMachineIdentity.MarchID+1, 22000)
		}
		return snapshot, nil
	}
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, eligibility)
	eligibility, err = f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, eligibility, "the next attempt opens a fresh snapshot")
}

func TestDeploymentFinalDatabaseReadHoldsNoPublicationLock(t *testing.T) {
	f, call, _ := preparePRTAction(t, stageTournament)
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, deploymentCompatible)
	reads := 0
	f.repo.deploymentCompletion = func(ctx context.Context, identity repository.DeploymentIdentity, index uint64) (
		*repository.DeploymentCompletionState, error,
	) {
		if !f.d.deployments.mu.TryLock() {
			return nil, errors.New("publication mutex held during SQL")
		}
		f.d.deployments.mu.Unlock()
		reads++
		completion, err := f.repo.GetEpochCompletionState(ctx, identity.ApplicationAddress.Hex(), index)
		require.NoError(t, err)
		return f.repo.deploymentView(completion), nil
	}
	eligibility, err := f.d.Recheck(t.Context(), f.block, call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, eligibility)
	require.Equal(t, 2, reads)
}

func TestPendingJoinDoesNotUseALaterLocalCommitmentAsProofOfObsolescence(t *testing.T) {
	f, pending, _ := preparePRTAction(t, joinTournament)
	before := submitPRTAction(t, f, pending)
	require.Equal(t, *f.epoch.Commitment, pending.Key.Commitment)
	f.epoch.Commitment = new(common.HexToHash("0x123456"))
	pass := &deliveryPass{delivery: f.d, planned: true}
	report, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.False(t, report.Attempted)
	require.Equal(t, before.Current, report.Current)
	require.Len(t, f.backend.published, 1)
}

func TestPendingNeutralWaitsDuringIncompleteTimedDiscovery(t *testing.T) {
	f, pending, _ := preparePRTAction(t, stageTournament)
	submitPRTAction(t, f, pending)
	updatePRTView(f, f.block.Number, resultTestSnapshot(f.epoch, true))
	report, err := f.d.sender.PublishNext(t.Context(), f.d)
	require.NoError(t, err)
	require.True(t, report.Current.Neutral)
	pass := &deliveryPass{delivery: f.d, planned: true, timedJoinUnresolved: true}
	after, err := f.d.sender.PublishNext(t.Context(), pass)
	require.NoError(t, err)
	require.False(t, after.Attempted)
	require.Equal(t, report.Current, after.Current)
	require.Len(t, f.backend.published, 2)
}
