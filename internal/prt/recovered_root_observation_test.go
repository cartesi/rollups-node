// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"errors"
	"math/big"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/pkg/contracts/idaveconsensus"
	"github.com/cartesi/rollups-node/pkg/ethutil"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRecoveredRootBeforeStopEpochSettlement(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe, model.DefaultBlock_Finalized} {
		t.Run(policy.String(), func(t *testing.T) {
			verifyRetiredRootBeforeStopEpochSettlement(t, policy, false)
		})
	}
}

func TestForeignBeneficiaryRootBeforeStopEpochSettlement(t *testing.T) {
	for _, policy := range []model.DefaultBlock{model.DefaultBlock_Latest, model.DefaultBlock_Safe, model.DefaultBlock_Finalized} {
		t.Run(policy.String(), func(t *testing.T) {
			verifyRetiredRootBeforeStopEpochSettlement(t, policy, true)
		})
	}
}

// The epoch stays sealed after a terminal root has no further local bond work.
func verifyRetiredRootBeforeStopEpochSettlement(t *testing.T, blockPolicy model.DefaultBlock, foreign bool) {
	t.Helper()
	f := newDeliveryFixture(t)
	f.d.defaultBlock, f.d.submissionEnabled = blockPolicy, true
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	const seal, joined, allowance, recovered = 89, 90, 10, 100
	const finish = seal + allowance
	f.app.Status = model.ApplicationStatus_GuestException
	f.app.MachineStop = prtTestProblem(f.app.Status, f.epoch.Index)
	f.repo.problems = map[int64]*model.ApplicationProblem{f.app.ID: f.app.MachineStop}
	f.app.LastTournamentCheckBlock = recovered
	f.epoch.Status, f.epoch.LastBlock, f.epoch.MachineStopped = model.EpochStatus_ClaimWon, seal, true
	f.epoch.ChainMachineHash = f.epoch.MachineHash
	f.epoch.IflagsYDataBlock = new(common.Hash{})
	f.epoch.SubmittedAtBlock = new(uint64(joined))
	f.epoch.SubmittedTransactionHash = new(common.HexToHash("0xab"))
	layout, err := f.app.PRTLayout()
	require.NoError(t, err)
	root := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: *f.epoch.TournamentAddress,
		Kind: model.TournamentKindNonLeaf, MaxLevel: model.TournamentLevelCount,
		StartInstant: seal, Allowance: allowance, Height: layout.RootHeight(),
		Log2Step: layout.RootLog2Step(), InitialHash: f.app.TemplateHash,
		Snapshot: model.TournamentSnapshot{
			AsOfBlock: recovered, FinishedAtBlock: finish, Standing: model.TournamentStandingRootWinner,
			WinnerCommitment: f.epoch.Commitment, FinalStateHash: f.epoch.MachineHash,
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered},
		},
	}
	f.repo.publishedRoots[f.app.IApplicationAddress.Hex()+root.Address.Hex()] = root
	f.repo.storedTournaments = []*model.Tournament{root}
	if foreign {
		// The other signer joined the same commitment first and remains its beneficiary.
		beneficiary := common.HexToAddress("0xcafe")
		require.NotEqual(t, f.repo.signer, beneficiary)
		root.Snapshot.BondRecovery = pendingRootBond(beneficiary)
	}
	sealHash := f.chainRef(seal).Hash
	event := &idaveconsensus.IDaveConsensusEpochSealed{
		EpochNumber:             new(big.Int).SetUint64(f.epoch.Index),
		InputIndexLowerBound:    new(big.Int).SetUint64(f.epoch.InputIndexLowerBound),
		InputIndexUpperBound:    new(big.Int).SetUint64(f.epoch.InputIndexUpperBound),
		InitialMachineStateHash: root.InitialHash, Tournament: root.Address,
		Raw: types.Log{
			BlockHash: sealHash, BlockNumber: seal, Address: f.app.IConsensusAddress, TxHash: common.HexToHash("0xac"),
		},
	}
	f.consensus.On("EpochSealedAt", mock.Anything, sealHash, f.epoch.Index).
		Return([]*idaveconsensus.IDaveConsensusEpochSealed{event}, nil).Twice()
	f.consensus.On("TournamentLevelCount", mock.Anything).Return(uint64(model.TournamentLevelCount), nil).Maybe()
	f.factory.On("CreateTournamentAdapter", root.Address).
		Return(nil, errors.New("the publisher reconstructed an observation-retired root")).Maybe()

	for _, height := range []uint64{103, 104} {
		policy, latest := f.chainRef(height-2), f.chainRef(height)
		if blockPolicy == model.DefaultBlock_Latest {
			policy = latest
		}
		require.NoError(t, f.d.observeStoredTournaments(
			t.Context(), f.app, []*model.Epoch{f.epoch}, f.consensus, policy, f.repo.storedTournaments, nil,
		))
		require.Equal(t, uint64(recovered), f.app.LastTournamentCheckBlock)
		require.Equal(t, uint64(recovered), root.Snapshot.AsOfBlock)
		require.Empty(t, f.repo.windows, "no durable interval written")
		f.block = latest
		f.snapshot(resultTestSnapshot(f.epoch, false))
		f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
		calls, err := f.d.disputeCalls(t.Context(), f.app, latest, policy, nil)
		require.NoError(t, err)
		require.Empty(t, calls)
		t.Logf("policy=%d latest=%d saved=%d, no planned action", policy.Number, latest.Number, f.app.LastTournamentCheckBlock)
	}
	f.factory.AssertNotCalled(t, "CreateTournamentAdapter", root.Address)
	f.consensus.AssertNumberOfCalls(t, "EpochSealedAt", 2)
}

func TestRootDefenseCompleteRequiresMatchingPolicyEvidence(t *testing.T) {
	const start, allowance, finished, covered = 80, 10, 90, 92
	address := common.HexToAddress("0x100")
	signer := common.HexToAddress("0x200")
	service := &Service{submissionEnabled: true, txOptsFactory: ethutil.NewStaticTransactOptsFactory(&bind.TransactOpts{From: signer})}

	app := &model.Application{ID: 1, ConsensusType: model.Consensus_PRT, PRTRootLog2Step: new(uint64(29))}
	layout, err := app.PRTLayout()
	require.NoError(t, err)
	epoch := &model.Epoch{Index: 2, ApplicationID: app.ID, LastBlock: start, TournamentAddress: &address}
	root := model.Tournament{
		ApplicationID: app.ID, EpochIndex: epoch.Index, Address: address,
		StartInstant: start, Allowance: allowance, MaxLevel: model.TournamentLevelCount,
		Kind: model.TournamentKindNonLeaf, Log2Step: layout.RootLog2Step(), Height: layout.RootHeight(),
		Snapshot: model.TournamentSnapshot{
			AsOfBlock: covered, FinishedAtBlock: finished, Standing: model.TournamentStandingRootWinner,
			WinnerCommitment: new(common.HexToHash("0x1234")), FinalStateHash: new(common.HexToHash("0x5678")),
			BondRecovery: model.TournamentBondRecovery{Disposition: model.BondDispositionRecovered},
		},
	}

	require.True(t, service.rootDefenseComplete(&root, app, epoch, covered))
	require.False(t, service.rootDefenseComplete(&root, app, epoch, covered-1), "later observation cannot retire this pass's root")
	for _, scenario := range []struct {
		name   string
		change func(*model.Tournament)
	}{
		{"another app", func(r *model.Tournament) { r.ApplicationID++ }},
		{"different epoch index", func(r *model.Tournament) { r.EpochIndex++ }},
		{"another root", func(r *model.Tournament) { r.Address = common.HexToAddress("0x200") }},
		{"wrong kind for the root", func(r *model.Tournament) { r.Kind = model.TournamentKindLeaf }},
		{"wrong sampling step", func(r *model.Tournament) { r.Log2Step++ }},
		{"wrong Merkle height", func(r *model.Tournament) { r.Height++ }},
		{"another seal block", func(r *model.Tournament) { r.StartInstant-- }},
		{"open join window", func(r *model.Tournament) { r.Snapshot.AcceptsJoins = true }},
		{"matches remain active", func(r *model.Tournament) { r.Snapshot.Standing = model.TournamentStandingMatchesActive }},
		{"missing bond beneficiary", func(r *model.Tournament) { r.Snapshot.BondRecovery.Disposition = model.BondDispositionRecoverable }},
		{"bond still owed to the signer", func(r *model.Tournament) { r.Snapshot.BondRecovery = pendingRootBond(signer) }},
		{"unreadable payout", func(r *model.Tournament) {
			r.Snapshot.BondRecovery = pendingRootBond(common.HexToAddress("0x300"))
			r.Snapshot.BondRecovery.Payment = nil
		}},
		{"unknown bond", func(r *model.Tournament) { r.Snapshot.BondRecovery.Disposition = "" }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			candidate := root
			scenario.change(&candidate)
			require.False(t, service.rootDefenseComplete(&candidate, app, epoch, covered))
		})
	}

	for _, step := range []*uint64{nil, new(model.MinPRTRootLog2Step - 1)} {
		candidate := *app
		candidate.PRTRootLog2Step = step
		require.False(t, service.rootDefenseComplete(&root, &candidate, epoch, covered), "unverified root layout")
	}

	t.Run("reader does not run the publisher omission rule", func(t *testing.T) {
		reader := &Service{}
		foreign := root
		foreign.Snapshot.BondRecovery = pendingRootBond(common.HexToAddress("0x300"))
		require.True(t, reader.tournamentObservationComplete(&foreign, covered, covered))
		require.False(t, reader.rootDefenseComplete(&foreign, app, epoch, covered))
	})

	root.Snapshot.Standing = model.TournamentStandingRootFailed
	root.Snapshot.BondRecovery.Disposition = model.BondDispositionNoWinner
	root.Snapshot.WinnerCommitment, root.Snapshot.FinalStateHash = nil, nil
	require.True(t, service.rootDefenseComplete(&root, app, epoch, covered))
}
