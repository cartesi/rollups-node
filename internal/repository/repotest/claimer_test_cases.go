// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repotest

import (
	"context"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

type ClaimerSuite struct {
	BaseSuite
}

func NewClaimerSuite(factory RepositoryFactory) *ClaimerSuite {
	return &ClaimerSuite{BaseSuite: BaseSuite{factory: factory}}
}

func (s *ClaimerSuite) seedClaim(consensus Consensus) (*Application, *Epoch) {
	s.T().Helper()
	const inputCoverageBlock = 10
	app := NewApplicationBuilder().WithConsensus(consensus).Create(s.Ctx, s.T(), s.Repo)
	epoch := NewEpochBuilder(app.ID).WithStatus(EpochStatus_Closed).Build()
	s.Require().NoError(s.Repo.CreateEpochsAndInputs(s.Ctx, app, map[*Epoch][]*Input{epoch: nil}, inputCoverageBlock))
	AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch, EpochStatus_ClaimComputed)
	return app, epoch
}

func (s *ClaimerSuite) TestPublishableClaimsAcrossStatuses() {
	const pageSize = 2
	for _, tc := range []struct {
		name      string
		consensus Consensus
		status    EpochStatus
		disabled  bool
		want      bool
	}{
		{"computed", Consensus_Authority, EpochStatus_ClaimComputed, false, true},
		{"submitted", Consensus_Quorum, EpochStatus_ClaimSubmitted, false, true},
		{"staged", Consensus_Authority, EpochStatus_ClaimStaged, false, true},
		{"accepted", Consensus_Quorum, EpochStatus_ClaimAccepted, false, false},
		{"lost", Consensus_Quorum, EpochStatus_ClaimLost, false, false},
		{"PRT", Consensus_PRT, EpochStatus_ClaimComputed, false, false},
		{"disabled", Consensus_Authority, EpochStatus_ClaimComputed, true, false},
	} {
		s.Run(tc.name, func() {
			app, epoch := s.seedClaim(tc.consensus)
			AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch, tc.status)
			if tc.disabled {
				s.Require().NoError(s.Repo.UpdateApplicationEnabled(s.Ctx, app.ID, false))
			}
			page, err := s.Repo.SelectClaimsToPublishPage(s.Ctx, repository.ClaimCursor{}, pageSize)
			s.Require().NoError(err)
			if !tc.want {
				s.Empty(page.Work)
				return
			}
			s.Require().Len(page.Work, 1)
			s.Equal(app.ID, page.Work[0].Application.ID)
			s.Equal(epoch.Index, page.Work[0].Epoch.Index)
			s.Equal(tc.status, page.Work[0].Epoch.Status)
			s.Equal(epoch.MachineHash, page.Work[0].Epoch.MachineHash)
			s.Equal(epoch.TxBufferProof, page.Work[0].Epoch.TxBufferProof)
		})
	}
	s.Run("canceled", func() {
		ctx, cancel := context.WithCancel(s.Ctx)
		cancel()
		_, err := s.Repo.SelectClaimsToPublishPage(ctx, repository.ClaimCursor{}, pageSize)
		s.ErrorIs(err, context.Canceled)
	})
}

func (s *ClaimerSuite) TestQuorumSubmissionsRemainObservableAfterLoss() {
	s.Run("lost and still missing submission", func() {
		const (
			pageSize  = 2
			voteBlock = 11
		)
		app, epoch := s.seedClaim(Consensus_Quorum)
		AdvanceEpochStatus(s.Ctx, s.T(), s.Repo, app.Name, epoch, EpochStatus_ClaimLost)
		page, err := s.Repo.SelectQuorumSubmissionsPage(s.Ctx, repository.ClaimCursor{}, pageSize)
		s.Require().NoError(err)
		s.Require().Len(page.Work, 1)
		s.Equal(epoch.Index, page.Work[0].Epoch.Index)
		vote := repository.EpochEvent{Block: voteBlock, TransactionHash: UniqueHash()}
		s.Require().NoError(s.Repo.StoreEpochSubmission(s.Ctx, app.ID, epoch.Index, vote, nil))
		s.Require().NoError(s.Repo.StoreEpochSubmission(s.Ctx, app.ID, epoch.Index, vote, nil))
		stored, err := s.Repo.GetEpoch(s.Ctx, app.Name, epoch.Index)
		s.Require().NoError(err)
		s.Require().NotNil(stored)
		s.Equal(EpochStatus_ClaimLost, stored.Status)
		s.Equal(&vote.Block, stored.SubmittedAtBlock)
		s.Equal(&vote.TransactionHash, stored.SubmittedTransactionHash)
		conflict := vote
		conflict.TransactionHash = UniqueHash()
		s.ErrorIs(s.Repo.StoreEpochSubmission(s.Ctx, app.ID, epoch.Index, conflict, nil), repository.ErrEpochEvidenceConflict)
		page, err = s.Repo.SelectQuorumSubmissionsPage(s.Ctx, repository.ClaimCursor{}, pageSize)
		s.Require().NoError(err)
		s.Empty(page.Work)
	})
}

func (s *ClaimerSuite) TestReconcileClaimLossPreservesFirstReason() {
	const stageBlock = 10
	for _, health := range []ApplicationStatus{ApplicationStatus_OK, ApplicationStatus_Failed,
		ApplicationStatus_Diverged, ApplicationStatus_Corrupted} {
		s.Run(health.String(), func() {
			app, epoch := s.seedClaim(Consensus_Quorum)
			reason := "first integrity finding"
			if health != ApplicationStatus_OK {
				s.Require().NoError(s.Repo.UpdateApplicationStatus(s.Ctx, app.ID, health, &reason))
			}
			fact := repository.ClaimFact{
				WindowEnd: epoch.LastBlock, Machine: UniqueHash(), Outputs: *epoch.TxBufferDataBlock,
				Stage: &repository.EpochEvent{Block: stageBlock, TransactionHash: UniqueHash()},
			}
			s.Require().NoError(s.Repo.StoreClaimFacts(s.Ctx, app.ID, 0, stageBlock, []repository.ClaimFact{fact}))
			request := repository.EpochClaimRequest{
				ApplicationID: app.ID, Index: epoch.Index, ObservedBlock: stageBlock, Reason: "different chain result",
			}
			result, err := s.Repo.ReconcileEpochClaim(s.Ctx, request)
			s.Require().NoError(err)
			storedApp, err := s.Repo.GetApplication(s.Ctx, app.Name)
			s.Require().NoError(err)
			storedEpoch, err := s.Repo.GetEpoch(s.Ctx, app.Name, epoch.Index)
			s.Require().NoError(err)
			s.Require().NotNil(storedEpoch)
			if health == ApplicationStatus_Corrupted {
				s.False(result.Changed)
				s.Equal(health, storedApp.Status)
				s.Equal(EpochStatus_ClaimComputed, storedEpoch.Status)
				return
			}
			s.True(result.Changed)
			s.Equal(EpochStatus_ClaimLost, storedEpoch.Status)
			s.Equal(ApplicationStatus_Diverged, storedApp.Status)
			if health == ApplicationStatus_Diverged {
				s.Equal(&reason, storedApp.Reason)
			} else {
				s.Equal(&request.Reason, storedApp.Reason)
			}
			result, err = s.Repo.ReconcileEpochClaim(s.Ctx, request)
			s.Require().NoError(err)
			s.False(result.Changed)
		})
	}
}
