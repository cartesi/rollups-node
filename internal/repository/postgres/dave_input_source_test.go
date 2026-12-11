// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package postgres

import (
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/stretchr/testify/require"
)

func TestDaveInputStoresRequireTheExactCheckedSource(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	seedDaveForeclosure(t, r)
	app, err := r.GetApplication(ctx, "progress")
	require.NoError(t, err)
	const priorSeal = sealForeclosureBlock - 1
	other := repotest.NewApplicationBuilder().WithConsensus(model.Consensus_PRT).Create(ctx, t, r)
	otherInitial := &model.Epoch{
		Index: 0, FirstBlock: 1, LastBlock: 10, Status: model.EpochStatus_Closed,
		TournamentAddress: new(repotest.UniqueAddress()),
	}
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, repository.NewDaveInputSource(other), 0, priorSeal,
		[]repository.SealedEpoch{{Epoch: otherInitial}}))
	other, err = r.GetApplication(ctx, other.Name)
	require.NoError(t, err)
	source := repository.NewDaveInputSource(app)
	input := repotest.NewInputBuilder().WithBlockNumber(sealForeclosureBlock).Build()
	closed := successorAtForeclosure(1, 10, 0, 1, input)
	open := &model.Epoch{Index: 1, FirstBlock: 10, LastBlock: sealForeclosureBlock,
		InputIndexUpperBound: 1, Status: model.EpochStatus_Open}
	epochs := map[*model.Epoch][]*model.Input{open: {input}}

	for _, field := range []struct {
		name   string
		change func(*repository.DaveInputSource)
	}{
		{"application ID", func(source *repository.DaveInputSource) { source.ApplicationID = other.ID }},
		{"application address", func(source *repository.DaveInputSource) { source.ApplicationAddress = repotest.UniqueAddress() }},
		{"Dave consensus address", func(source *repository.DaveInputSource) { source.ConsensusAddress = repotest.UniqueAddress() }},
		{"InputBox address", func(source *repository.DaveInputSource) { source.InputBox = repotest.UniqueAddress() }},
		{"scan floor", func(source *repository.DaveInputSource) { source.ScanFloor++ }},
	} {
		t.Run(field.name, func(t *testing.T) {
			ctx := t.Context()
			stale := source
			field.change(&stale)
			err := r.StoreDaveSealedEpochs(ctx, stale, priorSeal, sealForeclosureBlock, []repository.SealedEpoch{closed})
			require.ErrorIs(t, err, repository.ErrDaveInputSourceChanged)
			err = r.CreateDaveOpenEpochInputs(ctx, stale, epochs, sealForeclosureBlock)
			require.ErrorIs(t, err, repository.ErrDaveInputSourceChanged)
			for _, before := range []*model.Application{app, other} {
				current, err := r.GetApplication(ctx, before.Name)
				require.NoError(t, err)
				require.Equal(t, before.LastEpochCheckBlock, current.LastEpochCheckBlock)
				require.Equal(t, before.LastInputCheckBlock, current.LastInputCheckBlock)
				stored, err := r.GetEpoch(ctx, before.Name, 1)
				require.NoError(t, err)
				require.Nil(t, stored)
				storedInput, err := r.GetInput(ctx, before.Name, 0)
				require.NoError(t, err)
				require.Nil(t, storedInput)
				initial, err := r.GetEpoch(ctx, before.Name, 0)
				require.NoError(t, err)
				require.NotNil(t, initial)
				require.Nil(t, initial.AcceptedAtBlock)
			}
		})
	}

	require.NoError(t, r.CreateDaveOpenEpochInputs(ctx, source, epochs, sealForeclosureBlock))
	require.Equal(t, model.EpochStatus_Open, requireProgressEpoch(t, r, 1).Status)
	require.NoError(t, r.StoreDaveSealedEpochs(ctx, source, priorSeal, sealForeclosureBlock, []repository.SealedEpoch{closed}))
	require.Equal(t, model.EpochStatus_Closed, requireProgressEpoch(t, r, 1).Status)
	require.Equal(t, &closed.Acceptance.TransactionHash, requireProgressEpoch(t, r, 0).AcceptedTransactionHash)
	storedInput, err := r.GetInput(ctx, app.Name, 0)
	require.NoError(t, err)
	require.NotNil(t, storedInput)
	require.Equal(t, input.RawData, storedInput.RawData)
	require.Equal(t, input.TransactionHash, storedInput.TransactionHash)
	current, err := r.GetApplication(ctx, app.Name)
	require.NoError(t, err)
	require.EqualValues(t, sealForeclosureBlock, current.LastEpochCheckBlock)
	require.EqualValues(t, sealForeclosureBlock, current.LastInputCheckBlock)
}

func TestDaveInputStoresRejectOtherConsensusTypes(t *testing.T) {
	r := openEpochProgressRepository(t)
	ctx := t.Context()
	const block = 10
	initial := &model.Epoch{
		Index: 0, FirstBlock: 1, LastBlock: block, Status: model.EpochStatus_Closed,
		TournamentAddress: new(repotest.UniqueAddress()),
	}
	open := &model.Epoch{Index: 0, FirstBlock: 1, LastBlock: block, Status: model.EpochStatus_Open}
	for _, consensus := range []model.Consensus{model.Consensus_Authority, model.Consensus_Quorum} {
		t.Run(consensus.String(), func(t *testing.T) {
			app := repotest.NewApplicationBuilder().WithConsensus(consensus).Create(ctx, t, r)
			source := repository.NewDaveInputSource(app)
			err := r.StoreDaveSealedEpochs(ctx, source, 0, block, []repository.SealedEpoch{{Epoch: initial}})
			require.ErrorIs(t, err, repository.ErrNoUpdate)
			err = r.CreateDaveOpenEpochInputs(ctx, source, map[*model.Epoch][]*model.Input{open: nil}, block)
			require.ErrorIs(t, err, repository.ErrDaveInputSourceChanged)
			current, err := r.GetApplication(ctx, app.Name)
			require.NoError(t, err)
			require.Equal(t, app.LastEpochCheckBlock, current.LastEpochCheckBlock)
			require.Equal(t, app.LastInputCheckBlock, current.LastInputCheckBlock)
			stored, err := r.GetEpoch(ctx, app.Name, 0)
			require.NoError(t, err)
			require.Nil(t, stored)
		})
	}
}
