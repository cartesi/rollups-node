// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestSnapshotCadenceDistinguishesRemovedApplicationFromMissingEpoch(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithEnabled(false).Create(ctx, t, repo)

	_, err := repo.SnapshotCadence(ctx, app.ID, 0)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	require.NotErrorIs(t, err, repository.ErrApplicationRemoved)

	require.NoError(t, repo.DeleteApplication(ctx, app.ID))
	_, err = repo.SnapshotCadence(ctx, app.ID, 0)
	require.ErrorIs(t, err, repository.ErrApplicationRemoved)
}

func TestSnapshotCatalogSelectsRejectedBoundaryAndFreezesCadence(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, repo)
	params, err := repo.GetExecutionParameters(ctx, app.ID)
	require.NoError(t, err)
	require.Equal(t, uint64(64), params.SnapshotGapInputs)
	params.SnapshotGapInputs = 0
	require.ErrorContains(t, repo.UpdateExecutionParameters(ctx, params), "at least 1")
	params.SnapshotGapInputs = 2
	require.NoError(t, repo.UpdateExecutionParameters(ctx, params))
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).WithInputBounds(0, 2).Build()
	inputs := []*model.Input{
		repotest.NewInputBuilder().Build(),
		repotest.NewInputBuilder().WithIndex(1).Build(),
	}
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: inputs}, 10))

	cadence, err := repo.SnapshotCadence(ctx, app.ID, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, repository.SnapshotCadence{Gap: 2}, cadence)
	first := &model.AdvanceResult{Status: model.InputCompletionStatus_Accepted, StateProof: *repotest.DummyStateProof(),
		SnapshotGapInputs: &cadence.Gap, IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity}
	require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, first))
	params.SnapshotGapInputs = 1
	require.NoError(t, repo.UpdateExecutionParameters(ctx, params))
	cadence, err = repo.SnapshotCadence(ctx, app.ID, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, repository.SnapshotCadence{Gap: 2, Frozen: true}, cadence)

	second := &model.AdvanceResult{InputIndex: 1, Status: model.InputCompletionStatus_Rejected,
		StateProof: first.StateProof, SnapshotURI: new("registered/2"),
		IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity}
	require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, second))
	miss, err := repo.SnapshotAtOrBefore(ctx, app.ID, 0, 1)
	require.NoError(t, err)
	require.Nil(t, miss)
	ref, err := repo.SnapshotAtOrBefore(ctx, app.ID, 2, 5)
	require.NoError(t, err)
	require.Equal(t, &repository.SnapshotReference{
		SnapshotBoundary: repository.SnapshotBoundary{Position: 2, URI: "registered/2"},
		MachineHash:      first.MachineHash,
	}, ref)

	wrongProof := first.StateProof
	wrongProof.MachineHash[0] ^= 1
	err = repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, &wrongProof, ref.SnapshotBoundary)
	require.ErrorAs(t, err, new(*repository.SnapshotProofRootMismatch))
	require.ErrorIs(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, &first.StateProof,
		repository.SnapshotBoundary{Position: 2, URI: "different/2"}), repository.ErrSnapshotReferenceChanged)

	stillClosed, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, stillClosed.Status)
	require.NoError(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, &first.StateProof, ref.SnapshotBoundary))
	stored, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
	require.Equal(t, first.MachineHash, *stored.MachineHash)
}

func TestSnapshotSweepReadsAfterInflightCommit(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	app, _ := seedEpochPublication(t, repo)

	writer, err := repo.db.Begin(ctx)
	require.NoError(t, err)
	defer writer.Rollback(ctx) //nolint:errcheck
	var appID int64
	require.NoError(t, writer.QueryRow(ctx, `SELECT id FROM application WHERE id = $1 FOR NO KEY UPDATE`, app.ID).Scan(&appID))
	const uri = "registered/in-flight/1"
	_, err = writer.Exec(ctx, `UPDATE input SET snapshot_uri = $2 WHERE epoch_application_id = $1 AND index = 0`, app.ID, uri)
	require.NoError(t, err)

	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		done <- repo.WithSnapshotReferences(ctx, app.ID, func(_ context.Context, references map[uint64]string) error {
			if references[1] != uri {
				return fmt.Errorf("in-flight snapshot reference was absent after acquiring the lock")
			}
			return nil
		})
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := repo.db.QueryRow(ctx, `
			SELECT EXISTS (
			    SELECT FROM pg_stat_activity
			    WHERE wait_event_type = 'Lock' AND query = 'SELECT id FROM application WHERE id = $1 FOR SHARE'
			)`).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, writer.Commit(ctx))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestSnapshotSweepDefersWhenAnApplicationLockCannotBeAcquired(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	app := repotest.NewApplicationBuilder().Create(ctx, t, repo)

	writer, err := repo.db.Begin(ctx)
	require.NoError(t, err)
	defer writer.Rollback(ctx) //nolint:errcheck
	var locked int64
	require.NoError(t, writer.QueryRow(ctx, `SELECT id FROM application WHERE id = $1 FOR NO KEY UPDATE`, app.ID).Scan(&locked))

	reconciled := false
	err = repo.WithSnapshotReferences(ctx, app.ID, func(context.Context, map[uint64]string) error {
		reconciled = true
		return nil
	})
	require.ErrorIs(t, err, repository.ErrLockTimeout)
	require.False(t, reconciled, "the filesystem callback requires the application lock")
}

func TestSnapshotSweepReleasesTheApplicationAtTheOperationDeadline(t *testing.T) {
	r := newEpochPublicationRepository(t).(*PostgresRepository)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	app := repotest.NewApplicationBuilder().Create(ctx, t, r)
	cfg := r.db.Config()
	cfg.MaxConns = 1 // The sweep uses the backend whose PID the test reads.
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	sweeper := &PostgresRepository{db: pool}
	var sweepPID int32
	require.NoError(t, pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&sweepPID))

	observer, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, observer.Close(context.Background())) })
	_, err = observer.Exec(ctx, "SET lock_timeout = '200ms'")
	require.NoError(t, err)
	write := func() error {
		_, err := observer.Exec(ctx, `UPDATE application SET updated_at = now() WHERE id = $1`, app.ID)
		return err
	}
	sweepState := func() string {
		var state string
		err := observer.QueryRow(ctx, `SELECT coalesce(state, '') FROM pg_stat_activity WHERE pid = $1`, sweepPID).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) {
			return "disconnected"
		}
		require.NoError(t, err)
		return state
	}

	operation, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	err = sweeper.WithSnapshotReferences(operation, app.ID, func(ctx context.Context, _ map[uint64]string) error {
		require.Equal(t, "idle in transaction", sweepState())
		var held *pgconn.PgError
		require.ErrorAs(t, write(), &held)
		require.Equal(t, "55P03", held.Code, "the sweep must hold the application lock")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the sweep context did not end at the operation deadline")
		}
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, write(), "a writer must get the application row after the sweep returns")
	require.Eventually(t, func() bool { return sweepState() == "idle" }, 2*time.Second, 10*time.Millisecond,
		"the rollback must end the transaction on the sweep session")
}

func TestSnapshotRetentionUsesGreatestAcceptedEpoch(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_Quorum).Create(ctx, t, repo)
	var epochs []*model.Epoch
	for index := uint64(0); index < 3; index++ {
		position := index + 1
		epoch := repotest.NewEpochBuilder(app.ID).WithIndex(index).
			WithBlocks(10*index, 10*index+9).WithStatus(model.EpochStatus_Closed).WithInputBounds(index, position).Build()
		input := repotest.NewInputBuilder().WithEpochIndex(index).WithIndex(index).WithBlockNumber(10*index + 1).Build()
		require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: {input}}, 10*position))
		proof := repotest.DummyStateProof()
		uri := fmt.Sprintf("registered/%d", position)
		result := &model.AdvanceResult{EpochIndex: index, InputIndex: index,
			Status: model.InputCompletionStatus_Accepted, StateProof: *proof}
		require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, result))
		require.ErrorIs(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, index, proof,
			repository.SnapshotBoundary{Position: position}), repository.ErrSnapshotBoundaryRequired)
		require.NoError(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, index, proof,
			repository.SnapshotBoundary{Position: position, URI: uri}))
		epoch, err := repo.GetEpoch(ctx, app.Name, index)
		require.NoError(t, err)
		require.Equal(t, model.EpochStatus_InputsProcessed, epoch.Status)
		epochs = append(epochs, epoch)
	}
	ref, err := repo.SnapshotReleaseReference(ctx, app.ID)
	require.NoError(t, err)
	require.Nil(t, ref, "an empty accepted prefix cannot authorize removal")
	for _, index := range []int{1, 0} {
		repotest.AdvanceEpochStatus(ctx, t, repo, app.Name, epochs[index], model.EpochStatus_ClaimAccepted)
	}
	ref, err = repo.SnapshotReleaseReference(ctx, app.ID)
	require.NoError(t, err)
	require.Equal(t, uint64(1), ref.EpochIndex)
	require.Equal(t, uint64(2), ref.Position)
	require.Equal(t, *epochs[1].MachineHash, ref.MachineHash)

	ref.URI = "wrong"
	_, err = repo.ReleaseSnapshots(ctx, app.ID, *ref)
	require.ErrorIs(t, err, repository.ErrSnapshotReferenceChanged)
	ref.URI = "registered/2"
	released, err := repo.ReleaseSnapshots(ctx, app.ID, *ref)
	require.NoError(t, err)
	require.Equal(t, []repository.SnapshotBoundary{{Position: 1, URI: "registered/1"}}, released)
	for position := uint64(1); position <= 3; position++ {
		got, err := repo.SnapshotAtOrBefore(ctx, app.ID, position, position)
		require.NoError(t, err)
		if position == 1 {
			require.Nil(t, got)
		} else {
			require.Equal(t, position, got.Position)
		}
	}

	repotest.AdvanceEpochStatus(ctx, t, repo, app.Name, epochs[2], model.EpochStatus_ClaimAccepted)
	newRef, err := repo.SnapshotReleaseReference(ctx, app.ID)
	require.NoError(t, err)
	require.NotNil(t, newRef)
	require.Equal(t, uint64(3), newRef.Position)
	newRef.URI = "registered/3"

	_, err = repo.ReleaseSnapshots(ctx, app.ID, *ref)
	require.ErrorIs(t, err, repository.ErrSnapshotReferenceChanged, "the accepted epoch changed after verification")
	require.NoError(t, repo.UpdateApplicationStatus(ctx, app.ID, model.ApplicationStatus_Diverged, new("accepted root diverged")))

	noRef, err := repo.SnapshotReleaseReference(ctx, app.ID)
	require.NoError(t, err)
	require.Nil(t, noRef)
	_, err = repo.ReleaseSnapshots(ctx, app.ID, *newRef)
	require.ErrorIs(t, err, repository.ErrApplicationNotRunnable, "the application changed status after verification")

	for position := uint64(2); position <= 3; position++ {
		retained, err := repo.SnapshotAtOrBefore(ctx, app.ID, position, position)
		require.NoError(t, err)
		require.NotNil(t, retained)
		require.Equal(t, fmt.Sprintf("registered/%d", position), retained.URI)
	}
}

func TestDaveAcceptanceWithoutSubmissionReleasesOldSnapshot(t *testing.T) {
	r := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).WithInputBounds(0, 2).Build()
	inputs := []*model.Input{repotest.NewInputBuilder().Build(), repotest.NewInputBuilder().WithIndex(1).Build()}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: inputs}, 10))

	proof := repotest.DummyStateProof()
	const earlyURI = "dave/first"
	const finalURI = "dave/final"
	for index, uri := range []string{earlyURI, finalURI} {
		require.NoError(t, r.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
			InputIndex: uint64(index), Status: model.InputCompletionStatus_Accepted,
			StateProof: *proof, SnapshotURI: &uri,
			IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity,
		}))
	}
	require.NoError(t, r.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof,
		repository.SnapshotBoundary{Position: 2, URI: finalURI}))
	epoch, err := r.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	repotest.AdvanceEpochStatus(ctx, t, r, app.Name, epoch, model.EpochStatus_ClaimAccepted)
	require.Nil(t, epoch.SubmittedAtBlock)
	require.Nil(t, epoch.SubmittedTransactionHash)
	reference, err := r.SnapshotReleaseReference(ctx, app.ID)
	require.NoError(t, err)
	require.NotNil(t, reference)
	require.Equal(t, epoch.Index, reference.EpochIndex)
	require.EqualValues(t, 2, reference.Position)
	reference.URI = finalURI
	released, err := r.ReleaseSnapshots(ctx, app.ID, *reference)
	require.NoError(t, err)
	require.Equal(t, []repository.SnapshotBoundary{{Position: 1, URI: earlyURI}}, released)
}

func TestSnapshotTemplateBoundaryRequiresCanonicalRoot(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	ctx := t.Context()
	app := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, repo)
	epoch := repotest.NewEpochBuilder(app.ID).WithStatus(model.EpochStatus_Closed).Build()
	require.Zero(t, epoch.InputIndexUpperBound)
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: nil}, 10))
	boundary := repository.SnapshotBoundary{Position: 0}
	proof := repotest.DummyStateProof()
	proof.MachineHash = app.TemplateHash
	proof.MachineHash[0] ^= 1
	err := repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof, boundary)
	require.ErrorAs(t, err, new(*repository.SnapshotProofRootMismatch))
	stored, err := repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_Closed, stored.Status)
	proof.MachineHash = app.TemplateHash
	require.ErrorIs(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof,
		repository.SnapshotBoundary{URI: "registered/0"}), repository.ErrSnapshotReferenceChanged)
	require.NoError(t, repo.UpdateEpochInputsProcessed(ctx, app.ID, app.Name, epoch.Index, proof, boundary))
	stored, err = repo.GetEpoch(ctx, app.Name, epoch.Index)
	require.NoError(t, err)
	require.Equal(t, model.EpochStatus_InputsProcessed, stored.Status)
	require.Equal(t, app.TemplateHash, *stored.MachineHash)
}

func TestSnapshotURIUpdateEnforcesImmutableReference(t *testing.T) {
	repo := newEpochPublicationRepository(t).(*PostgresRepository)
	app, _ := seedEpochPublication(t, repo)
	ctx := t.Context()
	const query = "UPDATE input SET snapshot_uri = $2 WHERE epoch_application_id = $1 AND index = 0"
	for _, uri := range []string{"boundary/1", "boundary/1"} {
		_, err := repo.db.Exec(ctx, query, app.ID, uri)
		require.NoError(t, err)
	}
	_, err := repo.db.Exec(ctx, query, app.ID, "other/1")
	require.ErrorContains(t, err, "cannot replace an input snapshot reference")
	ref, err := repo.SnapshotAtOrBefore(ctx, app.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, "boundary/1", ref.URI)
	_, err = repo.db.Exec(ctx, query, app.ID, nil)
	require.NoError(t, err)
	ref, err = repo.SnapshotAtOrBefore(ctx, app.ID, 1, 1)
	require.NoError(t, err)
	require.Nil(t, ref)
}

func TestSnapshotCadenceFreezesAtFirstInputOfLaterEpoch(t *testing.T) {
	repo := newEpochPublicationRepository(t)
	ctx := t.Context()
	app, previous := seedEpochPublication(t, repo)
	const first, second = 1, 2
	later := repotest.NewEpochBuilder(app.ID).WithIndex(previous.Index+1).
		WithStatus(model.EpochStatus_Closed).WithBlocks(10, 19).WithInputBounds(first, second+1).Build()
	input := repotest.NewInputBuilder().WithEpochIndex(later.Index).WithIndex(first).WithBlockNumber(11).Build()
	nextInput := repotest.NewInputBuilder().WithEpochIndex(later.Index).WithIndex(second).WithBlockNumber(12).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{later: {input, nextInput}}, 20))

	cadence, err := repo.SnapshotCadence(ctx, app.ID, later.Index)
	require.NoError(t, err)
	require.Equal(t, repository.SnapshotCadence{EpochStart: first, Gap: model.PrtDefaultSnapshotGapInputs}, cadence)
	require.NoError(t, repo.StoreAdvanceResult(ctx, app.ID, &model.AdvanceResult{
		EpochIndex: later.Index, InputIndex: first, Status: model.InputCompletionStatus_Accepted,
		StateProof: *repotest.DummyStateProof(), SnapshotGapInputs: &cadence.Gap,
		IsDaveConsensus: true, PaddingRepetitions: model.InputHashCollectionCapacity,
	}))

	params, err := repo.GetExecutionParameters(ctx, app.ID)
	require.NoError(t, err)
	params.SnapshotGapInputs = 2
	require.NoError(t, repo.UpdateExecutionParameters(ctx, params))
	frozen, err := repo.SnapshotCadence(ctx, app.ID, later.Index)
	require.NoError(t, err)
	require.Equal(t, repository.SnapshotCadence{EpochStart: first, Gap: model.PrtDefaultSnapshotGapInputs, Frozen: true}, frozen)

	next := repotest.NewEpochBuilder(app.ID).WithIndex(later.Index+1).
		WithStatus(model.EpochStatus_Open).WithBlocks(20, 29).WithInputBounds(second+1, second+2).Build()
	input = repotest.NewInputBuilder().WithEpochIndex(next.Index).WithIndex(second + 1).WithBlockNumber(21).Build()
	require.NoError(t, repo.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{next: {input}}, 21))
	cadence, err = repo.SnapshotCadence(ctx, app.ID, next.Index)
	require.NoError(t, err)
	require.Equal(t, repository.SnapshotCadence{EpochStart: second + 1, Gap: 2}, cadence)
}
