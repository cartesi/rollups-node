// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestFailedAuthorityReconcilesAcceptedEpochWithoutSubmission(t *testing.T) {
	checkFailedApplicationReconcilesAcceptance(t, model.Consensus_Authority)
}

func TestFailedQuorumReconcilesAcceptedEpochWithoutSubmission(t *testing.T) {
	checkFailedApplicationReconcilesAcceptance(t, model.Consensus_Quorum)
}

func checkFailedApplicationReconcilesAcceptance(t *testing.T, consensus model.Consensus) {
	t.Helper()
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	appID, fact, submission := seedAcceptanceRecovery(t, r, consensus)
	require.NoError(t, r.StoreClaimFacts(ctx, appID, 0, fact.Acceptance.Block, []repository.ClaimFact{fact}))

	// The chain accepted the result, but the observer still owes the local
	// submission locator when the application fails.
	before := requireProgressEpoch(t, r, 0)
	require.Equal(t, model.EpochStatus_ClaimComputed, before.Status)
	require.Equal(t, &fact.Acceptance.Block, before.AcceptedAtBlock)
	require.Nil(t, before.SubmittedAtBlock)
	require.False(t, before.OutputsExecutable())
	require.NoError(t, r.UpdateApplicationStatus(ctx, appID, model.ApplicationStatus_Failed, new("runtime failed")))

	request := repository.EpochClaimRequest{ApplicationID: appID, Index: before.Index, ObservedBlock: fact.Acceptance.Block}
	withoutSubmission, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, withoutSubmission.Status)
	require.False(t, withoutSubmission.Changed)

	require.NoError(t, r.StoreEpochSubmission(ctx, appID, before.Index, submission, nil),
		"an enabled Authority or Quorum application must recover the locator of its matching accepted claim under FAILED")
	result, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)

	after := requireProgressEpoch(t, r, before.Index)
	require.Equal(t, model.EpochStatus_ClaimAccepted, after.Status)
	require.Equal(t, &submission.Block, after.SubmittedAtBlock)
	require.Equal(t, &submission.TransactionHash, after.SubmittedTransactionHash)
	require.Equal(t, &fact.Acceptance.TransactionHash, after.AcceptedTransactionHash)
	require.True(t, after.OutputsExecutable())
	require.Equal(t, model.ApplicationStatus_Failed, progressApplication(t, r).Status)
}

func TestAcceptedEpochSubmissionRecoveryRespectsApplicationVetoes(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			for _, test := range []struct {
				name                string
				health              model.ApplicationStatus
				disable, foreclosed bool
			}{
				{name: "disabled application", health: model.ApplicationStatus_Failed, disable: true},
				{name: "corrupted", health: model.ApplicationStatus_Corrupted},
				{name: "failed after foreclosure", health: model.ApplicationStatus_Failed, foreclosed: true},
			} {
				t.Run(test.name, func(t *testing.T) {
					r := openEpochProgressRepository(t)
					ctx := t.Context()
					appID, fact, submission := seedAcceptanceRecovery(t, r, consensus)
					head := fact.Acceptance.Block
					require.NoError(t, r.StoreClaimFacts(ctx, appID, 0, head, []repository.ClaimFact{fact}))
					if test.foreclosed {
						head++
						require.NoError(t, r.UpdateApplicationForeclosure(ctx, appID, head, common.HexToHash("0x15"), head))
					}
					require.NoError(t, r.UpdateApplicationStatus(ctx, appID, test.health, new(test.name)))
					if test.disable {
						require.NoError(t, r.UpdateApplicationEnabled(ctx, appID, false))
					}
					require.ErrorIs(t, r.StoreEpochSubmission(ctx, appID, 0, submission, nil), repository.ErrNoUpdate)
					result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
						ApplicationID: appID, Index: 0, ObservedBlock: head,
					})
					require.NoError(t, err)
					require.False(t, result.Changed)
					epoch := requireProgressEpoch(t, r, 0)
					require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)
					require.Equal(t, &fact.Acceptance.TransactionHash, epoch.AcceptedTransactionHash)
					require.Nil(t, epoch.SubmittedAtBlock)
					require.Nil(t, epoch.SubmittedTransactionHash)
					require.False(t, epoch.OutputsExecutable())
					require.Equal(t, test.health, progressApplication(t, r).Status)
				})
			}
		})
	}
}

func TestFailedApplicationRefusesNonmatchingAcceptedEpoch(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			r := openEpochProgressRepository(t)
			ctx := t.Context()
			appID, fact, _ := seedAcceptanceRecovery(t, r, consensus)
			fact.Outputs = common.HexToHash("0xdead")
			require.NoError(t, r.StoreClaimFacts(ctx, appID, 0, fact.Acceptance.Block, []repository.ClaimFact{fact}))
			require.NoError(t, r.UpdateApplicationStatus(ctx, appID, model.ApplicationStatus_Failed, new("runtime failed")))

			result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
				ApplicationID: appID, Index: 0, ObservedBlock: fact.Acceptance.Block,
			})
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_ClaimLost, result.Status)
			require.True(t, result.ApplicationDiverged)
			epoch := requireProgressEpoch(t, r, 0)
			require.Equal(t, model.EpochStatus_ClaimLost, epoch.Status)
			require.Nil(t, epoch.SubmittedAtBlock)
			require.False(t, epoch.OutputsExecutable())
		})
	}
}

func TestFailedApplicationRemovesComputedEpochFromPublicationPage(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			r := openEpochProgressRepository(t)
			ctx := t.Context()
			appID, _, _ := seedAcceptanceRecovery(t, r, consensus)

			page, err := r.SelectClaimsToPublishPage(ctx, repository.ClaimCursor{}, 2)
			require.NoError(t, err)
			require.Len(t, page.Work, 1, "a healthy application has a publishable computed epoch")
			require.Equal(t, appID, page.Work[0].Application.ID)
			require.NoError(t, r.UpdateApplicationStatus(ctx, appID, model.ApplicationStatus_Failed, new("runtime failed")))
			page, err = r.SelectClaimsToPublishPage(ctx, repository.ClaimCursor{}, 2)
			require.NoError(t, err)
			require.Empty(t, page.Work, "FAILED must leave the observer eligible without admitting new publication")
			require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)
		})
	}
}

func seedAcceptanceRecovery(t *testing.T, r *PostgresRepository, consensus model.Consensus) (
	int64, repository.ClaimFact, repository.EpochEvent,
) {
	t.Helper()
	appID := seedProgressApplication(t, r, consensus)
	seedProgressEpoch(t, r, appID, 0, 0, 9, nil)
	ctx := t.Context()
	require.NoError(t, r.StoreClaimAndProofs(ctx, publishProgressEpochProof(t, r, appID, 0), nil))
	local := requireProgressEpoch(t, r, 0)
	require.NotNil(t, local.MachineHash)
	require.NotNil(t, local.TxBufferDataBlock)
	stage := repository.EpochEvent{Block: 12, TransactionHash: common.HexToHash("0x12")}
	fact := repository.ClaimFact{
		WindowEnd: 9,
		Machine:   *local.MachineHash,
		Outputs:   *local.TxBufferDataBlock,
		Stage:     &stage,
		Acceptance: &repository.EpochEvent{
			Block: 14, TransactionHash: common.HexToHash("0x14"),
		},
	}
	submission := stage
	if consensus == model.Consensus_Quorum {
		// The first equal vote precedes the vote that reaches a majority.
		submission = repository.EpochEvent{Block: 11, TransactionHash: common.HexToHash("0x11")}
	}
	return appID, fact, submission
}
