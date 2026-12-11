// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/version"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const writeDisputeVerification = `
	INSERT INTO application_verification (application_id, kind, result, cause, block_number, node_version)
	SELECT a.id, 'DISPUTE_DEPLOYMENT', $5::"VerificationResult", $6, $7::text::uint64, $8 FROM application a
	WHERE a.id=$1 AND a.iapplication_address=$2 AND a.iconsensus_address=$3 AND a.consensus_type='PRT' AND a.enabled
	  AND a.prt_root_log2_step=$9 AND ($4::jsonb IS NULL OR EXISTS (
	    SELECT FROM node_config WHERE key='advancer-machine-identity' AND value=$4::jsonb))
	ON CONFLICT (application_id, kind) DO UPDATE SET result=excluded.result, cause=excluded.cause,
	    block_number=excluded.block_number, node_version=excluded.node_version, checked_at=now()`

const writeRegistrationMismatch = `
	INSERT INTO application_verification (application_id, kind, result, cause, block_number, node_version)
	SELECT a.id, 'REGISTRATION', 'MISMATCH', $6, $7::text::uint64, $8 FROM application a
	WHERE a.id=$1 AND a.iapplication_address=$2 AND a.iconsensus_address=$3 AND a.consensus_type='PRT'
	  AND a.iinputbox_address=$4 AND a.iinputbox_block=$5::text::uint64
	ON CONFLICT (application_id, kind) DO UPDATE SET result=excluded.result, cause=excluded.cause,
	    block_number=excluded.block_number, node_version=excluded.node_version, checked_at=now()`

const deleteRegistrationMismatch = `
	DELETE FROM application_verification v USING application a
	WHERE v.application_id=a.id AND v.kind='REGISTRATION' AND v.result='MISMATCH'
	  AND a.id=$1 AND a.iapplication_address=$2 AND a.iconsensus_address=$3 AND a.consensus_type='PRT'
	  AND a.iinputbox_address=$4 AND a.iinputbox_block=$5::text::uint64`

func (r *PostgresRepository) StoreDisputeDeploymentVerification(
	ctx context.Context, request repository.DisputeDeploymentVerification,
) error {
	if request.Result == model.VerificationVerified && len(request.MachineIdentity) == 0 {
		return repository.ErrNoUpdate
	}
	return r.writeApplicationVerification(ctx, writeDisputeVerification,
		request.Identity.ApplicationID, request.Identity.ApplicationAddress.Bytes(), request.Identity.ConsensusAddress.Bytes(),
		request.MachineIdentity, request.Result, request.Cause, unsignedText(request.Block), version.BuildVersion,
		request.Identity.PRTRootLog2Step)
}

func (r *PostgresRepository) RecordRegistrationMismatch(
	ctx context.Context, source repository.DaveInputSource, block uint64, cause string,
) error {
	return r.writeApplicationVerification(ctx, writeRegistrationMismatch,
		source.ApplicationID, source.ApplicationAddress.Bytes(), source.ConsensusAddress.Bytes(), source.InputBox.Bytes(),
		unsignedText(source.ScanFloor), cause, unsignedText(block), version.BuildVersion)
}

// DeleteRegistrationMismatch removes the REGISTRATION mismatch record of the
// checked source. No such record gives ErrNoUpdate and writes nothing.
func (r *PostgresRepository) DeleteRegistrationMismatch(ctx context.Context, source repository.DaveInputSource) error {
	return r.writeApplicationVerification(ctx, deleteRegistrationMismatch,
		source.ApplicationID, source.ApplicationAddress.Bytes(), source.ConsensusAddress.Bytes(), source.InputBox.Bytes(),
		unsignedText(source.ScanFloor))
}

func (r *PostgresRepository) writeApplicationVerification(ctx context.Context, query string, args ...any) (err error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackDeliveryTx(tx)
	defer classifyLockTimeout(&err)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, query, args...)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "application_verification_application_fkey" {
			return repository.ErrNotFound
		}
		return err
	}
	if result.RowsAffected() == 0 {
		return repository.ErrNoUpdate
	}
	return tx.Commit(ctx)
}

// All reads share one repeatable-read snapshot. The transaction closes before return.
func (r *PostgresRepository) GetDeploymentCompletionState(
	ctx context.Context, key repository.DeploymentIdentity, index uint64,
) (*repository.DeploymentCompletionState, error) {
	return r.readDeploymentCompletionState(ctx, key, index, false)
}

// GetSentryCompletionState also verifies the stop input at the exact stop epoch.
func (r *PostgresRepository) GetSentryCompletionState(
	ctx context.Context, key repository.DeploymentIdentity, index uint64,
) (*repository.DeploymentCompletionState, error) {
	return r.readDeploymentCompletionState(ctx, key, index, true)
}

func (r *PostgresRepository) readDeploymentCompletionState(
	ctx context.Context, key repository.DeploymentIdentity, index uint64, verifyStop bool,
) (*repository.DeploymentCompletionState, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := beginReadTx(ctx, r.db)
	if err != nil {
		return nil, err
	}
	defer rollbackDeliveryTx(tx)
	completion, err := readEpochCompletion(ctx, tx, key.ApplicationAddress.Hex(), index)
	if err != nil || completion == nil || completion.Application == nil {
		return nil, err
	}
	if repository.NewDeploymentIdentity(completion.Application) != key {
		return nil, repository.ErrNoUpdate
	}
	value := &repository.DeploymentCompletionState{Completion: completion}
	err = tx.QueryRow(ctx, "SELECT value FROM node_config WHERE key=$1", model.AdvancerMachineIdentityKey).Scan(&value.MachineIdentity)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if verifyStop && completion.Epoch != nil && completion.Problem != nil && index == completion.Problem.EpochIndex {
		if _, _, err := readStoppedStateProof(ctx, tx, key.ApplicationID, completion.Epoch, *completion.Problem); err != nil {
			return nil, err
		}
		value.StopProofVerified = true
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return value, nil
}

// MarkAssessedPRTCorrupted admits an integrity result against its exact assessed runtime.
func (r *PostgresRepository) MarkAssessedPRTCorrupted(
	ctx context.Context, assessment repository.DeploymentAssessment, reason string,
) error {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	identity := assessment.Identity
	result, err := r.db.Exec(ctx, `
		UPDATE application a SET status='CORRUPTED', reason=$5
		WHERE a.id=$1 AND a.iapplication_address=$2 AND a.iconsensus_address=$3 AND a.consensus_type='PRT' AND a.enabled
		  AND a.prt_root_log2_step=$6
		  AND EXISTS (SELECT FROM application_verification d, node_config machine
		    WHERE d.application_id=a.id AND d.kind='DISPUTE_DEPLOYMENT' AND d.result='VERIFIED'
		      AND machine.key='advancer-machine-identity' AND machine.value=$4::jsonb)`,
		identity.ApplicationID, identity.ApplicationAddress.Bytes(), identity.ConsensusAddress.Bytes(), assessment.MachineIdentity,
		reason, identity.PRTRootLog2Step)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return repository.ErrNoUpdate
	}
	return nil
}
