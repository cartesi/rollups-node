// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/enum"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
)

// selectClaimsPage visits one next application, then reads its oldest row plus
// a resumed later window. A busy app cannot keep the next app off the next pass.
func (r *PostgresRepository) selectClaimsPage(
	ctx context.Context, cursor repository.ClaimCursor, limit uint64, condition postgres.BoolExpression, includeAcceptance bool,
) (repository.ClaimPage, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()

	if cursor.AfterApplicationID < 0 || limit < 2 || limit > math.MaxInt64 {
		return repository.ClaimPage{}, fmt.Errorf("claim page requires a nonnegative app cursor and a limit of at least two")
	}
	filter := repository.ApplicationFilter{Enabled: new(true),
		ConsensusTypes: []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum}}
	// Rotate over applications with work in this source. Observers keep every
	// health status; publisher cursors exclude applications that cannot send.
	next, err := r.nextClaimApplication(ctx, cursor.AfterApplicationID, condition, cursor.PublishableOnly)
	if err != nil {
		return repository.ClaimPage{}, err
	}
	if next == 0 && cursor.AfterApplicationID != 0 {
		next, err = r.nextClaimApplication(ctx, 0, condition, cursor.PublishableOnly)
		if err != nil {
			return repository.ClaimPage{}, err
		}
	}
	if next == 0 {
		return repository.ClaimPage{}, nil
	}
	apps, err := r.ListApplicationsByID(ctx, filter, next-1, next, 1)
	if err != nil || len(apps) == 0 {
		// Deletion or disabling between these reads simply leaves this pass empty.
		return repository.ClaimPage{ApplicationID: next}, err
	}
	app := apps[0]
	page := repository.ClaimPage{ApplicationID: app.ID}
	tx, err := beginReadTx(ctx, r.db)
	if err != nil {
		return page, err
	}
	defer rollbackDeliveryTx(tx)
	oldest, err := claimWindowRows(ctx, tx, app.ID, condition, nil, 1, cursor.PublishableOnly, includeAcceptance)
	if err != nil {
		return page, err
	}
	if len(oldest) == 0 {
		return page, nil
	}
	page.Work = append(page.Work, repository.ClaimWork{Application: app, Epoch: oldest[0]})
	after := oldest[0].Index
	if saved, ok := cursor.Epochs[app.ID]; ok && saved > after {
		after = saved
	}
	later, err := claimWindowRows(ctx, tx, app.ID, condition, &after, int64(limit), cursor.PublishableOnly, includeAcceptance)
	if err != nil {
		return repository.ClaimPage{}, err
	}
	if uint64(len(later)) >= limit {
		later = later[:limit-1]
		page.NextEpoch = new(later[len(later)-1].Index)
	}
	for _, epoch := range later {
		page.Work = append(page.Work, repository.ClaimWork{Application: app, Epoch: epoch})
	}
	return page, nil
}

func (r *PostgresRepository) nextClaimApplication(
	ctx context.Context, after int64, condition postgres.BoolExpression, publishableOnly bool,
) (int64, error) {
	pendingConditions := []postgres.BoolExpression{
		table.Epoch.ApplicationID.EQ(table.Application.ID),
		condition,
	}
	if publishableOnly {
		pendingConditions = append(pendingConditions, claimPublicationCondition())
	}
	pending := table.Epoch.SELECT(table.Epoch.ApplicationID).WHERE(postgres.AND(pendingConditions...))
	conditions := []postgres.BoolExpression{
		table.Application.Enabled.EQ(postgres.Bool(true)),
		table.Application.ConsensusType.IN(enum.Consensus.Authority, enum.Consensus.Quorum),
		table.Application.ID.GT(postgres.Int64(after)),
		postgres.EXISTS(pending),
	}
	stmt := table.Application.SELECT(table.Application.ID).WHERE(postgres.AND(conditions...)).
		ORDER_BY(table.Application.ID.ASC()).LIMIT(1)
	query, args := stmt.Sql()
	var id int64
	if err := r.db.QueryRow(ctx, query, args...).Scan(&id); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("selecting next claim application: %w", err)
	}
	return id, nil
}

// Discovery must not spend publisher turns on FAILED/DC, foreclosure, or a
// suffix with no permitted epoch. The domain rechecks the coherent source
// before signing and again before POST.
func claimPublicationCondition() postgres.BoolExpression {
	domain, matches := epochOutputsRootExpressions()
	return table.Application.Status.IN(enum.ApplicationStatus.Ok, enum.ApplicationStatus.GuestException,
		enum.ApplicationStatus.MachineHalted, enum.ApplicationStatus.McycleOverflow,
		enum.ApplicationStatus.UnexpectedYield).
		AND(table.Application.ForecloseBlock.EQ(uint64Expr(0))).
		AND(table.Application.ProblemEpochIndex.IS_NULL().AND(table.Application.Status.EQ(enum.ApplicationStatus.Ok)).
			OR(table.Epoch.Index.LT(table.Application.ProblemEpochIndex))).
		AND(domain).
		AND(matches)
}

func claimWindowRows(
	ctx context.Context, tx pgx.Tx, appID int64, condition postgres.BoolExpression, after *uint64, limit int64, publishableOnly bool,
	includeAcceptance bool,
) ([]*model.Epoch, error) {
	conditions := []postgres.BoolExpression{table.Epoch.ApplicationID.EQ(postgres.Int64(appID)),
		condition}
	if after != nil {
		conditions = append(conditions, table.Epoch.Index.GT(uint64Expr(*after)))
	}
	if publishableOnly {
		conditions = append(conditions, postgres.EXISTS(table.Application.SELECT(table.Application.ID).
			WHERE(table.Application.ID.EQ(table.Epoch.ApplicationID).AND(claimPublicationCondition()))))
	}
	columns := []postgres.Projection{table.Epoch.ApplicationID, table.Epoch.Index, table.Epoch.FirstBlock, table.Epoch.LastBlock,
		table.Epoch.MachineHash, table.Epoch.TxBufferDataBlock, table.Epoch.CalculatedOutputsRoot, table.Epoch.TxBufferProof,
		table.Epoch.MachineStopped,
		table.Epoch.IflagsYDataBlock, table.Epoch.IflagsYProof, table.Epoch.HtifTohostDataBlock,
		table.Epoch.HtifTohostProof, table.Epoch.Status, table.Epoch.Foreclosed, table.Epoch.AcceptedAtBlock,
		table.Epoch.StagedAtBlock, table.Epoch.VirtualIndex, table.Epoch.CreatedAt, table.Epoch.UpdatedAt}
	if includeAcceptance {
		columns = append(columns, table.Epoch.AcceptedTransactionHash, table.Epoch.ChainMachineHash, table.Epoch.ChainOutputsRoot)
	}
	stmt := table.Epoch.SELECT(columns[0], columns[1:]...).
		WHERE(postgres.AND(conditions...)).ORDER_BY(table.Epoch.Index.ASC()).LIMIT(limit)
	query, args := stmt.Sql()
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading claim window for app %d: %w", appID, err)
	}
	defer rows.Close()
	var result []*model.Epoch
	for rows.Next() {
		epoch := new(model.Epoch)
		targets := []any{&epoch.ApplicationID, &epoch.Index, &epoch.FirstBlock, &epoch.LastBlock,
			&epoch.MachineHash, &epoch.TxBufferDataBlock, &epoch.CalculatedOutputsRoot, &epoch.TxBufferProof,
			&epoch.MachineStopped,
			&epoch.IflagsYDataBlock, &epoch.IflagsYProof, &epoch.HtifTohostDataBlock, &epoch.HtifTohostProof,
			&epoch.Status, &epoch.Foreclosed, &epoch.AcceptedAtBlock, &epoch.StagedAtBlock, &epoch.VirtualIndex,
			&epoch.CreatedAt, &epoch.UpdatedAt}
		if includeAcceptance {
			targets = append(targets, &epoch.AcceptedTransactionHash, &epoch.ChainMachineHash, &epoch.ChainOutputsRoot)
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		result = append(result, epoch)
	}
	return result, rows.Err()
}

func (r *PostgresRepository) SelectClaimsToPublishPage(
	ctx context.Context, cursor repository.ClaimCursor, limit uint64,
) (repository.ClaimPage, error) {
	cursor.PublishableOnly = true
	condition := table.Epoch.CalculatedOutputsRoot.IS_NOT_NULL().
		AND(table.Epoch.AcceptedAtBlock.IS_NULL()).
		AND(postgres.NOT(table.Epoch.Foreclosed)).
		AND(postgres.RawBool("epoch.status <> 'CLAIM_LOST'"))
	return r.selectClaimsPage(ctx, cursor, limit, condition, false)
}

func (r *PostgresRepository) SelectQuorumSubmissionsPage(
	ctx context.Context, cursor repository.ClaimCursor, limit uint64,
) (repository.ClaimPage, error) {
	quorum := table.Application.SELECT(table.Application.ID).
		WHERE(table.Application.ID.EQ(table.Epoch.ApplicationID).
			AND(table.Application.ConsensusType.EQ(enum.Consensus.Quorum)))
		// A crash can leave the first equal vote committed before its status.
	awaitingVote := table.Epoch.Status.EQ(enum.EpochStatus.ClaimLost).AND(table.Epoch.SubmittedAtBlock.IS_NULL())
	condition := table.Epoch.CalculatedOutputsRoot.IS_NOT_NULL().
		AND(table.Epoch.Status.EQ(enum.EpochStatus.ClaimComputed).OR(awaitingVote)).
		AND(postgres.EXISTS(quorum))
	return r.selectClaimsPage(ctx, cursor, limit, condition, false)
}

func (r *PostgresRepository) SelectClaimDiagnosticsPage(
	ctx context.Context, cursor repository.ClaimCursor, limit uint64, provisional bool,
) (repository.ClaimPage, error) {
	settled, matches := epochOutputsRootExpressions()
	different := postgres.NOT(matches)
	condition := different.AND(settled)
	if provisional {
		openStage := table.Epoch.StagedAtBlock.IS_NOT_NULL().AND(table.Epoch.AcceptedAtBlock.IS_NULL())
		// Match the partial index predicate in this disjunction. A stage can
		// need a refresh before the local result is computed.
		condition = different.OR(openStage).AND(settled.OR(openStage))
	}
	return r.selectClaimsPage(ctx, cursor, limit, condition, true)
}

func (r *PostgresRepository) ReadCoveringClaimAcceptance(
	ctx context.Context, appID int64, from, head uint64,
) (*repository.CoveringClaimAcceptance, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	var found repository.CoveringClaimAcceptance
	err := r.db.QueryRow(ctx, `SELECT last_block, accepted_at_block, accepted_transaction_hash FROM epoch
        WHERE application_id=$1 AND last_block >= $2::text::uint64 AND accepted_at_block <= $3::text::uint64
        ORDER BY accepted_at_block,index LIMIT 1`, appID, unsignedText(from), unsignedText(head)).
		Scan(&found.WindowEnd, &found.Block, &found.TransactionHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &found, err
}
