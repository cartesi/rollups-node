// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package prt

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"testing"
	"testing/synctest"

	"github.com/cartesi/rollups-node/internal/merkle"
	"github.com/cartesi/rollups-node/internal/model"
	"github.com/cartesi/rollups-node/internal/repository"
	"github.com/cartesi/rollups-node/internal/repository/repotest"
	"github.com/cartesi/rollups-node/internal/txsender"
	"github.com/cartesi/rollups-node/pkg/contracts/itournament"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type pendingRootSampleDamage struct {
	edit   func([]byte) []byte
	reason string
}

func TestPRTDisputeTreeMoveRechecksAtNewerHeadAndReplacesFees(t *testing.T) {
	for _, tc := range []struct {
		name        string
		advanceHead bool
		damage      *pendingRootSampleDamage
	}{
		{name: "same head"},
		{name: "newer head", advanceHead: true},
		{name: "invalid sample length", damage: &pendingRootSampleDamage{
			edit: func(data []byte) []byte { return data[:len(data)-1] }, reason: "root sample has",
		}},
		{name: "sample does not fold to stored entry", damage: &pendingRootSampleDamage{
			edit: func(data []byte) []byte {
				data[0] ^= 1
				return data
			},
			reason: "root sample folds to",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testDisputeTreeMoveRechecksAndReplacesFees(t, tc.advanceHead, tc.damage)
			})
		})
	}
}

func testDisputeTreeMoveRechecksAndReplacesFees(t *testing.T, advanceHead bool, damage *pendingRootSampleDamage) {
	t.Helper()
	f := newDeliveryFixture(t)
	var logs bytes.Buffer
	f.d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return(new(f.epoch.Index), nil)

	// The first entry alternates two leaves. Every later state is the final
	// state. This gives both a real root proof and a frontier at height two.
	first, second := common.Hash{0xa1}, common.Hash{0xb1}
	pair := crypto.Keccak256Hash(first[:], second[:])
	entry := merkle.TreeLeaf(first).Join(merkle.TreeLeaf(second)).Iterated(repotest.CanonicalPRTBundleHeight - 1)
	final := merkle.TreeLeaf(*f.epoch.MachineHash)
	reference := entry
	for uint64(reference.Height) < repotest.CanonicalPRTRootHeight {
		reference = reference.Join(final.Iterated(uint64(reference.Height)))
	}
	end := big.NewInt(1<<repotest.CanonicalPRTRootHeight - 1)
	proof, err := reference.ProveLeaf(end)
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &reference.RootHash, proof.Siblings
	input := f.epoch.InputIndexLowerBound
	f.d.disputeRows = disputeHashRows{
		{InputIndex: input, Index: 1, MachineHash: entry.RootHash, Repetitions: 1},
		{InputIndex: input, Index: 2, MachineHash: final.Iterated(repotest.CanonicalPRTBundleHeight).RootHash,
			Repetitions: model.InputHashCollectionCapacity - 1},
	}
	samples := &rootSampleTestRepository{
		key:    repository.RootSampleKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, InputIndex: input},
		stored: bytes.Repeat(append(bytes.Clone(first[:]), second[:]...), 1<<(repotest.CanonicalPRTBundleHeight-1)),
	}
	f.d.rootSamples = samples

	root := &model.Tournament{Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf,
		Height: repotest.CanonicalPRTRootHeight, Log2Step: repotest.CanonicalPRTRootLog2Step,
		StartInstant: f.epoch.LastBlock}
	local, peer := reference.RootHash, common.Hash{0x42}
	match := model.Match{TournamentAddress: root.Address, CommitmentOne: local, CommitmentTwo: peer,
		IDHash: crypto.Keccak256Hash(local[:], peer[:]),
		Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseBisecting, TimeoutOutcome: model.MatchTimeoutNone,
			Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne, CurrentHeight: new(uint64(2)),
				RevealingParent: crypto.Keccak256Hash(pair[:], pair[:])}}}
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", root.Address).Return(adapter, nil)
	adapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: final.RootHash}, nil)
	const (
		deadline                = uint64(116)
		storedPreparationBlocks = 1
		publicationBlocks       = 1
		// The release clock is exclusive. Leave room for preparing and sending.
		lastUsefulHead = deadline - 1 - storedPreparationBlocks - publicationBlocks
		usefulHead     = lastUsefulHead - 1
		offerHead      = usefulHead - 1
	)
	f.d.disputeBudget.proofPublication = publicationBlocks
	commitments := []*model.Commitment{
		{Commitment: local, FinalStateHash: final.RootHash,
			Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: deadline, ClockAllowance: 32}},
		{Commitment: peer, Snapshot: model.CommitmentSnapshot{ClockAllowance: 60}},
	}
	view := resultTestSnapshot(f.epoch, false)
	view.stage.IsFinished = false
	initialHead := offerHead
	if advanceHead {
		initialHead--
	}
	f.backend.advance(initialHead)
	f.block = f.chainRef(initialHead)
	f.snapshot(view)
	f.backend.onHeader = func(context.Context) error {
		// Seed only the validated observation for the requested head. The
		// planner still checks epoch/link/clock, assembles and rechecks the move.
		atHead := match
		atHead.Snapshot.AsOfBlock = f.block.Number
		key := recentDisputeRootKey{application: f.app.ID, epoch: f.epoch.Index, root: root.Address, head: f.block}
		f.d.recentDisputeRoots[key] = recentTournament{generation: common.Hash{0x51},
			batch: &repository.TournamentEventBatch{Tournament: root, Matches: []*model.Match{&atHead}, Commitments: commitments}}
		return nil
	}

	var signedHeads, postSignReads, simulations []txsender.BlockRef
	relationship := crypto.Keccak256([]byte("getApplicationContract()"))[:4]
	f.backend.onCall = func(_ context.Context, msg ethereum.CallMsg, block txsender.BlockRef) error {
		if msg.To != nil && *msg.To == f.app.IConsensusAddress && bytes.Equal(msg.Data, relationship) &&
			len(signedHeads) > len(f.backend.published) {
			postSignReads = append(postSignReads, block)
		}
		return nil
	}
	signing := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
		if len(signedHeads) == 0 && advanceHead {
			updatePRTView(f, f.block.Number+1, view)
		}
		signedHeads = append(signedHeads, f.block)
	}}
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	want, err := abi.Pack("advanceMatch", itournament.MatchId{CommitmentOne: local, CommitmentTwo: peer},
		pair, pair, first, second)
	require.NoError(t, err)
	f.backend.onPreflight = func(_ context.Context, msg ethereum.CallMsg, block txsender.BlockRef) error {
		require.Equal(t, &root.Address, msg.To)
		require.Equal(t, want, msg.Data)
		require.Zero(t, msg.Value.Sign())
		simulations = append(simulations, block)
		return nil
	}
	f.d.sender, err = txsender.New[actionID](f.backend, signing, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)

	// The first pass schedules the read-only worker. The next pass consumes
	// its result and signs. No replay runtime is configured for this fixture.
	require.NoError(t, f.d.tick(t.Context()))
	synctest.Wait()
	require.Empty(t, f.backend.published)
	require.Equal(t, []string{rootTestRead}, samples.operations)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 1)
	require.Equal(t, []txsender.BlockRef{f.block}, signedHeads)
	require.Contains(t, postSignReads, signedHeads[0], "recheck must read the block that arrived during signing")
	require.Equal(t, []txsender.BlockRef{f.chainRef(initialHead), f.chainRef(offerHead)}, simulations)
	action := f.d.diagnostics.deadlineAction
	require.Equal(t, advanceDisputeMatch, action.Move)
	require.EqualValues(t, deadline, f.d.diagnostics.pendingDeadline(action))

	firstTx := f.backend.published[0]
	require.Equal(t, want, firstTx.Data())
	require.Equal(t, root.Address, *firstTx.To())
	require.Zero(t, firstTx.Value().Sign())
	require.Empty(t, f.d.freshDefenses, "the completed pass must discard its inventory")

	if damage != nil {
		samples.stored = damage.edit(samples.stored)
	}

	// A new pass at the same head has no worker handoff. It must schedule
	// another read and keep the pending nonce without posting anything.
	require.ErrorIs(t, f.d.tick(t.Context()), errDisputeDataUnavailable)
	synctest.Wait()
	require.Equal(t, []string{rootTestRead, rootTestRead}, samples.operations)
	require.Len(t, f.backend.published, 1, "no replacement or cancel without a fresh handoff")
	require.Len(t, signedHeads, 1)
	require.Len(t, simulations, 2, "the pass without a handoff must not simulate")
	work := f.d.storedDisputeWorker.active
	require.NotNil(t, work)
	require.Equal(t, offerHead, work.startedAt)
	require.Equal(t, deadline, work.request.expiresAt)
	require.EqualValues(t, deadline, f.d.diagnostics.pendingDeadline(action))
	require.Nil(t, f.d.disputeWorker.active, "the durable data does not require a machine")

	if damage != nil {
		f.d.storedDisputeWorker.beginPass()
		require.Contains(t, logs.String(), "condition=prt_dispute_artifact_invalid")
		require.Contains(t, logs.String(), damage.reason)
		require.Empty(t, samples.written, "a damaged sample must not be replaced")
		// The following checks exercise the sender at one already observed
		// head, without transferring any usable bytes from the failed read.
		f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
		require.NoError(t, f.backend.onHeader(t.Context()))
		requirePendingDisputeKeepsNonce(t, f, action, deadline, nil)
		require.NotContains(t, logs.String(), "condition=prt_tournament_evidence_incomplete")
		return
	}

	// The second assembly uses the same state roots and a new SELECT.
	// Raise the base fee so the sender has to replace the held transaction.
	f.backend.advance(usefulHead)
	f.backend.headers[usefulHead].BaseFee = big.NewInt(10)
	updatePRTView(f, usefulHead, view)
	require.NoError(t, f.d.tick(t.Context()))
	require.Len(t, f.backend.published, 2)
	require.Equal(t, []string{rootTestRead, rootTestRead}, samples.operations)
	replacement := f.backend.published[1]
	require.Equal(t, firstTx.Nonce(), replacement.Nonce())
	require.Equal(t, *firstTx.To(), *replacement.To())
	require.Equal(t, firstTx.Data(), replacement.Data())
	require.Equal(t, firstTx.Value(), replacement.Value())
	require.Positive(t, replacement.GasFeeCap().Cmp(firstTx.GasFeeCap()))
	require.Positive(t, replacement.GasTipCap().Cmp(firstTx.GasTipCap()))
	require.Equal(t, []txsender.BlockRef{signedHeads[0], f.block}, signedHeads)
	require.Contains(t, postSignReads, f.block)
	require.Equal(t, []txsender.BlockRef{f.chainRef(usefulHead), f.chainRef(usefulHead)}, simulations[2:])
	require.Equal(t, uint64(storedPreparationBlocks), simulations[2].Number-work.startedAt)
	require.Less(t, simulations[2].Number, lastUsefulHead, "the pending move must be usable before the last useful head")
	require.NotContains(t, logs.String(), "level=WARN")
}

type rootMoveDeliveryHarness struct {
	f           *deliveryFixture
	logs        bytes.Buffer
	root        *model.Tournament
	match       model.Match
	commitments []*model.Commitment
	samples     *rootSampleTestRepository
	view        daveConsensusSnapshot
	generation  common.Hash
	want        []byte
	deadline    uint64
	afterSign   func()
}

func newRootMoveDeliveryHarness(t *testing.T, initialHead, deadline uint64) *rootMoveDeliveryHarness {
	t.Helper()
	h := &rootMoveDeliveryHarness{f: newDeliveryFixture(t), generation: common.Hash{0x51}, deadline: deadline}
	f := h.f
	f.d.Logger = slog.New(slog.NewTextHandler(&h.logs, nil))
	f.d.disputeWorker = &disputeWorker{logger: f.d.Logger}
	f.d.storedDisputeWorker = &disputeWorker{logger: f.d.Logger}
	admitTestDeployment(f.d.Service, f.repo.prtRepositoryMock, f.app)
	f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, f.app.IApplicationAddress.Hex()).Return(new(f.epoch.Index), nil)

	first, second := common.Hash{0xa1}, common.Hash{0xb1}
	pair := crypto.Keccak256Hash(first[:], second[:])
	entry := merkle.TreeLeaf(first).Join(merkle.TreeLeaf(second)).Iterated(repotest.CanonicalPRTBundleHeight - 1)
	final := merkle.TreeLeaf(*f.epoch.MachineHash)
	reference := entry
	for uint64(reference.Height) < repotest.CanonicalPRTRootHeight {
		reference = reference.Join(final.Iterated(uint64(reference.Height)))
	}
	end := big.NewInt(1<<repotest.CanonicalPRTRootHeight - 1)
	proof, err := reference.ProveLeaf(end)
	require.NoError(t, err)
	f.epoch.Commitment, f.epoch.CommitmentProof = &reference.RootHash, proof.Siblings
	input := f.epoch.InputIndexLowerBound
	f.d.disputeRows = disputeHashRows{
		{InputIndex: input, Index: 1, MachineHash: entry.RootHash, Repetitions: 1},
		{InputIndex: input, Index: 2, MachineHash: final.Iterated(repotest.CanonicalPRTBundleHeight).RootHash,
			Repetitions: model.InputHashCollectionCapacity - 1},
	}
	h.samples = &rootSampleTestRepository{
		key:    repository.RootSampleKey{ApplicationID: f.app.ID, EpochIndex: f.epoch.Index, InputIndex: input},
		stored: bytes.Repeat(append(bytes.Clone(first[:]), second[:]...), 1<<(repotest.CanonicalPRTBundleHeight-1)),
	}
	f.d.rootSamples = h.samples

	h.root = &model.Tournament{Address: *f.epoch.TournamentAddress, ApplicationID: f.app.ID, EpochIndex: f.epoch.Index,
		MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf,
		Height: repotest.CanonicalPRTRootHeight, Log2Step: repotest.CanonicalPRTRootLog2Step,
		StartInstant: f.epoch.LastBlock}
	local, peer := reference.RootHash, common.Hash{0x42}
	h.match = model.Match{TournamentAddress: h.root.Address, CommitmentOne: local, CommitmentTwo: peer,
		IDHash: crypto.Keccak256Hash(local[:], peer[:]),
		Snapshot: model.MatchSnapshot{Phase: model.MatchPhaseBisecting, TimeoutOutcome: model.MatchTimeoutNone,
			Bisection: &model.MatchBisectionSnapshot{Responder: model.CommitmentSideOne, CurrentHeight: new(uint64(2)),
				RevealingParent: crypto.Keccak256Hash(pair[:], pair[:])}}}
	adapter := &tournamentAdapterMock{}
	f.factory.On("CreateTournamentAdapter", h.root.Address).Return(adapter, nil)
	adapter.On("CommitmentStanding", mock.Anything, [32]byte(local)).
		Return(CommitmentStanding{Joined: true, FinalState: final.RootHash}, nil)
	f.d.disputeBudget.proofPublication = 1
	h.commitments = []*model.Commitment{
		{Commitment: local, FinalStateHash: final.RootHash,
			Snapshot: model.CommitmentSnapshot{ClockRunning: true, ClockDeadline: deadline, ClockAllowance: 32}},
		{Commitment: peer, Snapshot: model.CommitmentSnapshot{ClockAllowance: 60}},
	}
	h.view = resultTestSnapshot(f.epoch, false)
	h.view.stage.IsFinished = false
	f.backend.advance(initialHead)
	f.block = f.chainRef(initialHead)
	f.snapshot(h.view)
	f.backend.onHeader = func(context.Context) error {
		h.seedRootAtCurrentHead()
		return nil
	}
	abi, err := itournament.ITournamentMetaData.GetAbi()
	require.NoError(t, err)
	h.want, err = abi.Pack("advanceMatch", itournament.MatchId{CommitmentOne: local, CommitmentTwo: peer},
		pair, pair, first, second)
	require.NoError(t, err)
	signing := deliverySigningFactory{TransactOptsFactory: f.d.txOptsFactory, afterSign: func() {
		if h.afterSign != nil {
			h.afterSign()
		}
	}}
	f.d.sender, err = txsender.New[actionID](f.backend, signing, 31337, f.d.deliveryPolicy, f.d.guardPublication, f.d.Logger)
	require.NoError(t, err)
	return h
}

func (h *rootMoveDeliveryHarness) seedRootAtCurrentHead() {
	if h.f.d.recentDisputeRoots == nil {
		h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
	}
	atHead := h.match
	atHead.Snapshot.AsOfBlock = h.f.block.Number
	key := recentDisputeRootKey{application: h.f.app.ID, epoch: h.f.epoch.Index, root: h.root.Address, head: h.f.block}
	h.f.d.recentDisputeRoots[key] = recentTournament{generation: h.generation,
		batch: &repository.TournamentEventBatch{Tournament: h.root, Matches: []*model.Match{&atHead}, Commitments: h.commitments}}
}

func (h *rootMoveDeliveryHarness) publishFirstMove(t *testing.T) actionID {
	t.Helper()
	require.NoError(t, h.f.d.tick(t.Context()))
	synctest.Wait()
	require.Empty(t, h.f.backend.published)
	require.NoError(t, h.f.d.tick(t.Context()))
	require.Len(t, h.f.backend.published, 1)
	require.Equal(t, h.want, h.f.backend.published[0].Data())
	return h.f.d.diagnostics.deadlineAction
}

func TestPRTDisputePendingPriorityAndInvalidation(t *testing.T) {
	t.Run("root move without handoff keeps nonce against equal and later rivals", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 111, 116)
			held := h.publishFirstMove(t)
			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()
			requirePendingDisputeKeepsNonce(t, h.f, held, h.deadline, nil)
			require.NotNil(t, h.f.d.storedDisputeWorker.best)
			require.Equal(t, h.deadline, h.f.d.storedDisputeWorker.best.expiresAt)
			require.NotContains(t, h.logs.String(), "condition=prt_tournament_evidence_incomplete")
		})
	})

	t.Run("earlier rival takes nonce from pending move without handoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 111, 116)
			held := h.publishFirstMove(t)
			firstNonce := h.f.backend.published[0].Nonce()
			earlier := addDeliveryJoinCandidate(h.f, h.f.app.ID+1, 15) // Deadline 115 < 116.
			candidate, err := h.f.d.planAction(t.Context(), earlier, joinTournament, h.f.block, h.f.d.observedFacts)
			require.NoError(t, err)
			require.NotNil(t, candidate)
			require.EqualValues(t, 115, candidate.Deadline)

			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()
			pass := &deliveryPass{delivery: h.f.d, planned: true, plannedAt: h.f.block,
				candidates: []plannedAction{*candidate}, planningPolicy: h.f.d.observedFacts}
			h.f.d.disputePass, h.f.d.defensesScannedAt = pass, h.f.block
			defer func() {
				h.f.d.disputePass = nil
				h.f.d.defensesScannedAt = txsender.BlockRef{}
			}()
			report, err := h.f.d.sender.PublishNext(t.Context(), pass)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, &txsender.Current[actionID]{Action: candidate.Key}, report.Current)
			require.NotEqual(t, held, candidate.Key)
			require.Len(t, h.f.backend.published, 2)
			require.Equal(t, firstNonce, h.f.backend.published[1].Nonce())
			require.Equal(t, candidate.To, *h.f.backend.published[1].To())
		})
	})

	t.Run("second Next in one tick reuses pass handoff after priorityChanged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 111, 116)
			// Preload one verified handoff for the root bisection, then switch
			// the turn away at head 111 so the first Next chooses the later join.
			require.NoError(t, h.f.d.tick(t.Context()))
			synctest.Wait()
			require.Equal(t, []string{rootTestRead}, h.samples.operations)
			require.NotNil(t, h.f.d.storedDisputeWorker.active)

			later := addDeliveryJoinCandidate(h.f, h.f.app.ID+1, 20) // Deadline 120 > 116.
			h.f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, later.IApplicationAddress.Hex()).Return(new(h.f.epoch.Index), nil)
			laterRoot := common.BigToAddress(big.NewInt(later.ID*10 + 3))
			seedLaterRoot := func() {
				h.seedRootAtCurrentHead()
				h.f.d.recentDisputeRoots[recentDisputeRootKey{
					application: later.ID, epoch: h.f.epoch.Index, root: laterRoot, head: h.f.block,
				}] = recentTournament{
					generation: common.Hash{0x61},
					batch: &repository.TournamentEventBatch{Tournament: &model.Tournament{
						Address: laterRoot, ApplicationID: later.ID, EpochIndex: h.f.epoch.Index,
						MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf,
						Height: repotest.CanonicalPRTRootHeight, Log2Step: repotest.CanonicalPRTRootLog2Step,
						StartInstant: 100,
					}},
				}
			}
			h.f.backend.onHeader = func(context.Context) error {
				seedLaterRoot()
				return nil
			}
			h.match.Snapshot.Bisection.Responder = model.CommitmentSideTwo
			switched := false
			h.afterSign = func() {
				if switched {
					return
				}
				switched = true
				h.match.Snapshot.Bisection.Responder = model.CommitmentSideOne
				updatePRTView(h.f, h.f.block.Number+1, h.view)
				seedLaterRoot()
			}

			require.ErrorIs(t, h.f.d.tick(t.Context()), txsender.ErrInconclusive)
			require.True(t, switched)
			require.Len(t, h.f.backend.published, 1)
			require.Equal(t, h.root.Address, *h.f.backend.published[0].To())
			require.Equal(t, h.want, h.f.backend.published[0].Data())
			require.Equal(t, []string{rootTestRead}, h.samples.operations, "second Next must reuse the pass handoff")
		})
	})

	t.Run("preempted candidate stays eligible in the same tick after priorityChanged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 111, 116)
			// Preload one verified handoff for the root bisection so the second Next
			// selects it, then turn it away during its own signing so the preempted
			// later join must remain in pass.candidates instead of pass.refused.
			require.NoError(t, h.f.d.tick(t.Context()))
			synctest.Wait()
			require.Equal(t, []string{rootTestRead}, h.samples.operations)

			later := addDeliveryJoinCandidate(h.f, h.f.app.ID+1, 20) // Deadline 120 > 116.
			h.f.repo.On("GetLastNonOpenEpochIndex", mock.Anything, later.IApplicationAddress.Hex()).Return(new(h.f.epoch.Index), nil)
			laterRoot := common.BigToAddress(big.NewInt(later.ID*10 + 3))
			seedLaterRoot := func() {
				h.seedRootAtCurrentHead()
				h.f.d.recentDisputeRoots[recentDisputeRootKey{
					application: later.ID, epoch: h.f.epoch.Index, root: laterRoot, head: h.f.block,
				}] = recentTournament{
					generation: common.Hash{0x61},
					batch: &repository.TournamentEventBatch{Tournament: &model.Tournament{
						Address: laterRoot, ApplicationID: later.ID, EpochIndex: h.f.epoch.Index,
						MaxLevel: model.TournamentLevelCount, Kind: model.TournamentKindNonLeaf,
						Height: repotest.CanonicalPRTRootHeight, Log2Step: repotest.CanonicalPRTRootLog2Step,
						StartInstant: 100,
					}},
				}
			}
			h.f.backend.onHeader = func(context.Context) error {
				seedLaterRoot()
				return nil
			}
			h.match.Snapshot.Bisection.Responder = model.CommitmentSideTwo
			signCount := 0
			h.afterSign = func() {
				signCount++
				switch signCount {
				case 1:
					// During later's signing, root becomes due and preempts later.
					h.match.Snapshot.Bisection.Responder = model.CommitmentSideOne
					updatePRTView(h.f, h.f.block.Number+1, h.view)
					seedLaterRoot()
				case 2:
					// During root's signing, root loses its turn so the tick falls back to later.
					h.match.Snapshot.Bisection.Responder = model.CommitmentSideTwo
					updatePRTView(h.f, h.f.block.Number+1, h.view)
					seedLaterRoot()
				}
			}

			require.ErrorIs(t, h.f.d.tick(t.Context()), txsender.ErrInconclusive)
			require.Equal(t, 3, signCount)
			require.Len(t, h.f.backend.published, 1)
			require.Equal(t, laterRoot, *h.f.backend.published[0].To())
			require.Equal(t, []string{rootTestRead}, h.samples.operations)
		})
	})

	t.Run("expired clock ends pending retention conclusively", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 112, 116)
			held := h.publishFirstMove(t)
			updatePRTView(h.f, 115, h.view) // Inclusion at 116 is not strictly before 116.
			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()

			call, eligibility, err := h.f.d.decide(t.Context(), h.f.block, held, h.f.d.observedFacts)
			require.NoError(t, err)
			require.Nil(t, call)
			require.Equal(t, txsender.ProtocolWait, eligibility)

			later := addDeliveryJoinCandidate(h.f, h.f.app.ID+1, 150)
			candidate, err := h.f.d.planAction(t.Context(), later, joinTournament, h.f.block, h.f.d.observedFacts)
			require.NoError(t, err)
			require.Greater(t, candidate.Deadline, h.deadline)
			pass := &deliveryPass{delivery: h.f.d, planned: true, plannedAt: h.f.block,
				candidates: []plannedAction{*candidate}, planningPolicy: h.f.d.observedFacts}
			h.f.d.disputePass, h.f.d.defensesScannedAt = pass, h.f.block
			defer func() {
				h.f.d.disputePass = nil
				h.f.d.defensesScannedAt = txsender.BlockRef{}
			}()
			report, err := h.f.d.sender.PublishNext(t.Context(), pass)
			require.NoError(t, err)
			require.True(t, report.Attempted)
			require.Equal(t, candidate.To, *h.f.backend.published[1].To())
		})
	})

	t.Run("changed generation, anchor or deadline rejects stale handoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRootMoveDeliveryHarness(t, 111, 116)
			held := h.publishFirstMove(t)
			// Produce one fresh handoff for the original generation and anchor.
			require.ErrorIs(t, h.f.d.tick(t.Context()), errDisputeDataUnavailable)
			synctest.Wait()
			h.f.d.storedDisputeWorker.beginPass()
			ready := h.f.d.storedDisputeWorker.handoff
			require.NotNil(t, ready)
			deliveries := map[disputeWorkKey]disputePreparation{ready.key: ready.data}
			pass := &deliveryPass{delivery: h.f.d, disputeDeliveries: deliveries}
			h.f.d.disputePass, h.f.d.defensesScannedAt = pass, h.f.block
			defer func() {
				h.f.d.disputePass = nil
				h.f.d.defensesScannedAt = txsender.BlockRef{}
			}()

			// A different generation invalidates both a fresh scan handoff lookup
			// and a held action conclusively.
			h.generation = common.Hash{0x52}
			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()
			calls, err := h.f.d.disputeCalls(t.Context(), h.f.app, h.f.block, h.f.block, nil)
			require.NoError(t, err)
			require.Empty(t, calls, "a stale-generation handoff must not match a fresh scan")
			call, eligibility, err := h.f.d.decide(t.Context(), h.f.block, held, h.f.d.observedFacts)
			require.Nil(t, call)
			require.Equal(t, txsender.ProtocolWait, eligibility)
			require.True(t, errors.Is(err, errDisputeInactive))

			// Restoring generation but changing the revealing parent invalidates the handoff key.
			h.generation = common.Hash{0x51}
			savedParent := h.match.Snapshot.Bisection.RevealingParent
			h.match.Snapshot.Bisection.RevealingParent = common.Hash{0xee}
			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()
			call, eligibility, err = h.f.d.decide(t.Context(), h.f.block, held, h.f.d.observedFacts)
			require.Nil(t, call)
			require.Equal(t, txsender.ProtocolWait, eligibility)
			require.ErrorIs(t, err, errDisputeDataUnavailable)

			// Restoring the anchor and shortening the clock below inclusion refuses the move.
			h.match.Snapshot.Bisection.RevealingParent = savedParent
			h.commitments[0].Snapshot.ClockDeadline = h.f.block.Number + 1
			h.f.d.recentDisputeRoots = make(map[recentDisputeRootKey]recentTournament)
			h.seedRootAtCurrentHead()
			eligibility, err = pass.Recheck(t.Context(), h.f.block, held)
			require.NoError(t, err)
			require.Equal(t, txsender.ProtocolWait, eligibility)
		})
	})
}

func TestPRTStoredFirstAssemblyPrecedesLessUrgentRemount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		retry := newStoredRootMoveFixture(t, false)
		first := newStoredRootMoveFixture(t, false)
		first.path.app.ID++
		first.path.app.IApplicationAddress[0]++
		first.tournament.Address = common.Address{0xb1}
		first.match.TournamentAddress = first.tournament.Address
		first.path.epoch.ApplicationID = first.path.app.ID
		first.repo.key.ApplicationID = first.path.app.ID
		for _, f := range []*storedRootMoveFixture{retry, first} {
			f.repo.stored = f.payload
			f.d.disputeBudget.proofPublication = 1
			f.d.storedDisputeWorker = retry.d.storedDisputeWorker
		}
		worker := retry.d.storedDisputeWorker
		worker.logger = retry.d.Logger
		const (
			firstDeadline uint64 = 118
			retryDeadline uint64 = 123
			// The last start leaves one block each to prepare and publish.
			lastFirstHead = firstDeadline - 1 - 1 - 1
			contendedHead = lastFirstHead - 2
		)
		offer := func(f *storedRootMoveFixture, expiry uint64) {
			f.path.head = worker.head
			data, err := f.d.prepareDisputeMove(
				t.Context(), f.path, f.tournament, f.match, f.match.CommitmentOne, advanceDisputeMatch, expiry, 0, f.tree,
			)
			require.NoError(t, err)
			require.Empty(t, data, "a new pass needs a new read")
		}
		receive := func(head uint64, f *storedRootMoveFixture) {
			synctest.Wait()
			worker.beginPass()
			worker.observeHead(txsender.BlockRef{Number: head})
			require.NotNil(t, worker.handoff)
			require.Equal(t, f.path.app.ID, worker.handoff.key.application)
			require.Equal(t, f.data, worker.handoff.data.data)
			worker.handoff = nil
		}
		worker.observeHead(txsender.BlockRef{Number: contendedHead - 1})
		offer(retry, retryDeadline)
		worker.finishPass(t.Context())
		receive(contendedHead, retry)
		require.Equal(t, []string{rootTestRead}, retry.repo.operations)
		require.Empty(t, first.repo.operations)

		// Both consumers offer work to a free shared slot. Put the repeat
		// offer first to make arrival order differ from deadline order.
		offer(retry, retryDeadline)
		offer(first, firstDeadline)
		worker.finishPass(t.Context())
		receive(contendedHead+1, first)
		require.Less(t, worker.head.Number, lastFirstHead)
		require.Equal(t, []string{rootTestRead}, first.repo.operations)
		require.Equal(t, []string{rootTestRead}, retry.repo.operations)

		offer(retry, retryDeadline)
		worker.finishPass(t.Context())
		receive(contendedHead+2, retry)
		require.Equal(t, []string{rootTestRead, rootTestRead}, retry.repo.operations)
		require.Zero(t, first.replays)
		require.Zero(t, retry.replays)
	})
}
