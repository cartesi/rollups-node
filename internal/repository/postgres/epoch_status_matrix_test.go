// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"fmt"
	"slices"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type resultEvidence int

const (
	unknownResult resultEvidence = iota
	equalResult
	differentResult
)

type epochEvidence struct {
	submitted, staged, accepted bool
	machine, outputs            resultEvidence
}

// EPO-1 and EPO-2 define the linear statuses and the three absorbing outcomes.
var claimProgress = []model.EpochStatus{
	model.EpochStatus_ClaimComputed, model.EpochStatus_ClaimSubmitted, model.EpochStatus_ClaimWon,
	model.EpochStatus_ClaimStaged, model.EpochStatus_ClaimAccepted,
}

func terminalClaimStatus(s model.EpochStatus) bool {
	return s == model.EpochStatus_ClaimAccepted || s == model.EpochStatus_ClaimLost || s == model.EpochStatus_ClaimNoWinner
}

func mayAdvanceClaim(from, to model.EpochStatus) bool {
	if terminalClaimStatus(from) {
		return false
	}
	return terminalClaimStatus(to) || slices.Index(claimProgress, to) > slices.Index(claimProgress, from)
}

// EPO-5 defines the evidence for each status. A PRT win can precede the observed exact-root join.
func (e epochEvidence) supports(consensus model.Consensus, status model.EpochStatus) bool {
	switch status {
	case model.EpochStatus_Open, model.EpochStatus_Closed, model.EpochStatus_InputsProcessed:
		panic("the evidence matrix starts at the computed claim")
	case model.EpochStatus_ClaimComputed:
		return true
	case model.EpochStatus_ClaimSubmitted:
		return e.submitted && consensus != model.Consensus_Authority
	case model.EpochStatus_ClaimWon:
		return consensus == model.Consensus_PRT && e.machine == equalResult && e.outputs != differentResult
	case model.EpochStatus_ClaimStaged, model.EpochStatus_ClaimAccepted:
		located := status == model.EpochStatus_ClaimStaged && e.staged || status == model.EpochStatus_ClaimAccepted && e.accepted
		return located && e.machine == equalResult && e.outputs == equalResult && (consensus == model.Consensus_PRT || e.submitted)
	case model.EpochStatus_ClaimLost:
		return e.machine == differentResult || e.outputs == differentResult
	case model.EpochStatus_ClaimNoWinner:
		return consensus == model.Consensus_PRT && e.machine == unknownResult && e.outputs == unknownResult && !e.staged && !e.accepted
	}
	panic("unexpected claim status")
}

func matrixHash(value byte) []byte {
	return common.BytesToHash([]byte{value}).Bytes()
}

func observedMatrixHash(kind resultEvidence, local byte) []byte {
	switch kind {
	case unknownResult:
		return nil
	case equalResult:
		return matrixHash(local)
	case differentResult:
		return matrixHash(local + 80)
	}
	panic("unexpected result evidence")
}

func matrixEvidenceRows() []epochEvidence {
	var rows []epochEvidence
	for submission := range 2 {
		for stage := range 2 {
			for acceptance := range 2 {
				for machine := unknownResult; machine <= differentResult; machine++ {
					for outputs := unknownResult; outputs <= differentResult; outputs++ {
						rows = append(rows, epochEvidence{submission == 1, stage == 1, acceptance == 1, machine, outputs})
					}
				}
			}
		}
	}
	return rows
}

// Every target is tried on the same valid row. Roll back successful changes and recover from constraint violations.
func checkEpochUpdate(t *testing.T, tx pgx.Tx, want bool, why string, query string, args ...any) {
	t.Helper()
	trial, err := tx.Begin(t.Context())
	require.NoError(t, err)
	tag, updateErr := trial.Exec(t.Context(), query, args...)
	require.NoError(t, trial.Rollback(t.Context()))
	if want {
		require.NoError(t, updateErr, why)
		require.EqualValues(t, 1, tag.RowsAffected(), why)
		return
	}
	var dbErr *pgconn.PgError
	require.ErrorAs(t, updateErr, &dbErr, why)
	require.Contains(t, []string{"23514", "P0001"}, dbErr.Code, "%s: %v", why, dbErr)
}

// The two local result hashes and the three transaction hashes are deliberately distinct.
func seedMatrixRow(t *testing.T, r *PostgresRepository, app *model.Application, from model.EpochStatus, e epochEvidence) pgx.Tx {
	t.Helper()
	tx, err := r.db.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { rollbackDeliveryTx(tx) })
	var tournament []byte
	if app.ConsensusType == model.Consensus_PRT {
		tournament = repotest.UniqueAddress().Bytes()
	}
	_, err = tx.Exec(t.Context(), `
		WITH p AS (SELECT array_fill($3::bytea,ARRAY[59]) AS proof)
		INSERT INTO epoch(application_id,index,virtual_index,first_block,last_block,input_index_lower_bound,input_index_upper_bound,
		    machine_hash,tx_buffer_data_block,calculated_outputs_root,tx_buffer_proof,iflags_y_data_block,iflags_y_proof,
		    htif_tohost_data_block,htif_tohost_proof,commitment,commitment_proof,tournament_address,status,
		    submitted_at_block,submitted_transaction_hash,staged_at_block,staged_transaction_hash,
		    accepted_at_block,accepted_transaction_hash,chain_machine_hash,chain_outputs_root)
		SELECT $1,0,0,1,10,0,0,$3,$4,$4,proof,$3,proof,$3,proof,
		    CASE WHEN $5::bytea IS NOT NULL THEN $3 END,CASE WHEN $5 IS NOT NULL THEN proof END,$5,$2,
		    CASE WHEN $6 THEN 5 END,CASE WHEN $6 THEN $7::bytea END,CASE WHEN $8 THEN 6 END,CASE WHEN $8 THEN $9::bytea END,
		    CASE WHEN $10 THEN 7 END,CASE WHEN $10 THEN $11::bytea END,$12,$13 FROM p`,
		app.ID, from, matrixHash(11), matrixHash(12), tournament, e.submitted, matrixHash(21), e.staged, matrixHash(22),
		e.accepted, matrixHash(23), observedMatrixHash(e.machine, 11), observedMatrixHash(e.outputs, 12))
	if err != nil {
		require.NoError(t, tx.Rollback(t.Context()))
		t.Fatalf("seed %s %s %+v: %v", app.ConsensusType, from, e, err)
	}
	return tx
}

func TestEpochStatusAndEvidenceMatrix(t *testing.T) {
	r := openEpochProgressRepository(t)
	statuses := slices.Concat(claimProgress, []model.EpochStatus{model.EpochStatus_ClaimLost, model.EpochStatus_ClaimNoWinner})
	evidence := matrixEvidenceRows()
	var checked, writerOnly int
	for _, cons := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum, model.Consensus_PRT} {
		app := repotest.NewApplicationBuilder().WithConsensus(cons).Create(t.Context(), t, r)
		for _, from := range statuses {
			for _, row := range evidence {
				if !row.supports(cons, from) {
					continue
				}
				tx := seedMatrixRow(t, r, app, from, row)
				for _, to := range statuses {
					if to == from {
						continue
					}
					if mayAdvanceClaim(from, to) && cons == model.Consensus_PRT && to == model.EpochStatus_ClaimWon &&
						row.machine == equalResult && row.outputs == differentResult {
						// The writer chooses CLAIM_LOST for this pair. The database checks only the machine for CLAIM_WON.
						writerOnly++
						continue
					}
					checkEpochUpdate(t, tx, mayAdvanceClaim(from, to) && row.supports(cons, to),
						fmt.Sprintf("%s %s -> %s %+v", cons, from, to, row),
						"UPDATE epoch SET status=$2 WHERE application_id=$1 AND index=0", app.ID, to)
					checked++
				}
				require.NoError(t, tx.Rollback(t.Context()))
			}
		}
	}
	require.Equal(t, 2640, checked)
	require.Equal(t, 12, writerOnly)
}

func TestFinalEpochStatusAbsorbsConcurrentEvidenceFill(t *testing.T) {
	r := openEpochProgressRepository(t)
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(t.Context(), t, r)
	statuses := slices.Concat(claimProgress, []model.EpochStatus{model.EpochStatus_ClaimLost, model.EpochStatus_ClaimNoWinner})
	var checked int
	for _, source := range []struct {
		status model.EpochStatus
		row    epochEvidence
	}{
		{model.EpochStatus_ClaimAccepted, epochEvidence{staged: true, accepted: true, machine: equalResult, outputs: equalResult}},
		{model.EpochStatus_ClaimLost, epochEvidence{machine: differentResult}},
		{model.EpochStatus_ClaimNoWinner, epochEvidence{}},
	} {
		tx := seedMatrixRow(t, r, app, source.status, source.row)
		for _, after := range matrixEvidenceRows() {
			if !after.submitted || source.row.machine != unknownResult && after.machine != source.row.machine ||
				source.row.outputs != unknownResult && after.outputs != source.row.outputs ||
				source.row.staged && !after.staged || source.row.accepted && !after.accepted {
				continue
			}
			for _, to := range statuses {
				if to == source.status {
					continue
				}
				checkEpochUpdate(t, tx, false, fmt.Sprintf("absorbing %s -> %s %+v", source.status, to, after), `
					UPDATE epoch SET status=$2, submitted_at_block=5, submitted_transaction_hash=$3,
					chain_machine_hash=$4, chain_outputs_root=$5, staged_at_block=CASE WHEN $6 THEN 6 END,
					staged_transaction_hash=CASE WHEN $6 THEN $7::bytea END, accepted_at_block=CASE WHEN $8 THEN 7 END,
					accepted_transaction_hash=CASE WHEN $8 THEN $9::bytea END WHERE application_id=$1 AND index=0`,
					app.ID, to, matrixHash(21), observedMatrixHash(after.machine, 11), observedMatrixHash(after.outputs, 12),
					after.staged, matrixHash(22), after.accepted, matrixHash(23))
				checked++
			}
		}
		require.NoError(t, tx.Rollback(t.Context()))
	}
	require.Equal(t, 294, checked)
}

func TestEpochEvidenceWritesAndLateSubmission(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	// A locator consists of both columns. Every update below changes one logical group only.
	groups := []struct {
		name, same, different, clear string
	}{
		{"submission", "submitted_at_block=5",
			"submitted_at_block=7,submitted_transaction_hash=machine_hash", "submitted_at_block=NULL,submitted_transaction_hash=NULL"},
		{"machine", "chain_machine_hash=machine_hash", "chain_machine_hash=tx_buffer_data_block", "chain_machine_hash=NULL"},
		{"outputs", "chain_outputs_root=tx_buffer_data_block", "chain_outputs_root=machine_hash", "chain_outputs_root=NULL"},
		{"stage", "staged_at_block=6",
			"staged_at_block=5,staged_transaction_hash=machine_hash", "staged_at_block=NULL,staged_transaction_hash=NULL"},
		{"accept", "accepted_at_block=7",
			"accepted_at_block=8,accepted_transaction_hash=machine_hash", "accepted_at_block=NULL,accepted_transaction_hash=NULL"},
	}
	var writes, fills int
	for _, cons := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum, model.Consensus_PRT} {
		app := repotest.NewApplicationBuilder().WithConsensus(cons).Create(ctx, t, r)
		for _, policy := range []string{"FINALIZED", "SAFE", "LATEST"} {
			for _, service := range []string{deliveryObserverKey, deliveryClaimerKey} {
				require.NoError(t, r.SaveNodeConfigRaw(ctx, service, []byte(fmt.Sprintf(`{"DefaultBlock":%q}`, policy))))
			}
			for _, accepted := range []bool{false, true} {
				row := epochEvidence{submitted: true, staged: true, accepted: accepted, machine: equalResult, outputs: equalResult}
				tx := seedMatrixRow(t, r, app, model.EpochStatus_ClaimComputed, row)
				for _, g := range groups {
					if g.name == "accept" && !accepted {
						continue
					}
					for _, update := range []string{g.same, g.different, g.clear} {
						want := update == g.same || g.name == "stage" && update == g.different && policy != "FINALIZED" && !accepted
						checkEpochUpdate(t, tx, want, fmt.Sprintf("%s %s accepted=%t %s", cons, policy, accepted, update),
							"UPDATE epoch SET "+update+" WHERE application_id=$1 AND index=0", app.ID)
						writes++
					}
				}
				require.NoError(t, tx.Rollback(ctx))
			}
		}
		if cons != model.Consensus_PRT {
			continue
		}
		for _, sample := range []struct {
			status model.EpochStatus
			row    epochEvidence
		}{
			{model.EpochStatus_ClaimComputed, epochEvidence{}},
			{model.EpochStatus_ClaimWon, epochEvidence{machine: equalResult}},
			{model.EpochStatus_ClaimStaged, epochEvidence{machine: equalResult, outputs: equalResult, staged: true}},
			{model.EpochStatus_ClaimAccepted, epochEvidence{machine: equalResult, outputs: equalResult, staged: true, accepted: true}},
			{model.EpochStatus_ClaimLost, epochEvidence{machine: differentResult}},
			{model.EpochStatus_ClaimNoWinner, epochEvidence{}},
		} {
			tx := seedMatrixRow(t, r, app, sample.status, sample.row)
			var status model.EpochStatus
			err := tx.QueryRow(ctx, `UPDATE epoch SET submitted_at_block=5,submitted_transaction_hash=$2
				WHERE application_id=$1 AND index=0 RETURNING status`, app.ID, matrixHash(21)).Scan(&status)
			require.NoError(t, err)
			require.Equal(t, sample.status, status)
			require.NoError(t, tx.Rollback(ctx))
			fills++
		}
	}
	require.Equal(t, 243, writes)
	require.Equal(t, 6, fills)
}
