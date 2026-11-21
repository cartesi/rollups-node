// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/stretchr/testify/require"
)

func TestReadExecutionParametersSnapshotGap(t *testing.T) {
	const required = `"advance_inc_cycles":"0x10","inspect_inc_cycles":"0x10"`
	for _, tc := range []struct {
		name      string
		consensus model.Consensus
		settings  string
		gap       uint64
		err       string
	}{
		{name: "Authority default", consensus: model.Consensus_Authority},
		{name: "Quorum default", consensus: model.Consensus_Quorum},
		{name: "PRT default", consensus: model.Consensus_PRT, gap: 64},
		{name: "PRT explicit", consensus: model.Consensus_PRT, settings: `,"snapshot_gap_inputs":"0x1"`, gap: 1},
		{name: "Quorum explicit zero", consensus: model.Consensus_Quorum, settings: `,"snapshot_gap_inputs":"0x0"`},
		{name: "PRT explicit zero", consensus: model.Consensus_PRT, settings: `,"snapshot_gap_inputs":"0x0"`,
			err: "snapshot_gap_inputs must be at least 1 for a PRT application"},
		{name: "unknown key", consensus: model.Consensus_PRT, settings: `,"snapshot_gap_input":"0x1"`,
			err: `json: unknown field "snapshot_gap_input"`},
		{name: "legacy policy with unknown key", consensus: model.Consensus_PRT,
			settings: `,"snapshot_policy":null,"snapshot_gap_input":"0x1"`, err: "snapshot_policy was removed"},
		{name: "legacy policy", consensus: model.Consensus_PRT, settings: `,"snapshot_policy":"EVERY_INPUT"`,
			err: `Use snapshot_gap_inputs with "0x1" for EVERY_INPUT`},
		{name: "legacy policy with replacement", consensus: model.Consensus_Authority,
			settings: `,"snapshot_policy":null,"snapshot_gap_inputs":"0x1"`, err: "snapshot_policy was removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, err := ReadExecutionParameters(strings.NewReader("{"+required+tc.settings+"}"), tc.consensus)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.gap, params.SnapshotGapInputs)
			require.EqualValues(t, 16, params.AdvanceIncCycles)
		})
	}
}

func TestApplicationJSONEncodesGapAndKeepsReportFields(t *testing.T) {
	app := model.Application{
		Name:        "my-app",
		EpochLength: 12,
		ExecutionParameters: model.ExecutionParameters{
			SnapshotGapInputs: model.PrtDefaultSnapshotGapInputs,
			AdvanceIncCycles:  16,
		},
	}
	report := struct {
		ApplicationJSON
		Transaction TransactionResult `json:"transaction"`
	}{ApplicationJSON: NewApplicationJSON(app)}
	data, err := json.Marshal(report)
	require.NoError(t, err)
	var output struct {
		Name        string          `json:"name"`
		EpochLength uint64          `json:"epoch_length"`
		Transaction json.RawMessage `json:"transaction"`
		Parameters  struct {
			SnapshotGapInputs string `json:"snapshot_gap_inputs"`
			AdvanceIncCycles  uint64 `json:"advance_inc_cycles"`
		} `json:"execution_parameters"`
	}
	require.NoError(t, json.Unmarshal(data, &output))
	require.Equal(t, app.Name, output.Name)
	require.Equal(t, app.EpochLength, output.EpochLength)
	require.Equal(t, "0x40", output.Parameters.SnapshotGapInputs)
	require.Equal(t, app.ExecutionParameters.AdvanceIncCycles, output.Parameters.AdvanceIncCycles)
	require.NotEmpty(t, output.Transaction)
}
