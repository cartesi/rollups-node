// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
	"github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
)

func (r *PostgresRepository) GetChildOpening(ctx context.Context, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	t := table.PrtChildOpening
	stmt := t.SELECT(t.Root, t.LeftNode, t.RightNode, t.Conflicted).WHERE(postgres.AND(
		t.ApplicationID.EQ(postgres.Int64(key.ApplicationID)),
		t.EpochIndex.EQ(uint64Expr(key.EpochIndex)),
		t.TournamentAddress.EQ(postgres.Bytea(key.Tournament.Bytes())),
		t.Generation.EQ(postgres.Bytea(key.Generation.Bytes())),
	))
	query, args := stmt.Sql()
	var opening repository.ChildOpening
	var conflicted bool
	err := r.db.QueryRow(ctx, query, args...).Scan(&opening.Root, &opening.Left, &opening.Right, &conflicted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read child opening for %s: %w", key.Tournament, err)
	}
	if !opening.Valid() {
		return nil, fmt.Errorf("read opening for %s: stored values do not match their root: %w",
			key.Tournament, repository.ErrChildOpeningConflict)
	}
	if conflicted {
		return &opening, fmt.Errorf("read opening for %s: %w", key.Tournament, repository.ErrChildOpeningConflict)
	}
	return &opening, nil
}

func (r *PostgresRepository) StoreChildOpening(
	ctx context.Context, key repository.ChildOpeningKey, opening repository.ChildOpening,
) error {
	if !opening.Valid() {
		return fmt.Errorf("child opening for %s does not match its root", key.Tournament)
	}
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	t := table.PrtChildOpening
	stmt := t.INSERT(t.ApplicationID, t.EpochIndex, t.TournamentAddress, t.Generation, t.Root, t.LeftNode, t.RightNode).
		VALUES(key.ApplicationID, uint64Expr(key.EpochIndex), key.Tournament.Bytes(), key.Generation.Bytes(),
			opening.Root.Bytes(), opening.Left.Bytes(), opening.Right.Bytes()).
		ON_CONFLICT(t.ApplicationID, t.EpochIndex, t.TournamentAddress, t.Generation).DO_UPDATE(
		postgres.SET(t.Conflicted.SET(postgres.OR(t.Conflicted,
			t.Root.IS_DISTINCT_FROM(t.EXCLUDED.Root),
			t.LeftNode.IS_DISTINCT_FROM(t.EXCLUDED.LeftNode),
			t.RightNode.IS_DISTINCT_FROM(t.EXCLUDED.RightNode))))).
		RETURNING(t.Conflicted)
	query, args := stmt.Sql()
	var conflicted bool
	if err := r.db.QueryRow(ctx, query, args...).Scan(&conflicted); err != nil {
		return fmt.Errorf("store child opening for %s: %w", key.Tournament, err)
	}
	if conflicted {
		return fmt.Errorf("store opening for %s: %w", key.Tournament, repository.ErrChildOpeningConflict)
	}
	return nil
}
