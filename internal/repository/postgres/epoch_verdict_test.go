// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgconn"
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
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), sealForeclosureBlock-1, sealForeclosureBlock,
		[]repository.SealedEpoch{seal}))
	// The fixture publishes the same hash as both local roots later.
	expected := common.HexToHash("0x42")
	acceptance := *seal.Acceptance
	stale := *request.Deployment
	stale.MachineIdentity = []byte(`{"marchid":42}`)
	require.ErrorIs(t, r.StorePRTChosenResult(ctx, stale, 0, acceptance, expected, expected), repository.ErrNoUpdate)
	wrong := acceptance
	wrong.TransactionHash = repotest.UniqueHash()
	require.ErrorIs(t, r.StorePRTChosenResult(ctx, *request.Deployment, 0, wrong, expected, expected),
		repository.ErrNoUpdate)
	require.Nil(t, requireProgressEpoch(t, r, 0).ChainMachineHash)
	require.NoError(t, r.StorePRTChosenResult(ctx, *request.Deployment, 0, acceptance, expected, expected))

	reconcile := repository.EpochClaimRequest{ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock, PRTAcceptance: &acceptance,
		Deployment: request.Deployment}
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

	err = r.StorePRTChosenResult(ctx, *request.Deployment, 0, acceptance, expected, repotest.UniqueHash())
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
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), sealForeclosureBlock-1, sealForeclosureBlock,
		[]repository.SealedEpoch{seal}))
	computeProgressPRTEpoch(t, r, id, 0)
	root := common.HexToHash("0x42")
	require.NoError(t, r.StorePRTChosenResult(ctx, *dave.Deployment, 0, *seal.Acceptance, root, root))
	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: id, Index: 0, ObservedBlock: sealForeclosureBlock, PRTAcceptance: seal.Acceptance,
		Deployment: dave.Deployment,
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
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), sealForeclosureBlock-1, sealForeclosureBlock,
		[]repository.SealedEpoch{seal}))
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
	deployment := request.Deployment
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

func TestDaveProgressUsesExactJoinAndIndependentStage(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithEpochIndex(0).Build()
	root.Address, root.StartInstant = *local.TournamentAddress, local.LastBlock
	root.Snapshot.AsOfBlock = 15
	joined := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	joined.BlockNumber, joined.Snapshot.AsOfBlock = 12, 15
	joined.FinalStateHash = *local.MachineHash
	require.NotEqual(t, *local.Commitment, joined.Commitment)
	require.NoError(t, r.StoreTournamentEvents(ctx, id,
		[]*repository.TournamentEventBatch{{Tournament: root, Commitments: []*model.Commitment{joined}}}, 15))
	request := repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: 15, BackfillRoot: true,
		Deployment: base.Deployment}
	foreign, err := r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *local.Commitment, *local.MachineHash, 15)
	require.NoError(t, err)
	require.Nil(t, foreign)
	result, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, result.Status)

	// The root can choose the local final state from another commitment.
	root.Snapshot = model.TournamentSnapshot{AsOfBlock: 17, FinishedAtBlock: 17, Standing: model.TournamentStandingRootWinner,
		Candidate: &joined.Commitment, WinnerCommitment: &joined.Commitment, FinalStateHash: local.MachineHash,
		BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered}}
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{Tournament: root}}, 17))
	request.ObservedBlock = 17
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimWon, result.Status)
	require.Nil(t, requireProgressEpoch(t, r, 0).SubmittedAtBlock)

	stage := repository.PRTEpochStage{Event: repository.EpochEvent{Block: 19, TransactionHash: repotest.UniqueHash()},
		Machine: *local.MachineHash, Outputs: *local.TxBufferDataBlock}
	require.NoError(t, r.StorePRTEpochStage(ctx, id, stage))
	require.Equal(t, &stage.Event.TransactionHash, requireProgressEpoch(t, r, 0).StagedTransactionHash)
	request.ObservedBlock, request.PRTStage = 19, &stage
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimStaged, result.Status)
	require.Nil(t, requireProgressEpoch(t, r, 0).SubmittedAtBlock)

	// The next reader still sees the winner but its head does not cover this stage yet.
	request.ObservedBlock, request.PRTStage = 18, nil
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimStaged, result.Status)
	require.False(t, result.Changed)

	seal := successorAtForeclosure(1, 10, 0, 0)
	seal.AcceptedResult = &repository.PRTAcceptedResult{Machine: stage.Machine, Outputs: repotest.UniqueHash()}
	require.ErrorIs(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), 19, 20, []repository.SealedEpoch{seal}),
		repository.ErrEpochEvidenceConflict)
	require.Nil(t, requireProgressEpoch(t, r, 0).AcceptedAtBlock)
	seal.AcceptedResult.Outputs = stage.Outputs
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), 19, 20, []repository.SealedEpoch{seal}))
	request.ObservedBlock, request.PRTStage = 20, nil
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimStaged, result.Status, "a published locator cannot replace verification of the accept")
	acceptance := *seal.Acceptance
	require.NoError(t, r.StorePRTChosenResult(ctx, *base.Deployment, 0, acceptance, stage.Machine, stage.Outputs))
	request.PRTAcceptance = &acceptance
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)
	require.Nil(t, requireProgressEpoch(t, r, 0).SubmittedAtBlock)

	// The authorized observer can see the exact join on a later read. Its
	// locator fills the accepted row without changing the accepted status.
	exact := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).WithCommitmentHash(*local.Commitment).Build()
	exact.FinalStateHash, exact.BlockNumber, exact.Snapshot.AsOfBlock = *local.MachineHash, 14, 20
	root.Snapshot.AsOfBlock = 20
	require.NoError(t, r.StoreTournamentEvents(ctx, id,
		[]*repository.TournamentEventBatch{{Tournament: root, Commitments: []*model.Commitment{exact}}}, 20))
	submissions, err := r.ListAcceptedPRTSubmissions(ctx, id, 20)
	require.NoError(t, err)
	require.Equal(t, []repository.EpochSubmission{{Index: 0,
		Event: repository.EpochEvent{Block: exact.BlockNumber, TransactionHash: exact.TxHash}}}, submissions)
	require.NoError(t, r.StoreEpochSubmission(ctx, id, 0, submissions[0].Event, request.Deployment))
	accepted := requireProgressEpoch(t, r, 0)
	require.Equal(t, model.EpochStatus_ClaimAccepted, accepted.Status)
	require.Equal(t, &exact.TxHash, accepted.SubmittedTransactionHash)
	require.Equal(t, &acceptance.TransactionHash, accepted.AcceptedTransactionHash)

	require.NoError(t, r.SaveNodeConfigRaw(ctx, "evm-reader", []byte(`{"DefaultBlock":"LATEST"}`)))
	stage.Event.TransactionHash = repotest.UniqueHash()
	require.ErrorIs(t, r.StorePRTEpochStage(ctx, id, stage), repository.ErrEpochEvidenceConflict)
	_, err = r.db.Exec(ctx, "UPDATE epoch SET status='CLAIM_WON' WHERE application_id=$1 AND index=0", id)
	require.ErrorContains(t, err, "invalid epoch status transition")
}

func TestDaveNoWinnerRequiresCompletedLocalResultAndCoveredRoot(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	epoch := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithEpochIndex(0).Build()
	root.Address, root.StartInstant = *epoch.TournamentAddress, epoch.LastBlock
	root.Snapshot = model.TournamentSnapshot{AsOfBlock: 18, FinishedAtBlock: 18, Standing: model.TournamentStandingRootFailed,
		BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionNoWinner}}
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{Tournament: root}}, 18))
	request := repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: 18, BackfillRoot: true,
		Deployment: base.Deployment}
	result, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, result.Status)

	computeProgressPRTEpoch(t, r, id, 0)
	request.ObservedBlock--
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, result.Status)
	request.ObservedBlock++
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimNoWinner, result.Status)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
}

func TestDaveLossEvidenceIdentifiesLocalCommitmentAndRemainingEqualRoot(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithEpochIndex(0).Build()
	root.Address, root.StartInstant, root.Snapshot.AsOfBlock = *local.TournamentAddress, local.LastBlock, 100
	root.Snapshot.Standing = model.TournamentStandingMatchesActive
	exact := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).WithCommitmentHash(*local.Commitment).Build()
	other := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	exact.FinalStateHash, other.FinalStateHash = *local.MachineHash, *local.MachineHash
	exact.BlockNumber, other.BlockNumber = 12, 13
	exact.Snapshot.AsOfBlock, other.Snapshot.AsOfBlock = 100, 100
	match := repotest.NewMatchBuilder(id).WithTournamentAddress(root.Address).WithCommitmentOne(exact.Commitment).
		WithCommitmentTwo(other.Commitment).WithWinner(model.WinnerCommitment_TWO).
		WithDeletion(model.MatchDeletionReason_TIMEOUT, 99, repotest.UniqueHash()).Build()
	match.BlockNumber = 14
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{
		Tournament: root, Commitments: []*model.Commitment{exact, other}, Matches: []*model.Match{match},
	}}, 100))

	early, err := r.ListPRTDisputeLosses(ctx, id, 99)
	require.NoError(t, err)
	require.Empty(t, early)
	losses, err := r.ListPRTDisputeLosses(ctx, id, 100)
	require.NoError(t, err)
	require.Len(t, losses, 1)
	require.Equal(t, exact.Commitment, losses[0].Commitment)
	require.Equal(t, match.IDHash, losses[0].Match)
	require.Equal(t, uint64(99), losses[0].Block)
	require.Equal(t, model.MatchDeletionReason_TIMEOUT, losses[0].Reason)
	require.True(t, losses[0].EqualRootCompetes)
	require.Equal(t, model.TournamentStandingMatchesActive, losses[0].RootStanding)
	require.Equal(t, *match.DeletionTxHash, losses[0].Transaction)
	require.False(t, losses[0].Accepted)

	root.Snapshot = model.TournamentSnapshot{AsOfBlock: 100, FinishedAtBlock: 100, Standing: model.TournamentStandingRootWinner,
		Candidate: &other.Commitment, WinnerCommitment: &other.Commitment, FinalStateHash: local.MachineHash,
		BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered}}
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{Tournament: root}}, 100))
	seal := successorAtForeclosure(1, 10, 0, 0)
	seal.Epoch.LastBlock, seal.Acceptance.Block = 101, 101
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), 19, 101, []repository.SealedEpoch{seal}))
	losses, err = r.ListPRTDisputeLosses(ctx, id, 101)
	require.NoError(t, err)
	require.Len(t, losses, 1, "the reader can observe the acceptance before the first loss alert")
	require.True(t, losses[0].Accepted)
	require.Equal(t, model.TournamentStandingRootWinner, losses[0].RootStanding)
}

func TestDaveProvisionalStageLocatorCanChangeBeforeChosenResult(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	first := repository.PRTEpochStage{Event: repository.EpochEvent{Block: 14, TransactionHash: repotest.UniqueHash()}}
	replacement := repository.PRTEpochStage{Event: repository.EpochEvent{Block: 15, TransactionHash: repotest.UniqueHash()}}
	require.NoError(t, r.StorePRTEpochStage(ctx, id, first))
	require.ErrorIs(t, r.StorePRTEpochStage(ctx, id, replacement), repository.ErrEpochEvidenceConflict)
	require.NoError(t, r.SaveNodeConfigRaw(ctx, "evm-reader", []byte(`{"DefaultBlock":"SAFE"}`)))
	require.NoError(t, r.StorePRTEpochStage(ctx, id, replacement))
	_, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: replacement.Event.Block,
		PRTStage: &first, Deployment: base.Deployment})
	require.ErrorIs(t, err, repository.ErrNoUpdate, "the superseded stage locator requires a new read")
	epoch := requireProgressEpoch(t, r, 0)
	require.Equal(t, &replacement.Event.TransactionHash, epoch.StagedTransactionHash)
	require.Nil(t, epoch.ChainMachineHash)
	require.Nil(t, epoch.ChainOutputsRoot)
}

func TestDaveSubmittedRecordsExactRootFromAnotherSender(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithEpochIndex(0).Build()
	root.Address, root.StartInstant, root.Snapshot.AsOfBlock = *local.TournamentAddress, local.LastBlock, 15
	joined := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).WithCommitmentHash(*local.Commitment).Build()
	joined.BlockNumber, joined.Snapshot.AsOfBlock = 12, 15
	joined.FinalStateHash = *local.MachineHash
	joined.SubmitterAddress = repotest.UniqueAddress()
	require.NoError(t, r.StoreTournamentEvents(ctx, id,
		[]*repository.TournamentEventBatch{{Tournament: root, Commitments: []*model.Commitment{joined}}}, 15))

	submission, err := r.FindRootJoinByCommitment(ctx, id, 0, root.Address, *local.Commitment, *local.MachineHash, 15)
	require.NoError(t, err)
	require.Equal(t, &repository.EpochEvent{Block: joined.BlockNumber, TransactionHash: joined.TxHash}, submission)
	deployment := base.Deployment
	require.NoError(t, r.StoreEpochSubmission(ctx, id, 0, *submission, deployment))
	result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
		ApplicationID: id, ObservedBlock: 15, Deployment: deployment, BackfillRoot: true,
	})
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimSubmitted, result.Status)
	require.Equal(t, &joined.TxHash, requireProgressEpoch(t, r, 0).SubmittedTransactionHash)
}

func TestDaveTerminalEvidenceConstraints(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedDaveForeclosure(t, r).ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	const noWinnerEvidence = "epoch_no_winner_evidence_check"
	other := repotest.UniqueHash()
	for _, test := range []struct {
		name, values, violation string
	}{
		{"won with another final state", "status='CLAIM_WON', chain_machine_hash=$2", "epoch_won_result_check"},
		{"no winner with a chosen final state", "status='CLAIM_NO_WINNER', chain_machine_hash=machine_hash", noWinnerEvidence},
		{"no winner with a stage", "status='CLAIM_NO_WINNER', staged_at_block=12, staged_transaction_hash=$2", noWinnerEvidence},
		{"no winner with an accept", "status='CLAIM_NO_WINNER', accepted_at_block=12, accepted_transaction_hash=$2", noWinnerEvidence},
		{"stage with wrong declared output",
			"status='CLAIM_STAGED', staged_at_block=12, staged_transaction_hash=$2, chain_machine_hash=machine_hash, chain_outputs_root=$2",
			"epoch_matching_result_check"},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := "UPDATE epoch SET " + test.values + " WHERE application_id=$1 AND index=0"
			args := []any{id}
			if test.name != "no winner with a chosen final state" {
				args = append(args, other[:])
			}
			_, err := r.db.Exec(ctx, query, args...)
			require.ErrorContains(t, err, test.violation)
			require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 0).Status)
		})
	}
}

func TestDaveLossEvidenceUsesTheCheckedChildSide(t *testing.T) {
	for _, test := range []struct {
		name             string
		side             model.CommitmentSide
		differentInitial bool
	}{
		{"local side two", model.CommitmentSideTwo, false},
		{"local side one", model.CommitmentSideOne, false},
		{"same position with a different initial state", model.CommitmentSideTwo, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkDaveChildLossEvidence(t, test.side, test.differentInitial)
		})
	}
}

func checkDaveChildLossEvidence(t *testing.T, side model.CommitmentSide, differentInitial bool) {
	t.Helper()
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedDaveForeclosure(t, r).ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithAddress(*local.TournamentAddress).Build()
	root.StartInstant = local.LastBlock
	root.MaxLevel, root.Log2Step, root.Height =
		model.TournamentLevelCount, repotest.CanonicalPRTRootLog2Step, repotest.CanonicalPRTRootHeight
	root.Snapshot.Standing, root.Snapshot.AcceptsJoins = model.TournamentStandingMatchesActive, false

	rootLocal := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).WithCommitmentHash(*local.Commitment).Build()
	rootLocal.FinalStateHash, rootLocal.BlockNumber = *local.MachineHash, 12
	rootRival := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	rootRival.BlockNumber = 13
	parentOne, parentTwo := rootRival.Commitment, rootLocal.Commitment
	if side == model.CommitmentSideOne {
		parentOne, parentTwo = parentTwo, parentOne
	}
	parent := repotest.NewMatchBuilder(id).WithTournamentAddress(root.Address).WithCommitmentOne(parentOne).
		WithCommitmentTwo(parentTwo).Build()
	parent.BlockNumber = 14
	child := repotest.NewTournamentBuilder(id).WithLevel(1).WithParent(root.Address, parent.IDHash).Build()
	child.StartInstant, child.CreationEvent.BlockNumber = 20, 20
	child.MaxLevel, child.Log2Step, child.Height, child.Kind =
		model.TournamentLevelCount, 0, repotest.CanonicalPRTRootLog2Step, model.TournamentKindLeaf
	child.BaseCycle = model.Uint256{1 << repotest.CanonicalPRTRootLog2Step}
	child.Snapshot.Standing, child.Snapshot.AcceptsJoins = model.TournamentStandingMatchesActive, false
	localEnd, rivalEnd := *child.ContestedFinalStateTwo, *child.ContestedFinalStateOne
	if side == model.CommitmentSideOne {
		localEnd, rivalEnd = rivalEnd, localEnd
	}
	collection := newChildCollection(child.InitialHash, localEnd)
	if differentInitial {
		child.InitialHash = repotest.UniqueHash()
	}
	competing := repotest.NewCommitmentBuilder(id).WithTournamentAddress(child.Address).Build()
	ours := repotest.NewCommitmentBuilder(id).WithTournamentAddress(child.Address).WithCommitmentHash(collection.Opening.Root).Build()
	competing.FinalStateHash, competing.BlockNumber = rivalEnd, 22
	ours.FinalStateHash, ours.BlockNumber = localEnd, 23
	lost := repotest.NewMatchBuilder(id).WithTournamentAddress(child.Address).WithCommitmentOne(competing.Commitment).
		WithCommitmentTwo(ours.Commitment).WithWinner(model.WinnerCommitment_ONE).
		WithDeletion(model.MatchDeletionReason_STEP, 27, repotest.UniqueHash()).Build()
	lost.BlockNumber = 24
	third := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	fourth := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	third.BlockNumber, fourth.BlockNumber = 15, 16
	unrelatedParent := repotest.NewMatchBuilder(id).WithTournamentAddress(root.Address).
		WithCommitmentOne(third.Commitment).WithCommitmentTwo(fourth.Commitment).Build()
	unrelatedParent.BlockNumber = 17
	unrelated := repotest.NewTournamentBuilder(id).WithLevel(1).WithParent(root.Address, unrelatedParent.IDHash).Build()
	unrelated.StartInstant, unrelated.CreationEvent.BlockNumber = 30, 30
	unrelated.MaxLevel, unrelated.Log2Step, unrelated.Height, unrelated.Kind =
		child.MaxLevel, child.Log2Step, child.Height, child.Kind
	unrelated.BaseCycle, unrelated.InitialHash, unrelated.ContestedFinalStateTwo =
		child.BaseCycle, collection.Opening.InitialHash, &localEnd
	unrelated.Snapshot.Standing, unrelated.Snapshot.AcceptsJoins = model.TournamentStandingMatchesActive, false
	copied := repotest.NewCommitmentBuilder(id).WithTournamentAddress(unrelated.Address).
		WithCommitmentHash(collection.Opening.Root).Build()
	copied.FinalStateHash, copied.BlockNumber = collection.Opening.FinalStateHash, 31
	opponent := repotest.NewCommitmentBuilder(id).WithTournamentAddress(unrelated.Address).Build()
	opponent.FinalStateHash, opponent.BlockNumber = *unrelated.ContestedFinalStateOne, 32
	unrelatedLoss := repotest.NewMatchBuilder(id).WithTournamentAddress(unrelated.Address).
		WithCommitmentOne(opponent.Commitment).WithCommitmentTwo(copied.Commitment).WithWinner(model.WinnerCommitment_ONE).
		WithDeletion(model.MatchDeletionReason_STEP, 37, repotest.UniqueHash()).Build()
	unrelatedLoss.BlockNumber = 34

	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{
		{Tournament: root, Commitments: []*model.Commitment{rootLocal, rootRival, third, fourth},
			Matches: []*model.Match{parent, unrelatedParent}},
		{Tournament: child, Commitments: []*model.Commitment{competing, ours}, Matches: []*model.Match{lost}},
		{Tournament: unrelated, Commitments: []*model.Commitment{copied, opponent}, Matches: []*model.Match{unrelatedLoss}},
	}, 100))
	losses, err := r.ListPRTDisputeLosses(ctx, id, 100)
	require.NoError(t, err)
	require.Empty(t, losses, "a child join alone does not identify which tree the node defended")
	key := repository.ChildOpeningKey{ApplicationID: id, EpochIndex: 0, BaseCycle: child.BaseCycle}
	require.NoError(t, storeTestChildCollection(ctx, r, key, collection))
	losses, err = r.ListPRTDisputeLosses(ctx, id, 100)
	require.NoError(t, err)
	if differentInitial {
		require.Empty(t, losses, "the opening belongs to a different initial state")
		return
	}
	require.Len(t, losses, 1, "the copied commitment under an unrelated parent is not the node's loss")
	require.Equal(t, root.Address, losses[0].Root)
	require.Equal(t, child.Address, losses[0].Tournament)
	require.EqualValues(t, 1, losses[0].Level)
	require.Equal(t, ours.Commitment, losses[0].Commitment)
	require.Equal(t, lost.IDHash, losses[0].Match)
	require.Equal(t, *lost.DeletionTxHash, losses[0].Transaction)
	require.True(t, losses[0].EqualRootCompetes, "the parent is still active")

	// The rival child result now decides the parent side before its propagation transaction.
	child.Snapshot = model.TournamentSnapshot{AsOfBlock: 101, Standing: model.TournamentStandingInnerWinner,
		Candidate: &competing.Commitment, WinnerCommitment: &competing.Commitment, FinalStateHash: &competing.FinalStateHash,
		FinishedAtBlock: 101, WinnerExpiresAt: 110, ParentCommitment: &rootRival.Commitment,
		InnerResult: &model.TournamentInnerResult{Disposition: model.InnerTournamentWinner, ParentCommitment: &rootRival.Commitment,
			PausedAllowance: 9}, BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered}}
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{Tournament: child}}, 101))
	losses, err = r.ListPRTDisputeLosses(ctx, id, 101)
	require.NoError(t, err)
	require.Len(t, losses, 1)
	require.False(t, losses[0].EqualRootCompetes)
	require.Equal(t, model.TournamentStandingMatchesActive, losses[0].RootStanding)
}

func TestDaveFailedRootHasNoRemainingEqualResult(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedDaveForeclosure(t, r).ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	root := repotest.NewTournamentBuilder(id).WithAddress(*local.TournamentAddress).Build()
	root.StartInstant = local.LastBlock
	root.Snapshot = model.TournamentSnapshot{AsOfBlock: 100, FinishedAtBlock: 100, Standing: model.TournamentStandingRootFailed,
		BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionNoWinner}}
	ours := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).WithCommitmentHash(*local.Commitment).Build()
	other := repotest.NewCommitmentBuilder(id).WithTournamentAddress(root.Address).Build()
	ours.FinalStateHash, ours.BlockNumber, other.BlockNumber = *local.MachineHash, 12, 13
	match := repotest.NewMatchBuilder(id).WithTournamentAddress(root.Address).WithCommitmentOne(ours.Commitment).
		WithCommitmentTwo(other.Commitment).WithDeletion(model.MatchDeletionReason_TIMEOUT, 99, repotest.UniqueHash()).Build()
	match.BlockNumber = 14
	require.NoError(t, r.StoreTournamentEvents(ctx, id, []*repository.TournamentEventBatch{{
		Tournament: root, Commitments: []*model.Commitment{ours, other}, Matches: []*model.Match{match},
	}}, 100))
	losses, err := r.ListPRTDisputeLosses(ctx, id, 100)
	require.NoError(t, err)
	require.Len(t, losses, 1)
	require.Equal(t, model.TournamentStandingRootFailed, losses[0].RootStanding)
	require.False(t, losses[0].EqualRootCompetes)
}

func TestDaveStageWritersCheckIntervalResultAndApplication(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	local := requireProgressEpoch(t, r, 0)
	seal := successorAtForeclosure(1, 10, 0, 0)
	seal.AcceptedResult = &repository.PRTAcceptedResult{Machine: *local.MachineHash, Outputs: *local.TxBufferDataBlock}
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, progressSource(t, r), 19, 20, []repository.SealedEpoch{seal}))
	acceptance := *seal.Acceptance
	stage := repository.PRTEpochStage{Event: repository.EpochEvent{Block: acceptance.Block, TransactionHash: repotest.UniqueHash()},
		Machine: seal.AcceptedResult.Machine, Outputs: seal.AcceptedResult.Outputs}
	require.NoError(t, r.StorePRTChosenResult(ctx, *base.Deployment, 0, acceptance, stage.Machine, stage.Outputs))
	before := requireProgressEpoch(t, r, 0)
	for _, test := range []struct {
		name   string
		change func(*repository.PRTEpochStage)
	}{
		{"before seal", func(s *repository.PRTEpochStage) { s.Event.Block = before.LastBlock - 1 }},
		{"after acceptance", func(s *repository.PRTEpochStage) { s.Event.Block = acceptance.Block + 1 }},
		{"different machine", func(s *repository.PRTEpochStage) { s.Machine = repotest.UniqueHash() }},
		{"different outputs", func(s *repository.PRTEpochStage) { s.Outputs = repotest.UniqueHash() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := stage
			test.change(&invalid)
			require.ErrorIs(t, r.StorePRTEpochStage(ctx, id, invalid), repository.ErrEpochEvidenceConflict)
			epoch := requireProgressEpoch(t, r, 0)
			require.Nil(t, epoch.StagedAtBlock)
			require.Equal(t, before.ChainMachineHash, epoch.ChainMachineHash)
			require.Equal(t, before.ChainOutputsRoot, epoch.ChainOutputsRoot)
		})
	}
	windows, err := r.ListAcceptedPRTStageWindows(ctx, id, acceptance.Block, 0)
	require.NoError(t, err)
	require.Len(t, windows, 1)
	require.Equal(t, acceptance.TransactionHash, windows[0].AcceptanceTx)
	require.NoError(t, r.StorePRTEpochStage(ctx, id, stage), "a stage and acceptance can share a block")
	windows, err = r.ListAcceptedPRTStageWindows(ctx, id, acceptance.Block, 0)
	require.NoError(t, err)
	require.Empty(t, windows)
	req := repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: acceptance.Block, PRTStage: &stage,
		Deployment: base.Deployment}
	stale := stage
	stale.Machine, stale.Outputs = repotest.UniqueHash(), repotest.UniqueHash()
	req.PRTStage = &stale
	result, err := r.ReconcileEpochClaim(ctx, req)
	require.NoError(t, err, "a recorded accept supersedes the stage comparison")
	require.Equal(t, model.EpochStatus_ClaimStaged, result.Status, "the stage request has no verified acceptance locator")
	req.PRTStage, req.PRTAcceptance = nil, &acceptance
	result, err = r.ReconcileEpochClaim(ctx, req)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)
	epoch := requireProgressEpoch(t, r, 0)
	require.Equal(t, &acceptance.TransactionHash, epoch.AcceptedTransactionHash)
	require.Equal(t, before.ChainMachineHash, epoch.ChainMachineHash)
	require.Equal(t, before.ChainOutputsRoot, epoch.ChainOutputsRoot)
	require.NoError(t, r.UpdateApplicationStatus(ctx, id, model.ApplicationStatus_Corrupted, new("untrusted stored state")))
	require.ErrorIs(t, r.StorePRTEpochStage(ctx, id, stage), repository.ErrNoUpdate)
}

func TestDaveStageWriterClassifiesLockTimeoutAndRetries(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	id := seedDaveForeclosure(t, r).ApplicationID
	tx, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(tx)
	_, err = tx.Exec(ctx, `SELECT index FROM epoch WHERE application_id=$1 AND index=0 FOR NO KEY UPDATE`, id)
	require.NoError(t, err)
	stage := repository.PRTEpochStage{Event: repository.EpochEvent{Block: 14, TransactionHash: repotest.UniqueHash()}}
	err = r.StorePRTEpochStage(ctx, id, stage)
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	var diagnostic *pgconn.PgError
	require.ErrorAs(t, err, &diagnostic)
	require.Equal(t, sqlStateLockNotAvailable, diagnostic.SQLState())
	require.NoError(t, tx.Rollback(ctx))
	require.Nil(t, requireProgressEpoch(t, r, 0).StagedAtBlock)
	require.NoError(t, r.StorePRTEpochStage(ctx, id, stage))
	require.Equal(t, &stage.Event.TransactionHash, requireProgressEpoch(t, r, 0).StagedTransactionHash)
}

func TestDaveFutureStageCannotDecideCurrentVerdict(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	base := seedDaveForeclosure(t, r)
	id := base.ApplicationID
	computeProgressPRTEpoch(t, r, id, 0)
	// The observer has persisted the stage pair. A different reader still uses the preceding block.
	_, err := r.db.Exec(ctx, `UPDATE epoch SET chain_machine_hash=machine_hash,chain_outputs_root=$2,
		staged_at_block=19,staged_transaction_hash=$3 WHERE application_id=$1 AND index=0`, id,
		repotest.UniqueHash().Bytes(), repotest.UniqueHash().Bytes())
	require.NoError(t, err)
	request := repository.EpochClaimRequest{ApplicationID: id, ObservedBlock: 18,
		Deployment: base.Deployment}
	result, err := r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimComputed, result.Status)
	require.False(t, result.ApplicationDiverged)
	request.ObservedBlock = 19
	result, err = r.ReconcileEpochClaim(ctx, request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimLost, result.Status)
	require.True(t, result.ApplicationDiverged)
}
