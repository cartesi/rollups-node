// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/postgres/db/rollupsdb/public/table"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-jet/jet/v2/postgres"
)

func applicationWithExecutionParameters() postgres.ReadableTable {
	return table.Application.INNER_JOIN(table.ExecutionParameters, table.ExecutionParameters.ApplicationID.EQ(table.Application.ID))
}

func joinApplicationVerification(
	from postgres.ReadableTable,
) (postgres.ReadableTable, *table.ApplicationVerificationTable, *table.ApplicationVerificationTable) {
	registration := table.ApplicationVerification.AS("registration")
	deployment := table.ApplicationVerification.AS("dispute_deployment")
	return from.LEFT_JOIN(registration, registration.ApplicationID.EQ(table.Application.ID).
		AND(registration.Kind.EQ(postgres.NewEnumValue("REGISTRATION")))).
		LEFT_JOIN(deployment, deployment.ApplicationID.EQ(table.Application.ID).
			AND(deployment.Kind.EQ(postgres.NewEnumValue("DISPUTE_DEPLOYMENT")))), registration, deployment
}

type verificationProjection struct {
	result *model.VerificationResult
	cause  *string
	block  *uint64
}

func (v verificationProjection) record() *model.ApplicationVerification {
	if v.result == nil {
		return nil
	}
	return &model.ApplicationVerification{Result: *v.result, Cause: v.cause, Block: hexutil.Uint64(*v.block)}
}

func verificationFromRows(registration, deployment verificationProjection) model.ApplicationVerifications {
	return model.ApplicationVerifications{Registration: registration.record(), DisputeDeployment: deployment.record()}
}
