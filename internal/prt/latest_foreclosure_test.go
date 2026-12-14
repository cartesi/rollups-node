// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"github.com/cartesi/rollups-node/internal/txsender"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/pkg/contracts/iapplication"
	"github.com/ethereum/go-ethereum"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type foreclosedActionBackend struct {
	*deliveryBackendFake
	selector, output []byte
}

func (b *foreclosedActionBackend) Call(ctx context.Context, msg ethereum.CallMsg, head txsender.BlockRef) ([]byte, error) {
	if bytes.Equal(msg.Data, b.selector) {
		return b.output, nil
	}
	return b.deliveryBackendFake.Call(ctx, msg, head)
}

// GR probe: the latest view shows IApplication.isForeclosed() before the
// observer records the foreclosure (for example under the finalized policy).
func TestLatestForeclosureIsAProtocolWait(t *testing.T) {
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, mock.Anything).Return((*uint64)(nil), nil).Maybe()
	deliveryJoinAdapter(f, f.epoch, 50)
	f.d.observedFacts = f.chainRef(100)
	abi, err := iapplication.IApplicationMetaData.GetAbi()
	require.NoError(t, err)
	method := abi.Methods["isForeclosed"]
	output, err := method.Outputs.Pack(true)
	require.NoError(t, err)
	f.d.deliveryBackend = &foreclosedActionBackend{deliveryBackendFake: f.backend, selector: method.ID, output: output}

	key := deploymentIdentity(f.app)
	require.False(t, f.d.deployments.capture(key).snapshot.Recheck)
	call, joinErr := f.d.planAction(t.Context(), f.app, joinTournament, f.block, f.chainRef(100))
	require.Nil(t, call)
	// A root join keeps errProtocolWait itself, not the wait type of a new stage or accept,
	// so its wait stays ordinary work for the optional sentry turn.
	require.Same(t, errProtocolWait, joinErr)
	_, _, err = f.d.candidates(t.Context(), f.block, f.chainRef(100))
	require.ErrorIs(t, err, errProtocolWait)
	require.True(t, deliveryWaitOnly(err))
	require.False(t, f.d.deployments.capture(key).snapshot.Recheck)
	require.NotContains(t, logs.String(), "PRT cannot join tournament")
}
