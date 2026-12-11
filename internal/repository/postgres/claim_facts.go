// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) StoreClaimFacts(
	ctx context.Context, appID int64, from, through uint64, facts []repository.ClaimFact,
) (err error) {
	defer classifyLockTimeout(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}
	var enabled bool
	var consensus model.Consensus
	var covered, inputCoverage, epochLength uint64
	err = tx.QueryRow(ctx, `SELECT enabled,consensus_type,epoch_length,last_claim_fact_check_block,last_input_check_block
        FROM application WHERE id=$1 FOR NO KEY UPDATE`, appID).
		Scan(&enabled, &consensus, &epochLength, &covered, &inputCoverage)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrNotFound
	}
	if err != nil {
		return err
	}
	if !enabled {
		return repository.ErrApplicationDisabled
	}
	if consensus == model.Consensus_PRT || from > covered || from > through || through > inputCoverage {
		return repository.ErrNoUpdate
	}
	for _, fact := range facts {
		if epochLength == 0 || fact.WindowEnd%epochLength != epochLength-1 || fact.WindowEnd >= through {
			return fmt.Errorf("%w: invalid claim window ending at %d", repository.ErrEpochEvidenceConflict, fact.WindowEnd)
		}
		if err := storeClaimFact(ctx, tx, appID, fact.WindowEnd/epochLength, from, through, covered, fact); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE application SET last_claim_fact_check_block=$2::text::uint64
        WHERE id=$1 AND last_claim_fact_check_block<$2::text::uint64`, appID, unsignedText(through))
	if err != nil {
		return fmt.Errorf("publishing claim fact coverage through %d: %w", through, err)
	}
	return tx.Commit(ctx)
}

func storeClaimFact(ctx context.Context, tx pgx.Tx, appID int64, index, from, through, covered uint64, fact repository.ClaimFact) error {
	stageLowerBound := from
	if fact.ReplacedStage != nil {
		stageLowerBound = fact.WindowEnd
	}
	if !validClaimLocator(fact.Stage, fact.WindowEnd, stageLowerBound, through) ||
		!validClaimLocator(fact.Acceptance, fact.WindowEnd, from, through) ||
		(fact.Stage == nil && fact.Acceptance == nil) {
		return fmt.Errorf("%w: invalid observed claim locator for epoch %d", repository.ErrEpochEvidenceConflict, index)
	}

	var lastBlock uint64
	var stagedAt, acceptedAt *uint64
	var stageTx, machine, outputs *common.Hash
	err := tx.QueryRow(ctx, `SELECT last_block,staged_at_block,staged_transaction_hash,
            chain_machine_hash,chain_outputs_root,accepted_at_block
        FROM epoch WHERE application_id=$1 AND index=$2::text::uint64 FOR NO KEY UPDATE`, appID, unsignedText(index)).
		Scan(&lastBlock, &stagedAt, &stageTx, &machine, &outputs, &acceptedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Complete input coverage can establish a window with no local row.
		// The independent comparator still checks such chain claims.
		return nil
	}
	if err != nil {
		return err
	}
	if lastBlock != fact.WindowEnd {
		return fmt.Errorf("%w: stored window for epoch %d ends at %d, observed %d",
			repository.ErrEpochEvidenceConflict, index, lastBlock, fact.WindowEnd)
	}
	if fact.Stage != nil && fact.Stage.Block <= covered && stagedAt == nil ||
		fact.Acceptance != nil && fact.Acceptance.Block <= covered && acceptedAt == nil {
		return fmt.Errorf("%w: a new claim fact for epoch %d falls inside certified coverage through %d",
			repository.ErrEpochEvidenceConflict, index, covered)
	}
	if fact.Stage != nil {
		if err := storeClaimStage(ctx, tx, appID, index, fact, stagedAt, stageTx); err != nil {
			return err
		}
		stagedAt, machine, outputs = &fact.Stage.Block, &fact.Machine, &fact.Outputs
	}
	if fact.Acceptance == nil {
		return nil
	}
	if stagedAt == nil || *stagedAt > fact.Acceptance.Block || machine == nil || outputs == nil ||
		*machine != fact.Machine || *outputs != fact.Outputs {
		return fmt.Errorf("%w: accept for epoch %d differs from observed stage", repository.ErrEpochEvidenceConflict, index)
	}
	return storeEpochAccept(ctx, tx, appID, index, *fact.Acceptance)
}

func validClaimLocator(event *repository.EpochEvent, windowEnd, from, through uint64) bool {
	return event == nil || (event.Block > windowEnd && event.Block > from && event.Block <= through &&
		event.TransactionHash != (common.Hash{}))
}

func storeClaimStage(ctx context.Context, tx pgx.Tx, appID int64, index uint64,
	fact repository.ClaimFact, stagedAt *uint64, stageTx *common.Hash,
) error {
	event := fact.Stage
	if fact.ReplacedStage != nil && stagedAt == nil {
		return fmt.Errorf("%w: missing original stage for epoch %d", repository.ErrEpochEvidenceConflict, index)
	}
	if stagedAt != nil && (*stagedAt != event.Block || stageTx == nil || *stageTx != event.TransactionHash) {
		if prev := fact.ReplacedStage; prev == nil || stageTx == nil || prev.Block != *stagedAt || prev.TransactionHash != *stageTx {
			return fmt.Errorf("%w: epoch %d has a different stage", repository.ErrEpochEvidenceConflict, index)
		}
	}
	_, err := tx.Exec(ctx, `UPDATE epoch
        SET staged_at_block=$3::text::uint64,staged_transaction_hash=$4,chain_machine_hash=$5,chain_outputs_root=$6
        WHERE application_id=$1 AND index=$2::text::uint64
          AND ROW(staged_at_block,staged_transaction_hash,chain_machine_hash,chain_outputs_root)
              IS DISTINCT FROM ROW($3::text::uint64,$4::bytea,$5::bytea,$6::bytea)`,
		appID, unsignedText(index), unsignedText(event.Block), event.TransactionHash.Bytes(), fact.Machine.Bytes(), fact.Outputs.Bytes())
	return epochEvidenceError(err)
}

func storeEpochAccept(ctx context.Context, tx pgx.Tx, appID int64, index uint64, event repository.EpochEvent) error {
	cmd, err := tx.Exec(ctx, `UPDATE epoch SET accepted_at_block=$3::text::uint64,accepted_transaction_hash=$4
        WHERE application_id=$1 AND index=$2::text::uint64
          AND ROW(accepted_at_block,accepted_transaction_hash) IS DISTINCT FROM ROW($3::text::uint64,$4::bytea)`,
		appID, unsignedText(index), unsignedText(event.Block), event.TransactionHash.Bytes())
	if err != nil {
		return epochEvidenceError(err)
	}
	if cmd.RowsAffected() != 0 {
		return nil
	}
	var matches bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM epoch WHERE application_id=$1 AND index=$2::text::uint64
        AND accepted_at_block=$3::text::uint64 AND accepted_transaction_hash=$4)`,
		appID, unsignedText(index), unsignedText(event.Block), event.TransactionHash.Bytes()).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%w: accept has no predecessor epoch %d", repository.ErrEpochEvidenceConflict, index)
	}
	return nil
}

func (r *PostgresRepository) RefreshEpochStage(ctx context.Context, appID int64, index uint64, fact repository.ClaimFact) (err error) {
	defer classifyLockTimeout(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	if fact.Stage == nil || fact.ReplacedStage == nil || !validClaimLocator(fact.Stage, fact.WindowEnd, fact.WindowEnd, fact.Stage.Block) {
		return fmt.Errorf("%w: invalid replacement stage", repository.ErrEpochEvidenceConflict)
	}
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}
	var stagedAt *uint64
	var stageTx *common.Hash
	err = tx.QueryRow(ctx, `SELECT e.staged_at_block,e.staged_transaction_hash
        FROM epoch e JOIN application a ON a.id=e.application_id
        WHERE a.id=$1 AND e.index=$2::text::uint64 AND e.last_block=$3::text::uint64
          AND a.enabled AND a.consensus_type IN ('AUTHORITY','QUORUM') AND e.accepted_at_block IS NULL
        FOR NO KEY UPDATE OF e`, appID, unsignedText(index), unsignedText(fact.WindowEnd)).Scan(&stagedAt, &stageTx)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrNoUpdate
	}
	if err != nil {
		return err
	}
	if err := storeClaimStage(ctx, tx, appID, index, fact, stagedAt, stageTx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
