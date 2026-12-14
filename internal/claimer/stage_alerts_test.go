// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestStageAlertDoesNotPublishBeyondInputCoverage(t *testing.T) {
	o, r, chain, app := observerFixture(t)
	var output bytes.Buffer
	o.logger = slog.New(slog.NewJSONHandler(&output, nil))
	app.ConsensusType = model.Consensus_Quorum
	app.LastInputCheckBlock = 15
	local := makeComputedEpoch(app, 0)
	local.LastBlock = 9
	r.epochs = map[uint64]*model.Epoch{0: local}
	chain.scan = func(context.Context, *model.Application, uint64, *claimRead) (*claimScan, error) {
		return observerBatch(15), nil
	}
	stage := observerFact(9, 21, common.HexToHash("0xbad"), *local.TxBufferDataBlock)
	uncovered := observerFact(19, 22, common.HexToHash("0xbeef"), *local.TxBufferDataBlock)
	chain.alertScan = func(from uint64, previous *claimRead) (*claimScan, error) {
		if previous != nil {
			require.EqualValues(t, 25, from)
			return nil, nil
		}
		require.EqualValues(t, 15, from)
		return observerBatch(25, stage, uncovered), nil
	}
	for range 2 {
		_, err := o.observe(t.Context(), 25)
		require.NoError(t, err)
	}
	require.Equal(t, 1, strings.Count(output.String(), "claim_stage_ahead_of_input_coverage"))
	require.Contains(t, output.String(), stage.Stage.TxHash.Hex())
	require.EqualValues(t, 15, r.factCoverage[app.ID])
	require.Empty(t, r.facts[app.ID])
	require.Equal(t, model.ApplicationStatus_OK, app.Status)
	require.Zero(t, r.statusCalls)
}

func TestStageAlertRechecksHeadWhenProofArrivesAfterScan(t *testing.T) {
	for _, open := range []bool{true, false} {
		label := claimPhaseAccepted
		if open {
			label = "open"
		}
		t.Run(label, func(t *testing.T) {
			o, r, chain, app := observerFixture(t)
			var logs bytes.Buffer
			o.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			app.LastInputCheckBlock = 15
			epoch := makeComputedEpoch(app, 0)
			epoch.LastBlock = 9
			incomplete := *epoch
			incomplete.CalculatedOutputsRoot = nil
			r.epochs = map[uint64]*model.Epoch{0: &incomplete}
			stage := observerFact(9, 21, common.HexToHash("0xffff"), *epoch.TxBufferDataBlock)
			chain.alertScan = func(from uint64, previous *claimRead) (*claimScan, error) {
				if previous == nil {
					require.EqualValues(t, 15, from)
					return observerBatch(22, stage), nil
				}
				require.EqualValues(t, 22, from)
				return observerBatch(25), nil
			}
			chain.stageOpenAt = func(at txsender.BlockRef) (bool, error) {
				require.EqualValues(t, 25, at.Number)
				return open, nil
			}
			state := &claimObservation{}
			require.NoError(t, o.observeStageAlerts(t.Context(), app, state, 25))
			require.Len(t, state.alertPending, 1)
			require.Empty(t, logs.String())

			r.epochs = map[uint64]*model.Epoch{0: epoch}
			require.NoError(t, o.observeStageAlerts(t.Context(), app, state, 25))
			require.Empty(t, state.alertPending)
			require.Equal(t, open, strings.Contains(logs.String(), "claim_stage_ahead_of_input_coverage"))
			require.Zero(t, r.statusCalls)
		})
	}
}
