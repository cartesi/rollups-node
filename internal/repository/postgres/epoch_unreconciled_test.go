// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnreconciledIndexMatchesUnacceptedUnflaggedEpochs(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	var predicate string
	err := r.db.QueryRow(t.Context(),
		"SELECT pg_get_expr(indpred,indrelid) FROM pg_index WHERE indexrelid='epoch_unreconciled_idx'::regclass").Scan(&predicate)
	require.NoError(t, err)
	require.NotEmpty(t, predicate)
	query := fmt.Sprintf("SELECT %s FROM (SELECT $1::boolean AS foreclosed,$2::uint64 AS accepted_at_block) AS epoch", predicate)
	for _, test := range []struct {
		flag     bool
		accepted *uint64
		want     bool
	}{
		{false, nil, true}, {false, new(uint64(10)), false}, {true, nil, false},
	} {
		var indexed bool
		require.NoError(t, r.db.QueryRow(t.Context(), query, test.flag, test.accepted).Scan(&indexed))
		require.Equal(t, test.want, indexed, test)
	}
}
