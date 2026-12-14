// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository/postgres"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestProtectionBacklogForListedEpoch(t *testing.T) {
	ctx := t.Context()
	endpoint, err := db.GetTestDatabaseEndpoint()
	require.NoError(t, err)
	require.NoError(t, db.SetupTestPostgres(endpoint))
	repo, err := postgres.NewPostgresRepository(ctx, endpoint, 1, 0)
	require.NoError(t, err)
	t.Cleanup(repo.Close)

	for _, scenario := range []struct {
		name    string
		stopped bool
		warning string
	}{
		{"normal epoch", false, sealBacklogMessage},
		{"stop epoch", true, stopBacklogMessage},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, repo)
			epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).WithInputBounds(0, 1).Build()
			root := common.HexToAddress("0x1234")
			epoch.TournamentAddress = &root
			input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(epoch.FirstBlock).Build()
			require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {input}}, epoch.LastBlock))
			status, proof := model.InputCompletionStatus_Accepted, repotest.DummyStateProof()
			if scenario.stopped {
				status, proof = model.InputCompletionStatus_MachineHalted, repotest.DummyTerminalStateProof()
			}
			require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
				EpochIndex: epoch.Index, InputIndex: input.Index, Status: status, StateProof: *proof,
				IsDaveConsensus: true, PeriodicStateHashes: [][32]byte{repotest.UniqueHash()},
				PaddingRepetitions: model.InputHashCollectionCapacity - 1,
			}))
			if scenario.stopped {
				batch, err := repo.StoreStoppedInputs(ctx, app.ID, 1)
				require.NoError(t, err)
				require.EqualValues(t, 1, batch.PublishedEpochs)
				epoch, err = repo.GetEpoch(ctx, app.Name, epoch.Index)
				require.NoError(t, err)
			} else {
				repotest.AdvanceEpochStatus(ctx, t, repo, app.Name, epoch, model.EpochStatus_InputsProcessed)
			}

			app, err := repo.GetApplication(ctx, app.Name)
			require.NoError(t, err)
			require.NotNil(t, app)
			listed, _, err := getTournamentObservationEpochs(ctx, repo, app.Name)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, scenario.stopped, listed[0].MachineStopped)
			var out bytes.Buffer
			s := new(Service)
			s.Logger = slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
			clock := prtprotection.Clock{Root: root, EpochIndex: epoch.Index, ClosingBlock: new(epoch.LastBlock + 100)}
			const responseBudget uint64 = 25
			facts := txsender.BlockRef{Number: epoch.LastBlock + responseBudget}
			target := protectionTarget{index: epoch.Index, root: root, lower: 0, upper: 1, epoch: listed[0]}
			s.reportSealBacklog(ctx, app, target, clock, facts, rootSeal{root: root}, new(responseBudget), &epoch.LastBlock, nil)
			require.Contains(t, out.String(), `"level":"DEBUG"`)
			out.Reset()

			facts.Number++
			s.reportSealBacklog(ctx, app, target, clock, facts, rootSeal{root: root}, new(responseBudget), &epoch.LastBlock, nil)
			require.Contains(t, out.String(), scenario.warning)
			require.Contains(t, out.String(), `"level":"WARN"`)
			require.Contains(t, out.String(), `"epoch_status":"INPUTS_PROCESSED"`)
			require.Contains(t, out.String(), `"validation_pending":true`)
			out.Reset()

			repotest.AdvanceEpochStatus(ctx, t, repo, app.Name, epoch, model.EpochStatus_ClaimComputed)

			full, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
			require.NoError(t, err)
			require.NotNil(t, full)
			require.True(t, full.HasCompleteStateProof())
			listed, _, err = getTournamentObservationEpochs(ctx, repo, app.Name)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			row := listed[0]
			require.Equal(t, full.Index, row.Index)
			require.Equal(t, model.EpochStatus_ClaimComputed, row.Status)
			require.Equal(t, full.Commitment, row.Commitment)
			require.Nil(t, row.SubmittedAtBlock)
			require.Empty(t, row.TxBufferProof)
			require.Empty(t, row.IflagsYProof)
			require.Empty(t, row.HtifTohostProof)

			target.epoch = full
			s.reportSealBacklog(ctx, app, target, clock, facts, rootSeal{root: root}, new(responseBudget), &epoch.LastBlock, nil)
			require.Empty(t, out.String(), "the full row produces no waiting warning")
			target.epoch = row
			s.reportSealBacklog(ctx, app, target, clock, facts, rootSeal{root: root}, new(responseBudget), &epoch.LastBlock, nil)
			require.Empty(t, out.String(), "the listed row also shows the local result is ready")
		})
	}
}
