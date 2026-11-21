// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"

	"github.com/cartesi/rollups-node/internal/model"
)

type disputeInputReader interface {
	GetInput(context.Context, string, uint64) (*model.Input, error)
}
