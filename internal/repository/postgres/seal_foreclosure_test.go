// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const sealForeclosureBlock = 20

func seedDaveForeclosure(t *testing.T, r *PostgresRepository) repository.ForeclosureRequest {
	t.Helper()
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_PRT)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	admission := repotest.VerifyDeploymentFixture(ctx, t, r, app, sealForeclosureBlock)
	_, err = r.db.Exec(ctx, "UPDATE application SET last_input_check_block=0 WHERE id=$1", id)
	require.NoError(t, err)
	initial := &model.Epoch{Index: 0, FirstBlock: 1, LastBlock: 10, Status: model.EpochStatus_Closed,
		TournamentAddress: new(repotest.UniqueAddress())}
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, repository.NewDaveInputSource(app), 0, sealForeclosureBlock-1,
		[]repository.SealedEpoch{{Epoch: initial}}))
	for _, role := range []string{deliveryObserverKey, deliveryPRTKey} {
		require.NoError(t, r.SaveNodeConfigRaw(ctx, role, []byte(`{"DefaultBlock":"FINALIZED"}`)))
	}
	require.NoError(t, r.UpdateApplicationForeclosure(ctx, id, sealForeclosureBlock, repotest.UniqueHash(), sealForeclosureBlock))
	return repository.ForeclosureRequest{ApplicationID: id, ObservedBlock: sealForeclosureBlock, Deployment: admission}
}

func successorAtForeclosure(index, firstBlock, lowerBound, upperBound uint64, inputs ...*model.Input) repository.SealedEpoch {
	return repository.SealedEpoch{
		Epoch: &model.Epoch{Index: index, FirstBlock: firstBlock, LastBlock: sealForeclosureBlock, Status: model.EpochStatus_Closed,
			InputIndexLowerBound: lowerBound, InputIndexUpperBound: upperBound, TournamentAddress: new(repotest.UniqueAddress())},
		Inputs:     inputs,
		Acceptance: &repository.EpochEvent{Block: sealForeclosureBlock, TransactionHash: repotest.UniqueHash()},
	}
}

func TestDaveSealWriteRejectsDisabledApplicationWithoutMovingCursor(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedProgressApplication(t, r, model.Consensus_PRT)
	const block uint64 = 10
	initial := &model.Epoch{Index: 0, FirstBlock: 1, LastBlock: block, Status: model.EpochStatus_Closed,
		TournamentAddress: new(repotest.UniqueAddress())}
	seals := []repository.SealedEpoch{{Epoch: initial}}
	source := progressSource(t, r)

	require.NoError(t, r.UpdateApplicationEnabled(ctx, id, false))
	require.ErrorIs(t, r.StoreDaveSealedEpochs(ctx, source, 0, block, seals), repository.ErrApplicationDisabled)
	cursor, err := r.GetEventLastCheckBlock(ctx, id, model.MonitoredEvent_EpochSealed)
	require.NoError(t, err)
	require.Zero(t, cursor)
	epoch, err := r.GetEpoch(ctx, "progress", 0)
	require.NoError(t, err)
	require.Nil(t, epoch)

	require.NoError(t, r.UpdateApplicationEnabled(ctx, id, true))
	require.ErrorIs(t, r.StoreDaveSealedEpochs(ctx, source, 1, block, seals), repository.ErrNoUpdate)
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, source, 0, block, seals))
	require.Equal(t, initial.TournamentAddress, requireProgressEpoch(t, r, 0).TournamentAddress)
}

func TestDaveForeclosureWaitsForCommittedSealAndInputCoverage(t *testing.T) {
	r := openEpochProgressRepository(t)
	request := seedDaveForeclosure(t, r)
	id := request.ApplicationID
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	control, err := r.db.Begin(ctx)
	require.NoError(t, err)
	defer rollbackDeliveryTx(control)
	_, err = control.Exec(ctx, "SELECT 1 FROM epoch WHERE application_id=$1 AND index=0 FOR UPDATE", id)
	require.NoError(t, err)

	seal := successorAtForeclosure(1, 10, 0, 0)
	source := progressSource(t, r)
	done := make(chan error, 1)
	go func() {
		done <- r.StoreDaveSealedEpochs(ctx, source, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal})
	}()
	waitDeploymentEpochBlocker(t, r, control.Conn().PgConn().PID())
	waiting, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err, "the classifier must not wait for the application lock")
	require.Equal(t, repository.ForeclosureInputCoverage, waiting.WaitCause)
	require.EqualValues(t, sealForeclosureBlock-1, waiting.ConsensusCoverage)
	require.False(t, waiting.Ready)
	require.Zero(t, waiting.Changed)
	require.NoError(t, control.Commit(ctx))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiting, err = r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.Equal(t, repository.ForeclosureInputCoverage, waiting.WaitCause)
	require.EqualValues(t, sealForeclosureBlock-1, waiting.InputCoverage)
	require.EqualValues(t, sealForeclosureBlock, waiting.ConsensusCoverage)
	require.False(t, waiting.Ready)

	open := &model.Epoch{Index: 2, FirstBlock: sealForeclosureBlock, LastBlock: sealForeclosureBlock, Status: model.EpochStatus_Open}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r),
		map[*model.Epoch][]*model.Input{open: nil}, sealForeclosureBlock))
	finished, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.True(t, finished.Ready)
	require.Empty(t, finished.WaitCause)
	require.EqualValues(t, 2, finished.Changed)
	accepted := requireProgressEpoch(t, r, 0)
	require.Equal(t, &seal.Acceptance.TransactionHash, accepted.AcceptedTransactionHash)
	require.Equal(t, model.EpochStatus_Closed, accepted.Status)
	require.False(t, accepted.Foreclosed)
	require.True(t, requireProgressEpoch(t, r, 1).Foreclosed)
	open = requireProgressEpoch(t, r, 2)
	require.Equal(t, model.EpochStatus_Open, open.Status)
	require.EqualValues(t, sealForeclosureBlock, open.FirstBlock)
	require.True(t, open.Foreclosed)
	pending, err := r.HasUndrainedEpochsBeforeBlock(ctx, id, sealForeclosureBlock)
	require.NoError(t, err)
	require.False(t, pending, "the accepted prefix and the empty open epoch have no pending inputs")
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, source, sealForeclosureBlock-1, sealForeclosureBlock, []repository.SealedEpoch{seal}))
}

func TestDaveConflictingAcceptRollsBackSameBlockSeals(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	request := seedDaveForeclosure(t, r)
	id := request.ApplicationID
	open := &model.Epoch{Index: 1, FirstBlock: 10, LastBlock: 10, Status: model.EpochStatus_Open}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r), map[*model.Epoch][]*model.Input{open: nil}, 10))

	// Inject the inconsistent projection the real seal writer must reject.
	_, err := r.db.Exec(ctx, "UPDATE epoch SET foreclosed=true WHERE application_id=$1 AND index=1", id)
	require.NoError(t, err)
	before := requireProgressEpoch(t, r, 1)
	input := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(sealForeclosureBlock).Build()
	first := successorAtForeclosure(1, 10, 0, 1, input)
	second := successorAtForeclosure(2, sealForeclosureBlock, 1, 1)
	err = r.StoreDaveSealedEpochs(ctx, progressSource(t, r), sealForeclosureBlock-1, sealForeclosureBlock,
		[]repository.SealedEpoch{first, second})
	require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
	requireConstraint(t, err, "epoch_foreclosed_accept_check")

	require.Nil(t, requireProgressEpoch(t, r, 0).AcceptedAtBlock)
	require.Equal(t, before, requireProgressEpoch(t, r, 1))
	after, err := r.GetEpoch(ctx, "progress", 2)
	require.NoError(t, err)
	require.Nil(t, after)
	missing, err := r.GetInput(ctx, "progress", 0)
	require.NoError(t, err)
	require.Nil(t, missing)
	observed, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.EqualValues(t, 10, observed.LastInputCheckBlock)
	require.EqualValues(t, sealForeclosureBlock-1, observed.LastEpochCheckBlock)

	// When the input reader reaches F first, the unfinished seal still blocks classification.
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r), nil, sealForeclosureBlock))
	waiting, err := r.MarkForeclosedEpochs(ctx, request)
	require.NoError(t, err)
	require.Equal(t, repository.ForeclosureConsensusCoverage, waiting.WaitCause)
	require.False(t, requireProgressEpoch(t, r, 0).Foreclosed)
}

func TestDaveImmutableAcceptanceRollsBackBatch(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	id := seedDaveForeclosure(t, r).ApplicationID
	open := &model.Epoch{Index: 1, FirstBlock: 10, LastBlock: 10, Status: model.EpochStatus_Open}
	require.NoError(t, r.CreateEpochsAndInputs(ctx, progressApplication(t, r), map[*model.Epoch][]*model.Input{open: nil}, 10))
	_, err := r.db.Exec(ctx, `UPDATE epoch SET accepted_at_block=25,accepted_transaction_hash=decode(repeat('bb',32),'hex')
        WHERE application_id=$1 AND index=1`, id)
	require.NoError(t, err)
	before1 := requireProgressEpoch(t, r, 1)
	before0 := requireProgressEpoch(t, r, 0)
	reason := "prior chain divergence"
	require.NoError(t, r.UpdateApplicationStatus(ctx, id, model.ApplicationStatus_Diverged, &reason))
	first := successorAtForeclosure(1, 10, 0, 0)
	second := successorAtForeclosure(2, sealForeclosureBlock, 0, 0)
	err = r.StoreDaveSealedEpochs(ctx, progressSource(t, r), sealForeclosureBlock-1, sealForeclosureBlock,
		[]repository.SealedEpoch{first, second})
	require.ErrorIs(t, err, repository.ErrEpochEvidenceConflict)
	requireConstraint(t, err, "epoch_evidence_immutable")
	var conflict *repository.SealAcceptanceConflict
	require.ErrorAs(t, err, &conflict)
	require.EqualValues(t, 1, conflict.EpochIndex)
	require.Equal(t, *second.Acceptance, conflict.Acceptance)
	after0 := requireProgressEpoch(t, r, 0)
	require.Equal(t, before0, after0)
	require.Equal(t, before1, requireProgressEpoch(t, r, 1))
	missing, err := r.GetEpoch(ctx, "progress", 2)
	require.NoError(t, err)
	require.Nil(t, missing)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	require.EqualValues(t, 19, app.LastEpochCheckBlock)
	require.EqualValues(t, 10, app.LastInputCheckBlock)
	require.Equal(t, model.ApplicationStatus_Diverged, app.Status)
	require.Equal(t, &reason, app.Reason)
}

func TestDaveSealsSplitInputsInForeclosureBlock(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	seedDaveForeclosure(t, r)
	source := progressSource(t, r)
	left := repotest.NewInputBuilder().WithIndex(0).WithBlockNumber(sealForeclosureBlock).Build()
	right := repotest.NewInputBuilder().WithIndex(1).WithBlockNumber(sealForeclosureBlock).Build()
	first := successorAtForeclosure(1, 10, 0, 1, left)
	second := successorAtForeclosure(2, sealForeclosureBlock, 1, 2, right)
	seals := []repository.SealedEpoch{first, second}
	for range 2 {
		require.NoError(t, r.StoreDaveSealedEpochs(ctx, source, sealForeclosureBlock-1, sealForeclosureBlock, seals))
	}
	for i, want := range []*model.Input{left, right} {
		stored, err := r.GetInput(ctx, "progress", want.Index)
		require.NoError(t, err)
		require.EqualValues(t, i+1, stored.EpochIndex)
		require.Equal(t, want.RawData, stored.RawData)
		require.Equal(t, want.TransactionHash, stored.TransactionHash)
		require.EqualValues(t, sealForeclosureBlock, stored.BlockNumber)
	}
	require.Equal(t, &first.Acceptance.TransactionHash, requireProgressEpoch(t, r, 0).AcceptedTransactionHash)
	require.Equal(t, &second.Acceptance.TransactionHash, requireProgressEpoch(t, r, 1).AcceptedTransactionHash)
	require.Nil(t, requireProgressEpoch(t, r, 2).AcceptedAtBlock)
}

func TestForeclosureObservationPolicyGatesEachWriter(t *testing.T) {
	for _, consensus := range []model.Consensus{model.Consensus_Quorum, model.Consensus_PRT} {
		t.Run(consensus.String(), func(t *testing.T) {
			ctx := t.Context()
			r := openEpochProgressRepository(t)
			app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(ctx, t, r)
			epoch := repotest.NewEpochBuilder(app.ID).WithIndex(0).WithStatus(model.EpochStatus_Closed).WithBlocks(0, 9).Build()
			require.NoError(t, r.CreateEpochsAndInputs(ctx, app, map[*model.Epoch][]*model.Input{epoch: nil}, 20))
			request := prepareForeclosureFixture(t, r, app, 20)
			role := deliveryClaimerKey
			if consensus == model.Consensus_PRT {
				role = deliveryPRTKey
			}
			for _, name := range []string{deliveryObserverKey, role} {
				for _, policy := range []model.DefaultBlock{model.DefaultBlock_Safe, model.DefaultBlock_Latest} {
					require.NoError(t, r.SaveNodeConfigRaw(ctx, name, []byte(`{"DefaultBlock":"`+string(policy)+`"}`)))
					result, err := r.MarkForeclosedEpochs(ctx, request)
					require.NoError(t, err)
					require.Equal(t, repository.ForeclosureObservationPolicy, result.WaitCause, "%s under %s", name, policy)
					require.Zero(t, result.Changed)
					require.False(t, result.Ready)
				}
				require.NoError(t, r.SaveNodeConfigRaw(ctx, name, []byte(`{"DefaultBlock":"FINALIZED"}`)))
			}
			result, err := r.MarkForeclosedEpochs(ctx, request)
			require.NoError(t, err)
			require.True(t, result.Ready)
			require.EqualValues(t, 1, result.Changed)
		})
	}
}

func requireConstraint(t *testing.T, err error, name string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, name, pgErr.ConstraintName)
}
