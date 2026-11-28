// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestExistingChildActionsPublishTheirExactCall(t *testing.T) {
	for _, test := range []struct {
		name string
		move disputeMove
	}{
		{"child join", joinDisputeChild},
		{"return to parent", returnDisputeChild},
		{"expired child cleanup", eliminateDisputeChild},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertExistingChildAction(t, test.move, false)
		})
	}
}

func TestChildJoinRecheckRefusesPriorSignerCommitment(t *testing.T) {
	assertExistingChildAction(t, joinDisputeChild, true)
}

func assertExistingChildAction(t *testing.T, move disputeMove, recheckPriorJoin bool) {
	t.Helper()
	f := newDeliveryFixture(t)
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	f.d.pollInterval = time.Second
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger, ready: make(map[disputeWorkKey]preparedDisputeWork)}
	f.d.defensesScannedAt, f.d.observedFacts = f.block, f.block
	ctx := t.Context()

	rootTree := merkle.TreeLeaf(*f.epoch.MachineHash).Iterated(model.Log2EpochComputationHashLeafCount)
	proof, err := rootTree.ProveLast()
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &rootTree.RootHash, proof.Siblings
	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: model.Log2EpochComputationHashLeafCount,
		Log2Step: model.Log2RootTournamentStride, StartInstant: f.epoch.LastBlock,
	}
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	local, rival := rootTree.RootHash, common.HexToHash("0x42")
	agreed, end, otherEnd := common.HexToHash("0x61"), common.HexToHash("0x62"), common.HexToHash("0x63")
	parent := &model.Match{IDHash: crypto.Keccak256Hash(local[:], rival[:]), TournamentAddress: root.Address,
		CommitmentOne: local, CommitmentTwo: rival,
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
			Sealed: &model.MatchSealedSnapshot{AgreeState: agreed, FinalStateOne: end, FinalStateTwo: otherEnd}}}
	origin := f.chainRef(105)
	event := &itournament.ITournamentNewInnerTournament{
		ChildTournament: common.HexToAddress("0x1234"), MatchIdHash: parent.IDHash, One: local, Two: rival,
		ContestedFinalStateOne: end, ContestedFinalStateTwo: otherEnd, BondValue: big.NewInt(23),
		Descriptor: itournament.ITournamentTournamentDescriptor{
			InitialHash: agreed, BaseCycle: new(big.Int), Height: childDisputeHeight, Level: 1,
			StartInstant: origin.Number, Allowance: 10,
		},
		Raw: types.Log{Address: root.Address, BlockNumber: origin.Number, BlockHash: origin.Hash, TxHash: common.HexToHash("0x99")},
	}
	if move != joinDisputeChild {
		event.Descriptor.Allowance = 4
	}
	rootGeneration := common.HexToHash("0x51")
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {
			generation: rootGeneration, children: []*itournament.ITournamentNewInnerTournament{event},
			batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
				Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: rival}}},
		},
	}
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", event.ChildTournament).Return(adapter, nil)
	bond := event.BondValue
	creation, err := childTournamentCreation(root, parent, event)
	require.NoError(t, err)
	desc := creation.Descriptor
	child := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: creation.Address,
		ParentTournamentAddress: &root.Address, ParentMatchIDHash: &parent.IDHash, MaxLevel: root.MaxLevel,
		Level: desc.Level, Height: desc.Height, Kind: desc.Kind, InitialHash: desc.InitialHash, StartInstant: desc.StartInstant,
		Allowance: desc.Allowance, BondValue: creation.BondValue, CreationEvent: &creation.Event,
		ContestedFinalStateOne: creation.ContestedFinalStateOne, ContestedFinalStateTwo: creation.ContestedFinalStateTwo,
		Snapshot: model.TournamentSnapshot{AsOfBlock: f.block.Number,
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionTournamentRunning}},
	}
	f.repo.On("ListTournaments", mock.Anything, f.app.IApplicationAddress.Hex(),
		repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &root.Address},
		repository.Pagination{}, false).Return([]*model.Tournament{child}, uint64(1), nil)
	address := child.Address.Hex()
	f.repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
		repository.Pagination{}, false).Return([]*model.Match(nil), uint64(0), nil)
	opts := mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber == nil && opts.BlockHash == f.block.Hash && !opts.Pending
	})
	adapter.On("Descriptor", opts).Return(desc, nil).Twice()

	childTree := merkle.TreeLeaf(end).Iterated(childDisputeHeight)
	childProof, err := childTree.ProveLast()
	require.NoError(t, err)
	childLeft, childRight, err := childTree.Subtrees.Children()
	require.NoError(t, err)
	rootLeft, rootRight, err := rootTree.Subtrees.Children()
	require.NoError(t, err)
	target, value := root.Address, new(big.Int)
	var deadline uint64
	var calldata []byte
	var commitments []*model.Commitment
	var counts repository.TournamentEventCounts
	finished := desc.StartInstant + desc.Allowance
	switch move { //nolint:exhaustive // These are the three child actions at this boundary.
	case joinDisputeChild:
		target, value, deadline = child.Address, bond, finished
		base, cycleErr := model.Uint256FromBig(desc.BaseCycle)
		require.NoError(t, cycleErr)
		key := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, BaseCycle: base}
		f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{key: {
			tree: &childDisputeTree{}, proof: childProof,
			opening: &repository.ChildOpening{Root: childTree.RootHash, Left: childLeft.RootHash, Right: childRight.RootHash,
				InitialHash: desc.InitialHash, FinalStateHash: end},
		}}
		adapter.On("Standing", opts).Return(TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true}, nil)
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentUnsettled}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionTournamentRunning, common.Address{}, 0), nil)
		calldata, err = packDisputeMove("joinTournament", end, hashSliceToByteSlice(childProof.Siblings),
			childLeft.RootHash, childRight.RootHash)
	case returnDisputeChild:
		deadline = f.block.Number + 15
		stand := TournamentStanding{State: model.TournamentStandingInnerWinner, HasCandidate: true, Candidate: childTree.RootHash,
			FinishedAt: finished, FinalState: end, ParentCommitment: local, WinnerExpiresAt: deadline}
		adapter.On("Standing", opts).Return(stand, nil)
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentWinner, ParentCommitment: local,
			PausedAllowance: deadline - finished}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionRecoverable, f.repo.signer, bond.Int64()), nil)
		commitments = []*model.Commitment{{Commitment: childTree.RootHash, FinalStateHash: end, BlockNumber: origin.Number + 1}}
		counts = repository.TournamentEventCounts{CommitmentJoined: 1, StandingChanged: 1}
		adapter.On("CommitmentStanding", opts, [32]byte(childTree.RootHash)).
			Return(CommitmentStanding{Joined: true, FinalState: end, Claimer: f.repo.signer}, nil)
		calldata, err = packDisputeMove("winInnerTournament", child.Address, rootLeft.RootHash, rootRight.RootHash)
	case eliminateDisputeChild:
		stand := TournamentStanding{State: model.TournamentStandingInnerEliminableNoWinner, FinishedAt: finished}
		adapter.On("Standing", opts).Return(stand, nil)
		adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentEliminable}, nil)
		adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionNoWinner, common.Address{}, 0), nil)
		calldata, err = packDisputeMove("eliminateInnerTournament", child.Address)
	}
	require.NoError(t, err)
	f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{child.Address: counts}
	countRead := adapter.On("StructuralEventCounts", opts).Return(structuralEventCounts(counts), nil)
	filter := repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address}
	commitmentRead := f.repo.On("ListCommitments", mock.Anything, f.app.Name,
		filter, repository.Pagination{}, false).Return(commitments, uint64(len(commitments)), nil)

	backend := &childActionBackend{deliveryBackendFake: f.backend, target: target, calldata: calldata}
	f.d.deliveryBackend = backend
	f.d.sender, err = txsender.New[actionID](backend, f.d.txOptsFactory, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)

	actions, err := f.d.disputeCalls(ctx, f.app, f.block, f.block, nil)
	require.NoError(t, err)
	require.Len(t, actions, 1)
	require.Equal(t, defendDispute, actions[0].Key.Kind)
	require.Equal(t, move, actions[0].Key.Move)
	require.Equal(t, parent.IDHash, actions[0].Key.Match)
	require.Equal(t, deadline, actions[0].Deadline)
	require.Equal(t, target, actions[0].To)
	require.Equal(t, calldata, actions[0].Data)
	if recheckPriorJoin {
		rootKey := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
		rootView := f.d.recentDisputeRoots[rootKey]
		f.backend.advance(f.block.Number + 1)
		f.block = f.chainRef(f.block.Number + 1)
		parent.Snapshot.AsOfBlock, child.Snapshot.AsOfBlock = f.block.Number, f.block.Number
		rootKey.head = f.block
		f.d.recentDisputeRoots[rootKey] = rootView

		prior := &model.Commitment{Commitment: common.HexToHash("0x44aa"), FinalStateHash: end,
			BlockNumber: f.block.Number, SubmitterAddress: f.repo.signer}
		counts = repository.TournamentEventCounts{CommitmentJoined: 1, StandingChanged: 1}
		f.repo.eventCounts[child.Address] = counts
		countRead.Return(structuralEventCounts(counts), nil)
		adapter.On("CommitmentStanding", opts, [32]byte(prior.Commitment)).
			Return(CommitmentStanding{Joined: true, FinalState: end, Claimer: f.repo.signer}, nil)
		commitmentRead.Return([]*model.Commitment{prior}, uint64(1), nil)
		eligibility, err := f.d.Recheck(ctx, f.block, actions[0].Key)
		require.NoError(t, err)
		require.Equal(t, txsender.ProtocolWait, eligibility)
		require.Empty(t, f.backend.published)
		adapter.AssertExpectations(t)
		return
	}
	submitPRTAction(t, f, actions[0])
	require.GreaterOrEqual(t, backend.actionChecks, 2)
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, &target, tx.To())
	require.Equal(t, calldata, tx.Data())
	require.Equal(t, value, tx.Value())
	adapter.AssertExpectations(t)
}

type childActionBackend struct {
	*deliveryBackendFake
	target       common.Address
	calldata     []byte
	actionChecks int
}

func (b *childActionBackend) Call(ctx context.Context, msg ethereum.CallMsg, block txsender.BlockRef) ([]byte, error) {
	if msg.To != nil && *msg.To == b.target && bytes.Equal(msg.Data, b.calldata) {
		b.actionChecks++
		return nil, nil
	}
	return b.deliveryBackendFake.Call(ctx, msg, block)
}
