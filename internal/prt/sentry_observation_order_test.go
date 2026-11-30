// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

type sentryRecheckChain struct {
	*deliveryBackendFake
	*ethClientMock
	readHead       func(string) (*types.Header, error)
	checkCanonical func(txsender.BlockRef)
}

func (c *sentryRecheckChain) Header(_ context.Context, tag string) (*types.Header, error) {
	return c.readHead(tag)
}

func (c *sentryRecheckChain) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if number != nil && number.IsInt64() && number.Int64() == rpc.FinalizedBlockNumber.Int64() {
		return c.readHead("finalized")
	}
	return c.ethClientMock.HeaderByNumber(ctx, number)
}

func (c *sentryRecheckChain) Canonical(ctx context.Context, ref txsender.BlockRef) (bool, error) {
	c.checkCanonical(ref)
	return c.deliveryBackendFake.Canonical(ctx, ref)
}

func TestSentryRecheckAcquiresPolicyBeforeFreshAccount(t *testing.T) {
	t.Parallel()
	policyFailure := fmt.Errorf("policy head unavailable after signing: %w", txsender.ErrInconclusive)
	for _, test := range []struct {
		name      string
		policyErr error
	}{
		{name: "canonical head advances"},
		{name: "policy refresh fails", policyErr: policyFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			f.d.defaultBlock = model.DefaultBlock_Finalized
			original := f.chainRef(100)
			successor := f.chainRef(101)
			require.Equal(t, original.Hash, f.backend.headers[successor.Number].ParentHash)
			f.block, f.backend.latest = original, original.Number

			type chainRead struct {
				kind   string
				height uint64
			}
			var afterSign []chainRead
			var signed, sampledHead bool
			client := &ethClientMock{}
			expectDeliveryHeaders(client, f.backend)
			chain := &sentryRecheckChain{
				deliveryBackendFake: f.backend,
				ethClientMock:       client,
				readHead: func(tag string) (*types.Header, error) {
					height := f.backend.latest
					if signed {
						afterSign = append(afterSign, chainRead{tag, height})
						if tag == "finalized" && test.policyErr != nil {
							return nil, test.policyErr
						}
						if !sampledHead {
							// Both tags see the same canonical advance between the two reads.
							f.backend.advance(successor.Number)
							sampledHead = true
						}
					}
					return types.CopyHeader(f.backend.headers[height]), nil
				},
				checkCanonical: func(ref txsender.BlockRef) {
					if signed {
						afterSign = append(afterSign, chainRead{"canonical", ref.Number})
					}
				},
			}
			f.d.client, f.d.deliveryBackend = chain, chain
			factory := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() { signed = true }}
			sender, err := txsender.New[actionID](chain, factory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
			require.NoError(t, err)
			f.d.sender = sender

			var simulations []txsender.BlockRef
			f.backend.onPreflight = func(_ context.Context, _ ethereum.CallMsg, ref txsender.BlockRef) error {
				simulations = append(simulations, ref)
				return nil
			}

			err = f.d.tick(t.Context())
			require.True(t, signed, "exercise the check of an already signed vote")
			require.GreaterOrEqual(t, len(afterSign), 2)
			require.Equal(t, []chainRead{{"canonical", original.Number}, {"finalized", original.Number}}, afterSign[:2])
			if test.policyErr != nil {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.ErrorContains(t, err, "policy head unavailable after signing")
				require.Empty(t, f.backend.published, "the old policy cannot authorize the vote")
				require.Equal(t, []txsender.BlockRef{original}, simulations)
				return
			}

			require.NoError(t, err)
			require.GreaterOrEqual(t, len(afterSign), 3)
			require.Equal(t, chainRead{"latest", successor.Number}, afterSign[2])
			require.Equal(t, []txsender.BlockRef{original, successor}, dave.roleHeads)
			require.Equal(t, []txsender.BlockRef{original, successor}, simulations)
			requireSentryInventoryVote(t, f)
			tx := f.backend.published[0]
			require.Equal(t, f.backend.nonce, tx.Nonce())
			require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), tx.Data())
		})
	}
}
