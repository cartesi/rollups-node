// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/stretchr/testify/require"
)

func TestStagedClaimWithoutClockDoesNotPublishFacts(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	// ABI uint256 encodes an omitted staging clock as zero.
	api.clock = new(big.Int)

	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)

	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Nil(t, batch)
}
