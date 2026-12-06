// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDisputeInventoryPrunesOnlyUnusedFactsAtSharedChildPosition(t *testing.T) {
	f := newDeliveryFixture(t)
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	f.snapshot(view)

	root := &model.Tournament{
		Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: canonicalRootHeight,
		Log2Step: childDisputeHeight, StartInstant: f.epoch.LastBlock,
	}
	local, peer := *f.epoch.Commitment, common.HexToHash("0x42")
	parent := siblingEvidenceParent(root.Address, f.block.Number, local, peer)
	child := siblingEvidenceCreation(root.Address, parent, common.HexToAddress("0x1234"), f.chainRef(105), 0)
	rootAdapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
	rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil)
	f.d.recentDisputeRoots = map[recentDisputeRootKey]recentTournament{
		{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}: {
			generation: common.HexToHash("0x51"), children: []*itournament.ITournamentNewInnerTournament{child},
			batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{parent},
				Commitments: []*model.Commitment{{Commitment: local, FinalStateHash: *f.epoch.MachineHash}, {Commitment: peer}}},
		},
	}
	_, opening := f.expectHealthyChildTimeout(t, root, parent, child, 1)
	key := f.d.childOpenings.(siblingEvidenceOpening).key
	store := &childPlannerStore{}
	f.d.childOpenings, f.d.childAttempts, f.d.childArtifacts = store, store, store
	live := repository.ChildFacts{InitialHash: opening.InitialHash, FinalStateHash: opening.FinalStateHash}
	unused := repository.ChildFacts{InitialHash: live.InitialHash, FinalStateHash: common.HexToHash("0xee")}
	work := childCollectionWork{path: disputePath{app: f.app}, child: &model.Tournament{Address: child.ChildTournament},
		key: key, closes: child.Descriptor.StartInstant + child.Descriptor.Allowance}
	pending := &preparedChildReplay{attempt: 1, notice: newChildWriteNotice(work)}
	state := &childCollectionState{prepared: map[repository.ChildFacts]*preparedChildReplay{
		live: pending, unused: {attempt: 2, notice: newChildWriteNotice(work)},
	}}
	f.d.childCollections = map[repository.ChildOpeningKey]*childCollectionState{key: state}

	_, err := f.d.scanDisputeCandidates(t.Context(), f.block, f.chainRef(100), []*model.Application{f.app})
	require.NoError(t, err)
	require.Same(t, state, f.d.childCollections[key])
	require.Len(t, state.prepared, 1)
	require.Same(t, pending, state.prepared[live], "an observed child retains only its own material")
}

func TestDisputePublishesHealthyChildTimeoutWithIncompleteSibling(t *testing.T) {
	for _, test := range []struct {
		name            string
		invalidCreation bool
		stopped         bool
		slowChild       bool
		slowApplication bool
		identityChanged bool
		evidenceError   string
		badDescriptor   bool
	}{
		{"omitted join log", false, false, false, false, false, "CommitmentJoined event count mismatch: expected 1, fetched 0", false},
		{"duplicate child creation", true, false, false, false, false, "multiple creations of child tournament", false},
		{"stop epoch with omitted join log", false, true, false, false, false,
			"CommitmentJoined event count mismatch: expected 1, fetched 0", false},
		{"timed out child read", false, false, true, false, false, "cause=path_timeout", false},
		{"slow deployment read in another application", false, false, false, true, false, "", false},
		{"identity changes after signing", false, false, false, true, true, "", false},
		{name: "descriptor wait", badDescriptor: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			if test.stopped {
				f.app.Status = model.ApplicationStatus_MachineHalted
				f.epoch.MachineStopped = true
				f.app.MachineStop = &model.ApplicationProblem{
					EpochIndex: f.epoch.Index, InputIndex: new(f.epoch.InputIndexLowerBound), Kind: f.app.Status,
				}
				f.repo.problems = map[int64]*model.ApplicationProblem{f.app.ID: f.app.MachineStop}
			}
			var logs bytes.Buffer
			f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
			admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
			snapshot := resultTestSnapshot(f.epoch, false)
			snapshot.stage.IsFinished = false
			f.snapshot(snapshot)

			root := &model.Tournament{
				Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
				MaxLevel: 2, Kind: model.TournamentKindNonLeaf, Height: canonicalRootHeight,
				Log2Step: childDisputeHeight, StartInstant: f.epoch.LastBlock,
			}
			local, peer := *f.epoch.Commitment, common.HexToHash("0x42")
			rootAdapter := &tournamentAdapterMock{}
			f.factory.On("CreateTournamentAdapter", root.Address).Return(rootAdapter, nil)
			rootAdapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
				Return(CommitmentStanding{Joined: true, FinalState: *f.epoch.MachineHash}, nil)
			otherOne, otherTwo := common.HexToHash("0x43"), common.HexToHash("0x44")
			ours := siblingEvidenceParent(root.Address, f.block.Number, local, peer)
			foreign := siblingEvidenceParent(root.Address, f.block.Number, otherOne, otherTwo)
			if test.badDescriptor {
				foreign = siblingEvidenceParent(root.Address, f.block.Number, local, otherTwo)
			}
			child := siblingEvidenceCreation(root.Address, ours, common.HexToAddress("0x1234"), f.chainRef(105), 0)
			damaged := siblingEvidenceCreation(root.Address, foreign, common.HexToAddress("0x5678"), f.chainRef(105), 1)
			if test.badDescriptor {
				damaged.Descriptor.Height--
			}
			children := []*itournament.ITournamentNewInnerTournament{damaged, child}
			parents := []*model.Match{ours, foreign}
			var slow *slowDisputeDeploymentRead
			var signedAt time.Time
			var readsAtSign int
			if test.slowApplication {
				children, parents = []*itournament.ITournamentNewInnerTournament{child}, []*model.Match{ours}
				app := *f.app
				app.ID, app.Name = f.app.ID-1, "slow deployment read"
				app.IApplicationAddress, app.IConsensusAddress = common.HexToAddress("0x901"), common.HexToAddress("0x902")
				app.Status = model.ApplicationStatus_Failed // The application still has defense obligations.
				f.repo.apps = append(f.repo.apps, &app)
				f.factory.On("CreateDaveConsensusAdapter", app.IConsensusAddress).Return(f.consensus, nil)
				admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, &app)
				f.d.disputeReadTimeout = 100 * time.Millisecond
				f.d.disputeBudget.timeoutPublication = 2
				slow = &slowDisputeDeploymentRead{deliveryRepoFake: f.repo, appID: app.ID}
				f.d.repository = slow
				signing := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
					readsAtSign, signedAt = slow.healthyReads, time.Now()
					if test.identityChanged {
						f.repo.measuredIdentity = nil
					}
				}}
				sender, err := txsender.New[actionID](f.backend, signing, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
				require.NoError(t, err)
				f.d.sender = sender
			}
			if test.invalidCreation {
				duplicate := *damaged
				duplicate.Raw.Index++
				children = append(children, &duplicate)
			}

			// The root is already verified at this head. The publisher still has
			// to read each child, then verify the selected child before sending.
			rootGeneration := common.HexToHash("0x51")
			f.backend.onHeader = func(context.Context) error {
				if f.d.recentDisputeRoots != nil {
					key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
					f.d.recentDisputeRoots[key] = recentTournament{generation: rootGeneration,
						children: children,
						batch: &repository.TournamentEventBatch{Tournament: root, Matches: parents,
							Commitments: []*model.Commitment{
								{Commitment: local, FinalStateHash: *f.epoch.MachineHash},
								{Commitment: peer}, {Commitment: otherOne}, {Commitment: otherTwo},
							}},
					}
				}
				return nil
			}

			matchReads := 2
			if test.identityChanged {
				matchReads = 1
			}
			match, opening := f.expectHealthyChildTimeout(t, root, ours, child, matchReads)
			if !test.invalidCreation && !test.slowApplication {
				standing := TournamentStanding{State: model.TournamentStandingMatchesActive}
				counts := zeroStructuralEventCounts()
				if test.badDescriptor {
					standing = TournamentStanding{State: model.TournamentStandingAwaitingClosure, AcceptsJoins: true}
					address := damaged.ChildTournament.Hex()
					f.repo.On("ListCommitments", mock.Anything, f.app.Name,
						repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
						repository.Pagination{}, false).
						Return([]*model.Commitment(nil), uint64(0), nil)
					f.repo.On("ListMatches", mock.Anything, f.app.Name,
						repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address}, repository.Pagination{}, false).
						Return([]*model.Match(nil), uint64(0), nil)
				} else {
					counts.CommitmentJoined.SetUint64(1)
				}
				adapter := f.expectSiblingChildReads(t, damaged, standing)
				adapter.On("BondValue", mock.Anything).Return(big.NewInt(1), nil).Once()
				adapter.On("StructuralEventCounts", mock.Anything).Return(counts, nil).Once()
				readEvents := adapter.On("RetrieveAllEvents", mock.Anything,
					TournamentEventQuery{Start: 105, End: f.block.Number, Previous: zeroStructuralEventCounts(), Current: counts}).Once()
				if test.slowChild {
					f.d.disputeReadTimeout = 100 * time.Millisecond
					readEvents.Run(func(args mock.Arguments) {
						<-args.Get(0).(context.Context).Done()
					}).Return(nil, context.Canceled)
				} else {
					readEvents.Return(&TournamentEvents{}, nil)
				}
			}

			started := time.Now()
			err := f.d.tick(t.Context())
			if test.identityChanged {
				require.ErrorIs(t, err, txsender.ErrInconclusive)
				require.False(t, signedAt.IsZero())
				require.Greater(t, slow.healthyReads, readsAtSign)
				require.Empty(t, f.backend.published)
				return
			}
			require.NoError(t, err)
			elapsed := time.Since(started)
			require.False(t, f.d.publicationStopped())
			require.Len(t, f.backend.published, 1)
			tx := f.backend.published[0]
			require.Equal(t, &child.ChildTournament, tx.To())
			require.Equal(t, uint64(7), tx.Nonce())
			contract, err := itournament.ITournamentMetaData.GetAbi()
			require.NoError(t, err)
			want, err := contract.Pack("winMatchByTimeout", itournament.MatchId{
				CommitmentOne: match.CommitmentOne, CommitmentTwo: match.CommitmentTwo,
			}, opening.Left, opening.Right)
			require.NoError(t, err)
			require.Equal(t, want, tx.Data())

			if slow != nil {
				require.Equal(t, 1, slow.timedOut)
				require.ErrorIs(t, slow.cause, errDisputeReadLimit)
				require.False(t, signedAt.IsZero())
				require.Positive(t, readsAtSign, "selection reads the healthy deployment")
				require.Greater(t, slow.healthyReads, readsAtSign, "post-signing authorization reads the healthy deployment again")
				deadline := match.LeafSeal.DeadlineOne
				blocks := f.d.disputeBudget.leafTiming(true).timeoutBlocks
				require.True(t, canIncludeBefore(f.block.Number, blocks, deadline), "the other application's timeout fits")
				t.Logf("slow read=%s publication=%s after signing=%s head=%d deadline=%d estimated inclusion=%d blocks",
					slow.elapsed, elapsed, time.Since(signedAt), f.block.Number, deadline, blocks)
				return
			}

			if test.badDescriptor {
				require.Contains(t, logs.String(), "condition="+descriptorMismatchCondition)
				require.Contains(t, logs.String(), "tournament="+damaged.ChildTournament.Hex())
				require.Contains(t, logs.String(), "deadline_block=115")
				require.NotContains(t, logs.String(), "condition=prt_tournament_evidence_incomplete")
				return
			}

			var warnings []string
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "condition=prt_tournament_evidence_incomplete") {
					warnings = append(warnings, line)
				}
			}
			require.Len(t, warnings, 1, logs.String())
			require.Contains(t, warnings[0], "level=WARN")
			require.Contains(t, warnings[0], "tournament="+damaged.ChildTournament.Hex())
			require.Contains(t, warnings[0], "clock_available=false")
			require.Contains(t, warnings[0], test.evidenceError)
		})
	}
}

type slowDisputeDeploymentRead struct {
	*deliveryRepoFake
	appID        int64
	timedOut     int
	healthyReads int
	elapsed      time.Duration
	cause        error
}

func (r *slowDisputeDeploymentRead) GetDeploymentCompletionState(
	ctx context.Context, key repository.DeploymentIdentity, epoch uint64,
) (*repository.DeploymentCompletionState, error) {
	if key.ApplicationID != r.appID {
		r.healthyReads++
		return r.deliveryRepoFake.GetDeploymentCompletionState(ctx, key, epoch)
	}
	started := time.Now()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		r.timedOut++
		r.elapsed, r.cause = time.Since(started), context.Cause(ctx)
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("slow deployment read exceeded the publication path budget")
	}
}

func siblingEvidenceCallOpts(hash common.Hash) any {
	return mock.MatchedBy(func(opts *bind.CallOpts) bool {
		return opts.BlockNumber == nil && opts.BlockHash == hash && !opts.Pending
	})
}

func siblingEvidenceParent(tournament common.Address, head uint64, one, two common.Hash) *model.Match {
	return &model.Match{IDHash: crypto.Keccak256Hash(one[:], two[:]), TournamentAddress: tournament,
		CommitmentOne: one, CommitmentTwo: two, Snapshot: model.MatchSnapshot{
			AsOfBlock: head, Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutNone,
			Sealed: &model.MatchSealedSnapshot{AgreeState: common.HexToHash("0x61"),
				FinalStateOne: common.HexToHash("0x62"), FinalStateTwo: common.HexToHash("0x63")},
		}}
}

func siblingEvidenceCreation(root common.Address, parent *model.Match, address common.Address, block txsender.BlockRef,
	index uint,
) *itournament.ITournamentNewInnerTournament {
	sealed := parent.Snapshot.Sealed
	return &itournament.ITournamentNewInnerTournament{
		ChildTournament: address, MatchIdHash: parent.IDHash, One: parent.CommitmentOne, Two: parent.CommitmentTwo,
		ContestedFinalStateOne: sealed.FinalStateOne, ContestedFinalStateTwo: sealed.FinalStateTwo,
		Descriptor: itournament.ITournamentTournamentDescriptor{
			InitialHash: sealed.AgreeState, BaseCycle: big.NewInt(0), Height: childDisputeHeight, Level: 1,
			StartInstant: block.Number, Allowance: 10,
		},
		BondValue: big.NewInt(1),
		Raw: types.Log{Address: root, BlockNumber: block.Number, BlockHash: block.Hash, Index: index,
			TxHash: common.HexToHash("0x99")},
	}
}

func (f *deliveryFixture) expectSiblingChildReads(
	t *testing.T, event *itournament.ITournamentNewInnerTournament, standing TournamentStanding,
) *tournamentAdapterMock {
	t.Helper()
	adapter := &tournamentAdapterMock{}
	opts := siblingEvidenceCallOpts(f.block.Hash)
	desc := event.Descriptor
	adapter.On("Descriptor", opts).Return(TournamentDescriptor{
		InitialHash: desc.InitialHash, BaseCycle: desc.BaseCycle, Height: desc.Height, Level: desc.Level,
		Kind: model.TournamentKindLeaf, StartInstant: desc.StartInstant, Allowance: desc.Allowance,
	}, nil)
	adapter.On("Standing", opts).Return(standing, nil)
	adapter.On("InnerResult", opts).Return(InnerResult{Disposition: model.InnerTournamentUnsettled}, nil)
	adapter.On("BondRecovery", opts).Return(canonicalBondRecovery(model.BondDispositionTournamentRunning, common.Address{}, 0), nil)
	f.factory.On("CreateTournamentAdapter", event.ChildTournament).Return(adapter, nil)
	t.Cleanup(func() { adapter.AssertExpectations(t) })
	return adapter
}

// expectHealthyChildTimeout expects the reads of a sealed child match that times out.
// A positive matchReads fixes the number of match reads. Zero allows any number,
// and the mock still requires at least one read.
func (f *deliveryFixture) expectHealthyChildTimeout(t *testing.T, root *model.Tournament, parent *model.Match,
	event *itournament.ITournamentNewInnerTournament, matchReads int,
) (*model.Match, repository.ChildOpening) {
	t.Helper()
	creation, err := childTournamentCreation(root, parent, event)
	require.NoError(t, err)
	desc := creation.Descriptor
	base, err := model.Uint256FromBig(desc.BaseCycle)
	require.NoError(t, err)
	head := f.block.Number
	child := &model.Tournament{
		ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, Address: event.ChildTournament,
		ParentTournamentAddress: &root.Address, ParentMatchIDHash: &parent.IDHash, MaxLevel: root.MaxLevel,
		Level: desc.Level, Kind: desc.Kind, Height: desc.Height, InitialHash: desc.InitialHash, BaseCycle: base, Allowance: desc.Allowance,
		StartInstant: desc.StartInstant, BondValue: creation.BondValue, CreationEvent: &creation.Event,
		ContestedFinalStateOne: creation.ContestedFinalStateOne, ContestedFinalStateTwo: creation.ContestedFinalStateTwo,
		Snapshot: model.TournamentSnapshot{AsOfBlock: head, BondRecovery: model.TournamentBondRecovery{
			Disposition: model.BondDispositionTournamentRunning,
		}},
	}
	f.repo.On("ListTournaments", mock.Anything, f.app.IApplicationAddress.Hex(),
		repository.TournamentFilter{EpochIndex: &f.epoch.Index, ParentTournamentAddress: &root.Address}, repository.Pagination{}, false).
		Return([]*model.Tournament{child}, uint64(1), nil)
	counts := repository.TournamentEventCounts{CommitmentJoined: 2, MatchCreated: 1, LeafMatchSealed: 1, StandingChanged: 2}
	f.repo.eventCounts = map[common.Address]repository.TournamentEventCounts{child.Address: counts}
	adapter := f.expectSiblingChildReads(t, event, TournamentStanding{State: model.TournamentStandingMatchesActive})
	adapter.On("StructuralEventCounts", mock.Anything).Return(structuralEventCounts(counts), nil)

	opening := repository.ChildOpening{Left: common.HexToHash("0x71"), Right: common.HexToHash("0x72")}
	opening.Root = crypto.Keccak256Hash(opening.Left[:], opening.Right[:])
	other := common.HexToHash("0x73")
	end := *child.ContestedFinalStateOne
	opening.InitialHash, opening.FinalStateHash = child.InitialHash, end
	key := repository.ChildOpeningKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, BaseCycle: base}
	f.d.childOpenings = siblingEvidenceOpening{key: key, opening: opening}
	commitments := []*model.Commitment{
		{Commitment: opening.Root, FinalStateHash: end, BlockNumber: head - 3, SubmitterAddress: f.repo.signer},
		{Commitment: other, FinalStateHash: *child.ContestedFinalStateTwo, BlockNumber: head - 3},
	}
	seal := &model.LeafMatchSeal{BlockNumber: head - 2, AgreeState: child.InitialHash, FinalStateOne: commitments[0].FinalStateHash,
		FinalStateTwo: commitments[1].FinalStateHash, DeadlineOne: head + 5, DeadlineTwo: head, EliminableAt: head + 5}
	match := &model.Match{IDHash: crypto.Keccak256Hash(opening.Root[:], other[:]), TournamentAddress: child.Address,
		CommitmentOne: opening.Root, CommitmentTwo: other, BlockNumber: head - 3, LeafSeal: seal}
	address := child.Address.Hex()
	f.repo.On("ListCommitments", mock.Anything, f.app.Name,
		repository.CommitmentFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address},
		repository.Pagination{}, false).
		Return(commitments, uint64(2), nil)
	f.repo.On("ListMatches", mock.Anything, f.app.Name,
		repository.MatchFilter{EpochIndex: &f.epoch.Index, TournamentAddress: &address}, repository.Pagination{}, false).
		Return([]*model.Match{match}, uint64(1), nil)
	opts := siblingEvidenceCallOpts(f.block.Hash)
	for i, commitment := range commitments {
		deadline := [2]uint64{seal.DeadlineOne, seal.DeadlineTwo}[i]
		adapter.On("CommitmentStanding", opts, [32]byte(commitment.Commitment)).Return(CommitmentStanding{
			Joined: true, Claimer: commitment.SubmitterAddress, FinalState: commitment.FinalStateHash,
			ClockRunning: true, ClockDeadline: deadline,
		}, nil)
	}
	read := adapter.On("MatchSnapshot", opts, [32]byte(match.CommitmentOne), [32]byte(match.CommitmentTwo)).
		Return(ObservedMatchSnapshot{Phase: model.MatchPhaseSealed, TimeoutOutcome: model.MatchTimeoutOneWins,
			Sealed: &SealedMatch{AgreeState: seal.AgreeState, DivergencePosition: new(big.Int), DivergenceCycle: new(big.Int),
				FinalStateOne: seal.FinalStateOne, FinalStateTwo: seal.FinalStateTwo}}, nil)
	if matchReads > 0 {
		read.Times(matchReads)
	}
	return match, opening
}

type siblingEvidenceOpening struct {
	repository.DisputeComputationRepository
	key     repository.ChildOpeningKey
	opening repository.ChildOpening
}

func (s siblingEvidenceOpening) GetChildOpening(_ context.Context, key repository.ChildOpeningKey) (*repository.ChildOpening, error) {
	if key != s.key {
		return nil, nil
	}
	return &s.opening, nil
}
