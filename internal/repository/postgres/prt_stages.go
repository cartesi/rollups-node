// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) ListAcceptedPRTStageWindows(ctx context.Context, appID int64, head, fromIndex uint64) (
	[]repository.PRTStageWindow, error,
) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	const batchSize = 64
	rows, err := r.db.Query(ctx, `
        SELECT e.index,e.last_block,e.accepted_at_block,e.accepted_transaction_hash
        FROM epoch e JOIN application a ON a.id=e.application_id
        WHERE a.id=$1 AND a.consensus_type='PRT' AND a.enabled AND e.staged_at_block IS NULL
          AND e.accepted_at_block<=$2::text::uint64 AND e.tournament_address IS NOT NULL
        ORDER BY e.index < $4::text::uint64,e.index LIMIT $3`, appID, unsignedText(head), batchSize, unsignedText(fromIndex))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var windows []repository.PRTStageWindow
	for rows.Next() {
		var window repository.PRTStageWindow
		if err := rows.Scan(&window.Index, &window.From, &window.Through, &window.AcceptanceTx); err != nil {
			return nil, err
		}
		windows = append(windows, window)
	}
	return windows, rows.Err()
}

// StorePRTEpochStage owns only the stage locator. The PRT observer owns the
// chosen result and applies the local comparison after observing the locator.
func (r *PostgresRepository) StorePRTEpochStage(ctx context.Context, appID int64, stage repository.PRTEpochStage) (err error) {
	defer classifyLockTimeout(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	if stage.Event.Block == 0 || stage.Event.TransactionHash == (common.Hash{}) {
		return fmt.Errorf("%w: invalid Dave stage locator", repository.ErrEpochEvidenceConflict)
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}
	var sealBlock uint64
	var accepted, staged *uint64
	var stageTx, machine, outputs *common.Hash
	err = tx.QueryRow(ctx, `
        SELECT e.last_block,e.accepted_at_block,e.staged_at_block,e.staged_transaction_hash,e.chain_machine_hash,e.chain_outputs_root
        FROM epoch e JOIN application a ON a.id=e.application_id
        WHERE a.id=$1 AND e.index=$2::text::uint64 AND e.tournament_address IS NOT NULL
          AND a.consensus_type='PRT' AND a.enabled AND a.status<>'CORRUPTED'
        FOR NO KEY UPDATE OF e`, appID, unsignedText(stage.Index)).
		Scan(&sealBlock, &accepted, &staged, &stageTx, &machine, &outputs)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrNoUpdate
	}
	if err != nil {
		return err
	}
	if stage.Event.Block < sealBlock || accepted != nil && stage.Event.Block > *accepted ||
		machine != nil && *machine != stage.Machine || outputs != nil && *outputs != stage.Outputs {
		return fmt.Errorf("%w: Dave stage for epoch %d disagrees with its seal or known result",
			repository.ErrEpochEvidenceConflict, stage.Index)
	}
	if staged != nil && *staged == stage.Event.Block && stageTx != nil && *stageTx == stage.Event.TransactionHash {
		return tx.Commit(ctx)
	}
	_, err = tx.Exec(ctx, `UPDATE epoch SET staged_at_block=$3::text::uint64,staged_transaction_hash=$4
        WHERE application_id=$1 AND index=$2::text::uint64`, appID, unsignedText(stage.Index),
		unsignedText(stage.Event.Block), stage.Event.TransactionHash.Bytes())
	if err != nil {
		return epochEvidenceError(err)
	}
	return tx.Commit(ctx)
}

func storeObservedPRTStage(ctx context.Context, tx pgx.Tx, appID int64, stage *repository.PRTEpochStage, head uint64) error {
	if stage.Event.Block == 0 || stage.Event.Block > head || stage.Event.TransactionHash == (common.Hash{}) {
		return fmt.Errorf("%w: invalid Dave stage comparison locator", repository.ErrEpochEvidenceConflict)
	}
	tag, err := tx.Exec(ctx, `UPDATE epoch SET chain_machine_hash=$5,chain_outputs_root=$6
        WHERE application_id=$1 AND index=$2::text::uint64 AND staged_at_block=$3::text::uint64
          AND staged_transaction_hash=$4 AND accepted_at_block IS NULL`, appID, unsignedText(stage.Index), unsignedText(stage.Event.Block),
		stage.Event.TransactionHash.Bytes(), stage.Machine.Bytes(), stage.Outputs.Bytes())
	if err != nil {
		return epochEvidenceError(err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	// The seal writer can record an accept after the observer reads the stage.
	// Read again after the update so a concurrent commit is visible.
	var accepted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 AND accepted_at_block IS NOT NULL
	)`, appID, unsignedText(stage.Index)).Scan(&accepted); err != nil {
		return err
	}
	if accepted {
		return nil
	}
	return repository.ErrNoUpdate
}
