// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"

	. "github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/test/tooling/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func newEpochPublicationRepository(t *testing.T) repository.Repository {
	t.Helper()
	endpoint, err := db.GetTestDatabaseEndpoint()
	if err != nil {
		t.Skip(err)
	}
	require.NoError(t, db.SetupTestPostgres(endpoint))
	repo, err := NewPostgresRepository(t.Context(), endpoint, 1, 0)
	require.NoError(t, err)
	t.Cleanup(repo.Close)
	return repo
}

func seedEpochPublication(t *testing.T, repo repository.Repository, outputs ...[]byte) (*Application, *Epoch) {
	t.Helper()
	if len(outputs) == 0 {
		outputs = [][]byte{[]byte("output")}
	}
	app := repotest.NewApplicationBuilder().WithConsensus(Consensus_PRT).Create(t.Context(), t, repo)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(EpochStatus_Closed).
		WithBlocks(0, 9).WithInputBounds(0, 1).Build()
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(5).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(t.Context(), app, map[*Epoch][]*Input{epoch: {input}}, 10))
	require.NoError(t, repo.StoreAdvanceResult(t.Context(), app.ID, &AdvanceResult{
		EpochIndex: epoch.Index, InputIndex: input.Index, Status: InputCompletionStatus_Accepted,
		StateProof: *repotest.DummyStateProof(), Outputs: outputs,
		IsDaveConsensus: true, PaddingRepetitions: InputHashCollectionCapacity,
	}))
	return app, epoch
}

func TestEpochPublicationPreservesForeclosureAndMachineDuty(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	app, epoch := seedEpochPublication(t, r)
	result, err := r.MarkForeclosedEpochs(t.Context(), prepareForeclosureFixture(t, r, app, 100))
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Changed)
	boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
	proof := repotest.SnapshotStateProof(t.Context(), t, r, app.Name, boundary.Position)
	require.NoError(t, r.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, epoch.Index, proof, boundary))
	published, err := r.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.True(t, published.Foreclosed)
	require.Equal(t, EpochStatus_InputsProcessed, published.Status)
	repotest.AdvanceEpochStatus(t.Context(), t, r, app.Name, published, EpochStatus_ClaimComputed)
	require.True(t, published.Foreclosed)
	require.NotNil(t, published.CalculatedOutputsRoot)
}

func TestEpochPublicationDoesNotMisclassifyOtherFailures(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	app, epoch := seedEpochPublication(t, repo)
	foreclosedApp, _ := seedEpochPublication(t, repo)
	r := repo.(*PostgresRepository)
	result, err := r.MarkForeclosedEpochs(t.Context(), prepareForeclosureFixture(t, r, foreclosedApp, 100))
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Changed)
	for _, test := range []struct {
		name      string
		appID     int64
		appName   string
		epoch     uint64
		proofOnly bool
		want      error
	}{
		{name: "claim closed epoch", appID: app.ID, epoch: epoch.Index},
		{name: "claim missing epoch", appID: foreclosedApp.ID, epoch: 99},
		{name: "claim missing application", appID: -1, epoch: epoch.Index},
		{name: "proof missing epoch", appID: foreclosedApp.ID, appName: foreclosedApp.Name, epoch: 99, proofOnly: true},
		{name: "proof missing application", appID: -1, appName: "missing", epoch: epoch.Index, proofOnly: true,
			want: repository.ErrApplicationRemoved},
	} {
		t.Run(test.name, func(t *testing.T) {
			var err error
			if test.proofOnly {
				err = repo.UpdateEpochInputsProcessed(t.Context(), test.appID, test.appName, test.epoch, repotest.DummyStateProof(),
					repotest.SnapshotBoundary(epoch.InputIndexUpperBound))
			} else {
				err = repo.StoreClaimAndProofs(t.Context(), &Epoch{ApplicationID: test.appID, Index: test.epoch}, nil)
			}
			want := test.want
			if want == nil {
				want = repository.ErrNoUpdate
			}
			require.ErrorIs(t, err, want)
		})
	}

	// Normal publication still works in the presence of another foreclosed app.
	boundary := repotest.SnapshotBoundary(epoch.InputIndexUpperBound)
	proof := repotest.SnapshotStateProof(t.Context(), t, repo, app.Name, boundary.Position)
	require.NoError(t, repo.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, epoch.Index, proof, boundary))
	err = repo.UpdateEpochInputsProcessed(t.Context(), app.ID, app.Name, epoch.Index, proof, boundary)
	require.ErrorIs(t, err, repository.ErrNoUpdate, "a second publication changes no row")
	computed, err := repo.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	computed.CalculatedOutputsRoot = computed.TxBufferDataBlock
	computed.Commitment, computed.CommitmentProof = new(repotest.UniqueHash()), make([]common.Hash, repotest.CanonicalPRTRootHeight)
	require.NoError(t, repo.StoreClaimAndProofs(t.Context(), computed, nil))
	stored, err := repo.GetEpoch(t.Context(), app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, EpochStatus_ClaimComputed, stored.Status)
	require.Equal(t, computed.Commitment, stored.Commitment)
	require.Equal(t, computed.CommitmentProof, stored.CommitmentProof)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{
		repo.UpdateEpochInputsProcessed(canceled, app.ID, app.Name, epoch.Index, proof, boundary),
		repo.StoreClaimAndProofs(canceled, computed, nil),
	} {
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestEpochPublicationSchemaRejectsInvalidStatusOrMissingProof(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	for _, fixture := range []struct {
		status EpochStatus
		want   string
	}{
		{status: EpochStatus_Open, want: "invalid epoch status transition"},
		{status: EpochStatus_Closed, want: "epoch_published_validity_proof_check"},
	} {
		t.Run(fixture.status.String(), func(t *testing.T) {
			ctx := t.Context()
			app := repotest.NewApplicationBuilder().Create(ctx, t, repo)
			epoch := repotest.NewEpochBuilder(app.ID).WithStatus(fixture.status).Build()
			require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*Epoch][]*Input{epoch: nil}, 10))

			_, err := repo.db.Exec(ctx, `
				UPDATE epoch SET status = 'INPUTS_PROCESSED' WHERE application_id = $1 AND index = $2
			`, app.ID, epoch.Index)
			require.ErrorContains(t, err, fixture.want)
			stored, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
			require.NoError(t, err)
			require.Equal(t, fixture.status, stored.Status)
		})
	}
}
