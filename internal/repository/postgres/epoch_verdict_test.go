// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestEpochLossComparesDeclaredOutputsRoot(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_Quorum)
	seedProgressEpoch(t, r, id, 0, 0, 9, nil)
	prepared := publishProgressEpochProof(t, r, id, 0)
	calculated := repotest.UniqueHash()
	prepared.CalculatedOutputsRoot = &calculated
	require.NoError(t, r.StoreClaimAndProofs(ctx, prepared, nil))
	local := requireProgressEpoch(t, r, 0)
	stage := repository.ClaimFact{WindowEnd: 9, Machine: *local.MachineHash, Outputs: calculated,
		Stage: &repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}}
	require.NotEqual(t, *local.TxBufferDataBlock, stage.Outputs)
	require.NoError(t, r.StoreClaimFacts(ctx, id, 0, 12, []repository.ClaimFact{stage}))

	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{ApplicationID: id, Index: 0, ObservedBlock: 12})
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimLost, result.Status)
	require.True(t, result.ApplicationDiverged)
	lost := requireProgressEpoch(t, r, 0)
	require.Equal(t, &calculated, lost.ChainOutputsRoot)
	require.Equal(t, local.TxBufferDataBlock, lost.TxBufferDataBlock)
	require.Equal(t, local.MachineHash, lost.ChainMachineHash)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Diverged, app.Status)

	_, err = r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_COMPUTED' WHERE application_id=$1 AND index=0", id)
	require.ErrorContains(t, err, "invalid epoch status transition")
	request := prepareForeclosureFixture(t, r, app, 20)
	flag, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, flag.Changed)
	_, err = r.db.Exec(ctx, "UPDATE epoch SET foreclosed=false WHERE application_id=$1 AND index=0", id)
	require.ErrorContains(t, err, "cannot clear epoch foreclosure")
	lost = requireProgressEpoch(t, r, 0)
	require.True(t, lost.Foreclosed)
	require.Equal(t, model.EpochStatus_ClaimLost, lost.Status)
}

func TestPRTReconcilesAcceptedResultObservedBeforeLocalProof(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	request := seedDaveForeclosure(t, r)
	id := request.ApplicationID
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	// The fixture publishes the same hash as both local roots later.
	expected := common.HexToHash("0x42")
	acceptance := *seal.Acceptance
	stale := request.ResetGeneration + 1
	require.ErrorIs(t, r.StorePRTChosenResult(ctx, *request.Deployment, stale, 0, acceptance, expected, expected), repository.ErrNoUpdate)
	wrong := acceptance
	wrong.TransactionHash = repotest.UniqueHash()
	require.ErrorIs(t, r.StorePRTChosenResult(ctx, *request.Deployment, request.ResetGeneration, 0, wrong, expected, expected),
		repository.ErrNoUpdate)
	require.Nil(t, requireProgressEpoch(t, r, 0).ChainMachineHash)
	require.NoError(t, r.StorePRTChosenResult(ctx, *request.Deployment, request.ResetGeneration, 0, acceptance, expected, expected))

	reconcile := repository.EpochClaimRequest{ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock,
		Deployment: &repository.DeploymentAssessment{Identity: *request.Deployment, ResetGeneration: request.ResetGeneration}}
	result, err := r.ReconcileEpochClaim(ctx, reconcile)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, result.Status)
	require.False(t, result.Changed)

	computeProgressPRTEpoch(t, r, id, 0)
	result, err = r.ReconcileEpochClaim(ctx, reconcile)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)

	accepted := requireProgressEpoch(t, r, 0)
	require.Nil(t, accepted.SubmittedAtBlock)
	require.Nil(t, accepted.SubmittedTransactionHash)
	require.Nil(t, accepted.StagedAtBlock)
	require.True(t, accepted.OutputsExecutable())
	require.Equal(t, &expected, accepted.ChainOutputsRoot)
	require.Equal(t, &acceptance.TransactionHash, accepted.AcceptedTransactionHash)
	recovery, err := r.ListAcceptedPRTSubmissions(ctx, id, sealForeclosureBlock)
	require.NoError(t, err)
	require.Empty(t, recovery)

	root := repotest.NewTournamentBuilder(id).WithEpochIndex(0).Build()
	root.Address = *accepted.TournamentAddress
	root.StartInstant = 10
	root.Snapshot.AsOfBlock = sealForeclosureBlock
	alias := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	alias.BlockNumber, alias.LogIndex, alias.Snapshot.AsOfBlock = 12, 1, sealForeclosureBlock
	alias.FinalStateHash = expected
	exact := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	exact.BlockNumber, exact.LogIndex, exact.Snapshot.AsOfBlock = 15, 2, sealForeclosureBlock
	exact.Commitment, exact.FinalStateHash = *accepted.Commitment, expected
	require.NoError(t, r.StoreTournamentEvents(ctx, id,
		[]*repository.TournamentEventBatch{{Tournament: root, Commitments: []*model.Commitment{alias, exact}}}, sealForeclosureBlock))

	submission, err := r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *accepted.Commitment, expected, 14)
	require.NoError(t, err)
	require.Nil(t, submission, "the earlier equal-state join does not qualify")
	submission, err = r.FindRootJoinByCommitment(ctx, id, 1, root.Address, *accepted.Commitment, expected, sealForeclosureBlock)
	require.NoError(t, err)
	require.Nil(t, submission, "a join in another epoch does not qualify")
	_, err = r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *accepted.Commitment, repotest.UniqueHash(), sealForeclosureBlock)
	require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)

	// A covered join with the exact commitment must also agree with the local final state.
	_, err = r.db.Exec(ctx, "UPDATE commitments SET final_state_hash=$1 WHERE application_id=$2 AND commitment=$3",
		repotest.UniqueHash().Bytes(), id, exact.Commitment.Bytes())
	require.NoError(t, err)
	recovery, err = r.ListAcceptedPRTSubmissions(ctx, id, sealForeclosureBlock)
	require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
	require.Empty(t, recovery)
	_, err = r.db.Exec(ctx, "UPDATE commitments SET final_state_hash=$1 WHERE application_id=$2 AND commitment=$3",
		expected.Bytes(), id, exact.Commitment.Bytes())
	require.NoError(t, err)

	// Model an outstanding participant row beyond the root's committed coverage.
	_, err = r.db.Exec(ctx, "UPDATE tournaments SET as_of_block=14 WHERE application_id=$1 AND address=$2", id, root.Address.Bytes())
	require.NoError(t, err)
	submission, err = r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *accepted.Commitment, expected, sealForeclosureBlock)
	require.NoError(t, err)
	require.Nil(t, submission)
	recovery, err = r.ListAcceptedPRTSubmissions(ctx, id, sealForeclosureBlock)
	require.NoError(t, err)
	require.Empty(t, recovery)
	_, err = r.db.Exec(ctx, "UPDATE tournaments SET as_of_block=$3 WHERE application_id=$1 AND address=$2",
		id, root.Address.Bytes(), sealForeclosureBlock)
	require.NoError(t, err)

	// The same commitment hash on another accepted empty epoch needs its own join.
	_, err = r.db.Exec(ctx, `
        INSERT INTO epoch
        SELECT (jsonb_populate_record(NULL::epoch, to_jsonb(e) ||
                jsonb_build_object('index',2,'virtual_index',2,'tournament_address',$2::bytea))).*
        FROM epoch e WHERE e.application_id=$1 AND e.index=0`, id, repotest.UniqueAddress().Bytes())
	require.NoError(t, err)
	recovery, err = r.ListAcceptedPRTSubmissions(ctx, id, 14)
	require.NoError(t, err)
	require.Empty(t, recovery)
	recovery, err = r.ListAcceptedPRTSubmissions(ctx, id, sealForeclosureBlock)
	require.NoError(t, err)
	join := repository.EpochEvent{Block: exact.BlockNumber, TransactionHash: exact.TxHash}
	require.Equal(t, []repository.EpochSubmission{{Index: 0, Event: join}}, recovery)
	submission, err = r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *accepted.Commitment, expected, sealForeclosureBlock)
	require.NoError(t, err)
	require.Equal(t, &join, submission)
	for range 2 {
		require.NoError(t, r.StoreEpochSubmission(ctx, id, 0, recovery[0].Event, reconcile.Deployment))
	}
	after := requireProgressEpoch(t, r, 0)
	require.Equal(t, model.EpochStatus_ClaimAccepted, after.Status)
	require.Equal(t, &join.Block, after.SubmittedAtBlock)
	require.Equal(t, &join.TransactionHash, after.SubmittedTransactionHash)
	require.Equal(t, accepted.AcceptedTransactionHash, after.AcceptedTransactionHash)
	recovery, err = r.ListAcceptedPRTSubmissions(ctx, id, sealForeclosureBlock)
	require.NoError(t, err)
	require.Empty(t, recovery)
	conflict := join
	conflict.TransactionHash = repotest.UniqueHash()
	require.ErrorIs(t, r.StoreEpochSubmission(ctx, id, 0, conflict, reconcile.Deployment), repository.ErrEpochEvidenceConflict)
	_, err = r.db.Exec(ctx, `UPDATE epoch SET submitted_at_block=NULL, submitted_transaction_hash=NULL
        WHERE application_id=$1 AND index=0`, id)
	requireConstraint(t, err, "epoch_evidence_immutable")
	_, err = r.db.Exec(ctx, "UPDATE epoch SET commitment=NULL WHERE application_id=$1 AND index=0", id)
	requireConstraint(t, err, "epoch_evidence_immutable")
	_, err = r.db.Exec(ctx, "UPDATE epoch SET commitment_proof=NULL WHERE application_id=$1 AND index=0", id)
	requireConstraint(t, err, "epoch_evidence_immutable")

	err = r.StorePRTChosenResult(ctx, *request.Deployment, request.ResetGeneration, 0, acceptance, expected, repotest.UniqueHash())
	requireConstraint(t, err, "epoch_evidence_immutable")
	_, err = r.db.Exec(ctx, "UPDATE epoch SET accepted_transaction_hash=$2 WHERE application_id=$1 AND index=0",
		id, repotest.UniqueHash().Bytes())
	requireConstraint(t, err, "epoch_evidence_immutable")
	_, err = r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_COMPUTED' WHERE application_id=$1 AND index=0", id)
	require.ErrorContains(t, err, "invalid epoch status transition")
	require.Equal(t, model.EpochStatus_ClaimAccepted, requireProgressEpoch(t, r, 0).Status)
}

func TestDaveSubmissionExcludesInnerTournament(t *testing.T) {
	r, app, root, match := newTournamentIntegrityFixture(t)
	ctx := t.Context()
	require.NoError(t, r.CreateMatch(ctx, app.Name, match))
	child := repotest.NewTournamentBuilder(app.ID).WithLevel(1).WithParent(root.Address, match.IDHash).Build()
	join := repotest.NewCommitmentBuilder(app.ID).WithTournamentAddress(child.Address).Build()
	require.NoError(t, r.StoreTournamentEvents(ctx, app.ID, []*repository.TournamentEventBatch{{
		Tournament: child, Commitments: []*model.Commitment{join},
	}}, integrityFirstCheckpoint))

	got, err := r.FindRootJoinByCommitment(ctx, app.ID, 0, child.Address, join.Commitment, join.FinalStateHash,
		integrityFirstCheckpoint)
	require.NoError(t, err)
	require.Nil(t, got, "the exact identity in an inner tournament is insufficient")

	// Force the tournament reference on the epoch to exercise the same veto
	// in the accepted-epoch query, where the address comes from that row.
	epoch, err := r.GetEpoch(ctx, app.Name, 0)
	require.NoError(t, err)
	_, err = r.db.Exec(ctx, "UPDATE epoch SET tournament_address=$2 WHERE application_id=$1 AND index=0", app.ID, child.Address.Bytes())
	require.NoError(t, err)
	proof := publishProgressEpochProof(t, r, app.ID, epoch.Index)
	proof.Commitment, proof.CommitmentProof = &join.Commitment, []common.Hash{repotest.UniqueHash()}
	require.NoError(t, r.StoreClaimAndProofs(ctx, proof, nil))
	epoch, err = r.GetEpoch(ctx, app.Name, 0)
	require.NoError(t, err)
	repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, model.EpochStatus_ClaimAccepted)
	require.Nil(t, epoch.SubmittedAtBlock)
	accepted, err := r.ListAcceptedPRTSubmissions(ctx, app.ID, integrityFirstCheckpoint)
	require.NoError(t, err)
	require.Empty(t, accepted)
}

func TestEpochAcceptanceWithoutSubmissionRequiresPRT(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	dave := seedDaveForeclosure(t, r)
	id := dave.ApplicationID
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	computeProgressPRTEpoch(t, r, id, 0)
	root := common.HexToHash("0x42")
	require.NoError(t, r.StorePRTChosenResult(ctx, *dave.Deployment, dave.ResetGeneration, 0, *seal.Acceptance, root, root))
	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock,
		Deployment: &repository.DeploymentAssessment{Identity: *dave.Deployment, ResetGeneration: dave.ResetGeneration},
	})
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)

	// Copy the complete evidence to isolate the consensus and locator requirements.
	const insert = `
        INSERT INTO epoch
        SELECT (jsonb_populate_record(NULL::epoch, to_jsonb(e) ||
                jsonb_build_object('application_id',$2::int,'index',2,'virtual_index',2,'status',$3::text))).*
        FROM epoch e WHERE e.application_id=$1 AND e.index=0`
	_, err = r.db.Exec(ctx, insert, id, id, model.EpochStatus_ClaimAccepted)
	require.NoError(t, err, "Dave accepts a complete insert without a locator")
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(ctx, t, r)

			_, err := r.db.Exec(ctx, insert, id, app.ID, model.EpochStatus_ClaimAccepted)
			requireConstraint(t, err, "epoch_matching_submission_check")
			_, err = r.db.Exec(ctx, insert, id, app.ID, model.EpochStatus_ClaimComputed)
			require.NoError(t, err)
			_, err = r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_ACCEPTED' WHERE application_id=$1 AND index=2", app.ID)
			requireConstraint(t, err, "epoch_matching_submission_check")
			_, err = r.db.Exec(ctx, insert+" ON CONFLICT (application_id,index) DO UPDATE SET status='CLAIM_ACCEPTED'",
				id, app.ID, model.EpochStatus_ClaimComputed)
			requireConstraint(t, err, "epoch_matching_submission_check")
			_, err = r.db.Exec(ctx, "UPDATE epoch SET application_id=$2 WHERE application_id=$1 AND index=0", id, app.ID)
			requireConstraint(t, err, "epoch_matching_submission_check")

			locator := repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}
			require.NoError(t, r.StoreEpochSubmission(ctx, app.ID, 2, locator, nil))
			_, err = r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_ACCEPTED' WHERE application_id=$1 AND index=2", app.ID)
			require.NoError(t, err)
		})
	}
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.NoError(t, r.UpdateApplication(ctx, app))
	app.ConsensusType = model.Consensus_Quorum
	requireConstraint(t, r.UpdateApplication(ctx, app), "application_consensus_immutable")
}

func TestPRTAdmitsProofAtForeclosureAndComparesCoveredRootWinner(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	request := seedDaveForeclosure(t, r)
	id := request.ApplicationID
	seal := successorAtForeclosure(1, 10, 0, 0)
	require.NoError(t, r.StoreSealedEpochs(ctx, id, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r), nil, sealForeclosureBlock))
	flag, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, flag.Changed)
	computeProgressPRTEpoch(t, r, id, 1)
	epoch := requireProgressEpoch(t, r, 1)
	require.True(t, epoch.Foreclosed)
	require.EqualValues(t, sealForeclosureBlock, epoch.LastBlock)
	require.Equal(t, model.EpochStatus_ClaimComputed, epoch.Status)

	root := repotest.NewTournamentBuilder(id).WithEpochIndex(1).Build()
	root.Address = *epoch.TournamentAddress
	root.StartInstant = sealForeclosureBlock
	root.Snapshot.AsOfBlock, root.Snapshot.FinishedAtBlock = 32, 30
	root.Snapshot.Standing = model.TournamentStandingRootWinner
	root.Snapshot.AcceptsJoins = false
	root.Snapshot.WinnerCommitment = new(repotest.UniqueHash())
	root.Snapshot.Candidate = root.Snapshot.WinnerCommitment
	root.Snapshot.FinalStateHash = new(repotest.UniqueHash())
	root.Snapshot.BondRecovery.Disposition = model.BondDispositionRecovered
	deployment := &repository.DeploymentAssessment{Identity: *request.Deployment, ResetGeneration: request.ResetGeneration}
	require.NoError(t, r.StoreTournamentInterval(ctx, id, nil,
		[]*repository.TournamentEventBatch{{Tournament: root, RootResultAdmission: deployment}}))

	reconcile := repository.EpochClaimRequest{ApplicationID: id, Index: 1, ObservedBlock: 31, Deployment: deployment}
	result, err := r.ReconcileEpochClaim(ctx, reconcile)
	require.NoError(t, err)
	require.False(t, result.Changed, "the comparator has not covered the root snapshot")
	reconcile.ObservedBlock = root.Snapshot.AsOfBlock
	result, err = r.ReconcileEpochClaim(ctx, reconcile)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimLost, result.Status)
	require.True(t, result.ApplicationDiverged)
	lost := requireProgressEpoch(t, r, 1)
	require.True(t, lost.Foreclosed)
	require.Equal(t, root.Snapshot.FinalStateHash, lost.ChainMachineHash)
	require.Nil(t, lost.ChainOutputsRoot)
	require.Nil(t, lost.AcceptedAtBlock)
}

func TestFailedApplicationAfterForeclosureRetainsHealthAndEpochStatus(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_Authority)
	seedProgressEpoch(t, r, id, 0, 0, 9, nil)
	require.NoError(t, r.StoreClaimAndProofs(ctx, publishProgressEpochProof(t, r, id, 0), nil))
	local := requireProgressEpoch(t, r, 0)
	fact := repository.ClaimFact{WindowEnd: 9, Machine: repotest.UniqueHash(), Outputs: *local.TxBufferDataBlock,
		Stage: &repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}}
	require.NoError(t, r.StoreClaimFacts(ctx, id, 0, 12, []repository.ClaimFact{fact}))
	require.NoError(t, r.UpdateApplicationForeclosure(ctx, id, 15, repotest.UniqueHash(), 20))
	require.NoError(t, r.UpdateApplicationStatus(ctx, id, model.ApplicationStatus_Failed, new("runtime failed")))
	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{ApplicationID: id, Index: 0, ObservedBlock: 20})
	require.NoError(t, err)
	require.False(t, result.Changed)
	require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_Failed, app.Status)
	require.Equal(t, new("runtime failed"), app.Reason)
}

func computeProgressPRTEpoch(t *testing.T, r *PostgresRepository, id int64, index uint64) {
	t.Helper()
	epoch := publishProgressEpochProof(t, r, id, index)
	epoch.Commitment = new(repotest.UniqueHash())
	epoch.CommitmentProof = []common.Hash{repotest.UniqueHash()}
	require.NoError(t, r.StoreClaimAndProofs(t.Context(), epoch, nil))
}

func TestAQValidatorCutoffUsesReaderObservationPolicy(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Finalized, model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
		t.Run(policy.String(), func(t *testing.T) {
			r := openEpochProgressRepository(t)
			ctx := t.Context()
			id := seedProgressApplication(t, r, model.Consensus_Quorum)
			seedProgressEpoch(t, r, id, 0, 0, 9, nil)
			epoch := publishProgressEpochProof(t, r, id, 0)
			require.NoError(t, r.UpdateApplicationForeclosure(ctx, id, 9, repotest.UniqueHash(), 20))
			require.NoError(t, r.SaveNodeConfigRaw(ctx, "evm-reader", []byte(`{"DefaultBlock":"`+string(policy)+`"}`)))
			err := r.StoreClaimAndProofs(ctx, epoch, nil)
			status := requireProgressEpoch(t, r, 0).Status
			if policy == model.DefaultBlock_Finalized {
				require.ErrorIs(t, err, repository.ErrApplicationNotRunnable)
				require.Equal(t, model.EpochStatus_InputsProcessed, status)
			} else {
				require.NoError(t, err)
				require.Equal(t, model.EpochStatus_ClaimComputed, status)
			}
		})
	}
}

func TestIORAcceptanceComparesDeclaredOutputsRoot(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_Authority)
	seedProgressEpoch(t, r, id, 0, 0, 9, nil)
	prepared := publishProgressEpochProof(t, r, id, 0)
	calculated := repotest.UniqueHash()
	prepared.CalculatedOutputsRoot = &calculated
	require.NoError(t, r.StoreClaimAndProofs(ctx, prepared, nil))
	local := requireProgressEpoch(t, r, 0)
	stage := repository.EpochEvent{Block: 12, TransactionHash: repotest.UniqueHash()}
	fact := repository.ClaimFact{WindowEnd: 9, Machine: *local.MachineHash, Outputs: *local.TxBufferDataBlock,
		Stage: &stage, Acceptance: &repository.EpochEvent{Block: 14, TransactionHash: repotest.UniqueHash()}}
	require.NoError(t, r.StoreClaimFacts(ctx, id, 0, 14, []repository.ClaimFact{fact}))
	require.NoError(t, r.StoreEpochSubmission(ctx, id, 0, stage, nil))
	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{ApplicationID: id, Index: 0, ObservedBlock: 14})
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)
	require.False(t, result.ApplicationDiverged)
	e := requireProgressEpoch(t, r, 0)
	require.True(t, e.HasInvalidOutputsRoot())
	require.False(t, e.OutputsExecutable())
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	pending, err := r.HasUndrainedEpochsBeforeBlock(ctx, id, 14)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestAQValidatorAdmitsWindowEndingBeforeForeclosure(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_Quorum)
	seedProgressEpoch(t, r, id, 0, 0, 9, nil)
	epoch := publishProgressEpochProof(t, r, id, 0)
	require.NoError(t, r.UpdateApplicationForeclosure(ctx, id, 10, repotest.UniqueHash(), 20))
	require.NoError(t, r.SaveNodeConfigRaw(ctx, "evm-reader", []byte(`{"DefaultBlock":"FINALIZED"}`)))
	require.NoError(t, r.StoreClaimAndProofs(ctx, epoch, nil))
	require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)
}
