// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"fmt"

	"github.com/cartesi/rollups-node/internal/model"
)

type applicationFields model.Application
type executionParameterFields model.ExecutionParameters

type executionParametersJSON struct {
	executionParameterFields
	SnapshotGapInputs string `json:"snapshot_gap_inputs"`
}

// ApplicationJSON encodes the snapshot gap like the JSON-RPC API.
type ApplicationJSON struct {
	applicationFields
	ExecutionParameters executionParametersJSON `json:"execution_parameters"`
}

func NewApplicationJSON(app model.Application) ApplicationJSON {
	return ApplicationJSON{
		applicationFields: applicationFields(app),
		ExecutionParameters: executionParametersJSON{
			executionParameterFields: executionParameterFields(app.ExecutionParameters),
			SnapshotGapInputs:        fmt.Sprintf("0x%x", app.ExecutionParameters.SnapshotGapInputs),
		},
	}
}
