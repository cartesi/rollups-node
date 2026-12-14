// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
)

// Keep loss attribution tied to the root actually computed by the node. A
// child opening qualifies only below that root's side of the parent match.
func (r *PostgresRepository) ListPRTDisputeLosses(ctx context.Context, appID int64, head uint64) ([]repository.PRTDisputeLoss, error) {
	ctx, cancel := beginDatabaseOperation(ctx)
	defer cancel()
	rows, err := r.db.Query(ctx, `
        WITH roots AS (
            SELECT e.application_id,e.index,e.machine_hash,e.commitment,e.accepted_at_block,t.address,t.as_of_block,
                t.standing,t.final_state_hash,t.start_instant,t.allowance,a.prt_root_log2_step
            FROM epoch e JOIN application a ON a.id=e.application_id
            JOIN tournaments t ON t.application_id=e.application_id AND t.epoch_index=e.index
                AND t.address=e.tournament_address AND t.level=0
            WHERE e.application_id=$1 AND e.commitment IS NOT NULL AND e.machine_hash IS NOT NULL
              AND t.as_of_block<=$2::text::uint64
        ), defended AS (
            SELECT application_id,index,address AS tournament,commitment,machine_hash AS final_state,0 AS level,as_of_block
            FROM roots
            UNION
            SELECT o.application_id,o.epoch_index,t.address,o.root,
                CASE WHEN p.commitment_one=r.commitment THEN t.contested_final_state_one ELSE t.contested_final_state_two END,
                t.level,t.as_of_block
            FROM roots r JOIN tournaments t ON t.application_id=r.application_id AND t.epoch_index=r.index
                AND t.parent_tournament_address=r.address AND t.level=1
                AND t.max_level=$3 AND t.kind='LEAF' AND t.log2step=0 AND t.height=r.prt_root_log2_step
            JOIN matches p ON p.application_id=t.application_id AND p.epoch_index=t.epoch_index
                AND p.tournament_address=r.address AND p.id_hash=t.parent_match_id_hash
                AND r.commitment IN (p.commitment_one,p.commitment_two)
            JOIN prt_child_opening o ON o.application_id=t.application_id AND o.epoch_index=t.epoch_index
                AND o.base_cycle=t.base_cycle AND o.initial_hash=t.initial_hash
                AND o.final_state_hash=CASE WHEN p.commitment_one=r.commitment
                    THEN t.contested_final_state_one ELSE t.contested_final_state_two END
            WHERE t.as_of_block<=$2::text::uint64
        )
        SELECT d.index,r.address,d.tournament,m.id_hash,d.commitment,d.level,m.deletion_block_number,m.deletion_reason,
            m.deletion_tx_hash,m.deletion_log_index,r.standing,
            COALESCE(r.accepted_at_block<=$2::text::uint64,false),r.start_instant,r.allowance,
            CASE r.standing
            WHEN 'ROOT_WINNER' THEN r.final_state_hash=r.machine_hash
            WHEN 'ROOT_FAILED' THEN false
            ELSE EXISTS (
                SELECT FROM commitments contender
                WHERE contender.application_id=r.application_id AND contender.epoch_index=r.index
                  AND contender.tournament_address=r.address AND contender.final_state_hash=r.machine_hash
                  AND contender.block_number<=r.as_of_block
                  AND NOT EXISTS (
                    SELECT FROM matches ended
                    WHERE ended.application_id=r.application_id AND ended.epoch_index=r.index
                      AND ended.tournament_address=r.address AND ended.deletion_tx_hash IS NOT NULL
                      AND ended.deletion_block_number<=r.as_of_block
                      AND ((ended.commitment_one=contender.commitment AND ended.winner<>'ONE')
                        OR (ended.commitment_two=contender.commitment AND ended.winner<>'TWO'))
                  )
                  AND NOT EXISTS (
                    SELECT FROM matches paired JOIN tournaments child ON child.application_id=paired.application_id
                        AND child.epoch_index=paired.epoch_index AND child.parent_tournament_address=paired.tournament_address
                        AND child.parent_match_id_hash=paired.id_hash AND child.level=1
                        AND child.max_level=$3 AND child.kind='LEAF' AND child.log2step=0 AND child.height=r.prt_root_log2_step
                    WHERE paired.application_id=r.application_id AND paired.epoch_index=r.index
                      AND paired.tournament_address=r.address AND contender.commitment IN (paired.commitment_one,paired.commitment_two)
                      AND child.as_of_block<=$2::text::uint64 AND child.standing='INNER_WINNER'
                      AND child.final_state_hash IS DISTINCT FROM CASE WHEN paired.commitment_one=contender.commitment
                          THEN child.contested_final_state_one ELSE child.contested_final_state_two END
                  )
            ) END
        FROM defended d JOIN roots r ON r.application_id=d.application_id AND r.index=d.index
        JOIN commitments c ON c.application_id=d.application_id AND c.epoch_index=d.index
            AND c.tournament_address=d.tournament AND c.commitment=d.commitment AND c.final_state_hash=d.final_state
            AND c.block_number<=d.as_of_block
        JOIN matches m ON m.application_id=d.application_id AND m.epoch_index=d.index AND m.tournament_address=d.tournament
        WHERE m.deletion_tx_hash IS NOT NULL AND m.deletion_block_number<=d.as_of_block
          AND ((m.commitment_one=d.commitment AND m.winner<>'ONE') OR (m.commitment_two=d.commitment AND m.winner<>'TWO'))
        ORDER BY d.index,d.level,m.deletion_block_number`, appID, unsignedText(head),
		model.TournamentLevelCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var losses []repository.PRTDisputeLoss
	for rows.Next() {
		var loss repository.PRTDisputeLoss
		if err := rows.Scan(&loss.Epoch, &loss.Root, &loss.Tournament, &loss.Match, &loss.Commitment, &loss.Level,
			&loss.Block, &loss.Reason, &loss.Transaction, &loss.LogIndex, &loss.RootStanding, &loss.Accepted,
			&loss.RootStart, &loss.RootAllowance, &loss.EqualRootCompetes); err != nil {
			return nil, err
		}
		losses = append(losses, loss)
	}
	return losses, rows.Err()
}
