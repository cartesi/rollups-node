// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func TestIORWarmPrefixPreservesForeignAcceptanceAtFirstUnreadBlock(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	app.ConsensusType = model.Consensus_Quorum
	local := makeComputedEpoch(app, 2)
	require.NotEqual(t, *local.MachineHash, api.machine)
	accepted := watchAcceptedAfterStage(api, 41)
	// A lookup under the local claim key has no stage. The acceptance stream
	// must still report the different machine hash from the accepted event.
	api.claimStatus = claimStatusUnstaged
	api.claimAt = nil
	previous := certifiedStagePrefix(api)
	batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Claims, 1)
	require.Equal(t, api.machine, batch.Claims[0].Key.Machine)
	require.Nil(t, batch.Claims[0].Stage)
	require.Equal(t, claimEvent(&accepted), claimEvent(batch.Claims[0].Acceptance))
	require.Zero(t, api.claimReads)
	require.Len(t, api.filters, 1)
	require.EqualValues(t, 41, api.filters[0].FromBlock.ToInt().Uint64())
}

func TestIORSuccessfulScansCannotCertifyAReplacementHead(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		name := "stage range"
		if accepted {
			name = "acceptance suffix"
		}
		t.Run(name, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			var from uint64
			var previous *claimRead
			expected := append([]types.Log(nil), api.logs...)
			if accepted {
				event := watchAcceptedAfterStage(api, 41)
				from, previous, expected = 40, certifiedStagePrefix(api), []types.Log{event}
			}
			head := api.header(api.head)
			api.getLogs = func(uint64, uint64) ([]types.Log, error) {
				replacement := types.CopyHeader(head)
				replacement.Extra = []byte("replacement during claim scan")
				api.headers[api.head] = replacement
				api.byHash[replacement.Hash()] = api.head
				return expected, nil
			}
			batch, err := chain.scanClaims(t.Context(), app, from, previous, 0)
			require.ErrorIs(t, err, txsender.ErrNonCanonical)
			require.Nil(t, batch)
		})
	}
}

func TestIORFailedLogScanNeverProjectsPointEvidence(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		name := "point staged"
		if accepted {
			name = "point accepted"
		}
		t.Run(name, func(t *testing.T) {
			chain, api, app := newClaimScanHistory(t)
			var from uint64
			var previous *claimRead
			if accepted {
				watchAcceptedAfterStage(api, 41)
				from, previous = 40, certifiedStagePrefix(api)
			}
			api.getLogs = func(uint64, uint64) ([]types.Log, error) { return nil, errors.New("claim log provider unavailable") }
			batch, err := chain.scanClaims(t.Context(), app, from, previous, 0)
			require.ErrorContains(t, err, "claim log provider unavailable")
			require.Nil(t, batch, "a positive point cannot replace a complete event interval")
			require.Zero(t, api.claimReads)
		})
	}
}

func TestIORTransientSuffixFailureRetainsCertifiedPrefixForRetry(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	event := watchAcceptedAfterStage(api, 41)
	previous := certifiedStagePrefix(api)
	for _, failure := range []error{nil, errIORLoggedRange} {
		api.getLogs = func(uint64, uint64) ([]types.Log, error) { return nil, failure }
		batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
		if failure == nil {
			require.ErrorIs(t, err, txsender.ErrInconclusive)
		} else {
			require.ErrorContains(t, err, failure.Error())
		}
		require.Nil(t, batch)
		require.Zero(t, previous.Accepted.Sign())
		require.Equal(t, big.NewInt(1), previous.Staged)
	}
	api.getLogs = nil
	batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.Len(t, batch.Claims, 1)
	require.Equal(t, event.TxHash, batch.Claims[0].Acceptance.TxHash)
	require.GreaterOrEqual(t, len(api.filters), 3)
	for _, filter := range api.filters {
		require.EqualValues(t, 41, filter.FromBlock.ToInt().Uint64())
	}
	require.EqualValues(t, api.head, api.filters[len(api.filters)-1].ToBlock.ToInt().Uint64())
}

func requireClaimScanCancelledDuringLogs(
	t *testing.T, chain *claimerBlockchain, api *watchRPCHistory, app *model.Application, previous *claimRead,
) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	api.getLogs = func(uint64, uint64) ([]types.Log, error) {
		defer close(returned)
		close(entered)
		cancel()
		// Reply only after the client has handled its context cancellation.
		<-release
		return nil, ctx.Err()
	}
	batch, err := func() (*claimScan, error) {
		defer close(release)
		return chain.scanClaims(ctx, app, previous.At.Number, previous, 0)
	}()
	select {
	case <-entered:
		<-returned
	default:
		t.Fatal("the claim scan returned before the log request")
	}
	api.getLogs = nil
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, batch)
}

func TestIORCancelledSuffixRemainsUnread(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	watchAcceptedAfterStage(api, 41)
	previous := certifiedStagePrefix(api)
	requireClaimScanCancelledDuringLogs(t, chain, api, app, previous)
	require.Zero(t, previous.Accepted.Sign())
	batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
	require.NoError(t, err)
	require.Len(t, batch.Claims, 1)
	require.EqualValues(t, 41, api.filters[1].FromBlock.ToInt().Uint64())
}

func TestIORIncompleteAcceptanceDoesNotUseLocalPointFallback(t *testing.T) {
	for _, status := range []uint8{claimStatusUnstaged, claimStatusStaged, claimStatusAccepted} {
		for _, foreclosed := range []bool{false, true} {
			name := map[uint8]string{
				claimStatusUnstaged: "unstaged",
				claimStatusStaged:   iorStagedStream,
				claimStatusAccepted: iorAcceptedStream,
			}[status]
			if foreclosed {
				name += "/foreclosed"
			}
			t.Run(name, func(t *testing.T) {
				chain, api, app := newClaimScanHistory(t)
				chain.defaultBlock = model.DefaultBlock_Finalized
				app.ConsensusType = model.Consensus_Quorum
				if foreclosed {
					app.ForecloseBlock = 95
				}
				accepted := watchAcceptedAfterStage(api, 91)
				api.claimAt, api.claimStatus = nil, status
				previous := certifiedStagePrefix(api)
				// The provider omits the acceptance despite its positive counter delta.
				api.logs = api.logs[:1]
				batch, err := chain.scanClaims(t.Context(), app, 40, previous, 0)
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.Nil(t, batch)
				require.Zero(t, api.claimReads)
				require.Zero(t, previous.Accepted.Sign())
				api.logs = append(api.logs, accepted)
				batch, err = chain.scanClaims(t.Context(), app, 40, previous, 0)
				require.NoError(t, err)
				require.Len(t, batch.Claims, 1)
				require.Equal(t, common.HexToHash("0x33"), batch.Claims[0].Key.Machine)
				require.Equal(t, claimEvent(&accepted), claimEvent(batch.Claims[0].Acceptance))
			})
		}
	}
}

func TestIORAcceptedEventCannotOverrideDisagreeingStagedClaimState(t *testing.T) {
	chain, api, app := newClaimScanHistory(t)
	watchAcceptedAfterStage(api, 41)
	api.claimAt = nil
	api.claimStatus = claimStatusStaged
	batch, err := chain.scanClaims(t.Context(), app, 0, nil, 0)
	require.ErrorIs(t, err, txsender.ErrInconclusive)
	require.Nil(t, batch)
	require.Equal(t, 1, api.claimReads)
}
