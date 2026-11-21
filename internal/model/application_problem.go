// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import (
	"encoding/json"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// ApplicationProblem identifies the earliest known input execution stop.
// It survives a later integrity stop; it is not a status history.
type ApplicationProblem struct {
	EpochIndex uint64
	Kind       ApplicationStatus
	InputIndex *uint64
}

type applicationProblemJSON struct {
	Kind       ApplicationStatus `json:"kind"`
	EpochIndex hexutil.Uint64    `json:"epoch_index"`
	InputIndex *hexutil.Uint64   `json:"input_index"`
}

func (p ApplicationProblem) MarshalJSON() ([]byte, error) {
	return json.Marshal(applicationProblemJSON{
		Kind: p.Kind, EpochIndex: hexutil.Uint64(p.EpochIndex), InputIndex: (*hexutil.Uint64)(p.InputIndex),
	})
}

func (p *ApplicationProblem) UnmarshalJSON(data []byte) error {
	var decoded applicationProblemJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = ApplicationProblem{Kind: decoded.Kind, EpochIndex: uint64(decoded.EpochIndex), InputIndex: (*uint64)(decoded.InputIndex)}
	return nil
}
