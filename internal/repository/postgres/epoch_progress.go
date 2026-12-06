// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/appstatus"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const sqlStateLockNotAvailable = "55P03"

const markForeclosedEpochsSQL = `
WITH observation AS MATERIALIZED (
    SELECT a.id, a.status, a.foreclose_block, a.foreclose_transaction, a.last_input_check_block,
           CASE WHEN a.consensus_type = 'PRT' THEN a.last_epoch_check_block ELSE a.last_claim_fact_check_block END AS coverage,
           CASE
               WHEN NOT a.enabled THEN 'application_disabled'
               WHEN a.status IN ('FAILED','CORRUPTED') THEN 'application_health'
               WHEN a.foreclose_block = 0 THEN 'foreclosure_missing'
               WHEN a.foreclose_block > $2::text::uint64 THEN 'foreclosure_ahead_of_observation'
               WHEN NOT EXISTS (SELECT FROM node_config WHERE key = 'evm-reader' AND value->>'DefaultBlock' = 'FINALIZED')
                 OR NOT EXISTS (SELECT FROM node_config
                    WHERE key = CASE WHEN a.consensus_type = 'PRT' THEN 'prt' ELSE 'claimer' END
                      AND value->>'DefaultBlock' = 'FINALIZED') THEN 'observation_policy'
               WHEN a.consensus_type = 'PRT' AND (
                    a.iapplication_address IS DISTINCT FROM $3::bytea OR a.iconsensus_address IS DISTINCT FROM $4::bytea
                    OR NOT EXISTS (SELECT FROM application_verification d, node_config machine
                        WHERE d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
                          AND machine.key='advancer-machine-identity' AND machine.value=$5::jsonb)
               ) THEN 'deployment_admission'
               WHEN a.last_input_check_block < a.foreclose_block THEN 'input_coverage'
               WHEN (CASE WHEN a.consensus_type = 'PRT' THEN a.last_epoch_check_block ELSE a.last_claim_fact_check_block END)
                        < a.foreclose_block THEN 'consensus_coverage'
               ELSE ''
           END AS wait_cause
    FROM application a WHERE a.id = $1
), flagged AS (
    UPDATE epoch e SET foreclosed = true
    FROM observation o WHERE o.wait_cause = '' AND e.application_id = o.id AND e.first_block <= o.foreclose_block
      AND e.accepted_at_block IS NULL AND NOT e.foreclosed
    RETURNING e.index
)
SELECT wait_cause, status, foreclose_block, foreclose_transaction, last_input_check_block,
       coverage, (SELECT count(*) FROM flagged) FROM observation`

func (r *PostgresRepository) MarkForeclosedEpochs(
	ctx context.Context, request repository.ForeclosureRequest,
) (result repository.ForeclosureResult, err error) {
	const sqlStateDeadlockDetected = "40P01"
	defer classifyLockTimeout(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()

	var appAddress, consensusAddress, measuredIdentity []byte
	if request.Deployment != nil {
		if request.Deployment.Identity.ApplicationID != request.ApplicationID {
			return result, repository.ErrNoUpdate
		}
		appAddress = request.Deployment.Identity.ApplicationAddress.Bytes()
		consensusAddress = request.Deployment.Identity.ConsensusAddress.Bytes()
		measuredIdentity = request.Deployment.MachineIdentity
	}
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return result, err
	}
	defer rollbackDeliveryTx(tx)
	if err = setLocalLockTimeout(ctx, tx); err != nil {
		return result, err
	}
	// The application and coverage use the UPDATE's snapshot. Never lock the
	// application row while waiting for an epoch's validator transaction.
	err = tx.QueryRow(ctx, markForeclosedEpochsSQL, request.ApplicationID, unsignedText(request.ObservedBlock),
		appAddress, consensusAddress, measuredIdentity).
		Scan(&result.WaitCause, &result.ApplicationStatus, &result.Block, &result.TransactionHash, &result.InputCoverage,
			&result.ConsensusCoverage, &result.Changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ForeclosureResult{}, repository.ErrNotFound
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == sqlStateDeadlockDetected {
			return repository.ForeclosureResult{}, fmt.Errorf("%w: %w", repository.ErrLockTimeout, err)
		}
		return repository.ForeclosureResult{}, fmt.Errorf("marking foreclosed epochs for app %d: %w", request.ApplicationID, err)
	}
	if err = tx.Commit(ctx); err != nil {
		return repository.ForeclosureResult{}, err
	}
	result.Ready = result.WaitCause == ""
	return result, nil
}

type lockTimeoutError struct {
	cause error
}

func (e lockTimeoutError) Error() string {
	return repository.ErrLockTimeout.Error() + ": " + e.cause.Error()
}

// A lock timeout is one retry cause. As also exposes its database diagnostic.
func (e lockTimeoutError) Unwrap() error      { return repository.ErrLockTimeout }
func (e lockTimeoutError) As(target any) bool { return errors.As(e.cause, target) }

func classifyLockTimeout(err *error) {
	var pgErr *pgconn.PgError
	if errors.As(*err, &pgErr) && pgErr.Code == sqlStateLockNotAvailable {
		*err = lockTimeoutError{cause: *err}
	}
}

func epochEvidenceError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23514" &&
		(pgErr.ConstraintName == "epoch_foreclosed_accept_check" || pgErr.ConstraintName == "epoch_evidence_immutable") {
		return fmt.Errorf("%w: %w", repository.ErrEpochEvidenceConflict, err)
	}
	return err
}

func (r *PostgresRepository) StoreEpochSubmission(ctx context.Context, appID int64, index uint64,
	event repository.EpochEvent, deployment *repository.DeploymentAssessment,
) error {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	if event.Block == 0 || event.TransactionHash == (common.Hash{}) {
		return fmt.Errorf("%w: invalid submission locator", repository.ErrEpochEvidenceConflict)
	}
	var address, consensus, measuredIdentity []byte
	if deployment != nil {
		if deployment.Identity.ApplicationID != appID {
			return repository.ErrNoUpdate
		}
		address, consensus = deployment.Identity.ApplicationAddress.Bytes(), deployment.Identity.ConsensusAddress.Bytes()
		measuredIdentity = deployment.MachineIdentity
	}
	var admitted bool
	err := r.db.QueryRow(ctx, `
        WITH source AS MATERIALIZED (
            SELECT e.application_id,e.index,e.submitted_at_block,e.submitted_transaction_hash
            FROM epoch e JOIN application a ON a.id=e.application_id
            WHERE e.application_id=$1 AND e.index=$2::text::uint64 AND e.calculated_outputs_root IS NOT NULL
              AND a.enabled AND a.status != 'CORRUPTED'
              AND (a.status != 'FAILED' OR (a.consensus_type IN ('AUTHORITY','QUORUM') AND a.foreclose_block = 0))
              AND (a.consensus_type!='PRT' AND $5::bytea IS NULL OR
                a.consensus_type='PRT' AND a.iapplication_address=$5 AND a.iconsensus_address=$6 AND EXISTS (
                    SELECT FROM application_verification d, node_config machine
                    WHERE d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
                      AND machine.key='advancer-machine-identity' AND machine.value=$7::jsonb))
        ), written AS (
            UPDATE epoch e SET submitted_at_block=$3::text::uint64,submitted_transaction_hash=$4
            FROM source s WHERE e.application_id=s.application_id AND e.index=s.index
              AND ROW(e.submitted_at_block,e.submitted_transaction_hash)
                IS DISTINCT FROM ROW($3::text::uint64,$4::bytea)
            RETURNING e.index
        )
        SELECT EXISTS(SELECT FROM source) OR EXISTS(SELECT FROM written)`,
		appID, unsignedText(index), unsignedText(event.Block), event.TransactionHash.Bytes(), address, consensus, measuredIdentity).
		Scan(&admitted)
	if err != nil {
		return epochEvidenceError(err)
	}
	if !admitted {
		return repository.ErrNoUpdate
	}
	return nil
}

func (r *PostgresRepository) FindRootJoinByCommitment(
	ctx context.Context, appID int64, index uint64, root common.Address, commitment, machine common.Hash, head uint64,
) (*repository.EpochEvent, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	var event repository.EpochEvent
	var finalState common.Hash
	err := r.db.QueryRow(ctx, `
        SELECT c.block_number,c.tx_hash,c.final_state_hash FROM commitments c
        JOIN tournaments t ON t.application_id=c.application_id AND t.epoch_index=c.epoch_index
                          AND t.address=c.tournament_address AND t.level=0
        WHERE c.application_id=$1 AND c.epoch_index=$2::text::uint64 AND c.tournament_address=$3
          AND c.commitment=$4 AND c.block_number<=t.as_of_block AND c.block_number<=$5::text::uint64`,
		appID, unsignedText(index), root.Bytes(), commitment.Bytes(), unsignedText(head)).
		Scan(&event.Block, &event.TransactionHash, &finalState)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading exact Dave root join: %w", err)
	}
	if finalState != machine {
		return nil, fmt.Errorf("%w: epoch %d exact root join has a different final state", repository.ErrEpochEvidenceConflict, index)
	}
	return &event, nil
}

// ListAcceptedPRTSubmissions reads covered exact joins for accepted epochs with no locator.
// The lateral lookup uses the full commitment key before checking the root's stored coverage.
func (r *PostgresRepository) ListAcceptedPRTSubmissions(
	ctx context.Context, appID int64, head uint64,
) ([]repository.EpochSubmission, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	rows, err := r.db.Query(ctx, `
        SELECT e.index,e.machine_hash,c.final_state_hash,c.block_number,c.tx_hash
        FROM epoch e
        JOIN LATERAL (
            SELECT c.final_state_hash,c.block_number,c.tx_hash FROM commitments c
            WHERE (c.application_id,c.epoch_index,c.tournament_address,c.commitment)=
                  (e.application_id,e.index,e.tournament_address,e.commitment)
              AND c.block_number<=$2::text::uint64
            LIMIT 1
        ) c ON true
        JOIN tournaments t ON (t.application_id,t.epoch_index,t.address)=(e.application_id,e.index,e.tournament_address)
        WHERE e.application_id=$1 AND e.status='CLAIM_ACCEPTED' AND e.submitted_at_block IS NULL
          AND t.level=0 AND c.block_number<=t.as_of_block
        ORDER BY e.index`, appID, unsignedText(head))
	if err != nil {
		return nil, fmt.Errorf("reading Dave submissions after acceptance: %w", err)
	}
	defer rows.Close()
	var submissions []repository.EpochSubmission
	for rows.Next() {
		var submission repository.EpochSubmission
		var local, finalState common.Hash
		if err := rows.Scan(&submission.Index, &local, &finalState,
			&submission.Event.Block, &submission.Event.TransactionHash); err != nil {
			return nil, fmt.Errorf("reading Dave submissions after acceptance: %w", err)
		}
		if finalState != local {
			return nil, fmt.Errorf("%w: epoch %d exact root join has a different final state",
				repository.ErrEpochEvidenceConflict, submission.Index)
		}
		submissions = append(submissions, submission)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading Dave submissions after acceptance: %w", err)
	}
	return submissions, nil
}

func (r *PostgresRepository) StorePRTChosenResult(
	ctx context.Context, deployment repository.DeploymentAssessment, index uint64,
	acceptance repository.EpochEvent, machine, outputs common.Hash,
) error {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	var admitted bool
	err := r.db.QueryRow(ctx, `
        WITH source AS MATERIALIZED (
            SELECT e.application_id,e.index FROM epoch e
            JOIN application a ON a.id=e.application_id
            JOIN application_verification d ON d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
            JOIN node_config measured ON measured.key='advancer-machine-identity'
            WHERE a.id=$1 AND e.index=$2::text::uint64
              AND a.iapplication_address=$3 AND a.iconsensus_address=$4 AND a.consensus_type='PRT'
              AND a.enabled AND a.status NOT IN ('FAILED','CORRUPTED')
              AND e.accepted_at_block=$5::text::uint64 AND e.accepted_transaction_hash=$6
              AND a.prt_root_log2_step=$10 AND measured.value=$9::jsonb
        ), written AS (
            UPDATE epoch e SET chain_machine_hash=$7,chain_outputs_root=$8
            FROM source s WHERE e.application_id=s.application_id AND e.index=s.index
              AND ROW(e.chain_machine_hash,e.chain_outputs_root) IS DISTINCT FROM ROW($7::bytea,$8::bytea)
            RETURNING e.index
        )
        SELECT EXISTS(SELECT FROM source) OR EXISTS(SELECT FROM written)`,
		deployment.Identity.ApplicationID, unsignedText(index), deployment.Identity.ApplicationAddress.Bytes(),
		deployment.Identity.ConsensusAddress.Bytes(),
		unsignedText(acceptance.Block), acceptance.TransactionHash.Bytes(), machine.Bytes(), outputs.Bytes(),
		deployment.MachineIdentity, deployment.Identity.PRTRootLog2Step).
		Scan(&admitted)
	if err != nil {
		return epochEvidenceError(err)
	}
	if !admitted {
		return repository.ErrNoUpdate
	}
	return nil
}

func (r *PostgresRepository) ReconcileEpochClaim(
	ctx context.Context, request repository.EpochClaimRequest,
) (result repository.EpochClaimResult, err error) {
	defer classifyLockTimeout(&err)
	appID, index, reason := request.ApplicationID, request.Index, request.Reason
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return result, err
	}

	var enabled bool
	var health model.ApplicationStatus
	var consensus model.Consensus
	var forecloseBlock uint64
	err = tx.QueryRow(ctx, `
        SELECT enabled,status,consensus_type,foreclose_block FROM application WHERE id=$1 FOR NO KEY UPDATE`,
		appID).Scan(&enabled, &health, &consensus, &forecloseBlock)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, repository.ErrNotFound
	}
	if err != nil {
		return result, err
	}
	if !enabled || health == model.ApplicationStatus_Corrupted ||
		(health == model.ApplicationStatus_Failed && (forecloseBlock != 0 || consensus == model.Consensus_PRT)) {
		return result, nil
	}

	var e model.Epoch
	err = tx.QueryRow(ctx, `
        SELECT status,machine_hash,tx_buffer_data_block,calculated_outputs_root,
            chain_machine_hash,chain_outputs_root,submitted_at_block,staged_at_block,accepted_at_block,accepted_transaction_hash
        FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE`,
		appID, unsignedText(index)).Scan(&e.Status, &e.MachineHash, &e.TxBufferDataBlock, &e.CalculatedOutputsRoot,
		&e.ChainMachineHash, &e.ChainOutputsRoot, &e.SubmittedAtBlock, &e.StagedAtBlock, &e.AcceptedAtBlock, &e.AcceptedTransactionHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return result, repository.ErrNotFound
	}
	if err != nil {
		return result, err
	}
	if consensus == model.Consensus_PRT {
		if request.Deployment == nil || request.Deployment.Identity.ApplicationID != appID {
			return result, repository.ErrNoUpdate
		}
		admitted, err := prtEpochAdmission(ctx, tx, *request.Deployment)
		if err != nil {
			return result, err
		}
		if !admitted {
			return result, repository.ErrNoUpdate
		}
		// A root can have completed while admission was pending. Use its
		// committed interval to fill the same evidence after admission.
		if request.BackfillRoot {
			if err := storeObservedRootResult(ctx, tx, *request.Deployment, index, request.ObservedBlock); err != nil {
				return result, err
			}
		}
		if stage := request.PRTStage; stage != nil {
			if stage.Index != index {
				return result, fmt.Errorf("%w: Dave stage compares a different epoch", repository.ErrEpochEvidenceConflict)
			}
			if err := storeObservedPRTStage(ctx, tx, appID, stage, request.ObservedBlock); err != nil {
				return result, err
			}
		}
		if request.BackfillRoot || request.PRTStage != nil {
			err = tx.QueryRow(ctx, `SELECT chain_machine_hash,chain_outputs_root
                FROM epoch WHERE application_id=$1 AND index=$2::text::uint64`,
				appID, unsignedText(index)).Scan(&e.ChainMachineHash, &e.ChainOutputsRoot)
			if err != nil {
				return result, err
			}
		}
	}
	head := request.ObservedBlock
	var rootFailed bool
	if consensus == model.Consensus_PRT && request.BackfillRoot && e.CalculatedOutputsRoot != nil &&
		e.ChainMachineHash == nil && e.ChainOutputsRoot == nil && e.StagedAtBlock == nil && e.AcceptedAtBlock == nil {
		err = tx.QueryRow(ctx, `SELECT EXISTS(
            SELECT FROM epoch e JOIN tournaments t ON t.application_id=e.application_id
                AND t.epoch_index=e.index AND t.address=e.tournament_address AND t.level=0
            WHERE e.application_id=$1 AND e.index=$2::text::uint64 AND t.standing='ROOT_FAILED'
              AND t.finished_at_block<=t.as_of_block AND t.as_of_block<=$3::text::uint64)`,
			appID, unsignedText(index), unsignedText(head)).Scan(&rootFailed)
		if err != nil {
			return result, err
		}
	}
	// The evidence on this row can have come from a newer observation.
	// A lagging or reorganized reader must wait for its own view to cover it.
	if e.SubmittedAtBlock != nil && *e.SubmittedAtBlock > head {
		e.SubmittedAtBlock = nil
	}
	if e.StagedAtBlock != nil && *e.StagedAtBlock > head {
		e.StagedAtBlock = nil
		if consensus != model.Consensus_PRT {
			e.ChainMachineHash, e.ChainOutputsRoot = nil, nil
		} else if e.AcceptedAtBlock == nil || *e.AcceptedAtBlock > head {
			e.ChainOutputsRoot = nil
		}
	}
	if e.AcceptedAtBlock != nil && *e.AcceptedAtBlock > head {
		e.AcceptedAtBlock = nil
		if consensus == model.Consensus_PRT {
			e.ChainOutputsRoot = nil
		}
	}
	if consensus == model.Consensus_PRT && e.ChainMachineHash != nil &&
		(e.AcceptedAtBlock == nil && e.StagedAtBlock == nil || e.ChainOutputsRoot == nil) {
		var covered bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(
            SELECT FROM epoch e JOIN tournaments t ON t.application_id=e.application_id
                AND t.epoch_index=e.index AND t.address=e.tournament_address AND t.level=0
            WHERE e.application_id=$1 AND e.index=$2::text::uint64 AND t.standing='ROOT_WINNER'
              AND t.finished_at_block<=t.as_of_block AND t.as_of_block<=$3::text::uint64
              AND t.final_state_hash=e.chain_machine_hash)`, appID, unsignedText(index), unsignedText(head)).Scan(&covered)
		if err != nil {
			return result, err
		}
		if !covered {
			e.ChainMachineHash = nil
		}
	}
	// The seal reader can publish a locator during this comparison. The
	// stage pair alone cannot prove that the new locator accepted that pair.
	if acceptance := request.PRTAcceptance; consensus == model.Consensus_PRT && e.AcceptedAtBlock != nil &&
		(acceptance == nil || *e.AcceptedAtBlock != acceptance.Block ||
			e.AcceptedTransactionHash == nil || *e.AcceptedTransactionHash != acceptance.TransactionHash) {
		e.AcceptedAtBlock = nil
	}
	result.Status = e.Status
	next := observedEpochStatus(&e, consensus, rootFailed)
	if next == e.Status {
		return result, tx.Commit(ctx)
	}
	_, err = tx.Exec(ctx, `UPDATE epoch SET status=$3 WHERE application_id=$1 AND index=$2::text::uint64`,
		appID, unsignedText(index), next)
	if err != nil {
		return result, epochEvidenceError(err)
	}
	if next == model.EpochStatus_ClaimLost {
		if reason == "" || consensus == model.Consensus_PRT {
			reason = fmt.Sprintf("epoch %d has a different on-chain result: local machine=%v outputs=%v, chain machine=%v outputs=%v",
				index, e.MachineHash, e.TxBufferDataBlock, e.ChainMachineHash, e.ChainOutputsRoot)
		}
		result.Reason = appstatus.NormalizeReason(reason)
		if health != model.ApplicationStatus_Diverged {
			_, err = tx.Exec(ctx, `UPDATE application SET status='DIVERGED',reason=$2 WHERE id=$1`, appID, result.Reason)
			if err != nil {
				return result, err
			}
			result.ApplicationDiverged = true
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return repository.EpochClaimResult{}, err
	}
	result.Status, result.Changed = next, true
	return result, nil
}

func observedEpochStatus(e *model.Epoch, consensus model.Consensus, rootFailed bool) model.EpochStatus {
	if e.CalculatedOutputsRoot == nil || e.Status == model.EpochStatus_ClaimAccepted ||
		e.Status == model.EpochStatus_ClaimLost || e.Status == model.EpochStatus_ClaimNoWinner {
		return e.Status
	}
	machineKnown := e.MachineHash != nil && e.ChainMachineHash != nil
	outputsKnown := e.TxBufferDataBlock != nil && e.ChainOutputsRoot != nil
	if machineKnown && *e.MachineHash != *e.ChainMachineHash || outputsKnown && *e.TxBufferDataBlock != *e.ChainOutputsRoot {
		return model.EpochStatus_ClaimLost
	}
	if machineKnown && outputsKnown {
		if e.AcceptedAtBlock != nil && (consensus == model.Consensus_PRT || e.SubmittedAtBlock != nil) {
			return model.EpochStatus_ClaimAccepted
		}
		if e.StagedAtBlock != nil && (consensus == model.Consensus_PRT || e.SubmittedAtBlock != nil) {
			return model.EpochStatus_ClaimStaged
		}
	}
	if consensus == model.Consensus_PRT {
		if machineKnown && e.Status != model.EpochStatus_ClaimStaged {
			return model.EpochStatus_ClaimWon
		}
		if rootFailed {
			return model.EpochStatus_ClaimNoWinner
		}
	}
	if (consensus == model.Consensus_PRT || consensus == model.Consensus_Quorum) &&
		e.SubmittedAtBlock != nil && e.Status == model.EpochStatus_ClaimComputed {
		return model.EpochStatus_ClaimSubmitted
	}
	return e.Status
}

func prtEpochAdmission(ctx context.Context, tx pgx.Tx, assessment repository.DeploymentAssessment) (bool, error) {
	var admitted bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
        SELECT FROM application a JOIN application_verification d
          ON d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
            JOIN node_config measured ON measured.key='advancer-machine-identity'
        WHERE a.id=$1 AND a.iapplication_address=$2 AND a.iconsensus_address=$3 AND a.enabled AND a.consensus_type='PRT'
          AND a.status NOT IN ('FAILED','CORRUPTED') AND measured.value=$4::jsonb
        )`, assessment.Identity.ApplicationID, assessment.Identity.ApplicationAddress.Bytes(),
		assessment.Identity.ConsensusAddress.Bytes(), assessment.MachineIdentity).Scan(&admitted)
	return admitted, err
}

func storeObservedRootResult(ctx context.Context, tx pgx.Tx, assessment repository.DeploymentAssessment, index, through uint64) error {
	_, err := tx.Exec(ctx, `UPDATE epoch e SET chain_machine_hash=t.final_state_hash
        FROM tournaments t JOIN application a ON a.id=t.application_id
        JOIN application_verification d ON d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
            JOIN node_config measured ON measured.key='advancer-machine-identity'
        WHERE e.application_id=$1 AND e.index=$2::text::uint64 AND a.id=e.application_id AND t.epoch_index=e.index
          AND a.iapplication_address=$3 AND a.iconsensus_address=$4 AND a.consensus_type='PRT'
          AND a.prt_root_log2_step=$7 AND measured.value=$5::jsonb
          AND a.enabled AND a.status NOT IN ('FAILED','CORRUPTED') AND t.level=0 AND t.address=e.tournament_address
          AND t.standing='ROOT_WINNER' AND t.as_of_block<=$6::text::uint64
          AND e.chain_machine_hash IS DISTINCT FROM t.final_state_hash`,
		assessment.Identity.ApplicationID, unsignedText(index), assessment.Identity.ApplicationAddress.Bytes(),
		assessment.Identity.ConsensusAddress.Bytes(), assessment.MachineIdentity, unsignedText(through),
		assessment.Identity.PRTRootLog2Step)
	return epochEvidenceError(err)
}
