// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func (r *deliveryRepoFake) GetSentryCompletionState(
	ctx context.Context, identity repository.DeploymentIdentity, epoch uint64,
) (*repository.DeploymentCompletionState, error) {
	return r.GetDeploymentCompletionState(ctx, identity, epoch)
}

func (r *prtRepositoryMock) GetSentryCompletionState(
	ctx context.Context, identity repository.DeploymentIdentity, epoch uint64,
) (*repository.DeploymentCompletionState, error) {
	return r.GetDeploymentCompletionState(ctx, identity, epoch)
}

type sentryTestDave struct {
	DaveConsensusAdapter
	view        daveConsensusSnapshot
	role        *big.Int
	bitmap      bool
	bitmapSlot  *big.Int
	bitmapEpoch uint64
	bitmapErr   error
	roleErr     error
	sealErr     error
	roleHeads   []txsender.BlockRef
	period      *big.Int
}

func (d *sentryTestDave) GetCurrentSealedEpoch(*bind.CallOpts) (CurrentSealedEpoch, error) {
	return d.view.sealed, d.sealErr
}

func (d *sentryTestDave) CanStageTournamentResult(*bind.CallOpts) (CanStageTournamentResult, error) {
	return d.view.stage, nil
}

func (d *sentryTestDave) CanAcceptStagedTournamentResult(*bind.CallOpts) (CanAcceptStagedTournamentResult, error) {
	return d.view.accept, nil
}

func (d *sentryTestDave) SentryID(_ context.Context, _ common.Address, head txsender.BlockRef) (*big.Int, error) {
	d.roleHeads = append(d.roleHeads, head)
	return d.role, d.roleErr
}

func (d *sentryTestDave) SentryClaimed(_ context.Context, epoch uint64, slot *big.Int, _ txsender.BlockRef) (bool, error) {
	d.bitmapEpoch, d.bitmapSlot = epoch, new(big.Int).Set(slot)
	return d.bitmap, d.bitmapErr
}

func (d *sentryTestDave) SentryRoster(context.Context, txsender.BlockRef) (*big.Int, common.Address, error) {
	return big.NewInt(2), common.HexToAddress("0x42"), nil
}

func (d *sentryTestDave) ClaimStagingPeriod(context.Context, txsender.BlockRef) (*big.Int, error) {
	return d.period, nil
}

type sentryFixtureFactory struct {
	AdapterFactory
	dave map[common.Address]*sentryTestDave
}

func (f sentryFixtureFactory) CreateDaveConsensusAdapter(addr common.Address) (DaveConsensusAdapter, error) {
	if adapter := f.dave[addr]; adapter != nil {
		return adapter, nil
	}
	return f.AdapterFactory.CreateDaveConsensusAdapter(addr)
}

func publishSentryRoot(repo *deliveryRepoFake, app *model.Application, epoch *model.Epoch, block uint64) {
	repo.publishRoot(app, epoch, block)
	root := repo.publishedRoots[app.IApplicationAddress.Hex()+epoch.TournamentAddress.Hex()]
	root.MaxLevel, root.Kind, root.Height, root.Log2Step = 2, model.TournamentKindNonLeaf, canonicalRootHeight, childDisputeHeight
}

func sentryRootDescriptor(start common.Hash) TournamentDescriptor {
	return TournamentDescriptor{InitialHash: start, Kind: model.TournamentKindNonLeaf,
		Height: canonicalRootHeight, Log2Stride: childDisputeHeight, BaseCycle: new(big.Int)}
}

func newSentryFixture(t *testing.T) (*deliveryFixture, *sentryTestDave) {
	t.Helper()
	f := newDeliveryFixture(t)
	f.epoch.LastBlock = 90
	publishSentryRoot(f.repo, f.app, f.epoch, 100)
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	key := deploymentIdentity(f.app)
	snapshot := f.d.deployments.capture(key).snapshot
	snapshot.Evidence.Head = f.chainRef(100)
	f.d.deployments.publish(key, snapshot)
	f.d.observedFacts = f.chainRef(100)
	f.d.sentry = newSentryDiagnostics()

	dave := &sentryTestDave{DaveConsensusAdapter: f.consensus, view: resultTestSnapshot(f.epoch, true),
		role: new(big.Int).Lsh(big.NewInt(1), 130), period: big.NewInt(150)}
	f.d.adapterFactory = sentryFixtureFactory{AdapterFactory: f.factory,
		dave: map[common.Address]*sentryTestDave{f.app.IConsensusAddress: dave}}
	root := &tournamentAdapterMock{}
	root.On("Descriptor", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.chainRef(100).Hash
	})).Return(sentryRootDescriptor(f.app.TemplateHash), nil).Maybe()
	f.factory.On("CreateTournamentAdapter", *f.epoch.TournamentAddress).Return(root, nil).Maybe()
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return((*uint64)(nil), nil).Maybe()
	return f, dave
}

func TestSentryPlansComputedHashBeforeDurableLossAndAfterRestart(t *testing.T) {
	f, dave := newSentryFixture(t)
	f.epoch.Status = model.EpochStatus_ClaimSubmitted
	dave.view.sealed.IsTournamentResultStaged = false
	dave.view.stage.IsTournamentResultStaged = false
	dave.view.accept.IsTournamentResultStaged = false
	dave.view.stage.WinnerPostEpochMachineStateHash = common.HexToHash("0x4200")
	plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	want, err := packSentryClaim(f.epoch.Index, *f.epoch.MachineHash)
	require.NoError(t, err)
	require.Equal(t, want, plan.call.Data)
	require.Equal(t, f.app.IConsensusAddress, plan.call.To)
	require.Zero(t, plan.call.Value.Sign())
	require.True(t, plan.call.ReserveFeeIncrease)
	require.Equal(t, dave.role, dave.bitmapSlot)
	require.Equal(t, []txsender.BlockRef{f.block}, dave.roleHeads)

	f.app.Status, f.epoch.Status = model.ApplicationStatus_Diverged, model.EpochStatus_ClaimLost
	restarted, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, restarted.call, restarted.reason)
	require.Equal(t, plan.call.Key, restarted.call.Key)
	require.Equal(t, want, restarted.call.Data)
	// Health alone withholds a useful pending declaration.
	f.app.Status = model.ApplicationStatus_Failed
	wait, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), &plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, wait.eligibility())
	require.Equal(t, "application_failed", string(wait.reason))
	// Independent closure still permits a neutral.
	dave.view.stage.IsTournamentFailed = true
	closed, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), &plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, closed.eligibility())
	require.Equal(t, "root_failed", string(closed.reason))
}

func TestSentryChecksDeploymentEvidenceAgainstLatest(t *testing.T) {
	for _, tt := range []struct {
		name          string
		height        uint64
		differentHash bool
	}{
		{name: "before policy", height: 95},
		{name: "after policy", height: 105},
		{name: "same as latest", height: 110},
		{name: "after latest", height: 115},
		{name: "wrong hash at latest", height: 110, differentHash: true},
		{name: "wrong hash above latest", height: 115, differentHash: true},
	} {
		for _, mode := range []string{"fresh", "retained"} {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				f, _ := newSentryFixture(t)
				var expected *actionID
				if mode == "retained" {
					admitted, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
					require.NoError(t, err)
					require.NotNil(t, admitted.call, admitted.reason)
					expected = &admitted.call.Key
				}
				if tt.height > f.block.Number {
					f.backend.advance(tt.height)
				}
				key := deploymentIdentity(f.app)
				snapshot := f.d.deployments.capture(key).snapshot
				snapshot.Evidence.Head = f.chainRef(tt.height)
				if tt.differentHash {
					snapshot.Evidence.Head.Hash = common.HexToHash("0xbeef")
				}
				f.d.deployments.publish(key, snapshot)
				f.repo.publishedRoots = nil
				plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), expected)
				if tt.differentHash {
					require.ErrorIs(t, err, txsender.ErrInconclusive)
					require.Equal(t, sentryUnverifiedOrigin, plan.reason)
					require.Nil(t, plan.call)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, plan.call, plan.reason)
				if expected != nil {
					require.Equal(t, *expected, plan.call.Key)
				}
			})
		}
	}
}

// A plan uses one deployment assessment from its start to its result. When the
// assessment is published again during the plan, the plan waits for the next pass:
// it plans no vote and releases no held vote. One check follows the completion read
// and one follows the root read. A new assessment during the link check, before the
// completion read, must not let a closure release a held vote: the links were
// checked with the old assessment. A new assessment during the root read must not
// let a vote go out.
func TestSentryPlanUsesOneDeploymentAssessment(t *testing.T) {
	republishOnce := func(f *deliveryFixture) func() {
		key, done := deploymentIdentity(f.app), false
		return func() {
			if !done {
				done = true
				f.d.deployments.publish(key, f.d.deployments.capture(key).snapshot)
			}
		}
	}
	t.Run("during the link check of a held vote", func(t *testing.T) {
		f, _ := newSentryFixture(t)
		ready, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
		require.NoError(t, err)
		require.NotNil(t, ready.call, ready.reason)
		held := ready.call.Key
		setSentryRootStart(t, f, common.HexToHash("0xbad"))
		// The first chain call of the plan is the link check, after the plan took its assessment.
		republish := republishOnce(f)
		f.backend.onCall = func(context.Context, ethereum.CallMsg, txsender.BlockRef) error {
			republish()
			return nil
		}
		plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), &held)
		require.ErrorIs(t, err, txsender.ErrInconclusive)
		require.Equal(t, sentryDeploymentUnverified, plan.reason)
		require.False(t, plan.closed, "a changed assessment releases no held vote")

		plan, err = f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), &held)
		require.NoError(t, err)
		require.True(t, plan.closed, "the next pass checks the start with one assessment")
		require.Equal(t, sentryWrongStart, plan.reason)
	})
	t.Run("during the root read", func(t *testing.T) {
		f, _ := newSentryFixture(t)
		adapter, err := f.factory.CreateTournamentAdapter(*f.epoch.TournamentAddress)
		require.NoError(t, err)
		root := adapter.(*tournamentAdapterMock)
		root.ExpectedCalls = nil
		republish := republishOnce(f)
		root.On("Descriptor", mock.Anything).Run(func(mock.Arguments) { republish() }).
			Return(sentryRootDescriptor(f.app.TemplateHash), nil)
		plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
		require.ErrorIs(t, err, txsender.ErrInconclusive)
		require.Equal(t, sentryDeploymentUnverified, plan.reason)
		require.Nil(t, plan.call, "no vote with a changed assessment")

		plan, err = f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
		require.NoError(t, err)
		require.NotNil(t, plan.call, plan.reason)
	})
}

func TestSentryResultRefusal(t *testing.T) {
	tests := []struct {
		name, want string
		update     func(*repository.EpochCompletionState) bool
		closed     bool
	}{
		{"certificate", "", func(*repository.EpochCompletionState) bool { return false }, false},
		{"corrupted", "application_corrupted", func(s *repository.EpochCompletionState) bool {
			s.Application.Status = model.ApplicationStatus_Corrupted
			return false
		}, true},
		{"length IOR", "invalid_outputs_root", func(s *repository.EpochCompletionState) bool {
			bad := *s.Epoch.HtifTohostDataBlock
			bad[16] = 31
			s.Epoch.HtifTohostDataBlock = &bad
			return false
		}, true},
		{"value IOR", "invalid_outputs_root", func(s *repository.EpochCompletionState) bool {
			s.Epoch.CalculatedOutputsRoot = new(common.HexToHash("0x6"))
			return false
		}, true},
		{"verdict unknown", "certificate_unavailable", func(s *repository.EpochCompletionState) bool {
			s.Epoch.HtifTohostDataBlock = nil
			return false
		}, false},
		{"healthy prefix", "", func(s *repository.EpochCompletionState) bool {
			setSentryStop(s, s.Epoch.Index+1)
			return false
		}, false},
		{"exact ET", "", func(s *repository.EpochCompletionState) bool {
			setSentryStop(s, s.Epoch.Index)
			s.Epoch.MachineStopped = true
			s.Epoch.HtifTohostDataBlock = nil
			return true
		}, false},
		{"ET proof missing", "unverified_stop_proof", func(s *repository.EpochCompletionState) bool {
			setSentryStop(s, s.Epoch.Index)
			s.Epoch.MachineStopped = true
			return false
		}, false},
		{"computed suffix", "stopped_suffix", func(s *repository.EpochCompletionState) bool {
			setSentryStop(s, s.Epoch.Index-1)
			s.Epoch.MachineStopped = true
			return true
		}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := &repository.EpochCompletionState{Application: prtRevertTestApp(), Epoch: resultTestEpoch(model.EpochStatus_ClaimComputed)}
			stopProof := test.update(f)
			reason, closed := sentryResultRefusal(f, stopProof)
			require.Equal(t, test.want, string(reason))
			require.Equal(t, test.closed, closed)
		})
	}
}

func setSentryStop(s *repository.EpochCompletionState, index uint64) {
	s.Application.Status = model.ApplicationStatus_MachineHalted
	s.Problem = &model.ApplicationProblem{Kind: s.Application.Status, EpochIndex: index, InputIndex: new(uint64(4))}
}

func TestSentryPlannerScopesDeploymentAndWinnerEvidence(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx := t.Context()
	unreadable := *f.app
	unreadable.ID++
	unreadable.IApplicationAddress = common.HexToAddress("0xf100")
	unreadable.IConsensusAddress = common.HexToAddress("0xf200")
	sealErr := errors.New("contract has no deployed code")
	adapters := f.d.adapterFactory.(sentryFixtureFactory)
	adapters.dave[unreadable.IConsensusAddress] = &sentryTestDave{sealErr: sealErr}
	i := newSentryInventory(f.block, f.chainRef(100), false)
	for _, k := range ordinaryEpochActions {
		i.page(k, 0, unreadable.ID, []*model.Application{f.app, &unreadable})
	}
	i.start(f.d, f.app)
	i.start(f.d, &unreadable)
	calls, ordinary := f.d.disputeCalls(ctx, &unreadable, f.block, f.chainRef(100), nil)
	require.Empty(t, calls)
	require.ErrorIs(t, ordinary, sealErr)
	i.result(&unreadable, defendDispute, nil, ordinary)

	winner := resultTestSnapshot(f.epoch, false)
	winner.stage.WinnerPostEpochMachineStateHash = common.HexToHash("0xabc")
	winnerErr := matchConsensusSnapshotToEpoch(f.epoch, winner)
	require.Error(t, winnerErr)
	i.result(f.app, stageTournament, nil, winnerErr)
	require.Nil(t, i.signerIdleAt(f.d, f.block))
	positive, err := (&deliveryPass{delivery: f.d}).visitSentryApplications(ctx, f.block, i)
	require.NoError(t, err)
	require.NotNil(t, positive)
	require.Equal(t, f.app.ID, positive.Key.ApplicationID)
	require.NotEmpty(t, dave.roleHeads)

	// The old inventory cannot assert idleness once the gate opens at the same head.
	f.d.deployments.publish(deploymentIdentity(&unreadable), deploymentSnapshot{State: deploymentCompatible})
	stale := i.signerIdleAt(f.d, f.block)
	require.NotNil(t, stale)
	require.Equal(t, "deployment_gate_changed", stale.reason)
	require.Equal(t, unreadable.ID, stale.action.ApplicationID)

	unrelated := errors.New("independent repository failure")
	i.result(f.app, recoverBond, nil, errors.Join(winnerErr, unrelated))
	require.ErrorIs(t, i.signerIdleAt(f.d, f.block).err, unrelated)
	require.False(t, sentryPlanConclusive(recoverBond, winnerErr))

	fresh := newSentryInventory(f.block, f.chainRef(100), false)
	for _, k := range ordinaryEpochActions {
		fresh.page(k, 0, unreadable.ID, []*model.Application{f.app, &unreadable})
	}
	fresh.start(f.d, f.app)
	fresh.start(f.d, &unreadable)
	fresh.result(&unreadable, defendDispute, nil, sealErr)
	require.ErrorIs(t, fresh.signerIdleAt(f.d, f.block).err, sealErr)
}

func TestSentryRoleAndFixedActionUseFreshEvidence(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx := t.Context()
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	want := plan.call.Key
	dave.role = new(big.Int)
	closed, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &want)
	require.NoError(t, err)
	require.Equal(t, txsender.Obsolete, closed.eligibility())
	require.Equal(t, "not_registered", string(closed.reason))

	dave.roleErr = errors.New("role read interrupted")
	wait, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &want)
	require.ErrorIs(t, err, dave.roleErr)
	require.Equal(t, txsender.ProtocolWait, wait.eligibility())

	dave.role, dave.roleErr = big.NewInt(2), nil
	dave.bitmap = true
	closed, err = f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &want)
	require.NoError(t, err)
	require.Equal(t, "slot_used", string(closed.reason))
	require.Equal(t, dave.role, dave.bitmapSlot)
	dave.role, dave.bitmap = big.NewInt(3), false
	rotated, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), &want)
	require.NoError(t, err)
	require.NotNil(t, rotated.call, rotated.reason)
	require.Equal(t, want, rotated.call.Key)
	require.Equal(t, dave.role, dave.bitmapSlot)
}

func TestSentryPageRequiresFullCoverageFromStart(t *testing.T) {
	head := observerFacts(110)
	var apps []*model.Application
	for id := int64(1); id <= 8; id++ {
		apps = append(apps, &model.Application{ID: id, Name: fmt.Sprint(id)})
	}
	i := newSentryInventory(head, head, false)
	i.page(joinTournament, 0, 8, apps)
	require.True(t, i.pages[joinTournament])
	require.False(t, i.pageLimit)
	i.page(stageTournament, 0, 9, apps)
	require.False(t, i.pages[stageTournament])
	require.True(t, i.pageLimit)
	require.Equal(t, int64(9), i.boundary)

	i = newSentryInventory(head, head, false)
	i.page(joinTournament, 1, 8, apps[1:])
	require.False(t, i.pages[joinTournament])
	require.False(t, i.pageLimit)
	require.NotNil(t, i.global)
}

func TestSentryPostSignUsesLocalAdmissionAtSameHash(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx := t.Context()
	f.app.Status = model.ApplicationStatus_Diverged
	dave.view = resultTestSnapshot(f.epoch, false)
	plan, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, plan.call, plan.reason)
	sweep := &applicationSweep{after: f.app.ID, through: f.app.ID + 1, unresolvedJoin: true}
	recovery := &rootBondRecoveryScan{ThroughEpoch: 2, AfterEpoch: new(uint64(1))}
	f.d.deliverySweeps[joinTournament], f.d.rootBondRecoveryScans[f.app.ID] = sweep, recovery

	pass := &deliveryPass{delivery: f.d}
	result, err := pass.recheckSentryForTest(ctx, f.block, plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.Useful, result)

	// The chain view did not change while signing. Local admission now allows stage.
	f.app.Status = model.ApplicationStatus_OK
	result, err = pass.recheckSentryForTest(ctx, f.block, plan.call.Key)
	require.NoError(t, err)
	require.Equal(t, txsender.ProtocolWait, result)
	require.Equal(t, &applicationSweep{after: f.app.ID, through: f.app.ID + 1, unresolvedJoin: true}, sweep)
	require.Same(t, sweep, f.d.deliverySweeps[joinTournament])
	require.Same(t, recovery, f.d.rootBondRecoveryScans[f.app.ID])
	require.EqualValues(t, 1, *recovery.AfterEpoch)
	require.Empty(t, f.d.previousRefusals)
	require.Empty(t, f.d.diagnostics.planningWarnings)
}

func TestSentryHeldVoteYieldsToOrdinaryBeforeRoleRead(t *testing.T) {
	f, dave := newSentryFixture(t)
	ctx := t.Context()
	f.app.Status = model.ApplicationStatus_Diverged
	dave.view = resultTestSnapshot(f.epoch, false)

	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 1)
	vote := f.backend.published[0]
	expectVote, err := packSentryClaim(f.epoch.Index, *f.epoch.MachineHash)
	require.NoError(t, err)
	require.Equal(t, expectVote, vote.Data())
	roleReads := len(dave.roleHeads)

	f.app.Status = model.ApplicationStatus_OK
	dave.roleErr = errors.New("sentry role call would fail")
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 2)
	stage := f.backend.published[1]
	expectStage, err := consensusActionData(f.epoch, stageTournament)
	require.NoError(t, err)
	require.Equal(t, expectStage, stage.Data())
	require.Equal(t, vote.Nonce(), stage.Nonce())
	require.Len(t, dave.roleHeads, roleReads)
}

func TestSentryIdleRejectsUntimedOrdinaryPreparation(t *testing.T) {
	f, _ := newSentryFixture(t)
	i := newSentryInventory(f.block, f.chainRef(100), false)
	for _, k := range ordinaryEpochActions {
		i.page(k, 0, f.app.ID, []*model.Application{f.app})
	}
	i.page(defendDispute, 0, f.app.ID, []*model.Application{f.app})
	i.start(f.d, f.app)
	require.Nil(t, i.signerIdleAt(f.d, f.block))

	f.d.disputeWorker = &disputeWorker{best: &disputeWorkRequest{key: disputeWorkKey{
		application: f.app.ID, address: f.app.IApplicationAddress,
	}}}
	blocked := i.signerIdleAt(f.d, f.block)
	require.NotNil(t, blocked)
	require.Equal(t, "dispute_preparation", string(blocked.reason))
	require.Equal(t, f.app.ID, blocked.action.ApplicationID)
}

func TestSentryClosureReadsThePriorSlot(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		used       bool
		err        error
	}{
		{"unused", "prt_sentry_missed", false, nil},
		{"used", "prt_sentry_slot_used", true, nil},
		{"inconclusive bitmap", "vote status unknown", false, errors.New("bitmap unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			require.NotNil(t, plan.call, plan.reason)
			f.d.reportSentryPlan(t.Context(), f.app, f.block, plan, nil, false)

			oldSlot, oldEpoch := dave.role, f.epoch.Index
			dave.role = big.NewInt(2)
			dave.view.sealed.EpochNumber++
			dave.view.stage.EpochNumber++
			dave.view.accept.EpochNumber++
			dave.bitmap, dave.bitmapErr = tc.used, tc.err
			closed, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), &plan.call.Key)
			require.NoError(t, err)
			require.Equal(t, txsender.Obsolete, closed.eligibility())
			require.Equal(t, "epoch_changed", string(closed.reason))
			f.d.reportSentryPlan(t.Context(), f.app, f.block, closed, nil, false)

			require.Equal(t, oldEpoch, dave.bitmapEpoch)
			require.Equal(t, oldSlot, dave.bitmapSlot)
			require.Contains(t, logs.String(), tc.want)
			if tc.used || tc.err != nil {
				require.NotContains(t, logs.String(), "prt_sentry_missed")
			}
		})
	}
}

func TestSentryOffAddsNoRoleReadToOrdinaryPublication(t *testing.T) {
	f, dave := newSentryFixture(t)
	f.d.sentry = nil
	dave.view = resultTestSnapshot(f.epoch, false)
	dave.roleErr = errors.New("optional role read unavailable")

	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	stage, err := consensusActionData(f.epoch, stageTournament)
	require.NoError(t, err)
	require.Equal(t, stage, f.backend.published[0].Data())
	require.Empty(t, dave.roleHeads)
}

// sentryClaimCalldata encodes submitSentryClaim(uint256,bytes32) from the
// signature string, independently of the generated binding.
func sentryClaimCalldata(epoch uint64, machineHash common.Hash) []byte {
	data := crypto.Keccak256([]byte("submitSentryClaim(uint256,bytes32)"))[:4]
	data = append(data, common.BigToHash(new(big.Int).SetUint64(epoch)).Bytes()...)
	return append(data, machineHash.Bytes()...)
}

// sentrySealsByBlock answers the current Dave seal by block hash. The other
// reads use the single view of the fixture.
type sentrySealsByBlock struct {
	*sentryTestDave
	at map[common.Hash]CurrentSealedEpoch
}

func (d *sentrySealsByBlock) GetCurrentSealedEpoch(opts *bind.CallOpts) (CurrentSealedEpoch, error) {
	if seal, found := d.at[opts.BlockHash]; found {
		return seal, nil
	}
	return d.sentryTestDave.GetCurrentSealedEpoch(opts)
}

type sentrySealsFactory struct {
	sentryFixtureFactory
	byBlock map[common.Address]*sentrySealsByBlock
}

func (f sentrySealsFactory) CreateDaveConsensusAdapter(addr common.Address) (DaveConsensusAdapter, error) {
	if adapter := f.byBlock[addr]; adapter != nil {
		return adapter, nil
	}
	return f.sentryFixtureFactory.CreateDaveConsensusAdapter(addr)
}

// The declared hash must belong to the exact epoch
// that Dave sealed. The action block H and the policy block must show the same
// seal: index, both input bounds and root. The policy block must observe the
// seal. The root must start from the verified epoch start. A rival seal or root
// exists only in the fixture state.
func TestSentryRefusesUnverifiedSealsAndWrongStart(t *testing.T) {
	rivalRoot := common.HexToAddress("0xb0b")
	// An epoch after the first starts from the machine state
	// of its preceding input, which is not the template here.
	start := common.HexToHash("0x5a")
	tests := []struct {
		name   string
		update func(t *testing.T, f *deliveryFixture, seals *sentrySealsByBlock)
		reason string // empty when the vote is planned
		cause  error  // nil for a wait without an error
		closed bool
	}{
		{name: "same seal at both blocks"},
		{
			name: "first epoch starts from the template",
			update: func(t *testing.T, f *deliveryFixture, seals *sentrySealsByBlock) {
				f.epoch.InputIndexLowerBound, seals.view.sealed.InputIndexLowerBound = 0, 0
				setSentryRootStart(t, f, f.app.TemplateHash)
			},
		},
		{
			name: "action seal has other input bounds",
			update: func(_ *testing.T, f *deliveryFixture, seals *sentrySealsByBlock) {
				seal := seals.view.sealed
				seal.InputIndexUpperBound++
				seals.at[f.block.Hash] = seal
			},
			reason: "current_seal_conflict", cause: txsender.ErrInconclusive,
		},
		{
			name: "action seal names a rival root",
			update: func(_ *testing.T, f *deliveryFixture, seals *sentrySealsByBlock) {
				seal := seals.view.sealed
				seal.Tournament = rivalRoot
				seals.at[f.block.Hash] = seal
			},
			reason: "current_seal_conflict", cause: txsender.ErrInconclusive,
		},
		{
			name: "policy seal names a rival root",
			update: func(_ *testing.T, f *deliveryFixture, seals *sentrySealsByBlock) {
				seal := seals.view.sealed
				seal.Tournament = rivalRoot
				seals.at[f.chainRef(100).Hash] = seal
			},
			reason: "policy_seal_conflict", cause: txsender.ErrInconclusive,
		},
		{
			// The reader stored the seal from block 105. The publisher's policy
			// block 100 is older. This is a wait, not an integrity conflict. The
			// planner must stop before it reads the previous seal at block 100.
			name: "seal after the policy block",
			update: func(_ *testing.T, f *deliveryFixture, seals *sentrySealsByBlock) {
				f.epoch.LastBlock = 105
				seals.at[f.chainRef(100).Hash] = CurrentSealedEpoch{
					EpochNumber: f.epoch.Index - 1, InputIndexUpperBound: f.epoch.InputIndexLowerBound,
					Tournament: common.HexToAddress("0x1ff"),
				}
			},
			reason: "seal_unobserved",
		},
		{
			name: "policy root starts from another state",
			update: func(t *testing.T, f *deliveryFixture, _ *sentrySealsByBlock) {
				setSentryRootStart(t, f, common.HexToHash("0xbad"))
			},
			reason: "wrong_epoch_start", closed: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			seals := &sentrySealsByBlock{sentryTestDave: dave, at: make(map[common.Hash]CurrentSealedEpoch)}
			f.d.adapterFactory = sentrySealsFactory{sentryFixtureFactory: f.d.adapterFactory.(sentryFixtureFactory),
				byBlock: map[common.Address]*sentrySealsByBlock{f.app.IConsensusAddress: seals}}
			setSentryPrecedingInput(f, start)
			setSentryRootStart(t, f, start)
			// The rival root starts from the same state, so only a seal check can refuse it.
			rival := &tournamentAdapterMock{}
			rival.On("Descriptor", mock.Anything).Return(sentryRootDescriptor(start), nil).Maybe()
			f.factory.On("CreateTournamentAdapter", rivalRoot).Return(rival, nil).Maybe()
			if tc.update != nil {
				tc.update(t, f, seals)
			}

			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			if tc.reason == "" {
				require.NoError(t, err)
				require.NotNil(t, plan.call, plan.reason)
				require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), plan.call.Data)
				return
			}
			require.Nil(t, plan.call, "no vote for an unverified seal or start")
			require.Equal(t, tc.reason, string(plan.reason))
			if tc.cause == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.cause)
			}
			want := txsender.ProtocolWait
			if tc.closed {
				// A conclusive wrong start closes the attempt. A missing start waits.
				want = txsender.Obsolete
			}
			require.Equal(t, want, plan.eligibility())
		})
	}
}

// setSentryPrecedingInput stores the input before the epoch with its own final
// machine state. The base fixture gives that input the template hash.
func setSentryPrecedingInput(f *deliveryFixture, machineHash common.Hash) {
	position := f.epoch.InputIndexLowerBound - 1
	f.repo.ExpectedCalls = slices.DeleteFunc(f.repo.ExpectedCalls, func(call *mock.Call) bool { return call.Method == "GetInput" })
	f.repo.On("GetInput", mock.Anything, f.app.IApplicationAddress.Hex(), position).Return(&model.Input{
		EpochApplicationID: f.app.ID, EpochIndex: f.epoch.Index - 1, Index: position,
		MachineHash: &machineHash, Status: model.InputCompletionStatus_Accepted,
	}, nil)
}

// setSentryRootStart makes the epoch's root, read at the policy block, start from start.
func setSentryRootStart(t *testing.T, f *deliveryFixture, start common.Hash) {
	t.Helper()
	adapter, err := f.factory.CreateTournamentAdapter(*f.epoch.TournamentAddress)
	require.NoError(t, err)
	root := adapter.(*tournamentAdapterMock)
	root.ExpectedCalls = nil
	root.On("Descriptor", mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockHash == f.chainRef(100).Hash
	})).Return(sentryRootDescriptor(start), nil)
}

// A running root has no winner, so the node waits. After a root winner the node declares its own computed hash. This
// includes a winner with another commitment for the same final state and a
// winner with a different final state.
func TestSentryRequiresRootWinner(t *testing.T) {
	for _, tc := range []struct {
		name     string
		finished bool
		// A zero value keeps the local commitment or final state as the winner's.
		winnerCommitment, winnerHash common.Hash
	}{
		{name: "root running"},
		{name: "equal winner", finished: true},
		{name: "other commitment with the same final state", finished: true, winnerCommitment: common.HexToHash("0x4300")},
		{name: "different final state", finished: true, winnerHash: common.HexToHash("0x4200")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, dave := newSentryFixture(t)
			f.epoch.Status = model.EpochStatus_ClaimSubmitted
			dave.view = resultTestSnapshot(f.epoch, false)
			dave.view.stage.IsFinished = tc.finished
			if !tc.finished {
				dave.view.stage.WinnerCommitment = common.Hash{}
				dave.view.stage.WinnerPostEpochMachineStateHash = common.Hash{}
			}
			if tc.winnerCommitment != (common.Hash{}) {
				dave.view.stage.WinnerCommitment = tc.winnerCommitment
			}
			if tc.winnerHash != (common.Hash{}) {
				dave.view.stage.WinnerPostEpochMachineStateHash = tc.winnerHash
			}

			plan, err := f.d.planSentryDeclaration(t.Context(), f.app, f.block, f.chainRef(100), nil)
			require.NoError(t, err)
			if !tc.finished {
				require.Nil(t, plan.call, "no vote before a root winner")
				require.Equal(t, txsender.ProtocolWait, plan.eligibility())
				require.Equal(t, "root_running", string(plan.reason))
				return
			}
			require.NotNil(t, plan.call, plan.reason)
			require.Equal(t, f.app.IConsensusAddress, plan.call.To)
			require.Zero(t, plan.call.Value.Sign())
			require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), plan.call.Data)
		})
	}
}
