// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

//go:build endtoendtests

package integration

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/cartesi/rollups-node/internal/model"
)

// advanceFixtureFinality supplies only the empty successors needed to
// observe already mined transactions. Repeated idle polls never advance time
// in blocks, unlike interval mining, which could finish the fixture's root.
func advanceFixtureFinality(
	ctx context.Context, client *ethclient.Client, policy model.DefaultBlock,
) (uint64, error) {
	return advanceFixtureFinalityWith(ctx, client, policy, anvilMine)
}

func advancePrtFixturePolicyThrough(ctx context.Context, client fixtureFinalityReader, policy model.DefaultBlock, block uint64) error {
	// advanceFixtureFinality needs a transaction to determine its target. The
	// fixtures also observe explicit empty blocks that close a join window.
	for range 129 {
		covered, err := confirmedBlockAtLeast(ctx, client.HeaderByNumber, policy, block)
		if err != nil || covered {
			return err
		}
		if err := anvilMine(ctx, 1); err != nil {
			return err
		}
	}
	return fmt.Errorf("fixture %s head did not reach block %d after mining", policy, block)
}
