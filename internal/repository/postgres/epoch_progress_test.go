// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

// progressApplication reads the application that the fixtures of these tests
// register with the name "progress".
func progressApplication(t *testing.T, r *PostgresRepository) *model.Application {
	t.Helper()
	app, err := r.GetApplication(t.Context(), "progress")
	require.NoError(t, err)
	require.NotNil(t, app)
	return app
}

func openEpochProgressRepository(t *testing.T) *PostgresRepository {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	require.NoError(t, db.SetupTestPostgres(endpoint))
	r, err := NewPostgresRepository(t.Context(), endpoint, 4, 0)
	require.NoError(t, err)
	t.Cleanup(r.Close)
	return r.(*PostgresRepository)
}

func seedProgressApplication(t *testing.T, r *PostgresRepository, consensus model.Consensus) int64 {
	t.Helper()
	var id int64
	err := r.db.QueryRow(t.Context(), `
		INSERT INTO application(name,iapplication_address,iconsensus_address,iinputbox_address,iinputbox_block,
			template_hash,template_uri,epoch_length,consensus_type,last_input_check_block,
            last_epoch_check_block,last_output_check_block,last_tournament_check_block,processed_inputs)
		VALUES ('progress',decode(repeat('01',20),'hex'),decode(repeat('02',20),'hex'),
			decode(repeat('03',20),'hex'),1,decode(repeat('04',32),'hex'),'fixtures/template',10,$1,80,0,0,0,0)
		RETURNING id`, consensus).Scan(&id)
	require.NoError(t, err)
	_, err = r.db.Exec(t.Context(), "INSERT INTO execution_parameters(application_id,snapshot_gap_inputs) VALUES($1,1)", id)
	require.NoError(t, err)
	return id
}

func seedProgressEpoch(t *testing.T, r *PostgresRepository, appID int64, index, first, last uint64, root *common.Address) {
	t.Helper()
	var address []byte
	if root != nil {
		address = root.Bytes()
	}
	_, err := r.db.Exec(t.Context(), `
		INSERT INTO epoch(application_id,index,virtual_index,first_block,last_block,
			input_index_lower_bound,input_index_upper_bound,status,tournament_address)
		VALUES ($1,$2::text::uint64,$2::text::uint64,$3::text::uint64,$4::text::uint64,0,0,'CLOSED',$5)`,
		appID, unsignedText(index), unsignedText(first), unsignedText(last), address)
	require.NoError(t, err)
}

func requireProgressEpoch(t *testing.T, r *PostgresRepository, index uint64) *model.Epoch {
	t.Helper()
	epoch, err := r.GetEpoch(t.Context(), "progress", index)
	require.NoError(t, err)
	require.NotNil(t, epoch)
	return epoch
}

func TestClaimFactsAcceptAtForeclosureBeforeFlag(t *testing.T) {
	r := openEpochProgressRepository(t)
	appID := seedProgressApplication(t, r, model.Consensus_Authority)
	seedProgressEpoch(t, r, appID, 0, 0, 9, nil)
	seedProgressEpoch(t, r, appID, 2, 20, 29, nil)
	const foreclosureBlock = 20
	for _, service := range []string{deliveryObserverKey, deliveryClaimerKey} {
		require.NoError(t, r.SaveNodeConfigRaw(t.Context(), service, []byte(`{"DefaultBlock":"FINALIZED"}`)))
	}
	require.NoError(t, r.UpdateApplicationForeclosure(t.Context(), appID, foreclosureBlock, common.HexToHash("0xf1"), 44))
	require.NoError(t, r.UpdateApplicationStatus(t.Context(), appID, model.ApplicationStatus_Diverged, new("original reason")))

	fact := repository.ClaimFact{WindowEnd: 9, Machine: common.HexToHash("0x10"), Outputs: common.HexToHash("0x11"),
		Stage:      &repository.EpochEvent{Block: 12, TransactionHash: common.HexToHash("0x12")},
		Acceptance: &repository.EpochEvent{Block: foreclosureBlock, TransactionHash: common.HexToHash("0x13")}}
	request := repository.ForeclosureRequest{ApplicationID: appID, ObservedBlock: 44}
	before, err := r.MarkForeclosedEpochs(t.Context(), request)
	require.NoError(t, err)
	require.False(t, before.Ready)
	require.NoError(t, r.StoreClaimFacts(t.Context(), appID, 0, foreclosureBlock, []repository.ClaimFact{fact}))
	require.NoError(t, r.StoreClaimFacts(t.Context(), appID, 0, foreclosureBlock, []repository.ClaimFact{fact}))
	after, err := r.MarkForeclosedEpochs(t.Context(), request)
	require.NoError(t, err)
	require.True(t, after.Ready)
	require.EqualValues(t, 1, after.Changed)
	accepted := requireProgressEpoch(t, r, 0)
	require.Equal(t, model.EpochStatus_Closed, accepted.Status, "raw acceptance does not require computation")
	require.False(t, accepted.Foreclosed)
	require.Equal(t, fact.Acceptance.TransactionHash, *accepted.AcceptedTransactionHash)
	require.Equal(t, fact.Stage.TransactionHash, *accepted.StagedTransactionHash)
	other := requireProgressEpoch(t, r, 2)
	require.Equal(t, model.EpochStatus_Closed, other.Status)
	require.True(t, other.Foreclosed)
	_, err = r.db.Exec(t.Context(), `UPDATE epoch SET foreclosed=true WHERE application_id=$1 AND index=0`, appID)
	require.ErrorIs(t, epochEvidenceError(err), repository.ErrEpochEvidenceConflict)
}

func TestClaimFactConflictRollsBackOtherFactsAndCoverage(t *testing.T) {
	r := openEpochProgressRepository(t)
	appID := seedProgressApplication(t, r, model.Consensus_Quorum)
	seedProgressEpoch(t, r, appID, 0, 0, 9, nil)
	seedProgressEpoch(t, r, appID, 1, 10, 19, nil)
	_, err := r.db.Exec(t.Context(), `UPDATE epoch SET foreclosed=true WHERE application_id=$1 AND index=1`, appID)
	require.NoError(t, err)
	facts := []repository.ClaimFact{
		{WindowEnd: 9, Stage: &repository.EpochEvent{Block: 12, TransactionHash: common.HexToHash("0x12")}},
		{WindowEnd: 19, Stage: &repository.EpochEvent{Block: 20, TransactionHash: common.HexToHash("0x20")},
			Acceptance: &repository.EpochEvent{Block: 21, TransactionHash: common.HexToHash("0x21")}},
	}
	require.ErrorIs(t, r.StoreClaimFacts(t.Context(), appID, 0, 25, facts), repository.ErrEpochEvidenceConflict)
	require.Nil(t, requireProgressEpoch(t, r, 0).StagedAtBlock)
	require.Nil(t, requireProgressEpoch(t, r, 1).StagedAtBlock)
	through, err := r.GetEventLastCheckBlock(t.Context(), appID, model.MonitoredEvent_ClaimFacts)
	require.NoError(t, err)
	require.Zero(t, through)
}

func TestDaveSameBlockSealsCommitTogether(t *testing.T) {
	r := openEpochProgressRepository(t)
	appID := seedProgressApplication(t, r, model.Consensus_PRT)
	root := common.HexToAddress("0x123")
	seedProgressEpoch(t, r, appID, 0, 1, 10, &root)
	_, err := r.db.Exec(t.Context(), `UPDATE application SET last_epoch_check_block=10 WHERE id=$1`, appID)
	require.NoError(t, err)
	first := repository.SealedEpoch{
		Epoch: &model.Epoch{Index: 1, FirstBlock: 10, LastBlock: 20, Status: model.EpochStatus_Closed,
			TournamentAddress: new(common.HexToAddress("0x234"))},
		Acceptance: &repository.EpochEvent{Block: 20, TransactionHash: common.HexToHash("0x20")},
	}
	second := repository.SealedEpoch{
		Epoch: &model.Epoch{Index: 2, FirstBlock: 20, LastBlock: 20, Status: model.EpochStatus_Closed,
			TournamentAddress: new(common.HexToAddress("0x345"))},
		Acceptance: &repository.EpochEvent{Block: 20},
	}
	require.ErrorIs(t, r.StoreSealedEpochs(t.Context(), appID, 10, 20, []repository.SealedEpoch{first, second}),
		repository.ErrEpochEvidenceConflict)
	require.Nil(t, requireProgressEpoch(t, r, 0).AcceptedAtBlock)
	missing, err := r.GetEpoch(t.Context(), "progress", 1)
	require.NoError(t, err)
	require.Nil(t, missing)
	through, err := r.GetEventLastCheckBlock(t.Context(), appID, model.MonitoredEvent_EpochSealed)
	require.NoError(t, err)
	require.EqualValues(t, 10, through)

	second.Acceptance.TransactionHash = common.HexToHash("0x21")
	seals := []repository.SealedEpoch{first, second}
	require.NoError(t, r.StoreSealedEpochs(t.Context(), appID, 10, 20, seals))
	require.NoError(t, r.StoreSealedEpochs(t.Context(), appID, 10, 20, seals))
	require.Equal(t, first.Acceptance.TransactionHash, *requireProgressEpoch(t, r, 0).AcceptedTransactionHash)
	require.Equal(t, second.Acceptance.TransactionHash, *requireProgressEpoch(t, r, 1).AcceptedTransactionHash)
	require.Nil(t, requireProgressEpoch(t, r, 2).AcceptedAtBlock)
	through, err = r.GetEventLastCheckBlock(t.Context(), appID, model.MonitoredEvent_EpochSealed)
	require.NoError(t, err)
	require.EqualValues(t, 20, through)
}

func publishProgressEpochProof(t *testing.T, r *PostgresRepository, appID int64, index uint64) *model.Epoch {
	t.Helper()
	var htif, yielded common.Hash
	htif[16], htif[20], htif[22], htif[23] = 32, 1, 1, 2
	yielded[8] = 1
	hash := common.HexToHash("0x42")
	_, err := r.db.Exec(t.Context(), `
		UPDATE epoch SET machine_hash=$3::bytea,tx_buffer_data_block=$3::bytea,iflags_y_data_block=$4,htif_tohost_data_block=$5,
			tx_buffer_proof=array_fill($3::bytea,ARRAY[59]),iflags_y_proof=array_fill($3::bytea,ARRAY[59]),
			htif_tohost_proof=array_fill($3::bytea,ARRAY[59]),status='INPUTS_PROCESSED'
		WHERE application_id=$1 AND index=$2::text::uint64`, appID, unsignedText(index), hash.Bytes(), yielded.Bytes(), htif.Bytes())
	require.NoError(t, err)
	return &model.Epoch{ApplicationID: appID, Index: index, CalculatedOutputsRoot: &hash}
}

func TestValidatorAdmissionUsesFinalizedForeclosureAtStatementStart(t *testing.T) {
	for _, alreadyAdmitted := range []bool{false, true} {
		name := "before admission"
		if alreadyAdmitted {
			name = "after admission"
		}
		t.Run(name, func(t *testing.T) {
			r := openEpochProgressRepository(t)
			appID := seedProgressApplication(t, r, model.Consensus_Authority)
			seedProgressEpoch(t, r, appID, 1, 10, 19, nil)
			epoch := publishProgressEpochProof(t, r, appID, 1)
			require.NoError(t, r.SaveNodeConfigRaw(t.Context(), "evm-reader", []byte(`{"DefaultBlock":"FINALIZED"}`)))

			recordForeclosure := func() {
				require.NoError(t, r.UpdateApplicationForeclosure(t.Context(), appID, 19, common.HexToHash("0xf1"), 20))
			}
			if !alreadyAdmitted {
				recordForeclosure()
				require.ErrorIs(t, r.StoreClaimAndProofs(t.Context(), epoch, nil), repository.ErrApplicationNotRunnable)
				require.Equal(t, model.EpochStatus_InputsProcessed, requireProgressEpoch(t, r, 1).Status)
				return
			}

			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			result := make(chan error, 1)
			go func() {
				result <- r.StoreClaimAndProofs(t.Context(), epoch, func(ctx context.Context, _ repository.ClaimProofWriter) error {
					close(started)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-release:
						return nil
					}
				})
			}()
			select {
			case <-started:
			case err := <-result:
				require.NoError(t, err, "validator must start its proof batch")
				t.Fatal("validator did not enter proof batch")
			case <-time.After(3 * time.Second):
				t.Fatal("validator did not reach admission")
			}
			recordForeclosure()
			release <- struct{}{}
			require.NoError(t, <-result)
			require.Equal(t, model.EpochStatus_ClaimComputed, requireProgressEpoch(t, r, 1).Status)
		})
	}
}

func TestQuorumSubmissionRetainsPublicationCandidate(t *testing.T) {
	r := openEpochProgressRepository(t)
	appID := seedProgressApplication(t, r, model.Consensus_Quorum)
	seedProgressEpoch(t, r, appID, 1, 10, 19, nil)
	epoch := publishProgressEpochProof(t, r, appID, 1)
	require.NoError(t, r.StoreClaimAndProofs(t.Context(), epoch, nil))
	peer := repository.EpochEvent{Block: 22, TransactionHash: common.HexToHash("0x22")}
	require.NoError(t, r.StoreEpochSubmission(t.Context(), appID, epoch.Index, peer, nil))
	require.NoError(t, r.StoreEpochSubmission(t.Context(), appID, epoch.Index, peer, nil))
	request := repository.EpochClaimRequest{ApplicationID: appID, Index: epoch.Index, ObservedBlock: 21}
	result, err := r.ReconcileEpochClaim(t.Context(), request)
	require.NoError(t, err)
	require.False(t, result.Changed, "a vote ahead of this observation cannot advance status")
	// A fresh observer discovers the row even if it stopped just after committing the vote.
	submissions, err := r.SelectQuorumSubmissionsPage(t.Context(), repository.ClaimCursor{}, 2)
	require.NoError(t, err)
	require.Len(t, submissions.Work, 1)
	resumed := requireProgressEpoch(t, r, submissions.Work[0].Epoch.Index)
	require.Equal(t, model.EpochStatus_ClaimComputed, resumed.Status)
	require.Equal(t, &peer.Block, resumed.SubmittedAtBlock)
	request.Index, request.ObservedBlock = resumed.Index, peer.Block
	result, err = r.ReconcileEpochClaim(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_ClaimSubmitted, result.Status)
	resumed = requireProgressEpoch(t, r, resumed.Index)
	require.Equal(t, &peer.TransactionHash, resumed.SubmittedTransactionHash)
	submissions, err = r.SelectQuorumSubmissionsPage(t.Context(), repository.ClaimCursor{}, 2)
	require.NoError(t, err)
	require.Empty(t, submissions.Work)
	page, err := r.SelectClaimsToPublishPage(t.Context(), repository.ClaimCursor{}, 2)
	require.NoError(t, err)
	require.Len(t, page.Work, 1)
	require.Equal(t, epoch.Index, page.Work[0].Epoch.Index)
	require.Equal(t, model.EpochStatus_ClaimSubmitted, page.Work[0].Epoch.Status)
}

func TestFailedAQApplicationReconcilesMatchingAcceptance(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			r := openEpochProgressRepository(t)
			ctx := t.Context()
			id := seedProgressApplication(t, r, consensus)
			seedProgressEpoch(t, r, id, 0, 0, 9, nil)
			require.NoError(t, r.StoreClaimAndProofs(ctx, publishProgressEpochProof(t, r, id, 0), nil))
			local := requireProgressEpoch(t, r, 0)
			tx := common.HexToHash("0x12")
			stage := repository.EpochEvent{Block: 12, TransactionHash: tx}
			fact := repository.ClaimFact{WindowEnd: 9, Machine: *local.MachineHash, Outputs: *local.TxBufferDataBlock,
				Stage: &stage, Acceptance: &repository.EpochEvent{Block: 14, TransactionHash: common.HexToHash("0x14")}}
			require.NoError(t, r.UpdateApplicationStatus(ctx, id, model.ApplicationStatus_Failed, new("machine failed")))
			require.NoError(t, r.StoreClaimFacts(ctx, id, 0, 14, []repository.ClaimFact{fact}))
			submission := stage
			if consensus == model.Consensus_Quorum {
				submission = repository.EpochEvent{Block: 11, TransactionHash: common.HexToHash("0x11")}
			}
			require.NoError(t, r.StoreEpochSubmission(ctx, id, 0, submission, nil))
			result, err := r.ReconcileEpochClaim(ctx, repository.EpochClaimRequest{
				ApplicationID: id, Index: 0, ObservedBlock: 14,
			})
			require.NoError(t, err)
			require.Equal(t, model.EpochStatus_ClaimAccepted, result.Status)
			require.True(t, requireProgressEpoch(t, r, 0).OutputsExecutable())
			require.Equal(t, model.ApplicationStatus_Failed, progressApplication(t, r).Status)
		})
	}
}
