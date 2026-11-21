// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/cartesi/rollups-node/internal/model"
)

// ReadExecutionParametersFile decodes parameters from a file or standard input.
func ReadExecutionParametersFile(path string, consensus model.Consensus) (model.ExecutionParameters, error) {
	if path == "-" {
		return ReadExecutionParameters(os.Stdin, consensus)
	}
	file, err := os.Open(path)
	if err != nil {
		return model.ExecutionParameters{}, err
	}
	defer file.Close()
	return ReadExecutionParameters(file, consensus)
}

// ReadExecutionParameters applies the consensus default when the JSON omits the snapshot gap.
func ReadExecutionParameters(r io.Reader, consensus model.Consensus) (model.ExecutionParameters, error) {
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

	var params model.ExecutionParameters
	if consensus == model.Consensus_PRT {
		params.SnapshotGapInputs = model.PrtDefaultSnapshotGapInputs
	}
	if err := params.UnmarshalStrictJSON(raw); err != nil {
		return model.ExecutionParameters{}, err
	}
	return params, ValidateExecutionParameters(&params, consensus)
}

// ValidateExecutionParameters validates an operator configuration for its consensus.
func ValidateExecutionParameters(params *model.ExecutionParameters, consensus model.Consensus) error {
	if consensus == model.Consensus_PRT && params.SnapshotGapInputs == 0 {
		return errors.New("snapshot_gap_inputs must be at least 1 for a PRT application")
	}
	return params.Validate()
}
