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
		tohostLengthStart  = 17
		tohostControlStart = 21
		tohostFieldSize    = 4
	)
	epoch := table.Epoch
	iflagsY := postgres.ByteaExp(postgres.Func("substring", epoch.IflagsYDataBlock, postgres.Int(iflagsYStart), postgres.Int(iflagsYSize)))
	tohostLength := postgres.ByteaExp(postgres.Func("substring", epoch.HtifTohostDataBlock,
		postgres.Int(tohostLengthStart), postgres.Int(tohostFieldSize)))
	tohostControl := postgres.ByteaExp(postgres.Func("substring", epoch.HtifTohostDataBlock,
		postgres.Int(tohostControlStart), postgres.Int(tohostFieldSize)))

	domain = postgres.AND(
		epoch.CalculatedOutputsRoot.IS_NOT_NULL(),
		epoch.TxBufferDataBlock.IS_NOT_NULL(),
		iflagsY.NOT_EQ(postgres.Bytea(make([]byte, iflagsYSize))),
		// The little-endian control bytes are reason, command and device.
		tohostControl.EQ(postgres.Bytea([]byte{1, 0, 1, 2})),
	)
	matches = tohostLength.EQ(postgres.Bytea([]byte{32, 0, 0, 0})).
		AND(epoch.CalculatedOutputsRoot.EQ(epoch.TxBufferDataBlock))
	return domain, matches
}
