// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package claimer

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/postgres"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIORAcceptanceDiagnosticsFromPostgres(t *testing.T) {
	ctx := t.Context()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	unlock, err := db.LockTestPostgres(ctx, endpoint)
	require.NoError(t, err)
	t.Cleanup(unlock)

	proof := repotest.KeccakStateProof(common.HexToHash("0x11"))
	calculated := common.HexToHash("0x22")
	own := repository.ClaimFact{
		WindowEnd: 9,
		Machine:   proof.MachineHash,
		Outputs:   proof.TxBufferDataBlock,
		Stage:     &repository.EpochEvent{Block: 32, TransactionHash: common.HexToHash("0x32")},
		Acceptance: &repository.EpochEvent{
			Block: 40, TransactionHash: common.HexToHash("0x40"),
		},
	}
	later := repository.ClaimFact{
		WindowEnd: 19,
		Machine:   common.HexToHash("0x20"),
		Outputs:   common.HexToHash("0x21"),
		Stage:     &repository.EpochEvent{Block: 22, TransactionHash: common.HexToHash("0x22")},
		Acceptance: &repository.EpochEvent{
			Block: 30, TransactionHash: common.HexToHash("0x30"),
		},
	}
	laterAfterOwn := later
	laterAfterOwn.Stage = &repository.EpochEvent{Block: 52, TransactionHash: common.HexToHash("0x52")}
	laterAfterOwn.Acceptance = &repository.EpochEvent{Block: 60, TransactionHash: common.HexToHash("0x60")}
	differentMachine, differentRoot := own, own
	differentMachine.Machine = common.HexToHash("0x44")
	differentRoot.Outputs = calculated

	type diagnosticVisit struct {
		head             uint64
		fact             *repository.ClaimFact
		covered, matched int
	}
	for _, tc := range []struct {
		name     string
		visits   []diagnosticVisit
		coverage *repository.ClaimFact
	}{
		{
			name:     "coverage first, then the exact result",
			visits:   []diagnosticVisit{{30, &later, 1, 0}, {39, &own, 1, 0}, {40, nil, 1, 1}, {41, nil, 1, 1}},
			coverage: &later,
		},
		{
			name:   "exact result first, then later coverage",
			visits: []diagnosticVisit{{39, &own, 0, 0}, {40, nil, 0, 1}, {60, &laterAfterOwn, 0, 1}, {61, nil, 0, 1}},
		},
		{
			name:     "only a later window is accepted",
			visits:   []diagnosticVisit{{30, &later, 1, 0}, {31, nil, 1, 0}},
			coverage: &later,
		},
		{
			name:     "different machine",
			visits:   []diagnosticVisit{{40, &differentMachine, 1, 0}, {41, nil, 1, 0}},
			coverage: &differentMachine,
		},
		{
			name:     "outputs root equals the calculated root instead of the declared root",
			visits:   []diagnosticVisit{{40, &differentRoot, 1, 0}, {41, nil, 1, 0}},
			coverage: &differentRoot,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.SetupTestPostgres(endpoint))
			repo, err := postgres.NewPostgresRepository(t.Context(), endpoint, 1, 0)
			require.NoError(t, err)
			t.Cleanup(repo.Close)
			app, epoch := seedPostgresIORClaim(t, repo, &proof, calculated)
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			observer := &independentClaimObserver{policy: model.DefaultBlock_Finalized, repository: repo,
				blockchain: &observationTestChain{}, logger: logger}
			service := &Service{defaultBlock: observer.policy, claimObserver: observer}
			service.Logger = logger

			for _, visit := range tc.visits {
				if visit.fact != nil {
					fact := *visit.fact
					require.NoError(t, repo.StoreClaimFacts(t.Context(), app.ID, 0, fact.Acceptance.Block, []repository.ClaimFact{fact}))
					if fact.WindowEnd == epoch.LastBlock {
						page, err := repo.SelectClaimDiagnosticsPage(t.Context(), repository.ClaimCursor{}, 2, false)
						require.NoError(t, err)
						require.Len(t, page.Work, 1)
						row := page.Work[0].Epoch
						require.Equal(t, epoch.Index, row.Index)
						assert.Equal(t, &fact.Acceptance.TransactionHash, row.AcceptedTransactionHash)
						assert.Equal(t, &fact.Machine, row.ChainMachineHash)
						assert.Equal(t, &fact.Outputs, row.ChainOutputsRoot)
					}
				}

				require.NoError(t, service.observeClaimDiagnostics(t.Context(), visit.head))
				stored, err := repo.GetEpoch(t.Context(), app.Name, epoch.Index)
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.Equal(t, model.EpochStatus_ClaimComputed, stored.Status, "the diagnostic precedes reconciliation")
				covered := claimerIORRecords(t, &logs, claimerIORInputsFinalized)
				matched := claimerIORRecords(t, &logs, claimerIORAccepted)
				assert.Len(t, covered, visit.covered, "observation block %d", visit.head)
				assert.Len(t, matched, visit.matched, "observation block %d", visit.head)
				if visit.covered == 1 && len(covered) == 1 {
					require.EqualValues(t, tc.coverage.WindowEnd, covered[0]["accepted_last_block"])
					require.Equal(t, tc.coverage.Acceptance.TransactionHash.Hex(), covered[0]["event_transaction"])
				}
				if visit.matched == 1 && len(matched) == 1 {
					require.Equal(t, app.Name, matched[0]["application"])
					require.EqualValues(t, epoch.Index, matched[0]["epoch_index"])
					require.EqualValues(t, own.Acceptance.Block, matched[0]["accepted_at_block"])
					require.Equal(t, own.Acceptance.TransactionHash.Hex(), matched[0]["accepted_transaction"])
					require.Equal(t, proof.TxBufferDataBlock.Hex(), matched[0]["declared_outputs_root"])
				}
			}
		})
	}
}

func seedPostgresIORClaim(
	t *testing.T, repo repository.Repository, proof *model.StateProof, calculated common.Hash,
) (*model.Application, *model.Epoch) {
	t.Helper()
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
	target := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithBlocks(0, 9).
		WithInputBounds(0, 1).WithStatus(model.EpochStatus_Closed).Build()
	next := repotest.NewEpochBuilder(app.ID).WithIndex(1).WithBlocks(10, 19).
		WithInputBounds(1, 2).WithStatus(model.EpochStatus_Closed).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{
		target: {repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()},
		next:   {repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(15).Build()},
	}, 65))
	require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
		EpochIndex: target.Index, InputIndex: 0, Status: model.InputCompletionStatus_Accepted, StateProof: *proof,
	}))
	require.NoError(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, target.Index, proof, repotest.SnapshotBoundary(1)))
	target.CalculatedOutputsRoot = &calculated
	require.NoError(t, repo.StoreClaimAndProofs(ctx, target, nil))
	return app, target
}
