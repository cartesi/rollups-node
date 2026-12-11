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

func (r *PostgresRepository) GetRootSample(ctx context.Context, key repository.RootSampleKey) ([]byte, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	var payload []byte
	err := r.db.QueryRow(ctx, selectRootSample, rootSampleArgs(key)...).Scan(&payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read root entry sample %+v: %w", key, identifyDisputeRelation(ctx, r.db, err))
	}
	return payload, nil
}

// The statement receives the whole payload, then locks the epoch FOR SHARE.
// The payload has 32 << (44 - log2step) bytes, one hash per sample.
// The gate columns are NULL without an epoch row. The match column is NULL
// when the statement does not compare a stored row. The key and digest are
// NULL without an insert.
const storeRootSampleSQL = `
	WITH gate AS MATERIALIZED (
		SELECT e.status = ANY($6::text[]::"EpochStatus"[]) AS terminal,
		       COALESCE(octet_length($5::bytea) = (32 << (44 - a.prt_root_log2_step)), false) AS valid_shape
		FROM epoch e JOIN application a ON a.id=e.application_id
		WHERE e.application_id=$1 AND e.index=$2::text::uint64
		FOR SHARE OF e
	), existing AS MATERIALIZED (
		SELECT s.payload = $5 AS matches
		FROM prt_root_entry_samples s, gate
		WHERE NOT gate.terminal AND gate.valid_shape
		  AND (s.application_id,s.epoch_index,s.input_index,s.bundle_index) =
		      ($1,$2::text::uint64,$3::text::uint64,$4::text::uint64)
	), inserted AS (
		INSERT INTO prt_root_entry_samples (application_id,epoch_index,input_index,bundle_index,payload)
		SELECT $1,$2::text::uint64,$3::text::uint64,$4::text::uint64,$5 FROM gate
		WHERE NOT terminal AND valid_shape AND NOT EXISTS (SELECT 1 FROM existing)
		RETURNING application_id,epoch_index,input_index,bundle_index,pg_catalog.sha256(payload) AS digest
	)
	SELECT (SELECT terminal FROM gate), (SELECT valid_shape FROM gate), (SELECT matches FROM existing),
	       i.application_id, i.epoch_index::text, i.input_index::text, i.bundle_index::text, i.digest
	FROM (SELECT 1) AS result LEFT JOIN inserted i ON true`

func (r *PostgresRepository) StoreRootSample(
	ctx context.Context, key repository.RootSampleKey, payload []byte,
) (_ repository.DisputeArtifactReceipt, err error) {
	defer classifyLockTimeout(&err)
	var empty repository.DisputeArtifactReceipt
	if len(payload) < sha256.Size<<model.MinPRTBundleHeight || len(payload) > sha256.Size<<model.MaxPRTBundleHeight ||
		key.BundleIndex >= model.InputHashCollectionCapacity {
		return empty, fmt.Errorf("invalid root entry sample shape for %+v", key)
	}
	digest := sha256.Sum256(payload)
	tx, err := r.beginChildTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return empty, fmt.Errorf("begin root sample write: %w", err)
	}
	defer tx.rollback()
	// PostgreSQL receives the complete payload before the statement locks
	// the epoch. Allow the transfer to use the original operation deadline.
	if err := tx.extendIdleLimit(); err != nil {
		return empty, err
	}

	var terminal, validShape, samePayload *bool
	var appID *int64
	var epoch, input, bundle *string
	var returnedDigest []byte
	err = tx.QueryRow(tx.ctx, storeRootSampleSQL, append(rootSampleArgs(key), payload, terminalChildEpochStatuses)...).
		Scan(&terminal, &validShape, &samePayload, &appID, &epoch, &input, &bundle, &returnedDigest)
	if err != nil {
		var conflict *pgconn.PgError
		if errors.As(err, &conflict) && conflict.Code == "23505" && conflict.ConstraintName == "prt_root_entry_samples_pkey" {
			return empty, repository.ErrDisputeArtifactOccupied
		}
		return empty, fmt.Errorf("write root entry sample: %w", err)
	}
	// No epoch row gives NULL gate columns. A missing epoch cannot take a sample, so report it as closed.
	if terminal == nil || *terminal {
		return empty, repository.ErrDisputeArtifactEpochTerminal
	}
	if validShape == nil || !*validShape {
		return empty, fmt.Errorf("invalid root entry sample shape for %+v", key)
	}
	if samePayload != nil {
		if !*samePayload {
			return empty, repository.ErrDisputeArtifactOccupied
		}
		// The caller must still read the winner again.
		return repository.DisputeArtifactReceipt{Digest: digest}, nil
	}
	if appID == nil || *appID != key.ApplicationID || epoch == nil || *epoch != unsignedText(key.EpochIndex) ||
		input == nil || *input != unsignedText(key.InputIndex) || bundle == nil || *bundle != unsignedText(key.BundleIndex) ||
		!bytes.Equal(returnedDigest, digest[:]) {
		return empty, repository.ErrDisputeArtifactTransport
	}
	receipt := repository.DisputeArtifactReceipt{Digest: digest, Inserted: true}
	return receipt, commitChildWrite(tx.ctx, tx)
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
