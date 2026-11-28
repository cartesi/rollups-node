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

func (r *PostgresRepository) GetChildOpening(ctx context.Context, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	return getChildOpening(ctx, r.db, key)
}

func getChildOpening(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	var opening repository.ChildOpening
	err := db.QueryRow(ctx, `
        SELECT root,left_node,right_node,initial_hash,final_state_hash,server_sha256,pristine_hash,library_version
        FROM prt_child_opening
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256`,
		key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String()).
		Scan(&opening.Root, &opening.Left, &opening.Right, &opening.InitialHash, &opening.FinalStateHash,
			&opening.Runtime.ServerSHA256, &opening.Runtime.PristineHash, &opening.Runtime.LibraryVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read child opening at cycle %s: %w", key.BaseCycle.ToBig(), err)
	}
	return &opening, nil
}

func (r *PostgresRepository) GetChildCollection(
	ctx context.Context, key repository.ChildOpeningKey,
) (*repository.ChildCollection, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := beginReadTx(ctx, r.db)
	if err != nil {
		return nil, fmt.Errorf("begin child collection read: %w", err)
	}
	defer rollbackDeliveryTx(tx)

	var status model.EpochStatus
	err = tx.QueryRow(ctx, `SELECT status FROM epoch WHERE application_id=$1 AND index=$2::text::uint64`,
		key.ApplicationID, unsignedText(key.EpochIndex)).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, repository.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read child epoch status: %w", err)
	}
	if status == model.EpochStatus_ClaimAccepted || status == model.EpochStatus_ClaimLost || status == model.EpochStatus_ClaimNoWinner {
		return nil, repository.ErrChildEpochTerminal
	}

	opening, err := getChildOpening(ctx, tx, key)
	if err != nil || opening == nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
        SELECT chunk_index,periods,span_root FROM prt_child_period_chunk
        WHERE application_id=$1 AND epoch_index=$2::text::uint64 AND base_cycle=$3::text::uint256
        ORDER BY chunk_index`, key.ApplicationID, unsignedText(key.EpochIndex), key.BaseCycle.ToBig().String())
	if err != nil {
		return nil, fmt.Errorf("read child period chunks: %w", err)
	}
	chunks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (repository.ChildPeriodChunk, error) {
		var chunk repository.ChildPeriodChunk
		err := row.Scan(&chunk.Index, &chunk.Periods, &chunk.SpanRoot)
		return chunk, err
	})
	if err != nil {
		return nil, fmt.Errorf("read child period chunks: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("finish child collection read: %w", err)
	}
	return &repository.ChildCollection{Opening: *opening, Chunks: chunks}, nil
}

func (r *PostgresRepository) StoreChildCollection(
	ctx context.Context, key repository.ChildOpeningKey, collection repository.ChildCollection,
) error {
	opening := collection.Opening
	if !opening.Valid() {
		return errors.New("child opening does not match its root")
	}
	if len(collection.Chunks) == 0 {
		return errors.New("child collection is missing period chunks")
	}
	const insertChunk = `
        INSERT INTO prt_child_period_chunk (application_id,epoch_index,base_cycle,chunk_index,periods,span_root)
        VALUES ($1,$2::text::uint64,$3::text::uint256,$4,$5,$6)`
	epoch := unsignedText(key.EpochIndex)
	cycle := key.BaseCycle.ToBig().String()
	batch := &pgx.Batch{}
	for index, chunk := range collection.Chunks {
		if int(chunk.Index) != index || len(chunk.Periods) == 0 || len(chunk.Periods)%common.HashLength != 0 {
			return fmt.Errorf("invalid child period chunk at index %d", index)
		}
		batch.Queue(insertChunk, key.ApplicationID, epoch, cycle, chunk.Index, chunk.Periods, chunk.SpanRoot[:])
	}

	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin child collection write: %w", err)
	}
	defer rollbackDeliveryTx(tx)

	var inserted int
	err = tx.QueryRow(ctx, `
        INSERT INTO prt_child_opening
            (application_id,epoch_index,base_cycle,root,left_node,right_node,initial_hash,final_state_hash,
             server_sha256,pristine_hash,library_version)
        VALUES ($1,$2::text::uint64,$3::text::uint256,$4,$5,$6,$7,$8,$9,$10,$11)
        ON CONFLICT DO NOTHING RETURNING 1`, key.ApplicationID, epoch, cycle,
		opening.Root[:], opening.Left[:], opening.Right[:], opening.InitialHash[:], opening.FinalStateHash[:],
		hashToBytes(opening.Runtime.ServerSHA256), hashToBytes(opening.Runtime.PristineHash), opening.Runtime.LibraryVersion).
		Scan(&inserted)
	if errors.Is(err, pgx.ErrNoRows) {
		stored, err := getChildOpening(ctx, tx, key)
		if err != nil {
			return err
		}
		if stored == nil {
			return fmt.Errorf("child opening at cycle %s disappeared during write: %w", cycle, repository.ErrNotFound)
		}
		// Provenance is diagnostic. An identical result keeps the first runtime evidence.
		stored.Runtime = repository.ChildRuntimeEvidence{}
		opening.Runtime = repository.ChildRuntimeEvidence{}
		if *stored != opening {
			return fmt.Errorf("child opening at cycle %s: %w", cycle, repository.ErrChildOpeningConflict)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("store child opening at cycle %s: %w", cycle, err)
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("store child period chunks at cycle %s: %w", cycle, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit child collection at cycle %s: %w", cycle, err)
	}
	return nil
}
