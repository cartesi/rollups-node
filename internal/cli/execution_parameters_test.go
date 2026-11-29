// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/spf13/cobra"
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

func TestExecutionParametersAdvanceDeadlineInput(t *testing.T) {
	const required = `"advance_inc_cycles":"0x10","inspect_inc_cycles":"0x10"`
	for _, test := range []struct {
		name     string
		field    string
		deadline time.Duration
		wantErr  string
	}{
		{name: "omitted"},
		{name: "null", field: `,"advance_max_deadline":null`},
		{name: "empty", field: `,"advance_max_deadline":""`},
		{name: "explicit zero", field: `,"advance_max_deadline":"0x0"`},
		{name: "above 24h", field: `,"advance_max_deadline":"0x51dac207a000"`, deadline: 25 * time.Hour},
		{name: "negative", field: `,"advance_max_deadline":"0x-1"`, wantErr: "duration cannot be negative"},
		{name: "overflow", field: `,"advance_max_deadline":"0x8000000000000000"`, wantErr: "value out of range"},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := "{" + required + test.field + "}"
			t.Run("load", func(t *testing.T) {
				params, err := ReadExecutionParameters(strings.NewReader(data), model.Consensus_PRT)
				if test.wantErr != "" {
					require.ErrorContains(t, err, test.wantErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, test.deadline, params.AdvanceMaxDeadline)
			})
			t.Run("duration field decoder", func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "execution.json")
				require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
				cmd := &cobra.Command{}
				cmd.Flags().String("execution-parameters-file", "", "")
				require.NoError(t, cmd.Flags().Set("execution-parameters-file", path))

				params, opts, err := ApplicationExecutionParameters(cmd, path, model.Consensus_PRT)
				if test.wantErr != "" {
					require.ErrorContains(t, err, test.wantErr)
					return
				}
				require.NoError(t, err)
				require.True(t, opts.WithExecutionParameters)
				require.Equal(t, test.deadline, params.AdvanceMaxDeadline)
			})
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

func TestApplicationExecutionParametersFlagPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		consensus model.Consensus
		fileGap   string
		flagGap   string
		want      uint64
		wantError string
	}{
		{name: "PRT default", consensus: model.Consensus_PRT, want: 64},
		{name: "flag without a file", consensus: model.Consensus_PRT, flagGap: "8", want: 8},
		{name: "file without a flag", consensus: model.Consensus_PRT, fileGap: "0x20", want: 32},
		{name: "flag over the file", consensus: model.Consensus_PRT, fileGap: "0x40", flagGap: "8", want: 8},
		{name: "validate after the override", consensus: model.Consensus_PRT, fileGap: "0x0", flagGap: "8", want: 8},
		{name: "zero overrides the file", consensus: model.Consensus_Quorum, fileGap: "0x4", flagGap: "0"},
		{name: "zero rejected after the override", consensus: model.Consensus_PRT, fileGap: "0x8", flagGap: "0",
			wantError: "snapshot_gap_inputs must be at least 1 for a PRT application"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.Flags().String("execution-parameters-file", "", "")
			AddSnapshotGapInputsFlag(cmd)
			path := ""
			if tc.fileGap != "" {
				path = filepath.Join(t.TempDir(), "execution.json")
				data := `{"advance_inc_cycles":"0x10","inspect_inc_cycles":"0x10","snapshot_gap_inputs":"` + tc.fileGap + `"}`
				require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
				require.NoError(t, cmd.Flags().Set("execution-parameters-file", path))
			}
			if tc.flagGap != "" {
				require.NoError(t, cmd.Flags().Set(snapshotGapInputsFlag, tc.flagGap))
			}

			params, options, err := ApplicationExecutionParameters(cmd, path, tc.consensus)

			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, params.SnapshotGapInputs)
			require.Equal(t, path != "", options.WithExecutionParameters)
			if tc.flagGap != "" {
				require.NotNil(t, options.SnapshotGapInputs)
				require.Equal(t, tc.want, *options.SnapshotGapInputs)
			} else {
				require.Nil(t, options.SnapshotGapInputs)
			}
		})
	}
}
