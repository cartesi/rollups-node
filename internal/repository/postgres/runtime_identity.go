// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) StoreAdvancerMachineIdentity(
	ctx context.Context, identity model.AdvancerMachineIdentity,
) (json.RawMessage, error) {
	if err := identity.Validate(); err != nil {
		return nil, err
	}
	return r.storeRuntimeIdentity(ctx, model.AdvancerMachineIdentityKey, identity)
}

func (r *PostgresRepository) StoreAdvancerEmulatorVersion(ctx context.Context, version model.EmulatorVersion) error {
	if version == 0 {
		return fmt.Errorf("missing Advancer emulator version")
	}
	_, err := r.storeRuntimeIdentity(ctx, model.AdvancerEmulatorVersionKey, version)
	return err
}

// Return the value that preceded this write. The unique key arbitrates the
// first insert. On conflict, lock and read the existing row before updating it.
func (r *PostgresRepository) storeRuntimeIdentity(ctx context.Context, key string, value any) (_ json.RawMessage, err error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer rollbackDeliveryTx(tx)
	defer classifyLockTimeout(&err)
	if err := setLocalLockTimeout(ctx, tx); err != nil {
		return nil, err
	}
	insert, err := tx.Exec(ctx, `
		INSERT INTO node_config (key, value) VALUES ($1, $2::jsonb)
		ON CONFLICT (key) DO NOTHING`, key, raw)
	if err != nil {
		return nil, err
	}
	var previous json.RawMessage
	if insert.RowsAffected() == 0 {
		// A conflicting insert may have committed while INSERT was waiting.
		// This statement reads the committed row in a fresh snapshot.
		err = tx.QueryRow(ctx, "SELECT value FROM node_config WHERE key=$1 FOR NO KEY UPDATE", key).Scan(&previous)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `
			UPDATE node_config SET value=$2::jsonb, updated_at=now()
			WHERE key=$1 AND value IS DISTINCT FROM $2::jsonb`, key, raw)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return previous, nil
}
