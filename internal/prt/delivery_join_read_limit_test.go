// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSlowJoinReadDoesNotDelaySiblingDefense(t *testing.T) {
	f, child, want := newJoinSiblingDefenseFixture(t)
	f.d.disputeReadTimeout = 100 * time.Millisecond
	slowApp := *f.app
	slowApp.ID, slowApp.Name = f.app.ID-1, "slow join read"
	slowApp.Status = model.ApplicationStatus_OK
	slowApp.IApplicationAddress, slowApp.IConsensusAddress = common.HexToAddress("0x901"), common.HexToAddress("0x902")
	f.repo.apps = append(f.repo.apps, &slowApp)
	f.repo.On("GetEpoch", mock.Anything, slowApp.IApplicationAddress.Hex(), mock.Anything).Return((*model.Epoch)(nil), nil)
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, &slowApp)

	slow := newCompatibleDaveConsensusAdapterMock(slowApp.IConsensusAddress)
	f.factory.On("CreateDaveConsensusAdapter", slowApp.IConsensusAddress).Return(slow, nil)
	// Defense inventory checks this application before the fresh root-join scan.
	slow.On("GetCurrentSealedEpoch", mock.Anything).Return(resultTestSnapshot(f.epoch, false).sealed, nil).Once()
	var cutoff error
	slow.On("GetCurrentSealedEpoch", mock.Anything).Run(func(args mock.Arguments) {
		ctx := args.Get(0).(*bind.CallOpts).Context
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			cutoff = context.Cause(ctx)
		case <-timer.C:
			// Bound the test if a regression does not cancel the read.
		}
	}).Return(CurrentSealedEpoch{}, context.Canceled).Once()
	require.NoError(t, f.d.tick(t.Context()))
	slow.AssertExpectations(t)
	require.ErrorIs(t, cutoff, errDisputeReadLimit, "the OK application's join read must reach its local cutoff")
	assertSiblingDefensePublished(t, f, child, want)
}

func newJoinSiblingDefenseFixture(t *testing.T) (*deliveryFixture, common.Address, []byte) {
	t.Helper()
	f := newDeliveryFixture(t)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	f.d.disputeBudget.timeoutPublication = 2
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	snapshot := resultTestSnapshot(f.epoch, false)
	snapshot.stage.IsFinished = false
	f.snapshot(snapshot)

	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: model.Log2EpochComputationHashLeafCount,
		Log2Step: model.Log2RootTournamentStride, StartInstant: f.epoch.LastBlock,
	}
	local, peer := *f.epoch.Commitment, common.HexToHash("0x42")
	rootAdapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
	rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil)
	parent := siblingEvidenceParent(root.Address, f.block.Number, local, peer)
	child := siblingEvidenceCreation(root.Address, parent, common.HexToAddress("0x1234"), f.chainRef(105), 0)
	rootGeneration := common.HexToHash("0x51")
	f.backend.onHeader = func(context.Context) error {
		if f.d.recentDisputeRoots != nil {
			key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
			f.d.recentDisputeRoots[key] = recentTournament{generation: rootGeneration,
				children: []*itournament.ITournamentNewInnerTournament{child},
				batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
					Commitments: []*model.Commitment{
						{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: peer},
					}}}
		}
		return nil
	}
	match, opening := f.expectHealthyChildTimeout(t, root, parent, child, rootGeneration, true)
	want, err := packDisputeMove("winMatchByTimeout", itournament.MatchId{
		CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo,
	}, opening.Left, opening.Right)
	require.NoError(t, err)
	return f, child.ChildTournament, want
}

func assertSiblingDefensePublished(t *testing.T, f *deliveryFixture, child common.Address, want []byte) {
	t.Helper()
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, &child, tx.To())
	require.Equal(t, uint64(7), tx.Nonce())
	require.Equal(t, want, tx.Data())
}

func TestJoinReadCutoffPreservesInvalidPassEvidence(t *testing.T) {
	f, _, _ := preparePRTAction(t, joinTournament)
	f.d.disputeReadTimeout = 100 * time.Millisecond
	f.consensus.ExpectedCalls = nil
	f.consensus.On("GetCurrentSealedEpoch", mock.Anything).Run(func(args mock.Arguments) {
		ctx := args.Get(0).(*bind.CallOpts).Context
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			require.ErrorIs(t, context.Cause(ctx), errDisputeReadLimit)
		case <-timer.C:
			t.Fatal("root join read did not get a planning cutoff")
		}
	}).Return(CurrentSealedEpoch{}, errors.Join(context.Canceled, txsender.ErrFinality)).Once()

	candidates, _, err := f.d.candidates(t.Context(), f.block, f.chainRef(100))
	require.ErrorIs(t, err, txsender.ErrFinality)
	require.Empty(t, candidates)
}
