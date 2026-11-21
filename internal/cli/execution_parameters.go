// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/spf13/cobra"
)

const snapshotGapInputsFlag = "snapshot-gap-inputs"

func AddSnapshotGapInputsFlag(cmd *cobra.Command) {
	cmd.Flags().Uint64(snapshotGapInputsFlag, 0,
		"Completed inputs between snapshots. Overrides the execution parameters file. "+
			"Defaults to 0 for Authority and Quorum and 64 for PRT.")
}

// ApplicationExecutionParameters resolves the registration settings before deployment.
func ApplicationExecutionParameters(
	cmd *cobra.Command, path string, consensus model.Consensus,
) (model.ExecutionParameters, repository.ApplicationCreateOptions, error) {
	options := repository.ApplicationCreateOptions{WithExecutionParameters: cmd.Flags().Changed("execution-parameters-file")}
	params := model.ExecutionParameters{SnapshotGapInputs: consensus.DefaultSnapshotGapInputs()}
	if options.WithExecutionParameters {
		var err error
		params, err = readExecutionParametersFile(path, consensus)
		if err != nil {
			return params, options, err
		}
	}
	if cmd.Flags().Changed(snapshotGapInputsFlag) {
		gap, err := cmd.Flags().GetUint64(snapshotGapInputsFlag)
		if err != nil {
			return params, options, err
		}
		params.SnapshotGapInputs = gap
		options.SnapshotGapInputs = &gap
	}
	if options.WithExecutionParameters {
		return params, options, ValidateExecutionParameters(&params, consensus)
	}
	// The repository supplies the other parameters when there is no file.
	return params, options, validateSnapshotGapInputs(params.SnapshotGapInputs, consensus)
}

func readExecutionParametersFile(path string, consensus model.Consensus) (model.ExecutionParameters, error) {
	if path == "-" {
		return decodeExecutionParameters(os.Stdin, consensus)
	}
	file, err := os.Open(path)
	if err != nil {
		return model.ExecutionParameters{}, err
	}
	defer file.Close()
	return decodeExecutionParameters(file, consensus)
}

// ReadExecutionParameters applies the consensus default when the JSON omits the snapshot gap.
func ReadExecutionParameters(r io.Reader, consensus model.Consensus) (model.ExecutionParameters, error) {
	params, err := decodeExecutionParameters(r, consensus)
	if err != nil {
		return params, err
	}
	return params, ValidateExecutionParameters(&params, consensus)
}

func decodeExecutionParameters(r io.Reader, consensus model.Consensus) (model.ExecutionParameters, error) {
	var raw json.RawMessage
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return model.ExecutionParameters{}, err
	}
	var keys struct {
		SnapshotPolicy json.RawMessage `json:"snapshot_policy"`
	}
	if err := json.Unmarshal(raw, &keys); err != nil {
		return model.ExecutionParameters{}, err
	}
	if keys.SnapshotPolicy != nil {
		return model.ExecutionParameters{}, errors.New(
			`snapshot_policy was removed. Use snapshot_gap_inputs with "0x1" for EVERY_INPUT, ` +
				`"0x0" for EVERY_EPOCH on Authority or Quorum, or "0x40" for the PRT default`)
	}

	params := model.ExecutionParameters{SnapshotGapInputs: consensus.DefaultSnapshotGapInputs()}
	if err := params.UnmarshalStrictJSON(raw); err != nil {
		return model.ExecutionParameters{}, err
	}
	return params, nil
}

// ValidateExecutionParameters validates an operator configuration for its consensus.
func ValidateExecutionParameters(params *model.ExecutionParameters, consensus model.Consensus) error {
	if err := validateSnapshotGapInputs(params.SnapshotGapInputs, consensus); err != nil {
		return err
	}
	return params.Validate()
}

func validateSnapshotGapInputs(gap uint64, consensus model.Consensus) error {
	if consensus == model.Consensus_PRT && gap == 0 {
		return errors.New("snapshot_gap_inputs must be at least 1 for a PRT application")
	}
	return nil
}
