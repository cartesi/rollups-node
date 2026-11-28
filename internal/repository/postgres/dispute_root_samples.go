// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const selectRootSample = `
	SELECT payload FROM prt_root_entry_samples
	WHERE (application_id, epoch_index, input_index, bundle_index) = ($1,$2::text::uint64,$3::text::uint64,$4::text::uint64)`

func rootSampleArgs(key repository.RootSampleKey) []any {
	return []any{key.ApplicationID, unsignedText(key.EpochIndex), unsignedText(key.InputIndex), unsignedText(key.BundleIndex)}
}

func readRootSample(ctx context.Context, reader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key repository.RootSampleKey) ([]byte, error) {
	var payload []byte
	err := reader.QueryRow(ctx, selectRootSample, rootSampleArgs(key)...).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read root entry sample %+v: %w", key, err)
	}
	return payload, nil
}

func (r *PostgresRepository) GetRootSample(ctx context.Context, key repository.RootSampleKey) ([]byte, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	sample, err := readRootSample(ctx, r.db, key)
	return sample, identifyDisputeRelation(ctx, r.db, err)
}

func (r *PostgresRepository) StoreRootSample(
	ctx context.Context, key repository.RootSampleKey, payload []byte,
) (repository.DisputeArtifactReceipt, error) {
	var receipt repository.DisputeArtifactReceipt
	if len(payload) != (1<<model.Log2StateHashesPerEntry)*sha256.Size || key.BundleIndex >= model.InputHashCollectionCapacity {
		return receipt, fmt.Errorf("invalid root entry sample shape for %+v", key)
	}
	digest := sha256.Sum256(payload)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return receipt, fmt.Errorf("begin root sample write: %w", err)
	}
	defer rollbackDeliveryTx(tx)
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return receipt, fmt.Errorf("set root sample lock timeout: %w", err)
	}
	var live bool
	err = tx.QueryRow(ctx, `
		SELECT status::text NOT IN ('CLAIM_ACCEPTED','CLAIM_LOST','CLAIM_NO_WINNER')
		FROM epoch WHERE (application_id, index) = ($1,$2::text::uint64) FOR SHARE`,
		key.ApplicationID, unsignedText(key.EpochIndex)).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !live) {
		return receipt, repository.ErrDisputeArtifactEpochTerminal
	}
	if err != nil {
		return receipt, fmt.Errorf("lock root sample epoch: %w", err)
	}
	stored, err := readRootSample(ctx, tx, key)
	if err != nil {
		return receipt, err
	}
	if stored != nil {
		if !bytes.Equal(stored, payload) {
			return receipt, repository.ErrDisputeArtifactOccupied
		}
		// No writes took place. The caller must still read the winner again.
		return repository.DisputeArtifactReceipt{Digest: digest}, nil
	}
	var returnedKey repository.RootSampleKey
	var returnedDigest []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO prt_root_entry_samples (application_id, epoch_index, input_index, bundle_index, payload)
		VALUES ($1,$2::text::uint64,$3::text::uint64,$4::text::uint64,$5)
		RETURNING application_id, epoch_index, input_index, bundle_index, pg_catalog.sha256(payload)`,
		append(rootSampleArgs(key), payload)...).
		Scan(&returnedKey.ApplicationID, &returnedKey.EpochIndex, &returnedKey.InputIndex, &returnedKey.BundleIndex, &returnedDigest)
	var serverError *pgconn.PgError
	switch {
	case errors.As(err, &serverError) && serverError.Code == "23505" && serverError.ConstraintName == "prt_root_entry_samples_pkey":
		return receipt, repository.ErrDisputeArtifactOccupied
	case errors.Is(err, pgx.ErrNoRows):
		return receipt, fmt.Errorf("missing RETURNING row: %w", repository.ErrDisputeArtifactTransport)
	case err != nil:
		return receipt, fmt.Errorf("insert root entry sample: %w", err)
	case returnedKey != key || !bytes.Equal(returnedDigest, digest[:]):
		return receipt, repository.ErrDisputeArtifactTransport
	}
	receipt = repository.DisputeArtifactReceipt{Digest: digest, Inserted: true}
	if err := tx.Commit(ctx); err != nil {
		return receipt, fmt.Errorf("commit root entry sample: %w", err)
	}
	return receipt, nil
}

// RootSampleDigest reads the bytes that SQL can access for this key. The
// result does not say whether PostgreSQL read the data from disk or cache.
func (r *PostgresRepository) RootSampleDigest(ctx context.Context, key repository.RootSampleKey) (*[32]byte, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	var digest []byte
	err := r.db.QueryRow(ctx, `
		SELECT pg_catalog.sha256(payload) FROM prt_root_entry_samples
		WHERE (application_id, epoch_index, input_index, bundle_index) = ($1,$2::text::uint64,$3::text::uint64,$4::text::uint64)`,
		rootSampleArgs(key)...).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read root entry sample digest %+v: %w", key, identifyDisputeRelation(ctx, r.db, err))
	}
	if len(digest) != sha256.Size {
		return nil, fmt.Errorf("root entry sample digest has %d bytes, want %d", len(digest), sha256.Size)
	}
	return new([sha256.Size]byte(digest)), nil
}

const sweepRootSamplesSQL = `
	WITH eligible AS MATERIALIZED (
		SELECT r.application_id, r.epoch_index, r.input_index, r.bundle_index
		FROM prt_root_entry_samples r
		JOIN epoch e ON (e.application_id, e.index) = (r.application_id, r.epoch_index)
		JOIN application a ON a.id = e.application_id AND a.enabled
		WHERE e.status = ANY($1::text[]::"EpochStatus"[])
		ORDER BY r.application_id, r.epoch_index, r.input_index, r.bundle_index
		LIMIT $2
	), removed AS (
		DELETE FROM prt_root_entry_samples r USING eligible e
		WHERE (r.application_id, r.epoch_index, r.input_index, r.bundle_index) =
		      (e.application_id, e.epoch_index, e.input_index, e.bundle_index)
		RETURNING r.application_id
	)
	SELECT application_id, count(*) FROM removed GROUP BY application_id`
