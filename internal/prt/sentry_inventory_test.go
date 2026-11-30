// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// refuseSimulation makes the sender refuse each simulation that matches and
// returns the cause of the refusal.
func refuseSimulation(f *deliveryFixture, refused func(ethereum.CallMsg) bool) error {
	cause := errors.New("simulation refused by the test")
	f.backend.onPreflight = func(_ context.Context, msg ethereum.CallMsg, _ txsender.BlockRef) error {
		if refused(msg) {
			return cause
		}
		return nil
	}
	return cause
}

func TestSentryTickKeepsRefusedOrdinaryStageAheadOfVote(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	dave.view = resultTestSnapshot(f.epoch, false)
	ctx := t.Context()

	vote, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, vote.call, "there is a vote to withhold")
	dave.roleHeads = nil

	stage, err := f.d.planAction(ctx, f.app, stageTournament, f.block, f.chainRef(100))
	require.NoError(t, err)
	require.NotNil(t, stage, "there is an ordinary stage to refuse")
	refusal := refuseSimulation(f, func(msg ethereum.CallMsg) bool { return bytes.Equal(msg.Data, stage.Data) })

	require.ErrorIs(t, f.d.tick(ctx), refusal)
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads, "a refused ordinary action still owns the optional turn")

	f.backend.onPreflight = nil
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 1)
	require.Equal(t, stage.Data, f.backend.published[0].Data())
	require.Empty(t, dave.roleHeads)
}

// A refused ordinary candidate still owns the signer. The live defense
// scan counts a refused defense in the ordinary inventory and withholds the
// vote before any optional read. The opponent's expired clock
// exists only in the fixture state.
func TestSentryTickKeepsRefusedDefenseAheadOfVote(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	// The voting application lost its root to a foreign final state.
	f.app.Status, f.epoch.Status = model.ApplicationStatus_Diverged, model.EpochStatus_ClaimLost
	dave.view = resultTestSnapshot(f.epoch, false)
	dave.view.stage.WinnerPostEpochMachineStateHash = common.HexToHash("0x4200")
	ctx := t.Context()

	vote, err := f.d.planSentryDeclaration(ctx, f.app, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.NotNil(t, vote.call, "there is a vote to withhold")
	dave.roleHeads = nil

	sibling, epoch := addSentryInventorySibling(t, f)
	f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress].view = daveConsensusSnapshotForJoin(epoch)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	// The timeout needs more publication blocks than its window has left. The
	// defense then keeps no signer reservation, so only the refused candidate
	// can withhold the vote.
	f.d.disputeBudget.timeoutPublication = 5
	child := addSentryChildTimeout(t, f, sibling, epoch)
	moves, err := f.d.disputeCalls(ctx, sibling, f.block, f.chainRef(100), nil)
	require.NoError(t, err)
	require.Len(t, moves, 1)
	defense := moves[0]
	require.Equal(t, child, defense.To)
	require.Equal(t, winDisputeByTimeout, defense.Key.Move)

	// One planning pass after an earlier refusal names the fact that closes the optional turn.
	f.d.previousRefusals = map[actionID]struct{}{defense.Key: {}}
	pass := &deliveryPass{delivery: f.d, refused: map[actionID]struct{}{defense.Key: {}}}
	_, err = pass.nextForTest(ctx, f.block, nil)
	require.NoError(t, err)
	blocker, err := pass.sentryBlocker(ctx, f.block, pass.sentryInventory)
	require.NoError(t, err)
	require.NotNil(t, blocker)
	require.Equal(t, defense.Key, blocker.action, "the refused defense holds the signer")
	require.Equal(t, "ordinary_candidate", blocker.reason)
	require.Empty(t, dave.roleHeads)

	refusal := refuseSimulation(f, func(msg ethereum.CallMsg) bool { return msg.To != nil && *msg.To == child })
	require.ErrorIs(t, f.d.tick(ctx), refusal, "the live scan found the defense at this head, and the tick tried it")
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads, "a refused defense still owns the optional turn")
	require.Empty(t, f.d.disputeReservations)

	f.backend.onPreflight = nil
	require.NoError(t, f.d.tick(ctx))
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, &child, tx.To())
	contract, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	method, err := contract.MethodById(tx.Data()[:4])
	require.NoError(t, err)
	require.Equal(t, "winMatchByTimeout", method.Name)
	require.Empty(t, dave.roleHeads)
}

// Before the durable loss, the ordinary planner still reports the different
// root winner. For the exact current seal this leaves no join, stage or accept
// for this node, so the optional turn declares
// the local hash. The foreign winner exists only in the fixture state.
func TestSentryTickAcceptsScopedDifferentWinner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		staged bool
	}{{"winner before stage", false}, {"staged winner", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			f.epoch.Status = model.EpochStatus_ClaimSubmitted
			foreign := common.HexToHash("0x4200")
			dave.view = resultTestSnapshot(f.epoch, tc.staged)
			dave.view.stage.WinnerPostEpochMachineStateHash = foreign
			if tc.staged {
				dave.view.sealed.StagedPostEpochMachineStateHash = foreign
				dave.view.accept.StagedPostEpochMachineStateHash = foreign
			}

			err := f.d.tick(t.Context())
			require.ErrorContains(t, err, "inconsistent machine hash", "the ordinary planner keeps its error")
			require.Len(t, f.backend.published, 1)
			tx := f.backend.published[0]
			require.Equal(t, &f.app.IConsensusAddress, tx.To())
			require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), tx.Data())
		})
	}
}

// A different root winner on the exact seal is conclusive for join, stage
// and accept. Another failure of the same application can still block. A joined error is conclusive only when
// every part of it is conclusive. The current planners return the winner fact
// alone, so this pins the rule for a planner that joins it with other errors.
func TestSentryJoinedWinnerErrorsStillBlockIdle(t *testing.T) {
	unresolved := errors.New("independent epoch read failed")
	for _, kind := range []actionKind{joinTournament, stageTournament, acceptTournament} {
		t.Run(actionName(kind), func(t *testing.T) {
			f, _ := newSentryFixture(t)
			view := resultTestSnapshot(f.epoch, false)
			view.stage.WinnerPostEpochMachineStateHash = common.HexToHash("0x4200")
			winnerErr := matchConsensusSnapshotToEpoch(f.epoch, view)
			require.Error(t, winnerErr)
			for _, tc := range []struct {
				name    string
				err     error
				blocked bool
			}{
				{"winner alone", winnerErr, false},
				{"winner and ineligible", errors.Join(winnerErr, txsender.ErrIneligible), false},
				{"winner and unresolved", errors.Join(winnerErr, unresolved), true},
				{"wrapped unresolved and winner", fmt.Errorf("plan epoch: %w", errors.Join(unresolved, winnerErr)), true},
			} {
				i := newSentryInventory(f.block, f.chainRef(100), false)
				for _, k := range ordinaryEpochActions {
					i.page(k, 0, f.app.ID, []*model.Application{f.app})
				}
				i.start(f.d, f.app)
				i.result(f.app, kind, nil, tc.err)
				blocker, err := (&deliveryPass{delivery: f.d}).sentryBlocker(t.Context(), f.block, i)
				require.NoError(t, err, tc.name)
				if !tc.blocked {
					require.Nil(t, blocker, tc.name)
					continue
				}
				require.NotNil(t, blocker, tc.name)
				require.ErrorIs(t, blocker.err, unresolved, tc.name)
				require.Equal(t, kind, blocker.action.Kind, tc.name)
				require.Equal(t, f.app.ID, blocker.action.ApplicationID, tc.name)
			}
		})
	}
}

func TestSentryTickKeepsUnresolvedSiblingInLiveInventory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		gate   deploymentState
		posted bool
	}{
		{"open gate", deploymentCompatible, false},
		{"gate allows recovery", deploymentTable, false},
		{"gate withholds every kind", deploymentGeneration, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			sibling, _ := addSentryInventorySibling(t, f)
			setTestDeployment(f.d.Service, f.repo.prtRepositoryMock, sibling, tc.gate)
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}

			readErr := errors.New("sibling completion snapshot unavailable")
			f.repo.deploymentCompletion = func(ctx context.Context, key repository.DeploymentIdentity, epoch uint64) (
				*repository.DeploymentCompletionState, error,
			) {
				if key.ApplicationID == sibling.ID {
					return nil, readErr
				}
				completion, err := f.repo.GetEpochCompletionState(ctx, key.ApplicationAddress.Hex(), epoch)
				return f.repo.deploymentView(completion), err
			}

			// The ordinary epoch planner has no pending action. Only the live
			// dispute scan asks for this sibling's deployment completion view.
			require.ErrorIs(t, f.d.tick(t.Context()), readErr)
			if tc.posted {
				requireSentryInventoryVote(t, f)
			} else {
				require.Empty(t, f.backend.published)
				require.Empty(t, dave.roleHeads)
			}
		})
	}
}

func TestSentryTickWaitsForInconclusiveSiblingDeployment(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	sibling, epoch := addSentryInventorySibling(t, f)
	siblingDave := f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress]
	siblingDave.view = resultTestSnapshot(epoch, false)

	linkErr := errors.New("application link read failed")
	linkSelector := crypto.Keccak256([]byte("getApplicationContract()"))[:4]
	f.backend.onCall = func(_ context.Context, msg ethereum.CallMsg, _ txsender.BlockRef) error {
		if msg.To != nil && *msg.To == sibling.IConsensusAddress && bytes.Equal(msg.Data, linkSelector) {
			return linkErr
		}
		return nil
	}

	ctx := t.Context()
	call, err := f.d.planAction(ctx, sibling, stageTournament, f.block, f.chainRef(100))
	require.Nil(t, call)
	var refusal *model.DeploymentRefusal
	require.ErrorAs(t, err, &refusal)
	require.False(t, refusal.Conclusive)
	require.Equal(t, linkErr.Error(), refusal.Cause)

	require.NoError(t, f.d.tick(ctx))
	require.Empty(t, f.backend.published, "the unresolved ordinary stage must withhold the vote")
	require.Empty(t, dave.roleHeads)

	// The staged result removes the ordinary candidate. The failed read itself
	// remains targeted at the sibling, which no longer needs it for this pass.
	siblingDave.view = resultTestSnapshot(epoch, true)
	require.NoError(t, f.d.tick(ctx))
	requireSentryInventoryVote(t, f)
}

func TestSentryTickWaitsForOpenJoinWithWrongStart(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{true, false} {
		name := "closed join"
		if open {
			name = "open join"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, dave := newSentryFixture(t)
			f.app.Status = model.ApplicationStatus_Diverged
			sibling, epoch := addSentryInventorySibling(t, f)
			adapter := f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress]
			adapter.view = daveConsensusSnapshotForJoin(epoch)
			tournament := &tournamentAdapterMock{}
			f.factory.On("CreateTournamentAdapter", *epoch.TournamentAddress).Return(tournament, nil)
			start := *epoch.MachineHash
			require.NotEqual(t, sibling.TemplateHash, start)
			tournament.On("Descriptor", mock.Anything).Return(TournamentDescriptor{
				InitialHash: start, Height: model.Log2EpochComputationHashLeafCount, Log2Stride: model.Log2RootTournamentStride,
				StartInstant: epoch.LastBlock, Allowance: 90,
				Kind: model.TournamentKindNonLeaf, BaseCycle: big.NewInt(0),
			}, nil)
			tournament.On("CommitmentStanding", mock.Anything, [32]byte(*epoch.Commitment)).Return(CommitmentStanding{}, nil)
			tournament.On("Standing", mock.Anything).Return(TournamentStanding{AcceptsJoins: open}, nil)

			err := f.d.tick(t.Context())
			if open {
				require.ErrorContains(t, err, "differs from verified epoch start")
				require.Empty(t, f.backend.published)
				require.Empty(t, dave.roleHeads)
				return
			}
			require.NoError(t, err)
			requireSentryInventoryVote(t, f)
		})
	}
}

func TestSentryTickWaitsForPartialRootRecoveryScan(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	const first = 20
	last := uint64(first + rootBondRecoveryPageSize)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Unset()
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return(&last, nil)
	for index := uint64(first); index <= last; index++ {
		candidate := bondCandidate(index)
		f.repo.recoveries = append(f.repo.recoveries, candidate)
		recoveryCandidatePort(t, f, candidate, model.BondDispositionRecovered, nil)
	}

	require.NoError(t, f.d.tick(t.Context()))
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads)
	require.Equal(t, last-1, *f.d.rootBondRecoveryScans[f.app.ID].AfterEpoch)
	require.NoError(t, f.d.tick(t.Context()))
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads, "a final partial page does not prove that this pass covered older entries")
	require.Empty(t, f.d.rootBondRecoveryScans)

	// The repository now has a complete page of already recovered candidates.
	f.repo.recoveries = f.repo.recoveries[:1]
	require.NoError(t, f.d.tick(t.Context()))
	requireSentryInventoryVote(t, f)
}

func TestSentryTickWaitsForPartialChildRecoveryScan(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	bonds := &sentryChildBondPage{}
	f.d.disputeBonds = bonds
	f.d.childRecoveryAfter = make(map[int64]*common.Address)
	for index := uint64(0); index <= rootBondRecoveryPageSize; index++ {
		bonds.candidates = append(bonds.candidates, addSentryRecoveredChild(t, f, index))
	}

	require.NoError(t, f.d.tick(t.Context()))
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads)
	require.Equal(t, bonds.candidates[len(bonds.candidates)-2].Tournament, *f.d.childRecoveryAfter[f.app.ID])
	require.NoError(t, f.d.tick(t.Context()))
	require.Empty(t, f.backend.published)
	require.Empty(t, dave.roleHeads, "a final partial page does not prove that this pass covered older entries")
	require.Empty(t, f.d.childRecoveryAfter)

	bonds.candidates = bonds.candidates[:1]
	require.NoError(t, f.d.tick(t.Context()))
	requireSentryInventoryVote(t, f)
}

// The enabled application list can change between the read of its last ID and
// the read of its page. If the application with the highest ID leaves in that
// gap, the page ends below that ID and does not show that the signer has no
// ordinary work. The next page of that scan starts after the last ID that the
// scan read, not at the first application, so it does not show this either.
// No sentry vote goes out for any application until a pass reads a complete
// page from the first application.
func TestSentryTickWaitsForIncompleteApplicationPage(t *testing.T) {
	t.Parallel()
	f, dave := newSentryFixture(t)
	f.app.Status = model.ApplicationStatus_Diverged
	dave.view = resultTestSnapshot(f.epoch, false)
	sibling, _ := addSentryVotingSibling(t, f)
	siblingDave := f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress]
	ctx := t.Context()
	for _, app := range []*model.Application{f.app, sibling} {
		vote, err := f.d.planSentryDeclaration(ctx, app, f.block, f.chainRef(100), nil)
		require.NoError(t, err)
		require.NotNil(t, vote.call, "%s has a vote to withhold", app.Name)
	}
	dave.roleHeads, siblingDave.roleHeads = nil, nil

	// The leaving application has the highest ID when the publisher reads the
	// last ID. It leaves the list before the publisher reads the first page.
	leaving := *f.app
	leaving.ID, leaving.Name = sibling.ID+1, "leaving application"
	leaving.IApplicationAddress, leaving.IConsensusAddress = common.HexToAddress("0xc100"), common.HexToAddress("0xc200")
	f.repo.apps = append(f.repo.apps, &leaving)
	f.repo.onPage = func() {
		f.repo.apps = slices.DeleteFunc(f.repo.apps, func(app *model.Application) bool { return app == &leaving })
	}

	// publisherPass runs the pass that tick runs when no dispute worker runs.
	// Unlike tick, it keeps the pass, so the test can read the blocker that the
	// optional turn of the pass applied.
	publisherPass := func() *sentryBlocker {
		t.Helper()
		pass := &deliveryPass{delivery: f.d, refused: make(map[actionID]struct{})}
		pass.capturePolicy(ctx)
		_, err := f.d.sender.PublishNext(ctx, pass)
		require.NoError(t, err)
		blocker, err := pass.sentryBlocker(ctx, f.block, pass.sentryInventory)
		require.NoError(t, err)
		return blocker
	}
	for _, page := range []string{"page that ends below the last ID", "page that starts after the first application"} {
		blocker := publisherPass()
		require.NotNil(t, blocker, page)
		require.Equal(t, "incomplete_application_page", blocker.reason, page)
		require.Empty(t, f.backend.published, page)
		require.Empty(t, dave.roleHeads, "%s: no vote is planned", page)
		require.Empty(t, siblingDave.roleHeads, "%s: no vote is planned", page)
	}

	// The scan starts again at the first application, and the page covers the list.
	require.Nil(t, publisherPass())
	require.Len(t, f.backend.published, 1)
	vote := f.backend.published[0]
	require.Equal(t, f.app.IConsensusAddress, *vote.To())
	require.Equal(t, sentryClaimCalldata(f.epoch.Index, *f.epoch.MachineHash), vote.Data())
}

func addSentryInventorySibling(t *testing.T, f *deliveryFixture) (*model.Application, *model.Epoch) {
	t.Helper()
	sibling := *f.app
	sibling.ID++
	sibling.Name = "ordinary sibling"
	sibling.Status = model.ApplicationStatus_OK
	sibling.IApplicationAddress = common.HexToAddress("0xb100")
	sibling.IConsensusAddress = common.HexToAddress("0xb200")
	epoch := *f.epoch
	epoch.ApplicationID = sibling.ID
	epoch.TournamentAddress = new(common.HexToAddress("0xb300"))
	f.repo.apps = append(f.repo.apps, &sibling)
	f.backend.apps = append(f.backend.apps, &sibling)
	f.repo.publishRoot(&sibling, &epoch, 100)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, sibling.IApplicationAddress.Hex()).Return((*uint64)(nil), nil)
	f.repo.On("GetEpoch", mock.Anything, sibling.IApplicationAddress.Hex(), epoch.Index).Return(&epoch, nil)
	f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress] = &sentryTestDave{view: resultTestSnapshot(&epoch, true)}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, &sibling)
	return &sibling, &epoch
}

// addSentryVotingSibling adds a sibling that can vote. It gets the vote evidence that
// newSentryFixture gives the first application: deployment evidence, a sentry role,
// the staging period and its root.
func addSentryVotingSibling(t *testing.T, f *deliveryFixture) (*model.Application, *model.Epoch) {
	t.Helper()
	sibling, epoch := addSentryInventorySibling(t, f)
	key := deploymentIdentity(sibling)
	deployment := f.d.deployments.capture(key).snapshot
	deployment.Evidence.Head = f.chainRef(100)
	f.d.deployments.publish(key, deployment)
	dave := f.d.adapterFactory.(sentryFixtureFactory).dave[sibling.IConsensusAddress]
	dave.role, dave.period = big.NewInt(1), big.NewInt(150)
	root := &tournamentAdapterMock{}
	root.On("Descriptor", mock.Anything).Return(TournamentDescriptor{InitialHash: sibling.TemplateHash}, nil).Maybe()
	f.factory.On("CreateTournamentAdapter", *epoch.TournamentAddress).Return(root, nil).Maybe()
	return sibling, epoch
}

// addSentryChildTimeout gives app a running root with one sealed match and its
// leaf child. Three facts make the ordinary defense a timeout win: the local
// commitment is side one of the child match, the opponent's clock expires at
// the head, and the local clock expires five blocks later. The other values
// only make the root, child and opening evidence consistent.
func addSentryChildTimeout(t *testing.T, f *deliveryFixture, app *model.Application, epoch *model.Epoch) common.Address {
	t.Helper()
	head := f.block.Number
	root := &model.Tournament{
		Address: *epoch.TournamentAddress, ApplicationID: app.ID, EpochIndex: epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: model.Log2EpochComputationHashLeafCount,
		Log2Step: model.Log2RootTournamentStride, StartInstant: epoch.LastBlock,
	}
	local, peer := *epoch.Commitment, common.HexToHash("0x42")
	rootAdapter := &tournamentAdapterMock{}
	rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: *epoch.MachineHash}, nil)
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
	parent := siblingEvidenceParent(root.Address, head, local, peer)
	baseCycle := new(big.Int).Lsh(big.NewInt(1), uint(model.Log2RootTournamentStride))
	base, err := model.Uint256FromBig(baseCycle)
	require.NoError(t, err)
	parent.Snapshot.Sealed.DivergenceCycle = base
	event := siblingEvidenceCreation(root.Address, parent, common.HexToAddress("0x1234"), f.chainRef(105), 0)
	event.Descriptor.BaseCycle = baseCycle
	rootGeneration := common.HexToHash("0x51")
	rootView := recentTournament{generation: rootGeneration, children: []*itournament.ITournamentNewInnerTournament{event},
		batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
			Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *epoch.MachineHash}, {Commitment: peer}}}}
	rootKey := recentDisputeRootKey{application: app.ID, epoch: epoch.Index, root: root.Address, head: f.block}
	// Each publisher pass starts a new root cache. Fill it when the pass reads its head.
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{rootKey: rootView}
	f.backend.onHeader = func(context.Context) error {
		if f.d.recentDisputeRoots != nil {
			f.d.recentDisputeRoots[rootKey] = rootView
		}
		return nil
	}

	// The copy shares the delivery service and its mocks. Only the application and epoch differ.
	childFixture := *f
	childFixture.app, childFixture.epoch = app, epoch
	childFixture.expectHealthyChildTimeout(t, root, parent, event, 0)
	return event.ChildTournament
}

func requireSentryInventoryVote(t *testing.T, f *deliveryFixture) {
	t.Helper()
	require.Len(t, f.backend.published, 1)
	tx := f.backend.published[0]
	require.Equal(t, &f.app.IConsensusAddress, tx.To())
	require.GreaterOrEqual(t, len(tx.Data()), 4)
	require.Equal(t, common.FromHex("0x9dab5b26"), tx.Data()[:4], "submitSentryClaim selector")
}

type sentryChildBondPage struct {
	candidates []repository.ChildBondRecoveryCandidate
}

func (p *sentryChildBondPage) ListRecoverableChildBonds(
	_ context.Context, _ int64, _ common.Address, after *common.Address, limit uint64,
) ([]repository.ChildBondRecoveryCandidate, error) {
	var page []repository.ChildBondRecoveryCandidate
	for _, candidate := range p.candidates {
		if after == nil || bytes.Compare(candidate.Tournament[:], after[:]) > 0 {
			page = append(page, candidate)
			if uint64(len(page)) == limit {
				break
			}
		}
	}
	return page, nil
}

func addSentryRecoveredChild(t *testing.T, f *deliveryFixture, index uint64) repository.ChildBondRecoveryCandidate {
	t.Helper()
	root := *f.epoch.TournamentAddress
	target := common.BigToAddress(new(big.Int).SetUint64(0x1000 + index))
	matchID := common.BigToHash(new(big.Int).SetUint64(1 + index))
	parent := &model.Match{IDHash: matchID, TournamentAddress: root}
	f.repo.On("GetMatch", mock.Anything, f.app.IApplicationAddress.Hex(), f.epoch.Index, root.Hex(), matchID.Hex()).Return(parent, nil)
	origin := f.chainRef(95)
	txHash := common.BigToHash(new(big.Int).SetUint64(0x2000 + index))
	creation := &itournament.ITournamentNewInnerTournament{
		ChildTournament: target, MatchIdHash: matchID, BondValue: big.NewInt(1),
		Descriptor: itournament.ITournamentTournamentDescriptor{
			BaseCycle: new(big.Int), Height: childDisputeHeight, Level: 1, StartInstant: origin.Number, Allowance: 20,
		},
		Raw: types.Log{Address: root, BlockNumber: origin.Number, BlockHash: origin.Hash, TxHash: txHash},
	}
	rootAdapter, err := f.factory.CreateTournamentAdapter(root)
	require.NoError(t, err)
	rootAdapter.(*tournamentAdapterMock).On("ChildCreatedAt", mock.Anything, origin, matchID).
		Return([]*itournament.ITournamentNewInnerTournament{creation}, nil)
	f.repo.storedTournaments = append(f.repo.storedTournaments, &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: target, Level: 1,
		Height: childDisputeHeight, Kind: model.TournamentKindLeaf, StartInstant: origin.Number, Allowance: 20,
		ParentTournamentAddress: &root, ParentMatchIDHash: &matchID,
		BondValue: model.Uint256{1}, CreationEvent: &model.TournamentCreationEvent{BlockNumber: origin.Number, TxHash: txHash},
	})
	childAdapter := &recoveryPortAdapter{recovery: canonicalBondRecovery(model.BondDispositionRecovered, common.Address{}, 0)}
	f.factory.On("CreateTournamentAdapter", target).Return(childAdapter, nil)
	return repository.ChildBondRecoveryCandidate{EpochIndex: f.epoch.Index, Tournament: target}
}
