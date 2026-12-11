// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
	"github.com/go-jet/jet/v2/postgres"
)

// epochOutputsRootExpressions returns the computed, settling domain and the
// root certificate within that domain. PostgreSQL substring starts at byte 1.
func epochOutputsRootExpressions() (domain, matches postgres.BoolExpression) {
	const (
		iflagsYStart       = 9
		iflagsYSize        = 8
		tohostControlStart = 21
		tohostFieldSize    = 4
	)
	epoch := table.Epoch
	iflagsY := postgres.ByteaExp(postgres.Func("substring", epoch.IflagsYDataBlock, postgres.Int(iflagsYStart), postgres.Int(iflagsYSize)))
	tohostControl := postgres.ByteaExp(postgres.Func("substring", epoch.HtifTohostDataBlock,
		postgres.Int(tohostControlStart), postgres.Int(tohostFieldSize)))

	domain = postgres.AND(
		epoch.CalculatedOutputsRoot.IS_NOT_NULL(),
		epoch.TxBufferDataBlock.IS_NOT_NULL(),
		iflagsY.NOT_EQ(postgres.Bytea(make([]byte, iflagsYSize))),
		// The little-endian control bytes are reason, command and device.
		tohostControl.EQ(postgres.Bytea([]byte{1, 0, 1, 2})),
	)
	// Use literals so a generic prepared plan can match epoch_claim_diagnostics_idx.
	matches = postgres.RawBool(`substring(epoch.htif_tohost_data_block, 17, 4) = '\x20000000'::bytea
		AND epoch.calculated_outputs_root = epoch.tx_buffer_data_block`)
	return domain, matches
}
