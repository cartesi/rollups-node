// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"fmt"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestStoredPRTRootLog2StepMatchesGoRange(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx := t.Context()
	for _, consensus := range model.ConsensusAllValues {
		for _, step := range []*uint64{nil, new(uint64(28)), new(uint64(29)), new(uint64(30)), new(uint64(38)),
			new(uint64(39)), new(uint64(44))} {
			name := consensus.String() + "/absent"
			if step != nil {
				name = fmt.Sprintf("%s/%d", consensus, *step)
			}
			t.Run(name, func(t *testing.T) {
				app := repotest.NewApplicationBuilder().WithConsensus(consensus).Build()
				app.PRTRootLog2Step = step
				_, layoutErr := app.PRTLayout()
				want := consensus == model.Consensus_PRT && layoutErr == nil || consensus != model.Consensus_PRT && step == nil
				id, err := r.CreateApplication(ctx, app, repository.ApplicationCreateOptions{})
				if !want {
					var constraint *pgconn.PgError
					require.ErrorAs(t, err, &constraint)
					require.Equal(t, "23514", constraint.Code)
					require.Equal(t, "application_prt_root_log2_step_check", constraint.ConstraintName)
					return
				}
				require.NoError(t, err)
				app.ID = id
				got, err := r.GetApplication(ctx, app.Name)
				require.NoError(t, err)
				require.Equal(t, step, got.PRTRootLog2Step)
				listed, _, err := r.ListApplications(ctx, repository.ApplicationFilter{AfterID: new(id - 1), ThroughID: &id},
					repository.Pagination{}, false)
				require.NoError(t, err)
				require.Len(t, listed, 1)
				require.Equal(t, step, listed[0].PRTRootLog2Step)

				const update = "UPDATE application SET prt_root_log2_step=$2 WHERE id=$1"
				_, err = r.db.Exec(ctx, update, id, step)
				require.NoError(t, err)
				different := uint64(29)
				if step != nil && *step == different {
					different = 30
				}
				_, err = r.db.Exec(ctx, update, id, different)
				var constraint *pgconn.PgError
				require.ErrorAs(t, err, &constraint)
				require.Equal(t, "23514", constraint.Code)
				require.Equal(t, "application_prt_root_log2_step_immutable", constraint.ConstraintName)
				app.PRTRootLog2Step = &different
				require.NoError(t, r.UpdateApplication(ctx, app))
				got, err = r.GetApplication(ctx, app.Name)
				require.NoError(t, err)
				require.Equal(t, step, got.PRTRootLog2Step)
			})
		}
	}
}
