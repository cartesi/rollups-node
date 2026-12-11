// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// The CLI reads an argument that starts with 0x or 0X as an application
// address, so the migration refuses an application name with that prefix.
// The expected error is the one that the rule declares: SQLSTATE
// check_violation with the constraint application_name_address_prefix_check.
// A 0X name also breaks the lowercase rule of application_name_check, and
// PostgreSQL tests CHECK constraints in name order, so the error must name
// the prefix rule also there. A 0 or an x in another position is permitted.
// The stored names are read back with raw SQL.
func TestApplicationNameRefusesAnAddressPrefix(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	storedNames := func(t *testing.T, name string) int {
		t.Helper()
		var count int
		require.NoError(t, r.db.QueryRow(t.Context(), `SELECT count(*) FROM application WHERE name = $1`, name).Scan(&count))
		return count
	}

	for _, name := range []string{"0x", "0xabc", "0Xabc"} {
		t.Run("refuses "+name, func(t *testing.T) {
			app := repotest.NewApplicationBuilder().WithName(name).Build()
			_, err := r.CreateApplication(t.Context(), app, repository.ApplicationCreateOptions{})
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "23514", pgErr.Code) // check_violation
			require.Equal(t, "application_name_address_prefix_check", pgErr.ConstraintName)
			require.Zero(t, storedNames(t, name))
		})
	}

	for _, name := range []string{"x0abc", "a0x", "0", "0abc"} {
		t.Run("stores "+name, func(t *testing.T) {
			app := repotest.NewApplicationBuilder().WithName(name).Build()
			_, err := r.CreateApplication(t.Context(), app, repository.ApplicationCreateOptions{})
			require.NoError(t, err)
			require.Equal(t, 1, storedNames(t, name))
		})
	}
}
