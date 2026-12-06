// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/prtprotection"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPRTFailedApplicationDefendsOnlyVerifiedDeployment(t *testing.T) {
	for _, state := range []deploymentState{deploymentCompatible, deploymentMismatch} {
		t.Run(string(state), func(t *testing.T) {
			t.Run("advance", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newRootMoveDeliveryHarness(t, 111, 150)
					f := h.f
					f.app.Status = model.ApplicationStatus_Failed
					h.commitments[0].SubmitterAddress = common.Address{0x99}
					require.NotEqual(t, f.repo.signer, h.commitments[0].SubmitterAddress)
					setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
					if state == deploymentMismatch {
						h.seedRootAtCurrentHead()
						calls, err := f.d.disputeCalls(t.Context(), f.app, f.block, f.chainRef(100), nil)
						assertIncompatibleAction(t, err)
						require.Empty(t, calls)
						require.Empty(t, f.backend.published)
						assertIncompatibleStopWithJoinedRoot(t, f, h.root.Address)
						return
					}
					require.Equal(t, advanceDisputeMatch, h.publishFirstMove(t).Move)
				})
			})
			for _, move := range []struct {
				name string
				move disputeMove
			}{
				{"bonded child join", joinDisputeChild},
				{"cleanup without computed commitment", eliminateDisputeChild},
			} {
				t.Run(move.name, func(t *testing.T) {
					assertExistingChildAction(t, move.move, false, nil, &state, descriptorAgrees)
				})
			}
			t.Run("root bond recovery", func(t *testing.T) {
				f := newRecoveryPortFixture(t)
				f.app.Status = model.ApplicationStatus_Failed
				setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
				call, err := f.plan(t.Context())
				if state == deploymentMismatch {
					assertIncompatibleAction(t, err)
					require.Nil(t, call)
					require.Empty(t, f.backend.published)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, call)
				require.Equal(t, recoverBond, call.Key.Kind)
				require.Equal(t, f.target, call.To)
				submitPRTAction(t, f.deliveryFixture, *call)
				require.Len(t, f.backend.published, 1)
			})
			t.Run("child bond recovery", func(t *testing.T) {
				assertFailedChildBondRecovery(t, state)
			})
			for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
				t.Run(actionName(kind), func(t *testing.T) {
					f, ready, _ := preparePRTAction(t, kind)
					f.app.Status = model.ApplicationStatus_Failed
					setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
					eligibility, err := f.d.Recheck(t.Context(), f.block, ready.Key)
					require.NoError(t, err)
					require.NotEqual(t, txsender.Useful, eligibility)
					require.Empty(t, f.backend.published)
				})
			}
		})
	}
}

// A joined application whose deployment verdict still waits for evidence
// sends no dispute move. The compatible arm is the control.
func TestPRTDefenseWaitsForPendingVerification(t *testing.T) {
	for _, state := range []deploymentState{deploymentNone, deploymentCompatible} {
		t.Run(string(state), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newRootMoveDeliveryHarness(t, 111, 150)
				f := h.f
				setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
				if state == deploymentCompatible {
					require.Equal(t, advanceDisputeMatch, h.publishFirstMove(t).Move)
					return
				}
				h.seedRootAtCurrentHead()
				calls, err := f.d.disputeCalls(t.Context(), f.app, f.block, f.chainRef(100), nil)
				var refusal *model.DeploymentRefusal
				require.ErrorAs(t, err, &refusal)
				require.False(t, refusal.Conclusive)
				require.Empty(t, calls)
				require.NoError(t, f.d.tick(t.Context()))
				synctest.Wait()
				require.NoError(t, f.d.tick(t.Context()))
				require.Empty(t, f.backend.published)
			})
		})
	}
}

func assertIncompatibleAction(t *testing.T, err error) {
	t.Helper()
	var refusal *model.DeploymentRefusal
	require.ErrorAs(t, err, &refusal)
	require.True(t, refusal.Conclusive)
}

func assertIncompatibleStopWithJoinedRoot(t *testing.T, f *deliveryFixture, root common.Address) {
	t.Helper()
	var log bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&log, nil))
	f.d.reportProtectionStops(t.Context(), f.app, []prtprotection.Clock{{
		EpochIndex: f.epoch.Index, Root: root, ClosingBlock: new(uint64(150)), Commitment: f.epoch.Commitment,
	}}, f.chainRef(100), deploymentMismatch, nil)
	require.Contains(t, log.String(), "level=ERROR")
	require.Contains(t, log.String(), "PRT protection stopped")
	require.Contains(t, log.String(), "commitment_close_block=150")
}

func readyRootMove(t *testing.T, end uint64) (*deliveryFixture, *repository.TournamentEventBatch, []byte) {
	t.Helper()
	f := newDeliveryFixture(t)
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)
	f.d.defensesScannedAt, f.d.observedFacts = f.block, f.chainRef(100)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		Level: 0, MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: canonicalRootHeight,
		Log2Step: childDisputeHeight, StartInstant: f.epoch.LastBlock,
	}
	local, peer := *f.epoch.Commitment, common.Hash{0x42}
	match := &model.Match{
		IDHash: crypto.Keccak256Hash(local[:], peer[:]), TournamentAddress: root.Address,
		CommitmentOne: local, CommitmentTwo: peer,
		Snapshot: model.MatchSnapshot{AsOfBlock: f.block.Number, Phase: model.MatchPhaseBisecting, TimeoutOutcome: model.MatchTimeoutNone,
			Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne, CurrentHeight: new(canonicalRootHeight)}},
	}
	copied := common.Address{0x99}
	batch := &repository.TournamentEventBatch{
		Tournament: root, Matches: []*model.Match{match},
		Commitments: []*model.Commitment{
			{Commitment: local, FinalStateHash: *f.epoch.MachineHash, SubmitterAddress: copied,
				Snapshot: model.CommitmentSnapshot{AsOfBlock: f.block.Number, Claimer: copied,
					ClockRunning: true, ClockDeadline: end, ClockAllowance: 40}},
			{Commitment: peer, Snapshot: model.CommitmentSnapshot{ClockAllowance: 40}},
		},
	}
	path := disputePath{app: f.app, epoch: f.epoch, head: f.block, generation: common.Hash{0x71}}
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {generation: path.generation, batch: batch},
	}
	key, err := disputeMoveKey(path, root, match, local, advanceDisputeMatch)
	require.NoError(t, err)
	data, err := packDisputeMove("advanceMatch", itournament.MatchId{CommitmentOne: local, CommitmentTwo: peer},
		common.Hash{1}, common.Hash{2}, common.Hash{3}, common.Hash{4})
	require.NoError(t, err)
	f.d.disputePass = &deliveryPass{delivery: f.d, disputeDeliveries: map[disputeWorkKey]disputePreparation{
		key: {data: data},
	}}
	return f, batch, data
}

func assertFailedChildBondRecovery(t *testing.T, state deploymentState) {
	t.Helper()
	f := newDeliveryFixture(t)
	f.app.Status = model.ApplicationStatus_Failed
	setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app, state)
	root := &model.Tournament{Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Height: canonicalRootHeight, Kind: model.TournamentKindNonLeaf, Log2Step: childDisputeHeight, StartInstant: 100}
	parent := siblingEvidenceParent(root.Address, f.block.Number, *f.epoch.Commitment, common.Hash{0x42})
	origin := f.chainRef(105)
	f.d.observedFacts = origin
	event := siblingEvidenceCreation(root.Address, parent, common.Address{0x27}, origin, 0)
	creation, err := childTournamentCreation(root, parent, event)
	require.NoError(t, err)
	desc := creation.Descriptor
	base, err := model.Uint256FromBig(desc.BaseCycle)
	require.NoError(t, err)
	child := &model.Tournament{Address: creation.Address, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		ParentTournamentAddress: &root.Address, ParentMatchIDHash: &parent.IDHash, MaxLevel: 2,
		InitialHash: desc.InitialHash, BaseCycle: base, Level: desc.Level, Log2Step: desc.Log2Stride, Height: desc.Height,
		Kind: desc.Kind, StartInstant: desc.StartInstant, Allowance: desc.Allowance, BondValue: creation.BondValue}
	require.NoError(t, applyTournamentCreationEvent(child, creation))
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), child.Address.Hex()).Return(child, nil).Maybe()
	f.repo.On("GetTournament", mock.Anything, f.app.IApplicationAddress.Hex(), root.Address.Hex()).Return(root, nil).Maybe()
	f.repo.On("GetMatch", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index, root.Address.Hex(), parent.IDHash.Hex()).
		Return(parent, nil).Maybe()
	rootAdapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil).Maybe()
	rootAdapter.On("ChildCreatedAt", mock.Anything, origin, parent.IDHash).
		Return([]*itournament.ITournamentNewInnerTournament{event}, nil).Maybe()
	recovery := &recoveryPortAdapter{recovery: canonicalBondRecovery(model.BondDispositionRecoverable, f.repo.signer, 1)}
	f.factory.On("CreateTournamentAdapter", child.Address).Return(recovery, nil).Maybe()
	call, err := f.d.childRecoveryCall(t.Context(), f.app, f.epoch.Index, child.Address, f.block, origin, false)
	if state == deploymentMismatch {
		assertIncompatibleAction(t, err)
		require.Nil(t, call)
		require.Empty(t, f.backend.published)
		return
	}
	require.NoError(t, err)
	require.NotNil(t, call)
	require.Equal(t, recoverBond, call.Key.Kind)
	require.Equal(t, child.Address, call.To)
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	data, err := abi.Pack("tryRecoveringBond")
	require.NoError(t, err)
	require.Equal(t, data, call.Data)
	require.Zero(t, call.Value.Cmp(big.NewInt(0)))
	submitPRTAction(t, f, *call)
	require.Len(t, f.backend.published, 1)
}
