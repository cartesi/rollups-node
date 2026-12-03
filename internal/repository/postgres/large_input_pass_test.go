// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

// The input scan writes a whole pass, from its cursor to the head, in one
// CreateEpochsAndInputs call. A first start, a catch-up after downtime or a
// new registration of an application with history gives a pass with many
// epochs and inputs, and the call holds the application row lock until it
// commits.

// largeInputPass is above 9,362, the largest number of input rows that one
// statement can carry: a statement has at most 65,535 parameters, and an input
// row has 7. The pass has one input in each block and largeInputPassEpochs
// epochs of the same length.
const (
	largeInputPass       = 10_000
	largeInputPassEpochs = 2_000
)

// largeInputPassDeadline is the time that one call has for the pass. A call
// that sends each epoch row and each input row once takes about two seconds. A
// call that sends earlier rows again grows with the square of the rows and
// does not finish in this time.
const largeInputPassDeadline = 60 * time.Second

// One pass with 10,000 inputs in 2,000 epochs, all closed but the last, stores
// each epoch and each input and moves the input cursor, within the deadline.
func TestCreateEpochsAndInputsStoresALargePassWithinADeadline(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	app := repotest.NewApplicationBuilder().Create(t.Context(), t, repo)
	const epochLength = largeInputPass / largeInputPassEpochs
	const lastBlock = largeInputPass - 1
	pass := make(map[*model.Epoch][]*model.Input, largeInputPassEpochs)
	for epochIndex := range uint64(largeInputPassEpochs) {
		first := epochIndex * epochLength
		status := model.EpochStatus_Closed
		if epochIndex == largeInputPassEpochs-1 {
			status = model.EpochStatus_Open
		}
		epoch := repotest.NewEpochBuilder(app.ID).WithIndex(epochIndex).WithStatus(status).
			WithBlocks(first, first+epochLength-1).WithInputBounds(first, first+epochLength).Build()
		for index := first; index < first+epochLength; index++ {
			pass[epoch] = append(pass[epoch], repotest.NewInputBuilder().WithIndex(index).WithBlockNumber(index).Build())
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), largeInputPassDeadline)
	defer cancel()
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, pass, lastBlock))
	require.Equal(t, readerRows{Application: true, Epochs: largeInputPassEpochs, Inputs: largeInputPass, InputCursor: lastBlock},
		readReaderRows(t, repo.db, app.ID))
}
