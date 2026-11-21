// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package repository

import "github.com/cartesi/rollups-node/internal/model"

// StoppedInputBatch describes the changes committed after a machine stop.
type StoppedInputBatch struct {
	Stop                  model.ApplicationProblem
	StopStatus            model.InputCompletionStatus
	FirstInput            uint64
	InputCount            uint64
	Epochs                []uint64
	PublishedEpochs       uint64
	WaitingForPredecessor *uint64
}
