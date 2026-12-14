// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (r *PostgresRepository) SnapshotDatabaseID(ctx context.Context) (string, error) {
	var id string
	err := r.db.QueryRow(ctx, `SELECT value #>> '{}' FROM node_config WHERE key = 'snapshot_database_id'`).Scan(&id)
	return id, err
}

func (r *PostgresRepository) SnapshotAtOrBefore(
	ctx context.Context, appID int64, minimum, target uint64,
) (*repository.SnapshotReference, error) {
	if target < minimum || target == 0 {
		return nil, nil
	}
	var ref repository.SnapshotReference
	var index uint64
	err := r.db.QueryRow(ctx, `
		SELECT index, epoch_index, snapshot_uri, machine_hash
		FROM input
		WHERE epoch_application_id = $1 AND snapshot_uri IS NOT NULL
		    AND index >= $2::text::uint64 AND index <= $3::text::uint64
		ORDER BY index DESC LIMIT 1
	`, appID, unsignedText(max(minimum, 1)-1), unsignedText(target-1)).
		Scan(&index, &ref.EpochIndex, &ref.URI, &ref.MachineHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ref.Position = index + 1
	return &ref, nil
}

func unsignedText(value uint64) string { return strconv.FormatUint(value, 10) }

func (r *PostgresRepository) SnapshotCadence(ctx context.Context, appID int64, epochIndex uint64) (repository.SnapshotCadence, error) {
	var cadence repository.SnapshotCadence
	err := r.db.QueryRow(ctx, `
		SELECT e.input_index_lower_bound, coalesce(e.snapshot_gap_inputs, p.snapshot_gap_inputs),
		       e.snapshot_gap_inputs IS NOT NULL
		FROM epoch e JOIN execution_parameters p ON p.application_id = e.application_id
		WHERE e.application_id = $1 AND e.index = $2::text::uint64
	`, appID, unsignedText(epochIndex)).Scan(&cadence.EpochStart, &cadence.Gap, &cadence.Frozen)
	if !errors.Is(err, pgx.ErrNoRows) {
		return cadence, err
	}
	var exists bool
	if checkErr := r.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM application WHERE id = $1)`, appID).Scan(&exists); checkErr != nil {
		return cadence, fmt.Errorf("check application %d after cadence lookup: %w", appID, checkErr)
	}
	if !exists {
		return cadence, fmt.Errorf("%w: application %d", repository.ErrApplicationRemoved, appID)
	}
	return cadence, fmt.Errorf("snapshot cadence unavailable for application %d epoch %d: %w", appID, epochIndex, err)
}

func freezeSnapshotCadence(ctx context.Context, tx pgx.Tx, appID int64, epochIndex, inputIndex, gap uint64) error {
	command, err := tx.Exec(ctx, `
		UPDATE epoch e SET snapshot_gap_inputs = $4::text::uint64
		FROM application a
		WHERE e.application_id = $1 AND e.index = $2::text::uint64
		  AND e.input_index_lower_bound = $3::text::uint64 AND e.snapshot_gap_inputs IS NULL
		  AND a.id = e.application_id AND (a.consensus_type <> 'PRT' OR $4::text::uint64 > 0)
	`, appID, unsignedText(epochIndex), unsignedText(inputIndex), unsignedText(gap))
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return fmt.Errorf("cannot freeze snapshot cadence for application %d epoch %d at input %d", appID, epochIndex, inputIndex)
	}
	return nil
}

// registerSnapshot uses the application lock acquired by the calling
// transaction. Existing references can be reused only for the same URI and root.
func registerSnapshot(ctx context.Context, tx pgx.Tx, appID int64, position uint64, uri string, root common.Hash) error {
	if position == 0 || uri == "" {
		return repository.ErrSnapshotBoundaryRequired
	}
	command, err := tx.Exec(ctx, `
		UPDATE input SET snapshot_uri = $3
		WHERE epoch_application_id = $1 AND index = $2::text::uint64
		  AND machine_hash = $4 AND (snapshot_uri IS NULL OR snapshot_uri = $3)
	`, appID, unsignedText(position-1), uri, root.Bytes())
	if err != nil {
		return err
	}
	if command.RowsAffected() != 1 {
		return repository.ErrSnapshotReferenceChanged
	}
	return nil
}

func (r *PostgresRepository) WithSnapshotReferences(
	ctx context.Context, appID int64, reconcile func(context.Context, map[uint64]string) error,
) (err error) {
	defer classifySnapshotLock(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return err
	}
	// reconcile can return after ctx has ended. The rollback has its own
	// deadline, so it ends the transaction and releases the lock on this
	// session instead of closing the connection.
	defer rollbackDeliveryTx(tx)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return err
	}

	// The application row's lock also covers a commit an old process sent
	// before it died. Read the catalog in a separate READ COMMITTED statement.
	var locked int64
	if err := tx.QueryRow(ctx, `SELECT id FROM application WHERE id = $1 FOR SHARE`, appID).Scan(&locked); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT index, snapshot_uri FROM input WHERE epoch_application_id = $1 AND snapshot_uri IS NOT NULL
	`, appID)
	if err != nil {
		return err
	}
	references := make(map[uint64]string)
	var index uint64
	var uri string
	_, err = pgx.ForEachRow(rows, []any{&index, &uri}, func() error {
		references[index+1] = uri
		return nil
	})
	if err != nil {
		return err
	}
	if err := reconcile(ctx, references); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const latestAcceptedSnapshot = `
	SELECT input_index_upper_bound, index, machine_hash
	FROM epoch
	WHERE application_id = $1 AND status = 'CLAIM_ACCEPTED'
	ORDER BY index DESC LIMIT 1`

func (r *PostgresRepository) SnapshotReleaseReference(ctx context.Context, appID int64) (*repository.SnapshotReference, error) {
	// Avoid rebuilding an image when there are no older references to remove.
	return scanReleaseReference(r.db.QueryRow(ctx, `
		SELECT ref.input_index_upper_bound, ref.index, ref.machine_hash
		FROM (`+latestAcceptedSnapshot+`) AS ref
		WHERE ref.input_index_upper_bound > 1
		  AND EXISTS (SELECT FROM application WHERE id = $1 AND status = 'OK')
		  AND EXISTS (
			SELECT FROM input WHERE epoch_application_id = $1
			  AND snapshot_uri IS NOT NULL AND index < ref.input_index_upper_bound - 1
		)`, appID))
}

func scanReleaseReference(row pgx.Row) (*repository.SnapshotReference, error) {
	var ref repository.SnapshotReference
	if err := row.Scan(&ref.Position, &ref.EpochIndex, &ref.MachineHash); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &ref, nil
}

func (r *PostgresRepository) ReleaseSnapshots(
	ctx context.Context, appID int64, reference repository.SnapshotReference,
) (_ []repository.SnapshotBoundary, err error) {
	defer classifySnapshotLock(&err)
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return nil, err
	}
	var id int64
	if err := tx.QueryRow(ctx, `
		SELECT id FROM application WHERE id = $1 AND status = 'OK' FOR NO KEY UPDATE
	`, appID).Scan(&id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, repository.ErrApplicationNotRunnable
		}
		return nil, err
	}

	ref, err := scanReleaseReference(tx.QueryRow(ctx, latestAcceptedSnapshot, appID))
	if err != nil {
		return nil, err
	}
	if ref == nil || reference.Position == 0 || ref.Position != reference.Position ||
		ref.EpochIndex != reference.EpochIndex || ref.MachineHash != reference.MachineHash {
		return nil, repository.ErrSnapshotReferenceChanged
	}

	// Check the replacement's exact registered URI and root again before
	// clearing the old ones. The only writer holds the same application lock.
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM input
			WHERE epoch_application_id = $1 AND index = $2::text::uint64
			  AND snapshot_uri = $3 AND machine_hash = $4
		)`, appID, unsignedText(reference.Position-1), reference.URI, reference.MachineHash.Bytes()).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, repository.ErrSnapshotReferenceChanged
	}

	rows, err := tx.Query(ctx, `
		WITH older AS MATERIALIZED (
			SELECT index, snapshot_uri FROM input
			WHERE epoch_application_id = $1 AND index < $2::text::uint64 AND snapshot_uri IS NOT NULL
		)
		UPDATE input i SET snapshot_uri = NULL FROM older
		WHERE i.epoch_application_id = $1 AND i.index = older.index
		RETURNING i.index, older.snapshot_uri
	`, appID, unsignedText(reference.Position-1))
	if err != nil {
		return nil, err
	}
	released, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (repository.SnapshotBoundary, error) {
		var uri string
		var index uint64
		err := row.Scan(&index, &uri)
		return repository.SnapshotBoundary{Position: index + 1, URI: uri}, err
	})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		var pgErr *pgconn.PgError
		if errors.Is(err, pgx.ErrTxCommitRollback) || (errors.As(err, &pgErr) && pgErr.Code == "40001") {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", repository.ErrSnapshotReleaseUncertain, err)
	}
	return released, nil
}

func classifySnapshotLock(err *error) {
	var failure *pgconn.PgError
	if errors.As(*err, &failure) && failure.Code == "55P03" {
		*err = fmt.Errorf("%w: %w", repository.ErrLockTimeout, *err)
	}
}

// lockEpochSnapshotApplication locks the application row for an epoch
// publication and reads its status. A status writer updates the same row, so
// the status cannot change before the transaction ends. The lock selects the
// row by name or address. When no row matches, or the row has an ID other than
// appID, the caller's application no longer has this name or address, and the
// function returns ErrApplicationRemoved.
func lockEpochSnapshotApplication(
	ctx context.Context,
	tx pgx.Tx,
	appID int64,
	nameOrAddress string,
) (common.Hash, model.ApplicationStatus, error) {
	application := table.Application
	lock := application.SELECT(application.ID, application.TemplateHash, application.Status).
		WHERE(getWhereClauseFromNameOrAddress(nameOrAddress)).
		FOR(postgres.NO_KEY_UPDATE())
	query, args := lock.Sql()
	var lockedID int64
	var templateHash common.Hash
	var status model.ApplicationStatus
	err := tx.QueryRow(ctx, query, args...).Scan(&lockedID, &templateHash, &status)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = fmt.Errorf("%w: %s", repository.ErrApplicationRemoved, nameOrAddress)
	case err == nil && lockedID != appID:
		err = fmt.Errorf("%w: %s is application %d, not %d", repository.ErrApplicationRemoved, nameOrAddress, lockedID, appID)
	}
	return templateHash, status, err
}

func requireEpochSnapshot(
	ctx context.Context, tx pgx.Tx, appID int64, position uint64,
	boundary repository.SnapshotBoundary, root, templateHash common.Hash,
) error {
	if position != boundary.Position {
		return repository.ErrSnapshotReferenceChanged
	}
	if position == 0 {
		if boundary.URI != "" {
			return repository.ErrSnapshotReferenceChanged
		}
		if root != templateHash {
			return &repository.SnapshotProofRootMismatch{Position: position, Proof: root, Canonical: templateHash}
		}
		return nil
	}
	if boundary.URI == "" {
		return repository.ErrSnapshotBoundaryRequired
	}

	var canonical common.Hash
	var uri *string
	err := tx.QueryRow(ctx, `
		SELECT machine_hash, snapshot_uri FROM input
		WHERE epoch_application_id = $1 AND index = $2::text::uint64 AND status IN ('ACCEPTED', 'REJECTED')
	`, appID, unsignedText(position-1)).Scan(&canonical, &uri)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.ErrSnapshotBoundaryRequired
	}
	if err != nil {
		return err
	}
	if root != canonical {
		return &repository.SnapshotProofRootMismatch{Position: position, Proof: root, Canonical: canonical}
	}
	if uri != nil {
		if *uri != boundary.URI {
			return repository.ErrSnapshotReferenceChanged
		}
		return nil
	}
	return registerSnapshot(ctx, tx, appID, position, boundary.URI, root)
}
